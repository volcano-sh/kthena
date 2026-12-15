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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// syncInPlaceUpdates drives every unit with in-place update state (see
// syncInPlaceUnit). It runs before the rollout selects new units, so a unit finished
// here releases its budget in the same round. It also runs after updateMethod was
// switched away from InPlace, so an unfinished unit still finishes or times out.
func (c *ModelServingController) syncInPlaceUpdates(ctx context.Context, ms *workloadv1alpha1.ModelServing, desired string) error {
	ctx = ensurePodWrites(ctx)
	groups, err := c.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
	if err != nil {
		if errors.Is(err, datastore.ErrServingGroupNotFound) {
			return nil
		}
		return err
	}
	for _, sg := range groups {
		if sg.Status == datastore.ServingGroupDeleting {
			continue
		}
		pods, err := c.ownedPodsByIndex(ms, GroupNameKey, fmt.Sprintf("%s/%s", ms.Namespace, sg.Name))
		if err != nil {
			return err
		}
		if !hasInPlaceState(pods) {
			continue
		}
		for _, unit := range groupPodsByUnit(ms, sg.Name, pods) {
			if err := c.syncInPlaceUnit(ctx, ms, unit, desired); err != nil {
				if errors.Is(err, errInPlaceHistoryUnresolved) {
					// Pause only this unit. Unknown history supplies no Ready
					// credit, but must not block independently safe units.
					c.revisionHistory(ctx, ms).recordComparisonError(unit.groupName+"/"+unit.roleID+" in-place update", err)
					continue
				}
				return err
			}
		}
	}
	return nil
}

// syncInPlaceUnit moves the in-place update of a unit on. It acts on the first rule
// that matches:
//
//	a member is terminating                  -> wait until it is gone
//	members target different revisions      -> recreate the unit (only earlier releases left such units)
//	the update completed and is recorded     -> nothing to do
//	the spec moved away from the target      -> complete the unit when it finished, recreate it otherwise
//	a member is not patched for the target   -> patch it (see updateUnit), unless a patched member
//	                                            is overdue and recovery recreates the unit anyway
//	a member has not finished                -> wait; recover members past progressDeadlineSeconds
//	every member finished                    -> flip all members to the target at once
//
// The target is the revision of the unfinished update, or, once no member is updating,
// the revision an earlier completion flipped members to. A completion that was
// interrupted before every member flipped is finished the same way, including members
// recovery recreated on their old revision meanwhile. An unfinished update is never
// redirected to another revision, so the restarts and container instances it expects
// stay verifiable. Its unit is already unavailable, so recreating it costs no budget.
func (c *ModelServingController) syncInPlaceUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, desired string) error {
	if unit.hasTerminatingPod() {
		return nil
	}
	target, single := unit.target()
	if !single {
		c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "InPlaceUpdateFallback",
			fmt.Sprintf("%s is recreated: its Pods are updated in place to different revisions", unit))
		return c.recreateUnit(ctx, ms, unit)
	}
	if target == "" {
		target = unit.completedRevision()
		if target == "" {
			return nil
		}
		if revision, same := unit.revision(); same && revision == target && c.unitRevisionRecorded(ms, unit, target) {
			return nil
		}
	}
	current, err := c.targetIsDesired(ctx, ms, unit, target, desired)
	if err != nil {
		return err
	}
	switch {
	case !current && unit.allFinished(ms, target):
		return c.finishUnitUpdate(ctx, ms, unit, target)
	case !current:
		c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "InPlaceUpdateFallback",
			fmt.Sprintf("%s is recreated: the spec changed while it was updated in place to revision %s", unit, target))
		return c.recreateUnit(ctx, ms, unit)
	case unit.needsPatch(target) && (recoveryDisabled(ms) || !c.hasOverduePod(ms, unit, target)):
		return c.updateUnit(ctx, ms, unit, target)
	case !unit.allFinished(ms, target):
		return c.recoverOverduePods(ctx, ms, unit, target)
	default:
		return c.finishUnitUpdate(ctx, ms, unit, target)
	}
}

// targetIsDesired reports whether the spec still asks for the template the unit is
// updated to. It compares like the rollout does: a ServingGroup unit by its whole
// template, a Role unit by its own Role, which still matches when other Roles changed.
func (c *ModelServingController) targetIsDesired(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, target, desired string) (bool, error) {
	if target == desired {
		return true, nil
	}
	targetMS, err := c.revisionHistory(ctx, ms).workload(ctx, target)
	if err != nil {
		return false, errors.Join(errInPlaceHistoryUnresolved, err)
	}
	var equal bool
	if unit.roleName == "" {
		equal, err = utils.EqualModelServingRevisions(target, desired, targetMS, ms)
	} else {
		equal, err = utils.EqualRoleRevisions(target, "", targetMS, ms, unit.roleName)
	}
	if err != nil {
		return false, errors.Join(errInPlaceHistoryUnresolved, err)
	}
	return equal, nil
}

func (c *ModelServingController) emitInPlaceTimeoutEvent(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, deadline time.Duration) {
	c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "InPlaceUpdateTimeout",
		fmt.Sprintf("In-place update of %s exceeded progress deadline %s, applying recovery policy %s", unit, deadline, effectiveRecoveryPolicy(ms)))
}

func (c *ModelServingController) podInGracePeriod(pod *corev1.Pod) bool {
	_, ok := c.graceMap.Load(getPodGracePeriodKey(pod))
	return ok
}

// recoverOverduePods waits for kubelet to restart the patched members on their new
// images and for them to become Ready. A member that does not finish within
// progressDeadlineSeconds of its own patch is handled like a failed Pod, so
// recoveryPolicy decides what happens: RoleRecreate and ServingGroupRecreate delete it
// after restartGracePeriodSeconds and recreate its Role or ServingGroup, while None or
// restartGracePeriodSeconds -1 leave it alone until it finishes.
func (c *ModelServingController) recoverOverduePods(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, target string) error {
	var (
		next    time.Duration
		overdue []*corev1.Pod
	)
	for i, pod := range unit.pods {
		if left, unfinished := c.timeLeft(ms, unit, i, target); !unfinished {
			continue
		} else if left > 0 {
			if next == 0 || left < next {
				next = left
			}
			continue
		}
		if !c.podInGracePeriod(pod) {
			overdue = append(overdue, pod)
		}
	}
	if next > 0 {
		c.enqueueModelServingAfter(ms, next)
	}
	if len(overdue) == 0 {
		return nil
	}
	deadline, _ := progressDeadline(ms, time.Time{})
	c.emitInPlaceTimeoutEvent(ms, unit, deadline)
	if recoveryDisabled(ms) {
		return nil
	}
	for _, pod := range overdue {
		if err := c.handleErrorPod(ms, unit.groupName, pod); err != nil {
			return err
		}
	}
	return nil
}

// hasOverduePod reports whether a patched member of the unit missed its progress
// deadline and recovery has not picked it up yet.
func (c *ModelServingController) hasOverduePod(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, target string) bool {
	for i, pod := range unit.pods {
		if left, unfinished := c.timeLeft(ms, unit, i, target); unfinished && left <= 0 && !c.podInGracePeriod(pod) {
			return true
		}
	}
	return false
}

// timeLeft returns the progress deadline left for member i, and false when the member
// is not patched or already finished.
func (c *ModelServingController) timeLeft(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, i int, target string) (time.Duration, bool) {
	state := unit.states[i]
	if !state.InProgress() || unit.finished(ms, i, target) {
		return 0, false
	}
	_, left := progressDeadline(ms, state.StartedAt.Time)
	return left, true
}

// finishUnitUpdate flips every member of the unit to revision at once, so a unit never
// carries mixed revisions, and records the revision in the store. The labels then name
// the template the containers run, even when the spec moved on meanwhile: the rollout
// updates the unit again from there, as it would a unit recreated on revision.
func (c *ModelServingController) finishUnitUpdate(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, revision string) error {
	observed, err := c.unitPodsObserved(ctx, ms, unit, revision)
	if err != nil {
		return err
	}
	if !observed {
		c.enqueueModelServingAfter(ms, enqueueAfter)
		return nil
	}
	hashes, err := c.roleHashesAt(ctx, ms, unit, revision)
	if err != nil {
		return err
	}
	writes := podWritesOf(ctx)
	flipped := false
	for i, pod := range unit.pods {
		if !unit.states[i].InProgress() {
			continue
		}
		if err := inplace.CompleteUpdate(ctx, c.kubeClientSet, pod, revision, hashes[utils.GetRoleName(pod)]); err != nil {
			return err
		}
		writes.add(pod)
		flipped = true
	}
	if err := c.recordUnitRevision(ms, unit, revision, hashes); err != nil {
		return err
	}
	if flipped {
		c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "InPlaceUpdateCompleted",
			fmt.Sprintf("In-place update of %s to revision %s completed", unit, revision))
		c.enqueueModelServing(ms)
	}
	return nil
}

// unitPodsObserved reports whether the informer shows exactly the members the unit
// has in the template of revision. A Pod created moments ago may not be observed yet,
// and completing the unit without it would leave it on the old revision.
func (c *ModelServingController) unitPodsObserved(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, revision string) (bool, error) {
	applied, err := c.revisionHistory(ctx, ms).workload(ctx, revision)
	if err != nil {
		return false, errors.Join(errInPlaceHistoryUnresolved, err)
	}
	observed := make(map[string]bool, len(unit.pods))
	for _, pod := range unit.pods {
		observed[pod.Name] = true
	}
	expected := 0
	for _, role := range applied.Spec.Template.Roles {
		if unit.roleName != "" && role.Name != unit.roleName {
			continue
		}
		roleIDs := []string{unit.roleID}
		if unit.roleName == "" {
			instances, err := c.store.GetRoleList(utils.GetNamespaceName(ms), unit.groupName, role.Name)
			if err != nil {
				return false, err
			}
			if len(instances) != roleReplicas(role) {
				return false, nil
			}
			roleIDs = roleIDs[:0]
			for _, instance := range instances {
				if instance.Status == datastore.RoleDeleting {
					return false, nil
				}
				roleIDs = append(roleIDs, instance.Name)
			}
		}
		for _, roleID := range roleIDs {
			for member := 0; member <= int(role.WorkerReplicas); member++ {
				if !observed[utils.GeneratePodName(unit.groupName, roleID, member)] {
					return false, nil
				}
				expected++
			}
		}
	}
	return expected > 0 && expected == len(unit.pods), nil
}

// unitRevisionRecorded reports whether the in-memory store already records revision (and
// a non-empty role template hash) for every Role instance in unit, as well as the
// ServingGroup itself for group-level units.
func (c *ModelServingController) unitRevisionRecorded(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, revision string) bool {
	name := utils.GetNamespaceName(ms)
	if unit.roleName == "" {
		if sgRev, ok := c.store.GetServingGroupRevision(name, unit.groupName); !ok || sgRev != revision {
			return false
		}
	}
	roles, err := c.store.GetRolesByGroup(name, unit.groupName)
	if err != nil {
		return false
	}
	roleRecorded := func(roleName, roleID string) bool {
		role := roles[roleName][roleID]
		return role != nil && role.Revision == revision && role.RoleTemplateHash != ""
	}
	if unit.roleName != "" {
		return roleRecorded(unit.roleName, unit.roleID)
	}
	seen := map[string]bool{}
	for _, pod := range unit.pods {
		roleName, roleID := utils.GetRoleName(pod), utils.GetRoleID(pod)
		key := roleName + "/" + roleID
		if seen[key] {
			continue
		}
		seen[key] = true
		if !roleRecorded(roleName, roleID) {
			return false
		}
	}
	return true
}

// roleHashesAt returns, per Role of the unit, the template hash at revision. Pods are
// rendered from the template history keeps for a revision, so the hash comes from there
// too, and stays right when revision is no longer the desired one.
func (c *ModelServingController) roleHashesAt(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, revision string) (map[string]string, error) {
	applied, err := c.revisionHistory(ctx, ms).workload(ctx, revision)
	if err != nil {
		return nil, errors.Join(errInPlaceHistoryUnresolved, err)
	}
	hashes := map[string]string{}
	for _, pod := range unit.pods {
		roleName := utils.GetRoleName(pod)
		if _, ok := hashes[roleName]; ok {
			continue
		}
		hash, err := utils.RoleRevisionHash(applied, roleName)
		if err != nil {
			return nil, err
		}
		hashes[roleName] = hash
	}
	return hashes, nil
}

// recordUnitRevision brings the in-memory store in line with the flipped Pod labels.
func (c *ModelServingController) recordUnitRevision(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, revision string, hashes map[string]string) error {
	name := utils.GetNamespaceName(ms)
	seen := map[string]bool{}
	for _, pod := range unit.pods {
		roleName, roleID := utils.GetRoleName(pod), utils.GetRoleID(pod)
		key := roleName + "/" + roleID
		if seen[key] {
			continue
		}
		seen[key] = true
		if err := c.store.UpdateRoleRevision(name, unit.groupName, roleName, roleID, revision, hashes[roleName]); err != nil {
			return err
		}
	}
	if unit.roleName == "" {
		return c.store.UpdateServingGroupRevision(name, unit.groupName, revision)
	}
	return nil
}
