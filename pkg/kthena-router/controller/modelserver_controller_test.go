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

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	informersv1alpha1 "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

type fakePodRuntimeInspector struct{}

func (fakePodRuntimeInspector) GetPodMetrics(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
	return map[string]float64{
		utils.KVCacheUsage:      0.5,
		utils.RequestWaitingNum: 10,
		utils.RequestRunningNum: 5,
	}, nil
}

func (fakePodRuntimeInspector) GetPodModels(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
	return []string{"test-model"}, nil
}

func newStoreWithMockBackend() datastore.Store {
	return datastore.New(datastore.WithPodRuntimeInspector(fakePodRuntimeInspector{}))
}

func TestModelServerController_ModelServerLifecycle(t *testing.T) {
	// Create fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// Create store
	store := newStoreWithMockBackend()

	// Create controller
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)
	modelServerIndexer := kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().GetIndexer()

	stop := make(chan struct{})
	defer close(stop)

	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)

	// Test Case 1: ModelServer Creation
	t.Run("ModelServerCreate", func(t *testing.T) {
		ms := &aiv1alpha1.ModelServer{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-modelserver",
			},
			Spec: aiv1alpha1.ModelServerSpec{
				InferenceEngine: aiv1alpha1.VLLM,
				WorkloadSelector: &aiv1alpha1.WorkloadSelector{
					MatchLabels: map[string]string{
						"app": "test-model",
					},
				},
			},
		}

		// Wait for cache to sync gracefully
		if !waitForCacheSync(t, 5*time.Second, controller.modelServerSynced, controller.podSynced) {
			t.Fatal("Failed to sync caches within timeout")
		}

		require.NoError(t, modelServerIndexer.Add(ms.DeepCopy()))
		_, err := controller.modelServerLister.ModelServers("default").Get("test-modelserver")
		require.NoError(t, err)

		// Simulate controller receiving the event
		controller.enqueueModelServer(ms)
		assert.Equal(t, 1, controller.workqueue.Len())

		// Process the queue item
		err = controller.syncModelServerHandler("default/test-modelserver")
		assert.NoError(t, err)

		// Verify ModelServer was added to store
		storedMS := store.GetModelServer(types.NamespacedName{
			Namespace: "default",
			Name:      "test-modelserver",
		})
		require.NotNil(t, storedMS, "ModelServer should be found in store after creation")
		assert.Equal(t, "test-modelserver", storedMS.Name)
	})

	// Test Case 2: ModelServer Update
	t.Run("ModelServerUpdate", func(t *testing.T) {
		ms := &aiv1alpha1.ModelServer{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-modelserver-update",
				Labels: map[string]string{
					"version": "v1",
				},
			},
			Spec: aiv1alpha1.ModelServerSpec{
				InferenceEngine: aiv1alpha1.VLLM,
				WorkloadSelector: &aiv1alpha1.WorkloadSelector{
					MatchLabels: map[string]string{
						"app": "test-model-update",
					},
				},
			},
		}

		require.NoError(t, modelServerIndexer.Add(ms.DeepCopy()))
		_, err := controller.modelServerLister.ModelServers("default").Get("test-modelserver-update")
		require.NoError(t, err)

		// Process initial creation
		controller.enqueueModelServer(ms)
		err = controller.syncModelServerHandler("default/test-modelserver-update")
		assert.NoError(t, err)

		// Update ModelServer
		updatedMS := ms.DeepCopy()
		updatedMS.Labels["version"] = "v2"
		updatedMS.Spec.WorkloadSelector.MatchLabels["environment"] = "production"

		require.NoError(t, modelServerIndexer.Update(updatedMS.DeepCopy()))
		cachedMS, err := controller.modelServerLister.ModelServers("default").Get("test-modelserver-update")
		require.NoError(t, err)
		assert.Equal(t, "v2", cachedMS.Labels["version"])

		// Simulate controller receiving update event
		controller.enqueueModelServer(updatedMS)
		// Clear any previous items from queue
		for controller.workqueue.Len() > 0 {
			item, _ := controller.workqueue.Get()
			controller.workqueue.Done(item)
			controller.workqueue.Forget(item)
		}
		controller.enqueueModelServer(updatedMS)
		assert.Equal(t, 1, controller.workqueue.Len())

		// Process the update
		err = controller.syncModelServerHandler("default/test-modelserver-update")
		assert.NoError(t, err)

		// Verify updated ModelServer in store
		storedMS := store.GetModelServer(types.NamespacedName{
			Namespace: "default",
			Name:      "test-modelserver-update",
		})
		require.NotNil(t, storedMS, "ModelServer should be found in store after update")
		assert.Equal(t, "v2", storedMS.Labels["version"])
		assert.Equal(t, "production", storedMS.Spec.WorkloadSelector.MatchLabels["environment"])
	})

	// Test Case 3: ModelServer Deletion
	t.Run("ModelServerDelete", func(t *testing.T) {
		ms := &aiv1alpha1.ModelServer{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-modelserver-delete",
			},
			Spec: aiv1alpha1.ModelServerSpec{
				InferenceEngine: aiv1alpha1.VLLM,
				WorkloadSelector: &aiv1alpha1.WorkloadSelector{
					MatchLabels: map[string]string{
						"app": "test-model-delete",
					},
				},
			},
		}

		require.NoError(t, modelServerIndexer.Add(ms.DeepCopy()))
		_, err := controller.modelServerLister.ModelServers("default").Get("test-modelserver-delete")
		require.NoError(t, err)

		// Process creation
		err = controller.syncModelServerHandler("default/test-modelserver-delete")
		assert.NoError(t, err)

		// Verify it exists in store
		storedMS := store.GetModelServer(types.NamespacedName{
			Namespace: "default",
			Name:      "test-modelserver-delete",
		})
		require.NotNil(t, storedMS, "ModelServer should be found in store before deletion")

		require.NoError(t, modelServerIndexer.Delete(ms.DeepCopy()))
		_, err = controller.modelServerLister.ModelServers("default").Get("test-modelserver-delete")
		assert.Error(t, err)

		// Process the deletion - this should handle the NotFound error gracefully
		err = controller.syncModelServerHandler("default/test-modelserver-delete")
		assert.NoError(t, err)

		// Verify ModelServer was removed from store
		storedMS = store.GetModelServer(types.NamespacedName{
			Namespace: "default",
			Name:      "test-modelserver-delete",
		})
		assert.Nil(t, storedMS)
	})
}

func TestModelServerController_PodLifecycle(t *testing.T) {
	// Create fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	// Create a ModelServer first to associate pods with
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-modelserver-pods",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{
					"app": "test-model-pods",
				},
			},
		},
	}
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// Create store
	store := newStoreWithMockBackend()

	// Create controller
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)

	go controller.Run(stop)

	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)
	waitForCacheSync(t, 5*time.Second, controller.modelServerSynced, controller.podSynced)

	// Test Case 1: Pod Creation (Ready Pod)
	t.Run("PodCreateReady", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-pod-ready",
				Labels: map[string]string{
					"app": "test-model-pods",
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					},
				},
			},
		}

		// Add Pod to fake client
		_, err := kubeClient.CoreV1().Pods("default").Create(
			context.Background(), pod, metav1.CreateOptions{})
		assert.NoError(t, err)

		sync := waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := store.GetPodsByModelServer(utils.GetNamespaceName(ms))
			return len(pods) > 0 && pods[0].GetPod().Name == "test-pod-ready"
		})
		assert.True(t, sync, "Pod should be found in store after creation")
	})

	// Test Case 2: Pod Creation (Not Ready Pod)
	t.Run("PodCreateNotReady", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-pod-not-ready",
				Labels: map[string]string{
					"app": "test-model-pods",
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending, // Not running
				Conditions: []corev1.PodCondition{
					{
						Type:   corev1.PodReady,
						Status: corev1.ConditionFalse,
					},
				},
			},
		}

		// Add Pod to fake client
		_, err := kubeClient.CoreV1().Pods("default").Create(
			context.Background(), pod, metav1.CreateOptions{})
		assert.NoError(t, err)

		sync := waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := controller.podLister.Pods("default").Get("test-pod-not-ready")
			return pods != nil && pods.Name == "test-pod-not-ready"
		})
		assert.True(t, sync, "Pod should be found in lister after creation")

		// Since pod is not ready, it should be deleted from store (or not added)
		// The exact verification depends on your store implementation
		sync = waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := store.GetPodsByModelServer(utils.GetNamespaceName(ms))
			return len(pods) == 1 && pods[0].GetPod().Name == "test-pod-ready"
		})
		assert.True(t, sync, "Pod should be found in store after creation")
	})

	// Test Case 3: Pod Update (Becomes Ready)
	t.Run("PodUpdateBecomesReady", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-pod-update-ready",
				Labels: map[string]string{
					"app": "test-model-pods",
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{
					{
						Type:   corev1.PodReady,
						Status: corev1.ConditionFalse,
					},
				},
			},
		}

		// Create initial pod (not ready)
		_, err := kubeClient.CoreV1().Pods("default").Create(
			context.Background(), pod, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Update pod to be ready
		updatedPod := pod.DeepCopy()
		updatedPod.Status.Phase = corev1.PodRunning
		updatedPod.Status.Conditions[0].Status = corev1.ConditionTrue

		_, err = kubeClient.CoreV1().Pods("default").Update(
			context.Background(), updatedPod, metav1.UpdateOptions{})
		assert.NoError(t, err)

		// Verify pod is now considered ready
		// The exact verification depends on your store implementation
		sync := waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := store.GetPodsByModelServer(utils.GetNamespaceName(ms))
			return len(pods) == 2 &&
				(pods[0].GetPod().Name == "test-pod-update-ready" || pods[1].GetPod().Name == "test-pod-update-ready")
		})
		assert.True(t, sync, "Pod should be found in store after update")
	})

	// Test Case 4: Pod Update (Becomes Not Ready)
	t.Run("PodUpdateBecomesNotReady", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-pod-update-not-ready",
				Labels: map[string]string{
					"app": "test-model-pods",
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					},
				},
			},
		}

		// Create initial pod (ready)
		_, err := kubeClient.CoreV1().Pods("default").Create(
			context.Background(), pod, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Verify pod was in store since it's ready
		sync := waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := store.GetPodsByModelServer(utils.GetNamespaceName(ms))
			return len(pods) == 3
		})
		assert.True(t, sync, "Pod should be found in store after creation")

		// Update pod to not ready
		updatedPod := pod.DeepCopy()
		updatedPod.Status.Phase = corev1.PodFailed
		updatedPod.Status.Conditions[0].Status = corev1.ConditionFalse

		_, err = kubeClient.CoreV1().Pods("default").Update(
			context.Background(), updatedPod, metav1.UpdateOptions{})
		assert.NoError(t, err)

		// Verify pod was removed from store since it's not ready
		sync = waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := store.GetPodsByModelServer(utils.GetNamespaceName(ms))
			return len(pods) == 2 && (pods[0].GetPod().Name != "test-pod-update-not-ready" && pods[1].GetPod().Name != "test-pod-update-not-ready")
		})
		assert.True(t, sync, "Pod should not be found in store after creation")
	})

	// Test Case 5: Pod Deletion
	t.Run("PodDelete", func(t *testing.T) {
		// Delete all pods
		for _, podName := range []string{"test-pod-ready", "test-pod-not-ready", "test-pod-update-ready", "test-pod-update-not-ready"} {
			err = kubeClient.CoreV1().Pods("default").Delete(
				context.Background(), podName, metav1.DeleteOptions{})
			assert.NoError(t, err)
		}

		// Verify pod was removed from store
		// Verify pod was removed from store since it's not ready
		sync := waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := store.GetPodsByModelServer(utils.GetNamespaceName(ms))
			return len(pods) == 0
		})
		assert.True(t, sync, "Pod should not be found in store after deletion")
	})
}

func TestModelServerController_ErrorHandling(t *testing.T) {
	// Create fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// Create store
	store := newStoreWithMockBackend()

	// Create controller
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	// Test Case 1: Invalid ModelServer Key
	t.Run("InvalidModelServerKey", func(t *testing.T) {
		err := controller.syncModelServerHandler("invalid-key-format")
		assert.NoError(t, err) // Should handle gracefully and return nil
	})

	// Test Case 2: Invalid Pod Key
	t.Run("InvalidPodKey", func(t *testing.T) {
		err := controller.syncPodHandler("invalid-key-format")
		assert.NoError(t, err) // Should handle gracefully and return nil
	})

	// Test Case 3: Non-existent ModelServer
	t.Run("NonExistentModelServer", func(t *testing.T) {
		err := controller.syncModelServerHandler("default/non-existent-modelserver")
		assert.NoError(t, err) // Should handle NotFound error gracefully
	})

	// Test Case 4: Non-existent Pod
	t.Run("NonExistentPod", func(t *testing.T) {
		err := controller.syncPodHandler("default/non-existent-pod")
		assert.NoError(t, err) // Should handle NotFound error gracefully
	})
}

func TestModelServerController_WorkQueueProcessing(t *testing.T) {
	// Create fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// Create store
	store := newStoreWithMockBackend()

	// Create controller
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	// Test Case 1: Initial Sync Signal
	t.Run("InitialSyncSignal", func(t *testing.T) {
		// Add initial sync signal (empty QueueItem)
		controller.workqueue.Add(QueueItem{})
		assert.Equal(t, 1, controller.workqueue.Len())

		// Process the initial sync signal
		processed := controller.processNextWorkItem()
		assert.True(t, processed)
		assert.True(t, controller.HasSynced())
		assert.Equal(t, 0, controller.workqueue.Len())
	})

	// Test Case 2: Unknown Resource Type
	t.Run("UnknownResourceType", func(t *testing.T) {
		unknownItem := QueueItem{
			ResourceType: "UnknownType",
			Key:          "default/unknown-resource",
		}

		controller.workqueue.Add(unknownItem)
		assert.Equal(t, 1, controller.workqueue.Len())

		// Process unknown resource type
		processed := controller.processNextWorkItem()
		assert.True(t, processed)
		assert.Equal(t, 0, controller.workqueue.Len())
	})

	// Test Case 3: Multiple Queue Items
	t.Run("MultipleQueueItems", func(t *testing.T) {
		// Add multiple items to queue
		items := []QueueItem{
			{ResourceType: ResourceTypeModelServer, Key: "default/ms1"},
			{ResourceType: ResourceTypePod, Key: "default/pod1"},
			{ResourceType: ResourceTypeModelServer, Key: "default/ms2"},
			{ResourceType: ResourceTypePod, Key: "default/pod2"},
		}

		for _, item := range items {
			controller.workqueue.Add(item)
		}
		assert.Equal(t, 4, controller.workqueue.Len())

		// Process all items
		processedCount := 0
		for controller.workqueue.Len() > 0 {
			processed := controller.processNextWorkItem()
			assert.True(t, processed)
			processedCount++
		}
		assert.Equal(t, 4, processedCount)
		assert.Equal(t, 0, controller.workqueue.Len())
	})
}

func TestModelServerController_PodSelectionLogic(t *testing.T) {
	// Create fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// Create store
	store := newStoreWithMockBackend()

	// Create controller
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	go controller.Run(stop)
	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)
	require.True(t, waitForCacheSync(t, 5*time.Second, controller.modelServerSynced, controller.podSynced))

	// Test Case: Pod with Non-matching Labels
	t.Run("PodWithNonMatchingLabels", func(t *testing.T) {
		// Create ModelServer with specific selector
		ms := &aiv1alpha1.ModelServer{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-modelserver-selector",
			},
			Spec: aiv1alpha1.ModelServerSpec{
				InferenceEngine: aiv1alpha1.VLLM,
				WorkloadSelector: &aiv1alpha1.WorkloadSelector{
					MatchLabels: map[string]string{
						"app":     "specific-model",
						"version": "v1",
					},
				},
			},
		}

		_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Create pod with non-matching labels
		podNonMatching := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-pod-non-matching",
				Labels: map[string]string{
					"app":     "different-model", // Doesn't match ModelServer selector
					"version": "v2",
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					},
				},
			},
		}

		_, err = kubeClient.CoreV1().Pods("default").Create(
			context.Background(), podNonMatching, metav1.CreateOptions{})
		assert.NoError(t, err)

		waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := controller.podLister.Pods("default").Get("test-pod-non-matching")
			return pods != nil && pods.Name == "test-pod-non-matching"
		})

		// Process the pod - should not be associated with ModelServer
		controller.enqueuePod(podNonMatching)
		err = controller.syncPodHandler("default/test-pod-non-matching")
		assert.NoError(t, err)

		// Create pod with matching labels
		podMatching := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-pod-matching",
				Labels: map[string]string{
					"app":     "specific-model", // Matches ModelServer selector
					"version": "v1",
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					},
				},
			},
		}

		_, err = kubeClient.CoreV1().Pods("default").Create(
			context.Background(), podMatching, metav1.CreateOptions{})
		assert.NoError(t, err)

		sync := waitForObjectInCache(t, 2*time.Second, func() bool {
			pods, _ := store.GetPodsByModelServer(utils.GetNamespaceName(ms))
			return len(pods) > 0 && pods[0].GetPod().Name == "test-pod-matching"
		})
		assert.True(t, sync, "Pod should be found in store after creation")
	})
}

func TestModelServerController_ComprehensiveLifecycleTest(t *testing.T) {
	// Create a comprehensive test that tests the full workflow
	// with proper informer setup and timing
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	// Create and add resources to fake clients BEFORE starting informers
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "integration-modelserver",
			Labels: map[string]string{
				"version": "v1",
			},
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{
					"app": "integration-model",
				},
			},
		},
	}

	readyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "ready-pod",
			Labels: map[string]string{
				"app": "integration-model",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	notReadyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "not-ready-pod",
			Labels: map[string]string{
				"app": "integration-model",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionFalse,
				},
			},
		},
	}

	// Add resources to fake clients
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("test-ns").Create(
		context.Background(), ms, metav1.CreateOptions{})
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), readyPod, metav1.CreateOptions{})
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods("test-ns").Create(
		context.Background(), notReadyPod, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create informer factories and start them
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	stopCh := make(chan struct{})
	defer close(stopCh)

	// Create controller and store
	store := newStoreWithMockBackend()
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	kthenaInformerFactory.Start(stopCh)
	kubeInformerFactory.Start(stopCh)

	waitForObjectInCache(t, 2*time.Second, func() bool {
		ms, err := controller.modelServerLister.ModelServers("test-ns").Get("integration-modelserver")
		return err == nil && ms.Name == "integration-modelserver"
	})

	// Test ModelServer processing
	err = controller.syncModelServerHandler("test-ns/integration-modelserver")
	assert.NoError(t, err)

	waitForObjectInCache(t, 2*time.Second, func() bool {
		ret, err := controller.podLister.Pods("test-ns").List(labels.Everything())
		return err == nil && len(ret) == 2
	})

	// Test Pod processing
	err = controller.syncPodHandler("test-ns/ready-pod")
	assert.NoError(t, err)

	err = controller.syncPodHandler("test-ns/not-ready-pod")
	assert.NoError(t, err)

	// Test update scenario
	updatedMS := ms.DeepCopy()
	updatedMS.Labels["version"] = "v2"
	updatedMS.Spec.InferenceEngine = aiv1alpha1.SGLang

	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("test-ns").Update(
		context.Background(), updatedMS, metav1.UpdateOptions{})
	assert.NoError(t, err)

	// Wait for update to propagate gracefully
	if !waitForCacheSync(t, 5*time.Second, controller.modelServerSynced) {
		t.Log("Cache sync timeout after update - proceeding anyway")
	}

	// Wait for the updated object to be available in cache
	found := waitForObjectInCache(t, 2*time.Second, func() bool {
		ms, err := controller.modelServerLister.ModelServers("test-ns").Get("integration-modelserver")
		if err != nil {
			return false
		}
		// Check if the update is reflected
		return ms.Labels["version"] == "v2"
	})
	assert.True(t, found, "Updated ModelServer should be found in cache after update")

	// Process the update
	err = controller.syncModelServerHandler("test-ns/integration-modelserver")
	assert.NoError(t, err)

	// Verify update
	storedMS := store.GetModelServer(types.NamespacedName{
		Namespace: "test-ns",
		Name:      "integration-modelserver",
	})
	if storedMS != nil {
		assert.Equal(t, "v2", storedMS.Labels["version"])
		assert.Equal(t, aiv1alpha1.SGLang, storedMS.Spec.InferenceEngine)
	}

	// Test error handling for non-existent resources
	err = controller.syncModelServerHandler("test-ns/non-existent-modelserver")
	assert.NoError(t, err) // This should work fine for pods

	err = controller.syncPodHandler("test-ns/non-existent-pod")
	assert.NoError(t, err) // This should work fine for pods
}

// TestModelServerController_SharedPods tests a scenario where:
// 1. We sync a modelserver (ms1) with corresponding pods
// 2. These pods also belong to another modelserver (ms2)
// 3. Then we sync the second modelserver (ms2)
// 4. Verify that GetPodsByModelServer(ms2) returns all pods correctly
func TestModelServerController_SharedPods(t *testing.T) {
	// Create fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	// Create two ModelServers with the same selector (so they match the same pods)
	ms1 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "model1",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{
					"app": "shared-model",
				},
			},
		},
	}
	ms2 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "model2",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{
					"app": "shared-model",
				},
			},
		},
	}

	// Create pods that match both ModelServers' selectors
	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod1",
			Labels: map[string]string{
				"app": "shared-model",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod2",
			Labels: map[string]string{
				"app": "shared-model",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	// Add resources to fake clients
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms1, metav1.CreateOptions{})
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods("default").Create(
		context.Background(), pod1, metav1.CreateOptions{})
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods("default").Create(
		context.Background(), pod2, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// Create store
	store := newStoreWithMockBackend()

	// Create controller
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)

	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)

	// Wait for caches to sync
	if !waitForCacheSync(t, 5*time.Second, controller.modelServerSynced, controller.podSynced) {
		t.Fatal("Failed to sync caches within timeout")
	}

	// Wait for objects to be available in cache
	waitForObjectInCache(t, 2*time.Second, func() bool {
		_, err := controller.modelServerLister.ModelServers("default").Get("model1")
		return err == nil
	})

	waitForObjectInCache(t, 2*time.Second, func() bool {
		_, err := controller.podLister.Pods("default").Get("pod1")
		return err == nil
	})

	waitForObjectInCache(t, 2*time.Second, func() bool {
		_, err := controller.podLister.Pods("default").Get("pod2")
		return err == nil
	})

	ms1Name := utils.GetNamespaceName(ms1)
	pod1Name := utils.GetNamespaceName(pod1)
	pod2Name := utils.GetNamespaceName(pod2)

	// Step 1: Sync first modelserver (ms1) using syncModelServerHandler
	err = controller.syncModelServerHandler("default/model1")
	assert.NoError(t, err)

	// Step 2: Sync pods using syncPodHandler (this will make pods belong to both ms1 and ms2)
	err = controller.syncPodHandler("default/pod1")
	assert.NoError(t, err)
	err = controller.syncPodHandler("default/pod2")
	assert.NoError(t, err)

	// Step 3: Add ms2 to fake client and sync it
	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms2, metav1.CreateOptions{})
	assert.NoError(t, err)

	waitForObjectInCache(t, 2*time.Second, func() bool {
		_, err := controller.modelServerLister.ModelServers("default").Get("model2")
		return err == nil
	})

	// Sync second modelserver (ms2) using syncModelServerHandler
	ms2Name := utils.GetNamespaceName(ms2)
	err = controller.syncModelServerHandler("default/model2")
	assert.NoError(t, err)

	// Step 4: Verify GetPodsByModelServer(ms2) returns all pods
	pods, err := store.GetPodsByModelServer(ms2Name)
	assert.NoError(t, err)
	assert.Len(t, pods, 2, "ms2 should have 2 pods")

	// Verify both pods are present
	podNames := make(map[types.NamespacedName]bool)
	for _, pod := range pods {
		podNames[utils.GetNamespaceName(pod.Pod)] = true
	}
	assert.True(t, podNames[pod1Name], "pod1 should be returned for ms2")
	assert.True(t, podNames[pod2Name], "pod2 should be returned for ms2")

	// Verify ms1 also has both pods
	podsMS1, err := store.GetPodsByModelServer(ms1Name)
	assert.NoError(t, err)
	assert.Len(t, podsMS1, 2, "ms1 should also have 2 pods")

	// Verify pods reference both model servers
	pod1Info := store.GetPodInfo(pod1Name)
	assert.NotNil(t, pod1Info)
	assert.True(t, pod1Info.HasModelServer(ms1Name), "pod1 should reference ms1")
	assert.True(t, pod1Info.HasModelServer(ms2Name), "pod1 should reference ms2")

	pod2Info := store.GetPodInfo(pod2Name)
	assert.NotNil(t, pod2Info)
	assert.True(t, pod2Info.HasModelServer(ms1Name), "pod2 should reference ms1")
	assert.True(t, pod2Info.HasModelServer(ms2Name), "pod2 should reference ms2")
}

// Helper functions for testing

// TestModelServerController_TransportRegistry verifies the controller drives
// the per-ModelServer transport registry on add/update/delete.
func TestModelServerController_TransportRegistry(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	store := newStoreWithMockBackend()
	registry := common.NewTransportRegistry()
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		registry,
	)
	require.NoError(t, err)

	modelServerIndexer := kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().GetIndexer()

	stop := make(chan struct{})
	defer close(stop)
	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)
	waitForCacheSync(t, 5*time.Second, controller.modelServerSynced, controller.podSynced)

	perHost := int32(128)
	msName := types.NamespacedName{Namespace: "default", Name: "ms-connpool"}
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ms-connpool"},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "ms-connpool"},
			},
			TrafficPolicy: &aiv1alpha1.TrafficPolicy{
				ConnectionPool: &aiv1alpha1.ConnectionPool{
					MaxIdleConnectionsPerHost: &perHost,
				},
			},
		},
	}

	// Add: registry should create a transport matching the config.
	require.NoError(t, modelServerIndexer.Add(ms.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/ms-connpool"))
	got := registry.Get(msName)
	require.NotNil(t, got)
	assert.Equal(t, 128, got.MaxIdleConnsPerHost)

	// Update with a new per-host value: registry should rebuild.
	newPerHost := int32(32)
	updated := ms.DeepCopy()
	updated.Spec.TrafficPolicy.ConnectionPool.MaxIdleConnectionsPerHost = &newPerHost
	require.NoError(t, modelServerIndexer.Update(updated.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/ms-connpool"))
	got = registry.Get(msName)
	require.NotNil(t, got)
	assert.Equal(t, 32, got.MaxIdleConnsPerHost)

	// Update that drops trafficPolicy: registry keeps an isolated default pool
	// (issue #1734 — omitting connectionPool still isolates the ModelServer).
	updated2 := ms.DeepCopy()
	updated2.Spec.TrafficPolicy = nil
	require.NoError(t, modelServerIndexer.Update(updated2.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/ms-connpool"))
	got = registry.Get(msName)
	require.NotNil(t, got, "omitted connectionPool must still yield an isolated default transport")
	assert.Equal(t, common.DefaultPoolConfig().MaxIdleConnsPerHost, got.MaxIdleConnsPerHost)

	// Delete: registry entry removed, store also cleared.
	require.NoError(t, modelServerIndexer.Delete(ms.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/ms-connpool"))
	assert.Nil(t, registry.Get(msName))
	assert.Nil(t, store.GetModelServer(msName))
}

// waitForCacheSync waits for the informer caches to sync with a timeout
func waitForCacheSync(t *testing.T, timeout time.Duration, cacheSyncWaiters ...cache.InformerSynced) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if !cache.WaitForCacheSync(ctx.Done(), cacheSyncWaiters...) {
		t.Logf("Cache sync timeout after %v - some caches may not be synced", timeout)
		return false
	}
	return true
}

// waitForObjectInCache waits for a specific object to appear in the cache
func waitForObjectInCache(t *testing.T, timeout time.Duration, checkFunc func() bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			t.Logf("Object not found in cache after %v timeout", timeout)
			return false
		case <-ticker.C:
			if checkFunc() {
				return true
			}
		}
	}
}

// TestModelServerController_TerminatingPodTracked verifies that a Pod with a
// deletionTimestamp stays in the store (tracked for the drain) but is excluded
// from scheduling candidates, and is cleared on object deletion.
func TestModelServerController_TerminatingPodTracked(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-modelserver-terminating",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "terminating-test"},
			},
		},
	}
	_, err := kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)

	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)
	store := newStoreWithMockBackend()
	controller, err := NewModelServerController(
		kthenaInformerFactory, kubeInformerFactory, store, common.NewTransportRegistry())
	require.NoError(t, err)

	stop := make(chan struct{})
	defer close(stop)
	go controller.Run(stop)
	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)
	waitForCacheSync(t, 5*time.Second, controller.modelServerSynced, controller.podSynced)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "terminating-pod",
			Labels:    map[string]string{"app": "terminating-test"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "engine"}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	_, err = kubeClient.CoreV1().Pods("default").Create(
		context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	msName := types.NamespacedName{Namespace: "default", Name: ms.Name}
	podName := types.NamespacedName{Namespace: "default", Name: pod.Name}
	assert.True(t, waitForObjectInCache(t, 5*time.Second, func() bool {
		pods, err := store.GetPodsByModelServer(msName)
		return err == nil && len(pods) == 1
	}), "ready pod should be tracked by the first ModelServer")

	now := metav1.Now()
	pod.DeletionTimestamp = &now
	_, err = kubeClient.CoreV1().Pods("default").Update(
		context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)

	assert.True(t, waitForObjectInCache(t, 5*time.Second, func() bool {
		pods, err := store.GetSchedulablePodsByModelServer(msName)
		return err == nil && len(pods) == 0
	}), "terminating pod must be excluded from scheduling candidates")

	assert.True(t, waitForObjectInCache(t, 5*time.Second, func() bool {
		info := store.GetPodInfo(podName)
		return info != nil && info.IsDraining()
	}), "terminating pod must stay tracked in the store for the drain")

	// A ModelServer resync must preserve the existing PodInfo.
	before := store.GetPodInfo(podName)
	require.NotNil(t, before)

	require.NoError(t, controller.syncModelServerHandler(
		"default/test-modelserver-terminating",
	))

	require.Same(t, before, store.GetPodInfo(podName),
		"ModelServer resync must preserve the existing PodInfo")

	pods, err := store.GetPodsByModelServer(msName)
	require.NoError(t, err)
	require.Len(t, pods, 1, "terminating pod must remain associated with the first ModelServer")

	info := store.GetPodInfo(podName)
	require.NotNil(t, info, "ModelServer resync must not remove the terminating pod")
	assert.True(t, info.IsDraining(), "terminating pod must remain draining after ModelServer resync")

	ms2Name := types.NamespacedName{
		Namespace: "default",
		Name:      "test-modelserver-terminating-secondary",
	}
	info = store.GetPodInfo(podName)
	require.NotNil(t, info)
	assert.True(t, info.HasModelServer(msName))
	assert.False(t, info.HasModelServer(ms2Name))

	ms2 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      ms2Name.Name,
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "terminating-test"},
			},
		},
	}
	_, err = kthenaClient.NetworkingV1alpha1().ModelServers("default").Create(
		context.Background(), ms2, metav1.CreateOptions{})
	require.NoError(t, err)

	assert.True(t, waitForObjectInCache(t, 5*time.Second, func() bool {
		_, err := controller.modelServerLister.ModelServers("default").Get(ms2.Name)
		return err == nil
	}), "second ModelServer should be available in the informer cache")

	// Wait for the controller worker to bind the second ModelServer.
	// No additional Pod update should be needed.
	assert.True(t, waitForObjectInCache(t, 5*time.Second, func() bool {
		info := store.GetPodInfo(podName)
		return info != nil && info.HasModelServer(ms2Name)
	}), "second ModelServer should bind the already-draining Pod without another Pod update")

	info = store.GetPodInfo(podName)
	require.NotNil(t, info)
	assert.True(t, info.HasModelServer(msName))
	assert.True(t, info.HasModelServer(ms2Name))

	pods, err = store.GetPodsByModelServer(ms2Name)
	require.NoError(t, err)
	require.Len(t, pods, 1, "second ModelServer must track the terminating Pod")
	require.NoError(t, store.DeleteModelServer(msName))

	info = store.GetPodInfo(podName)
	require.NotNil(t, info, "PodInfo must remain while the second ModelServer owns the Pod")
	assert.True(t, info.HasModelServer(ms2Name))

	pods, err = store.GetPodsByModelServer(ms2Name)
	require.NoError(t, err)
	require.Len(t, pods, 1, "second ModelServer must retain its Pod association")

	err = kubeClient.CoreV1().Pods("default").Delete(
		context.Background(), pod.Name, metav1.DeleteOptions{})
	require.NoError(t, err)

	assert.True(t, waitForObjectInCache(t, 5*time.Second, func() bool {
		return store.GetPodInfo(podName) == nil
	}), "deleted pod must be removed from the store")
}

func TestModelServerController_RefreshesPodEngineWhenInferenceEngineChanges(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	store := newStoreWithMockBackend()
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	modelServerIndexer := kthenaInformerFactory.Networking().
		V1alpha1().ModelServers().Informer().GetIndexer()
	podIndexer := kubeInformerFactory.Core().
		V1().Pods().Informer().GetIndexer()

	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "engine-update-test",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "engine-test"},
			},
			WorkloadPort: aiv1alpha1.WorkloadPort{Port: 8000},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "engine-test-pod",
			Labels:    map[string]string{"app": "engine-test"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.0.0.1",
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	require.NoError(t, modelServerIndexer.Add(ms.DeepCopy()))
	require.NoError(t, podIndexer.Add(pod.DeepCopy()))

	key := "default/engine-update-test"
	require.NoError(t, controller.syncModelServerHandler(key))

	podName := types.NamespacedName{
		Namespace: "default",
		Name:      "engine-test-pod",
	}

	podInfo := store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())

	updatedMS := ms.DeepCopy()
	updatedMS.Spec.InferenceEngine = aiv1alpha1.SGLang

	require.NoError(t, modelServerIndexer.Update(updatedMS.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler(key))

	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.Equal(t, string(aiv1alpha1.SGLang), podInfo.GetEngine())
}

func TestModelServerController_RefreshesPodEngineWhenModelServerSelectorChanges(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	store := newStoreWithMockBackend()
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	modelServerIndexer := kthenaInformerFactory.Networking().
		V1alpha1().ModelServers().Informer().GetIndexer()
	podIndexer := kubeInformerFactory.Core().
		V1().Pods().Informer().GetIndexer()

	ms1 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "selector-ms-1",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "selector-test"},
			},
			WorkloadPort: aiv1alpha1.WorkloadPort{Port: 8000},
		},
	}

	ms2 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "selector-ms-2",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "selector-test"},
			},
			WorkloadPort: aiv1alpha1.WorkloadPort{Port: 8000},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "selector-test-pod",
			Labels:    map[string]string{"app": "selector-test"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	require.NoError(t, modelServerIndexer.Add(ms1.DeepCopy()))
	require.NoError(t, modelServerIndexer.Add(ms2.DeepCopy()))
	require.NoError(t, podIndexer.Add(pod.DeepCopy()))

	podName := utils.GetNamespaceName(pod)
	ms1Name := utils.GetNamespaceName(ms1)
	ms2Name := utils.GetNamespaceName(ms2)

	require.NoError(t, controller.syncModelServerHandler("default/selector-ms-1"))
	require.NoError(t, controller.syncModelServerHandler("default/selector-ms-2"))

	podInfo := store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	require.True(t, podInfo.HasModelServer(ms1Name))
	require.True(t, podInfo.HasModelServer(ms2Name))
	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())

	updatedMS2 := ms2.DeepCopy()
	updatedMS2.Spec.WorkloadSelector.MatchLabels = map[string]string{
		"app": "no-longer-matches",
	}

	require.NoError(t, modelServerIndexer.Update(updatedMS2.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/selector-ms-2"))

	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo, "Pod should remain because ModelServer A still selects it")

	assert.True(t, podInfo.HasModelServer(ms1Name))
	assert.False(t, podInfo.HasModelServer(ms2Name))
	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())
}

func TestModelServerController_RefreshesSharedPodEngineAfterAllModelServersUpdate(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()

	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	store := newStoreWithMockBackend()
	controller, err := NewModelServerController(
		kthenaInformerFactory,
		kubeInformerFactory,
		store,
		common.NewTransportRegistry(),
	)
	require.NoError(t, err)

	modelServerIndexer := kthenaInformerFactory.Networking().
		V1alpha1().ModelServers().Informer().GetIndexer()
	podIndexer := kubeInformerFactory.Core().
		V1().Pods().Informer().GetIndexer()

	ms1 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "shared-ms-1",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "shared-engine-test"},
			},
			WorkloadPort: aiv1alpha1.WorkloadPort{Port: 8000},
		},
	}

	ms2 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "shared-ms-2",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				MatchLabels: map[string]string{"app": "shared-engine-test"},
			},
			WorkloadPort: aiv1alpha1.WorkloadPort{Port: 8000},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "shared-engine-pod",
			Labels:    map[string]string{"app": "shared-engine-test"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	require.NoError(t, modelServerIndexer.Add(ms1.DeepCopy()))
	require.NoError(t, modelServerIndexer.Add(ms2.DeepCopy()))
	require.NoError(t, podIndexer.Add(pod.DeepCopy()))

	podName := utils.GetNamespaceName(pod)
	ms1Name := utils.GetNamespaceName(ms1)
	ms2Name := utils.GetNamespaceName(ms2)

	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-1"))
	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-2"))

	podInfo := store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	require.True(t, podInfo.HasModelServer(ms1Name))
	require.True(t, podInfo.HasModelServer(ms2Name))
	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())

	updatedMS1 := ms1.DeepCopy()
	updatedMS1.Spec.InferenceEngine = aiv1alpha1.SGLang

	require.NoError(t, modelServerIndexer.Update(updatedMS1.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-1"))

	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.Equal(t, string(aiv1alpha1.SGLang), podInfo.GetEngine())

	updatedMS2 := ms2.DeepCopy()
	updatedMS2.Spec.InferenceEngine = aiv1alpha1.SGLang

	require.NoError(t, modelServerIndexer.Update(updatedMS2.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-2"))

	storedMS1 := store.GetModelServer(ms1Name)
	storedMS2 := store.GetModelServer(ms2Name)
	require.NotNil(t, storedMS1)
	require.NotNil(t, storedMS2)
	assert.Equal(t, aiv1alpha1.SGLang, storedMS1.Spec.InferenceEngine)
	assert.Equal(t, aiv1alpha1.SGLang, storedMS2.Spec.InferenceEngine)

	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.True(t, podInfo.HasModelServer(ms1Name))
	assert.True(t, podInfo.HasModelServer(ms2Name))
	assert.Equal(t, string(aiv1alpha1.SGLang), podInfo.GetEngine())

	// Restore both ModelServers to vLLM before testing the reverse update order.
	resetMS1 := updatedMS1.DeepCopy()
	resetMS1.Spec.InferenceEngine = aiv1alpha1.VLLM

	require.NoError(t, modelServerIndexer.Update(resetMS1.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-1"))

	// The engines still conflict because shared-ms-2 declares SGLang.
	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())

	resetMS2 := updatedMS2.DeepCopy()
	resetMS2.Spec.InferenceEngine = aiv1alpha1.VLLM

	require.NoError(t, modelServerIndexer.Update(resetMS2.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-2"))

	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())

	// Update shared-ms-2 first to verify the reverse reconciliation order.
	reverseUpdatedMS2 := resetMS2.DeepCopy()
	reverseUpdatedMS2.Spec.InferenceEngine = aiv1alpha1.SGLang

	require.NoError(t, modelServerIndexer.Update(reverseUpdatedMS2.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-2"))

	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())

	reverseUpdatedMS1 := resetMS1.DeepCopy()
	reverseUpdatedMS1.Spec.InferenceEngine = aiv1alpha1.SGLang

	require.NoError(t, modelServerIndexer.Update(reverseUpdatedMS1.DeepCopy()))
	require.NoError(t, controller.syncModelServerHandler("default/shared-ms-1"))

	podInfo = store.GetPodInfo(podName)
	require.NotNil(t, podInfo)
	assert.Equal(t, string(aiv1alpha1.SGLang), podInfo.GetEngine())
}
