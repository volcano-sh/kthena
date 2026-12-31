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
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func newHashExecutionTest(t *testing.T, ms *api.ModelServing) (*ModelServingController, *kubefake.Clientset, *kthenafake.Clientset) {
	t.Helper()
	kube := kubefake.NewSimpleClientset()
	client := kthenafake.NewSimpleClientset(ms)
	c, err := NewModelServingController(kube, client, nil, apiextfake.NewSimpleClientset(), WithHashProtection(true, allowHashTest))
	require.NoError(t, err)
	t.Cleanup(c.workqueue.ShutDown)
	seq := 0
	kube.PrependReactor("create", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		seq++
		obj := a.(clienttesting.CreateAction).GetObject()
		obj.(metav1.Object).SetUID(types.UID(fmt.Sprint(seq)))
		if p, ok := obj.(*corev1.Pod); ok {
			setPodReady(p, true)
		}
		return false, nil, nil
	})
	return c, kube, client
}

func TestHashObservationErrorsSuppressWrites(t *testing.T) {
	for _, resource := range []string{"controllerrevisions", "pods", "services"} {
		t.Run(resource, func(t *testing.T) {
			ms := hashTestMS("d")
			c, kube, client := newHashExecutionTest(t, ms)
			block := true
			unavailable := errors.New("snapshot failed")
			kube.PrependReactor("list", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				return block, nil, unavailable
			})
			assertReadOnly := func() {
				kube.ClearActions()
				client.ClearActions()
				require.ErrorIs(t, c.reconcileHash(t.Context(), ms), unavailable)
				for _, action := range append(kube.Actions(), client.Actions()...) {
					require.Contains(t, []string{"get", "list"}, action.GetVerb())
				}
			}
			assertReadOnly() // no Bind
			block = false
			for range 6 {
				require.NoError(t, c.reconcileHash(t.Context(), ms))
			}
			block = true
			assertReadOnly() // no speculative status, deletes or history GC
		})
	}
}

func TestHashLostLastMemberDuringRollout(t *testing.T) {
	for _, strategy := range []api.RolloutStrategyType{api.ServingGroupRollingUpdate, api.RoleRollingUpdate} {
		for _, policy := range []api.RecoveryPolicy{api.NoneRestartPolicy, api.RoleRecreate} {
			t.Run(string(strategy)+"/"+string(policy), func(t *testing.T) {
				ms := hashTestMS("d")
				ms.Spec.RolloutStrategy.Type, ms.Spec.RecoveryPolicy = strategy, policy
				c, kube, client := newHashExecutionTest(t, ms)
				ctx := t.Context()
				pods := kube.CoreV1().Pods(ms.Namespace)
				owners := client.WorkloadV1alpha1().ModelServings(ms.Namespace)
				for range 6 {
					require.NoError(t, c.reconcileHash(ctx, ms))
				}
				ms, err := owners.Get(ctx, ms.Name, metav1.GetOptions{})
				require.NoError(t, err)
				require.NotEmpty(t, ms.Status.CurrentRevision)
				list, err := pods.List(ctx, metav1.ListOptions{})
				require.NoError(t, err)
				require.Len(t, list.Items, 1)
				before := list.Items[0]
				require.NoError(t, pods.Delete(ctx, before.Name, metav1.DeleteOptions{}))
				ms.Generation++
				ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
				_, err = owners.Update(ctx, ms, metav1.UpdateOptions{})
				require.NoError(t, err)
				kube.ClearActions()
				for range 10 {
					require.NoError(t, c.reconcileHash(ctx, ms))
				}
				creates := 0
				for _, action := range kube.Actions() {
					if action.Matches("create", "pods") {
						creates++
						p := action.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
						require.Equal(t, "b", p.Spec.Containers[0].Image)
						require.Equal(t, strategy == api.RoleRollingUpdate,
							p.Labels[api.GroupNameLabelKey] == before.Labels[api.GroupNameLabelKey])
					}
				}
				require.Equal(t, 1, creates)
				after, err := owners.Get(ctx, ms.Name, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, after.Status.CurrentRevision, after.Status.UpdateRevision)
				require.NotEqual(t, ms.Status.CurrentRevision, after.Status.CurrentRevision)
			})
		}
	}
}

func TestHashPendingBirthSurvivesReordering(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.Replicas = ptr.To[int32](3)
	ms.Spec.Template.Roles[0].WorkerReplicas = 1
	ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
	ms.Spec.Plugins = []api.PluginSpec{{Name: plugins.HeadlessServicePluginName, Type: api.PluginTypeBuiltIn}}
	c, kube, _ := newHashExecutionTest(t, ms)
	ctx := t.Context()
	attempts := 0
	var rejected string
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		p := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
		if attempts == 3 {
			rejected = p.Name
			return true, nil, apierrors.NewTooManyRequests("retry", 1)
		}
		return false, nil, nil
	})
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.True(t, apierrors.IsTooManyRequests(c.reconcileHash(ctx, ms)))
	require.NotEmpty(t, rejected)
	for range 10 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	pods, err := kube.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, pods.Items, 6)
	require.Equal(t, 7, attempts)
	_, err = kube.CoreV1().Pods(ms.Namespace).Get(ctx, rejected, metav1.GetOptions{})
	require.NoError(t, err)
	services, err := kube.CoreV1().Services(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, services.Items, 6)
	for _, action := range kube.Actions() {
		require.False(t, action.Matches("delete", "services"), "retry must reuse the original Service pair")
	}
}

func TestHashQueueChangeCancelsUnsentWrites(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.Template.Roles[0].WorkerReplicas = 2
	ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
	c, kube, client := newHashExecutionTest(t, ms)
	ctx := t.Context()
	require.NoError(t, c.reconcileHash(ctx, ms))
	updated := ms.DeepCopy()
	updated.Annotations = map[string]string{scheduling.QueueNameAnnotationKey: "changed"}
	num := 0
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		num++
		if num == 1 {
			c.updateModelServing(ms, updated)
		}
		return false, nil, nil
	})
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.Equal(t, 1, num)
	st, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	require.Equal(t, rootScale, st.(*hashState).lastClass)
	_, err := client.WorkloadV1alpha1().ModelServings(ms.Namespace).Update(ctx, updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	r := &hashRound{ModelServingController: c, state: st.(*hashState), ctx: ctx, ms: ms}
	require.ErrorContains(t, r.stillCurrent(), "changed during reconciliation")
	for range 6 {
		require.NoError(t, c.reconcileHash(ctx, updated))
	}
	require.Equal(t, 3, num)
}

func TestHashCleanupReadBudget(t *testing.T) {
	ms := hashTestMS("d")
	c, kube, _ := newHashExecutionTest(t, ms)
	r := hashRound{ctx: t.Context(), state: &hashState{}, ms: ms, ModelServingController: c, now: time.Now(), aux: hashAuxiliary{allowed: map[types.UID]string{}}}
	services := map[string]*corev1.Service{}
	for i := range hashMaxReads + 1 {
		s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint(i), Namespace: ms.Namespace, UID: types.UID(fmt.Sprint(i))}}
		services[s.Name] = s
		r.aux.allowed[s.UID] = groupScope(s.Name)
		r.recordCleanup(s, nil)
	}
	r.now = r.now.Add(hashWatchFallback)
	for i := 0; i < 3; i++ {
		r.reads = 0
		kube.ClearActions()
		require.NoError(t, r.checkCleanup(services, nil))
		require.LessOrEqual(t, len(kube.Actions()), hashMaxReads/2)
		require.NotEmpty(t, kube.Actions())
		require.Equal(t, len(services), len(r.state.retiringEpochs))
	}
	require.Empty(t, r.state.cleaning)
	require.Empty(t, services)
}

func TestHashCleanupReadErrorRetainsSeal(t *testing.T) {
	ms := hashTestMS("d")
	c, kube, _ := newHashExecutionTest(t, ms)
	key := roleScope("g", "r")
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ms.Namespace, Name: "svc", UID: "uid", DeletionTimestamp: &metav1.Time{Time: time.Now()}}}
	r := hashRound{ctx: t.Context(), ModelServingController: c, ms: ms, now: time.Now(), state: &hashState{}, aux: hashAuxiliary{allowed: map[types.UID]string{s.UID: key}}}
	r.recordCleanup(s, nil)
	r.now = r.now.Add(hashWatchFallback)
	broken := true
	kube.PrependReactor("get", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
		if broken {
			return true, nil, errors.New("unavailable")
		}
		return true, s, nil
	})
	services := map[string]*corev1.Service{s.Name: s}
	require.ErrorContains(t, r.checkCleanup(services, nil), "unavailable")
	require.Len(t, r.state.cleaning, 1)
	// The next Pod observation is earlier than auxiliary readback.
	r.reconcileRetiringEpochs()
	late := hashUnit{pods: []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{UID: "late"}}}}
	r.projectUnit(key, "role", &late, unitSignals{ready: true})
	require.Equal(t, unitSealGuard, late.state)
	broken = false
	require.NoError(t, r.checkCleanup(services, nil))
	require.Contains(t, r.state.retiringEpochs, key)
	require.NoError(t, r.checkCleanup(nil, nil))
	next := hashUnit{pods: late.pods}
	r.projectUnit(key, "role", &next, unitSignals{ready: true})
	require.Equal(t, unitReady, next.state)
	require.Greater(t, next.epoch, late.epoch)
}

func TestHashLateCallerDoesNotBlockSealedCohort(t *testing.T) {
	ms := hashTestMS("f", "d")
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{Dependencies: []api.RoleRolloutDependency{{Role: "f", DependsOn: []string{"d"}}}}}
	d := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "old-d", Labels: map[string]string{api.RoleLabelKey: "d"}}}
	late := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "late-f", Labels: map[string]string{api.RoleLabelKey: "f"}}}
	d.Annotations = map[string]string{api.HashDeletionAnnotationKey: hashMarker(ms, d, "group")}
	g := &hashGroup{hashUnit: hashUnit{id: "g", pods: []*corev1.Pod{late, d}}}
	r := hashRound{ctx: t.Context(), ModelServingController: &ModelServingController{}, ms: ms, state: &hashState{members: map[types.UID]hashMember{late.UID: {}, d.UID: {}}}, groups: []*hashGroup{g}}
	key := groupScope(g.id)
	r.commitSeal(key, map[types.UID]string{d.UID: d.Annotations[api.HashDeletionAnnotationKey], "old-f": "original"})
	r.reconcileRetiringEpochs()
	r.projectUnit(key, "group", &g.hashUnit, unitSignals{ready: true})
	require.Equal(t, unitSealGuard, g.state)
	require.NoError(t, r.collectCandidates())
	require.Len(t, r.candidates, 1)
	require.Same(t, d, r.candidates[0].pod)
	require.Equal(t, resumeExit, r.candidates[0].op)
	delete(r.state.members, d.UID)
	r.reconcileRetiringEpochs()
	next := hashUnit{id: g.id, pods: []*corev1.Pod{late}}
	r.projectUnit(key, "group", &next, unitSignals{incomplete: true})
	require.Equal(t, unitBuild, next.state)
	require.Greater(t, next.epoch, g.epoch)
	require.Empty(t, r.state.sealed[late.UID])
}

func TestHashTruncationDoesNotBypassRateLimit(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.Replicas = ptr.To[int32](hashMaxActions + 1)
	c, kube, client := newHashExecutionTest(t, ms)
	ctx := t.Context()
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	pods := kube.CoreV1().Pods(ms.Namespace)
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, hashMaxActions+1)
	for i := range list.Items {
		p := &list.Items[i]
		require.Equal(t, string(ms.UID), p.Labels[api.ScaleRepresentativeLabelKey])
		delete(p.Labels, api.ScaleRepresentativeLabelKey)
		_, err := pods.Update(ctx, p, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	// A new controller starts without this key on its queue. The first
	// request of a truncated plan fails before it can earn a watch event.
	retry, err := NewModelServingController(kube, client, nil, apiextfake.NewSimpleClientset(), WithHashProtection(true, allowHashTest))
	require.NoError(t, err)
	t.Cleanup(retry.workqueue.ShutDown)
	num := 0
	kube.PrependReactor("patch", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		num++
		return true, nil, apierrors.NewTooManyRequests("blocked", 1)
	})
	require.True(t, apierrors.IsTooManyRequests(retry.reconcileHash(ctx, ms)))
	require.Equal(t, 1, num)
	require.Zero(t, retry.workqueue.Len(), "only the worker may requeue the failure with backoff")
}

func TestHashDormantAndTemplateChangeInOneUpdate(t *testing.T) {
	ms := hashTestMS("decode", "prefill")
	c, kube, client := newHashExecutionTest(t, ms)
	ctx := t.Context()
	owners := client.WorkloadV1alpha1().ModelServings(ms.Namespace)
	settle := func() *api.ModelServing {
		t.Helper()
		for range 12 {
			require.NoError(t, c.reconcileHash(ctx, ms))
		}
		current, err := owners.Get(ctx, ms.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotEmpty(t, current.Status.CurrentRevision)
		require.Equal(t, current.Status.CurrentRevision, current.Status.UpdateRevision)
		require.Equal(t, int32(1), current.Status.AvailableReplicas)
		return current
	}
	ms = settle()
	beforePods, err := kube.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	prefillPods := map[string]bool{}
	for _, p := range beforePods.Items {
		if p.Labels[api.RoleLabelKey] == "prefill" {
			prefillPods[p.Name] = true
		}
	}
	require.NotEmpty(t, prefillPods)
	original := ms.Status.CurrentRevision
	ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](0)
	ms.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = "b"
	ms.Generation++
	_, err = owners.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	kube.ClearActions()
	ms = settle()
	require.NotEqual(t, original, ms.Status.CurrentRevision)
	for _, a := range kube.Actions() {
		require.False(t, a.Matches("create", "pods"))
		if a.Matches("delete", "pods") {
			require.True(t, prefillPods[a.(clienttesting.DeleteAction).GetName()])
		}
	}
	ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](1)
	ms.Generation++
	_, err = owners.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	settle()
	created := 0
	for _, a := range kube.Actions() {
		if a.Matches("create", "pods") {
			p := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
			require.Equal(t, "b", p.Spec.Containers[0].Image)
			created++
		}
	}
	require.Equal(t, 1, created)
}
func TestHashDisabledRecoveryDoesNotKeepAReplacedSlot(t *testing.T) {
	ms := hashTestMS("d", "f")
	ms.Spec.RecoveryPolicy = api.ServingGroupRecreate
	ms.Spec.Template.RestartGracePeriodSeconds = ptr.To[int64](-1)
	c, kube, client := newHashExecutionTest(t, ms)
	ctx := t.Context()
	pods := kube.CoreV1().Pods(ms.Namespace)
	for range 7 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	require.NoError(t, pods.Delete(ctx, list.Items[0].Name, metav1.DeleteOptions{}))
	for range 6 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	st, _ := c.hashStates.Load(ms.UID)
	require.Empty(t, st.(*hashState).losses)
	owners := client.WorkloadV1alpha1().ModelServings(ms.Namespace)
	ms, err = owners.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	ms.Spec.RolloutStrategy.UpdateMethod = api.InPlaceUpdateMethod
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
	ms.Generation++
	_, err = owners.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	kube.ClearActions()
	for range 5 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	for _, action := range kube.Actions() {
		require.False(t, action.Matches("create", "pods"), "a replaced slot must not appear in frozen demand")
	}
	require.NotEmpty(t, st.(*hashState).patches)
	for _, scope := range st.(*hashState).patches {
		require.Equal(t, map[string]int{"d": 1, "f": 1}, scope.counts)
	}
}

func TestHashDeletingOwnerDoesNotRestoreOldState(t *testing.T) {
	ms := hashTestMS("d")
	c, kube, _ := newHashExecutionTest(t, ms)
	c.validateHash = func(owner *api.ModelServing) utils.HashValidation {
		c.deleteModelServing(owner)
		return allowHashTest(owner)
	}
	require.NoError(t, c.reconcileHash(t.Context(), ms))
	_, found := c.hashStates.Load(ms.UID)
	require.False(t, found)
	require.Empty(t, kube.Actions())
}

func TestHashMissingWatchAcrossRounds(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.RecoveryPolicy = api.ServingGroupRecreate
	ms.Spec.Template.Roles[0].WorkerReplicas = 1
	ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
	ms.Spec.Plugins = []api.PluginSpec{{Name: plugins.HeadlessServicePluginName, Type: api.PluginTypeBuiltIn}}
	c, kube, client := newHashExecutionTest(t, ms)
	// The first list succeeds but no watch changes are delivered. The
	// authority remains readable while all three indexers stay empty.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	kube.PrependWatchReactor("controllerrevisions", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, watch.NewRaceFreeFake(), nil
	})
	go c.revisionsInformer.RunWithContext(ctx)
	require.Eventually(t, c.revisionsInformer.HasSynced, 5*time.Second, time.Millisecond)
	c.initialSync.Store(true)
	kube.ClearActions()
	require.NoError(t, c.reconcileHash(ctx, ms))
	value, _ := c.hashStates.Load(ms.UID)
	state := value.(*hashState)
	for range 9 {
		for _, receipt := range state.inFlight {
			receipt.recheck = time.Now().Add(-time.Second)
		}
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	owner, err := client.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, owner.Status.CurrentRevision)
	require.Equal(t, int32(1), owner.Status.AvailableReplicas)
	require.Empty(t, state.losses)
	require.Empty(t, state.inFlight)
	created := map[string]int{}
	for _, a := range kube.Actions() {
		if a.GetVerb() == "create" {
			created[a.GetResource().Resource]++
		}
		require.NotEqual(t, "delete", a.GetVerb())
	}
	require.Equal(t, map[string]int{"pods": 2, "services": 2, "controllerrevisions": 1}, created)
	// A later successful relist must restore the zero-LIST fast path.
	pods, err := kube.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for i := range pods.Items {
		require.NoError(t, c.podsInformer.GetIndexer().Add(&pods.Items[i]))
	}
	services, err := kube.CoreV1().Services(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for i := range services.Items {
		require.NoError(t, c.servicesInformer.GetIndexer().Add(&services.Items[i]))
	}
	history, err := kube.AppsV1().ControllerRevisions(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for i := range history.Items {
		require.NoError(t, c.revisionsInformer.GetIndexer().Add(&history.Items[i]))
	}
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.Empty(t, state.stalePods)
	require.False(t, state.refreshAux)
	require.False(t, state.refreshHistory)
	kube.ClearActions()
	client.ClearActions()
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.Empty(t, kube.Actions())
	require.Len(t, client.Actions(), 1)
}

func TestHashHistoryGCDefersToRoleAndPropagatesErrors(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.RolloutStrategy.Type = api.RoleRollingUpdate
	c, kube, _ := newHashExecutionTest(t, ms)
	g := &hashGroup{hashUnit: hashUnit{id: "g", ready: true}, pools: map[string]*hashPool{}}
	p := &hashPool{n: 1, stable: "A", target: "B", surge: 1}
	p.add(&hashUnit{id: "a", version: hashStable, ready: true})
	g.pools["d"] = p
	r := &hashRound{ctx: t.Context(), ms: ms, ModelServingController: c, roleMode: true, state: &hashState{}, pool: hashPool{n: 1}, groups: []*hashGroup{g}, fates: map[string]hashFate{"g": fateRetained}, aux: hashAuxiliary{historyTail: true}}
	r.pool.add(&g.hashUnit)
	require.NoError(t, r.collectCandidates())
	require.Equal(t, rootRoll, r.chooseRootClass())
	data, err := utils.BuildRevisionData(ms)
	require.NoError(t, err)
	_, _, err = utils.RecordModelServingRevision(r.ctx, kube, ms, data)
	require.NoError(t, err)
	kube.PrependReactor("delete", "controllerrevisions", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "controllerrevisions"}, a.(clienttesting.DeleteAction).GetName(), errors.New("blocked"))
	})
	require.True(t, apierrors.IsForbidden(r.cleanupHistory(ms)))
}

func TestHashBatchRetainsProviderForNewCaller(t *testing.T) {
	a := hashTestMS("f", "d")
	a.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{
		MaxSkew: ptr.To(intstr.FromString("100%")), Dependencies: []api.RoleRolloutDependency{{Role: "f", DependsOn: []string{"d"}}},
	}}
	b := a.DeepCopy()
	b.Status.CurrentRevision = "A"
	for i := range b.Spec.Template.Roles {
		b.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = "b"
	}
	g := &hashGroup{hashUnit: hashUnit{id: "g"}, name: "g", pools: map[string]*hashPool{}}
	r := &hashRound{ms: b, ModelServingController: &ModelServingController{}, target: "B", roleMode: true, state: &hashState{}, roles: &roleRolloutPolicy{enabled: true}, workloads: map[string]*api.ModelServing{"A": a, "B": b}, comparisons: map[[3]string]bool{}}
	for _, name := range []string{"f", "d"} {
		g.pools[name] = &hashPool{n: 2, partition: 1, surge: 1, unavailable: 1, stable: "A", target: "B"}
	}
	add := func(role, rev string, reserved bool) {
		x := &hashReplica{hashUnit: hashUnit{id: fmt.Sprint(len(g.instances)), ready: !reserved, reserved: reserved}, role: role, revision: rev}
		if rev == "A" {
			x.version = hashStable
		}
		g.instances = append(g.instances, x)
		g.pools[role].add(&x.hashUnit)
	}
	add("f", "A", false)
	add("f", "A", false)
	add("d", "A", false)
	add("d", "B", false)
	add("d", "B", true)
	require.NoError(t, r.coordinate(g))
	for _, name := range []string{"d", "f"} {
		require.NoError(t, r.collectPool(g, name, g.pools[name]))
	}
	require.Len(t, r.candidates, 2)
	class, plan, err := r.selectBatch()
	require.NoError(t, err)
	require.Equal(t, rootRoll, class)
	require.Len(t, plan, 1)
	require.Equal(t, createReplica, plan[0].op)
	require.Equal(t, "f", plan[0].role)
}

func TestHashIndependentPromotionPrecedesSiblingFailure(t *testing.T) {
	ms := hashTestMS("d", "f", "same")
	ms.Spec.RolloutStrategy.Type = api.RoleRollingUpdate
	ctx := t.Context()
	c, kube, owner := newHashExecutionTest(t, ms)
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	for range 10 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	a := ms.Status.CurrentRevision
	require.NotEmpty(t, a)
	for i := range 2 {
		ms.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = "b"
	}
	ms.Spec.Template.Roles[1].Partition = ptr.To(intstr.FromInt32(1))
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	// Lower f's partition just as the new d first becomes Ready. Every
	// attempt to replace f will fail from now on.
	found := false
	for range 15 {
		require.NoError(t, c.reconcileHash(ctx, ms))
		pods, err := kube.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		for _, pod := range pods.Items {
			if utils.GetRoleName(&pod) == "d" && pod.Spec.Containers[0].Image == "b" {
				found = true
			}
		}
		if found {
			break
		}
	}
	require.True(t, found)
	ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, ms.Status.RoleCurrentRevisions, "an equivalent Role needs no extra pointer")
	ms.Spec.Template.Roles[1].Partition = nil
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	fail := apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "f", errors.New("stale"))
	kube.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, fail
	})
	kube.ClearActions()
	require.NoError(t, c.reconcileHash(ctx, ms))
	updated, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, a, updated.Status.CurrentRevision)
	require.NotEqual(t, a, updated.Status.UpdateRevision)
	require.Equal(t, map[string]string{"d": updated.Status.UpdateRevision}, updated.Status.RoleCurrentRevisions)
	for _, a := range kube.Actions() {
		require.Contains(t, []string{"get", "list"}, a.GetVerb(), "a metadata commit is its own round")
	}
	require.ErrorIs(t, c.reconcileHash(ctx, ms), fail)
}

func TestHashReadFailureRotatesIndependentRepairs(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.Replicas = ptr.To[int32](2)
	ms.Spec.Template.Roles[0].WorkerReplicas = 1
	ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
	ms.Spec.Plugins = []api.PluginSpec{{Name: plugins.HeadlessServicePluginName, Type: api.PluginTypeBuiltIn}}
	ctx := t.Context()
	c, kube, owner := newHashExecutionTest(t, ms)
	for range 10 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	svc := kube.CoreV1().Services(ms.Namespace)
	list, err := svc.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 4)
	for _, item := range list.Items {
		require.NoError(t, svc.Delete(ctx, item.Name, metav1.DeleteOptions{}))
	}
	first := ""
	stop := errors.New("blocked lookup")
	kube.PrependReactor("get", "services", func(a clienttesting.Action) (bool, runtime.Object, error) {
		name := a.(clienttesting.GetAction).GetName()
		if first == "" {
			first = name
		}
		return name == first, nil, stop
	})
	owner.ClearActions()
	require.ErrorContains(t, c.reconcileHash(ctx, ms), stop.Error())
	for _, a := range owner.Actions() {
		require.NotEqual(t, "status", a.GetSubresource(), "failed reads cannot advance status")
	}
	require.ErrorContains(t, c.reconcileHash(ctx, ms), stop.Error())
	list, err = svc.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2, "a read failure before any write cannot pin the first group")
}

func TestHashDoubtfulMarkHoldsParent(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.RolloutStrategy.Type = api.RoleRollingUpdate
	ctx := t.Context()
	c, kube, owner := newHashExecutionTest(t, ms)
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	pods := kube.CoreV1().Pods(ms.Namespace)
	for range 6 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	p := list.Items[0].DeepCopy()
	gid, ok := utils.HashGroupID(ms.Name, p.Labels[api.GroupNameLabelKey])
	require.True(t, ok)
	rid := utils.GetRoleID(p)
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	kube.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.PatchAction).GetName() != p.Name || p.Annotations[api.HashDeletionAnnotationKey] != "" {
			return false, nil, nil
		}
		p.Annotations = map[string]string{api.HashDeletionAnnotationKey: hashMarker(ms, p, "role")}
		err := kube.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), p, p.Namespace)
		require.NoError(t, err)
		return true, nil, context.DeadlineExceeded
	})
	require.NoError(t, c.reconcileHash(ctx, ms)) // Bind B.
	require.ErrorIs(t, c.reconcileHash(ctx, ms), context.DeadlineExceeded)
	loaded, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	s := loaded.(*hashState)
	require.Empty(t, s.grants)
	require.Empty(t, s.sealed)
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.NotEmpty(t, s.anchors[gid])
	require.Equal(t, s.grants[gid+"/d"].revision, s.anchors[gid])
	require.NotEmpty(t, s.grants)
	for range 10 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err = pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	require.Equal(t, utils.HashGroupName(ms.Name, gid), list.Items[0].Labels[api.GroupNameLabelKey])
	require.NotEqual(t, rid, utils.GetRoleID(&list.Items[0]))
	require.NotEqual(t, p.UID, list.Items[0].UID)
	require.Equal(t, "b", list.Items[0].Spec.Containers[0].Image)
	require.Empty(t, s.grants)
}

func TestHashTerminatingRankDoesNotStarveSurge(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.Replicas = ptr.To[int32](2)
	ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &api.RollingUpdateConfiguration{
		MaxUnavailable: ptr.To(intstr.FromInt32(0)), MaxSurge: ptr.To(intstr.FromInt32(1)),
	}
	ctx := t.Context()
	c, kube, owner := newHashExecutionTest(t, ms)
	pods := kube.CoreV1().Pods(ms.Namespace)
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	p := list.Items[0].DeepCopy()
	p.DeletionTimestamp = ptr.To(metav1.Now())
	p.Finalizers = []string{"test/hold"}
	_, err = pods.Update(ctx, p, metav1.UpdateOptions{})
	require.NoError(t, err)
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	for range 6 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err = pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 3)
	updated := 0
	for _, pod := range list.Items {
		if pod.Spec.Containers[0].Image == "b" {
			updated++
		}
	}
	require.Equal(t, 1, updated)
}

func TestHashPatchServiceRepair(t *testing.T) {
	for _, kind := range []api.RolloutStrategyType{api.ServingGroupRollingUpdate, api.RoleRollingUpdate} {
		t.Run(string(kind), func(t *testing.T) {
			ms := hashTestMS("d")
			ms.Spec.RolloutStrategy.Type = kind
			ms.Spec.RolloutStrategy.UpdateMethod = api.InPlaceUpdateMethod
			ms.Spec.RecoveryPolicy = api.NoneRestartPolicy
			ms.Spec.Template.Roles[0].WorkerReplicas = 1
			ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
			ms.Spec.Plugins = []api.PluginSpec{{Name: plugins.HeadlessServicePluginName, Type: api.PluginTypeBuiltIn}}
			ctx := t.Context()
			c, kube, owner := newHashExecutionTest(t, ms)
			pods := kube.CoreV1().Pods(ms.Namespace)
			svc := kube.CoreV1().Services(ms.Namespace)
			roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
			for range 8 {
				require.NoError(t, c.reconcileHash(ctx, ms))
			}
			ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
			require.NoError(t, err)
			ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
			ms.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "b"
			ms.Generation++
			_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
			require.NoError(t, err)
			// Headless currently falls back to Recreate for new updates.
			// Inject a previously committed patch to test takeover only.
			data, err := utils.BuildRevisionData(ms)
			require.NoError(t, err)
			rev, _, err := utils.RecordModelServingRevision(ctx, kube, ms, data)
			require.NoError(t, err)
			list, err := pods.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, list.Items, 2)
			for i := range list.Items {
				p := &list.Items[i]
				setPodReady(p, false)
				_, err = pods.Update(ctx, p, metav1.UpdateOptions{})
				require.NoError(t, err)
				_, err = inplace.StartScoped(ctx, kube, p, map[string]string{"model": "b"}, utils.ObjectRevision(rev), time.Now(), kind == api.ServingGroupRollingUpdate)
				require.NoError(t, err)
			}
			services, err := svc.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, services.Items, 2)
			lost := services.Items[0]
			require.NoError(t, svc.Delete(ctx, lost.Name, metav1.DeleteOptions{}))
			kube.ClearActions()
			for range 3 {
				require.NoError(t, c.reconcileHash(ctx, ms))
			}
			got, err := svc.Get(ctx, lost.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotEqual(t, lost.UID, got.UID)
			for _, a := range kube.Actions() {
				if a.GetResource().Resource == "pods" {
					require.Contains(t, []string{"get", "list"}, a.GetVerb(), "an auxiliary repair must not replace or patch an in-place member")
				}
			}
		})
	}
}

func TestHashLostOnlyGroupPatchMarker(t *testing.T) {
	ms := hashTestMS("d", "f")
	ms.Spec.RecoveryPolicy = api.NoneRestartPolicy
	ctx := t.Context()
	c, kube, owner := newHashExecutionTest(t, ms)
	pods := kube.CoreV1().Pods(ms.Namespace)
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	original := ms.Status.CurrentRevision
	for i := range ms.Spec.Template.Roles {
		ms.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = "b"
	}
	// This partition retains the old group after the sole marker disappears.
	ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &api.RollingUpdateConfiguration{Partition: ptr.To(intstr.FromInt32(1))}
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	data, err := utils.BuildRevisionData(ms)
	require.NoError(t, err)
	rev, _, err := utils.RecordModelServingRevision(ctx, kube, ms, data)
	require.NoError(t, err)
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	first, other := &list.Items[0], &list.Items[1]
	if first.Labels[api.ScaleRepresentativeLabelKey] == "" {
		first, other = other, first
	}
	require.Equal(t, string(ms.UID), first.Labels[api.ScaleRepresentativeLabelKey])
	_, err = inplace.StartScoped(ctx, kube, first, map[string]string{"model": "b"}, utils.ObjectRevision(rev), time.Now(), true)
	require.NoError(t, err)
	st := &hashState{losses: map[string]hashMember{}, anchors: map[string]string{}, sealed: map[types.UID]string{}}
	project := func() *hashRound {
		r := &hashRound{ctx: ctx, now: time.Now(), ms: ms, ModelServingController: c, state: st, history: c.revisionHistory(ctx, ms),
			workloads: map[string]*api.ModelServing{}, comparisons: map[[3]string]bool{}}
		bind, err := r.inspectRevisions()
		require.NoError(t, err)
		require.False(t, bind)
		require.NoError(t, r.project())
		require.Len(t, r.groups, 1)
		require.NoError(t, r.groups[0].guard)
		return r
	}
	firstRound := project()
	require.Equal(t, unitPatch, firstRound.groups[0].state)
	require.NoError(t, pods.Delete(ctx, first.Name, metav1.DeleteOptions{}))
	r := project()
	g := r.groups[0]
	require.Equal(t, original, g.revision)
	for _, x := range g.instances {
		require.Equal(t, original, x.revision)
	}
	r.fates = r.classifyFates()
	require.NoError(t, r.collectCandidates())
	class, plan, err := r.selectBatch()
	require.NoError(t, err)
	require.Equal(t, rootBind, class)
	require.Len(t, plan, 1)
	require.Equal(t, setRepresentative, plan[0].op)
	require.NoError(t, r.executeBatch(class, plan))
	r = project()
	r.fates = r.classifyFates()
	require.NoError(t, r.collectCandidates())
	class, plan, err = r.selectBatch()
	require.NoError(t, err)
	require.Equal(t, rootRepair, class)
	require.NoError(t, r.executeBatch(class, plan))
	sibling, err := pods.Get(ctx, other.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, other.UID, sibling.UID)
	restored, err := pods.Get(ctx, first.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, original, utils.ObjectRevision(restored))
	require.NotEqual(t, first.UID, restored.UID)
}

func TestHashReservedFaultedRoleSkipsRefill(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.RecoveryPolicy = api.RoleRecreate
	ms.Spec.Template.Roles[0].WorkerReplicas = 1
	ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
	c, _, _ := newHashExecutionTest(t, ms)

	x := &hashReplica{
		hashUnit: hashUnit{id: "r1", reserved: true, fault: true},
		role:     "d",
		revision: "A",
		ranks:    map[int]*corev1.Pod{0: {}},
	}
	g := &hashGroup{
		hashUnit:  hashUnit{id: "g1"},
		name:      utils.HashGroupName(ms.Name, "g1"),
		revision:  "A",
		instances: []*hashReplica{x},
		pools:     map[string]*hashPool{"d": {n: 1, stable: "A", target: "A"}},
	}
	g.pools["d"].add(&x.hashUnit)
	r := &hashRound{
		ctx:                    t.Context(),
		ms:                     ms,
		ModelServingController: c,
		state:                  &hashState{},
		pool:                   hashPool{n: 1, stable: "A", target: "A"},
		groups:                 []*hashGroup{g},
		fates:                  map[string]hashFate{"g1": fateRetained},
		workloads:              map[string]*api.ModelServing{"A": ms},
		comparisons:            map[[3]string]bool{},
	}
	r.pool.add(&g.hashUnit)
	require.NoError(t, r.collectCandidates())
	for _, cand := range r.candidates {
		require.NotEqual(t, ensureReplica, cand.op, "faulted reserved instance under RoleRecreate must wait rather than refill")
	}
}

func TestHashScaleUpProceedsWithPendingAuxCleanup(t *testing.T) {
	ms := hashTestMS("d")
	c, _, _ := newHashExecutionTest(t, ms)
	r := &hashRound{
		ctx:                    t.Context(),
		ms:                     ms,
		ModelServingController: c,
		target:                 "A",
		state:                  &hashState{},
		pool:                   hashPool{n: 1, stable: "A", target: "A"},
		workloads:              map[string]*api.ModelServing{"A": ms},
		comparisons:            map[[3]string]bool{},
		aux: hashAuxiliary{
			serviceTail:    true,
			observedGroups: map[string]bool{"oldgroup": true},
			observedRoles:  map[string]bool{"oldrole1": true},
		},
	}
	require.NoError(t, r.collectPool(nil, "", &r.pool))
	require.Len(t, r.candidates, 1)
	require.Equal(t, createReplica, r.candidates[0].op)
	require.NotNil(t, r.candidates[0].birth)
	require.NotEqual(t, "oldgroup", r.candidates[0].birth.gid)
	require.NotEqual(t, "oldrole1", r.candidates[0].birth.rid)
}

func TestHashRepresentativePrefersReadyOverUnreadyIncumbent(t *testing.T) {
	ms := hashTestMS("d")
	ms.UID = "ms-uid"
	unreadyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "unready-entry",
			Labels: map[string]string{api.ScaleRepresentativeLabelKey: string(ms.UID)},
		},
	}
	readyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-entry"},
	}
	g := &hashGroup{
		pods: []*corev1.Pod{unreadyPod, readyPod},
		instances: []*hashReplica{
			{hashUnit: hashUnit{id: "a", ready: false}, role: "d", ranks: map[int]*corev1.Pod{0: unreadyPod}},
			{hashUnit: hashUnit{id: "b", ready: true}, role: "d", ranks: map[int]*corev1.Pod{0: readyPod}},
		},
	}
	r := &hashRound{ms: ms}
	pod, val := r.representative(g)
	require.Equal(t, unreadyPod, pod, "must remove stale representative label from unready incumbent first")
	require.Nil(t, val)

	// When no Ready alternative exists, retain the unready incumbent without thrashing.
	gOnlyUnready := &hashGroup{
		pods: []*corev1.Pod{unreadyPod},
		instances: []*hashReplica{
			{hashUnit: hashUnit{id: "a", ready: false}, role: "d", ranks: map[int]*corev1.Pod{0: unreadyPod}},
		},
	}
	pod, val = r.representative(gOnlyUnready)
	require.Nil(t, pod)
	require.Nil(t, val)
}

func TestHashTerminatingHistoryDoesNotStarveGC(t *testing.T) {
	ms := hashTestMS("d")
	c, kube, _ := newHashExecutionTest(t, ms)
	owner := *metav1.NewControllerRef(ms, api.ModelServingKind)
	cr := func(name string) appsv1.ControllerRevision {
		return appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{
			Namespace: ms.Namespace, Name: name, UID: types.UID(name), OwnerReferences: []metav1.OwnerReference{owner},
			Labels: map[string]string{utils.ControllerRevisionLabelKey: ms.Name},
		}}
	}
	first, next := cr("first"), cr("next")
	first.DeletionTimestamp = ptr.To(metav1.Now())
	first.Finalizers = []string{"test/hold"}
	kube.PrependReactor("list", "controllerrevisions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &appsv1.ControllerRevisionList{Items: []appsv1.ControllerRevision{first, next}}, nil
	})
	r := &hashRound{ms: ms, state: &hashState{}, ModelServingController: c, aux: hashAuxiliary{allowed: map[types.UID]string{next.UID: "history"}}}
	r.ctx = utils.WithHashRequestGuard(t.Context(), utils.HashRequestGuard{Allow: r.guardRequest})
	require.NoError(t, r.executeBatch(rootResume, []hashCandidate{{op: cleanupHistory}}))
	require.False(t, r.truncated)
	require.Equal(t, 1, r.writes)
	deletes := 0
	for _, a := range kube.Actions() {
		if a.Matches("delete", "controllerrevisions") {
			deletes++
			require.Equal(t, next.Name, a.(clienttesting.DeleteAction).GetName())
		}
	}
	require.Equal(t, 1, deletes)
}

func TestHashReservationMismatchForcesLiveTracker(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.RolloutStrategy.EvictionStrategy = &api.EvictionStrategySpec{}
	c, kube, _ := newHashExecutionTest(t, ms)
	c.trackersInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &corev1.ConfigMap{}, 0, nil)
	c.initialSync.Store(true)
	c.hashTrackerSnapshot = func(_ *api.ModelServing, cm *corev1.ConfigMap, now time.Time) (func(*corev1.Pod) bool, time.Time, error) {
		return func(*corev1.Pod) bool { return cm.Data["held"] == "true" }, now.Add(time.Minute), nil
	}
	r := &hashRound{ctx: t.Context(), now: time.Now(), ms: ms, ModelServingController: c, state: &hashState{refreshReservations: true}}
	current, err := kube.CoreV1().ConfigMaps(ms.Namespace).Create(r.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: utils.HashTrackerName(ms.Name), Namespace: ms.Namespace, ResourceVersion: "2"}, Data: map[string]string{"held": "true"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	held, err := r.observeReservations()
	require.NoError(t, err)
	require.True(t, held(nil))
	require.Equal(t, r.now.Add(time.Minute), r.wakeup)
	require.True(t, r.state.refreshReservations)
	require.NoError(t, c.trackersInformer.GetIndexer().Add(current))
	held, err = r.observeReservations()
	require.NoError(t, err)
	require.True(t, held(nil))
	require.False(t, r.state.refreshReservations)
	kube.ClearActions()
	_, err = r.observeReservations()
	require.NoError(t, err)
	require.Empty(t, kube.Actions())
}

func TestHashLostAllRoleRanksUseCommittedRevision(t *testing.T) {
	for _, patched := range []int{0, 1} {
		t.Run(fmt.Sprintf("patched-rank-%d", patched), func(t *testing.T) {
			ms := hashTestMS("d")
			ms.Spec.RecoveryPolicy = api.NoneRestartPolicy
			ms.Spec.RolloutStrategy.Type = api.RoleRollingUpdate
			ms.Spec.Template.Roles[0].WorkerReplicas = 1
			ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
			c, _, _ := newHashExecutionTest(t, ms)
			gid, rid := utils.NewInstanceID(), utils.NewInstanceID()
			st := &hashState{members: map[types.UID]hashMember{}, anchors: map[string]string{}, losses: map[string]hashMember{}}
			for rank := range 2 {
				m := hashMember{gid: gid, rid: rid, role: "d", rank: rank, revision: "a"}
				if rank == patched {
					m.revision, m.inPlace = "b", true
				}
				st.members[types.UID(fmt.Sprint(rank))] = m
			}
			r := &hashRound{ctx: t.Context(), ms: ms, ModelServingController: c, state: st, target: "b", roleMode: true, pool: hashPool{n: 1}}
			require.NoError(t, r.observe())
			require.Len(t, r.groups, 1)
			g := r.groups[0]
			require.NoError(t, g.guard)
			require.Equal(t, gid, g.id)
			require.Len(t, g.instances, 1)
			require.Equal(t, rid, g.instances[0].id)
			require.Equal(t, "b", g.instances[0].revision)
			require.Equal(t, patched, st.losses[rid].rank)
		})
	}
}

func TestHashDoubtCannotTransferExitCredit(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("d")
	ms.Spec.Replicas = ptr.To[int32](2)
	c, kube, owner := newHashExecutionTest(t, ms)
	pods := kube.CoreV1().Pods(ms.Namespace)
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	ms.Spec.Replicas = ptr.To[int32](1)
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	var attempts []string
	kube.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		name := a.(clienttesting.PatchAction).GetName()
		attempts = append(attempts, name)
		switch len(attempts) {
		case 1:
			return true, nil, context.DeadlineExceeded
		case 2:
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, name, errors.New("retry lost"))
		default:
			return false, nil, nil
		}
	})
	require.ErrorIs(t, c.reconcileHash(ctx, ms), context.DeadlineExceeded)
	require.Len(t, attempts, 1)
	first := attempts[0]
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	for i := range list.Items {
		p := &list.Items[i]
		if p.Name != first {
			p.Annotations = map[string]string{PodDeletionCostAnnotation: "-100"}
			_, err = pods.Update(ctx, p, metav1.UpdateOptions{})
			require.NoError(t, err)
		}
	}
	loaded, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	st := loaded.(*hashState)
	st.inFlight[first].recheck = time.Time{}
	require.True(t, apierrors.IsConflict(c.reconcileHash(ctx, ms)))
	require.Equal(t, []string{first, first}, attempts)
	require.Contains(t, st.inFlight, first, "the conflict only rejects this retry")
	require.Empty(t, st.sealed)
	st.inFlight[first].recheck = time.Time{}
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.Equal(t, []string{first, first, first}, attempts)
	for range 6 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err = pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	require.NotEqual(t, first, list.Items[0].Name)
	require.Empty(t, st.inFlight)
}

func TestHashDoubtfulBirthReusesNameAfterCollision(t *testing.T) {
	ms := hashTestMS("d")
	ctx := t.Context()
	c, kube, _ := newHashExecutionTest(t, ms)
	var attempts []string
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		name := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod).Name
		attempts = append(attempts, name)
		switch len(attempts) {
		case 1:
			return true, nil, context.DeadlineExceeded
		case 2:
			return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, name)
		default:
			return false, nil, nil
		}
	})
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.ErrorIs(t, c.reconcileHash(ctx, ms), context.DeadlineExceeded)
	first := attempts[0]
	loaded, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	st := loaded.(*hashState)
	st.inFlight[first].recheck = time.Time{}
	require.True(t, apierrors.IsAlreadyExists(c.reconcileHash(ctx, ms)))
	require.Contains(t, st.inFlight, first)
	st.inFlight[first].recheck = time.Time{}
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	require.Equal(t, []string{first, first, first}, attempts)
	require.Empty(t, st.pending)
	require.Empty(t, st.inFlight)
}

func TestHashDormantWakeDuringPartitionedRelease(t *testing.T) {
	for _, surge := range []int32{0, 1} {
		t.Run(fmt.Sprint(surge), func(t *testing.T) {
			ctx := t.Context()
			ms := hashTestMS("decode", "prefill")
			c, kube, client := newHashExecutionTest(t, ms)
			roots := client.WorkloadV1alpha1().ModelServings(ms.Namespace)
			settle := func() {
				t.Helper()
				for range 12 {
					require.NoError(t, c.reconcileHash(ctx, ms))
				}
				var err error
				ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, int32(1), ms.Status.AvailableReplicas)
			}
			settle()
			ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](0)
			ms.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = "b"
			ms.Generation++
			_, err := roots.Update(ctx, ms, metav1.UpdateOptions{})
			require.NoError(t, err)
			settle()
			baseline := ms.Status.CurrentRevision
			list, err := kube.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, list.Items, 1)
			require.NotEqual(t, baseline, utils.ObjectRevision(&list.Items[0]))
			ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](1)
			ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "c"
			ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &api.RollingUpdateConfiguration{
				Partition: ptr.To(intstr.FromInt32(1)), MaxUnavailable: ptr.To(intstr.FromInt32(1 - surge)), MaxSurge: ptr.To(intstr.FromInt32(surge)),
			}
			ms.Generation++
			_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
			require.NoError(t, err)
			kube.ClearActions()
			settle()
			require.Equal(t, baseline, ms.Status.CurrentRevision)
			require.NotEqual(t, baseline, ms.Status.UpdateRevision)
			var created []string
			for _, a := range kube.Actions() {
				if a.Matches("create", "pods") {
					p := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
					created = append(created, utils.GetRoleName(p)+"/"+p.Spec.Containers[0].Image)
				}
				require.False(t, a.Matches("delete", "pods"), "live decode must retain its UID")
			}
			require.Equal(t, []string{"prefill/b"}, created)
		})
	}
}

func TestHashGCWhileFailedReleasesFillSurge(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("d")
	ms.Spec.RevisionHistoryLimit = ptr.To[int32](0)
	ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &api.RollingUpdateConfiguration{MaxSurge: ptr.To(intstr.FromInt32(1)), MaxUnavailable: ptr.To(intstr.FromInt32(0))}
	c, kube, client := newHashExecutionTest(t, ms)
	roots := client.WorkloadV1alpha1().ModelServings(ms.Namespace)
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	original := ms.Status.CurrentRevision
	pods := kube.CoreV1().Pods(ms.Namespace)
	unready := func() {
		t.Helper()
		list, err := pods.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		for i := range list.Items {
			p := &list.Items[i]
			setPodReady(p, false)
			_, err = pods.Update(ctx, p, metav1.UpdateOptions{})
			require.NoError(t, err)
		}
	}
	unready()
	for _, image := range []string{"b", "c", "d", "e"} {
		ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = image
		ms.Generation++
		_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
		require.NoError(t, err)
		for range 7 {
			require.NoError(t, c.reconcileHash(ctx, ms))
			unready()
		}
		ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
		require.NoError(t, err)
	}
	require.Equal(t, original, ms.Status.CurrentRevision)
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	revs, err := kube.AppsV1().ControllerRevisions(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	var kept []string
	for i := range revs.Items {
		kept = append(kept, utils.ObjectRevision(&revs.Items[i]))
	}
	require.ElementsMatch(t, []string{original, ms.Status.UpdateRevision}, []string{utils.ObjectRevision(&list.Items[0]), utils.ObjectRevision(&list.Items[1])})
	require.ElementsMatch(t, []string{original, ms.Status.UpdateRevision}, kept)
}

func TestHashDoubtfulBirthSurvivesScaleToZero(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("d")
	ms.Spec.Replicas = ptr.To[int32](2)
	c, kube, owner := newHashExecutionTest(t, ms)
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	pods := kube.CoreV1().Pods(ms.Namespace)
	var late *corev1.Pod
	count := 0
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		count++
		if count == 2 {
			late = a.(clienttesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
			return true, nil, context.DeadlineExceeded
		}
		return false, nil, nil
	})
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.ErrorIs(t, c.reconcileHash(ctx, ms), context.DeadlineExceeded)
	require.NotNil(t, late)
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	ms.Spec.Replicas = ptr.To[int32](0)
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	loaded, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	st := loaded.(*hashState)
	for range 6 {
		require.Contains(t, st.inFlight, late.Name)
		st.inFlight[late.Name].recheck = time.Time{}
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items, "an independent committed group must be allowed to drain")
	require.Equal(t, 2, count, "no speculative replacement")
	ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, ms.Generation, ms.Status.ObservedGeneration)
	require.Contains(t, st.inFlight, late.Name)
	require.Contains(t, st.pending, utils.GetRoleID(late))
	for _, cond := range ms.Status.Conditions {
		if cond.Status == metav1.ConditionTrue {
			require.Equal(t, "PendingWrite", cond.Reason)
			require.Contains(t, cond.Message, late.Name)
		}
	}
	// The earlier request eventually wins. It must be recognized by its
	// complete identity and retired under today's zero target.
	late.UID = "late"
	setPodReady(late, true)
	require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("pods"), late, ms.Namespace))
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err = pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items)
	require.Empty(t, st.inFlight)
	require.Empty(t, st.pending)
	ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(ms.Status.Conditions, func(c metav1.Condition) bool { return c.Status == metav1.ConditionTrue && c.Reason == "ScaledToZero" }))
}

func TestHashDoubtfulBirthHoldsOriginalHistory(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("d")
	ms.Spec.RevisionHistoryLimit = ptr.To[int32](0)
	c, kube, owner := newHashExecutionTest(t, ms)
	var late *corev1.Pod
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if late == nil {
			late = a.(clienttesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
			return true, nil, context.DeadlineExceeded
		}
		return false, nil, nil
	})
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.ErrorIs(t, c.reconcileHash(ctx, ms), context.DeadlineExceeded)
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	loaded, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	st := loaded.(*hashState)
	for range 5 {
		require.Contains(t, st.inFlight, late.Name)
		st.inFlight[late.Name].recheck = time.Time{}
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, ms.Generation, ms.Status.ObservedGeneration)
	require.NotEqual(t, utils.ObjectRevision(late), ms.Status.UpdateRevision)
	require.True(t, slices.ContainsFunc(ms.Status.Conditions, func(c metav1.Condition) bool { return c.Status == metav1.ConditionTrue && c.Reason == "PendingWrite" }))
	revisions, err := kube.AppsV1().ControllerRevisions(ms.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, revisions.Items, 2)
	pods := kube.CoreV1().Pods(ms.Namespace)
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items)
	late.UID = "old"
	setPodReady(late, true)
	require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("pods"), late, ms.Namespace))
	for range 12 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err = pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	require.Equal(t, "b", list.Items[0].Spec.Containers[0].Image)
	require.Empty(t, st.pending)
	require.Empty(t, st.inFlight)
}

func TestHashDoubtfulStartKeepsOriginalClock(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("d")
	ms.Spec.RolloutStrategy.UpdateMethod = api.InPlaceUpdateMethod
	c, kube, owner := newHashExecutionTest(t, ms)
	for range 6 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	var requests [][]byte
	kube.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		requests = append(requests, a.(clienttesting.PatchAction).GetPatch())
		if len(requests) == 1 {
			return true, nil, context.DeadlineExceeded
		}
		return false, nil, nil
	})
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.ErrorIs(t, c.reconcileHash(ctx, ms), context.DeadlineExceeded)
	raw, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	state := raw.(*hashState)
	require.Len(t, state.inFlight, 1)
	for _, q := range state.inFlight {
		require.Equal(t, writeStart, q.kind)
		require.True(t, q.groupUpdate)
		q.recheck = time.Time{}
	}
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.Len(t, requests, 2)
	require.JSONEq(t, string(requests[0]), string(requests[1]))
}

func TestHashPrimaryConditionProjection(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name                 string
		distinct, complete   bool
		phase                api.ModelServingConditionType
		reason, updateReason string
	}{
		{"initial", false, false, api.ModelServingProgressing, "GroupProgressing", "GroupProgressing"},
		{"roll", true, false, api.ModelServingUpdateInProgress, "GroupsUpdating", "GroupsUpdating"},
		{"full", true, true, api.ModelServingAvailable, "AllGroupsReady", "RolloutComplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := hashTestMS("d")
			if tc.distinct {
				ms.Status.CurrentRevision = "A"
			}
			c, _, _ := newHashExecutionTest(t, ms)
			r := hashRound{ms: ms, ctx: ctx, state: &hashState{}, ModelServingController: c, roles: &roleRolloutPolicy{}, target: "B", history: c.revisionHistory(ctx, ms), pool: hashPool{n: 1, target: "B", distinct: tc.distinct}}
			g := &hashGroup{complete: tc.complete, updated: tc.complete, hashUnit: hashUnit{id: "g", version: hashTarget, ready: tc.complete, pods: []*corev1.Pod{{}}}}
			r.pool.add(&g.hashUnit)
			r.groups = []*hashGroup{g}
			copy := ms.DeepCopy()
			require.NoError(t, r.publish(copy, false))
			trueCount := 0
			for _, cond := range copy.Status.Conditions {
				require.Equal(t, ms.Generation, cond.ObservedGeneration)
				if cond.Status == metav1.ConditionTrue {
					trueCount++
					require.Equal(t, string(tc.phase), cond.Type)
					require.Equal(t, tc.reason, cond.Reason)
				}
				if cond.Type == string(api.ModelServingUpdateInProgress) {
					require.Equal(t, tc.updateReason, cond.Reason)
				}
			}
			require.Equal(t, 1, trueCount)
		})
	}
}

func TestHashTerminatingReceiptsDoNotBlockNextBatch(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("d")
	role := &ms.Spec.Template.Roles[0]
	role.WorkerReplicas = hashMaxWrites + hashMaxActions
	role.WorkerTemplate = role.EntryTemplate.DeepCopy()
	c, kube, owner := newHashExecutionTest(t, ms)
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
	ms, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, int32(1), ms.Status.AvailableReplicas)
	pods := kube.CoreV1().Pods(ms.Namespace)
	resource := corev1.SchemeGroupVersion.WithResource("pods")
	kube.PrependReactor("delete", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		name := a.(clienttesting.DeleteAction).GetName()
		obj, err := kube.Tracker().Get(resource, ms.Namespace, name)
		require.NoError(t, err)
		p := obj.(*corev1.Pod)
		require.Nil(t, p.DeletionTimestamp)
		p.DeletionTimestamp = ptr.To(metav1.Now())
		require.NotEmpty(t, p.Annotations[api.HashDeletionAnnotationKey])
		return true, nil, kube.Tracker().Update(resource, p, p.Namespace)
	})
	ms.Spec.Replicas = ptr.To[int32](0)
	ms.Generation++
	_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
	require.NoError(t, err)
	for range 18 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	list, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, hashMaxWrites+hashMaxActions+1)
	raw, ok := c.hashStates.Load(ms.UID)
	require.True(t, ok)
	st := raw.(*hashState)
	for i := range list.Items {
		p := &list.Items[i]
		require.NotNil(t, p.DeletionTimestamp, "all original ranks must be able to drain")
		require.Contains(t, st.inFlight, p.Name)
		require.Equal(t, p.UID, st.inFlight[p.Name].uid)
		require.NoError(t, kube.Tracker().Delete(resource, p.Namespace, p.Name))
	}
	for range 3 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	require.Empty(t, st.inFlight)
	ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Zero(t, ms.Status.Replicas)
}

func TestHashSupersededWriteReservesLoss(t *testing.T) {
	for _, group := range []bool{true, false} {
		for _, start := range []bool{true, false} {
			t.Run(fmt.Sprintf("group=%t/start=%t", group, start), func(t *testing.T) {
				ctx := t.Context()
				ms := hashTestMS("d")
				if !group {
					ms.Spec.RolloutStrategy.Type = api.RoleRollingUpdate
				}
				if start {
					ms.Spec.RolloutStrategy.UpdateMethod = api.InPlaceUpdateMethod
				}
				c, kube, owner := newHashExecutionTest(t, ms)
				roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
				for range 6 {
					require.NoError(t, c.reconcileHash(ctx, ms))
				}
				get := func() *api.ModelServing {
					obj, err := roots.Get(ctx, ms.Name, metav1.GetOptions{})
					require.NoError(t, err)
					return obj
				}
				revise := func(image string) {
					ms = get()
					ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = image
					ms.Generation++
					_, err := roots.Update(ctx, ms, metav1.UpdateOptions{})
					require.NoError(t, err)
					require.NoError(t, c.reconcileHash(ctx, ms))
				}
				revise("b")
				var attempts int
				kube.PrependReactor("patch", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
					attempts++
					return true, nil, context.DeadlineExceeded
				})
				require.ErrorIs(t, c.reconcileHash(ctx, ms), context.DeadlineExceeded)
				// Return to the original target before the old request's result is known.
				revise("a")
				raw, ok := c.hashStates.Load(ms.UID)
				require.True(t, ok)
				st := raw.(*hashState)
				require.Len(t, st.inFlight, 1)
				for _, q := range st.inFlight {
					q.recheck = time.Time{}
					require.Equal(t, start, q.kind == writeStart)
				}
				require.NoError(t, c.reconcileHash(ctx, ms))
				s := get().Status
				require.Equal(t, 1, attempts)
				require.True(t, slices.ContainsFunc(s.Conditions, func(c metav1.Condition) bool { return c.Status == metav1.ConditionTrue && c.Reason == "PendingWrite" }))
				require.Equal(t, int32(1), s.Replicas)
				require.Zero(t, s.AvailableReplicas)
				if start {
					require.Zero(t, s.CurrentReplicas)
					require.Zero(t, s.UpdatedReplicas)
				}
			})
		}
	}
}

func TestHashPendingLossUsesOnlyRequiredCapacity(t *testing.T) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "member", UID: "u"}}
	q := &hashReceipt{kind: writeStart, uid: p.UID, state: writeDoubt}
	r := &hashRound{state: &hashState{inFlight: map[string]*hashReceipt{p.Name: q}}, doubts: []*hashReceipt{q}}
	x := &hashReplica{role: "d", hashUnit: hashUnit{ready: true, pods: []*corev1.Pod{p}}}
	pool := &hashPool{n: 1, ready: 2}
	g := &hashGroup{hashUnit: hashUnit{ready: true}, pools: map[string]*hashPool{"d": pool}, instances: []*hashReplica{x}}
	ready, complete := r.confirmedGroup(g)
	require.True(t, ready, "a healthy surge still covers the Role")
	require.False(t, complete)
	q.groupUpdate = true
	ready, _ = r.confirmedGroup(g)
	require.False(t, ready, "an SG write affects the whole group")
	q.groupUpdate = false
	pool.ready = 1
	x.ready = false
	ready, _ = r.confirmedGroup(g)
	require.True(t, ready, "do not deduct the same unavailable instance twice")
	x.ready = true
	ready, _ = r.confirmedGroup(g)
	require.False(t, ready)
	p.UID = "replacement"
	ready, _ = r.confirmedGroup(g)
	require.True(t, ready, "an old receipt cannot charge a new UID")
}

func TestHashPostRestartRecoveryFallback(t *testing.T) {
	for _, policy := range []api.RecoveryPolicy{api.NoneRestartPolicy, api.RoleRecreate, api.ServingGroupRecreate} {
		t.Run(string(policy), func(t *testing.T) {
			ctx := t.Context()
			ms := hashTestMS("d")
			ms.Spec.RecoveryPolicy = policy
			ms.Spec.Template.Roles[0].WorkerReplicas = 1
			ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
			c, kube, _ := newHashExecutionTest(t, ms)
			for range 6 {
				require.NoError(t, c.reconcileHash(ctx, ms))
			}
			pods := kube.CoreV1().Pods(ms.Namespace)
			before, err := pods.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, before.Items, 2)
			var entry, worker corev1.Pod
			for _, p := range before.Items {
				if p.Labels[api.RankLabelKey] == "0" {
					entry = p
				} else {
					worker = p
				}
			}
			require.NoError(t, pods.Delete(ctx, worker.Name, metav1.DeleteOptions{}))
			// Simulate a controller restart / leader failover with empty in-memory state.
			c.hashStates.Delete(ms.UID)
			for range 12 {
				require.NoError(t, c.reconcileHash(ctx, ms))
			}
			after, err := pods.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, after.Items, 2)
			for _, p := range after.Items {
				require.Equal(t, policy != api.ServingGroupRecreate, p.Labels[api.GroupNameLabelKey] == entry.Labels[api.GroupNameLabelKey])
				require.Equal(t, policy == api.NoneRestartPolicy, utils.GetRoleID(&p) == utils.GetRoleID(&entry))
			}
		})
	}

	t.Run("surplus_incomplete_retired_on_scaledown", func(t *testing.T) {
		ctx := t.Context()
		ms := hashTestMS("d")
		ms.Spec.Replicas = ptr.To[int32](2)
		ms.Spec.RecoveryPolicy = api.RoleRecreate
		ms.Spec.Template.Roles[0].WorkerReplicas = 1
		ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
		c, kube, owner := newHashExecutionTest(t, ms)
		for range 8 {
			require.NoError(t, c.reconcileHash(ctx, ms))
		}
		pods := kube.CoreV1().Pods(ms.Namespace)
		before, err := pods.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.Len(t, before.Items, 4)
		var victimGroup string
		for _, p := range before.Items {
			if p.Labels[api.RankLabelKey] == "1" {
				victimGroup = p.Labels[api.GroupNameLabelKey]
				require.NoError(t, pods.Delete(ctx, p.Name, metav1.DeleteOptions{}))
				break
			}
		}
		require.NotEmpty(t, victimGroup)
		roots := owner.WorkloadV1alpha1().ModelServings(ms.Namespace)
		ms, err = roots.Get(ctx, ms.Name, metav1.GetOptions{})
		require.NoError(t, err)
		ms.Spec.Replicas = ptr.To[int32](1)
		ms.Generation++
		_, err = roots.Update(ctx, ms, metav1.UpdateOptions{})
		require.NoError(t, err)
		// Restart controller and ensure the surplus incomplete group is retired without recreating it.
		c.hashStates.Delete(ms.UID)
		kube.ClearActions()
		for range 10 {
			require.NoError(t, c.reconcileHash(ctx, ms))
		}
		for _, a := range kube.Actions() {
			require.False(t, a.Matches("create", "pods"), "surplus incomplete copy must be retired, not recreated")
		}
		after, err := pods.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.Len(t, after.Items, 2)
		for _, p := range after.Items {
			require.NotEqual(t, victimGroup, p.Labels[api.GroupNameLabelKey])
		}
	})

	t.Run("ready_group_with_extra_incomplete_role_not_recreated", func(t *testing.T) {
		ctx := t.Context()
		ms := hashTestMS("d")
		ms.Spec.RolloutStrategy.Type = api.RoleRollingUpdate
		ms.Spec.RecoveryPolicy = api.ServingGroupRecreate
		ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](1)
		ms.Spec.Template.Roles[0].WorkerReplicas = 1
		ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
		c, kube, _ := newHashExecutionTest(t, ms)
		for range 6 {
			require.NoError(t, c.reconcileHash(ctx, ms))
		}
		pods := kube.CoreV1().Pods(ms.Namespace)
		before, err := pods.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.Len(t, before.Items, 2)
		healthyGroup := before.Items[0].Labels[api.GroupNameLabelKey]
		healthyRoleID := utils.GetRoleID(&before.Items[0])
		// Add an extra incomplete Role instance (entry only, missing worker) in the same Ready ServingGroup.
		extra := before.Items[0].DeepCopy()
		extraRID := utils.NewInstanceID()
		extra.Name = utils.HashPodName(healthyGroup, extraRID, 0)
		extra.UID = "extra-incomplete"
		extra.Labels[api.RoleIDKey] = extraRID
		extra.Labels[api.RankLabelKey] = "0"
		delete(extra.Labels, api.ScaleRepresentativeLabelKey)
		_, err = pods.Create(ctx, extra, metav1.CreateOptions{})
		require.NoError(t, err)
		// Simulate controller restart: g.ready is still true, so ServingGroupRecreate must not tear down healthyGroup.
		c.hashStates.Delete(ms.UID)
		for range 10 {
			require.NoError(t, c.reconcileHash(ctx, ms))
		}
		after, err := pods.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.Len(t, after.Items, 2)
		for _, p := range after.Items {
			require.Equal(t, healthyGroup, p.Labels[api.GroupNameLabelKey])
			require.Equal(t, healthyRoleID, utils.GetRoleID(&p))
		}
	})
}

func TestHashInTermCreatingRefillsWithoutRecreate(t *testing.T) {
	ctx := t.Context()
	ms := hashTestMS("d")
	ms.Spec.RecoveryPolicy = api.ServingGroupRecreate
	ms.Spec.Template.Roles[0].WorkerReplicas = 1
	ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
	c, kube, _ := newHashExecutionTest(t, ms)
	failedWorkerOnce := false
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		p := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
		if p.Labels[api.RankLabelKey] == "1" && !failedWorkerOnce {
			failedWorkerOnce = true
			return true, nil, apierrors.NewTooManyRequests("throttled", 1)
		}
		return false, nil, nil
	})
	require.NoError(t, c.reconcileHash(ctx, ms))
	require.Error(t, c.reconcileHash(ctx, ms))
	pods := kube.CoreV1().Pods(ms.Namespace)
	mid, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, mid.Items, 1)
	entry := mid.Items[0]
	for range 6 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	after, err := pods.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, after.Items, 2)
	for _, p := range after.Items {
		require.Equal(t, entry.Labels[api.GroupNameLabelKey], p.Labels[api.GroupNameLabelKey])
		require.Equal(t, utils.GetRoleID(&entry), utils.GetRoleID(&p))
	}
}

// hashSyncCounter counts OnModelServingSync invocations.
type hashSyncCounter struct {
	plugins.BasePlugin
	calls *int
}

func (hashSyncCounter) Name() string { return "sync-counter" }

func (p hashSyncCounter) OnModelServingSync(context.Context, *plugins.HookRequest) plugins.HookResult {
	*p.calls++
	return plugins.HookResult{RequeueAfter: time.Minute}
}

// A plugin relies on OnModelServingSync for periodic work. A settled Hash
// workload has an empty plan and must still invoke the hook.
func TestHashSettledReconcileRunsSyncHook(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.Plugins = []api.PluginSpec{{Name: "sync-counter", Type: api.PluginTypeBuiltIn}}
	c, kube, _ := newHashExecutionTest(t, ms)
	calls := 0
	c.pluginsRegistry = plugins.NewRegistry()
	c.pluginsRegistry.Register("sync-counter", func(api.PluginSpec) (plugins.Plugin, error) {
		return hashSyncCounter{calls: &calls}, nil
	})
	ctx := t.Context()
	for range 8 {
		require.NoError(t, c.reconcileHash(ctx, ms))
	}
	kube.ClearActions()
	settled := calls
	require.NoError(t, c.reconcileHash(ctx, ms))
	assert.Equal(t, settled+1, calls)
	for _, a := range kube.Actions() {
		assert.Contains(t, []string{"get", "list"}, a.GetVerb(), "a settled reconcile must stay read-only")
	}
}

// A Service or PodGroup kept by a foreign finalizer can stay in cleanup
// forever. It must not keep a fully Ready rollout from becoming Available and
// promoting its revision; an unbound revision still does.
func TestHashOrphanCleanupDoesNotBlockPromotion(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		unsettled bool
		available bool
		current   string
	}{
		{name: "cleanup pending", available: true, current: "B"},
		{name: "revision not bound", unsettled: true, current: "A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := hashTestMS("d")
			ms.Status.CurrentRevision = "A"
			c, _, _ := newHashExecutionTest(t, ms)
			r := hashRound{ms: ms, ctx: ctx, state: &hashState{}, ModelServingController: c, roles: &roleRolloutPolicy{}, target: "B",
				history: c.revisionHistory(ctx, ms), pool: hashPool{n: 1, target: "B", stable: "A", distinct: true},
				aux: hashAuxiliary{serviceTail: true, pgTail: true}}
			g := &hashGroup{complete: true, updated: true, hashUnit: hashUnit{id: "g", version: hashTarget, ready: true, pods: []*corev1.Pod{{}}}}
			r.pool.add(&g.hashUnit)
			r.groups = []*hashGroup{g}
			status := ms.DeepCopy()
			require.NoError(t, r.publish(status, tc.unsettled))
			assert.Equal(t, tc.available, meta.IsStatusConditionTrue(status.Status.Conditions, string(api.ModelServingAvailable)))
			assert.Equal(t, tc.current, status.Status.CurrentRevision)
		})
	}
}

// After a controller restart a copy with a missing rank falls back to
// recoveryPolicy. While another member is still exiting, a recreating policy
// waits instead of creating a rank that the full recovery would delete again.
func TestHashMissingRankWaitsForExitingSibling(t *testing.T) {
	for _, tc := range []struct {
		name         string
		policy       api.RecoveryPolicy
		exiting      bool
		fault        bool
		awaitingExit bool
		refill       bool
	}{
		{name: "RoleRecreate waits for the exit", policy: api.RoleRecreate, exiting: true, awaitingExit: true},
		{name: "RoleRecreate recovers after the exit", policy: api.RoleRecreate, fault: true},
		{name: "ServingGroupRecreate waits for the exit", policy: api.ServingGroupRecreate, exiting: true, awaitingExit: true},
		{name: "None refills the missing rank", policy: api.NoneRestartPolicy, exiting: true, refill: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := hashTestMS("d")
			ms.Spec.RecoveryPolicy = tc.policy
			ms.Spec.Template.Roles[0].WorkerReplicas = 2
			ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
			c, _, _ := newHashExecutionTest(t, ms)
			member := func(name string, exiting bool) *corev1.Pod {
				p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)}}
				setPodReady(p, true)
				if exiting {
					p.DeletionTimestamp = ptr.To(metav1.Now())
				}
				return p
			}
			// Rank 1 is missing; rank 2 may still be terminating.
			x := &hashReplica{hashUnit: hashUnit{id: "r1"}, role: "d", revision: "A", ranks: map[int]*corev1.Pod{0: member("entry", false)}}
			if tc.exiting {
				x.ranks[2] = member("worker-2", true)
			}
			for _, p := range x.ranks {
				x.pods = append(x.pods, p)
			}
			g := &hashGroup{hashUnit: hashUnit{id: "g1"}, name: utils.HashGroupName(ms.Name, "g1"), revision: "A",
				instances: []*hashReplica{x}, pools: map[string]*hashPool{"d": {n: 1, stable: "A", target: "A"}}}
			r := &hashRound{ctx: t.Context(), now: time.Now(), ms: ms, ModelServingController: c, target: "A",
				state:    &hashState{failures: map[types.UID]time.Time{}, losses: map[string]hashMember{}, sealed: map[types.UID]string{}, creating: map[string]bool{}},
				reserved: func(*corev1.Pod) bool { return false }, pool: hashPool{n: 1, stable: "A", target: "A"},
				groups: []*hashGroup{g}, fates: map[string]hashFate{"g1": fateRetained},
				workloads: map[string]*api.ModelServing{"A": ms}, comparisons: map[[3]string]bool{}}
			require.NoError(t, r.evaluateReplica(g, x))
			assert.Equal(t, tc.fault, x.fault)
			assert.Equal(t, tc.awaitingExit, x.awaitingExit)

			g.pools["d"].add(&x.hashUnit)
			r.pool.add(&g.hashUnit)
			require.NoError(t, r.collectCandidates())
			refill := slices.ContainsFunc(r.candidates, func(a hashCandidate) bool { return a.op == ensureReplica })
			assert.Equal(t, tc.refill, refill)
		})
	}
}
