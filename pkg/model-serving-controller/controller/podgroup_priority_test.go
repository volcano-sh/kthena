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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func newPriorityModelServing(priorityClassName string) *workloadv1alpha1.ModelServing {
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "prio-ms", UID: types.UID("prio-ms-uid")},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:      ptr.To[int32](1),
			SchedulerName: "volcano",
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							PriorityClassName: priorityClassName,
							Containers:        []corev1.Container{{Name: "decode", Image: "decode:v1"}},
						},
					},
				}},
			},
		},
	}
}

// TestPodGroupPriorityClassNameFollowsServingGroupPods runs the controller and checks that the
// PodGroup of a ServingGroup carries the pods' priority class, and that the controller wires the
// ServingGroup's pods into the PodGroup manager so a newer template cannot lower the priority of
// pods that still run at the old one.
func TestPodGroupPriorityClassNameFollowsServingGroupPods(t *testing.T) {
	ms := newPriorityModelServing("high-priority")
	h := newTestController(t, ms)
	require.Eventually(t, func() bool {
		_, err := h.controller.modelServingLister.ModelServings(ms.Namespace).Get(ms.Name)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)

	groupName := utils.GenerateServingGroupName(ms.Name, 0)
	podGroupPriority := func() string {
		pg, err := h.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), groupName, metav1.GetOptions{})
		if err != nil {
			return "<missing>"
		}
		return pg.Spec.PriorityClassName
	}

	// The PodGroup is created with the pods' priority class.
	h.sync(ms)
	require.Eventually(t, func() bool { return podGroupPriority() == "high-priority" }, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		pods, err := h.controller.getPodsByIndex(GroupNameKey, ms.Namespace+"/"+groupName)
		if err != nil || len(pods) == 0 {
			return false
		}
		for _, pod := range pods {
			if pod.Spec.PriorityClassName != "high-priority" {
				return false
			}
		}
		return true
	}, 2*time.Second, 10*time.Millisecond)
	// Wait until the PodGroup manager's cache holds the PodGroup, so the calls below update it.
	require.Eventually(t, func() bool {
		informer := h.controller.podGroupManager.GetPodGroupInformer()
		if informer == nil {
			return false
		}
		_, exists, err := informer.GetStore().GetByKey(ms.Namespace + "/" + groupName)
		return err == nil && exists
	}, 2*time.Second, 10*time.Millisecond)

	// A lower-priority template must not lower the PodGroup while the group's pods still run at
	// the higher priority.
	lowered := newPriorityModelServing("low-priority")
	require.Eventually(t, func() bool {
		err, _ := h.controller.podGroupManager.CreateOrUpdatePodGroup(context.Background(), lowered, groupName)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, "high-priority", podGroupPriority())

	// Once every pod of the group runs at the new priority, the PodGroup follows.
	pods, err := h.controller.getPodsByIndex(GroupNameKey, ms.Namespace+"/"+groupName)
	require.NoError(t, err)
	for _, pod := range pods {
		updated := pod.DeepCopy()
		updated.Spec.PriorityClassName = "low-priority"
		_, err := h.kubeClient.CoreV1().Pods(updated.Namespace).Update(context.Background(), updated, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		err, _ := h.controller.podGroupManager.CreateOrUpdatePodGroup(context.Background(), lowered, groupName)
		return err == nil && podGroupPriority() == "low-priority"
	}, 2*time.Second, 10*time.Millisecond)
}
