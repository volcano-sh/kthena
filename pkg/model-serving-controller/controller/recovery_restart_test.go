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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

type restartFixture struct {
	*ModelServingController
	t    *testing.T
	ms   *api.ModelServing
	kube *kubefake.Clientset
}

func restartWorkload() *api.ModelServing {
	ms := semanticRevisionTestModelServing("llm", "image:v1")
	ms.Spec.RecoveryPolicy = api.NoneRestartPolicy
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.RestartPolicy = corev1.RestartPolicyAlways
	ms.Generation, ms.ResourceVersion = 1, "1"
	rev := utils.ModelServingRevision(ms)
	ms.Status = api.ModelServingStatus{ObservedGeneration: 1, CurrentRevision: rev, UpdateRevision: rev, Replicas: 1}
	return ms
}

func changedImage(old *api.ModelServing) *api.ModelServing {
	ms := old.DeepCopy()
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "image:v2"
	ms.Generation++
	return ms
}

func newRestartFixture(t *testing.T, old, desired *api.ModelServing) *restartFixture {
	t.Helper()
	c := newAppliedHistoryController(t)
	t.Cleanup(c.workqueue.ShutDown)
	desired = desired.DeepCopy()
	desired.Status.CurrentRevision = utils.ModelServingRevision(old)
	if desired.Status.ObservedGeneration == old.Generation {
		desired.Status.UpdateRevision = desired.Status.CurrentRevision
	}
	_, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(desired.Namespace).Create(context.Background(), desired, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.modelServingsInformer.GetIndexer().Add(desired))
	recordTestRevision(t, c.kubeClientSet, old, utils.ModelServingRevision(old))
	return &restartFixture{c, t, desired, c.kubeClientSet.(*kubefake.Clientset)}
}

// podAt names a Pod by ServingGroup ordinal, Role index, Role instance ordinal
// and worker index (0 is the entry Pod).
type podAt struct {
	group, role, instance, worker int
}

// Cache the same Pods a real list/watch would deliver, without running a worker
// between individual startup observations.
func (f *restartFixture) member(source *api.ModelServing, at podAt, status corev1.PodStatus) *corev1.Pod {
	f.t.Helper()
	r := source.Spec.Template.Roles[at.role]
	groupName, roleID := utils.GenerateServingGroupName(source.Name, at.group), utils.GenerateRoleID(r.Name, at.instance)
	rev := utils.ModelServingRevision(source)
	hash, err := utils.RoleRevisionHash(source, r.Name)
	require.NoError(f.t, err)
	var pod *corev1.Pod
	if at.worker == 0 {
		pod = utils.GenerateEntryPod(r, source, groupName, roleID, rev, hash)
	} else {
		pod = utils.GenerateWorkerPod(r, source, groupName, roleID, at.worker, rev, hash)
	}
	pod.UID, pod.Status = types.UID("original-"+pod.Name), status
	pod, err = f.kube.CoreV1().Pods(source.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(f.t, err)
	require.NoError(f.t, f.podsInformer.GetIndexer().Add(pod))
	return pod
}

func (f *restartFixture) update(pod *corev1.Pod) {
	f.t.Helper()
	_, err := f.kube.CoreV1().Pods(pod.Namespace).Update(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(f.t, err)
	require.NoError(f.t, f.podsInformer.GetIndexer().Update(pod))
}

func (f *restartFixture) observe(restart bool, pods ...*corev1.Pod) {
	f.kube.ClearActions()
	if restart {
		f.syncAll()
		return
	}
	// The uninterrupted controller kept the identities established by creation.
	f.initialSync.Store(true)
	for _, pod := range pods {
		f.store.AddServingGroupAndRole(utils.GetNamespaceName(f.ms), pod.Labels[api.GroupNameLabelKey],
			utils.ObjectRevision(pod), utils.ObjectRoleTemplateHash(pod), utils.GetRoleName(pod), utils.GetRoleID(pod))
	}
	for _, pod := range pods {
		f.addPod(pod)
	}
}

// forEachStart runs fn once with the store the running controller built, and
// once after a restart, when the store is rebuilt from the cached Pods.
func forEachStart(t *testing.T, fn func(t *testing.T, restart bool)) {
	for _, restart := range []bool{false, true} {
		name := "uninterrupted"
		if restart {
			name = "restart"
		}
		t.Run(name, func(t *testing.T) { fn(t, restart) })
	}
}

func (f *restartFixture) reconcile() error {
	return f.syncModelServing(context.Background(), utils.GetNamespaceName(f.ms).String())
}

func (f *restartFixture) status() api.ModelServingStatus {
	f.t.Helper()
	ms, err := f.modelServingClient.WorkloadV1alpha1().ModelServings(f.ms.Namespace).Get(context.Background(), f.ms.Name, metav1.GetOptions{})
	require.NoError(f.t, err)
	return ms.Status
}

func (f *restartFixture) podWrites(verb string) []string {
	var names []string
	for _, action := range f.kube.Actions() {
		if action.Matches(verb, "pods") {
			switch a := action.(type) {
			case kubetesting.CreateAction:
				names = append(names, a.GetObject().(*corev1.Pod).Name)
			case kubetesting.DeleteAction:
				names = append(names, a.GetName())
			}
		}
	}
	return names
}

func crashLoop() corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "main", RestartCount: 2, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
	}}}
}

func evicted() corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}
}

func restartReady() corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
}

func TestRecoveryRestartObservation(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status           corev1.PodStatus
		expectedRestarts *int32
		legacyHash       bool
	}{
		{name: "evicted", status: evicted()},
		{name: "crashloop", status: crashLoop()},
		{name: "legacy_missing_hash", status: evicted(), legacyHash: true},
		{name: "running_init_failure", status: corev1.PodStatus{Phase: corev1.PodRunning, InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", RestartCount: 2, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}},
		{name: "pending_init_retry", status: corev1.PodStatus{Phase: corev1.PodPending, InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", RestartCount: 2}}}},
		{name: "completed_init_retry", status: corev1.PodStatus{Phase: corev1.PodRunning, InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", RestartCount: 2, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}}},
		{name: "pending_application_restart", status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: crashLoop().ContainerStatuses}},
		{name: "inplace_extra_restart", status: crashLoop(), expectedRestarts: ptr.To[int32](1)},
		{name: "inplace_expected_restart", status: crashLoop(), expectedRestarts: ptr.To[int32](2)},
		{name: "waiting_without_restart", status: corev1.PodStatus{Phase: corev1.PodPending}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := restartWorkload()
			f := newRestartFixture(t, ms, ms)
			pod := f.member(ms, podAt{}, tc.status).DeepCopy()
			hash := utils.ObjectRoleTemplateHash(pod)
			if tc.legacyHash {
				delete(pod.Labels, api.RoleTemplateHashLabelKey)
			}
			if tc.expectedRestarts != nil {
				pod.Annotations = make(map[string]string)
				pod.Annotations[api.InPlaceUpdateStateAnnotationKey] = marshalState(t, &inplace.State{
					Revision: "target", StartedAt: metav1.Now(), Expected: map[string]int32{"main": *tc.expectedRestarts},
					Patched: map[string]inplace.PatchedContainer{"main": {Image: "image:v2"}},
				})
				pod.Spec.Containers[0].Image = "image:v2"
			}
			f.update(pod)
			f.observe(true)
			key := utils.GetNamespaceName(ms)
			require.Equal(t, datastore.ServingGroupCreating, f.store.GetServingGroupStatus(key, "llm-0"))
			roles, err := f.store.GetRoleList(key, "llm-0", "decode")
			require.NoError(t, err)
			require.Equal(t, []datastore.Role{{Name: "decode-0", Revision: utils.ObjectRevision(pod), RoleTemplateHash: hash, Status: datastore.RoleCreating}}, roles)
			n, err := f.store.GetRunningPodNumByServingGroup(key, "llm-0")
			require.NoError(t, err)
			require.Zero(t, n)
			require.Empty(t, f.podWrites("delete"))
		})
	}
}

func TestRecoveryRestartRollout(t *testing.T) {
	for _, tc := range []struct {
		name                                                string
		strategy                                            api.RolloutStrategyType
		sibling, coordinated, inPlace, minusOne, midRollout bool
	}{
		{name: "group_eviction", strategy: api.ServingGroupRollingUpdate},
		{name: "grace_minus_one_crashloop", strategy: api.ServingGroupRollingUpdate, minusOne: true},
		{name: "mid_rollout", strategy: api.ServingGroupRollingUpdate, midRollout: true},
		{name: "role", strategy: api.RoleRollingUpdate},
		{name: "visible_group_role_rollout", strategy: api.RoleRollingUpdate, sibling: true},
		{name: "visible_group_group_rollout", strategy: api.ServingGroupRollingUpdate, sibling: true},
		{name: "coordinated_role", strategy: api.RoleRollingUpdate, coordinated: true, sibling: true},
		{name: "inplace_image_patch", strategy: api.ServingGroupRollingUpdate, inPlace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := restartWorkload()
			old.Spec.RolloutStrategy = &api.RolloutStrategy{Type: tc.strategy}
			if tc.minusOne {
				old.Spec.RecoveryPolicy = api.RoleRecreate
				old.Spec.Template.RestartGracePeriodSeconds = ptr.To[int64](-1)
			}
			if tc.inPlace {
				old.Spec.RolloutStrategy.UpdateMethod = api.InPlaceUpdateMethod
			}
			if tc.midRollout {
				old.Spec.Replicas = ptr.To[int32](2)
			}
			if tc.coordinated {
				old.Spec.RolloutStrategy.RoleCoordination = coordinationForTest("100%")
			}
			if tc.sibling {
				other := old.Spec.Template.Roles[0].DeepCopy()
				other.Name = "prefill"
				old.Spec.Template.Roles = append(old.Spec.Template.Roles, *other)
			}
			ms := changedImage(old)
			if tc.midRollout {
				ms.Status.Replicas = 2
				ms.Status.ObservedGeneration = ms.Generation
				ms.Status.UpdateRevision = utils.ModelServingRevision(ms)
			}
			forEachStart(t, func(t *testing.T, restart bool) {
				f := newRestartFixture(t, old, ms)
				status := evicted()
				if tc.inPlace || tc.minusOne {
					status = crashLoop()
				}
				failed := f.member(old, podAt{}, status)
				pods := []*corev1.Pod{failed}
				if tc.sibling {
					// A healthy sibling keeps the group visible even if the whole decode Role is lost.
					pods = append(pods, f.member(old, podAt{role: 1}, restartReady()))
				}
				if tc.midRollout {
					recordTestRevision(t, f.kube, ms, utils.ModelServingRevision(ms))
					pods = append(pods, f.member(ms, podAt{group: 1}, restartReady()))
				}
				f.observe(restart, pods...)
				require.NoError(t, f.reconcile())
				if tc.inPlace {
					patched, err := f.kube.CoreV1().Pods(ms.Namespace).Get(context.Background(), failed.Name, metav1.GetOptions{})
					require.NoError(t, err)
					require.Equal(t, failed.UID, patched.UID)
					require.True(t, inplace.InProgress(patched))
					require.Equal(t, "image:v2", patched.Spec.Containers[0].Image)
					require.Empty(t, f.podWrites("delete"))
				} else {
					wantDeleted := []string{failed.Name}
					if tc.sibling && tc.strategy == api.ServingGroupRollingUpdate {
						wantDeleted = append(wantDeleted, pods[1].Name)
					}
					require.ElementsMatch(t, wantDeleted, f.podWrites("delete"))
				}
				require.Empty(t, f.podWrites("create"))
				s := f.status()
				wantReady := int32(0)
				if tc.midRollout {
					wantReady = 1
				}
				require.Equal(t, *ms.Spec.Replicas, s.Replicas)
				require.Equal(t, wantReady, s.AvailableReplicas)
				require.Equal(t, wantReady, s.UpdatedReplicas)
				require.Equal(t, utils.ModelServingRevision(old), s.CurrentRevision)
				require.Equal(t, utils.ModelServingRevision(ms), s.UpdateRevision)
				require.Equal(t, ms.Generation, s.ObservedGeneration)
			})
		})
	}
}

func TestRecoveryRestartMembers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		entry, worker corev1.PodStatus
		running       int
	}{
		{"ready_entry", restartReady(), crashLoop(), 1},
		{"ready_worker", evicted(), restartReady(), 1},
		{"pending_worker", evicted(), corev1.PodStatus{Phase: corev1.PodPending}, 0},
		{"all_failed", evicted(), crashLoop(), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := restartWorkload()
			old.Spec.Template.Roles[0].WorkerReplicas = 1
			old.Spec.Template.Roles[0].WorkerTemplate = old.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
			ms := changedImage(old)
			f := newRestartFixture(t, old, ms)
			entry := f.member(old, podAt{}, tc.entry)
			worker := f.member(old, podAt{worker: 1}, tc.worker)
			f.observe(true)
			key := utils.GetNamespaceName(ms)
			assert.Equal(t, datastore.RoleCreating, f.store.GetRoleStatus(key, "llm-0", "decode", "decode-0"))
			n, err := f.store.GetRunningPodNumByServingGroup(key, "llm-0")
			assert.NoError(t, err)
			assert.Equal(t, tc.running, n)
			require.NoError(t, f.reconcile())
			require.ElementsMatch(t, []string{entry.Name, worker.Name}, f.podWrites("delete"))
		})
	}
}

func TestRecoveryRestartOrdinals(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		group, instance              int
		protected, change, scaleDown bool
	}{
		{name: "matching_identity"},
		{name: "protected_baseline", protected: true, change: true},
		{name: "sparse_group", group: 3},
		{name: "sparse_role", instance: 2},
		{name: "scale_down_failed_group", group: 2, scaleDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := restartWorkload()
			if tc.scaleDown {
				old.Spec.Replicas = ptr.To[int32](2)
			}
			if tc.instance != 0 {
				other := old.Spec.Template.Roles[0].DeepCopy()
				other.Name = "prefill"
				old.Spec.Template.Roles = append(old.Spec.Template.Roles, *other)
			}
			ms := old.DeepCopy()
			if tc.change {
				ms = changedImage(old)
			}
			if tc.protected {
				ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.ServingGroupRollingUpdate, RollingUpdateConfiguration: &api.RollingUpdateConfiguration{Partition: ptr.To(intstr.FromInt(1))}}
			}
			if tc.scaleDown {
				ms.Generation++
				ms.Spec.Replicas = ptr.To[int32](1)
			}
			forEachStart(t, func(t *testing.T, restart bool) {
				f := newRestartFixture(t, old, ms)
				failed := f.member(old, podAt{group: tc.group, instance: tc.instance}, crashLoop())
				pods := []*corev1.Pod{failed}
				if tc.scaleDown {
					pods = append(pods, f.member(old, podAt{}, restartReady()))
				}
				if tc.instance != 0 {
					pods = append(pods, f.member(old, podAt{role: 1}, restartReady()))
				}
				f.observe(restart, pods...)
				require.NoError(t, f.reconcile())
				list, err := f.kube.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
				require.NoError(t, err)
				var live []string
				for _, p := range list.Items {
					live = append(live, p.Name)
				}
				s := f.status()
				if tc.scaleDown {
					require.Equal(t, []string{failed.Name}, f.podWrites("delete"))
					require.Equal(t, []string{pods[1].Name}, live)
					require.EqualValues(t, 2, s.Replicas) // deleting until the informer observes removal
					require.EqualValues(t, 1, s.AvailableReplicas)
				} else {
					var wantLive []string
					for _, p := range pods {
						wantLive = append(wantLive, p.Name)
					}
					require.ElementsMatch(t, wantLive, live)
					require.Empty(t, f.podWrites("delete"))
					require.EqualValues(t, 1, s.Replicas)
					require.Zero(t, s.AvailableReplicas)
				}
				if tc.change {
					require.Zero(t, s.UpdatedReplicas)
				} else {
					require.EqualValues(t, 1, s.UpdatedReplicas)
				}
				require.Equal(t, utils.ModelServingRevision(old), s.CurrentRevision)
				require.Equal(t, utils.ModelServingRevision(ms), s.UpdateRevision)
				require.Equal(t, ms.Generation, s.ObservedGeneration)
				require.Empty(t, f.podWrites("create"), "an existing unit must not be created again")
			})
		})
	}
}

func TestRecoveryRestartGrace(t *testing.T) {
	for _, policy := range []api.RecoveryPolicy{api.RoleRecreate, api.ServingGroupRecreate} {
		for _, grace := range []int64{0, 1} {
			name := string(policy) + map[int64]string{0: "/immediate", 1: "/within_grace"}[grace]
			t.Run(name, func(t *testing.T) {
				ms := restartWorkload()
				ms.Spec.RecoveryPolicy = policy
				ms.Spec.Template.RestartGracePeriodSeconds = &grace
				f := newRestartFixture(t, ms, ms)
				pod := f.member(ms, podAt{}, crashLoop())
				f.observe(true)
				// The failed Pod's unit is known before its grace period ends.
				require.Equal(t, datastore.RoleCreating, f.store.GetRoleStatus(utils.GetNamespaceName(ms), "llm-0", "decode", "decode-0"))
				require.Eventually(t, func() bool {
					return len(f.podWrites("delete")) == 1 && !recovered(f.ModelServingController, pod)
				}, 4*time.Second, 10*time.Millisecond)
				for _, a := range f.kube.Actions() {
					if d, ok := a.(kubetesting.DeleteAction); ok && a.Matches("delete", "pods") {
						require.Equal(t, &pod.UID, d.GetDeleteOptions().Preconditions.UID)
					}
				}
				// Deliver the actual delete event before a replica reconcile can mask a missing unit.
				for f.workqueue.Len() > 0 {
					item, _ := f.workqueue.Get()
					f.workqueue.Done(item)
					f.workqueue.Forget(item)
				}
				require.NoError(t, f.podsInformer.GetIndexer().Delete(pod))
				f.deletePod(cache.DeletedFinalStateUnknown{Key: pod.Namespace + "/" + pod.Name, Obj: pod})
				require.Equal(t, 1, f.workqueue.Len(), "unit cleanup must enqueue replacement")
				key := utils.GetNamespaceName(ms)
				if policy == api.RoleRecreate {
					require.Equal(t, datastore.ServingGroupCreating, f.store.GetServingGroupStatus(key, "llm-0"))
					require.Equal(t, datastore.RoleNotFound, f.store.GetRoleStatus(key, "llm-0", "decode", "decode-0"))
				} else {
					require.Equal(t, datastore.ServingGroupNotFound, f.store.GetServingGroupStatus(key, "llm-0"))
				}
				require.NoError(t, f.reconcile())
				require.Contains(t, f.podWrites("create"), pod.Name, "the unit must be recreated")
			})
		}
	}
}

// The new call only rebuilds the store during the initial sync. A later error
// event must not add back a unit the controller does not track.
func TestRecoveryRestartErrorPodAfterInitialSync(t *testing.T) {
	ms := restartWorkload()
	f := newRestartFixture(t, ms, ms)
	pod := f.member(ms, podAt{}, evicted())
	f.initialSync.Store(true)
	f.updatePod(nil, pod)
	groups, err := f.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
	require.ErrorIs(t, err, datastore.ErrServingGroupNotFound)
	require.Empty(t, groups)
	require.Empty(t, f.podWrites("delete"))
}

// Follow the informer deliveries through replacement and readiness. The Role
// partition holds the source Pod across the image change, as in the E2E draft.
func TestRecoveryRestartProtectedRoleCompletes(t *testing.T) {
	old := restartWorkload()
	old.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate}
	old.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(1))
	ms := changedImage(old)
	f := newRestartFixture(t, old, ms)
	pod := f.member(old, podAt{}, crashLoop())
	f.observe(true)
	require.NoError(t, f.reconcile())
	require.Empty(t, f.podWrites("delete"))
	require.Zero(t, f.status().UpdatedReplicas)

	client := f.modelServingClient.WorkloadV1alpha1().ModelServings(ms.Namespace)
	current, err := client.Get(context.Background(), ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	current.Generation++
	current.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(0))
	current, err = client.Update(context.Background(), current, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.modelServingsInformer.GetIndexer().Update(current))
	require.NoError(t, f.reconcile())
	require.Equal(t, []string{pod.Name}, f.podWrites("delete"))
	require.NoError(t, f.podsInformer.GetIndexer().Delete(pod))
	f.deletePod(pod)
	require.NoError(t, f.reconcile())
	replacement, err := f.kube.CoreV1().Pods(ms.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, utils.ModelServingRevision(ms), utils.ObjectRevision(replacement))
	require.Equal(t, "image:v2", replacement.Spec.Containers[0].Image)
	replacement.UID, replacement.Status = "replacement", restartReady()
	f.update(replacement)
	f.addPod(replacement)
	require.NoError(t, f.reconcile())
	s := f.status()
	require.Equal(t, current.Generation, s.ObservedGeneration)
	require.Equal(t, s.UpdateRevision, s.CurrentRevision)
	require.Equal(t, utils.ObjectRevision(replacement), s.CurrentRevision)
	require.EqualValues(t, 1, s.Replicas)
	require.EqualValues(t, 1, s.UpdatedReplicas)
	require.EqualValues(t, 1, s.AvailableReplicas)
}

func TestRecoveryRestartScaleToZero(t *testing.T) {
	old := restartWorkload()
	ms := old.DeepCopy()
	ms.Generation++
	ms.Spec.Replicas = ptr.To[int32](0)
	forEachStart(t, func(t *testing.T, restart bool) {
		f := newRestartFixture(t, old, ms)
		pod := f.member(old, podAt{group: 3}, evicted())
		f.observe(restart, pod)
		require.NoError(t, f.reconcile())
		require.Equal(t, []string{pod.Name}, f.podWrites("delete"))
		require.NoError(t, f.podsInformer.GetIndexer().Delete(pod))
		f.deletePod(pod)
		require.NoError(t, f.reconcile())
		s := f.status()
		require.Zero(t, s.Replicas)
		require.Zero(t, s.AvailableReplicas)
		require.Zero(t, s.UpdatedReplicas)
		require.Equal(t, ms.Generation, s.ObservedGeneration)
		require.Empty(t, f.podWrites("create"))
	})
}

// The controller always sets the Role and Role ID labels, but the identity check
// accepts a Pod without a Role ID. A failed Pod whose labels were changed must
// not be recorded with an empty Role ID, which would create an extra Pod.
func TestRecoveryRestartIncompleteFailedIdentity(t *testing.T) {
	for _, tc := range []string{"missing_role_id", "empty_role_parent"} {
		t.Run(tc, func(t *testing.T) {
			ms := restartWorkload()
			f := newRestartFixture(t, ms, ms)
			pod := f.member(ms, podAt{}, evicted()).DeepCopy()
			if tc == "missing_role_id" {
				delete(pod.Labels, api.RoleIDKey)
			} else {
				delete(pod.Labels, api.RoleLabelKey)
				pod.Labels[api.RoleIDKey] = "-0"
			}
			f.update(pod)
			f.observe(true)
			require.Equal(t, datastore.ServingGroupNotFound, f.store.GetServingGroupStatus(utils.GetNamespaceName(ms), "llm-0"))
			_ = f.reconcile() // the existing Pod still blocks a replacement, as before
			pods, err := f.kube.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, pods.Items, 1, "no extra Pod may be created")
		})
	}
}

func TestRecoveryRestartRoleScaleDown(t *testing.T) {
	old := restartWorkload()
	old.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate}
	old.Spec.Template.Roles[0].Replicas = ptr.To[int32](2)
	ms := old.DeepCopy()
	ms.Generation++
	ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](1)
	forEachStart(t, func(t *testing.T, restart bool) {
		f := newRestartFixture(t, old, ms)
		ready := f.member(old, podAt{}, restartReady())
		failed := f.member(old, podAt{instance: 2}, crashLoop())
		f.observe(restart, ready, failed)
		require.NoError(t, f.reconcile())
		require.Equal(t, []string{failed.Name}, f.podWrites("delete"))
		require.Empty(t, f.podWrites("create"))
	})
}

// A raised partition can protect a Pod newer than the last completed baseline.
func TestRecoveryRestartProtectedIntermediateRevision(t *testing.T) {
	baseline := restartWorkload()
	applied := changedImage(baseline)
	ms := changedImage(applied)
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "image:v3"
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.ServingGroupRollingUpdate, RollingUpdateConfiguration: &api.RollingUpdateConfiguration{Partition: ptr.To(intstr.FromInt(1))}}
	forEachStart(t, func(t *testing.T, restart bool) {
		f := newRestartFixture(t, baseline, ms)
		recordTestRevision(t, f.kube, applied, utils.ModelServingRevision(applied))
		pod := f.member(applied, podAt{}, evicted())
		f.observe(restart, pod)
		require.NoError(t, f.reconcile())
		require.Empty(t, f.podWrites("create"))
		require.Empty(t, f.podWrites("delete"))
		rev, found := f.store.GetServingGroupRevision(utils.GetNamespaceName(ms), "llm-0")
		require.True(t, found)
		require.Equal(t, utils.ObjectRevision(pod), rev)
		s := f.status()
		require.EqualValues(t, 1, s.Replicas)
		require.Zero(t, s.UpdatedReplicas)
		require.Zero(t, s.AvailableReplicas)
		require.Equal(t, utils.ModelServingRevision(baseline), s.CurrentRevision)
		require.Equal(t, utils.ModelServingRevision(ms), s.UpdateRevision)
		require.Equal(t, ms.Generation, s.ObservedGeneration)
	})
}
