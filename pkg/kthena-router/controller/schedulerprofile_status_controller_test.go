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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	informersv1alpha1 "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler"
)

// newProfileStatusTestController builds a ProfileStatusController wired to a
// fake kthena clientset and a real PluginChainManager over the store, with the
// status signal connected.
func newProfileStatusTestController(t *testing.T) (*ProfileStatusController, *kthenafake.Clientset, datastore.Store, *scheduler.PluginChainManager, informersv1alpha1.SharedInformerFactory, informers.SharedInformerFactory) {
	t.Helper()
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)
	store := newStoreWithMockBackend()
	chainManager, err := scheduler.NewPluginChainManager(store, nil)
	require.NoError(t, err)
	controller, err := NewProfileStatusController(kthenaInformerFactory, chainManager, kthenaClient)
	require.NoError(t, err)
	return controller, kthenaClient, store, chainManager, kthenaInformerFactory, kubeInformerFactory
}

// waitForChainBuild waits until the PluginChainManager settles the profile's build
// outcome: store callbacks run asynchronously (triggerCallbacks spawns a
// goroutine per callback), so a right-after-write BuildStatus query races.
func waitForChainBuild(t *testing.T, chainManager *scheduler.PluginChainManager, key types.NamespacedName) {
	t.Helper()
	waitForObjectInCache(t, 2*time.Second, func() bool {
		built, buildErr := chainManager.BuildStatus(key)
		return built || buildErr != nil
	})
}

func newModelServerWithProfileRef(namespace, name, profile string) *aiv1alpha1.ModelServer {
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": name},
			},
		},
	}
	if profile != "" {
		ms.Spec.TrafficPolicy = &aiv1alpha1.TrafficPolicy{
			LoadBalancer: &aiv1alpha1.LoadBalancer{SchedulerProfile: &profile},
		}
	}
	return ms
}

func builtProfile(name string) *aiv1alpha1.SchedulerProfile {
	return &aiv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec: aiv1alpha1.SchedulerProfileSpec{
			Plugins: aiv1alpha1.Plugins{
				Score: []aiv1alpha1.PluginWithWeight{{Name: "random", Weight: 1}},
			},
		},
	}
}

// TestProfileStatusController_SchedulerProfileCondition covers the condition
// reported by reportSchedulerProfileCondition for each resolution outcome,
// and that an unchanged condition is not written again.
func TestProfileStatusController_SchedulerProfileCondition(t *testing.T) {
	invalidProfile := &aiv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p1"},
		Spec: aiv1alpha1.SchedulerProfileSpec{
			Plugins: aiv1alpha1.Plugins{
				Score: []aiv1alpha1.PluginWithWeight{{Name: "no-such-plugin", Weight: 1}},
			},
		},
	}

	tests := []struct {
		name       string
		profile    *aiv1alpha1.SchedulerProfile
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "profile not found",
			profile:    nil,
			wantStatus: metav1.ConditionFalse,
			wantReason: aiv1alpha1.SchedulerProfileResolvedReasonNotFound,
		},
		{
			name:       "profile build failed",
			profile:    invalidProfile,
			wantStatus: metav1.ConditionFalse,
			wantReason: aiv1alpha1.SchedulerProfileResolvedReasonResolutionFailed,
		},
		{
			name:       "profile resolved",
			profile:    builtProfile("p1"),
			wantStatus: metav1.ConditionTrue,
			wantReason: aiv1alpha1.SchedulerProfileResolvedReasonResolved,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, kthenaClient, store, chainManager, _, _ := newProfileStatusTestController(t)

			ms := newModelServerWithProfileRef("default", "ms", "p1")
			_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
				context.Background(), ms, metav1.CreateOptions{})
			require.NoError(t, err)

			if tt.profile != nil {
				// Chains are lazy: the referencing ModelServer must be in the
				// store for the profile's chain to build.
				store.AddOrUpdateModelServer(ms, nil)
				store.AddOrUpdateSchedulerProfile(tt.profile)
				waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})
			}

			controller.reportSchedulerProfileCondition(ms)

			got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
				context.Background(), "ms", metav1.GetOptions{})
			require.NoError(t, err)
			require.Len(t, got.Status.Conditions, 1)
			cond := got.Status.Conditions[0]
			assert.Equal(t, aiv1alpha1.SchedulerProfileResolvedConditionType, cond.Type)
			t.Log(cond.Status)
			t.Log(cond.Reason)
			assert.Equal(t, tt.wantStatus, cond.Status)
			assert.Equal(t, tt.wantReason, cond.Reason)

			// Re-reporting an unchanged condition (what the lister serves once
			// the watch delivers the update) must not write again.
			kthenaClient.ClearActions()
			controller.reportSchedulerProfileCondition(got)
			assert.Empty(t, kthenaClient.Actions())
		})
	}

	t.Run("no profile reference", func(t *testing.T) {
		controller, kthenaClient, _, _, _, _ := newProfileStatusTestController(t)

		ms := newModelServerWithProfileRef("default", "ms", "")
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)
		kthenaClient.ClearActions()

		controller.reportSchedulerProfileCondition(ms)

		assert.Empty(t, kthenaClient.Actions())
	})

	t.Run("profile exists but chain not built yet", func(t *testing.T) {
		controller, kthenaClient, _, _, kthenaInformerFactory, _ := newProfileStatusTestController(t)

		// The profile is visible to the lister but was never added to the
		// store, so the PluginChainManager has not built (or finished building)
		// its chain — the async store callback may still be in flight.
		require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().
			Informer().GetIndexer().Add(&aiv1alpha1.SchedulerProfile{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p1"},
		}))

		ms := newModelServerWithProfileRef("default", "ms", "p1")
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)
		kthenaClient.ClearActions()

		controller.reportSchedulerProfileCondition(ms)

		// In-flight, not missing: no condition write; the status-change
		// signal re-triggers reporting.
		assert.Empty(t, kthenaClient.Actions())
	})
}

// TestProfileStatusController_ReportsResolvedOnSync verifies the full Run
// flow: an existing ModelServer referencing a built profile gets its
// condition written by the controller's own event path.
func TestProfileStatusController_ReportsResolvedOnSync(t *testing.T) {
	controller, kthenaClient, store, chainManager, kthenaInformerFactory, kubeInformerFactory := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)
	// The referencing ModelServer must be in the store for the chain to
	// build lazily.
	store.AddOrUpdateModelServer(ms, nil)
	store.AddOrUpdateSchedulerProfile(builtProfile("p1"))
	waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})

	stop := make(chan struct{})
	defer close(stop)
	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	go func() { _ = controller.Run(runCtx) }()

	assert.Eventually(t, func() bool {
		got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
			context.Background(), "ms", metav1.GetOptions{})
		if err != nil || len(got.Status.Conditions) != 1 {
			return false
		}
		cond := got.Status.Conditions[0]
		return cond.Type == aiv1alpha1.SchedulerProfileResolvedConditionType &&
			cond.Status == metav1.ConditionTrue &&
			cond.Reason == aiv1alpha1.SchedulerProfileResolvedReasonResolved
	}, 5*time.Second, 50*time.Millisecond, "condition must be reported through the controller's own sync path")
}

// TestProfileStatusController_StatusNotifyConverges verifies the closed loop:
// a ModelServer referencing a missing profile first reports NotFound, and the
// status signal flips it to Resolved once the profile lands — with no
// other event in between.
func TestProfileStatusController_StatusNotifyConverges(t *testing.T) {
	controller, kthenaClient, store, chainManager, kthenaInformerFactory, kubeInformerFactory := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	go func() { _ = controller.Run(runCtx) }()

	// Step 1: profile does not exist yet — NotFound is reported.
	assert.Eventually(t, func() bool {
		got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
			context.Background(), "ms", metav1.GetOptions{})
		return err == nil && len(got.Status.Conditions) == 1 &&
			got.Status.Conditions[0].Reason == aiv1alpha1.SchedulerProfileResolvedReasonNotFound
	}, 5*time.Second, 50*time.Millisecond, "missing profile must report NotFound")

	// Step 2: the profile lands and the chain settles; the status signal
	// re-enqueues the referencing ModelServer, which now reports Resolved.
	// The referencing ModelServer must be in the store for the chain to
	// build lazily.
	store.AddOrUpdateModelServer(ms, nil)
	_, err = kthenaClient.NetworkingV1alpha1().SchedulerProfiles("default").Create(
		context.Background(), builtProfile("p1"), metav1.CreateOptions{})
	require.NoError(t, err)
	store.AddOrUpdateSchedulerProfile(builtProfile("p1"))
	waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})

	assert.Eventually(t, func() bool {
		got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
			context.Background(), "ms", metav1.GetOptions{})
		return err == nil && len(got.Status.Conditions) == 1 &&
			got.Status.Conditions[0].Reason == aiv1alpha1.SchedulerProfileResolvedReasonResolved
	}, 5*time.Second, 50*time.Millisecond, "build settle must converge the condition to Resolved")
}

// TestProfileStatusController_EnqueueModelServersReferencingProfile verifies a
// status change enqueues exactly the ModelServers referencing that profile.
func TestProfileStatusController_EnqueueModelServersReferencingProfile(t *testing.T) {
	controller, _, _, _, kthenaInformerFactory, _ := newProfileStatusTestController(t)

	indexer := kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().GetIndexer()
	require.NoError(t, indexer.Add(newModelServerWithProfileRef("default", "ms-ref", "p1")))
	require.NoError(t, indexer.Add(newModelServerWithProfileRef("default", "ms-other", "p2")))
	require.NoError(t, indexer.Add(newModelServerWithProfileRef("default", "ms-plain", "")))

	controller.enqueueModelServersReferencingProfile("default", "p1")
	assert.Equal(t, 1, controller.workqueue.Len())
	obj, _ := controller.workqueue.Get()
	controller.workqueue.Done(obj)
	controller.workqueue.Forget(obj)
	assert.Equal(t, "default/ms-ref", obj.(string))
}

// TestProfileStatusController_SyncHandlerEdges covers the sync paths that
// report nothing: a deleted ModelServer, an invalid queue key, and a
// queue item that is not a key at all.
func TestProfileStatusController_SyncHandlerEdges(t *testing.T) {
	controller, kthenaClient, _, _, _, _ := newProfileStatusTestController(t)

	controller.syncHandler("default/gone") // ModelServer not found
	controller.syncHandler("bad-key")      // invalid key
	assert.Empty(t, kthenaClient.Actions())

	controller.workqueue.Add(42) // not a string key
	assert.True(t, controller.processNextWorkItem())
	assert.Empty(t, kthenaClient.Actions())
}

// TestProfileStatusController_HasSynced covers the readiness flag surfaced
// to the router's startup gate.
func TestProfileStatusController_HasSynced(t *testing.T) {
	controller, _, _, _, _, _ := newProfileStatusTestController(t)

	assert.False(t, controller.HasSynced())
	controller.initialSync.Store(true)
	assert.True(t, controller.HasSynced())
}

// TestProfileStatusController_ReferenceRemovedClearsCondition verifies that
// removing the SchedulerProfile reference clears the condition (the
// ModelServer falls back to the global chain) instead of leaving a stale one.
func TestProfileStatusController_ReferenceRemovedClearsCondition(t *testing.T) {
	controller, kthenaClient, store, chainManager, _, _ := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)
	// The referencing ModelServer must be in the store for the chain to
	// build lazily.
	store.AddOrUpdateModelServer(ms, nil)
	store.AddOrUpdateSchedulerProfile(builtProfile("p1"))
	waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})

	controller.reportSchedulerProfileCondition(ms)
	got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
		context.Background(), "ms", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, got.Status.Conditions, 1)

	// Remove the reference and re-report: the condition must disappear.
	got.Spec.TrafficPolicy = nil
	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Update(
		context.Background(), got, metav1.UpdateOptions{})
	require.NoError(t, err)
	got, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
		context.Background(), "ms", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, got.Status.Conditions, 1, "the spec update must preserve the condition")
	require.NoError(t, controller.reportSchedulerProfileCondition(got))

	got, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
		context.Background(), "ms", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, got.Status.Conditions, "the condition must be cleared once the reference is removed")

	// Reporting again (no condition, no reference) must be a silent no-op.
	kthenaClient.ClearActions()
	controller.reportSchedulerProfileCondition(got)
	assert.Empty(t, kthenaClient.Actions())
}

// TestProfileStatusController_FailedWriteIsReturned verifies a failed status
// write is surfaced so the workqueue retries it, while a NotFound (the object
// is gone) is swallowed.
func TestProfileStatusController_FailedWriteIsReturned(t *testing.T) {
	t.Run("transient error is retried", func(t *testing.T) {
		controller, kthenaClient, store, chainManager, _, _ := newProfileStatusTestController(t)

		ms := newModelServerWithProfileRef("default", "ms", "p1")
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)

		// The referencing ModelServer must be in the store for the chain to
		// build lazily.
		store.AddOrUpdateModelServer(ms, nil)
		store.AddOrUpdateSchedulerProfile(builtProfile("p1"))
		waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})

		kthenaClient.PrependReactor("update", "modelservers", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
		})

		require.Error(t, controller.reportSchedulerProfileCondition(ms),
			"a failed status write must be returned so the workqueue retries")
	})

	t.Run("not found is not retried", func(t *testing.T) {
		controller, kthenaClient, store, chainManager, _, _ := newProfileStatusTestController(t)

		ms := newModelServerWithProfileRef("default", "ms", "p1")
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)

		store.AddOrUpdateModelServer(ms, nil)
		store.AddOrUpdateSchedulerProfile(builtProfile("p1"))
		waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})

		kthenaClient.PrependReactor("update", "modelservers", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewNotFound(aiv1alpha1.Resource("modelservers"), "ms")
		})

		require.NoError(t, controller.reportSchedulerProfileCondition(ms),
			"a ModelServer that is already gone needs no retry")
	})

	t.Run("clear failure is retried", func(t *testing.T) {
		controller, kthenaClient, _, _, _, _ := newProfileStatusTestController(t)

		// A ModelServer that still carries the condition but no longer
		// references a profile goes through the clear path.
		ms := newModelServerWithProfileRef("default", "ms", "")
		ms.Status.Conditions = []metav1.Condition{{
			Type:   aiv1alpha1.SchedulerProfileResolvedConditionType,
			Status: metav1.ConditionTrue,
			Reason: aiv1alpha1.SchedulerProfileResolvedReasonResolved,
		}}
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)

		kthenaClient.PrependReactor("update", "modelservers", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
		})

		require.Error(t, controller.reportSchedulerProfileCondition(ms),
			"a failed clear must be returned so the workqueue retries")
	})
}

// TestProfileStatusController_FailedWriteIsRequeued verifies a failed status
// write puts the key back on the workqueue, so the condition converges without
// waiting for an unrelated event.
func TestProfileStatusController_FailedWriteIsRequeued(t *testing.T) {
	controller, kthenaClient, store, chainManager, kthenaInformerFactory, _ := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().GetIndexer().Add(ms))

	// The referencing ModelServer must be in the store for the chain to
	// build lazily.
	store.AddOrUpdateModelServer(ms, nil)
	store.AddOrUpdateSchedulerProfile(builtProfile("p1"))
	waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})

	kthenaClient.PrependReactor("update", "modelservers", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
	})

	const key = "default/ms"
	controller.workqueue.Add(key)
	require.True(t, controller.processNextWorkItem())

	assert.Equal(t, 1, controller.workqueue.NumRequeues(key),
		"a failed write must requeue the key so the condition converges on retry")
}

// TestProfileStatusController_RecoversAfterRepeatedFailures verifies a write
// survives more failures than the fast retry budget allows and still lands
// via the slow sweep.
func TestProfileStatusController_RecoversAfterRepeatedFailures(t *testing.T) {
	controller, kthenaClient, store, chainManager, kthenaInformerFactory, _ := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().GetIndexer().Add(ms))

	store.AddOrUpdateModelServer(ms, nil)
	store.AddOrUpdateSchedulerProfile(builtProfile("p1"))
	waitForChainBuild(t, chainManager, types.NamespacedName{Namespace: "default", Name: "p1"})

	// Fail more writes than the fast budget tolerates, then let writes
	// succeed again.
	const failedWrites = 10
	var writes atomic.Int32
	kthenaClient.PrependReactor("update", "modelservers", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		if writes.Add(1) <= failedWrites {
			return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
		}
		return false, nil, nil
	})

	// Shrink the sweep interval so demotions fire within the test.
	originalInterval := profileStatusSweepInterval
	profileStatusSweepInterval = time.Millisecond
	t.Cleanup(func() { profileStatusSweepInterval = originalInterval })

	controller.workqueue.Add("default/ms")

	for writes.Load() <= failedWrites && controller.processNextWorkItem() {
	}

	assert.Greater(t, writes.Load(), int32(failedWrites),
		"the write must be retried past the fast budget, via the slow sweep, and eventually succeed")
}

// TestProfileStatusController_StatusOnlyUpdatesDoNotWake verifies the
// generation filter: status-only updates must not re-enqueue (they would let
// replicas' conflicting reports ping-pong the condition), a generation bump
// must.
func TestProfileStatusController_StatusOnlyUpdatesDoNotWake(t *testing.T) {
	controller, kthenaClient, _, _, factory, _ := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	ms.Generation = 1
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	factory.Start(stop)
	require.True(t, cache.WaitForCacheSync(stop, factory.Networking().V1alpha1().ModelServers().Informer().HasSynced))

	// Drain the initial Add event.
	obj, _ := controller.workqueue.Get()
	controller.workqueue.Done(obj)
	controller.workqueue.Forget(obj)

	// A status-only update keeps the generation equal and must not wake the
	// controller.
	got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
		context.Background(), "ms", metav1.GetOptions{})
	require.NoError(t, err)
	got.Status.Conditions = []metav1.Condition{{Type: "Unrelated", Status: metav1.ConditionTrue}}
	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Update(
		context.Background(), got, metav1.UpdateOptions{})
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	assert.Zero(t, controller.workqueue.Len(), "status-only updates must not enqueue")

	// A generation bump (spec change) must enqueue.
	got.Generation = 2
	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Update(
		context.Background(), got, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return controller.workqueue.Len() == 1
	}, 2*time.Second, 20*time.Millisecond, "spec changes must enqueue")
	obj, _ = controller.workqueue.Get()
	controller.workqueue.Done(obj)
	controller.workqueue.Forget(obj)
	assert.Equal(t, "default/ms", obj.(string))
}

// fakeBuildStatus is a ProfileBuildStatusReader stub with a fixed outcome.
type fakeBuildStatus struct {
	built    bool
	buildErr error
}

func (f *fakeBuildStatus) BuildStatus(types.NamespacedName) (bool, error) {
	return f.built, f.buildErr
}

func (f *fakeBuildStatus) StatusNotify() <-chan struct{} { return nil }

func (f *fakeBuildStatus) TakePendingNotifies() []types.NamespacedName { return nil }

// countModelServerStatusUpdates counts status-subresource writes, i.e. the
// condition writes the controller is the single authority for.
func countModelServerStatusUpdates(kthenaClient *kthenafake.Clientset) int {
	n := 0
	for _, action := range kthenaClient.Actions() {
		if action.GetVerb() == "update" &&
			action.GetResource().Resource == "modelservers" &&
			action.GetSubresource() == "status" {
			n++
		}
	}
	return n
}

// TestProfileStatusController_SingleReporter covers the review scenario: two
// replicas with conflicting build results must not both report — only the
// lease holder writes the condition, so the writes stay bounded at one.
func TestProfileStatusController_SingleReporter(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	kthenaFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	resolved := &fakeBuildStatus{built: true}                          // e.g. the new plugin is known here
	failed := &fakeBuildStatus{buildErr: fmt.Errorf("unknown plugin")} // e.g. an old replica

	// Both controllers must be created before the factory starts: only
	// informers registered at Start time are ever started. They share the
	// factory-cached informer, so both handlers see every event and only the
	// lease holder's queue is drained.
	leaderCtrl, err := NewProfileStatusController(kthenaFactory, resolved, kthenaClient)
	require.NoError(t, err)
	standbyCtrl, err := NewProfileStatusController(kthenaFactory, failed, kthenaClient)
	require.NoError(t, err)

	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), newModelServerWithProfileRef("default", "ms", "p1"), metav1.CreateOptions{})
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	kthenaFactory.Start(stop)

	go RunWithLeaderElection(kubeClient, RouterLeaderLeaseName,
		func(ctx context.Context) { _ = leaderCtrl.Run(ctx) }, stop)
	go RunWithLeaderElection(kubeClient, RouterLeaderLeaseName,
		func(ctx context.Context) { _ = standbyCtrl.Run(ctx) }, stop)

	// Exactly one reporter writes, exactly once; the standby never does.
	require.Eventually(t, func() bool {
		return countModelServerStatusUpdates(kthenaClient) == 1
	}, 5*time.Second, 50*time.Millisecond, "the leader reports its view once")
	time.Sleep(time.Second)
	assert.Equal(t, 1, countModelServerStatusUpdates(kthenaClient),
		"the standby must never write the condition")
}
