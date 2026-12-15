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
	"cmp"
	"fmt"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const (
	PodDeletionCostAnnotation = corev1.PodDeletionCost

	// Lower number = higher deletion priority (delete first).
	PriorityServingGroupUnschedulable = 0
	PriorityServingGroupCreating      = 1
	PriorityServingGroupDeleting      = 1
	PriorityServingGroupScaling       = 1
	PriorityServingGroupNotFound      = 1
	PriorityServingGroupRunning       = 2

	PriorityRoleCreating = 0
	PriorityRoleDeleting = 0
	PriorityRoleNotFound = 0
	PriorityRoleRunning  = 1
)

// deletionScore orders scale-down candidates by (Priority asc, DeletionCost asc, Index desc).
type deletionScore struct {
	Name         string
	Priority     int
	DeletionCost int
	Index        int
}

type (
	ServingGroupWithScore = deletionScore
	RoleWithScore         = deletionScore
)

func sortByDeletionPriority(scores []deletionScore) {
	slices.SortFunc(scores, func(a, b deletionScore) int {
		return cmp.Or(
			cmp.Compare(a.Priority, b.Priority),
			cmp.Compare(a.DeletionCost, b.DeletionCost),
			cmp.Compare(b.Index, a.Index),
		)
	})
}

func getServingGroupStatusPriority(status datastore.ServingGroupStatus) int {
	switch status {
	case datastore.ServingGroupRunning:
		return PriorityServingGroupRunning
	case datastore.ServingGroupCreating, datastore.ServingGroupDeleting, datastore.ServingGroupScaling, datastore.ServingGroupNotFound:
		return PriorityServingGroupCreating
	default:
		return 0
	}
}

func getRoleStatusPriority(status datastore.RoleStatus) int {
	if status == datastore.RoleRunning {
		return PriorityRoleRunning
	}
	return PriorityRoleCreating
}

func (c *ModelServingController) getPodDeletionCost(pod *corev1.Pod) int {
	if costStr, exists := pod.Annotations[PodDeletionCostAnnotation]; exists {
		if cost, err := strconv.Atoi(costStr); err == nil {
			return cost
		}
	}
	return 0
}

func (c *ModelServingController) sumPodDeletionCost(pods []*corev1.Pod) int {
	total := 0
	for _, pod := range pods {
		total += c.getPodDeletionCost(pod)
	}
	return total
}

func (c *ModelServingController) calculateRoleScore(ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID string) RoleWithScore {
	priority := getRoleStatusPriority(c.store.GetRoleStatus(utils.GetNamespaceName(ms), groupName, roleName, roleID))
	_, index := utils.GetParentNameAndOrdinal(roleID)
	pods, err := c.getPodsByIndex(RoleIDKey, rolePodKey(ms, groupName, roleName, roleID))
	if err != nil {
		klog.Errorf("getPodsByIndex failed for %s/%s: %v", ms.Namespace, ms.Name, err)
		return RoleWithScore{Name: roleID, Priority: priority, Index: index}
	}
	return RoleWithScore{Name: roleID, Priority: priority, DeletionCost: c.sumPodDeletionCost(pods), Index: index}
}

func (c *ModelServingController) calculateServingGroupScore(ms *workloadv1alpha1.ModelServing, groupName string) ServingGroupWithScore {
	priority := getServingGroupStatusPriority(c.store.GetServingGroupStatus(utils.GetNamespaceName(ms), groupName))
	_, index := utils.GetParentNameAndOrdinal(groupName)
	pods, err := c.ownedPodsByIndex(ms, GroupNameKey, fmt.Sprintf("%s/%s", ms.Namespace, groupName))
	if err != nil {
		return ServingGroupWithScore{Name: groupName, Priority: priority, Index: index}
	}
	if priority != PriorityServingGroupRunning {
		if _, unschedulable := unschedulableSince(pods); unschedulable {
			priority = PriorityServingGroupUnschedulable
		}
	}
	return ServingGroupWithScore{Name: groupName, Priority: priority, DeletionCost: c.sumPodDeletionCost(pods), Index: index}
}
