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

import (
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// Environment injected to the worker pods.
	EntryAddressEnv = "ENTRY_ADDRESS"
	// WorkerIndexEnv is the environment variable for the worker index.
	// The entry pod always has a worker index of 0, while the other worker pods has a unique index from 1 to GroupSize-1.
	WorkerIndexEnv = "WORKER_INDEX"
	// GroupSizeEnv is the environment variable for the group size.
	GroupSizeEnv = "GROUP_SIZE"
)

// ModelServingSpec defines the specification of the ModelServing resource.
type ModelServingSpec struct {
	// Number of ServingGroups. That is the number of instances that run serving tasks
	// Default to 1.
	//
	// +optional
	// +kubebuilder:default=1
	Replicas *int32 `json:"replicas,omitempty"`

	// SchedulerName defines the name of the scheduler used by ModelServing
	//
	// +optional
	// +kubebuilder:default=volcano
	SchedulerName string `json:"schedulerName,omitempty"`

	// Plugins defines optional plugins that customize serving pods or manage
	// auxiliary resources through controller lifecycle hooks.
	// +optional
	Plugins []PluginSpec `json:"plugins,omitempty"`

	// Runtime enables the kvcache-aware runtime sidecar on serving pods.
	// +optional
	Runtime *RuntimeSpec `json:"runtime,omitempty"`

	// BootstrapAccelerateStrategy creates role replicas in source-aware batches
	// for peer-to-peer model weight loading. If unset, creation is unchanged.
	// +optional
	BootstrapAccelerateStrategy *BootstrapAccelerateStrategy `json:"bootstrapAccelerateStrategy,omitempty"`

	// Template defines the template for ServingGroup
	Template ServingGroup `json:"template"`

	// RolloutStrategy defines the strategy that will be applied to update replicas
	// +optional
	RolloutStrategy *RolloutStrategy `json:"rolloutStrategy,omitempty"`

	// RecoveryPolicy defines the recovery policy for the failed Pod to be rebuilt
	// +kubebuilder:default=RoleRecreate
	// +kubebuilder:validation:Enum={ServingGroupRecreate,RoleRecreate,None}
	// +optional
	RecoveryPolicy RecoveryPolicy `json:"recoveryPolicy,omitempty"`

	// RevisionHistoryLimit is the maximum number of non-live revisions to retain.
	// Revisions still referenced by the ModelServing or its workloads do not count
	// toward this limit.
	// +optional
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=0
	RevisionHistoryLimit *int32 `json:"revisionHistoryLimit,omitempty"`
}

// RuntimeSyncMode selects how the runtime sidecar syncs KV events.
type RuntimeSyncMode string

const (
	RuntimeSyncModeRedis  RuntimeSyncMode = "redis"
	RuntimeSyncModeMemory RuntimeSyncMode = "memory"
)

// RuntimeSpec configures the runtime sidecar.
type RuntimeSpec struct {
	// Enabled turns on sidecar injection.
	Enabled bool `json:"enabled"`

	// Port is the sidecar HTTP port; must equal the router plugin's runtimePort.
	// +kubebuilder:default=9000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// SyncMode selects memory or redis KV event sync.
	// +kubebuilder:default=memory
	// +kubebuilder:validation:Enum=memory;redis
	SyncMode RuntimeSyncMode `json:"syncMode,omitempty"`

	// Image overrides the sidecar image.
	// +optional
	Image string `json:"image,omitempty"`

	// MetricsPath is the engine metrics path.
	// +kubebuilder:default=/metrics
	MetricsPath string `json:"metricsPath,omitempty"`

	// Model overrides the derived model name.
	// +optional
	Model string `json:"model,omitempty"`

	// Engine overrides the derived engine type (vllm|sglang).
	// +optional
	Engine string `json:"engine,omitempty"`

	// Resources configures the sidecar resources.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

type RecoveryPolicy string

// BootstrapAccelerateStrategyProvider identifies the weight transfer provider.
// +kubebuilder:validation:Enum={ModelExpress}
type BootstrapAccelerateStrategyProvider string

const (
	BootstrapAccelerateStrategyProviderModelExpress BootstrapAccelerateStrategyProvider = "ModelExpress"
)

// BootstrapAccelerateStrategy configures source-aware creation of role replicas.
type BootstrapAccelerateStrategy struct {
	// Provider is the weight transfer system used by the inference engines.
	// +kubebuilder:default=ModelExpress
	// +optional
	Provider BootstrapAccelerateStrategyProvider `json:"provider,omitempty"`

	// Roles limits acceleration to the listed roles and configures each of them.
	// At least one role must be specified.
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=name
	// +required
	Roles []BootstrapRole `json:"roles"`

	// ModelExpress configures environment injection for inference engines.
	// If unset, users configure the engine environment themselves.
	// +optional
	ModelExpress *ModelExpressConfig `json:"modelExpress,omitempty"`
}

// BootstrapRole configures bootstrap acceleration for one role.
type BootstrapRole struct {
	// Name is the name of a role in spec.template.roles.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// InitialSeedReplicas is the number of this role's replicas that may be
	// created while no ready source exists for it. It is a positive integer or a
	// percentage from 1% to 100% of spec.replicas * role.replicas, rounded up
	// (10% of 3 is 1). The effective budget is at least the role's gang minimum
	// in one ServingGroup. A desired count of zero creates nothing.
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:default=1
	// +optional
	InitialSeedReplicas *intstr.IntOrString `json:"initialSeedReplicas,omitempty"`
}

// ModelExpressConfig configures the ModelExpress inference-engine containers.
type ModelExpressConfig struct {
	// EngineContainers names regular inference-engine containers in entry and
	// worker Pods of in-scope roles. Sidecars and init containers are not selected.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	// +listType=set
	EngineContainers []string `json:"engineContainers"`

	// ReadyURL is the engine endpoint that ModelExpress polls before a source
	// publishes its metadata; it may differ from the Pod readiness probe.
	// It is injected as MX_ARTIFACT_READY_URL only if that variable is not already
	// set in the selected container. If empty, ModelExpress uses the engine default.
	// +kubebuilder:validation:XValidation:rule="isURL(self) && url(self).getScheme() in ['http', 'https']",message="readyURL must be an absolute http or https URL"
	// +optional
	ReadyURL string `json:"readyURL,omitempty"`
}

// PluginType represents the implementation category of a plugin.
type PluginType string

const (
	PluginTypeBuiltIn PluginType = "BuiltIn"
)

// PluginTarget specifies which pod kinds a plugin applies to.
// If empty, it defaults to All.
type PluginTarget string

const (
	PluginTargetAll    PluginTarget = "All"
	PluginTargetEntry  PluginTarget = "Entry"
	PluginTargetWorker PluginTarget = "Worker"
)

// PluginScope restricts where a plugin is applied.
// Roles is a whitelist; empty means all roles.
// Target limits to entry/worker/all pods; empty means all pods.
type PluginScope struct {
	// Roles limits the plugin to the specified role names.
	// +optional
	Roles []string `json:"roles,omitempty"`
	// Target limits the plugin to specific pod target (Entry/Worker/All).
	// kubebuilder:default=All
	// kubebuilder:validation:Enum={All,Entry,Worker}
	Target PluginTarget `json:"target,omitempty"`
}

// PluginSpec declares a plugin instance attached to a ModelServing.
type PluginSpec struct {
	// Name uniquely identifies the plugin instance within the ModelServing.
	Name string `json:"name"`
	// Type indicates plugin category. For now, only BuiltIn is supported.
	// +kubebuilder:default=BuiltIn
	// +kubebuilder:validation:Enum={BuiltIn}
	Type PluginType `json:"type"`
	// Config is an opaque JSON blob interpreted by the plugin implementation.
	// +optional
	Config *apiextensionsv1.JSON `json:"config,omitempty"`
	// Scope optionally narrows where this plugin runs.
	// By default, it runs on all pods.
	// +optional
	Scope *PluginScope `json:"scope,omitempty"`
}

const (
	// ServingGroupRecreate will recreate all the pods in the ServingGroup if
	// 1. Any individual pod in the group is recreated; 2. Any containers/init-containers
	// in a pod is restarted. This is to ensure all pods/containers in the group will be
	// started in the same time.
	ServingGroupRecreate RecoveryPolicy = "ServingGroupRecreate"

	// RoleRecreate will recreate all pods in one Role if
	// 1. Any individual pod in the group is recreated; 2. Any containers/init-containers
	// in a pod is restarted.
	RoleRecreate RecoveryPolicy = "RoleRecreate"

	// NoneRestartPolicy never deletes a failed or restarted Pod; the kubelet handles it
	// according to the Pod's restartPolicy. A Pod deleted by others is recreated on its own.
	NoneRestartPolicy RecoveryPolicy = "None"
)

// RolloutStrategy defines the strategy that the ModelServing controller
// will use to perform replica updates.
type RolloutStrategy struct {
	// Type selects the granularity of rolling updates. Supported values are
	// ServingGroupRollingUpdate and RoleRollingUpdate. It defaults to
	// ServingGroupRollingUpdate.
	//
	// ServingGroupRollingUpdate uses rolloutStrategy.rollingUpdateConfiguration;
	// rolling update settings on individual Roles do not take effect.
	// RoleRollingUpdate uses the rolling update configuration on each Role;
	// rolloutStrategy.rollingUpdateConfiguration is allowed but ignored.
	// Kthena performs RoleRollingUpdate across all ServingGroups at the same time.
	// Therefore, we recommend using it only in scenarios with a single ServingGroup.
	//
	// +kubebuilder:default=ServingGroupRollingUpdate
	// +kubebuilder:validation:Enum={ServingGroupRollingUpdate,RoleRollingUpdate}
	Type RolloutStrategyType `json:"type"`

	// UpdateMethod selects how outdated ServingGroups or Roles are moved to the desired revision.
	// Supported values are Recreate (default) and InPlace.
	//
	// InPlace patches container images on existing Pods when only regular-container images change.
	// Otherwise the ServingGroup, or the Role instance under RoleRollingUpdate, is recreated, and an InPlaceUpdateFallback event reports why.
	//
	// +kubebuilder:default=Recreate
	// +kubebuilder:validation:Enum={Recreate,InPlace}
	// +optional
	UpdateMethod UpdateMethod `json:"updateMethod,omitempty"`

	// ProgressDeadlineSeconds is the maximum time for a ServingGroup or Role instance updated in place to become ready on the target image.
	// After it passes, unfinished Pods are handled according to RecoveryPolicy.
	// It only applies to in-place updates, and defaults to 1800 seconds.
	// +kubebuilder:validation:Minimum=60
	// +optional
	ProgressDeadlineSeconds *int32 `json:"progressDeadlineSeconds,omitempty"`

	// RollingUpdateConfiguration configures ServingGroupRollingUpdate.
	// When type is RoleRollingUpdate, these settings are ignored; configure
	// maxUnavailable, maxSurge, and partition on each Role instead.
	// +optional
	RollingUpdateConfiguration *RollingUpdateConfiguration `json:"rollingUpdateConfiguration,omitempty"`

	// RoleCoordination defines the cross-Role coordination parameters to be used
	// when type is RoleRollingUpdate.
	// +optional
	RoleCoordination *RoleCoordination `json:"roleCoordination,omitempty"`

	// EvictionStrategy defines the protection policy during node eviction.
	// +optional
	EvictionStrategy *EvictionStrategySpec `json:"evictionStrategy,omitempty"`
}

// ProtectionLevelType defines the level of protection during eviction.
type ProtectionLevelType string

const (
	// ProtectionLevelServingGroup guarantees that the number of ready ServingGroups is not below the threshold.
	ProtectionLevelServingGroup ProtectionLevelType = "ServingGroup"
	// ProtectionLevelRole guarantees that the number of ready instances for each role is not below the threshold.
	ProtectionLevelRole ProtectionLevelType = "Role"
)

// EvictionStrategySpec defines the protection policy during node eviction.
type EvictionStrategySpec struct {
	// ProtectionLevel defines the protection level: ServingGroup or Role.
	// - ServingGroup: guarantees that the number of ready ServingGroups is not below the threshold.
	// - Role: guarantees that the number of ready instances for each role is not below the threshold.
	//
	// +kubebuilder:default=ServingGroup
	// +kubebuilder:validation:Enum={ServingGroup,Role}
	ProtectionLevel ProtectionLevelType `json:"protectionLevel"`

	// MinAvailable defines the minimum number of available ServingGroup instances.
	// It is used only when protectionLevel is ServingGroup.
	// It is mutually exclusive with MaxUnavailable.
	// It can be an absolute number (ex: 3) or a percentage of total instances (ex: 80%).
	// Percentages are rounded up.
	MinAvailable *intstr.IntOrString `json:"minAvailable,omitempty"`

	// MaxUnavailable defines the maximum number of unavailable ServingGroup instances.
	// It is used only when protectionLevel is ServingGroup.
	// It is mutually exclusive with MinAvailable.
	// It can be an absolute number (ex: 1) or a percentage of total instances (ex: 20%).
	// Percentages are rounded up.
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// RoleMinAvailable defines role-specific minimum available role instances.
	// It is used only when protectionLevel is Role. Map keys must match names in spec.template.roles.
	// If a role is absent from this map, it is not protected by the eviction budget.
	// Values can be absolute numbers (ex: 3) or percentages of total role instances (ex: 80%).
	// Percentages are rounded up.
	// +optional
	RoleMinAvailable map[string]intstr.IntOrString `json:"roleMinAvailable,omitempty"`

	// RoleMaxUnavailable defines role-specific maximum unavailable role instances.
	// It is used only when protectionLevel is Role. Map keys must match names in spec.template.roles.
	// If a role is absent from this map, it is not protected by the eviction budget.
	// It is mutually exclusive with RoleMinAvailable.
	// Values can be absolute numbers (ex: 1) or percentages of total role instances (ex: 20%).
	// Percentages are rounded up.
	// +optional
	RoleMaxUnavailable map[string]intstr.IntOrString `json:"roleMaxUnavailable,omitempty"`
}

// RolloutStrategyType defines the strategy to use to update replicas.
// Note that if recoveryPolicy is ServingGroupRecreate and the rollout strategy
// is RoleRollingUpdate, deleting an outdated Role causes its entire ServingGroup
// to be recreated.
type RolloutStrategyType string

const (
	// `ServingGroupRollingUpdate` indicates that ServingGroup replicas will be updated one by one.
	ServingGroupRollingUpdate RolloutStrategyType = "ServingGroupRollingUpdate"

	// `RoleRollingUpdate` indicates that Role replicas will be updated one by one.
	RoleRollingUpdate RolloutStrategyType = "RoleRollingUpdate"
)

// UpdateMethod defines how outdated Pods are moved to the desired revision.
type UpdateMethod string

const (
	// RecreateUpdateMethod deletes outdated Pods and creates new ones.
	RecreateUpdateMethod UpdateMethod = "Recreate"

	// InPlaceUpdateMethod patches container images on existing Pods when possible, and recreates them otherwise.
	InPlaceUpdateMethod UpdateMethod = "InPlace"
)

// RollingUpdateConfiguration defines availability and partition settings for
// the rollout granularity where it is configured.
type RollingUpdateConfiguration struct {
	// MaxUnavailable is the maximum number of resources that may be
	// unavailable during an update. It can be an absolute number (for example,
	// 5) or a percentage (for example, 10%). A percentage is calculated from
	// ModelServing replicas for ServingGroupRollingUpdate and from the
	// corresponding Role's replicas for RoleRollingUpdate, then rounded down.
	// It may resolve to 0 only when MaxSurge resolves above 0, including when all
	// replicas are partition-protected. It cannot exceed replicas. Limits that
	// depend on replicas are not checked when replicas is 0. Defaults to 1.
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:default=1
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// MaxSurge is the maximum number of resources that may be created above
	// the desired replica count during an update. It can be an absolute number
	// (for example, 1) or a percentage (for example, 25%). A percentage is
	// calculated from ModelServing replicas for ServingGroupRollingUpdate and
	// from the corresponding Role's replicas for RoleRollingUpdate, then rounded
	// up. Percentages above 100% are allowed, but replicas plus the resolved
	// MaxSurge cannot exceed 2147483647. It defaults to 0.
	// +kubebuilder:validation:XIntOrString
	// +optional
	MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`

	// Partition protects replicas whose absolute ordinal is in [0, Partition)
	// from template updates, including when the existing ordinal set is sparse.
	// It does not change the selection priority of explicit replica-count decreases.
	// Value can be an absolute number (ex: 5) or a percentage of total replicas (ex: 10%).
	// Absolute number is calculated from percentage by rounding up.
	// The default value is 0.
	// +kubebuilder:validation:XIntOrString
	// +optional
	Partition *intstr.IntOrString `json:"partition,omitempty"`
}

// RoleCoordination enables proportional rolling updates across selected Roles
// in each ServingGroup. Its presence and policy are immutable after creation.
type RoleCoordination struct {
	// Roles selects the Roles participating in coordinated rolling update. An
	// empty list selects every Role in spec.template.roles.
	// +optional
	// +listType=set
	Roles []string `json:"roles,omitempty"`

	// MaxSkew is the maximum percentage-point difference allowed between the
	// target-version Ready ratios of participating Roles, using their entire formal
	// replica count, including partition-protected capacity. Only percentage values,
	// for example "10%", are accepted.
	// +kubebuilder:validation:XIntOrString
	MaxSkew *intstr.IntOrString `json:"maxSkew"`

	// Dependencies defines rollout startup dependencies. A graph root waits for
	// target-version Ready capacity throughout its dependency closure before its
	// first target start. Internal Roles may start together; old dependency
	// capacity is retained while old callers remain.
	// +optional
	// +listType=map
	// +listMapKey=role
	Dependencies []RoleRolloutDependency `json:"dependencies,omitempty"`
}

type RoleRolloutDependency struct {
	// Role is the dependent Role.
	Role string `json:"role"`

	// DependsOn lists the downstream Roles required by Role.
	// +listType=set
	DependsOn []string `json:"dependsOn"`
}

type ModelServingConditionType string

// There is a condition type of a modelServing
const (
	// ModelServingSetAvailable means the modelServing is available,
	// at least the minimum available groups are up and running.
	ModelServingAvailable ModelServingConditionType = "Available"

	// The ModelServing enters the ModelServingSetProgressing state whenever there are ongoing changes,
	// such as the creation of new groups or the scaling of pods within a group.
	// A group remains in the progressing state until all its pods become ready.
	// As long as at least one group is progressing, the entire ModelServing Set is also considered progressing.
	ModelServingProgressing ModelServingConditionType = "Progressing"

	// ModelServingSetUpdateInProgress indicates that modelServing is performing a rolling update.
	// When the entry or worker template is updated, modelServing controller enters the upgrade process and
	// UpdateInProgress is set to true.
	ModelServingUpdateInProgress ModelServingConditionType = "UpdateInProgress"

	// ModelServingCoordinatedRoleRolloutBlocked indicates that a coordinated
	// Role rolling update is waiting for a dependency, proportional progress,
	// old-version retention, or admitted target-version readiness.
	ModelServingCoordinatedRoleRolloutBlocked ModelServingConditionType = "CoordinatedRoleRolloutBlocked"
)

// ModelServingStatus defines the observed state of ModelServing
type ModelServingStatus struct {
	// observedGeneration is the most recent generation observed for ModelServing. It corresponds to the
	// ModelServing's generation, which is updated on mutation by the API Server.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Replicas track the total number of ServingGroup that have been created (updated or not, ready or not)
	Replicas int32 `json:"replicas,omitempty"`

	// CurrentReplicas is the number of ServingGroup created by the ModelServing controller from the ModelServing version
	CurrentReplicas int32 `json:"currentReplicas,omitempty"`

	// UpdatedReplicas track the number of ServingGroup that have been updated (ready or not).
	UpdatedReplicas int32 `json:"updatedReplicas,omitempty"`

	// AvailableReplicas track the number of ServingGroup that are in ready state (updated or not).
	AvailableReplicas int32 `json:"availableReplicas,omitempty"`

	// UnschedulableReplicas is the number of ServingGroups that wait for a node: the scheduler reported
	// at least one of their Pods as unschedulable. They are never counted in AvailableReplicas.
	// +optional
	UnschedulableReplicas int32 `json:"unschedulableReplicas,omitempty"`

	// UnschedulableSince is the time since which the oldest ServingGroup counted in UnschedulableReplicas
	// has been unschedulable. It is recomputed on every sync and is unset when UnschedulableReplicas is 0.
	// +optional
	UnschedulableSince *metav1.Time `json:"unschedulableSince,omitempty"`

	// CurrentRevision, if not empty, indicates the ControllerRevision version preserved by
	// ServingGroups that have not been updated.
	// +optional
	CurrentRevision string `json:"currentRevision,omitempty"`

	// UpdateRevision, if not empty, indicates the ControllerRevision version targeted by
	// the current ModelServing spec.
	// +optional
	UpdateRevision string `json:"updateRevision,omitempty"`

	// CollisionCount tracks hash collisions for ControllerRevision names.
	// +optional
	CollisionCount *int32 `json:"collisionCount,omitempty"`

	// Conditions track the condition of the ModelServing.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LabelSelector is a label query over pods that should match the replica count.
	LabelSelector string `json:"labelSelector,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.labelSelector
// +kubebuilder:storageversion
// +genclient
// +kubebuilder:printcolumn:name="Replicas",type="integer",JSONPath=".status.replicas",description="Total number of serving groups"
// +kubebuilder:printcolumn:name="Available",type="integer",JSONPath=".status.availableReplicas",description="Number of serving groups that are ready"
// +kubebuilder:printcolumn:name="Updated",type="integer",JSONPath=".status.updatedReplicas",description="Number of serving groups updated to the latest revision"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ModelServing is the Schema for the LLM Serving API
type ModelServing struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ModelServingSpec   `json:"spec,omitempty"`
	Status            ModelServingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ModelServingList contains a list of ModelServing
type ModelServingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelServing `json:"items"`
}
