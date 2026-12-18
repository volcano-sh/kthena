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

package v1alpha1

const (
	// ModelServingNameLabelKey is the pod label key for the model serving name.
	ModelServingNameLabelKey = "modelserving.volcano.sh/name"
	// GroupNameLabelKey is the pod label key for the group name.
	GroupNameLabelKey = "modelserving.volcano.sh/group-name"
	// RoleLabelKey is the pod label key for the role.
	RoleLabelKey = "modelserving.volcano.sh/role"
	// RoleIDKey is the pod label key for the role instance name.
	RoleIDKey = "modelserving.volcano.sh/role-id"
	// GroupInstanceIDLabelKey carries the full identity of a Hash ServingGroup.
	GroupInstanceIDLabelKey = "modelserving.volcano.sh/group-instance-id"
	// RoleInstanceIDLabelKey carries the full identity of a Hash Role instance.
	RoleInstanceIDLabelKey = "modelserving.volcano.sh/role-instance-id"
	// RankLabelKey identifies a member within a Hash Role instance, with entry at rank zero.
	RankLabelKey = "modelserving.volcano.sh/rank"
	// ScaleRepresentativeLabelKey marks the entry selected for a Hash ServingGroup by MS UID.
	ScaleRepresentativeLabelKey = "modelserving.volcano.sh/scale-owner"
	// HashDeletionAnnotationKey binds a pending deletion to the original Hash Pod.
	HashDeletionAnnotationKey = "modelserving.volcano.sh/deletion-target"
	// EntryLabelKey is the entry pod label key.
	EntryLabelKey = "modelserving.volcano.sh/entry"

	// RevisionLabelKey is the revision label for the model serving.
	RevisionLabelKey = "modelserving.volcano.sh/revision"
	// RoleTemplateHashLabelKey is the revision label for the role, used for RoleRollingUpdate strategy.
	RoleTemplateHashLabelKey = "modelserving.volcano.sh/role-template-hash"

	// InPlaceUpdateStateAnnotationKey is the pod annotation that records in-place update state.
	InPlaceUpdateStateAnnotationKey = "modelserving.volcano.sh/inplace-update-state"

	// RoleReadyConditionType is the Pod readiness gate condition managed on entry Pods
	// when a Role has worker Pods (workerReplicas > 0). It transitions to True only after
	// all required worker Pods in the same Role instance are running and ready.
	RoleReadyConditionType = "modelserving.volcano.sh/role-ready"

	// DrainTimeoutAnnotationKey is the ModelServing annotation that enables lossless drain.
	// The value is a duration (e.g. "300s") bounding how long a terminating Pod waits for
	// its in-flight requests to finish. Missing, "0" or invalid values keep the default
	// immediate-delete behavior.
	DrainTimeoutAnnotationKey = "modelserving.volcano.sh/drain-timeout"
	// DrainKVBufferAnnotationKey is the role entryTemplate annotation that holds the Pod
	// for up to the configured time after in-flight drains (inside the shared preStop
	// budget) so paired decodes can pull the last KV (PD prefill Pods).
	DrainKVBufferAnnotationKey = "modelserving.volcano.sh/drain-kv-buffer"
)
