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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// inPlaceUnit is the set of Pods that move to a new revision together: a whole
// ServingGroup, or with RoleRollingUpdate one Role instance (entry Pod and workers).
// Three revisions matter for its members:
//
//	source   the revision a member was created from, kept in its revision label
//	target   the revision an unfinished update patched a member for (State.Revision)
//	desired  the revision of the current spec
type inPlaceUnit struct {
	groupName string
	// roleName and roleID are empty for a ServingGroup unit.
	roleName string
	roleID   string
	pods     []*corev1.Pod
	// states[i] is the decoded in-place state of pods[i], nil when it has none.
	states []*inplace.State
}

func (u *inPlaceUnit) String() string {
	if u.roleName == "" {
		return "ServingGroup " + u.groupName
	}
	return fmt.Sprintf("Role %s/%s in ServingGroup %s", u.roleName, u.roleID, u.groupName)
}

// podIndex returns the Pod index and key that list the members of the unit.
func (u *inPlaceUnit) podIndex(namespace string) (string, string) {
	if u.roleName == "" {
		return GroupNameKey, fmt.Sprintf("%s/%s", namespace, u.groupName)
	}
	return RoleIDKey, fmt.Sprintf("%s/%s/%s/%s", namespace, u.groupName, u.roleName, u.roleID)
}

// onlyImagesChanged reports whether moving the unit from template source to desired
// changes nothing but container images. A Role unit compares only its own Role,
// including the scheduler and the plugins that apply to it.
func (u *inPlaceUnit) onlyImagesChanged(source, desired *workloadv1alpha1.ModelServing) bool {
	if u.roleName == "" {
		same, err := inplace.OnlyImagesChanged(source, desired)
		return err == nil && same
	}
	return inplace.OnlyRoleImagesChanged(source, desired, u.roleName)
}

func hasInPlaceState(pods []*corev1.Pod) bool {
	for _, pod := range pods {
		if _, ok := pod.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey]; ok {
			return true
		}
	}
	return false
}

// splitInPlaceUnits groups the Pods of a ServingGroup into active update units, keyed
// by Role ID with RoleRollingUpdate. Pods of another ModelServing incarnation and units
// with no in-place update state are left out.
func splitInPlaceUnits(ms *workloadv1alpha1.ModelServing, groupName string, pods []*corev1.Pod) map[string]*inPlaceUnit {
	result := map[string]*inPlaceUnit{}
	roleMode := ms.Spec.RolloutStrategy != nil && ms.Spec.RolloutStrategy.Type == workloadv1alpha1.RoleRollingUpdate
	for _, pod := range pods {
		if !utils.IsOwnedByModelServingWithUID(pod, ms.UID) {
			continue
		}
		roleName, roleID := "", ""
		if roleMode {
			roleName, roleID = utils.GetRoleName(pod), utils.GetRoleID(pod)
		}
		unit, ok := result[roleID]
		if !ok {
			unit = &inPlaceUnit{groupName: groupName, roleName: roleName, roleID: roleID}
			result[roleID] = unit
		}
		unit.pods = append(unit.pods, pod)
		unit.states = append(unit.states, inplace.StateOf(pod))
	}
	for key, unit := range result {
		if !unit.hasState() {
			delete(result, key)
		}
	}
	return result
}

func (u *inPlaceUnit) hasState() bool {
	for _, state := range u.states {
		if state != nil {
			return true
		}
	}
	return false
}

func (u *inPlaceUnit) hasTerminatingPod() bool {
	for _, pod := range u.pods {
		if utils.IsPodTerminating(pod) {
			return true
		}
	}
	return false
}

// inProgress reports whether some member has an unfinished in-place update.
func (u *inPlaceUnit) inProgress() bool {
	for _, state := range u.states {
		if state.InProgress() {
			return true
		}
	}
	return false
}

// pendingFor reports whether a member still has to be patched for goal: it was never
// patched (an earlier start failed halfway, or recovery recreated it), or it is
// patched for another revision (a retarget failed halfway, or the spec reverted).
func pendingFor(pod *corev1.Pod, state *inplace.State, goal string) bool {
	if utils.IsPodTerminating(pod) {
		return false
	}
	if state.InProgress() {
		return state.Revision != goal
	}
	return utils.ObjectRevision(pod) != goal
}

// podFinished tells whether the update of a Pod is done. With recovery disabled a crash is
// never recovered, so it must not keep a Pod that runs the target image from finishing.
func podFinished(ms *workloadv1alpha1.ModelServing, state *inplace.State, pod *corev1.Pod) bool {
	if recoveryDisabled(ms) {
		return state.OnTarget(pod)
	}
	return state.Completed(pod)
}

// inPlaceDeadline returns the progress deadline and the time left of it since since.
func inPlaceDeadline(ms *workloadv1alpha1.ModelServing, since time.Time) (deadline, left time.Duration) {
	deadline = defaultInPlaceProgressDeadline
	if ms.Spec.RolloutStrategy != nil && ms.Spec.RolloutStrategy.ProgressDeadlineSeconds != nil {
		deadline = time.Duration(*ms.Spec.RolloutStrategy.ProgressDeadlineSeconds) * time.Second
	}
	return deadline, time.Until(since.Add(deadline))
}

// inPlaceProgress classifies the members of a unit against its goal, the revision the
// unit moves to (see inPlaceGoal). Every member is pending, patched and unfinished,
// or finished: patched and Ready on the new images, or already carrying goal.
type inPlaceProgress struct {
	goal string
	// pending counts the members that still have to be patched for goal.
	pending int
	// pendingSince is when the oldest pending member started waiting for its patch:
	// when the update started for a member that existed then, or its creation for a
	// member created later, for example by recovery.
	pendingSince time.Time
	// unfinished counts the patched members that have not finished, whatever
	// revision they were patched for.
	unfinished int
	// unfinishedSince is the earliest start among the unfinished members.
	unfinishedSince time.Time
	// overdue is true when an unfinished member passed its own deadline and recovery
	// has not picked it up yet.
	overdue bool
}

func (c *ModelServingController) inPlaceProgressOf(ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, goal string) inPlaceProgress {
	progress := inPlaceProgress{goal: goal}
	// The update towards goal started with the first member patched for it. After a
	// revert no member is patched for goal yet: the unit is updating since the start
	// of the update it gives up.
	var startedAt, abandonedAt time.Time
	patchedForGoal, patched := false, false
	for i, pod := range unit.pods {
		state := unit.states[i]
		if !state.InProgress() {
			continue
		}
		start := state.StartedAt.Time
		if state.Revision == goal && (!patchedForGoal || start.Before(startedAt)) {
			startedAt, patchedForGoal = start, true
		}
		if !patched || start.Before(abandonedAt) {
			abandonedAt, patched = start, true
		}
		if podFinished(ms, state, pod) {
			continue
		}
		if progress.unfinished == 0 || start.Before(progress.unfinishedSince) {
			progress.unfinishedSince = start
		}
		progress.unfinished++
		if _, left := inPlaceDeadline(ms, start); left <= 0 && !c.podInGracePeriod(pod) {
			progress.overdue = true
		}
	}
	if !patchedForGoal {
		startedAt = abandonedAt
	}
	for i, pod := range unit.pods {
		if !pendingFor(pod, unit.states[i], goal) {
			continue
		}
		since := startedAt
		if pod.CreationTimestamp.After(since) {
			since = pod.CreationTimestamp.Time
		}
		if progress.pending == 0 || since.Before(progress.pendingSince) {
			progress.pendingSince = since
		}
		progress.pending++
	}
	return progress
}
