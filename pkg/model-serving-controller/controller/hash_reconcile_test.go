/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func TestHashOwnerChangedDuringRelist(t *testing.T) {
	c, err := NewModelServingController(kubefake.NewSimpleClientset(), kthenafake.NewSimpleClientset(), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	t.Cleanup(c.workqueue.ShutDown)
	old := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: "default", UID: "old"}}
	old.Spec.ReplicaIdentity = api.ReplicaIdentityHash
	c.hashStates.Store(old.UID, &hashState{})
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	c.updateModelServing(old, replacement)
	_, found := c.hashStates.Load(old.UID)
	require.False(t, found)
	require.Equal(t, 1, c.workqueue.Len())
}

func TestHashHealthyAfterRestart(t *testing.T) {
	ms := &api.ModelServing{}
	ms.Spec.RecoveryPolicy = api.ServingGroupRecreate
	ms.Spec.Template.RestartGracePeriodSeconds = ptr.To[int64](5)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "a"}}
	setPodReady(p, true)
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "server", RestartCount: 1}}
	r := hashRound{ms: ms, state: &hashState{failures: map[types.UID]time.Time{p.UID: time.Now().Add(-time.Minute)}}}
	require.False(t, r.failed(p))
	require.Empty(t, r.state.failures)
	ms.Spec.Template.RestartGracePeriodSeconds = nil
	require.False(t, r.failed(p))
	p.Status.Conditions[0].Status = corev1.ConditionFalse
	require.True(t, r.failed(p))
}

func TestHashLastMemberLoss(t *testing.T) {
	for _, policy := range []api.RecoveryPolicy{api.NoneRestartPolicy, api.RoleRecreate, api.ServingGroupRecreate} {
		t.Run(string(policy), func(t *testing.T) {
			gid, rid := utils.NewInstanceID(), utils.NewInstanceID()
			ms := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "service", Namespace: "default", UID: "owner"}}
			ms.Spec.RecoveryPolicy = policy
			ms.Spec.Template.Roles = []api.Role{{Name: "decode", Replicas: ptr.To[int32](1)}}
			r := &hashRound{ctx: t.Context(), ms: ms, pool: hashPool{n: 1}, ModelServingController: &ModelServingController{kubeClientSet: kubefake.NewSimpleClientset()},
				state: &hashState{members: map[types.UID]hashMember{"lost": {gid: gid, rid: rid, role: "decode", revision: "A"}},
					losses: map[string]hashMember{}, anchors: map[string]string{}}}
			for range 2 {
				r.groups = nil
				require.NoError(t, r.observe())
				if policy == api.ServingGroupRecreate {
					require.Empty(t, r.groups)
					continue
				}
				require.Len(t, r.groups, 1)
				require.Equal(t, gid, r.groups[0].id)
				if policy == api.NoneRestartPolicy {
					require.Len(t, r.groups[0].instances, 1)
					require.Equal(t, rid, r.groups[0].instances[0].id)
				} else {
					require.Empty(t, r.groups[0].instances)
				}
			}
			r.groups, r.pool.n = nil, 0
			require.NoError(t, r.observe())
			require.Empty(t, r.groups)
		})
	}
}

func TestHashResumeCommittedImages(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("decode")
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, UpdateMethod: api.RecreateUpdateMethod}
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "new"
	ms.Spec.Template.Roles[0].WorkerReplicas = 1
	ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
	ms.Status.CurrentRevision = "A"
	old := ms.DeepCopy()
	old.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "old"
	old.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "old"
	role := old.Spec.Template.Roles[0]
	gid, rid := utils.NewInstanceID(), utils.NewInstanceID()
	group, instance := utils.HashGroupName(ms.Name, gid), utils.HashRoleID(rid)
	entry := utils.GenerateEntryPod(role, old, group, instance, "A", "a")
	worker := utils.GenerateWorkerPod(role, old, group, instance, 1, "A", "a")
	for rank, p := range []*corev1.Pod{entry, worker} {
		p.Labels[api.RankLabelKey] = fmt.Sprint(rank)
	}
	entry.Labels[api.ScaleRepresentativeLabelKey] = string(ms.UID)
	entry.UID, worker.UID = "entry", "worker"
	kube := kubefake.NewSimpleClientset(entry, worker)
	_, err := inplace.StartScoped(ctx, kube, entry, map[string]string{"model": "new"}, "B", time.Now(), false)
	require.NoError(t, err)
	pods := kube.CoreV1().Pods(ms.Namespace)
	entry, err = pods.Get(ctx, entry.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, inplace.InProgress(entry))
	c, err := NewModelServingController(kube, kthenafake.NewSimpleClientset(ms), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	t.Cleanup(c.workqueue.ShutDown)
	newRound := func(owner *api.ModelServing) *hashRound {
		return &hashRound{ctx: ctx, now: time.Now(), ms: owner, ModelServingController: c, target: "B",
			state: &hashState{}, roleMode: owner.Spec.RolloutStrategy.Type == api.RoleRollingUpdate,
			workloads: map[string]*api.ModelServing{"A": old, "B": owner}, comparisons: map[[3]string]bool{}}
	}
	// A legacy switch across scopes is rejected by C1. Even if a mixed
	// snapshot is observed, it must not widen a committed Role patch.
	mixed := ms.DeepCopy()
	mixed.Spec.RolloutStrategy.Type = api.ServingGroupRollingUpdate
	guarded := newRound(mixed)
	require.NoError(t, guarded.project())
	require.Equal(t, unitGuard, guarded.groups[0].state)
	guarded.fates = guarded.classifyFates()
	require.NoError(t, guarded.collectCandidates())
	require.Empty(t, guarded.candidates)
	require.Equal(t, "InvalidHashIdentity", guarded.blocker)

	// Switching the method to Recreate within the same scope is legal.
	r := newRound(ms)
	require.NoError(t, r.project())
	require.NoError(t, r.groups[0].guard)
	r.fates = r.classifyFates()
	require.NoError(t, r.collectCandidates())
	class, plan, err := r.selectBatch()
	require.NoError(t, err)
	require.Equal(t, rootResume, class)
	require.Len(t, plan, 1)
	require.Equal(t, continueImages, plan[0].op)
	require.Equal(t, patchPatchNext, plan[0].unit.patch.rule)
	require.NoError(t, r.executeBatch(class, plan))
	worker, err = pods.Get(ctx, worker.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "new", worker.Spec.Containers[0].Image)
	require.True(t, inplace.InProgress(worker))
	require.False(t, inplace.StateOf(worker).GroupUpdate, "Recreate must not widen an existing Role action")
	c.hashReservations = func(_ context.Context, _ kubernetes.Interface, _ *api.ModelServing) (func(*corev1.Pod) bool, error) {
		return func(*corev1.Pod) bool { return true }, nil
	}
	ms.Spec.RolloutStrategy.EvictionStrategy = &api.EvictionStrategySpec{}
	require.ErrorContains(t, r.verifyDisruption(), "reservation changed")
}

func TestHashGroupUpdateRepairsMissingRoleAtCommittedVersion(t *testing.T) {
	for _, policy := range []api.RecoveryPolicy{api.RoleRecreate, api.NoneRestartPolicy} {
		t.Run(string(policy), func(t *testing.T) {
			ctx := t.Context()
			ms := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "owner"}}
			ms.Spec.ReplicaIdentity = api.ReplicaIdentityHash
			ms.Spec.RecoveryPolicy = policy
			ms.Spec.Replicas = ptr.To[int32](1)
			for _, name := range []string{"decode", "prefill"} {
				ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, api.Role{Name: name, Replicas: ptr.To[int32](1),
					EntryTemplate: api.PodTemplateSpec{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways, Containers: []corev1.Container{{Name: "model", Image: "old"}}}}})
			}
			gid, rid, missing := utils.NewInstanceID(), utils.NewInstanceID(), utils.NewInstanceID()
			entry := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, utils.HashGroupName(ms.Name, gid), utils.HashRoleID(rid), "A", "a")
			entry.Labels[api.RankLabelKey] = "0"
			entry.UID = "entry"
			kube := kubefake.NewSimpleClientset(entry)
			_, err := inplace.StartScoped(ctx, kube, entry, map[string]string{"model": "new"}, "B", time.Now(), true)
			require.NoError(t, err)
			target := ms.DeepCopy()
			for i := range target.Spec.Template.Roles {
				target.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = "new"
			}
			c, err := NewModelServingController(kube, kthenafake.NewSimpleClientset(target), nil, apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			t.Cleanup(c.workqueue.ShutDown)
			r := &hashRound{ctx: ctx, ms: target, ModelServingController: c, pool: hashPool{n: 1}, target: "B",
				state: &hashState{members: map[types.UID]hashMember{"lost": {gid: gid, rid: missing, role: "prefill", revision: "A"}},
					losses: map[string]hashMember{}, anchors: map[string]string{}},
				workloads: map[string]*api.ModelServing{"A": ms, "B": target}, comparisons: map[[3]string]bool{}, reserved: func(*corev1.Pod) bool { return false }}
			require.NoError(t, r.observe())
			g := r.groups[0]
			require.NoError(t, r.evaluateGroup(g))
			r.now = time.Now()
			r.pool.target = "B"
			r.pool.add(&g.hashUnit)
			r.projectPatches()
			require.NotNil(t, g.patch)
			require.Equal(t, patchPatchNext, g.patch.rule)
			require.NoError(t, r.collectPatch(g, nil))
			require.Len(t, r.candidates, 1)
			require.NoError(t, r.executeBatch(rootResume, r.candidates))
			list, err := kube.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, list.Items, 2)
			var observed []*corev1.Pod
			for i := range list.Items {
				pod := &list.Items[i]
				observed = append(observed, pod)
				if pod.UID == "entry" {
					require.True(t, inplace.InProgress(pod))
					setPodReady(pod, true)
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "model", Image: "new", ContainerID: "containerd://current"}}
					require.True(t, inplace.StateOf(pod).Completed(pod))
					continue
				}
				require.Equal(t, "new", pod.Spec.Containers[0].Image)
				require.Equal(t, "B", utils.ObjectRevision(pod))
				require.Equal(t, policy == api.NoneRestartPolicy, missing == utils.GetRoleID(pod))
			}
			g.pods = observed
			g.instances = nil
			g.pools = map[string]*hashPool{}
			for _, pod := range observed {
				g.instances = append(g.instances, &hashReplica{hashUnit: hashUnit{pods: []*corev1.Pod{pod}}, role: utils.GetRoleName(pod), revision: "B", ranks: map[int]*corev1.Pod{0: pod}, complete: true})
			}
			r.projectPatch(g, nil, &r.pool)
			require.Equal(t, patchPending, g.patch.rule, "pending replacement cannot release the commitment")
		})
	}
}

func TestHashInPlaceFallbackWaitsForTermination(t *testing.T) {
	p := hashPool{n: 1, surge: 1, unavailable: 1, target: "B", stable: "A"}
	old := &hashUnit{version: hashStable, ready: true}
	p.add(old)
	p.add(&hashUnit{version: hashOther, leaving: true})
	require.Equal(t, hashAction{create: "B", retire: old}, p.next(true))
	require.Empty(t, p.next(false))
	kube := kubefake.NewSimpleClientset()
	old.pods = []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "survivor", UID: "survivor"}, Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever}}}
	ms := hashTestMS("decode")
	ms.Spec.RolloutStrategy.UpdateMethod = api.InPlaceUpdateMethod
	ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &api.RollingUpdateConfiguration{
		MaxUnavailable: ptr.To(intstr.FromInt(1)), MaxSurge: ptr.To(intstr.FromInt(1)),
	}
	r := hashRound{ctx: t.Context(), ModelServingController: &ModelServingController{kubeClientSet: kube, modelServingClient: kthenafake.NewSimpleClientset(ms)},
		ms: ms, target: "B", state: &hashState{}, pool: p, workloads: map[string]*api.ModelServing{"A": ms.DeepCopy(), "B": ms}, comparisons: map[[3]string]bool{}}
	r.workloads["A"].Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "previous"
	require.True(t, r.updatesInPlace(ms))
	require.NoError(t, r.collectPool(nil, "", &p))
	require.Empty(t, r.candidates)
	require.Empty(t, kube.Actions())
	p.units = p.units[:1]
	require.Equal(t, hashAction{create: "B"}, p.next(false))
	require.NoError(t, r.collectPool(nil, "", &p))
	require.Len(t, r.candidates, 1)
	require.Equal(t, rootRoll, r.candidates[0].class)
	require.Equal(t, createReplica, r.candidates[0].op)
	require.Equal(t, "B", r.candidates[0].birth.revision)
}

func TestHashDirectionalGates(t *testing.T) {
	p := hashPool{n: 2, partition: 1, stable: "A", target: "B", surge: 1,
		reverse: &roleRolloutLimits{}, limits: &roleRolloutLimits{allowTargetStart: true, remainingDeletions: 1}}
	p.add(&hashUnit{version: hashOther, ready: true})
	p.add(&hashUnit{version: hashOther, ready: true})
	require.Equal(t, "B", p.next(false).create)
	p.limits.remainingDeletions = 0
	require.Empty(t, p.next(false))
	p.reverse.allowTargetStart, p.reverse.remainingDeletions = true, 1
	require.Equal(t, "A", p.next(false).create)
}

// Use the real parent queue entry point and revision storage. The fake API
// assigns immutable Pod UIDs and makes each successful arrival immediately
// Ready. Every iteration relists, including after a simulated leader change.
func TestHashDormantRole(t *testing.T) {
	for _, mode := range []api.RolloutStrategyType{api.ServingGroupRollingUpdate, api.RoleRollingUpdate} {
		t.Run(string(mode), func(t *testing.T) {
			ms := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "ms-uid", Generation: 1}}
			ms.Spec.ReplicaIdentity = api.ReplicaIdentityHash
			ms.Spec.Replicas = ptr.To[int32](1)
			ms.Spec.SchedulerName = corev1.DefaultSchedulerName
			ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: mode}
			for _, name := range []string{"decode", "prefill"} {
				ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, api.Role{
					Name: name, Replicas: ptr.To[int32](1),
					EntryTemplate: api.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "model", Image: "old"}}}},
				})
			}
			kube := kubefake.NewSimpleClientset()
			creates := 0
			kube.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				p := action.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
				creates++
				p.UID = types.UID(fmt.Sprintf("pod-%d", creates))
				setPodReady(p, true)
				return false, nil, nil
			})
			client := kthenafake.NewSimpleClientset(ms)
			c, err := NewModelServingController(kube, client, nil, apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			t.Cleanup(c.workqueue.ShutDown)
			ctx := t.Context()
			key := utils.GetNamespaceName(ms).String()
			require.NoError(t, c.modelServingsInformer.GetIndexer().Add(ms))
			require.NoError(t, c.syncModelServing(ctx, key))
			require.Zero(t, creates, "disabled protection must block Hash writes")
			WithHashProtection(true, allowHashTest)(c)
			syncMS := func() {
				t.Helper()
				for range 12 {
					require.NoError(t, c.syncModelServing(ctx, key))
				}
				ms, err = client.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(ctx, ms.Name, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, ms.Generation, ms.Status.ObservedGeneration)
				require.EqualValues(t, 1, ms.Status.AvailableReplicas)
			}
			update := func() {
				t.Helper()
				ms.Generation++
				ms, err = client.WorkloadV1alpha1().ModelServings(ms.Namespace).Update(ctx, ms, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.NoError(t, c.modelServingsInformer.GetIndexer().Update(ms))
				syncMS()
			}
			syncMS()
			base := ms.Status.CurrentRevision
			require.NotEmpty(t, base)
			require.Equal(t, 2, creates)
			ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](0)
			update()
			ms.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = "new"
			if mode == api.RoleRollingUpdate {
				ms.Spec.Template.Roles[1].Partition = ptr.To(intstr.FromInt(1))
			} else {
				ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &api.RollingUpdateConfiguration{Partition: ptr.To(intstr.FromInt(1))}
			}
			update()
			require.NotEqual(t, base, ms.Status.CurrentRevision)
			require.Equal(t, ms.Status.UpdateRevision, ms.Status.CurrentRevision)
			require.Equal(t, 2, creates, "dormant change must not replace an active sibling")
			c.hashStates.Delete(ms.UID)
			ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](1)
			update()
			list, err := kube.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, list.Items, 2)
			for _, p := range list.Items {
				if utils.GetRoleName(&p) == "prefill" {
					require.Equal(t, "new", p.Spec.Containers[0].Image)
				} else {
					require.Equal(t, "old", p.Spec.Containers[0].Image)
					require.Equal(t, types.UID("pod-1"), p.UID)
				}
			}
			require.Equal(t, 3, creates)
		})
	}
}

// An in-place update that misses progressDeadlineSeconds is handled like a
// failed Pod: recoveryPolicy applies after restartGracePeriodSeconds. A member
// that never received its patch is healthy, so its unit recovers at the deadline.
func TestHashOverdueInPlaceUpdate(t *testing.T) {
	const deadline = 100 * time.Second
	for _, tc := range []struct {
		name string
		// elapsed is the time since the update started.
		elapsed time.Duration
		// workerPatched also starts the update on the worker; neither Pod finishes.
		workerPatched bool
		grace         *int64
		policy        api.RecoveryPolicy
		want          patchRule
	}{
		{name: "half patched within the deadline continues", elapsed: deadline / 2, want: patchPatchNext},
		{name: "half patched past the deadline recovers", elapsed: deadline + time.Second, want: patchFault},
		{name: "half patched past the deadline ignores the grace period", elapsed: deadline + time.Second, grace: ptr.To[int64](60), want: patchFault},
		{name: "half patched with recovery disabled continues", elapsed: deadline + time.Second, policy: api.NoneRestartPolicy, want: patchPatchNext},
		{name: "unfinished past the deadline recovers immediately without grace", elapsed: deadline + time.Second, workerPatched: true, want: patchFault},
		{name: "unfinished waits for the grace period", elapsed: deadline + 59*time.Second, workerPatched: true, grace: ptr.To[int64](60), want: patchOverdue},
		{name: "unfinished recovers after the grace period", elapsed: deadline + 61*time.Second, workerPatched: true, grace: ptr.To[int64](60), want: patchFault},
		{name: "unfinished with recovery disabled stays overdue", elapsed: deadline + 61*time.Second, workerPatched: true, grace: ptr.To[int64](-1), want: patchOverdue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ms := hashTestMS("decode")
			ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, UpdateMethod: api.InPlaceUpdateMethod,
				ProgressDeadlineSeconds: ptr.To(int32(deadline / time.Second))}
			ms.Spec.RecoveryPolicy = tc.policy
			ms.Spec.Template.RestartGracePeriodSeconds = tc.grace
			ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "new"
			ms.Spec.Template.Roles[0].WorkerReplicas = 1
			ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
			ms.Status.CurrentRevision = "A"
			old := ms.DeepCopy()
			old.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "old"
			old.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "old"
			role := old.Spec.Template.Roles[0]
			group, instance := utils.HashGroupName(ms.Name, utils.NewInstanceID()), utils.HashRoleID(utils.NewInstanceID())
			entry := utils.GenerateEntryPod(role, old, group, instance, "A", "a")
			worker := utils.GenerateWorkerPod(role, old, group, instance, 1, "A", "a")
			for rank, p := range []*corev1.Pod{entry, worker} {
				p.Labels[api.RankLabelKey] = fmt.Sprint(rank)
				p.UID = types.UID(fmt.Sprint("pod-", rank))
				setPodReady(p, true)
			}
			entry.Labels[api.ScaleRepresentativeLabelKey] = string(ms.UID)
			kube := kubefake.NewSimpleClientset(entry, worker)
			now := time.Now()
			patched := []*corev1.Pod{entry}
			if tc.workerPatched {
				patched = append(patched, worker)
			}
			for _, p := range patched {
				_, err := inplace.StartScoped(ctx, kube, p, map[string]string{"model": "new"}, "B", now.Add(-tc.elapsed), false)
				require.NoError(t, err)
			}
			c, err := NewModelServingController(kube, kthenafake.NewSimpleClientset(ms), nil, apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			t.Cleanup(c.workqueue.ShutDown)
			r := &hashRound{ctx: ctx, now: now, ms: ms, ModelServingController: c, target: "B", state: &hashState{}, roleMode: true,
				workloads: map[string]*api.ModelServing{"A": old, "B": ms}, comparisons: map[[3]string]bool{}}
			require.NoError(t, r.project())
			require.Len(t, r.groups, 1)
			require.NoError(t, r.groups[0].guard)
			require.Len(t, r.groups[0].instances, 1)
			patch := r.groups[0].instances[0].patch
			require.NotNil(t, patch)
			assert.Equal(t, tc.want, patch.rule)
			if tc.want == patchFault {
				assert.Same(t, r.groups[0].instances[0], patch.fault)
			}
		})
	}
}

// Without a grace period a crash recovers its unit even when the container is
// Ready again before the next reconcile. Restarts that were tolerated earlier,
// or that predate this controller term, are not recovered later.
func TestHashRestartRecoveryIsNotLostToReadiness(t *testing.T) {
	restarted := func(count int32, ready bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", UID: "p"}}
		setPodReady(p, ready)
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "model", RestartCount: count}}
		return p
	}
	type step struct {
		grace  *int64
		policy api.RecoveryPolicy
		pod    *corev1.Pod
		failed bool
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{name: "crash and recovery between two reconciles", steps: []step{
			{pod: restarted(0, true)},
			{pod: restarted(1, true), failed: true},
			{pod: restarted(1, true), failed: true},
		}},
		{name: "restart before the first observation is unknown history", steps: []step{
			{pod: restarted(3, true)},
			{pod: restarted(4, true), failed: true},
		}},
		{name: "restart tolerated within a grace period stays tolerated", steps: []step{
			{pod: restarted(0, true)},
			{grace: ptr.To[int64](30), pod: restarted(1, true)},
			{pod: restarted(1, true)},
			{pod: restarted(2, true), failed: true},
		}},
		{name: "restart while recovery is disabled stays tolerated", steps: []step{
			{pod: restarted(0, true)},
			{policy: api.NoneRestartPolicy, pod: restarted(1, false)},
			{pod: restarted(1, true)},
		}},
		{name: "unready crashed Pod fails as before", steps: []step{
			{pod: restarted(1, false), failed: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &hashState{failures: map[types.UID]time.Time{}}
			for i, s := range tc.steps {
				ms := &api.ModelServing{}
				ms.Spec.RecoveryPolicy = s.policy
				ms.Spec.Template.RestartGracePeriodSeconds = s.grace
				r := hashRound{ms: ms, now: time.Now(), state: state}
				assert.Equal(t, s.failed, r.failed(s.pod), "step %d", i)
			}
		})
	}
}
