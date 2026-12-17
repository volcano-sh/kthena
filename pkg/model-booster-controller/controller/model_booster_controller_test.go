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
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/convert"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/utils"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

// TestReconcile first creates a model and then checks if the ModelServing, ModelServer and ModelRoute are created as expected.
// Then the model is updated, check if ModelRoute is updated. At last, model will be deleted.
func TestReconcile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Create fake clients for Kubernetes and Kthena
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	assert.NotNil(t, controller)
	// Start controller
	go controller.Run(ctx, 1)
	assert.True(t, waitForControllerCacheSync(controller), "controller informers did not sync")
	// Load test data
	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")

	// Case1: Create a model, then model serving, model server, and model route should be created.
	// Step1. Create model
	createdModel, err := kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Create(ctx, model, metav1.CreateOptions{})
	assert.NoError(t, err)
	assert.NotNil(t, createdModel)
	// Step2. Check that model serving, model server, and model route are created
	assert.True(t, waitForCondition(func() bool {
		modelServingList, err := kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		modelServers, err := kthenaClient.NetworkingV1alpha1().ModelServers(model.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		modelRoutes, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		return len(modelServingList.Items) == 1 && len(modelServers.Items) == 1 && len(modelRoutes.Items) == 1
	}))
	// model serving should be created
	modelServingList, err := kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).List(ctx, metav1.ListOptions{})
	assert.NoError(t, err)
	assert.Len(t, modelServingList.Items, 1, "Expected 1 ModelServing to be created")
	// model server should be created
	modelServers, err := kthenaClient.NetworkingV1alpha1().ModelServers(model.Namespace).List(ctx, metav1.ListOptions{})
	assert.NoError(t, err)
	assert.Len(t, modelServers.Items, 1, "Expected 1 ModelServer to be created")
	// model route should be created
	modelRoutes, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).List(ctx, metav1.ListOptions{})
	assert.NoError(t, err)
	assert.Len(t, modelRoutes.Items, 1, "Expected 1 ModelRoute to be create")
	// Step3. mock model serving status available
	modelServing := &modelServingList.Items[0]
	meta.SetStatusCondition(&modelServing.Status.Conditions, newCondition(string(workload.ModelServingAvailable),
		metav1.ConditionTrue, "AllGroupsReady", "AllGroupsReady"))
	_, err = kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).UpdateStatus(ctx, modelServing, metav1.UpdateOptions{})
	assert.NoError(t, err)
	// Step4. Check that model condition should be active
	assert.True(t, waitForCondition(func() bool {
		model, err = kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		return true == meta.IsStatusConditionPresentAndEqual(model.Status.Conditions,
			string(workload.ModelStatusConditionTypeActive), metav1.ConditionTrue) && model.Generation == model.Status.ObservedGeneration
	}))

	// Case2: noop update and ensure route still exists
	model.Generation += 1
	_, err = kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Update(ctx, model, metav1.UpdateOptions{})
	assert.NoError(t, err)
	assert.True(t, waitForCondition(func() bool {
		routes, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil || len(routes.Items) == 0 {
			return false
		}
		return true
	}))

	// Case3: delete model. Because we are not running in a real K8s cluster, model server, model route, and model serving
	// will not be deleted automatically. So here only check if model is deleted.
	err = kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Delete(ctx, model.Name, metav1.DeleteOptions{})
	assert.NoError(t, err)
	assert.True(t, waitForCondition(func() bool {
		modelList, err := kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		return len(modelList.Items) == 0
	}))
}

func TestReconcileRecreatesModelRouteWhenModelRequestNameChanges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	// The fake tracker replaces whole objects for status updates. Match the API
	// server so an in-flight status write cannot undo the requested spec change.
	kthenaClient.PrependReactor("update", "modelboosters", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		requested := action.(k8stesting.UpdateAction).GetObject().(*workload.ModelBooster)
		current, err := kthenaClient.Tracker().Get(action.GetResource(), action.GetNamespace(), requested.Name)
		if err != nil {
			return true, nil, err
		}
		updated := current.(*workload.ModelBooster)
		updated.Status = requested.Status
		err = kthenaClient.Tracker().Update(action.GetResource(), updated, action.GetNamespace())
		return true, updated, err
	})

	var deletes, creates atomic.Int32
	kthenaClient.PrependReactor("delete", "modelroutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		deletes.Add(1)
		return false, nil, nil
	})
	kthenaClient.PrependReactor("create", "modelroutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		creates.Add(1)
		return false, nil, nil
	})
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	go controller.Run(ctx, 1)
	assert.True(t, waitForControllerCacheSync(controller), "controller informers did not sync")

	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")
	createdModel, err := kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Create(ctx, model, metav1.CreateOptions{})
	assert.NoError(t, err)

	assert.True(t, waitForCondition(func() bool {
		route, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
		return err == nil && route.Spec.ModelName == model.Name
	}))
	creates.Store(0)

	createdModel.Spec.Name = "deepseek-v3-request"
	createdModel.Generation++
	_, err = kthenaClient.WorkloadV1alpha1().ModelBoosters(createdModel.Namespace).Update(ctx, createdModel, metav1.UpdateOptions{})
	assert.NoError(t, err)

	assert.True(t, waitForCondition(func() bool {
		route, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
		return err == nil && route.Spec.ModelName == createdModel.Spec.Name
	}))
	assert.Equal(t, int32(1), deletes.Load())
	assert.Equal(t, int32(1), creates.Load())
}

func TestCreateOrUpdateModelRouteUpdatesLiveRouteWhenListerIsStale(t *testing.T) {
	ctx := context.Background()
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)

	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")
	model.Spec.Name = "deepseek-v3-request"
	model.Spec.Backend.Name = "new-backend"
	desiredRoute := convert.BuildModelRoute(model)

	liveRoute := desiredRoute.DeepCopy()
	liveRoute.Spec.Rules[0].TargetModels[0].ModelServerName = "test-model-old-backend"
	liveRoute.Labels[utils.RevisionLabelKey] = "outdated"
	_, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Create(ctx, liveRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	staleRoute := liveRoute.DeepCopy()
	staleRoute.Spec.ModelName = "test-model"
	assert.NoError(t, controller.modelRoutesInformer.GetStore().Add(staleRoute))

	var updates, deletes atomic.Int32
	kthenaClient.PrependReactor("update", "modelroutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		updates.Add(1)
		return false, nil, nil
	})
	kthenaClient.PrependReactor("delete", "modelroutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		deletes.Add(1)
		return false, nil, nil
	})

	assert.NoError(t, controller.createOrUpdateModelRoute(ctx, model))
	assert.Equal(t, int32(1), updates.Load())
	assert.Zero(t, deletes.Load())

	updatedRoute, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, desiredRoute.Spec.ModelName, updatedRoute.Spec.ModelName)
	assert.Equal(t, desiredRoute.Spec.Rules, updatedRoute.Spec.Rules)
	assert.Equal(t, desiredRoute.Labels[utils.RevisionLabelKey], updatedRoute.Labels[utils.RevisionLabelKey])
}

func TestCreateOrUpdateModelRouteDoesNotCreateWhenListerMissesLiveRoute(t *testing.T) {
	ctx := context.Background()
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)

	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")
	desiredRoute := convert.BuildModelRoute(model)
	_, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Create(ctx, desiredRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	var creates atomic.Int32
	kthenaClient.PrependReactor("create", "modelroutes", func(k8stesting.Action) (bool, runtime.Object, error) {
		creates.Add(1)
		return false, nil, nil
	})

	assert.NoError(t, controller.createOrUpdateModelRoute(ctx, model))
	assert.Zero(t, creates.Load())
}

// TestReconcileClearsFailedConditionAfterRecovery checks that a sync that fails once, for example
// because the API server rejects the ModelServing, does not leave the ModelBooster Failed after a
// later sync succeeds.
func TestReconcileClearsFailedConditionAfterRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	var rejected atomic.Bool
	kthenaClient.PrependReactor("create", "modelservings", func(k8stesting.Action) (bool, runtime.Object, error) {
		if rejected.CompareAndSwap(false, true) {
			return true, nil, errors.New("admission webhook is not ready")
		}
		return false, nil, nil
	})
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	go controller.Run(ctx, 1)
	assert.True(t, waitForControllerCacheSync(controller), "controller informers did not sync")
	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")
	_, err := kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Create(ctx, model, metav1.CreateOptions{})
	assert.NoError(t, err)

	// The retry creates the ModelServing; then it becomes available.
	var modelServing *workload.ModelServing
	require.True(t, waitForCondition(func() bool {
		list, err := kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil || len(list.Items) != 1 {
			return false
		}
		modelServing = &list.Items[0]
		return true
	}))
	assert.True(t, rejected.Load(), "the first ModelServing create should have been rejected")
	meta.SetStatusCondition(&modelServing.Status.Conditions, newCondition(string(workload.ModelServingAvailable),
		metav1.ConditionTrue, "AllGroupsReady", "AllGroupsReady"))
	_, err = kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).UpdateStatus(ctx, modelServing, metav1.UpdateOptions{})
	assert.NoError(t, err)

	var got *workload.ModelBooster
	require.True(t, waitForCondition(func() bool {
		got, err = kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
		return err == nil && meta.IsStatusConditionTrue(got.Status.Conditions, string(workload.ModelStatusConditionTypeActive))
	}), "ModelBooster did not become Active")
	failed := meta.FindStatusCondition(got.Status.Conditions, string(workload.ModelStatusConditionTypeFailed))
	if assert.NotNil(t, failed, "the rejected create should have been recorded as Failed") {
		assert.Equal(t, metav1.ConditionFalse, failed.Status, "an Active ModelBooster must not stay Failed")
	}
}

func TestReconcile_ReturnsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Create fake clients for Kubernetes and Kthena
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	assert.NotNil(t, &controller)
	// start informers
	go controller.modelsInformer.RunWithContext(ctx)
	go controller.modelServingInformer.RunWithContext(ctx)
	assert.True(t, waitForCondition(func() bool {
		return controller.modelsInformer.HasSynced() &&
			controller.modelServingInformer.HasSynced()
	}), "controller informers did not sync")
	// Case1: Invalid namespaceAndName
	t.Run("InvalidNameSpaceAndName", func(t *testing.T) {
		err := controller.reconcile(ctx, "//")
		assert.Errorf(t, err, "invalid resource key: //")
	})

	// Case2: Create ModelServing failed
	t.Run("CreateModelServingFailed", func(t *testing.T) {
		model := &workload.ModelBooster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "not-supported-model",
				Namespace: "default",
			},
			Spec: workload.ModelBoosterSpec{
				Backend: workload.ModelBackend{
					Name: "not-supported-backend-type",
					Type: workload.ModelBackendTypeMindIEDisaggregated,
				},
			},
		}
		createdModel, err := kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Create(ctx, model, metav1.CreateOptions{})
		assert.NoError(t, err)
		assert.NotNil(t, createdModel)
		assert.True(t, waitForCondition(func() bool {
			err = controller.reconcile(ctx, model.Namespace+"/"+model.Name)
			return err != nil && err.Error() == "not support model backend type: MindIEDisaggregated"
		}))
		get, err := kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, true, meta.IsStatusConditionPresentAndEqual(get.Status.Conditions,
			string(workload.ModelStatusConditionTypeFailed), metav1.ConditionTrue))
	})
}

func TestCreateModel(t *testing.T) {
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	controller.createModelBooster("wrong")
}

func TestUpdateModel(t *testing.T) {
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	assert.NotNil(t, &controller)
	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")
	// invalid old
	controller.updateModelBooster("invalid", model)
	assert.Equal(t, 0, controller.workQueue.Len())
	// invalid new
	controller.updateModelBooster(model, "invalid")
	assert.Equal(t, 0, controller.workQueue.Len())
}

func TestDeleteModel(t *testing.T) {
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	controller.deleteModelBooster("invalid")
}

func TestTriggerModel(t *testing.T) {
	kubeClient := fake.NewClientset()
	kthenaClient := kthenafake.NewClientset()
	controller := NewModelBoosterController(kubeClient, kthenaClient)
	assert.NotNil(t, &controller)
	modelServing := loadYaml[workload.ModelServing](t, "../convert/testdata/expected/model-serving.yaml")
	// invalid new
	controller.triggerModel(modelServing, "invalid")
	assert.Equal(t, 0, controller.workQueue.Len())
	// invalid old
	controller.triggerModel("invalid", modelServing)
	assert.Equal(t, 0, controller.workQueue.Len())
}

// Removed tests for LoRA adapter changes as the current API defines a single backend without loraAdapters

// loadYaml transfer yaml data into a struct of type T.
// Used for test.
func loadYaml[T any](t *testing.T, path string) *T {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Failed to read YAML: %v", err)
	}
	var expected T
	if err := yaml.Unmarshal(data, &expected); err != nil {
		t.Fatalf("Failed to unmarshal YAML: %v", err)
	}
	return &expected
}

// waitForControllerCacheSync waits until the informers started by Run() have completed initial sync.
func waitForControllerCacheSync(controller *ModelBoosterController) bool {
	return waitForCondition(func() bool {
		return controller.modelsInformer.HasSynced() &&
			controller.modelServingInformer.HasSynced() &&
			controller.podsInformer.HasSynced() &&
			controller.modelServersInformer.HasSynced() &&
			controller.modelRoutesInformer.HasSynced()
	})
}

// waitForCondition repeatedly checks a condition function until it returns true or a timeout occurs.
func waitForCondition(checkFunc func() bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if checkFunc() {
				return true
			}
		}
	}
}
