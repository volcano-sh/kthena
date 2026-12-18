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
	workload.ModelServingNameLabelKey, workload.GroupNameLabelKey, workload.GroupInstanceIDLabelKey,
	workload.RoleLabelKey, workload.RoleIDKey, workload.RoleInstanceIDLabelKey, workload.RankLabelKey,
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
func ValidateHashReconcile(ms *workload.ModelServing) error {
	if ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash {
		return fmt.Errorf("spec.replicaIdentity must be Hash")
	}
	errs := validateReplicaIdentity(ms)
	errs = append(errs, validatorReplicas(ms)...)
	errs = append(errs, validateWorkerReplicas(ms)...)
	errs = append(errs, validateRollingUpdateConfiguration(ms)...)
	errs = append(errs, validateMaxUnavailableForRoles(ms)...)
	errs = append(errs, validateGangPolicy(ms)...)
	errs = append(errs, validateEvictionStrategy(ms)...)
	errs = append(errs, validateRecoveryPolicyAndRolloutStrategy(ms)...)
	errs = append(errs, validateRoleCoordination(ms)...)
	errs = append(errs, validateCoordinatedPartitions(nil, ms)...)
	return errs.ToAggregate()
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
