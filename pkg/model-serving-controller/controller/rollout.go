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
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// Rolling updates separate three concerns:
//  1. In-place drive (inplace_*.go): completeInPlaceUpdates runs first so
//     finished in-place units release budget in the same round; updateServingGroup
//     and updateRole handle in-place patching vs Recreate for each selected unit.
//  2. Strategy dispatch (this file): ServingGroupRollingUpdate and
//     RoleRollingUpdate run in independent paths with no shared state.
//  3. Role coordination (role_rolling_update_coordinator.go): hooks into the
//     RoleRollingUpdate path for post-in-place refresh, candidate constraints,
//     and pre-action live re-verification.

// roleToDelete identifies one planned Role action: updating an outdated Role
// instance (in-place or recreate) or retiring a temporary surge instance.
type roleToDelete struct {
	roleName string
	roleID   string
	// surge marks temporary rollout capacity, which is deleted rather than updated.
	surge bool
}

func isRoleRollingUpdate(ms *workloadv1alpha1.ModelServing) bool {
	return ms.Spec.RolloutStrategy != nil && ms.Spec.RolloutStrategy.Type == workloadv1alpha1.RoleRollingUpdate
}

// manageRollingUpdateWithPolicy drives one rolling update round:
//  1. Advance unfinished in-place updates (and refresh coordinated policy if needed).
//  2. Dispatch to RoleRollingUpdate or ServingGroupRollingUpdate.
func (c *ModelServingController) manageRollingUpdateWithPolicy(ctx context.Context, ms *workloadv1alpha1.ModelServing, revision string, rolloutPolicy *roleRolloutPolicy) error {
	ctx = withInPlaceRound(ctx)
	if err := c.completeInPlaceUpdates(ctx, ms, revision); err != nil {
		return err
	}
	if roleCoordination(ms) != nil && (ms.Spec.RolloutStrategy.UpdateMethod == workloadv1alpha1.InPlaceUpdateMethod || roundOf(ctx).hasWrites()) {
		var err error
		if ctx, rolloutPolicy, err = c.refreshCoordinatedPolicy(ctx, ms, revision); err != nil {
			return err
		}
	}

	servingGroups, err := c.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
	if err != nil && !errors.Is(err, datastore.ErrServingGroupNotFound) {
		return fmt.Errorf("cannot get ServingGroupList from store, err:%w", err)
	}

	switch {
	case isRoleRollingUpdate(ms):
		return c.reconcileRoleRollingUpdate(ctx, ms, servingGroups, revision, rolloutPolicy)
	case servingGroupRollout(ms):
		return c.reconcileServingGroupRollingUpdate(ctx, ms, servingGroups, revision)
	default:
		return nil
	}
}

// --- ServingGroupRollingUpdate ---

func (c *ModelServingController) reconcileServingGroupRollingUpdate(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroups []datastore.ServingGroup, revision string) error {
	partition, _, _ := c.getPartition(modelServingPartition(ms), modelServingReplicas(ms))
	var notRunningOutdated, runningOutdated []datastore.ServingGroup
	newUnavailable := 0

	for _, sg := range servingGroups {
		if partitionProtected(sg.Name, partition) {
			if sg.Status != datastore.ServingGroupRunning && c.compareServingGroupTemplate(ctx, ms, sg, revision) == templateUnknown {
				// Independent progress after a protected history error must not
				// treat the unverified group as spare availability outside partition.
				newUnavailable++
			}
			continue
		}
		comparison := c.compareServingGroupTemplate(ctx, ms, sg, revision)
		if sg.Status != datastore.ServingGroupRunning {
			if comparison != templateDifferent {
				newUnavailable++
			} else {
				notRunningOutdated = append(notRunningOutdated, sg)
			}
		} else if comparison == templateDifferent {
			runningOutdated = append(runningOutdated, sg)
		}
	}

	maxUnavailable, err := utils.GetMaxUnavailable(ms)
	if err != nil {
		return fmt.Errorf("failed to calculate maxUnavailable: %w", err)
	}

	// Refer to https://github.com/kubernetes/kubernetes/blob/master/pkg/controller/deployment/rolling.go
	minAvailable := modelServingReplicas(ms) - maxUnavailable
	maxScaleDown := len(servingGroups) - minAvailable - newUnavailable
	if len(runningOutdated)+len(notRunningOutdated) == 0 {
		return c.retireSurgeServingGroups(ctx, ms, servingGroups, maxScaleDown, minAvailable)
	}
	if maxScaleDown <= 0 {
		klog.V(4).Infof("No ServingGroups can be updated for ModelServing %s/%s: maxScaleDown=%d", ms.Namespace, ms.Name, maxScaleDown)
		return nil
	}

	// Running groups precede not-running groups so reverse iteration updates
	// unhealthy outdated groups first, largest ordinal first.
	candidates := append(runningOutdated, notRunningOutdated...)
	updateCount, err := c.deleteOutdatedServingGroups(ctx, ms, maxScaleDown, candidates, revision)
	if err != nil {
		return err
	}
	if updateCount > 0 {
		klog.V(4).Infof("Started updates in %d ServingGroups for ModelServing %s (strategy=%s)",
			updateCount, ms.Name, workloadv1alpha1.ServingGroupRollingUpdate)
	}
	return nil
}

// deleteOutdatedServingGroups updates at most maxScaleDown outdated ServingGroups
// from end to start (largest ordinal first) via updateServingGroup.
func (c *ModelServingController) deleteOutdatedServingGroups(ctx context.Context, ms *workloadv1alpha1.ModelServing, maxScaleDown int, groups []datastore.ServingGroup, revision string) (int, error) {
	updateCount := 0
	for i := len(groups) - 1; i >= 0 && updateCount < maxScaleDown; i-- {
		sg := groups[i]
		klog.V(2).Infof("ServingGroup %s will be updated (status=%s)", sg.Name, sg.Status)
		if err := c.updateServingGroup(ctx, ms, sg, revision); err != nil {
			return updateCount, err
		}
		updateCount++
	}
	return updateCount, nil
}

// --- RoleRollingUpdate ---

func (c *ModelServingController) reconcileRoleRollingUpdate(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroups []datastore.ServingGroup, revision string, rolloutPolicy *roleRolloutPolicy) error {
	partition, _, _ := c.getPartition(modelServingPartition(ms), modelServingReplicas(ms))
	groups := make([]datastore.ServingGroup, 0, len(servingGroups))
	for _, sg := range servingGroups {
		if !partitionProtected(sg.Name, partition) && sg.Status != datastore.ServingGroupDeleting {
			groups = append(groups, sg)
		}
	}
	updateCount, err := c.deleteOutdatedRoles(ctx, ms, groups, revision, rolloutPolicy)
	if err != nil {
		return err
	}
	if updateCount > 0 {
		klog.V(4).Infof("Started Role updates in %d ServingGroups for ModelServing %s", updateCount, ms.Name)
	}
	return nil
}

// deleteOutdatedRoles plans and applies Role updates (and surge retirements)
// across groups from largest ordinal to smallest.
func (c *ModelServingController) deleteOutdatedRoles(ctx context.Context, ms *workloadv1alpha1.ModelServing, groups []datastore.ServingGroup, revision string, rolloutPolicy *roleRolloutPolicy) (int, error) {
	updateCount := 0
	for i := len(groups) - 1; i >= 0; i-- {
		sg := groups[i]
		actions, hasOutdated, err := c.rolesToDeleteForRoleRollingUpdateInRound(ctx, ms, sg, rolloutPolicy.group(sg.Name))
		if err != nil {
			return updateCount, err
		}
		if !hasOutdated {
			if err := c.store.UpdateServingGroupRevision(utils.GetNamespaceName(ms), sg.Name, revision); err != nil {
				klog.Errorf("failed to update ServingGroup %s revision: %v", sg.Name, err)
			} else {
				klog.V(2).Infof("Updated ServingGroup %s revision to latest: %s", sg.Name, revision)
			}
			continue
		}
		if len(actions) == 0 {
			continue
		}
		for _, role := range actions {
			actionCtx, eligible, err := c.reverifyCoordinatedRoleAction(ctx, ms, sg, revision, role)
			if err != nil {
				return updateCount, err
			}
			if !eligible {
				continue
			}
			if role.surge {
				klog.V(2).Infof("Surge Role %s/%s in ServingGroup %s will be terminated", role.roleName, role.roleID, sg.Name)
				if err := c.DeleteRole(actionCtx, ms, sg.Name, role.roleName, role.roleID); err != nil {
					return updateCount, err
				}
				continue
			}
			klog.V(2).Infof("Role %s/%s in ServingGroup %s will be updated", role.roleName, role.roleID, sg.Name)
			if err := c.updateRole(actionCtx, ms, sg.Name, role.roleName, role.roleID, revision); err != nil {
				return updateCount, err
			}
		}
		updateCount++
	}
	return updateCount, nil
}

func (c *ModelServingController) rolesToDeleteForRoleRollingUpdate(ms *workloadv1alpha1.ModelServing, sg datastore.ServingGroup, groupPolicy *roleRolloutGroupPolicy) ([]roleToDelete, bool, error) {
	return c.rolesToDeleteForRoleRollingUpdateInRound(context.Background(), ms, sg, groupPolicy)
}

func (c *ModelServingController) rolesToDeleteForRoleRollingUpdateInRound(ctx context.Context, ms *workloadv1alpha1.ModelServing, sg datastore.ServingGroup, groupPolicy *roleRolloutGroupPolicy) ([]roleToDelete, bool, error) {
	roleSpecByName := make(map[string]workloadv1alpha1.Role, len(ms.Spec.Template.Roles))
	for _, role := range ms.Spec.Template.Roles {
		roleSpecByName[role.Name] = role
	}

	allRoles, err := c.store.GetRolesByGroup(utils.GetNamespaceName(ms), sg.Name)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get roles for ServingGroup %s: %w", sg.Name, err)
	}

	var actions []roleToDelete
	hasOutdated := groupPolicy != nil && groupPolicy.inProgress
	for _, roleSpec := range ms.Spec.Template.Roles {
		roleActions, roleOutdated, err := c.planRoleRollout(ctx, ms, sg, roleSpec, groupPolicy)
		if err != nil {
			return nil, false, err
		}
		hasOutdated = hasOutdated || roleOutdated
		actions = append(actions, roleActions...)
	}

	if removed := rolesWithoutSpec(roleSpecByName, allRoles); len(removed) > 0 {
		hasOutdated = true
		actions = append(actions, removed...)
	}
	return actions, hasOutdated, nil
}

func (c *ModelServingController) planRoleRollout(ctx context.Context, ms *workloadv1alpha1.ModelServing, sg datastore.ServingGroup, roleSpec workloadv1alpha1.Role, groupPolicy *roleRolloutGroupPolicy) ([]roleToDelete, bool, error) {
	roleList, err := c.store.GetRoleList(utils.GetNamespaceName(ms), sg.Name, roleSpec.Name)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get roles for ServingGroup %s, role %s: %w", sg.Name, roleSpec.Name, err)
	}

	unsettled, err := c.hasUnsettledCoordinatedRole(ctx, ms, sg.Name, roleSpec, roleList)
	if err != nil {
		return nil, false, err
	}

	outdatedRoles, newUnavailable, allOutdated, hasUnknown := c.classifyRoleInstances(ctx, ms, sg, roleSpec, roleList, true)
	partition, _, err := c.getPartition(rolePartition(ms, roleSpec), roleReplicas(roleSpec))
	if err != nil {
		return nil, false, fmt.Errorf("failed to parse partition for role %s: %w", roleSpec.Name, err)
	}
	protected := protectedRoleNames(roleList, partition)
	outdatedRoles = withoutProtectedRoles(outdatedRoles, protected)

	hasOutdated := unsettled || hasUnknown || len(outdatedRoles) > 0
	if !hasOutdated && len(protected) > 0 && allOutdated.Len() > 0 {
		for _, role := range roleList {
			if role.Status != datastore.RoleDeleting && protected.Has(role.Name) && allOutdated.Has(role.Name) {
				hasOutdated = true
				break
			}
		}
	}

	var surge sets.Set[string]
	if len(outdatedRoles) == 0 {
		if surge, err = c.surgeRoles(ms, sg.Name, roleSpec, roleList); err != nil || surge.Len() == 0 {
			return nil, hasOutdated, err
		}
		hasOutdated = true
		// Keep temporary surge until every unprotected outdated instance is gone, not merely deleting.
		if allOutdated.Difference(protected).Len() > 0 {
			return nil, true, nil
		}
	}

	budget, err := roleRolloutBudget(roleSpec, roleList, newUnavailable)
	if err != nil {
		klog.ErrorS(err, "Invalid Role rollout budget", "role", roleSpec.Name, "group", sg.Name)
		return nil, hasOutdated, nil
	}
	if len(outdatedRoles) == 0 {
		return surgeRolesToRetire(roleSpec.Name, roleList, surge, budget), true, nil
	}
	if roleCoordination(ms) != nil {
		selected, err := c.selectCoordinatedRoleCandidates(ctx, ms, sg, roleSpec, roleList, outdatedRoles, budget, groupPolicy)
		return selected, hasOutdated, err
	}
	return selectBudgetedRolesToDelete(roleSpec.Name, outdatedRoles, budget, false), hasOutdated, nil
}

func (c *ModelServingController) outdatedRoles(ms *workloadv1alpha1.ModelServing, sg datastore.ServingGroup, roleSpec workloadv1alpha1.Role, roleList []datastore.Role) ([]datastore.Role, int) {
	return c.outdatedRolesInRound(context.Background(), ms, sg, roleSpec, roleList)
}

func (c *ModelServingController) outdatedRolesInRound(ctx context.Context, ms *workloadv1alpha1.ModelServing, sg datastore.ServingGroup, roleSpec workloadv1alpha1.Role, roleList []datastore.Role) ([]datastore.Role, int) {
	outdated, newUnavailable, _, _ := c.classifyRoleInstances(ctx, ms, sg, roleSpec, roleList, false)
	return outdated, newUnavailable
}

// classifyRoleInstances splits roleList into sorted updateable outdated
// instances and the unavailable count consuming rollout budget. When
// includeAllStatus is true it also reports every outdated instance (including
// deleting ones) and whether any instance has unknown template history.
func (c *ModelServingController) classifyRoleInstances(ctx context.Context, ms *workloadv1alpha1.ModelServing, sg datastore.ServingGroup, roleSpec workloadv1alpha1.Role, roleList []datastore.Role, includeAllStatus bool) (outdated []datastore.Role, newUnavailable int, allOutdated sets.Set[string], hasUnknown bool) {
	outdated = make([]datastore.Role, 0, len(roleList))
	if includeAllStatus {
		allOutdated = sets.New[string]()
	}
	for i, role := range roleList {
		deleting := role.Status == datastore.RoleDeleting || c.rolloutDeletionPending(ms, sg.Name, roleSpec.Name, role.Name)
		if deleting {
			roleList[i].Status = datastore.RoleDeleting
		}
		inPlaceStarted := !deleting && c.coordinatedInPlaceStarted(ctx, ms, sg.Name, roleSpec.Name, role.Name)
		if (deleting || inPlaceStarted) && !includeAllStatus {
			newUnavailable++
			continue
		}
		comparison := c.compareRoleTemplate(ctx, ms, sg, roleSpec.Name, role)
		if includeAllStatus {
			switch comparison {
			case templateUnknown:
				hasUnknown = true
			case templateDifferent:
				allOutdated.Insert(role.Name)
			}
		}
		if deleting || inPlaceStarted {
			newUnavailable++
			continue
		}
		if comparison == templateDifferent {
			outdated = append(outdated, role)
		} else if role.Status != datastore.RoleRunning {
			newUnavailable++
		}
	}

	unhealthyFirst := roleCoordination(ms) == nil
	slices.SortFunc(outdated, func(a, b datastore.Role) int {
		if unhealthyFirst && a.Status != b.Status {
			if a.Status != datastore.RoleRunning {
				return -1
			}
			return 1
		}
		_, aOrdinal := utils.GetParentNameAndOrdinal(a.Name)
		_, bOrdinal := utils.GetParentNameAndOrdinal(b.Name)
		return cmp.Compare(bOrdinal, aOrdinal)
	})
	return outdated, newUnavailable, allOutdated, hasUnknown
}
