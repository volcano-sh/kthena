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
//  1. Drive (syncInPlaceUpdates, inplace_reconcile.go) runs first. It moves every unit
//     with an unfinished update on, regardless of budget and partition: it patches the
//     members left behind, applies the recovery policy to members that miss the
//     progress deadline, and once every member runs its new images and is Ready, flips
//     all of them to the new revision at once.
//  2. Start (updateServingGroup and updateRole, this file) replaces deleting a unit the
//     rollout selected within maxUnavailable and partition. When only container images
//     changed, and the recovery policy lets every restarted Pod restart on its own (see
//     coupledRestartReason), it patches every member and counts the unit unavailable;
//     otherwise it recreates the unit, as the Recreate method does.
//
// These two parts are the only in-place Pod writes. Whether an outdated unit is
// updated in place or recreated is decided in three levels. Start applies all three.
// The first two depend only on templates, so replica sync predicts them to provision
// maxSurge for the units the rollout recreates (rolloutRecreatesUnit, surge_rollout.go):
//
//  1. inPlaceAllowed: ms requests InPlace, every plugin supports it, and the rollout
//     budget of the unit allows unavailable units. Otherwise the unit is recreated
//     silently, as with Recreate.
//  2. restartScopeReason: recoveryPolicy lets every Pod the update restarts restart on
//     its own. Otherwise the unit is recreated with an InPlaceUpdateFallback event.
//  3. chooseUpdateAction: the live Pods allow an image-only patch. Otherwise the unit
//     is recreated with an InPlaceUpdateFallback event, without surge.
//
// Progress is recorded only on the Pods: the inplace-update-state annotation, the Pod
// generation the image patch bumps, and the generation kubelet reports as observed.
// The revision label keeps the source revision until the whole unit completes. Both
// parts therefore only read Pod state and resume after a controller restart.

const defaultInPlaceProgressDeadline = 1800 * time.Second

var errInPlaceHistoryUnresolved = errors.New("in-place source history is unresolved")

// inPlaceAllowed is the first level of the update decision: ms requests InPlace, all
// configured plugins support it, and the rollout budget of the unit allows unavailable
// units. roleName selects a Role instance unit of RoleRollingUpdate, which uses the
// maxUnavailable of its Role, and is empty for a ServingGroup unit. When false, the unit
// is recreated silently without an InPlaceUpdateFallback event.
func (c *ModelServingController) inPlaceAllowed(ms *workloadv1alpha1.ModelServing, roleName string) bool {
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
	// With no unavailable budget an in-place update could never start. Recreate uses surge instead.
	if roleName != "" {
		for _, role := range ms.Spec.Template.Roles {
			if role.Name == roleName {
				maxUnavailable, configured, err := utils.GetMaxUnavailableForRole(role)
				return err == nil && (!configured || maxUnavailable > 0)
			}
		}
		return false
	}
	if servingGroupRollout(ms) {
		maxUnavailable, err := utils.GetMaxUnavailable(ms)
		return err == nil && maxUnavailable > 0
	}
	return true
}

// restartScopeReason returns why recoveryPolicy does not let the Pods that an update
// of a unit from source to ms restarts restart on their own, or "" when it does. A
// Role unit restarts its own Pods; a ServingGroup unit restarts the Pods of the Roles
// whose template changes.
func restartScopeReason(ms, source *workloadv1alpha1.ModelServing, roleName string) string {
	if roleName != "" {
		return coupledRestartReason(ms, source, roleName)
	}
	if reason := coupledRestartReason(ms, source, ""); reason != "" {
		return reason
	}
	for _, role := range ms.Spec.Template.Roles {
		reason := coupledRestartReason(ms, source, role.Name)
		if reason == "" {
			continue
		}
		if equal, err := utils.EqualRoleRevisions("", "", source, ms, role.Name); err != nil || !equal {
			return reason
		}
	}
	return ""
}

func effectiveRecoveryPolicy(ms *workloadv1alpha1.ModelServing) workloadv1alpha1.RecoveryPolicy {
	if ms.Spec.RecoveryPolicy == "" {
		return workloadv1alpha1.RoleRecreate
	}
	return ms.Spec.RecoveryPolicy
}

// coupledRestartReason returns why the recovery policy does not let a Pod of roleName restart
// on its own, or "" when it does. RoleRecreate recreates the whole Role instance, and
// ServingGroupRecreate the whole ServingGroup, when one of its containers restarts, so
// that their Pods always start together. An in-place update restarts each Pod on its own
// and exempts that restart from recovery, so it may only restart a Pod that is alone in
// that scope. Only recoveryPolicy None allows coupled multi-Pod units to restart in place;
// restartGracePeriodSeconds -1 merely suppresses automatic deletion of crashed Pods and
// does not decouple distributed peers.
func coupledRestartReason(ms, source *workloadv1alpha1.ModelServing, roleName string) string {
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
		if roleReplicas(role) > 0 && coupledRestartReason(ms, nil, role.Name) == "" {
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
// recoveryPolicy allows independent Pod restarts, or by recreating it otherwise. The
// template of revision must equal ms for the unit.
func (c *ModelServingController) updateUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, revision string) error {
	ctx = ensurePodWrites(ctx)
	if !c.inPlaceAllowed(ms, unit.roleName) {
		return c.recreateUnit(ctx, ms, unit)
	}
	index, key := unit.podIndex(ms.Namespace)
	pods, err := c.ownedPodsByIndex(ms, index, key)
	if err != nil {
		return err
	}
	action, reason, err := c.chooseUpdateAction(ctx, ms, unit, pods, revision)
	if err != nil {
		return err
	}
	switch action {
	case actionWait:
		return nil
	case actionRecreate:
		c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "InPlaceUpdateFallback",
			fmt.Sprintf("%s is recreated instead of updated in place: %s", unit, reason))
		return c.recreateUnit(ctx, ms, unit)
	}
	return c.patchUnitImages(ctx, ms, unit, pods, revision)
}

// recreateUnit deletes the unit; it is then created again like a lost unit.
func (c *ModelServingController) recreateUnit(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit) error {
	if unit.roleName == "" {
		return c.deleteServingGroup(ctx, ms, unit.groupName)
	}
	return c.DeleteRole(ctx, ms, unit.groupName, unit.roleName, unit.roleID)
}

// updateAction tells how updateUnit moves a unit.
type updateAction int

const (
	// actionPatch means only container images differ, so the members are patched.
	actionPatch updateAction = iota
	// actionWait means the unit cannot be decided on now, for example a member is terminating.
	actionWait
	// actionRecreate means the unit is deleted and recreated, as with the Recreate method.
	actionRecreate
)

// chooseUpdateAction decides how the members of a unit move to revision. Each member
// that is not on revision yet is compared from the template it runs (its source
// revision) to ms: nothing but container images may change, the live Pod must still
// match its template, the cluster must report the Pod generation kubelet observed,
// and recoveryPolicy must let the restarted Pods restart on their own.
func (c *ModelServingController) chooseUpdateAction(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, pods []*corev1.Pod, revision string) (updateAction, string, error) {
	if len(pods) == 0 {
		return actionRecreate, "no pods found", nil
	}
	if podWritesOf(ctx).containsAny(pods) {
		// This round already patched or completed the unit; the cached Pods predate that.
		return actionWait, "", nil
	}
	checkedSources := map[string]bool{}
	awaitKubelet := false
	for _, pod := range pods {
		if utils.IsPodTerminating(pod) {
			return actionWait, "", nil
		}
		if state := inplace.GetState(pod); state.InProgress() {
			if state.Revision == revision {
				continue
			}
			return actionRecreate, fmt.Sprintf("pod %s is still being updated in place to revision %s", pod.Name, state.Revision), nil
		}
		sourceRevision := utils.ObjectRevision(pod)
		if sourceRevision == revision {
			continue
		}
		if reason := restartPolicyBlocksInPlace(pod); reason != "" {
			return actionRecreate, reason, nil
		}
		if !inplace.TracksGeneration(pod) {
			if inplace.AcknowledgedByKubelet(pod) {
				return actionRecreate, fmt.Sprintf("pod %s does not report status.observedGeneration, which needs Kubernetes 1.34 or later", pod.Name), nil
			}
			// The API server creates every Pod without status.observedGeneration, so a Pod
			// kubelet has not acknowledged yet says nothing about the cluster. Only wait for it
			// when nothing below requires recreation: an unschedulable Pod is never
			// acknowledged, and a template change may be what makes it schedulable.
			awaitKubelet = true
		}
		if missing := inplace.MissingContainers(ms, pod); len(missing) > 0 {
			return actionRecreate, fmt.Sprintf("pod %s has no container %v of the target template", pod.Name, missing), nil
		}
		source, err := c.revisionHistory(ctx, ms).workload(ctx, sourceRevision)
		if err != nil {
			// Unresolved history must not turn into a recreate or adopt the
			// current plugin inputs for a legacy source revision.
			return actionWait, "", errors.Join(errInPlaceHistoryUnresolved, err)
		}
		if !checkedSources[sourceRevision] {
			checkedSources[sourceRevision] = true
			if !unit.onlyImagesChanged(source, ms) {
				return actionRecreate, "changes other than container images", nil
			}
			if reason := restartScopeReason(ms, source, unit.roleName); reason != "" {
				return actionRecreate, reason, nil
			}
		}
		if _, drift := inplace.ChangedImages(pod, inplace.TemplateImages(ms, pod), inplace.TemplateImages(source, pod)); len(drift) > 0 {
			return actionRecreate, fmt.Sprintf("pod %s runs images of containers %v that match neither the old nor the new template", pod.Name, drift), nil
		}
	}
	if awaitKubelet {
		c.enqueueModelServingAfter(ms, enqueueAfter)
		return actionWait, "", nil
	}
	return actionPatch, "", nil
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

// patchUnitImages patches the new images into every member of the unit that is not on
// revision yet, and marks every member unavailable at once, so the rollout budget
// accounts for the unit before kubelet restarts anything.
func (c *ModelServingController) patchUnitImages(ctx context.Context, ms *workloadv1alpha1.ModelServing, unit *inPlaceUnit, pods []*corev1.Pod, revision string) error {
	// The desired revision is persisted before the first Pod refers to it; other
	// revisions come from history and exist already.
	persisted := revision != c.revisionTarget(ctx, ms)
	writes := podWritesOf(ctx)
	started := false
	for _, pod := range pods {
		state := inplace.GetState(pod)
		if !state.InProgress() {
			if utils.ObjectRevision(pod) == revision {
				continue
			}
			if !persisted {
				if err := c.ensureTargetRevision(ctx, ms, revision); err != nil {
					return err
				}
				persisted = true
			}
			source, err := c.revisionHistory(ctx, ms).workload(ctx, utils.ObjectRevision(pod))
			if err != nil {
				return errors.Join(errInPlaceHistoryUnresolved, err)
			}
			images, _ := inplace.ChangedImages(pod, inplace.TemplateImages(ms, pod), inplace.TemplateImages(source, pod))
			if _, err := inplace.UpdateImages(ctx, c.kubeClientSet, pod, images, revision, time.Now()); err != nil {
				return err
			}
			writes.add(pod)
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
// The revision a sync resolved as desired is persisted already.
func (c *ModelServingController) ensureTargetRevision(ctx context.Context, ms *workloadv1alpha1.ModelServing, revision string) error {
	history := c.revisionHistory(ctx, ms)
	if history.targetRevision == revision {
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
	target := history.decode(cr)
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
	return nil
}
