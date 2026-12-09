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
	"k8s.io/klog/v2"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// In-place update moves an update unit (a whole ServingGroup, or one Role instance
// with RoleRollingUpdate, see inPlaceUnit) to a new revision by patching the container
// images of its Pods instead of deleting and recreating them. Every rolling update
// round (manageRollingUpdateWithPolicy) runs two parts:
//
//  1. Drive (completeInPlaceUpdates, inplace_reconcile.go) runs first. It moves every unit
//     with an unfinished update on, regardless of budget and partition: it patches the
//     members left behind, applies the recovery policy to members that miss the
//     progress deadline, and once every member runs its new images and is Ready, flips
//     all of them to the new revision at once.
//  2. Start (updateServingGroup and updateRole, this file) replaces deleting a unit the
//     rollout selected within maxUnavailable and partition. When only container images
//     changed, and the recovery policy lets every Pod to restart do so on its own (see
//     restartScopeOf), it patches every member and counts the unit unavailable; otherwise
//     it recreates the unit, as the Recreate method does.
//
// Progress is recorded only on the Pods (the inplace-update-state annotation), and their
// revision label keeps the source revision until the whole unit completes. Both parts
// therefore only read Pod state and resume after a controller restart.

const defaultInPlaceProgressDeadline = 1800 * time.Second

var errInPlaceHistoryUnresolved = errors.New("in-place source history is unresolved")

// inPlaceConfiguredAndBudgeted reports whether ms requests InPlace, all configured
// plugins support it, and the ServingGroup rollout budget allows unavailable units.
// When false, units are recreated silently without an InPlaceUpdateFallback event.
func (c *ModelServingController) inPlaceConfiguredAndBudgeted(ms *workloadv1alpha1.ModelServing) bool {
	if inplace.UpdateMethodOf(ms) != workloadv1alpha1.InPlaceUpdateMethod {
		return false
	}
	chain, err := c.buildPluginChain(ms)
	if err != nil {
		klog.Warningf("cannot build plugin chain of ModelServing %s/%s, fall back to recreate: %v", ms.Namespace, ms.Name, err)
		return false
	}
	if name, unsupported := chain.PluginWithoutInPlaceUpdate(); unsupported {
		klog.V(2).Infof("plugin %s of ModelServing %s/%s does not support in-place update, fall back to recreate", name, ms.Namespace, ms.Name)
		return false
	}
	if ms.Spec.RolloutStrategy == nil || ms.Spec.RolloutStrategy.Type == workloadv1alpha1.ServingGroupRollingUpdate {
		// With no unavailable budget an in-place update could never start. Recreate uses surge instead.
		maxUnavailable, err := utils.GetMaxUnavailable(ms)
		return err == nil && maxUnavailable > 0
	}
	return true
}

// updatesInPlace reports whether the rolling update of ms may use in-place updates.
// When it is false the controller behaves as for Recreate, including maxSurge.
func (c *ModelServingController) updatesInPlace(ms *workloadv1alpha1.ModelServing) bool {
	if !c.inPlaceConfiguredAndBudgeted(ms) {
		return false
	}
	if !anyRoleRestartsAlone(ms) {
		klog.V(2).Infof("recoveryPolicy %s of ModelServing %s/%s restarts no Pod on its own, fall back to recreate", effectiveRecoveryPolicy(ms), ms.Namespace, ms.Name)
		return false
	}
	return true
}

// servingGroupsUpdateInPlace refines updatesInPlace for ServingGroupRollingUpdate
// surge provisioning: when every outdated ServingGroup outside partition changes a
// Role whose recoveryPolicy forces recreation, none of them can update in place, so
// maxSurge should be provisioned just like Recreate.
func (c *ModelServingController) servingGroupsUpdateInPlace(
	ctx context.Context,
	ms *workloadv1alpha1.ModelServing,
	groups []datastore.ServingGroup,
	newRevision string,
	partition int,
) bool {
	if !c.updatesInPlace(ms) {
		return false
	}
	round := roundOf(ctx)
	hasOutdated := false
	for _, group := range groups {
		if partitionProtected(group.Name, partition) || c.compareServingGroupTemplate(ctx, ms, group, newRevision) != templateDifferent {
			continue
		}
		hasOutdated = true
		source, err := round.source(ctx, c, ms, group.Revision)
		if err != nil {
			// Unknown history is conservative: do not provision surge prematurely.
			return true
		}
		if groupChangesCanRestartAlone(round, ms, source, group.Revision) {
			return true
		}
	}
	return !hasOutdated
}

func groupChangesCanRestartAlone(round *inPlaceRound, ms, source *workloadv1alpha1.ModelServing, sourceRevision string) bool {
	if restartScopeOf(ms, source, "") != "" {
		return false
	}
	for _, role := range ms.Spec.Template.Roles {
		if restartScopeOf(ms, source, role.Name) != "" && !round.isRoleEqual(sourceRevision, role.Name, source, ms) {
			return false
		}
	}
	return true
}

// mayProvisionServingGroupSurge reports whether a ServingGroupRollingUpdate of ms may add
// maxSurge ServingGroups, judged without its target revision: always when in-place updates
// are not used, and otherwise when some Role restarts together with other Pods, as a
// rollout that changes such a Role recreates every outdated ServingGroup (see
// servingGroupsUpdateInPlace).
func (c *ModelServingController) mayProvisionServingGroupSurge(ms *workloadv1alpha1.ModelServing) bool {
	if !c.updatesInPlace(ms) {
		return true
	}
	for _, role := range ms.Spec.Template.Roles {
		if roleReplicas(role) > 0 && restartScopeOf(ms, nil, role.Name) != "" {
			return true
		}
	}
	return false
}

// roleUpdatesInPlace is updatesInPlace for RoleRollingUpdate, where each Role owns its budget.
func (c *ModelServingController) roleUpdatesInPlace(ms *workloadv1alpha1.ModelServing, roleName string) bool {
	return c.updatesInPlace(ms) && roleMayUpdateInPlace(ms, roleName)
}

func roleBudgetAllowsInPlace(ms *workloadv1alpha1.ModelServing, roleName string) bool {
	for _, role := range ms.Spec.Template.Roles {
		if role.Name != roleName {
			continue
		}
		maxUnavailable, configured, err := utils.GetMaxUnavailableForRole(role)
		return err == nil && (!configured || maxUnavailable > 0)
	}
	return false
}

// roleMayUpdateInPlace reports whether the instances of a Role can be updated in place
// under RoleRollingUpdate: the Role has an unavailable budget, and its Pods may restart
// on their own.
func roleMayUpdateInPlace(ms *workloadv1alpha1.ModelServing, roleName string) bool {
	return roleBudgetAllowsInPlace(ms, roleName) && restartScopeOf(ms, nil, roleName) == ""
}

func effectiveRecoveryPolicy(ms *workloadv1alpha1.ModelServing) workloadv1alpha1.RecoveryPolicy {
	if ms.Spec.RecoveryPolicy == "" {
		return workloadv1alpha1.RoleRecreate
	}
	return ms.Spec.RecoveryPolicy
}

// restartScopeOf returns why the recovery policy does not let a Pod of roleName restart
// on its own, or "" when it does. RoleRecreate recreates the whole Role instance, and
// ServingGroupRecreate the whole ServingGroup, when one of its containers restarts, so
// that their Pods always start together. An in-place update restarts each Pod on its own
// and exempts that restart from recovery, so it may only restart a Pod that is alone in
// that scope. Only recoveryPolicy None allows coupled multi-Pod units to restart in place;
// restartGracePeriodSeconds -1 merely suppresses automatic deletion of crashed Pods and
// does not decouple distributed peers.
func restartScopeOf(ms, source *workloadv1alpha1.ModelServing, roleName string) string {
	switch effectiveRecoveryPolicy(ms) {
	case workloadv1alpha1.NoneRestartPolicy:
		return ""
	case workloadv1alpha1.RoleRecreate:
		if roleName != "" && roleHasWorkers(ms, source, roleName) {
			return fmt.Sprintf("recoveryPolicy RoleRecreate restarts all Pods of Role %s together", roleName)
		}
	case workloadv1alpha1.ServingGroupRecreate:
		if servingGroupHasMultiplePods(ms, source) {
			return "recoveryPolicy ServingGroupRecreate restarts all Pods of a ServingGroup together"
		}
	}
	return ""
}

func workerReplicasOf(ms *workloadv1alpha1.ModelServing, roleName string) int32 {
	if ms == nil {
		return 0
	}
	for i := range ms.Spec.Template.Roles {
		if ms.Spec.Template.Roles[i].Name == roleName {
			return ms.Spec.Template.Roles[i].WorkerReplicas
		}
	}
	return 0
}

func roleHasWorkers(ms, source *workloadv1alpha1.ModelServing, roleName string) bool {
	return workerReplicasOf(ms, roleName) > 0 || workerReplicasOf(source, roleName) > 0
}

func servingGroupHasMultiplePods(ms, source *workloadv1alpha1.ModelServing) bool {
	pods := 0
	for _, role := range ms.Spec.Template.Roles {
		replicas := roleReplicas(role)
		if replicas <= 0 {
			continue
		}
		if replicas > 1 || roleHasWorkers(ms, source, role.Name) {
			return true
		}
		pods++
		if pods > 1 {
			return true
		}
	}
	return false
}

// anyRoleRestartsAlone reports whether some Pod of ms may restart on its own, so that
// an update could restart it in place.
func anyRoleRestartsAlone(ms *workloadv1alpha1.ModelServing) bool {
	for _, role := range ms.Spec.Template.Roles {
		if roleReplicas(role) > 0 && restartScopeOf(ms, nil, role.Name) == "" {
			return true
		}
	}
	return false
}

// updateServingGroup replaces deleting an outdated ServingGroup selected by the rollout.
func (c *ModelServingController) updateServingGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, sg datastore.ServingGroup, revision string) error {
	return c.updateUnit(ctx, ms, &inPlaceUnit{groupName: sg.Name}, revision)
}

// updateRole replaces deleting an outdated Role instance selected by the rollout.
func (c *ModelServingController) updateRole(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID, revision string) error {
	return c.updateUnit(ctx, ms, &inPlaceUnit{groupName: groupName, roleName: roleName, roleID: roleID}, revision)
}

// updateUnit moves a unit to revision: in place when only container images change and
// recoveryPolicy allows independent Pod restarts, or by recreating it otherwise.
func (c *ModelServingController) updateUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, revision string) error {
	ctx = ensureRound(ctx)
	if !roundOf(ctx).enabledFor(c, ms) || (unit.roleName != "" && !roleBudgetAllowsInPlace(ms, unit.roleName)) {
		return c.recreateUnit(ctx, ms, unit)
	}
	index, key := unit.podIndex(ms.Namespace)
	pods, err := c.ownedPodsByIndex(ms, index, key)
	if err != nil {
		return err
	}
	verdict, reason, err := c.checkInPlace(ctx, ms, unit, pods, revision)
	if err != nil {
		return err
	}
	switch verdict {
	case verdictWait:
		return nil
	case verdictRecreate:
		c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "InPlaceUpdateFallback",
			fmt.Sprintf("%s is recreated instead of updated in place: %s", unit, reason))
		return c.recreateUnit(ctx, ms, unit)
	}
	return c.startInPlaceUpdate(ctx, ms, unit, pods, revision)
}

// recreateUnit deletes the unit; it is then created again like a lost unit.
func (c *ModelServingController) recreateUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit) error {
	if unit.roleName == "" {
		return c.deleteServingGroup(ctx, ms, unit.groupName)
	}
	return c.DeleteRole(ctx, ms, unit.groupName, unit.roleName, unit.roleID)
}

// inPlaceVerdict tells how updateUnit moves a unit.
type inPlaceVerdict int

const (
	// verdictPatch means only container images differ, so the members are patched.
	verdictPatch inPlaceVerdict = iota
	// verdictWait means the unit cannot be decided on now, for example a member is terminating.
	verdictWait
	// verdictRecreate means the unit is deleted and recreated, as with the Recreate method.
	verdictRecreate
)

// checkInPlace decides how the members of a unit move to revision. Each member is
// compared from the template it was created from (its source revision) to ms: nothing
// but container images may differ, and the live Pod must still match its template.
// Finally, the recovery policy must let every member the update restarts restart alone.
func (c *ModelServingController) checkInPlace(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, pods []*corev1.Pod, revision string) (inPlaceVerdict, string, error) {
	if len(pods) == 0 {
		return verdictRecreate, "no pods found", nil
	}
	round := roundOf(ctx)
	if round.wroteAny(pods) {
		// This round already patched or completed the unit; the cached Pods predate that.
		return verdictWait, "", nil
	}
	var restarting []*corev1.Pod
	var checkedSources []string
	seenSources := map[string]bool{}
	for _, pod := range pods {
		if utils.IsPodTerminating(pod) {
			return verdictWait, "", nil
		}
		state := inplace.StateOf(pod)
		if state.InProgress() {
			if len(state.Patched) > 0 {
				restarting = append(restarting, pod)
			}
			if state.Revision == revision {
				// Already patched for revision and waiting for kubelet: nothing to read again.
				continue
			}
		}
		if reason := restartPolicyBlocksInPlace(pod); reason != "" {
			return verdictRecreate, reason, nil
		}
		sourceRevision := utils.ObjectRevision(pod)
		if sourceRevision == revision {
			continue
		}
		if missing := inplace.MissingContainers(ms, pod); len(missing) > 0 {
			return verdictRecreate, fmt.Sprintf("pod %s has no container %v of the target template", pod.Name, missing), nil
		}
		source, err := round.source(ctx, c, ms, sourceRevision)
		if err != nil {
			// Unresolved history must not turn into a recreate or adopt the
			// current plugin inputs for a legacy source revision.
			return verdictWait, "", err
		}
		if !seenSources[sourceRevision] {
			seenSources[sourceRevision] = true
			checkedSources = append(checkedSources, sourceRevision)
		}
		if !round.onlyImagesChanged(unit, sourceRevision, source, ms) {
			return verdictRecreate, "changes other than container images", nil
		}
		images, drift := inplace.ImagesToPatch(pod, inplace.TargetImages(ms, pod), inplace.TargetImages(source, pod))
		if len(drift) > 0 {
			return verdictRecreate, fmt.Sprintf("pod %s runs images of containers %v that match neither the old nor the new template", pod.Name, drift), nil
		}
		if len(images) > 0 && (!state.InProgress() || len(state.Patched) == 0) {
			restarting = append(restarting, pod)
		}
	}
	reason, err := c.checkRestartScope(round, ms, unit, pods, restarting, checkedSources)
	if err != nil {
		return verdictWait, "", err
	}
	if reason != "" {
		return verdictRecreate, reason, nil
	}
	return verdictPatch, "", nil
}

func (c *ModelServingController) checkRestartScope(
	round *inPlaceRound,
	ms *workloadv1alpha1.ModelServing,
	unit *inPlaceUnit,
	pods, restarting []*corev1.Pod,
	checkedSources []string,
) (string, error) {
	switch effectiveRecoveryPolicy(ms) {
	case workloadv1alpha1.NoneRestartPolicy:
		return "", nil
	case workloadv1alpha1.ServingGroupRecreate:
		if len(pods) > 1 || restartScopeOf(ms, nil, "") != "" {
			return "recoveryPolicy ServingGroupRecreate restarts all Pods of a ServingGroup together", nil
		}
		for _, rev := range checkedSources {
			if restartScopeOf(ms, round.sources[rev], "") != "" {
				return "recoveryPolicy ServingGroupRecreate restarts all Pods of a ServingGroup together", nil
			}
		}
		if unit.roleName != "" {
			groupPods, err := c.ownedPodsByIndex(ms, GroupNameKey, fmt.Sprintf("%s/%s", ms.Namespace, unit.groupName))
			if err != nil {
				return "", err
			}
			if len(groupPods) > 1 {
				return "recoveryPolicy ServingGroupRecreate restarts all Pods of a ServingGroup together", nil
			}
		}
		return "", nil
	case workloadv1alpha1.RoleRecreate:
		if unit.roleName != "" {
			if reason := restartScopeOf(ms, nil, unit.roleName); reason != "" {
				return reason, nil
			}
			for _, rev := range checkedSources {
				if reason := restartScopeOf(ms, round.sources[rev], unit.roleName); reason != "" {
					return reason, nil
				}
			}
			return "", nil
		}
		for _, pod := range restarting {
			roleName := utils.GetRoleName(pod)
			if reason := restartScopeOf(ms, round.sources[utils.ObjectRevision(pod)], roleName); reason != "" {
				return reason, nil
			}
		}
		for _, rev := range checkedSources {
			source := round.sources[rev]
			for _, role := range ms.Spec.Template.Roles {
				if reason := restartScopeOf(ms, source, role.Name); reason != "" && !round.isRoleEqual(rev, role.Name, source, ms) {
					return reason, nil
				}
			}
		}
		return "", nil
	default:
		return "", nil
	}
}

// restartPolicyBlocksInPlace returns why the kubelet may not restart a container
// after its image changed, or "" when it always does.
func restartPolicyBlocksInPlace(pod *corev1.Pod) string {
	if pod.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		return fmt.Sprintf("pod %s restartPolicy is not Always", pod.Name)
	}
	for _, container := range pod.Spec.Containers {
		if container.RestartPolicy != nil && *container.RestartPolicy != corev1.ContainerRestartPolicyAlways {
			return fmt.Sprintf("container %s of pod %s has restartPolicy %s", container.Name, pod.Name, *container.RestartPolicy)
		}
		if len(container.RestartPolicyRules) > 0 {
			return fmt.Sprintf("container %s of pod %s has restartPolicyRules", container.Name, pod.Name)
		}
	}
	return ""
}

// ownedPodsByIndex lists Pods from an index and drops those owned by a different
// ModelServing incarnation, which must never be patched.
func (c *ModelServingController) ownedPodsByIndex(ms *workloadv1alpha1.ModelServing, index, key string) ([]*corev1.Pod, error) {
	pods, err := c.getPodsByIndex(index, key)
	if err != nil {
		return nil, err
	}
	owned := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if utils.IsOwnedByModelServingWithUID(pod, ms.UID) {
			owned = append(owned, pod)
		}
	}
	return owned, nil
}

// startInPlaceUpdate patches every member of a unit to the images of revision and marks
// it unavailable at once, so the rollout budget accounts for the unit before kubelet
// restarted anything. Members already patched for revision are only marked.
func (c *ModelServingController) startInPlaceUpdate(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, pods []*corev1.Pod, revision string) error {
	round := roundOf(ctx)
	started := false
	for _, pod := range pods {
		state := inplace.StateOf(pod)
		if utils.ObjectRevision(pod) == revision && !state.InProgress() {
			continue
		}
		if !state.InProgress() || state.Revision != revision {
			if err := c.ensureTargetRevision(ctx, ms, revision); err != nil {
				return err
			}
			var sourceImages map[string]string
			if source := round.sources[utils.ObjectRevision(pod)]; source != nil {
				sourceImages = inplace.TargetImages(source, pod)
			}
			images, _ := inplace.ImagesToPatch(pod, inplace.TargetImages(ms, pod), sourceImages)
			if _, err := inplace.Start(ctx, c.kubeClientSet, pod, images, revision, time.Now()); err != nil {
				return err
			}
			round.wrote(pod)
			started = true
			klog.V(2).Infof("Pod %s/%s is updated in place to revision %s", pod.Namespace, pod.Name, revision)
		}
		if err := c.markPodUnavailable(ms, unit.groupName, pod); err != nil {
			return err
		}
	}
	if started {
		c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "InPlaceUpdateStarted",
			fmt.Sprintf("Updating images in place in %s to revision %s", unit, revision))
	}
	return nil
}

// ensureTargetRevision persists the target template so a later recovery never depends
// on the mutable spec. An existing revision is kept as is: role replicas are not part
// of the revision hash, so re-creating it mid-rollout would fail on a data mismatch.
func (c *ModelServingController) ensureTargetRevision(ctx context.Context, ms *workloadv1alpha1.ModelServing, revision string) error {
	round := roundOf(ctx)
	if round.targetStored {
		return nil
	}
	cr, err := utils.GetControllerRevision(ctx, c.kubeClientSet, ms, revision)
	if err != nil {
		return err
	}
	if cr == nil {
		data, err := utils.BuildRevisionData(ms)
		if err != nil {
			return err
		}
		cr, _, err = utils.RecordModelServingRevision(ctx, c.kubeClientSet, ms, data)
		if err != nil {
			return err
		}
		if cr.Labels[utils.ControllerRevisionRevisionLabelKey] != revision {
			return fmt.Errorf("in-place target revision %s disappeared; retry with the newly resolved identity", revision)
		}
	}
	target := c.revisionHistory(ctx, ms).decode(cr)
	if target.err != nil {
		return target.err
	}
	equal, err := utils.EqualModelServingRevisions(revision, revision, target.workload, ms)
	if err != nil {
		return err
	}
	if !equal {
		return fmt.Errorf("in-place target revision %s differs from the desired template", revision)
	}
	round.targetStored = true
	return nil
}
