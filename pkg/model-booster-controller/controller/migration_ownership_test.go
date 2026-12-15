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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/convert"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/migrate"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestModelBoosterControllerDoesNotMutateOrDeleteDetachedChildren(t *testing.T) {
	ctx := context.Background()
	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")

	serving, err := convert.BuildModelServing(model)
	require.NoError(t, err)
	servers, err := convert.BuildModelServer(model)
	require.NoError(t, err)
	require.Len(t, servers, 1)
	server := servers[0]
	route := convert.BuildModelRoute(model)

	kthenaClient := kthenafake.NewSimpleClientset(model, serving, server, route)
	ctrl := NewModelBoosterController(fake.NewClientset(), kthenaClient)
	require.NotNil(t, ctrl)

	// Detach all child resources so they are no longer owned by the ModelBooster.
	res, err := migrate.DetachModelBooster(ctx, kthenaClient, model.Namespace, model.Name, migrate.DetachOptions{})
	require.NoError(t, err)
	require.Len(t, res.Actions, 3)

	detachedServing, err := kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).Get(ctx, serving.Name, metav1.GetOptions{})
	require.NoError(t, err)
	detachedServer, err := kthenaClient.NetworkingV1alpha1().ModelServers(model.Namespace).Get(ctx, server.Name, metav1.GetOptions{})
	require.NoError(t, err)
	detachedRoute, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, route.Name, metav1.GetOptions{})
	require.NoError(t, err)

	// Simulate the controller cache still holding stale references or empty listers.
	require.NoError(t, ctrl.modelServingInformer.GetIndexer().Add(detachedServing))
	require.NoError(t, ctrl.modelServersInformer.GetIndexer().Add(detachedServer))
	require.NoError(t, ctrl.modelRoutesInformer.GetIndexer().Add(detachedRoute))

	// Mutate the ModelBooster spec so reconcile would normally update/recreate children.
	updatedModel := model.DeepCopy()
	updatedModel.Spec.Name = "changed-model-name"
	updatedModel.Spec.Backend.Replicas = 5
	kthenaClient.ClearActions()

	require.NoError(t, ctrl.createOrUpdateModelServing(ctx, updatedModel))
	require.NoError(t, ctrl.createOrUpdateModelServer(ctx, updatedModel))
	require.NoError(t, ctrl.createOrUpdateModelRoute(ctx, updatedModel))

	for _, action := range kthenaClient.Actions() {
		assert.NotContains(t, []string{"create", "update", "delete"}, action.GetVerb(),
			"detached child %s should not be mutated by %s", action.GetResource().Resource, action.GetVerb())
	}

	gotServing, err := kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).Get(ctx, serving.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, gotServing.OwnerReferences)
	assert.Equal(t, detachedServing.Spec, gotServing.Spec)

	gotServer, err := kthenaClient.NetworkingV1alpha1().ModelServers(model.Namespace).Get(ctx, server.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, gotServer.OwnerReferences)
	assert.Equal(t, detachedServer.Spec, gotServer.Spec)

	gotRoute, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, route.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, gotRoute.OwnerReferences)
	assert.Equal(t, detachedRoute.Spec, gotRoute.Spec)
}

func TestModelBoosterControllerDoesNotReattachWhenListerMissesDetachedChild(t *testing.T) {
	ctx := context.Background()
	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")

	serving, err := convert.BuildModelServing(model)
	require.NoError(t, err)
	servers, err := convert.BuildModelServer(model)
	require.NoError(t, err)
	route := convert.BuildModelRoute(model)

	// Remove ownerReferences and managed-by labels so filtered informers do not list these objects.
	serving.OwnerReferences = nil
	delete(serving.Labels, utils.ManageBy)
	servers[0].OwnerReferences = nil
	delete(servers[0].Labels, utils.ManageBy)
	route.OwnerReferences = nil
	delete(route.Labels, utils.ManageBy)

	kthenaClient := kthenafake.NewSimpleClientset(model, serving, servers[0], route)
	ctrl := NewModelBoosterController(fake.NewClientset(), kthenaClient)
	require.NotNil(t, ctrl)
	kthenaClient.ClearActions()

	require.NoError(t, ctrl.createOrUpdateModelServing(ctx, model))
	require.NoError(t, ctrl.createOrUpdateModelServer(ctx, model))
	require.NoError(t, ctrl.createOrUpdateModelRoute(ctx, model))

	for _, action := range kthenaClient.Actions() {
		assert.NotContains(t, []string{"create", "update", "delete"}, action.GetVerb(),
			"detached child %s should not be created/updated/deleted when missing from filtered lister", action.GetResource().Resource)
	}
}

func TestDetachedChildrenDoNotTriggerModelBoosterReconcile(t *testing.T) {
	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")

	serving, err := convert.BuildModelServing(model)
	require.NoError(t, err)
	servers, err := convert.BuildModelServer(model)
	require.NoError(t, err)
	route := convert.BuildModelRoute(model)

	kthenaClient := kthenafake.NewSimpleClientset(model)
	ctrl := NewModelBoosterController(fake.NewClientset(), kthenaClient)
	require.NotNil(t, ctrl)
	serving.OwnerReferences = nil
	servers[0].OwnerReferences = nil
	route.OwnerReferences = nil

	_, ok := getOwningModelBoosterName(serving)
	assert.False(t, ok)
	_, ok = getOwningModelBoosterName(servers[0])
	assert.False(t, ok)
	_, ok = getOwningModelBoosterName(route)
	assert.False(t, ok)

	ctrl.triggerModel(serving, serving)
	ctrl.deleteModelServing(serving)
	ctrl.deleteModelServer(servers[0])
	ctrl.deleteModelRoute(route)
	assert.Zero(t, ctrl.workQueue.Len())
}

func TestModelBoosterDeletionDoesNotGarbageCollectDetachedChildren(t *testing.T) {
	ctx := context.Background()
	model := loadYaml[workload.ModelBooster](t, "../convert/testdata/input/model.yaml")

	serving, err := convert.BuildModelServing(model)
	require.NoError(t, err)
	servers, err := convert.BuildModelServer(model)
	require.NoError(t, err)
	route := convert.BuildModelRoute(model)

	// Before detachment, all three generated children are controlled by the ModelBooster
	// and would be garbage collected when the ModelBooster is deleted.
	assert.True(t, metav1.IsControlledBy(serving, model))
	assert.True(t, metav1.IsControlledBy(servers[0], model))
	assert.True(t, metav1.IsControlledBy(route, model))

	kthenaClient := kthenafake.NewSimpleClientset(model, serving, servers[0], route)
	_, err = migrate.DetachModelBooster(ctx, kthenaClient, model.Namespace, model.Name, migrate.DetachOptions{
		DeleteModelBooster: true,
	})
	require.NoError(t, err)

	// Simulate Kubernetes garbage collection after ModelBooster deletion:
	// no surviving child may hold an ownerReference pointing to the deleted ModelBooster.
	_, err = kthenaClient.WorkloadV1alpha1().ModelBoosters(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
	assert.Error(t, err, "ModelBooster should have been deleted")

	gotServing, err := kthenaClient.WorkloadV1alpha1().ModelServings(model.Namespace).Get(ctx, serving.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, metav1.IsControlledBy(gotServing, model))
	assert.Empty(t, gotServing.OwnerReferences)

	gotServer, err := kthenaClient.NetworkingV1alpha1().ModelServers(model.Namespace).Get(ctx, servers[0].Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, metav1.IsControlledBy(gotServer, model))
	assert.Empty(t, gotServer.OwnerReferences)

	gotRoute, err := kthenaClient.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, route.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.False(t, metav1.IsControlledBy(gotRoute, model))
	assert.Empty(t, gotRoute.OwnerReferences)
}

func TestModelBoosterControllerDeprecationWarningConstant(t *testing.T) {
	assert.Contains(t, ModelBoosterControllerDeprecationWarning, "v1.1")
	assert.Contains(t, ModelBoosterControllerDeprecationWarning, "v1.5")
	assert.Contains(t, ModelBoosterControllerDeprecationWarning, "ModelServing")
	assert.Contains(t, ModelBoosterControllerDeprecationWarning, "ModelServer")
	assert.Contains(t, ModelBoosterControllerDeprecationWarning, "ModelRoute")
}
