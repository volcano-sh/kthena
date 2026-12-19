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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// inPlaceUnit is the set of Pods that move to a new revision together: a whole
// ServingGroup, or with RoleRollingUpdate one Role instance (entry Pod and workers).
// The revision label of a member names the template it runs; an unfinished update
// records the revision it moves the member to in the member's State.
type inPlaceUnit struct {
	groupName string
	// roleName and roleID are empty for a ServingGroup unit.
	roleName string
	roleID   string
	pods     []*corev1.Pod
	// states[i] is the in-place update state of pods[i], nil when it has none.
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

// isInPlaceUnitMember reports whether replica sync must accept existing as the member it
// wants to create although their revisions differ. Completion flips the revision label of
// members one by one, the store follows only once all of them flipped, and the spec may
// move on meanwhile. A Pod mid-update, or one an update moved to its label, is still the
// member; the in-place drive puts its unit back on one revision. After a controller
// restart, the store may be rebuilt from a sibling that completion flipped while existing
// stayed behind without in-place state, so a sibling of the same unit that carries
// expectedRevision through in-place state is accepted as proof too.
func (c *ModelServingController) isInPlaceUnitMember(ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID string, existing *corev1.Pod, expectedRevision string) bool {
	if state := inplace.GetState(existing); state != nil && (!state.Done || utils.ObjectRevision(existing) == state.Revision) {
		return true
	}
	if c.podsInformer == nil || expectedRevision == "" {
		return false
	}
	index, key := GroupNameKey, servingGroupPodKey(ms, groupName)
	if isRoleRollingUpdate(ms) {
		index, key = RoleIDKey, rolePodKey(ms, groupName, roleName, roleID)
	}
	siblings, err := c.ownedPodsByIndex(ms, index, key)
	if err != nil {
		return false
	}
	for _, sibling := range siblings {
		state := inplace.GetState(sibling)
		if state == nil {
			continue
		}
		if (!state.Done && (state.Revision == expectedRevision || utils.ObjectRevision(sibling) == expectedRevision)) ||
			(state.Done && state.Revision == expectedRevision && utils.ObjectRevision(sibling) == expectedRevision) {
			return true
		}
	}
	return false
}

// groupPodsByUnit groups the Pods of a ServingGroup into update units, keyed by Role
// ID with RoleRollingUpdate. Pods of another ModelServing incarnation and units
// without in-place update state are left out.
func groupPodsByUnit(ms *workloadv1alpha1.ModelServing, groupName string, pods []*corev1.Pod) map[string]*inPlaceUnit {
	result := map[string]*inPlaceUnit{}
	for _, pod := range pods {
		if !utils.IsOwnedByModelServingWithUID(pod, ms.UID) {
			continue
		}
		roleName, roleID := "", ""
		if isRoleRollingUpdate(ms) {
			roleName, roleID = utils.GetRoleName(pod), utils.GetRoleID(pod)
		}
		unit, ok := result[roleID]
		if !ok {
			unit = &inPlaceUnit{groupName: groupName, roleName: roleName, roleID: roleID}
			result[roleID] = unit
		}
		unit.pods = append(unit.pods, pod)
		unit.states = append(unit.states, inplace.GetState(pod))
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

// target returns the revision the unfinished update of the unit moves to, or "" when
// no member is being updated. It returns false when members are updated to different
// revisions, which only earlier releases could cause by redirecting an unfinished
// update: no single revision then describes what the members run.
func (u *inPlaceUnit) target() (string, bool) {
	target := ""
	for _, state := range u.states {
		if !state.InProgress() {
			continue
		}
		if target != "" && state.Revision != target {
			return "", false
		}
		target = state.Revision
	}
	return target, true
}

// needsPatch reports whether a member still has to be patched for target: an earlier
// start stopped halfway, or recovery recreated the member on its old revision.
func (u *inPlaceUnit) needsPatch(target string) bool {
	for i, pod := range u.pods {
		if !u.states[i].InProgress() && utils.ObjectRevision(pod) != target {
			return true
		}
	}
	return false
}

// finished reports whether member i is ready to carry revision target: it runs the
// target already, or its update finished. With recovery disabled a crash is never
// recovered, so it must not keep a member that runs its new images from finishing.
func (u *inPlaceUnit) finished(ms *workloadv1alpha1.ModelServing, i int, target string) bool {
	state, pod := u.states[i], u.pods[i]
	switch {
	case !state.InProgress():
		return utils.ObjectRevision(pod) == target
	case recoveryDisabled(ms):
		return state.ImagesUpdated(pod)
	default:
		return state.Finished(pod)
	}
}

func (u *inPlaceUnit) allFinished(ms *workloadv1alpha1.ModelServing, target string) bool {
	for i := range u.pods {
		if !u.finished(ms, i, target) {
			return false
		}
	}
	return true
}

// revision returns the revision label all members share, and false when they differ.
func (u *inPlaceUnit) revision() (string, bool) {
	if len(u.pods) == 0 {
		return "", false
	}
	revision := utils.ObjectRevision(u.pods[0])
	for _, pod := range u.pods[1:] {
		if utils.ObjectRevision(pod) != revision {
			return "", false
		}
	}
	return revision, true
}

// completedRevision returns the revision CompleteUpdate flipped members to, or "" when
// it flipped none. Should members name different revisions, the latest start wins.
func (u *inPlaceUnit) completedRevision() string {
	var (
		revision string
		latest   time.Time
	)
	for i, pod := range u.pods {
		state := u.states[i]
		if state == nil || !state.Done || state.Revision != utils.ObjectRevision(pod) {
			continue
		}
		if revision == "" || state.StartedAt.After(latest) {
			revision, latest = state.Revision, state.StartedAt.Time
		}
	}
	return revision
}

// progressDeadline returns progressDeadlineSeconds and the time left of it since since.
func progressDeadline(ms *workloadv1alpha1.ModelServing, since time.Time) (deadline, left time.Duration) {
	deadline = defaultInPlaceProgressDeadline
	if ms.Spec.RolloutStrategy != nil && ms.Spec.RolloutStrategy.ProgressDeadlineSeconds != nil {
		deadline = time.Duration(*ms.Spec.RolloutStrategy.ProgressDeadlineSeconds) * time.Second
	}
	return deadline, time.Until(since.Add(deadline))
}

// podWrites remembers the Pods that one rolling update round patched or deleted. The
// informer serves their old copies until the next round, so the round must not act
// on them again. It is used by one goroutine.
type podWrites map[string]bool

type podWritesKey struct{}

// withPodWrites returns ctx with a new, empty podWrites.
func withPodWrites(ctx context.Context) context.Context {
	return context.WithValue(ctx, podWritesKey{}, podWrites{})
}

// ensurePodWrites returns ctx with podWrites, keeping the one ctx already carries.
func ensurePodWrites(ctx context.Context) context.Context {
	if _, ok := ctx.Value(podWritesKey{}).(podWrites); ok {
		return ctx
	}
	return withPodWrites(ctx)
}

// podWritesOf returns the podWrites of ctx, or a throwaway one when ctx carries none.
func podWritesOf(ctx context.Context) podWrites {
	if writes, ok := ctx.Value(podWritesKey{}).(podWrites); ok {
		return writes
	}
	return podWrites{}
}

func (w podWrites) add(pod *corev1.Pod) {
	w[podWriteKey(pod)] = true
}

func (w podWrites) containsAny(pods []*corev1.Pod) bool {
	for _, pod := range pods {
		if w[podWriteKey(pod)] {
			return true
		}
	}
	return false
}

func podWriteKey(pod *corev1.Pod) string {
	return fmt.Sprintf("%s/%s/%s", pod.Namespace, pod.Name, pod.UID)
}
