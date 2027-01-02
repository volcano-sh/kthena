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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelServerSpec defines the desired state of ModelServer.
type ModelServerSpec struct {
	// The real model that the modelServers are running.
	// If the `model` in LLM inference request is different from this field, it should be overwritten by this field.
	// Otherwise, the `model` in LLM inference request will not be mutated.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Model *string `json:"model,omitempty"`
	// The inference engine used to serve the model.
	// +kubebuilder:validation:Required
	InferenceEngine InferenceEngine `json:"inferenceEngine"`
	// WorkloadSelector is used to match the model serving instances.
	// Currently, they must be pods within the same namespace as modelServer object.
	// `workloadSelector.matchLabels` and `endpoints` are mutually exclusive ways of
	// declaring the serving instances, so exactly one of them must be used.
	// `workloadSelector.pdGroup` does not select instances; it only assigns them
	// prefill and decode roles, and therefore is the sole `workloadSelector` field
	// that may also be combined with `endpoints`.
	//
	// +optional
	WorkloadSelector *WorkloadSelector `json:"workloadSelector,omitempty"`

	// Endpoints is a static list of model serving instances. It is intended for
	// deployments where the serving instances are not discoverable as pods of the
	// cluster the router runs in, for example when the router reads its
	// configuration from local files instead of the Kubernetes API server.
	// `endpoints` and `workloadSelector.matchLabels` are mutually exclusive;
	// exactly one of them must be specified.
	//
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=1024
	Endpoints []Endpoint `json:"endpoints,omitempty"`

	// WorkloadPort defines the port and protocol configuration for the model server.
	// It may be omitted only when every entry in `endpoints` declares its own
	// `port`; endpoints without an explicit `port` fall back to `workloadPort.port`.
	// +optional
	WorkloadPort WorkloadPort `json:"workloadPort,omitempty"`

	// Traffic Policy for accessing the model server instance.
	// +optional
	TrafficPolicy *TrafficPolicy `json:"trafficPolicy,omitempty"`

	// KVConnector specifies the KV connector configuration for PD disaggregated routing
	// +optional
	KVConnector *KVConnectorSpec `json:"kvConnector,omitempty"`
}

// InferenceEngine defines the inference framework used by the modelServer to serve LLM requests.
//
// +kubebuilder:validation:Enum=vLLM;SGLang;TensorRTLLM
type InferenceEngine string

const (
	// https://github.com/vllm-project/vllm
	VLLM InferenceEngine = "vLLM"
	// https://github.com/sgl-project/sglang
	SGLang InferenceEngine = "SGLang"
	// https://github.com/NVIDIA/TensorRT-LLM
	// Requires trtllm-serve OpenAI server (/v1/*); metrics are JSON /metrics.
	TensorRTLLM InferenceEngine = "TensorRTLLM"
)

// WorkloadSelector is used to match the model serving instances.
// Currently, they must be pods within the same namespace as modelServer object.
type WorkloadSelector struct {
	// The base labels to match the model serving instances.
	// All serving instances must match these labels.
	// +kube:validation:Required
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
	// PDGroup is used to further match different roles of the model serving instances,
	// mainly used in case like PD disaggregation.
	PDGroup *PDGroup `json:"pdGroup,omitempty"`
}

// PDGroup is used to specify the group key of PD instances.
// Also, the labels to match the model serving instances for prefill and decode.
type PDGroup struct {
	// GroupKey is the key to distinguish different PD groups.
	// Only PD instances with the same group key and value could be paired.
	GroupKey string `json:"groupKey"`
	// The labels to match the model serving instances for prefill.
	PrefillLabels map[string]string `json:"prefillLabels"`
	// The labels to match the model serving instances for decode.
	DecodeLabels map[string]string `json:"decodeLabels"`
}

// Endpoint describes a single statically configured model serving instance.
type Endpoint struct {
	// Name uniquely identifies the endpoint within the ModelServer. Together with
	// the ModelServer name it forms the instance identity in the router, for
	// example in metrics and debug output.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`

	// Address is the IP address or DNS name of the model serving instance.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=253
	Address string `json:"address"`

	// Port is the port the model serving instance listens on. It defaults to
	// `spec.workloadPort.port` when unset.
	//
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port *int32 `json:"port,omitempty"`

	// Labels are attached to the endpoint. They do not select serving instances;
	// they are only matched against `workloadSelector.pdGroup` to assign the
	// endpoint a prefill or decode role, `pdGroup` being the sole
	// `workloadSelector` field that may be combined with `endpoints`.
	//
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// WorkloadPort defines the port and protocol configuration for the model server.
type WorkloadPort struct {
	// The port of the model server. The number must be between 1 and 65535.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// The protocol of the model server. Supported values are "http" and "https".
	// +optional
	// +kubebuilder:default="http"
	// +kubebuilder:validation:Enum=http;https
	Protocol string `json:"protocol,omitempty"`
}

type KVConnectorType string

const (
	ConnectorTypeHTTP     KVConnectorType = "http"     // Passthrough without mutating prefil/decode requests
	ConnectorTypeNIXL     KVConnectorType = "nixl"     // Indicates `NixlConnector` in vllm
	ConnectorTypeLMCache  KVConnectorType = "lmcache"  // Indicates `LmcacheConnector` in vllm
	ConnectorTypeMoonCake KVConnectorType = "mooncake" // Indicates `MoonCakeConnector` in vllm-ascend
)

// KVConnectorSpec defines KV connector configuration for PD disaggregated routing
type KVConnectorSpec struct {
	// Type specifies the connector type.
	// If you do not know which type to use, please use "http" as default.
	// +kubebuilder:validation:Enum=http;lmcache;nixl;mooncake
	// +kubebuilder:default="http"
	Type KVConnectorType `json:"type,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.sessionSticky) || self.sessionSticky == null || size(self.sessionSticky.sources) > 0", message="sessionSticky.sources must be non-empty when sessionSticky is set"
type TrafficPolicy struct {
	// Timeout bounds how long the router waits for the backend to start responding,
	// covering connection setup, sending the request and waiting for the response
	// headers. It does not bound inference response bodies, so a streamed response
	// may run longer. Connector setup exchanges may use the timeout for their
	// complete response. By default, there is no timeout.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// The retry policy for the inference request.
	// +optional
	Retry *Retry `json:"retry,omitempty"`
	// ConnectionPool configures the upstream HTTP connection pool used when
	// forwarding to this ModelServer's pods. When omitted, a shared default
	// pool is used. Each ModelServer that sets this gets its own isolated pool.
	// +optional
	ConnectionPool *ConnectionPool `json:"connectionPool,omitempty"`

	// SessionSticky pins requests with the same extracted session key to the same
	// backend Pod of this ModelServer for a TTL. Nil or omitted disables session
	// affinity for this ModelServer. It does not override ModelRoute weighted
	// selection among ModelServers.
	// +optional
	SessionSticky *SessionSticky `json:"sessionSticky,omitempty"`

	// LoadBalancer configures load-balancing behavior for this ModelServer.
	// +optional
	LoadBalancer *LoadBalancer `json:"loadBalancer,omitempty"`
}

// LoadBalancer configures the load-balancing policy of a ModelServer.
type LoadBalancer struct {
	// SchedulerProfile references a SchedulerProfile CRD by name. The
	// referenced profile carries a whole scheduler plugin combination that
	// replaces the global scheduler configuration for this ModelServer's
	// pods. When unset, the global router scheduler configuration applies.
	// The profile must be in the same namespace as this ModelServer.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SchedulerProfile *string `json:"schedulerProfile,omitempty"`
}

// ConnectionPool configures the HTTP connection pool for a ModelServer.
type ConnectionPool struct {
	// MaxIdleConnections is the total idle connections across all endpoints.
	// Defaults to 100 when omitted.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxIdleConnections *int32 `json:"maxIdleConnections,omitempty"`
	// MaxIdleConnectionsPerHost is the idle connections per pod/endpoint.
	// Defaults to 64 when omitted.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxIdleConnectionsPerHost *int32 `json:"maxIdleConnectionsPerHost,omitempty"`
	// MaxConnectionsPerHost limits dialing, active and idle connections per host.
	// 0 means unlimited. Defaults to 0 when omitted.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxConnectionsPerHost *int32 `json:"maxConnectionsPerHost,omitempty"`
	// IdleTimeout is how long an idle connection stays open before closing.
	// Defaults to 90s when omitted.
	// +optional
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`
}

// SessionAffinityMode selects how a binding participates in scheduling.
// +kubebuilder:validation:Enum=Hard;Soft
type SessionAffinityMode string

const (
	// SessionAffinityModeHard pins a still-selectable bound backend and skips scoring.
	SessionAffinityModeHard SessionAffinityMode = "Hard"
	// SessionAffinityModeSoft scores the bound backend as a weighted preference.
	SessionAffinityModeSoft SessionAffinityMode = "Soft"
)

// SessionSticky configures per-ModelServer session key extraction and binding TTL.
// The backing store (memory vs Redis) is configured in the router process, not here.
// +kubebuilder:validation:XValidation:rule="!has(self.weight) || (has(self.mode) && self.mode == 'Soft')", message="sessionSticky.weight is only valid when mode is Soft"
type SessionSticky struct {
	// SessionAffinitySeconds is binding TTL in seconds.
	// Once the session has been idle for more than the specified duration, the session becomes invalid.
	// When unset, the default is 300 (5 minutes).
	// +optional
	// +kubebuilder:validation:Minimum=1
	SessionAffinitySeconds *int32 `json:"sessionAffinitySeconds,omitempty"`
	// Sources are evaluated in order; the first non-empty extracted value is the session key.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Sources []SessionKeySource `json:"sources,omitempty"`
	// Mode is Hard or Soft. Omitted or Hard keeps the current pin-and-skip-score
	// behavior. Soft keeps scoring and adds a weighted affinity bonus to the
	// bound backend.
	// +optional
	Mode SessionAffinityMode `json:"mode,omitempty"`
	// Weight is the Soft affinity score multiplier. The bound backend receives
	// 100 * weight extra score. Valid only when mode is Soft. When unset, Soft
	// uses 2.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Weight *int32 `json:"weight,omitempty"`
}

// SessionKeySourceType identifies how a session key fragment is read.
// +kubebuilder:validation:Enum=Header;Query;Cookie;JWTClaim
type SessionKeySourceType string

const (
	SessionKeySourceHeader   SessionKeySourceType = "Header"
	SessionKeySourceQuery    SessionKeySourceType = "Query"
	SessionKeySourceCookie   SessionKeySourceType = "Cookie"
	SessionKeySourceJWTClaim SessionKeySourceType = "JWTClaim"
)

// SessionKeySource defines one session key extraction rule.
type SessionKeySource struct {
	// +kubebuilder:validation:Required
	Type SessionKeySourceType `json:"type"`
	// Name is the header name, query key, cookie name, or JWT claim name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

type Retry struct {
	// The maximum number of times an individual inference request to a model server should be retried.
	// If the maximum number of retries has been done without a successgful response, the request will be considered failed.
	// +optional
	Attempts int32 `json:"attempts"`
	// RetryInterval is the interval between retries.
	// +kubebuilder:default="100ms"
	RetryInterval *metav1.Duration `json:"retryInterval,omitempty"`
}

// SchedulerProfileResolvedConditionType is the condition type reporting the
// resolution state of a ModelServer's referenced SchedulerProfile.
const SchedulerProfileResolvedConditionType = "SchedulerProfileResolved"

// Reasons for the SchedulerProfileResolved condition.
const (
	SchedulerProfileResolvedReasonResolved         = "Resolved"
	SchedulerProfileResolvedReasonNotFound         = "ProfileNotFound"
	SchedulerProfileResolvedReasonResolutionFailed = "ProfileResolutionFailed"
)

// ModelServerStatus defines the observed state of ModelServer.
type ModelServerStatus struct {
	// Conditions reports the resolution state of the referenced
	// SchedulerProfile.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +genclient
// +kubebuilder:printcolumn:name="Engine",type="string",JSONPath=".spec.inferenceEngine",description="Inference engine used to serve the model"
// +kubebuilder:printcolumn:name="Port",type="integer",JSONPath=".spec.workloadPort.port",description="Model server port"
// +kubebuilder:printcolumn:name="Protocol",type="string",JSONPath=".spec.workloadPort.protocol",description="Model server protocol"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
//
// ModelServer is the Schema for the modelservers API.
type ModelServer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelServerSpec   `json:"spec,omitempty"`
	Status ModelServerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ModelServerList contains a list of ModelServer.
type ModelServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelServer `json:"items"`
}
