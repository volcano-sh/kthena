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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	informersv1alpha1 "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

// newProfileStatusTestController builds a ProfileStatusController wired to a
// fake kthena clientset.
func newProfileStatusTestController(t *testing.T) (*ProfileStatusController, *kthenafake.Clientset, informersv1alpha1.SharedInformerFactory) {
	t.Helper()
	kthenaClient := kthenafake.NewSimpleClientset()
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)
	controller, err := NewProfileStatusController(kthenaInformerFactory, kthenaClient)
	require.NoError(t, err)
	return controller, kthenaClient, kthenaInformerFactory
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
// reported by reportSchedulerProfileCondition for each outcome, and that an
// unchanged condition is not written again.
func TestProfileStatusController_SchedulerProfileCondition(t *testing.T) {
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
			name:       "profile exists",
			profile:    builtProfile("p1"),
			wantStatus: metav1.ConditionTrue,
			wantReason: aiv1alpha1.SchedulerProfileResolvedReasonResolved,
		},
		{
			// The local plugin chain's build outcome does not affect the
			// condition.
			name: "profile exists with unbuildable spec",
			profile: &aiv1alpha1.SchedulerProfile{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p1"},
				Spec: aiv1alpha1.SchedulerProfileSpec{
					Plugins: aiv1alpha1.Plugins{
						Score: []aiv1alpha1.PluginWithWeight{{Name: "no-such-plugin", Weight: 1}},
					},
				},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: aiv1alpha1.SchedulerProfileResolvedReasonResolved,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

			if tt.profile != nil {
				require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().
					Informer().GetIndexer().Add(tt.profile))
			}

			ms := newModelServerWithProfileRef("default", "ms", "p1")
			_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
				context.Background(), ms, metav1.CreateOptions{})
			require.NoError(t, err)

			controller.reportSchedulerProfileCondition(ms)

			got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
				context.Background(), "ms", metav1.GetOptions{})
			require.NoError(t, err)
			require.Len(t, got.Status.Conditions, 1)
			cond := got.Status.Conditions[0]
			assert.Equal(t, aiv1alpha1.SchedulerProfileResolvedConditionType, cond.Type)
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
		controller, kthenaClient, _ := newProfileStatusTestController(t)

		ms := newModelServerWithProfileRef("default", "ms", "")
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)
		kthenaClient.ClearActions()

		controller.reportSchedulerProfileCondition(ms)

		assert.Empty(t, kthenaClient.Actions())
	})
}

// TestProfileStatusController_ReportsResolvedOnSync verifies the full Run
// flow: an existing ModelServer referencing an existing profile gets its
// condition written by the controller's own event path.
func TestProfileStatusController_ReportsResolvedOnSync(t *testing.T) {
	controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kthenaClient.NetworkingV1alpha1().SchedulerProfiles("default").Create(
		context.Background(), builtProfile("p1"), metav1.CreateOptions{})
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	kthenaInformerFactory.Start(stop)
	go func() { _ = controller.Run(stop) }()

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

// TestProfileStatusController_ProfileArrivalConverges verifies the closed loop:
// a ModelServer referencing a missing profile first reports NotFound, and the
// SchedulerProfile informer event flips it to Resolved once the profile lands
// — with no other event in between.
func TestProfileStatusController_ProfileArrivalConverges(t *testing.T) {
	controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	kthenaInformerFactory.Start(stop)
	go func() { _ = controller.Run(stop) }()

	// Step 1: profile does not exist yet — NotFound is reported.
	assert.Eventually(t, func() bool {
		got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
			context.Background(), "ms", metav1.GetOptions{})
		return err == nil && len(got.Status.Conditions) == 1 &&
			got.Status.Conditions[0].Reason == aiv1alpha1.SchedulerProfileResolvedReasonNotFound
	}, 5*time.Second, 50*time.Millisecond, "missing profile must report NotFound")

	// Step 2: the profile lands; the SchedulerProfile informer event
	// re-enqueues the referencing ModelServer, which now reports Resolved.
	_, err = kthenaClient.NetworkingV1alpha1().SchedulerProfiles("default").Create(
		context.Background(), builtProfile("p1"), metav1.CreateOptions{})
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
			context.Background(), "ms", metav1.GetOptions{})
		return err == nil && len(got.Status.Conditions) == 1 &&
			got.Status.Conditions[0].Reason == aiv1alpha1.SchedulerProfileResolvedReasonResolved
	}, 5*time.Second, 50*time.Millisecond, "profile arrival must converge the condition to Resolved")
}

// TestProfileStatusController_EnqueueModelServersReferencingProfile verifies a
// profile event enqueues exactly the ModelServers referencing that profile.
func TestProfileStatusController_EnqueueModelServersReferencingProfile(t *testing.T) {
	controller, _, kthenaInformerFactory := newProfileStatusTestController(t)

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
	controller, kthenaClient, _ := newProfileStatusTestController(t)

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
	controller, _, _ := newProfileStatusTestController(t)

	assert.False(t, controller.HasSynced())
	controller.initialSync.Store(true)
	assert.True(t, controller.HasSynced())
}

// TestProfileStatusController_ReferenceRemovedClearsCondition verifies that
// removing the SchedulerProfile reference clears the condition (the
// ModelServer falls back to the global chain) instead of leaving a stale one.
func TestProfileStatusController_ReferenceRemovedClearsCondition(t *testing.T) {
	controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

	require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().
		Informer().GetIndexer().Add(builtProfile("p1")))

	ms := newModelServerWithProfileRef("default", "ms", "p1")
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)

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
		controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

		require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().
			Informer().GetIndexer().Add(builtProfile("p1")))

		ms := newModelServerWithProfileRef("default", "ms", "p1")
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)

		kthenaClient.PrependReactor("update", "modelservers", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
		})

		require.Error(t, controller.reportSchedulerProfileCondition(ms),
			"a failed status write must be returned so the workqueue retries")
	})

	t.Run("not found is not retried", func(t *testing.T) {
		controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

		require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().
			Informer().GetIndexer().Add(builtProfile("p1")))

		ms := newModelServerWithProfileRef("default", "ms", "p1")
		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		require.NoError(t, err)

		kthenaClient.PrependReactor("update", "modelservers", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewNotFound(aiv1alpha1.Resource("modelservers"), "ms")
		})

		require.NoError(t, controller.reportSchedulerProfileCondition(ms),
			"a ModelServer that is already gone needs no retry")
	})

	t.Run("clear failure is retried", func(t *testing.T) {
		controller, kthenaClient, _ := newProfileStatusTestController(t)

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
	controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

	require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().
		Informer().GetIndexer().Add(builtProfile("p1")))
	ms := newModelServerWithProfileRef("default", "ms", "p1")
	require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().GetIndexer().Add(ms))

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
	controller, kthenaClient, kthenaInformerFactory := newProfileStatusTestController(t)

	require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().
		Informer().GetIndexer().Add(builtProfile("p1")))
	ms := newModelServerWithProfileRef("default", "ms", "p1")
	require.NoError(t, kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().GetIndexer().Add(ms))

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
	controller, kthenaClient, factory := newProfileStatusTestController(t)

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

// modelServerStatusWrites returns the objects written to the ModelServer
// status subresource, one per write.
func modelServerStatusWrites(kthenaClient *kthenafake.Clientset) []*aiv1alpha1.ModelServer {
	var writes []*aiv1alpha1.ModelServer
	for _, action := range kthenaClient.Actions() {
		if action.GetVerb() != "update" ||
			action.GetResource().Resource != "modelservers" ||
			action.GetSubresource() != "status" {
			continue
		}
		if update, ok := action.(k8stesting.UpdateAction); ok {
			if ms, ok := update.GetObject().(*aiv1alpha1.ModelServer); ok {
				writes = append(writes, ms)
			}
		}
	}
	return writes
}

// TestProfileStatusController_ReplicasWriteTheSameCondition covers the review
// scenario: identical resources yield the same condition regardless of local
// build outcomes, so replicas converge instead of flipping it.
func TestProfileStatusController_ReplicasWriteTheSameCondition(t *testing.T) {
	kthenaClient := kthenafake.NewSimpleClientset()
	kthenaFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// The profile exists in the control plane, while its plugin list cannot be
	// built by any local plugin chain: the condition must still be Resolved.
	profile := &aiv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p1"},
		Spec: aiv1alpha1.SchedulerProfileSpec{
			Plugins: aiv1alpha1.Plugins{
				Score: []aiv1alpha1.PluginWithWeight{{Name: "no-such-plugin", Weight: 1}},
			},
		},
	}
	_, err := kthenaClient.NetworkingV1alpha1().SchedulerProfiles("default").Create(
		context.Background(), profile, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), newModelServerWithProfileRef("default", "ms", "p1"), metav1.CreateOptions{})
	require.NoError(t, err)

	// Both replicas are created before the factory starts: only informers
	// registered at Start time are ever started. They share the
	// factory-cached informers, so both handlers see every event.
	replicaA, err := NewProfileStatusController(kthenaFactory, kthenaClient)
	require.NoError(t, err)
	replicaB, err := NewProfileStatusController(kthenaFactory, kthenaClient)
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	kthenaFactory.Start(stop)
	go func() { _ = replicaA.Run(stop) }()
	go func() { _ = replicaB.Run(stop) }()

	require.Eventually(t, func() bool {
		got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
			context.Background(), "ms", metav1.GetOptions{})
		if err != nil || len(got.Status.Conditions) != 1 {
			return false
		}
		cond := got.Status.Conditions[0]
		return cond.Type == aiv1alpha1.SchedulerProfileResolvedConditionType &&
			cond.Status == metav1.ConditionTrue &&
			cond.Reason == aiv1alpha1.SchedulerProfileResolvedReasonResolved
	}, 5*time.Second, 50*time.Millisecond, "identical resources must resolve the same way")

	// Every write, whichever replica made it, must carry the same condition:
	// with two replicas each can write at most once and then the writes stop.
	time.Sleep(time.Second)
	writes := modelServerStatusWrites(kthenaClient)
	require.NotEmpty(t, writes)
	assert.LessOrEqual(t, len(writes), 2, "identical replicas must converge without ping-pong")
	for _, w := range writes {
		require.Len(t, w.Status.Conditions, 1)
		cond := w.Status.Conditions[0]
		assert.Equal(t, aiv1alpha1.SchedulerProfileResolvedConditionType, cond.Type)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, aiv1alpha1.SchedulerProfileResolvedReasonResolved, cond.Reason)
	}
}

// TestProfileStatusController_DelayedStatusUpdateConverges verifies that a
// delayed ProfileNotFound update (same generation) still wakes the controller
// after the SchedulerProfile is recreated, so the condition returns to Resolved.
func TestProfileStatusController_DelayedStatusUpdateConverges(t *testing.T) {
	controller, kthenaClient, factory := newProfileStatusTestController(t)

	// The recreated SchedulerProfile is already in the informer cache.
	require.NoError(t, factory.Networking().V1alpha1().SchedulerProfiles().
		Informer().GetIndexer().Add(builtProfile("p1")))

	// The API server holds the stale ProfileNotFound write from the
	// delete -> recreate window.
	apiMS := newModelServerWithProfileRef("default", "ms", "p1")
	apiMS.Generation = 1
	apiMS.Status.Conditions = []metav1.Condition{{
		Type:               aiv1alpha1.SchedulerProfileResolvedConditionType,
		Status:             metav1.ConditionFalse,
		Reason:             aiv1alpha1.SchedulerProfileResolvedReasonNotFound,
		Message:            "SchedulerProfile \"default/p1\" not found",
		ObservedGeneration: 1,
	}}
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), apiMS, metav1.CreateOptions{})
	require.NoError(t, err)

	// The ModelServer informer cache still serves the previous Resolved=True
	// state because the watch event for the False write is delayed.
	cachedMS := apiMS.DeepCopy()
	cachedMS.Status.Conditions = []metav1.Condition{{
		Type:               aiv1alpha1.SchedulerProfileResolvedConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             aiv1alpha1.SchedulerProfileResolvedReasonResolved,
		Message:            "SchedulerProfile \"default/p1\" exists",
		ObservedGeneration: 1,
	}}
	indexer := factory.Networking().V1alpha1().ModelServers().Informer().GetIndexer()
	require.NoError(t, indexer.Add(cachedMS))

	// The delayed watch event arrives with an unchanged generation: the
	// condition change must enqueue the ModelServer.
	controller.onModelServerUpdate(cachedMS, apiMS)
	require.Equal(t, 1, controller.workqueue.Len(),
		"a same-generation SchedulerProfileResolved condition change must enqueue")
	obj, shutdown := controller.workqueue.Get()
	require.False(t, shutdown)
	controller.workqueue.Done(obj)
	controller.workqueue.Forget(obj)
	require.Equal(t, "default/ms", obj)

	// The informer applies the delayed event to its cache before the queued
	// key is synced, so the sync sees the stale False status and rewrites it.
	require.NoError(t, indexer.Update(apiMS))
	require.NoError(t, controller.syncHandler("default/ms"))

	got, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Get(
		context.Background(), "ms", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, got.Status.Conditions, 1)
	assert.Equal(t, aiv1alpha1.SchedulerProfileResolvedConditionType, got.Status.Conditions[0].Type)
	assert.Equal(t, metav1.ConditionTrue, got.Status.Conditions[0].Status)
	assert.Equal(t, aiv1alpha1.SchedulerProfileResolvedReasonResolved, got.Status.Conditions[0].Reason)
}
