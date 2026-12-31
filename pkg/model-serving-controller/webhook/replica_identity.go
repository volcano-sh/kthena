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

package webhook

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	lwsv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// These keys select instances, identify applied revisions, or authorize work.
// They must come from the controller even when the Pod has a user template.
var hashManagedLabels = []string{
	workload.ModelServingNameLabelKey, workload.GroupNameLabelKey,
	workload.RoleLabelKey, workload.RoleIDKey, workload.RankLabelKey,
	workload.EntryLabelKey, workload.RevisionLabelKey, workload.RoleTemplateHashLabelKey, workload.ScaleRepresentativeLabelKey,
	workload.GroupName + "/model-uid", plugins.HeadlessServicePluginLabelKey,
}

var hashManagedAnnotations = []string{
	workload.HashDeletionAnnotationKey, workload.InPlaceUpdateStateAnnotationKey,
	utils.ControllerRevisionDataVersionAnnotation, utils.CoordinatedRoleReplicaBaselineAnnotation,
	scheduling.KubeGroupNameAnnotationKey, batch.TaskSpecKey, "modelserving.volcano.sh/surge",
}

// ValidateHashReconcile rechecks constraints after writes through /scale, which
// bypass the ModelServing webhook. It never gates existing Hash objects on the
// setting that controls creation.
func ValidateHashReconcile(ms *workload.ModelServing) utils.HashValidation {
	result := utils.HashValidation{RoleRollErrs: make(map[string]error)}
	if ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash {
		return utils.HashValidation{Fatal: fmt.Errorf("spec.replicaIdentity must be Hash")}
	}
	errs := validateReplicaIdentity(ms)
	errs = append(errs, validatorReplicas(ms)...)
	errs = append(errs, validateWorkerReplicas(ms)...)
	errs = append(errs, validateRoleNames(ms)...)
	roleMode := effectiveRolloutType(ms) == workload.RoleRollingUpdate
	if strategy := ms.Spec.RolloutStrategy; strategy != nil && strategy.RollingUpdateConfiguration != nil {
		errs = append(errs, checkRolloutBudget(*strategy.RollingUpdateConfiguration, replicasOrDefault(ms.Spec.Replicas),
			!roleMode, field.NewPath("spec", "rolloutStrategy", "rollingUpdateConfiguration"), &result, "")...)
	}
	for i, role := range ms.Spec.Template.Roles {
		errs = append(errs, checkRolloutBudget(role.RollingUpdateConfiguration, replicasOrDefault(role.Replicas),
			roleMode, field.NewPath("spec", "template", "roles").Index(i), &result, role.Name)...)
	}
	errs = append(errs, validateGangPolicy(ms)...)
	// Budgets of the other protection level are ignored at runtime. Rejecting
	// them is an admission rule for changed strategies, not a reason to stop
	// reconciling an admitted object.
	errs = append(errs, validateEvictionStrategyWithBounds(ms, ms, false)...)
	errs = append(errs, validateRecoveryPolicyAndRolloutStrategy(ms)...)
	errs = append(errs, validateRoleCoordination(ms)...)
	errs = append(errs, validateCoordinatedPartitions(nil, ms)...)
	result.Fatal = errs.ToAggregate()
	return result
}

func validateReplicaIdentity(ms *workload.ModelServing) field.ErrorList {
	path := field.NewPath("spec", "replicaIdentity")
	switch ms.Spec.ReplicaIdentity.Effective() {
	case workload.ReplicaIdentityIndex:
		return nil
	case workload.ReplicaIdentityHash:
	default:
		return field.ErrorList{field.NotSupported(path, ms.Spec.ReplicaIdentity, []string{"Index", "Hash"})}
	}

	var errs field.ErrorList
	if owner := metav1.GetControllerOfNoCopy(ms); owner != nil &&
		((owner.APIVersion == lwsv1.GroupVersion.String() && owner.Kind == "LeaderWorkerSet") ||
			(owner.APIVersion == workload.GroupVersion.String() && owner.Kind == workload.ModelKind.Kind)) {
		errs = append(errs, field.Forbidden(path, owner.Kind+" requires Index identity"))
	}

	for i, plugin := range ms.Spec.Plugins {
		p := field.NewPath("spec", "plugins").Index(i)
		switch plugin.Name {
		case plugins.LWSLabelsPluginName:
			errs = append(errs, field.Forbidden(p.Child("name"), "lws-standard-labels requires Index identity"))
		case plugins.DemoPluginName:
			var config plugins.DemoConfig
			if err := plugins.DecodeJSON(plugin.Config, &config); err != nil {
				errs = append(errs, field.Invalid(p.Child("config"), plugin.Name, err.Error()))
				continue
			}
			errs = append(errs, reservedHashKeys(config.Annotations, hashManagedAnnotations, p.Child("config", "annotations"))...)
		}
	}
	for i := range ms.Spec.Template.Roles {
		role := &ms.Spec.Template.Roles[i]
		p := field.NewPath("spec", "template", "roles").Index(i)
		errs = append(errs, validateHashTemplate(&role.EntryTemplate, p.Child("entryTemplate", "metadata"))...)
		errs = append(errs, validateHashTemplate(role.WorkerTemplate, p.Child("workerTemplate", "metadata"))...)
	}
	return errs
}

// validateIndexTemplateKeys rejects the keys that authorize Hash work in an
// Index template. Template metadata is applied on top of the controller's
// labels and the manager's own writes are exempt from metadata admission, so
// an Index Pod could otherwise pose as the /scale representative or carry a
// deletion marker of a Hash workload in the same namespace. Pod rendering drops
// these keys as well, so an object admitted before they were reserved keeps
// accepting updates as long as its use of them is unchanged. oldMS is nil on CREATE.
func validateIndexTemplateKeys(oldMS, ms *workload.ModelServing) field.ErrorList {
	var errs field.ErrorList
	check := func(old, template *workload.PodTemplateSpec, path *field.Path) {
		if template == nil || template.Metadata == nil {
			return
		}
		var oldLabels, oldAnnotations map[string]string
		if old != nil && old.Metadata != nil {
			oldLabels, oldAnnotations = old.Metadata.Labels, old.Metadata.Annotations
		}
		errs = append(errs, changedReservedKey(oldLabels, template.Metadata.Labels, workload.ScaleRepresentativeLabelKey, path.Child("labels"))...)
		errs = append(errs, changedReservedKey(oldAnnotations, template.Metadata.Annotations, workload.HashDeletionAnnotationKey, path.Child("annotations"))...)
	}
	oldRoles := map[string]*workload.Role{}
	if oldMS != nil {
		for i := range oldMS.Spec.Template.Roles {
			oldRoles[oldMS.Spec.Template.Roles[i].Name] = &oldMS.Spec.Template.Roles[i]
		}
	}
	for i := range ms.Spec.Template.Roles {
		role := &ms.Spec.Template.Roles[i]
		p := field.NewPath("spec", "template", "roles").Index(i)
		var oldEntry, oldWorker *workload.PodTemplateSpec
		if old := oldRoles[role.Name]; old != nil {
			oldEntry, oldWorker = &old.EntryTemplate, old.WorkerTemplate
		}
		check(oldEntry, &role.EntryTemplate, p.Child("entryTemplate", "metadata"))
		check(oldWorker, role.WorkerTemplate, p.Child("workerTemplate", "metadata"))
	}
	return errs
}

// changedReservedKey rejects key unless the old object already carried it with the same value.
func changedReservedKey(old, current map[string]string, key string, path *field.Path) field.ErrorList {
	value, exists := current[key]
	if !exists {
		return nil
	}
	if previous, existed := old[key]; existed && previous == value {
		return nil
	}
	return field.ErrorList{field.Forbidden(path.Key(key), "reserved for controller-managed workload metadata")}
}

func validateHashTemplate(template *workload.PodTemplateSpec, path *field.Path) field.ErrorList {
	if template == nil || template.Metadata == nil {
		return nil
	}
	errs := reservedHashKeys(template.Metadata.Labels, hashManagedLabels, path.Child("labels"))
	return append(errs, reservedHashKeys(template.Metadata.Annotations, hashManagedAnnotations, path.Child("annotations"))...)
}

func reservedHashKeys(values map[string]string, keys []string, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	for _, key := range keys {
		if _, exists := values[key]; exists {
			errs = append(errs, field.Forbidden(path.Key(key), "reserved for controller-managed workload metadata"))
		}
	}
	return errs
}

// Only roots wait for their dependency closure on a cold start. Intermediate
// Roles start alongside their dependencies. The PG total is derived from
// these per-Role minima including workers, with unspecified minima staged.
func validateHashGangColdStart(ms *workload.ModelServing) field.ErrorList {
	coord, gang := roleCoordination(ms), ms.Spec.Template.GangPolicy
	if ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash || coord == nil || gang == nil || utils.EffectiveSchedulerName(ms.Spec.SchedulerName) != "volcano" {
		return nil
	}
	called := make(map[string]bool)
	for _, edge := range coord.Dependencies {
		for _, dependency := range edge.DependsOn {
			called[dependency] = true
		}
	}
	var errs field.ErrorList
	for _, edge := range coord.Dependencies {
		if len(edge.DependsOn) > 0 && !called[edge.Role] && gang.MinRoleReplicas[edge.Role] > 0 {
			path := field.NewPath("spec", "template", "gangPolicy", "minRoleReplicas").Key(edge.Role)
			errs = append(errs, field.Invalid(path, gang.MinRoleReplicas[edge.Role], "explicit gangPolicy deadlocks cold start under roleCoordination"))
		}
	}
	return errs
}
