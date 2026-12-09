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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// completeInPlaceUpdates drives every unit with an unfinished in-place update towards
// completion (see reconcileInPlaceUnit). It runs before the rollout selects new units,
// so a unit completed here releases its budget in the same round. It also runs after
// the update method was switched away from InPlace, so an unfinished unit still
// completes or hits its deadline.
func (c *ModelServingController) completeInPlaceUpdates(ctx context.Context, ms *workloadv1alpha1.ModelServing, desired string) error {
	ctx = ensureRound(ctx)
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
		for _, unit := range splitInPlaceUnits(ms, sg.Name, pods) {
			if err := c.reconcileInPlaceUnit(ctx, ms, unit, desired); err != nil {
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

// reconcileInPlaceUnit moves the unfinished in-place update of a unit on. It picks the
// goal of the unit (see inPlaceGoal), classifies the members against it (see
// inPlaceProgress), and acts on the first rule that matches:
//
//	a member is terminating            -> wait until it is gone
//	no member is mid-update, split     -> update the unit to desired if a member runs it (see settleSplitUnit)
//	no member is mid-update            -> repair the store record of a finished update
//	the history of a member is unknown -> pause the unit
//	members are pending, goal desired  -> patch them; recover the unit when overdue
//	members are pending, goal stale    -> leave the unit to the rollout; recover it at the deadline
//	members are unfinished             -> wait; recover the members that pass their deadline
//	every member finished              -> flip all members to the goal at once
func (c *ModelServingController) reconcileInPlaceUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, desired string) error {
	if unit.hasTerminatingPod() {
		return nil
	}
	if !unit.inProgress() {
		if c.splitByComplete(ms, unit) {
			return c.settleSplitUnit(ctx, ms, unit, desired)
		}
		return c.repairInPlaceRevision(ctx, ms, unit)
	}
	if err := c.resolveInPlaceHistory(ctx, ms, unit); err != nil {
		return err
	}
	progress := c.inPlaceProgressOf(ms, unit, c.inPlaceGoal(ctx, ms, unit, desired))
	switch {
	case progress.pending > 0 && progress.goal == desired:
		return c.resumeUnit(ctx, ms, unit, progress)
	case progress.pending > 0:
		return c.awaitRetarget(ctx, ms, unit, progress)
	case progress.unfinished > 0:
		return c.awaitRestarts(ctx, ms, unit, progress)
	default:
		return c.completeUnit(ctx, ms, unit, progress.goal)
	}
}

// resolveInPlaceHistory loads the template every member was created from. All later
// decisions compare against it, so unknown history pauses the unit instead of
// turning into a recreate.
func (c *ModelServingController) resolveInPlaceHistory(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit) error {
	round := roundOf(ctx)
	for _, pod := range unit.pods {
		if _, err := round.source(ctx, c, ms, utils.ObjectRevision(pod)); err != nil {
			return errors.Join(errInPlaceHistoryUnresolved, err)
		}
	}
	return nil
}

// inPlaceGoal returns the revision a unit with an unfinished update moves to. The
// rollout selects a unit when its source revision differs from desired, and then moves
// it to desired within budget and partition. So the unit moves to desired by itself
// exactly where the rollout would not do it:
//
//   - some member is already patched for desired: the rollout started that update, and
//     a member left behind joins it;
//   - desired is the source of a member: the spec was reverted, and the rollout sees the
//     unit as up to date, although its containers run the images of another target.
//
// Otherwise the unit finishes the update it is in, towards the target of the most recent
// start, and carries that revision until the rollout selects it again.
func (c *ModelServingController) inPlaceGoal(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, desired string) string {
	var (
		goal   string
		latest time.Time
	)
	for i, state := range unit.states {
		if !state.InProgress() {
			continue
		}
		if state.Revision == desired || c.sourceIsDesired(ctx, ms, unit, unit.pods[i], desired) {
			return desired
		}
		if goal == "" || state.StartedAt.After(latest) {
			goal, latest = state.Revision, state.StartedAt.Time
		}
	}
	return goal
}

// sourceIsDesired reports whether the rollout sees the template a Pod was created from
// as the desired one, comparing like the rollout does: a ServingGroup unit by its whole
// template, a Role unit by its own Role only, which can match while other Roles changed.
// The two must agree, or a unit could be left to neither of them.
func (c *ModelServingController) sourceIsDesired(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, pod *corev1.Pod, desired string) bool {
	source := utils.ObjectRevision(pod)
	if source == desired {
		return true
	}
	sourceMS, err := roundOf(ctx).source(ctx, c, ms, source)
	if err != nil {
		return false
	}
	var equal bool
	if unit.roleName == "" {
		equal, err = utils.EqualModelServingRevisions(source, desired, sourceMS, ms)
	} else {
		equal, err = utils.EqualRoleRevisions(source, "", sourceMS, ms, unit.roleName)
	}
	c.revisionHistory(ctx, ms).recordComparisonError(unit.groupName+"/"+unit.roleID+" in-place revert", err)
	return err == nil && equal
}

// resumeUnit patches the members that still have to be patched for the desired
// revision: those an earlier start left behind, those recovery recreated, or all of
// them after a revert. It runs regardless of budget and partition: the rollout counted
// the unit when it started the update, and never selects a reverted unit again.
func (c *ModelServingController) resumeUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, progress inPlaceProgress) error {
	deadline, left := inPlaceDeadline(ms, progress.pendingSince)
	canRecover := left <= 0 && !recoveryDisabled(ms)
	// Give up on patching only while a patched member is overdue itself. A member
	// recreated by the recovery of a sibling must get its patch and its own deadline,
	// instead of being deleted again against the start of a finished sibling.
	if canRecover && progress.overdue {
		return c.handleInPlaceTimeout(ctx, ms, unit, progress.goal, deadline, false)
	}
	if left > 0 {
		c.enqueueModelServingAfter(ms, left)
	}
	err := c.updateUnit(ctx, ms, unit, progress.goal)
	if err != nil && canRecover {
		c.emitInPlaceTimeoutEvent(ms, unit, deadline)
		return c.recreateUnit(ctx, ms, unit)
	}
	return err
}

// awaitRetarget handles a unit left half patched towards a revision that is no longer
// desired. Members are only ever patched towards the desired revision: finishing a
// stale target could repeat forever when its image is broken, as recovery recreates
// members on the source revision. The rollout retargets the unit when it selects it;
// when it does not (for example under a raised partition), the whole unit is recovered
// at the deadline, finished members included, so it comes back on a single revision.
func (c *ModelServingController) awaitRetarget(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, progress inPlaceProgress) error {
	deadline, left := inPlaceDeadline(ms, progress.pendingSince)
	if left > 0 {
		c.enqueueModelServingAfter(ms, left)
		return nil
	}
	return c.handleInPlaceTimeout(ctx, ms, unit, progress.goal, deadline, true)
}

// awaitRestarts waits for kubelet to restart the patched members on their new images
// and for them to become Ready. Members that miss their own deadline are recovered.
func (c *ModelServingController) awaitRestarts(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, progress inPlaceProgress) error {
	deadline, left := inPlaceDeadline(ms, progress.unfinishedSince)
	if left > 0 {
		c.enqueueModelServingAfter(ms, left)
		return nil
	}
	return c.handleInPlaceTimeout(ctx, ms, unit, progress.goal, deadline, false)
}

func (c *ModelServingController) emitInPlaceTimeoutEvent(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, deadline time.Duration) {
	c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "InPlaceUpdateTimeout",
		fmt.Sprintf("In-place update of %s exceeded progress deadline %s, applying recovery policy %s", unit, deadline, effectiveRecoveryPolicy(ms)))
}

func (c *ModelServingController) podInGracePeriod(pod *corev1.Pod) bool {
	_, ok := c.graceMap.Load(getPodGracePeriodKey(pod))
	return ok
}

// handleInPlaceTimeout treats the members that did not finish in time as error Pods, so
// the recovery policy decides what happens: ServingGroupRecreate and RoleRecreate go
// through handleErrorPod (grace period, deletion, then recreation of the Role or
// ServingGroup), while None or restartGracePeriodSeconds -1 leaves the Pods alone.
// Members that were never patched for goal are deleted directly: they are healthy, so
// the error path would keep them, and the unit cannot finish without them. With
// wholeUnit the unit can no longer finish at all, so finished members are recovered too.
func (c *ModelServingController) handleInPlaceTimeout(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, goal string, deadline time.Duration, wholeUnit bool) error {
	if recoveryDisabled(ms) {
		c.emitInPlaceTimeoutEvent(ms, unit, deadline)
		return nil
	}
	round := roundOf(ctx)
	var nextDeadline time.Duration
	timedOut := false
	timeout := func() {
		if !timedOut {
			c.emitInPlaceTimeoutEvent(ms, unit, deadline)
			timedOut = true
		}
	}
	for i, pod := range unit.pods {
		state := unit.states[i]
		if !state.InProgress() {
			if pendingFor(pod, state, goal) {
				timeout()
				err := c.kubeClientSet.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, *metav1.NewPreconditionDeleteOptions(string(pod.UID)))
				if err != nil && !apierrors.IsNotFound(err) {
					return err
				}
				round.wrote(pod)
			}
			continue
		}
		if !wholeUnit {
			if podFinished(ms, state, pod) {
				continue
			}
			if _, left := inPlaceDeadline(ms, state.StartedAt.Time); left > 0 {
				if nextDeadline == 0 || left < nextDeadline {
					nextDeadline = left
				}
				continue
			}
		}
		if c.podInGracePeriod(pod) {
			continue
		}
		timeout()
		if err := c.handleErrorPod(ms, unit.groupName, pod); err != nil {
			return err
		}
	}
	if nextDeadline > 0 {
		c.enqueueModelServingAfter(ms, nextDeadline)
	}
	return nil
}

// completeUnit flips every member to goal at once, so a unit never carries mixed
// revisions. The labels then describe the template the containers run, even when the
// spec moved on meanwhile; the rollout updates the unit again from there, as it would
// a unit recreated on goal.
func (c *ModelServingController) completeUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, goal string) error {
	observed, err := c.unitFullyObserved(ctx, ms, unit, goal)
	if err != nil {
		return err
	}
	if !observed {
		c.enqueueModelServingAfter(ms, enqueueAfter)
		return nil
	}
	hashes, err := c.roleHashesAt(ctx, ms, unit, goal)
	if err != nil {
		return err
	}
	round := roundOf(ctx)
	for i, pod := range unit.pods {
		if !unit.states[i].InProgress() {
			continue
		}
		if err := inplace.Complete(ctx, c.kubeClientSet, pod, goal, hashes[utils.GetRoleName(pod)]); err != nil {
			return err
		}
		round.wrote(pod)
	}
	if err := c.recordUnitRevision(ms, unit, goal, hashes); err != nil {
		return err
	}
	c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "InPlaceUpdateCompleted",
		fmt.Sprintf("In-place update of %s to revision %s completed", unit, goal))
	c.enqueueModelServing(ms)
	return nil
}

// unitFullyObserved proves the whole unit is observed before advancing its identity to
// target. A successful CREATE may not yet be in the informer; completing just the
// visible entry would otherwise strand a late worker on the old revision.
func (c *ModelServingController) unitFullyObserved(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, target string) (bool, error) {
	expected := 0
	for _, desired := range ms.Spec.Template.Roles {
		if unit.roleName != "" && desired.Name != unit.roleName {
			continue
		}
		instances, err := c.store.GetRoleList(utils.GetNamespaceName(ms), unit.groupName, desired.Name)
		if err != nil {
			return false, err
		}
		if unit.roleName == "" && len(instances) != roleReplicas(desired) {
			return false, nil
		}
		found := false
		for _, instance := range instances {
			if unit.roleName != "" && instance.Name != unit.roleID {
				continue
			}
			if instance.Status == datastore.RoleDeleting {
				return false, nil
			}
			applied, source, _, err := c.appliedRoleTemplate(ctx, ms, unit.groupName, desired.Name, instance)
			if err != nil {
				return false, errors.Join(errInPlaceHistoryUnresolved, err)
			}
			members := make([]*corev1.Pod, 0, len(unit.pods))
			for i, pod := range unit.pods {
				observed := utils.ObjectRevision(pod)
				state := unit.states[i]
				patchedForTarget := state.InProgress() && state.Revision != "" && state.Revision == target
				if observed != source && observed != target && !patchedForTarget {
					continue
				}
				// A previous Complete may have patched some labels before its
				// response was lost. Both identities are valid during that retry.
				member := pod
				if observed != source {
					member = pod.DeepCopy()
					member.Labels[workloadv1alpha1.RevisionLabelKey] = source
				}
				members = append(members, member)
			}
			if !rolePodsComplete(ms, unit.groupName, instance.Name, applied, source, members, false) {
				return false, nil
			}
			expected += 1 + int(applied.WorkerReplicas)
			found = true
		}
		if unit.roleName != "" && !found {
			return false, nil
		}
	}
	return expected > 0 && len(unit.pods) == expected, nil
}

// splitByComplete reports whether an interrupted Complete left the members of a unit on
// different revisions: Complete flipped some member to a revision the store does not
// record for its Role instance, and another member carries a different revision. That
// member lost its update when it was recreated, on the revision the store records,
// before Complete was retried; otherwise it would still be mid-update.
func (c *ModelServingController) splitByComplete(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit) bool {
	if len(unit.pods) == 0 {
		return false
	}
	roles, err := c.store.GetRolesByGroup(utils.GetNamespaceName(ms), unit.groupName)
	if err != nil {
		return false
	}
	first := utils.ObjectRevision(unit.pods[0])
	mixed, flipped := false, false
	for i, pod := range unit.pods {
		revision := utils.ObjectRevision(pod)
		mixed = mixed || revision != first
		recorded := roles[utils.GetRoleName(pod)][utils.GetRoleID(pod)]
		if state := unit.states[i]; state != nil && state.Done && state.Revision == revision && (recorded == nil || recorded.Revision != revision) {
			flipped = true
		}
	}
	return mixed && flipped
}

// settleSplitUnit puts a unit an interrupted Complete left split (see splitByComplete)
// back on one revision. When a member runs the desired revision, for example because
// the spec was reverted to the revision the store records, the rollout may see the unit
// as current and never select it again, so the unit is updated to desired here, from
// the source of each member. This ignores budget and partition: the Role instance of the
// flipped member is incomplete on the revision the store records, so the unit already
// counts as unavailable. Otherwise the store records an outdated revision, and the
// rollout updates the unit when it selects it.
func (c *ModelServingController) settleSplitUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, desired string) error {
	if err := c.resolveInPlaceHistory(ctx, ms, unit); err != nil {
		return err
	}
	for _, pod := range unit.pods {
		if c.sourceIsDesired(ctx, ms, unit, pod, desired) {
			return c.updateUnit(ctx, ms, unit, desired)
		}
	}
	return nil
}

// repairInPlaceRevision re-records the revision of a unit whose Pods were all flipped by
// an in-place update, in case the store missed it (for example the final Complete patch
// persisted but its response was lost, and the retry found nothing in progress). The
// flipped revision need not be the desired one anymore.
func (c *ModelServingController) repairInPlaceRevision(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit) error {
	if len(unit.pods) == 0 {
		return nil
	}
	revision := utils.ObjectRevision(unit.pods[0])
	flipped := false
	for i, pod := range unit.pods {
		if utils.ObjectRevision(pod) != revision {
			return nil
		}
		if state := unit.states[i]; state != nil && state.Done && state.Revision == revision {
			flipped = true
		}
	}
	if !flipped || c.unitRevisionRecorded(ms, unit, revision) {
		return nil
	}
	observed, err := c.unitFullyObserved(ctx, ms, unit, revision)
	if err != nil || !observed {
		return err
	}
	hashes, err := c.roleHashesAt(ctx, ms, unit, revision)
	if err != nil {
		return err
	}
	return c.recordUnitRevision(ms, unit, revision, hashes)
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
