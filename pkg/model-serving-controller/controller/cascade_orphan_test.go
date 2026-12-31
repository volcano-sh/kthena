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
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
	appsv1 "k8s.io/api/apps/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	volcanofake "volcano.sh/apis/pkg/client/clientset/versioned/fake"
)

func orphanDeleteModelServing() *workload.ModelServing {
	return &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name: "serve", Namespace: "default", UID: types.UID("ms-uid"),
			DeletionTimestamp: ptr.To(metav1.Now()),
			Finalizers:        []string{metav1.FinalizerOrphanDependents},
		},
		Spec: workload.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workload.ServingGroup{Roles: []workload.Role{{Name: "infer", Replicas: ptr.To[int32](1)}}},
		},
	}
}

func TestUpdateModelServingEnqueuesOrphanDelete(t *testing.T) {
	c, err := NewModelServingController(kubefake.NewSimpleClientset(), kthenafake.NewSimpleClientset(), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	cur := orphanDeleteModelServing()
	old := cur.DeepCopy()
	old.DeletionTimestamp = nil
	old.Finalizers = nil

	c.updateModelServing(old, cur)
	assert.Equal(t, 1, c.workqueue.Len())
}

// The garbage collector cannot orphan ControllerRevisions with unsorted data, so
// the controller releases them and does nothing else while the ModelServing is deleted.
func TestOrphanDeleteReleasesControllerRevisions(t *testing.T) {
	ms := orphanDeleteModelServing()
	// Not sorted by key, like the data BuildRevisionData writes.
	data := []byte(`{"spec":{"schedulerName":"volcano","plugins":[]}}`)
	revision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: utils.GenerateControllerRevisionName(ms.Name, "v1"), Namespace: ms.Namespace,
			Labels:          map[string]string{utils.ControllerRevisionLabelKey: ms.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workload.ModelServingKind)},
		},
		Data:     runtime.RawExtension{Raw: data},
		Revision: 1,
	}
	client := kubefake.NewSimpleClientset(revision)
	kthenaClient := kthenafake.NewSimpleClientset(ms)
	c, err := NewModelServingController(client, kthenaClient, volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	require.NoError(t, c.modelServingsInformer.GetIndexer().Add(ms))
	client.ClearActions()
	kthenaClient.ClearActions()

	require.NoError(t, c.syncModelServing(context.Background(), ms.Namespace+"/"+ms.Name))

	var calls []string
	for _, action := range client.Actions() {
		calls = append(calls, action.GetVerb()+" "+action.GetResource().Resource)
	}
	assert.Equal(t, []string{"list controllerrevisions", "update controllerrevisions"}, calls)
	assert.Empty(t, kthenaClient.Actions())
	got, err := client.AppsV1().ControllerRevisions(ms.Namespace).Get(context.Background(), revision.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, got.OwnerReferences)
	assert.Equal(t, data, got.Data.Raw)
}
