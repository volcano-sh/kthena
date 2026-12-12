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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func TestServingGroupUnavailableWhileRoleIsRolling(t *testing.T) {
	podSpec := workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "new"}}}}
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: "default", UID: types.UID("chat-owner")},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:        ptr.To[int32](1),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
				Name: "prefill", Replicas: ptr.To[int32](1), WorkerReplicas: 1,
				EntryTemplate: podSpec, WorkerTemplate: &podSpec,
			}}},
		},
	}
	revision := utils.ModelServingRevision(ms)
	ms.Status.CurrentRevision = revision
	ms.Status.UpdateRevision = revision
	c, err := NewModelServingController(kubefake.NewSimpleClientset(), kthenafake.NewSimpleClientset(ms), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	t.Cleanup(c.workqueue.ShutDown)
	require.NoError(t, c.modelServingsInformer.GetIndexer().Add(ms))
	recordTestRevision(t, c.kubeClientSet, ms, revision)

	key := utils.GetNamespaceName(ms)
	role := ms.Spec.Template.Roles[0]
	hash, err := utils.RoleRevisionHash(ms, role.Name)
	require.NoError(t, err)
	group := utils.GenerateServingGroupName(ms.Name, 0)
	roleID := utils.GenerateRoleID(role.Name, 0)
	c.store.AddServingGroup(key, 0, revision)
	c.store.AddRole(key, group, role.Name, roleID, revision, hash)
	require.NoError(t, c.store.UpdateRoleStatus(key, group, role.Name, roleID, datastore.RoleRunning))
	require.NoError(t, c.store.UpdateServingGroupStatus(key, group, datastore.ServingGroupRunning))
	entry := utils.GenerateEntryPod(*role.DeepCopy(), ms, group, roleID, revision, hash)
	worker := utils.GenerateWorkerPod(*role.DeepCopy(), ms, group, roleID, 1, revision, hash)
	for _, pod := range []*corev1.Pod{entry, worker} {
		pod.UID = types.UID(pod.Name)
		setPodReady(pod, true)
		_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
	}

	require.NoError(t, c.store.UpdateRoleStatus(key, group, role.Name, roleID, datastore.RoleDeleting))
	require.NoError(t, c.podsInformer.GetIndexer().Delete(entry))
	c.deletePod(entry)

	require.Equal(t, datastore.ServingGroupScaling, c.store.GetServingGroupStatus(key, group), "a ServingGroup with a Role being replaced is not available")
	require.NoError(t, c.UpdateModelServingStatus(ms, revision))
	got, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(context.Background(), ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, int32(0), got.Status.AvailableReplicas)
}
