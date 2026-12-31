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

package datastore

import (
	"context"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	inferencev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

var (
	metricsName = []string{
		utils.KVCacheUsage,
		utils.RequestWaitingNum,
		utils.RequestRunningNum,
		utils.TPOT,
		utils.TTFT,
	}

	histogramMetricsName = []string{
		utils.TPOT,
		utils.TTFT,
	}

	// Package-level read-only dispatch tables. Functions take podinfo as a parameter
	// instead of capturing it, so the tables are built once and reused — no per-call
	// map allocation. Concurrent reads of a never-written map are safe. Must stay unexported.
	// The funcs write PodInfo fields and do not lock podinfo themselves; the caller
	// must already hold podinfo.mutex (see updateGaugeMetricsInfo/updateHistogramMetrics).
	gaugeUpdateFuncs = map[string]func(*PodInfo, float64){
		utils.KVCacheUsage:      func(p *PodInfo, f float64) { p.GPUCacheUsage = f },
		utils.RequestWaitingNum: func(p *PodInfo, f float64) { p.RequestWaitingNum = f },
		utils.RequestRunningNum: func(p *PodInfo, f float64) { p.RequestRunningNum = f },
		utils.TPOT: func(p *PodInfo, f float64) {
			if f == 0.0 {
				return
			}
			p.TPOT = f
		},
		utils.TTFT: func(p *PodInfo, f float64) {
			if f == 0.0 {
				return
			}
			p.TTFT = f
		},
	}

	// histogramUpdateFuncs has the same caller-holds-podinfo.mutex precondition as above.
	histogramUpdateFuncs = map[string]func(*PodInfo, *dto.Histogram){
		utils.TPOT: func(p *PodInfo, h *dto.Histogram) { p.TimePerOutputToken = h },
		utils.TTFT: func(p *PodInfo, h *dto.Histogram) { p.TimeToFirstToken = h },
	}
)

const (
	// defaultMetricsScrapeInterval is the default polling interval for pod metrics.
	defaultMetricsScrapeInterval = 1 * time.Second
	metricsScrapeIntervalEnv     = "METRICS_SCRAPE_INTERVAL"
	// maxConcurrentPodScrapes caps goroutines spawned per metrics scrape cycle.
	maxConcurrentPodScrapes = 100
)

// createTokenTracker creates a token tracker with configuration from environment variables
func createTokenTracker() TokenTracker {
	var opts []TokenTrackerOption

	// Parse window size from environment
	if windowSizeStr := os.Getenv("FAIRNESS_WINDOW_SIZE"); windowSizeStr != "" {
		if windowSize, err := time.ParseDuration(windowSizeStr); err == nil {
			opts = append(opts, WithWindowSize(windowSize))
		} else {
			klog.Warningf("Invalid FAIRNESS_WINDOW_SIZE: %v, using default", err)
		}
	}

	// Parse token weights from environment
	inputWeightStr := os.Getenv("FAIRNESS_INPUT_TOKEN_WEIGHT")
	outputWeightStr := os.Getenv("FAIRNESS_OUTPUT_TOKEN_WEIGHT")

	if inputWeightStr != "" || outputWeightStr != "" {
		inputWeight := defaultInputTokenWeight
		outputWeight := defaultOutputTokenWeight

		if inputWeightStr != "" {
			if w, err := strconv.ParseFloat(inputWeightStr, 64); err == nil && isValidTokenWeight(w) {
				inputWeight = w
			} else {
				klog.Warningf("Invalid FAIRNESS_INPUT_TOKEN_WEIGHT: %q, using default", inputWeightStr)
			}
		}

		if outputWeightStr != "" {
			if w, err := strconv.ParseFloat(outputWeightStr, 64); err == nil && isValidTokenWeight(w) {
				outputWeight = w
			} else {
				klog.Warningf("Invalid FAIRNESS_OUTPUT_TOKEN_WEIGHT: %q, using default", outputWeightStr)
			}
		}

		opts = append(opts, WithTokenWeights(inputWeight, outputWeight))
	}

	return NewInMemorySlidingWindowTokenTracker(opts...)
}

// EventType represents different types of events that can trigger callbacks
type EventType string

const (
	EventAdd    EventType = "add"
	EventUpdate EventType = "update"
	EventDelete EventType = "delete"
)

// EventData contains information about the event that triggered the callback
type EventData struct {
	EventType   EventType
	Pod         types.NamespacedName
	ModelServer types.NamespacedName
	Gateway     types.NamespacedName

	ModelName  string
	ModelRoute *aiv1alpha1.ModelRoute

	SchedulerProfileKey types.NamespacedName
}

// schedulerProfileInfo stores a profile and the ModelServers that reference it.
// Keep references even when the profile is absent so a later profile add can
// build the chain for existing ModelServers.
type schedulerProfileInfo struct {
	profile      *aiv1alpha1.SchedulerProfile
	modelServers sets.Set[types.NamespacedName]
}

// CallbackFunc is the type of function that can be registered as a callback
type CallbackFunc func(data EventData)

// callbackEntry pairs a registered callback with an id, so it can be
// unregistered (Go function values are not comparable).
type callbackEntry struct {
	id uint64
	fn CallbackFunc
}

// PodRuntimeInspector fetches runtime metrics and loaded models for a pod.
type PodRuntimeInspector interface {
	GetPodMetrics(engine string, pod *corev1.Pod, port uint32, previousHistogram map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram)
	GetPodModels(engine string, pod *corev1.Pod, port uint32) ([]string, error)
}

type realPodRuntimeInspector struct{}

func (realPodRuntimeInspector) GetPodMetrics(engine string, pod *corev1.Pod, port uint32, previousHistogram map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
	return backend.GetPodMetrics(engine, pod, port, previousHistogram)
}

func (realPodRuntimeInspector) GetPodModels(engine string, pod *corev1.Pod, port uint32) ([]string, error) {
	return backend.GetPodModels(engine, pod, port)
}

type Option func(*store)

func WithPodRuntimeInspector(inspector PodRuntimeInspector) Option {
	return func(s *store) {
		if inspector != nil {
			s.podRuntimeInspector = inspector
		}
	}
}

// WithRedisOnFlightCounter configures the store to share its in-flight request
// counts with the other router replicas through Redis, and to add theirs to its
// own when scheduling.
func WithRedisOnFlightCounter(counter OnFlightCounter) Option {
	return func(s *store) {
		s.onFlightCounter = counter
	}
}

// Store is an interface for storing and retrieving data
type Store interface {
	// Add modelServer which are selected by modelServer.Spec.WorkloadSelector
	AddOrUpdateModelServer(modelServer *aiv1alpha1.ModelServer, pods sets.Set[types.NamespacedName]) error
	// Delete modelServer
	DeleteModelServer(name types.NamespacedName) error
	// Get modelServer
	GetModelServer(name types.NamespacedName) *aiv1alpha1.ModelServer
	// Add or update a SchedulerProfile and trigger SchedulerProfile callbacks.
	AddOrUpdateSchedulerProfile(profile *aiv1alpha1.SchedulerProfile)
	// Delete a SchedulerProfile and trigger SchedulerProfile callbacks.
	DeleteSchedulerProfile(name types.NamespacedName)
	// Get a SchedulerProfile, or nil when absent.
	GetSchedulerProfile(name types.NamespacedName) *aiv1alpha1.SchedulerProfile
	// GetAllSchedulerProfiles returns all SchedulerProfiles.
	GetAllSchedulerProfiles() map[types.NamespacedName]*aiv1alpha1.SchedulerProfile
	// GetModelServerCountForSchedulerProfile returns the number of ModelServers
	// that currently reference the SchedulerProfile.
	GetModelServerCountForSchedulerProfile(name types.NamespacedName) int
	// GetModelServersForSchedulerProfile returns the ModelServers that
	// currently reference the SchedulerProfile. Callers must not mutate the
	// returned slice.
	GetModelServersForSchedulerProfile(name types.NamespacedName) []types.NamespacedName
	GetPodsByModelServer(name types.NamespacedName) ([]*PodInfo, error)
	// GetSchedulablePodsByModelServer returns pods eligible for traffic routing (excludes draining).
	GetSchedulablePodsByModelServer(name types.NamespacedName) ([]*PodInfo, error)

	// Refresh Store and ModelServer when add a new pod or update a pod
	AddOrUpdatePod(pod *corev1.Pod, modelServer []*aiv1alpha1.ModelServer) error
	// AppendModelServerToPod appends new modelservers to the podInfo without replacing existing ones
	AppendModelServerToPod(pod *corev1.Pod, modelServers []*aiv1alpha1.ModelServer) error
	// Refresh Store and ModelServer when delete a pod
	DeletePod(podName types.NamespacedName) error

	// New methods for routing functionality
	// MatchModelTarget matches a ModelRoute and selects a destination by rule
	// weights. The matched rule is returned alongside the route, or nil when no
	// ModelRoute matched.
	MatchModelTarget(modelName string, request *http.Request, gatewayKey string) (ModelTarget, bool, *aiv1alpha1.ModelRoute, *aiv1alpha1.Rule, error)

	// Model routing methods
	AddOrUpdateModelRoute(mr *aiv1alpha1.ModelRoute) error
	DeleteModelRoute(namespacedName string) error
	GetModelRoute(namespacedName string) *aiv1alpha1.ModelRoute
	AddOrUpdateExternalModelProvider(provider *aiv1alpha1.ExternalModelProvider) error
	DeleteExternalModelProvider(name types.NamespacedName) error
	GetExternalModelProvider(name types.NamespacedName) *aiv1alpha1.ExternalModelProvider
	GetAllExternalModelProviders() map[types.NamespacedName]*aiv1alpha1.ExternalModelProvider
	AddOrUpdateSecret(secret *corev1.Secret) error
	DeleteSecret(name types.NamespacedName) error
	GetSecret(name types.NamespacedName) *corev1.Secret

	// PDGroup methods for efficient PD scheduling
	GetDecodePods(modelServerName types.NamespacedName) ([]*PodInfo, error)
	GetPrefillPods(modelServerName types.NamespacedName) ([]*PodInfo, error)
	GetPrefillPodsForDecodeGroup(modelServerName types.NamespacedName, decodePodName types.NamespacedName) ([]*PodInfo, error)

	// New methods for callback management
	RegisterCallback(kind string, callback CallbackFunc) (unregister func())
	// Run to update pod info periodically
	Run(context.Context)

	// HasSynced checks if the store has been initialized and synced
	HasSynced() bool

	// GetPodInfo returns the pod info for a given pod name (for testing)
	GetPodInfo(podName types.NamespacedName) *PodInfo

	// IncrPodOnFlightRequests counts one more request of this router in flight to
	// the given pod. It updates only this router's in-memory count, without
	// calling Redis; the other routers see it with the next publish. Must be
	// called just before dispatching a request to the pod.
	IncrPodOnFlightRequests(pod OnFlightPod)
	// DecrPodOnFlightRequests counts one request of this router to the given pod
	// as finished. Like IncrPodOnFlightRequests, it does not call Redis. Must be
	// called once the response is received (or the request fails).
	DecrPodOnFlightRequests(pod OnFlightPod)

	// GetTokenCount returns the token count for a user and model
	GetTokenCount(userId, modelName string) (float64, error)
	// UpdateTokenCount updates token usage for a user and model
	UpdateTokenCount(userId, modelName string, inputTokens, outputTokens float64) error
	// GetRequestCount returns the request count for a user and model in the current window
	GetRequestCount(userId, modelName string) (int, error)

	// Enqueue adds a request to the fair queue
	Enqueue(*Request) error

	// MarkSessionRequestCompleted records that a request with the given session ID
	// has completed, enabling priority boosting for follow-up requests in the same session.
	MarkSessionRequestCompleted(modelName, sessionID string)

	// GetSessionIDHeader returns the configured HTTP header name used to identify
	// conversation sessions. Returns empty string if session boost is not enabled.
	GetSessionIDHeader() string

	// GetRequestWaitingQueueStats returns per-model queue lengths
	GetRequestWaitingQueueStats() []QueueStat

	// Gateway methods (using standard Gateway API)
	AddOrUpdateGateway(gateway *gatewayv1.Gateway) error
	DeleteGateway(key string) error
	GetGateway(key string) *gatewayv1.Gateway
	GetGatewaysByNamespace(namespace string) []*gatewayv1.Gateway
	GetAllGateways() []*gatewayv1.Gateway

	// InferencePool methods (using Gateway API Inference Extension)
	AddOrUpdateInferencePool(inferencePool *inferencev1.InferencePool) error
	DeleteInferencePool(key string) error
	GetInferencePool(key string) *inferencev1.InferencePool
	GetAllInferencePools() []*inferencev1.InferencePool
	GetPodsByInferencePool(name types.NamespacedName) ([]*PodInfo, error)

	// HTTPRoute methods (using standard Gateway API)
	AddOrUpdateHTTPRoute(httpRoute *gatewayv1.HTTPRoute) error
	DeleteHTTPRoute(key string) error
	GetHTTPRoute(key string) *gatewayv1.HTTPRoute
	GetAllHTTPRoutes() []*gatewayv1.HTTPRoute
	GetHTTPRoutesByGateway(gatewayKey string) []*gatewayv1.HTTPRoute

	// GetModelNames returns all model names registered via ModelRoutes,
	// including both base model names and LoRA adapter names.
	GetModelNames() []string
	// HasModel reports whether a base model or LoRA adapter is registered.
	HasModel(name string) bool

	// Debug interface methods
	GetAllModelRoutes() map[string]*aiv1alpha1.ModelRoute
	GetAllModelServers() map[types.NamespacedName]*aiv1alpha1.ModelServer
	GetAllPods() map[types.NamespacedName]*PodInfo
}

// QueueStat holds per-model queue metrics to aid scheduling decisions
type QueueStat struct {
	Model  string
	Length int
}

type PodInfo struct {
	Pod *corev1.Pod
	// Name of AI inference engine
	engine                  string
	engineConflictSignature string
	// TODO: add metrics here
	GPUCacheUsage     float64 // GPU KV-cache usage.
	RequestWaitingNum float64 // Number of requests waiting to be processed.
	RequestRunningNum float64 // Number of requests running.
	// for calculating the average value over the time interval, need to store the results of the last query
	TimeToFirstToken   *dto.Histogram
	TimePerOutputToken *dto.Histogram
	TPOT               float64
	TTFT               float64
	// histogramSeries keeps the per-series histograms of the last query, keyed by the engine's series key.
	histogramSeries map[string]*dto.Histogram

	// onFlightRequestNum is the number of requests in flight to this pod, as
	// the store last computed it: the requests this router sent, updated with
	// zero delay (not subject to the ~1 s engine-metrics poll lag), plus, when a
	// Redis-backed OnFlightCounter is configured, the requests the other router
	// replicas sent, as last read from Redis.
	onFlightRequestNum atomic.Int64

	mutex sync.RWMutex // Protects concurrent access to Pod, engine, metrics, models and modelServer fields
	// Protected fields - use accessor methods for thread-safe access
	models      sets.Set[string]               // running models. Including base model and lora adapters.
	modelServer sets.Set[types.NamespacedName] // The modelservers this pod belongs to
}

// NewPodInfo constructs a PodInfo with the given pod and inference engine.
func NewPodInfo(pod *corev1.Pod, engine string) *PodInfo {
	return &PodInfo{
		Pod:    pod,
		engine: engine,
	}
}

// modelRouteInfo stores the mapping between a ModelRoute resource and its associated models.
// It maintains both the primary model and any LoRA adapters that are configured for this route.
type modelRouteInfo struct {
	// model is the primary model name that this route serves.
	// If empty, it means this route only serves LoRA adapters.
	model string

	// loras is a list of LoRA adapter names that this route serves.
	// These adapters can be used to modify the behavior of the primary model.
	loras []string
}

type ModelTargetKind string

const (
	ModelTargetKindModelServer           ModelTargetKind = "ModelServer"
	ModelTargetKindExternalModelProvider ModelTargetKind = "ExternalModelProvider"
)

type ModelTarget struct {
	Kind ModelTargetKind
	Name types.NamespacedName
}

type store struct {
	modelServer sync.Map // map[types.NamespacedName]*modelServer

	// schedulerProfilesMu guards profiles and their reverse ModelServer index.
	// Lock order: modelServerObj.mutex → schedulerProfilesMu, never the
	// reverse.
	schedulerProfilesMu sync.RWMutex
	schedulerProfiles   map[types.NamespacedName]*schedulerProfileInfo

	externalModelProviders sync.Map // map[types.NamespacedName]*aiv1alpha1.ExternalModelProvider
	pods                   sync.Map // map[types.NamespacedName]*PodInfo
	secrets                sync.Map // map[types.NamespacedName]*corev1.Secret

	// onFlightCounter is optional. When non-nil (Redis-backed), this router
	// publishes its in-flight request counts for the other router replicas and
	// adds theirs to its own. When nil, only this router's counts are used
	// (suitable for single-router setups).
	onFlightCounter OnFlightCounter
	// onFlightMu guards the fields below. Every write of a PodInfo's
	// onFlightRequestNum holds it, so the last write always holds the current sum.
	onFlightMu sync.Mutex
	// localOnFlight holds, per pod, the requests this router sent that have not
	// finished. Only pods with such requests have an entry. It is kept apart
	// from PodInfo, so that the count survives the pod leaving and re-entering
	// the store, for example while it is NotReady for a moment.
	localOnFlight map[OnFlightPod]int64
	// remoteOnFlight holds, per pod, the requests the other routers sent that
	// have not finished, as last read from Redis.
	remoteOnFlight map[OnFlightPod]int64
	// remoteOnFlightAt is when remoteOnFlight was last read from Redis.
	remoteOnFlightAt time.Time
	// remoteOnFlightExpiry clears remoteOnFlight onFlightTTL after the last read.
	remoteOnFlightExpiry *time.Timer

	routeMutex sync.RWMutex
	// Model routing fields
	routeInfo          map[string]*modelRouteInfo
	routes             map[string][]*aiv1alpha1.ModelRoute // key: model name, value: list of ModelRoutes
	loraRoutes         map[string][]*aiv1alpha1.ModelRoute // key: lora name, value: list of ModelRoutes
	gatewayModelRoutes map[string]sets.Set[string]         // key: gateway key (namespace/name), value: set of ModelRoute keys
	regexCache         sync.Map                            // key: regex pattern, value: *compiledPattern

	// Gateway fields (using standard Gateway API)
	gatewayMutex sync.RWMutex
	gateways     map[string]*gatewayv1.Gateway // key: namespace/name, value: *gatewayv1.Gateway

	// InferencePool fields (using Gateway API Inference Extension)
	inferencePoolMutex sync.RWMutex
	inferencePools     map[string]*inferencev1.InferencePool // key: namespace/name, value: *inferencev1.InferencePool

	// HTTPRoute fields (using standard Gateway API)
	httpRouteMutex sync.RWMutex
	httpRoutes     map[string]*gatewayv1.HTTPRoute // key: namespace/name, value: *gatewayv1.HTTPRoute
	gatewayRoutes  map[string]sets.Set[string]     // key: gateway key (namespace/name), value: set of HTTPRoute keys
	// New fields for callback management
	callbacksMu    sync.RWMutex
	callbacks      map[string][]callbackEntry
	nextCallbackID atomic.Uint64

	// initialSynced is used to indicate whether all the resources has been processed and storred into this store.
	initialSynced *atomic.Bool
	// model -> RequestPriorityQueue
	requestWaitingQueue   sync.Map
	tokenTracker          TokenTracker
	podRuntimeInspector   PodRuntimeInspector
	rootCtx               context.Context // Lifecycle context for queue goroutines, set by Run()
	fairnessQueueConfig   FairnessQueueConfig
	metricsScrapeInterval time.Duration
}

func New(opts ...Option) Store {
	s := &store{
		modelServer:         sync.Map{},
		schedulerProfiles:   make(map[types.NamespacedName]*schedulerProfileInfo),
		pods:                sync.Map{},
		routeInfo:           make(map[string]*modelRouteInfo),
		routes:              make(map[string][]*aiv1alpha1.ModelRoute),
		loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
		gatewayModelRoutes:  make(map[string]sets.Set[string]),
		gateways:            make(map[string]*gatewayv1.Gateway),
		inferencePools:      make(map[string]*inferencev1.InferencePool),
		httpRoutes:          make(map[string]*gatewayv1.HTTPRoute),
		gatewayRoutes:       make(map[string]sets.Set[string]),
		callbacks:           make(map[string][]callbackEntry),
		initialSynced:       &atomic.Bool{},
		requestWaitingQueue: sync.Map{},
		// Create token tracker with environment-based configuration
		tokenTracker:          createTokenTracker(),
		podRuntimeInspector:   realPodRuntimeInspector{},
		fairnessQueueConfig:   createFairnessQueueConfig(),
		metricsScrapeInterval: parseMetricsScrapeInterval(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *store) getPodRuntimeInspector() PodRuntimeInspector {
	if s.podRuntimeInspector == nil {
		return realPodRuntimeInspector{}
	}
	return s.podRuntimeInspector
}

// createFairnessQueueConfig reads the request queue configuration from
// environment variables. This includes the user-fairness strategy settings
// (FAIRNESS_*) and the independent session-boost strategy (SESSION_BOOST_*).
// Fairness scheduling and session boost are mutually exclusive: enable one or
// the other, not both.
func createFairnessQueueConfig() FairnessQueueConfig {
	cfg := DefaultFairnessQueueConfig()

	if v := os.Getenv("FAIRNESS_MAX_CONCURRENT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.MaxConcurrent = n
		} else {
			klog.Warningf("Invalid FAIRNESS_MAX_CONCURRENT: %q, using default %d", v, cfg.MaxConcurrent)
		}
	}

	if v := os.Getenv("FAIRNESS_MAX_QPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxQPS = n
		} else {
			klog.Warningf("Invalid FAIRNESS_MAX_QPS: %q, using default %d", v, cfg.MaxQPS)
		}
	}

	if v := os.Getenv("FAIRNESS_PRIORITY_REFRESH_RETRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.MaxPriorityRefreshRetries = n
		} else {
			klog.Warningf("Invalid FAIRNESS_PRIORITY_REFRESH_RETRIES: %q, using default %d", v, cfg.MaxPriorityRefreshRetries)
		}
	}

	if v := os.Getenv("FAIRNESS_REBUILD_THRESHOLD"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.RebuildThreshold = n
		} else {
			klog.Warningf("Invalid FAIRNESS_REBUILD_THRESHOLD: %q, using default %d", v, cfg.RebuildThreshold)
		}
	}

	if v := os.Getenv("FAIRNESS_PRIORITY_TOKEN_WEIGHT"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && isValidFairnessWeight(n) {
			cfg.TokenWeight = n
		} else {
			klog.Warningf("Invalid FAIRNESS_PRIORITY_TOKEN_WEIGHT: %q, using default %v", v, cfg.TokenWeight)
		}
	}

	if v := os.Getenv("FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT"); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && isValidFairnessWeight(n) {
			cfg.RequestNumWeight = n
		} else {
			klog.Warningf("Invalid FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT: %q, using default %v", v, cfg.RequestNumWeight)
		}
	}

	applySessionBoostConfigFromEnv(&cfg)

	return cfg
}

// applySessionBoostConfigFromEnv enables session-boost mode on the queue config
// when ENABLE_SESSION_BOOST=true and reads the session-boost specific options
// from the environment. Session boost is an independent scheduling strategy: it
// is mutually exclusive with user fairness. When both are enabled, fairness is
// ignored in favor of session boost and a warning is logged.
func applySessionBoostConfigFromEnv(cfg *FairnessQueueConfig) {
	v := os.Getenv("ENABLE_SESSION_BOOST")
	if v == "" {
		return
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil || !enabled {
		return
	}

	if isFairnessSchedulingEnabled() {
		klog.Warningf("ENABLE_SESSION_BOOST=true and ENABLE_FAIRNESS_SCHEDULING=true are mutually exclusive; using session boost")
	}

	cfg.SessionBoostEnabled = true

	if v := os.Getenv("SESSION_BOOST_HEADER"); v != "" {
		cfg.SessionIDHeader = v
	}

	if v := os.Getenv("SESSION_BOOST_MAX_SESSIONS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.SessionBoostMaxSessions = n
		} else {
			klog.Warningf("Invalid SESSION_BOOST_MAX_SESSIONS: %q, using default %d", v, cfg.SessionBoostMaxSessions)
		}
	}

	if v := os.Getenv("SESSION_BOOST_INFLIGHT_PER_POD"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.InflightPerPod = n
		} else {
			klog.Warningf("Invalid SESSION_BOOST_INFLIGHT_PER_POD: %q, using default %d", v, cfg.InflightPerPod)
		}
	}

	if v := os.Getenv("SESSION_BOOST_GRACE_PERIOD"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			cfg.SessionBoostGracePeriod = d
		} else {
			klog.Warningf("Invalid SESSION_BOOST_GRACE_PERIOD: %q, using default %v", v, cfg.SessionBoostGracePeriod)
		}
	}
}

// isFairnessSchedulingEnabled reports whether user-fairness scheduling is enabled
// via the ENABLE_FAIRNESS_SCHEDULING environment variable.
func isFairnessSchedulingEnabled() bool {
	if v := os.Getenv("ENABLE_FAIRNESS_SCHEDULING"); v != "" {
		if enabled, err := strconv.ParseBool(v); err == nil {
			return enabled
		}
	}
	return false
}

func isValidFairnessWeight(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}

func parseMetricsScrapeInterval() time.Duration {
	if v := os.Getenv(metricsScrapeIntervalEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		} else {
			klog.Warningf("Invalid %s: %q, using default %v", metricsScrapeIntervalEnv, v, defaultMetricsScrapeInterval)
		}
	}
	return defaultMetricsScrapeInterval
}

func (s *store) Run(ctx context.Context) {
	s.rootCtx = ctx
	if s.onFlightCounter != nil {
		go s.publishOnFlightCounts(ctx)
		go s.refreshOnFlightCounts(ctx)
	}
	go func() {
		ticker := time.NewTicker(s.metricsScrapeInterval)
		defer ticker.Stop()
		for {
			var wg sync.WaitGroup
			sem := make(chan struct{}, maxConcurrentPodScrapes)
			s.pods.Range(func(key, value any) bool {
				if p, ok := value.(*PodInfo); ok {
					select {
					case <-ctx.Done():
						return false
					case sem <- struct{}{}:
					}
					wg.Add(1)
					go func(pod *PodInfo) {
						defer wg.Done()
						defer func() { <-sem }()
						if s.updatePodMetrics(pod) {
							s.recheckSessionBoostQueues()
						}
						if s.updatePodModels(pod) {
							s.recheckSessionBoostQueues()
						}
					}(p)
				}
				return true
			})
			wg.Wait()
			s.initialSynced.Store(true)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// publishOnFlightCounts publishes this router's on-flight counts to Redis every
// onFlightPublishInterval until ctx is done. A failed publish is corrected by
// the next one.
func (s *store) publishOnFlightCounts(ctx context.Context) {
	ticker := time.NewTicker(onFlightPublishInterval)
	defer ticker.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		err := s.publishOnFlightCountsOnce(ctx)
		switch {
		case err != nil && !failing:
			failing = true
			klog.Warningf("Failed to publish on-flight counts to Redis, other routers stop counting them once they expire: %v", err)
		case err == nil && failing:
			failing = false
			klog.Infof("Publishing on-flight counts to Redis again")
		}
	}
}

func (s *store) publishOnFlightCountsOnce(ctx context.Context) error {
	s.onFlightMu.Lock()
	counts := maps.Clone(s.localOnFlight)
	s.onFlightMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, onFlightRedisTimeout)
	defer cancel()
	return s.onFlightCounter.Publish(ctx, counts)
}

// refreshOnFlightCounts reads the other routers' on-flight counts every
// onFlightPublishInterval until ctx is done, so that scheduling always has
// recent counts without waiting for Redis, even after this router was idle.
func (s *store) refreshOnFlightCounts(ctx context.Context) {
	ticker := time.NewTicker(onFlightPublishInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.refreshOnFlightCountsOnce(ctx)
	}
}

// refreshOnFlightCountsOnce reads, for the pods in the store, the on-flight
// counts that the other routers published to Redis, and sets each pod's count
// to the sum of theirs and this router's.
func (s *store) refreshOnFlightCountsOnce(ctx context.Context) {
	var pods []OnFlightPod
	s.pods.Range(func(_, v any) bool {
		if podInfo, ok := v.(*PodInfo); ok {
			pods = append(pods, OnFlightPodOf(podInfo.GetPod()))
		}
		return true
	})
	ctx, cancel := context.WithTimeout(ctx, onFlightRedisTimeout)
	defer cancel()
	remote, err := s.onFlightCounter.FetchOthers(ctx, pods)

	s.onFlightMu.Lock()
	defer s.onFlightMu.Unlock()
	if err != nil {
		klog.V(4).Infof("Failed to read the other routers' on-flight counts from Redis: %v", err)
		return
	}
	s.remoteOnFlightAt = time.Now()
	s.remoteOnFlight = remote
	s.setPodOnFlightCountsLocked()
	if s.remoteOnFlightExpiry == nil {
		s.remoteOnFlightExpiry = time.AfterFunc(onFlightTTL, s.expireRemoteOnFlight)
	} else {
		s.remoteOnFlightExpiry.Reset(onFlightTTL)
	}
}

// expireRemoteOnFlight drops the other routers' counts once older than onFlightTTL.
func (s *store) expireRemoteOnFlight() {
	s.onFlightMu.Lock()
	defer s.onFlightMu.Unlock()
	// A read may have succeeded while this waited for the lock.
	if time.Since(s.remoteOnFlightAt) < onFlightTTL {
		return
	}
	s.remoteOnFlight = nil
	s.setPodOnFlightCountsLocked()
}

// setPodOnFlightCountsLocked requires onFlightMu.
func (s *store) setPodOnFlightCountsLocked() {
	s.pods.Range(func(_, v any) bool {
		if podInfo, ok := v.(*PodInfo); ok {
			s.setOnFlightCountLocked(podInfo)
		}
		return true
	})
}

// refreshPodOnFlightRequests sets the on-flight count of a PodInfo that has
// just been added to the store, which may already have requests in flight.
func (s *store) refreshPodOnFlightRequests(podInfo *PodInfo) {
	s.onFlightMu.Lock()
	defer s.onFlightMu.Unlock()
	s.setOnFlightCountLocked(podInfo)
}

func (s *store) setOnFlightCountLocked(podInfo *PodInfo) {
	pod := OnFlightPodOf(podInfo.GetPod())
	podInfo.SetOnFlightRequestNum(s.localOnFlight[pod] + s.remoteOnFlight[pod])
}

func (s *store) GetTokenCount(userID, model string) (float64, error) {
	return s.tokenTracker.GetTokenCount(userID, model)
}

func (s *store) UpdateTokenCount(userID, model string, inputTokens, outputTokens float64) error {
	return s.tokenTracker.UpdateTokenCount(userID, model, inputTokens, outputTokens)
}

func (s *store) GetRequestCount(userID, model string) (int, error) {
	return s.tokenTracker.GetRequestCount(userID, model)
}

func (s *store) Enqueue(req *Request) error {
	modelName := req.ModelName
	var queue *RequestPriorityQueue
	val, ok := s.requestWaitingQueue.Load(modelName)
	if ok {
		queue, _ = val.(*RequestPriorityQueue)
	} else {
		var newQueue *RequestPriorityQueue
		if s.fairnessQueueConfig.SessionBoostEnabled {
			// Session-boost mode: gate dequeue on backend capacity. The total
			// inflight limit is SESSION_BOOST_INFLIGHT_PER_POD multiplied by the
			// number of backend pods serving the model.
			checker := s.makeBackendWaitingChecker(modelName)
			newQueue = NewRequestPriorityQueueWithConfig(nil, s.fairnessQueueConfig, s.tokenTracker, checker)
			newQueue.podCounter = s.makeBackendPodCounter(modelName)
		} else {
			newQueue = NewRequestPriorityQueueWithConfig(nil, s.fairnessQueueConfig, s.tokenTracker, nil)
		}
		val, ok = s.requestWaitingQueue.LoadOrStore(modelName, newQueue)
		if !ok {
			queueCtx := s.rootCtx
			if queueCtx == nil {
				klog.Warning("store.Enqueue called before Run(); using background context for queue")
				queueCtx = context.Background()
			}
			go newQueue.Run(queueCtx, s.fairnessQueueConfig.MaxQPS)
		}
		queue, _ = val.(*RequestPriorityQueue)
	}
	err := queue.PushRequest(req)
	if err != nil {
		klog.Errorf("failed to push request to waiting queue: %v", err)
		return err
	}
	return nil
}

// sessionBoostBackendPods returns the pods the session-boost queue of modelName
// can dispatch to: the pods of the ModelServers targeted by the ModelRoutes
// registered for modelName. The queue is keyed by the requested model name,
// which is the ModelRoute's model name (or one of its LoRA adapters) and may
// differ from the model name the backend engine serves, so the backends are
// resolved through the routes rather than by the models each pod reports.
//
// The queue is shared by all requests for modelName, so rules whose match
// depends on the request (headers, URI) are all included. Targets that routing
// never selects for modelName are excluded: rules whose body model match names
// another model, rules with invalid target weights and zero-weight targets.
// For LoRA adapters, only pods that have loaded the adapter are returned, as
// the lora-affinity filter does for scheduling.
func (s *store) sessionBoostBackendPods(modelName string) []*PodInfo {
	servers := sets.New[types.NamespacedName]()
	s.routeMutex.RLock()
	// Same lookup order as matchModelRoute: model name first, then LoRA adapter.
	routes, ok := s.routes[modelName]
	isLora := !ok
	if isLora {
		routes = s.loraRoutes[modelName]
	}
	for _, mr := range routes {
		for _, rule := range mr.Spec.Rules {
			if rule == nil {
				continue
			}
			if match := rule.ModelMatch; match != nil && match.Body != nil && match.Body.Model != nil && *match.Body.Model != modelName {
				continue
			}
			weights, err := toWeightedSlice(rule.TargetModels)
			if err != nil {
				continue
			}
			for i, target := range rule.TargetModels {
				if weights[i] > 0 && target.ModelServerName != "" {
					servers.Insert(types.NamespacedName{Namespace: mr.Namespace, Name: target.ModelServerName})
				}
			}
		}
	}
	s.routeMutex.RUnlock()

	podNames := sets.New[types.NamespacedName]()
	for name := range servers {
		if value, ok := s.modelServer.Load(name); ok {
			podNames.Insert(value.(*modelServer).getPods()...)
		}
	}
	pods := make([]*PodInfo, 0, podNames.Len())
	for name := range podNames {
		value, ok := s.pods.Load(name)
		if !ok {
			continue
		}
		podInfo := value.(*PodInfo)
		if isLora && !podInfo.Contains(modelName) {
			continue
		}
		pods = append(pods, podInfo)
	}
	return pods
}

// makeBackendWaitingChecker returns a BackendWaitingChecker function that checks
// whether any backend pod of the given model has an empty waiting queue
// (RequestWaitingNum == 0). Returns true when at least one such pod has capacity,
// allowing the session boost queue to dequeue a request.
func (s *store) makeBackendWaitingChecker(modelName string) BackendWaitingChecker {
	return func() bool {
		pods := s.sessionBoostBackendPods(modelName)
		// If no pods are registered yet, allow dequeue to avoid deadlock
		if len(pods) == 0 {
			return true
		}
		hasCapacity := false
		var totalWaiting float64
		for _, podInfo := range pods {
			waitingNum := podInfo.GetRequestWaitingNum()
			totalWaiting += waitingNum
			if waitingNum == 0 {
				hasCapacity = true
				break
			}
		}
		if !hasCapacity {
			klog.Infof("[BackendWaitingChecker] model %s: all %d pods busy, totalWaiting=%.0f", modelName, len(pods), totalWaiting)
		}
		return hasCapacity
	}
}

// makeBackendPodCounter returns a PodCounter that counts how many backend pods
// the given model is routed to. Session-boost mode uses it to scale the total
// inflight limit (InflightPerPod * podCount).
func (s *store) makeBackendPodCounter(modelName string) PodCounter {
	return func() int {
		return len(s.sessionBoostBackendPods(modelName))
	}
}

func (s *store) MarkSessionRequestCompleted(modelName, sessionID string) {
	if sessionID == "" {
		return
	}
	// Mark completion on the model's fair queue. Only effective when the queue
	// is running in session-boost mode; otherwise it is a no-op.
	if val, ok := s.requestWaitingQueue.Load(modelName); ok {
		if queue, _ := val.(*RequestPriorityQueue); queue != nil {
			queue.MarkSessionRequestCompleted(sessionID)
		}
	}
}

// GetSessionIDHeader returns the configured HTTP header name used to identify
// conversation sessions. Returns empty string if session boost is not enabled.
func (s *store) GetSessionIDHeader() string {
	if !s.fairnessQueueConfig.SessionBoostEnabled {
		return ""
	}
	return s.fairnessQueueConfig.SessionIDHeader
}

// recheckSessionBoostQueues asks every session-boost queue that still holds
// requests to re-evaluate admission against the metrics just scraped. All queues
// are visited because queues are keyed by the requested model name, which need
// not match the model name the backend pods serve.
func (s *store) recheckSessionBoostQueues() {
	if !s.fairnessQueueConfig.SessionBoostEnabled {
		return
	}
	s.requestWaitingQueue.Range(func(_, value any) bool {
		if queue, ok := value.(*RequestPriorityQueue); ok && queue != nil {
			queue.RecheckBackpressure()
		}
		return true
	})
}

func (s *store) GetRequestWaitingQueueStats() []QueueStat {
	stats := make([]QueueStat, 0)
	s.requestWaitingQueue.Range(func(modelName, queueVal interface{}) bool {
		name, _ := modelName.(string)
		queue, _ := queueVal.(*RequestPriorityQueue)
		length := 0
		if queue != nil {
			length = queue.Len()
		}
		if length > 0 {
			stats = append(stats, QueueStat{Model: name, Length: length})
		}
		return true
	})
	return stats
}

func (s *store) HasSynced() bool {
	return s.initialSynced.Load()
}

func (s *store) GetPodInfo(podName types.NamespacedName) *PodInfo {
	if value, ok := s.pods.Load(podName); ok {
		return value.(*PodInfo)
	}
	return nil
}

// IncrPodOnFlightRequests counts one more request of this router in flight to
// the given pod. It does not call Redis; the count reaches the other routers
// with the next publish.
func (s *store) IncrPodOnFlightRequests(pod OnFlightPod) {
	s.addPodOnFlightRequests(pod, 1)
}

// DecrPodOnFlightRequests counts one request of this router to the given pod
// as finished. It also counts requests to a pod that has left the store since
// they started, so that the pod's count is right if it comes back.
func (s *store) DecrPodOnFlightRequests(pod OnFlightPod) {
	s.addPodOnFlightRequests(pod, -1)
}

func (s *store) addPodOnFlightRequests(pod OnFlightPod, delta int64) {
	s.onFlightMu.Lock()
	defer s.onFlightMu.Unlock()
	count := s.localOnFlight[pod] + delta
	switch {
	case count > 0:
		if s.localOnFlight == nil {
			s.localOnFlight = make(map[OnFlightPod]int64)
		}
		s.localOnFlight[pod] = count
	case count == 0:
		delete(s.localOnFlight, pod)
	default:
		klog.Warningf("On-flight count of pod %s dropped below zero, resetting it to zero", pod.Name)
		delete(s.localOnFlight, pod)
	}
	if value, ok := s.pods.Load(pod.Name); ok {
		s.setOnFlightCountLocked(value.(*PodInfo))
	}
}

func (s *store) AddOrUpdateModelServer(ms *aiv1alpha1.ModelServer, pods sets.Set[types.NamespacedName]) error {
	name := utils.GetNamespaceName(ms)
	var modelServerObj *modelServer
	created := false

	previousPods := sets.New[types.NamespacedName]()
	removedPods := sets.New[types.NamespacedName]()

	if value, ok := s.modelServer.Load(name); !ok {
		created = true
		modelServerObj = newModelServer(ms)

		// New object — no concurrent access yet, safe to write without lock.
		if pods != nil {
			modelServerObj.pods = pods
		}

		// Pods handled before this ModelServer was added are already in s.pods
		// but were never categorized.
		modelServerObj.mutex.Lock()
		for podName := range modelServerObj.pods {
			if value, ok := s.pods.Load(podName); ok {
				modelServerObj.categorizePodForPDGroupLocked(
					podName,
					value.(*PodInfo).GetPodLabels(),
				)
			}
		}
		modelServerObj.mutex.Unlock()
	} else {
		modelServerObj = value.(*modelServer)

		// Existing object — concurrent readers may access modelServer and pods.
		modelServerObj.mutex.Lock()

		for podName := range modelServerObj.pods {
			previousPods.Insert(podName)
		}

		oldProfileRef, hasOldProfileRef := schedulerProfileReference(modelServerObj.modelServer)
		selectorChanged := !reflect.DeepEqual(
			modelServerObj.modelServer.Spec.WorkloadSelector,
			ms.Spec.WorkloadSelector,
		)

		modelServerObj.modelServer = ms
		if pods != nil {
			// A non-nil set explicitly replaces the previous membership.
			// Capture removed Pods before replacing the set.
			for podName := range previousPods {
				if !pods.Has(podName) {
					removedPods.Insert(podName)
				}
			}
			modelServerObj.pods = pods
		}
		if selectorChanged {
			// Publish the new configuration and classification indexes together.
			clear(modelServerObj.pdGroups)
			clear(modelServerObj.decodePodGroups)
			clear(modelServerObj.prefillPodGroups)

			for podName := range modelServerObj.pods {
				if value, ok := s.pods.Load(podName); ok {
					modelServerObj.categorizePodForPDGroupLocked(
						podName,
						value.(*PodInfo).GetPodLabels(),
					)
				}
			}
		} else {
			// Remove dropped Pods from the existing PDGroup indexes.
			for podName := range removedPods {
				modelServerObj.removePodFromPDGroupsLocked(podName)
			}
		}

		newProfileRef, hasNewProfileRef := schedulerProfileReference(ms)
		s.updateSchedulerProfileReferences(
			name,
			optionalProfileRef(oldProfileRef, hasOldProfileRef),
			optionalProfileRef(newProfileRef, hasNewProfileRef),
		)

		modelServerObj.mutex.Unlock()
	}
	if created {
		newProfileRef, hasNewProfileRef := schedulerProfileReference(ms)
		s.updateSchedulerProfileReferences(
			name,
			nil,
			optionalProfileRef(newProfileRef, hasNewProfileRef),
		)
	}
	s.modelServer.Store(name, modelServerObj)
	engineChanged := false

	for podName := range previousPods {
		value, ok := s.pods.Load(podName)
		if !ok {
			continue
		}

		podInfo := value.(*PodInfo)

		if removedPods.Has(podName) {
			podInfo.RemoveModelServer(name)
		}

		if podInfo.GetModelServerCount() == 0 {
			if err := s.DeletePod(podName); err != nil {
				return fmt.Errorf("failed to delete unassociated pod %s: %w", podName, err)
			}
			continue
		}

		if podInfo.setEngineAndReportChange(s.resolvePodInferenceEngine(podInfo)) {
			engineChanged = true
		}
	}

	if engineChanged {
		s.recheckSessionBoostQueues()
	}

	eventType := EventUpdate
	if created {
		eventType = EventAdd
	}
	s.triggerCallbacks("ModelServer", EventData{
		EventType:   eventType,
		ModelServer: name,
	})
	return nil
}

func (s *store) DeleteModelServer(ms types.NamespacedName) error {
	value, ok := s.modelServer.LoadAndDelete(ms)
	if !ok {
		return nil
	}

	modelServerObj := value.(*modelServer)
	modelServerObj.mutex.Lock()
	if key, hasRef := schedulerProfileReference(modelServerObj.modelServer); hasRef {
		s.updateSchedulerProfileReferences(ms, &key, nil)
	}

	modelServerObj.mutex.Unlock()
	podNames := modelServerObj.getPods()
	engineChanged := false
	podRemoved := false

	// then delete the model server from all pod info
	for _, podName := range podNames {
		if value, ok := s.pods.Load(podName); ok {
			podInfo := value.(*PodInfo)
			podInfo.RemoveModelServer(ms)
			if podInfo.GetModelServerCount() == 0 {
				s.pods.Delete(podName)
				podRemoved = true

				// Dispatched after the removal, as DeletePod does.
				s.triggerCallbacks("Pod", EventData{
					EventType: EventDelete,
					Pod:       podName,
				})
			} else {
				if podInfo.setEngineAndReportChange(s.resolvePodInferenceEngine(podInfo)) {
					engineChanged = true
				}
			}
		} else {
			klog.Warningf("pod %s not found", podName)
		}
	}

	// As in DeletePod: removing the last pod serving a model changes the
	// checker's answer, and no later scrape will signal it.
	if podRemoved || engineChanged {
		s.recheckSessionBoostQueues()
	}

	s.triggerCallbacks("ModelServer", EventData{
		EventType:   EventDelete,
		ModelServer: ms,
	})

	return nil
}

// schedulerProfileReference extracts a ModelServer's optional profile key.
func schedulerProfileReference(ms *aiv1alpha1.ModelServer) (types.NamespacedName, bool) {
	if ms == nil || ms.Spec.TrafficPolicy == nil ||
		ms.Spec.TrafficPolicy.LoadBalancer == nil ||
		ms.Spec.TrafficPolicy.LoadBalancer.SchedulerProfile == nil {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{
		Namespace: ms.Namespace,
		Name:      *ms.Spec.TrafficPolicy.LoadBalancer.SchedulerProfile,
	}, true
}

func optionalProfileRef(key types.NamespacedName, ok bool) *types.NamespacedName {
	if !ok {
		return nil
	}
	return &key
}

func sameProfileRef(a, b *types.NamespacedName) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// updateSchedulerProfileReferences changes only the reverse Profile-to-MS
// index. The caller supplies the old and new references from the ModelServer
// values it is reconciling.
func (s *store) updateSchedulerProfileReferences(
	modelServerName types.NamespacedName,
	oldProfile, newProfile *types.NamespacedName,
) {
	if sameProfileRef(oldProfile, newProfile) {
		return
	}
	affectedProfiles := make([]types.NamespacedName, 0, 2)
	if oldProfile != nil {
		affectedProfiles = append(affectedProfiles, *oldProfile)
	}
	if newProfile != nil && (oldProfile == nil || *newProfile != *oldProfile) {
		affectedProfiles = append(affectedProfiles, *newProfile)
	}
	s.schedulerProfilesMu.Lock()
	if s.schedulerProfiles == nil {
		s.schedulerProfiles = make(map[types.NamespacedName]*schedulerProfileInfo)
	}
	if oldProfile != nil {
		if info := s.schedulerProfiles[*oldProfile]; info != nil {
			info.modelServers.Delete(modelServerName)
			if info.profile == nil && info.modelServers.Len() == 0 {
				delete(s.schedulerProfiles, *oldProfile)
			}
		}
	}
	if newProfile != nil {
		info := s.schedulerProfiles[*newProfile]
		if info == nil {
			info = &schedulerProfileInfo{modelServers: sets.New[types.NamespacedName]()}
			s.schedulerProfiles[*newProfile] = info
		}
		info.modelServers.Insert(modelServerName)
	}
	s.schedulerProfilesMu.Unlock()

	// Notify for each affected profile key. The payload is a bare key on
	// purpose: by the time the async callback runs, the store already holds
	// the current object, so carrying one would only invite stale reads.
	for _, key := range affectedProfiles {
		s.triggerCallbacks("SchedulerProfileReference", EventData{
			EventType:           EventUpdate,
			SchedulerProfileKey: key,
		})
	}
}

func (s *store) GetModelServer(name types.NamespacedName) *aiv1alpha1.ModelServer {
	if value, ok := s.modelServer.Load(name); ok {
		return value.(*modelServer).getModelServer()
	}
	return nil
}

// AddOrUpdateSchedulerProfile stores the given SchedulerProfile and triggers
// "SchedulerProfile" callbacks with the profile object.
func (s *store) AddOrUpdateSchedulerProfile(profile *aiv1alpha1.SchedulerProfile) {
	if profile == nil {
		return
	}
	key := types.NamespacedName{Namespace: profile.Namespace, Name: profile.Name}
	s.schedulerProfilesMu.Lock()
	if s.schedulerProfiles == nil {
		s.schedulerProfiles = make(map[types.NamespacedName]*schedulerProfileInfo)
	}
	info := s.schedulerProfiles[key]
	eventType := EventAdd
	if info == nil {
		info = &schedulerProfileInfo{modelServers: sets.New[types.NamespacedName]()}
		s.schedulerProfiles[key] = info
	} else if info.profile != nil {
		if reflect.DeepEqual(info.profile.Spec, profile.Spec) {
			info.profile = profile
			s.schedulerProfilesMu.Unlock()
			return
		}
		eventType = EventUpdate
	}
	info.profile = profile
	s.schedulerProfilesMu.Unlock()
	s.triggerCallbacks("SchedulerProfile", EventData{
		EventType:           eventType,
		SchedulerProfileKey: key,
	})
}

// DeleteSchedulerProfile removes the SchedulerProfile and triggers
// "SchedulerProfile" callbacks for its key.
func (s *store) DeleteSchedulerProfile(name types.NamespacedName) {
	s.schedulerProfilesMu.Lock()
	info := s.schedulerProfiles[name]
	if info == nil || info.profile == nil {
		s.schedulerProfilesMu.Unlock()
		return
	}
	info.profile = nil
	if info.modelServers.Len() == 0 {
		delete(s.schedulerProfiles, name)
	}
	s.schedulerProfilesMu.Unlock()
	s.triggerCallbacks("SchedulerProfile", EventData{
		EventType:           EventDelete,
		SchedulerProfileKey: name,
	})
}

// GetSchedulerProfile returns the stored SchedulerProfile, or nil when absent.
func (s *store) GetSchedulerProfile(name types.NamespacedName) *aiv1alpha1.SchedulerProfile {
	s.schedulerProfilesMu.RLock()
	defer s.schedulerProfilesMu.RUnlock()
	if info := s.schedulerProfiles[name]; info != nil {
		return info.profile
	}
	return nil
}

// GetAllSchedulerProfiles returns all SchedulerProfiles in the store
func (s *store) GetAllSchedulerProfiles() map[types.NamespacedName]*aiv1alpha1.SchedulerProfile {
	s.schedulerProfilesMu.RLock()
	defer s.schedulerProfilesMu.RUnlock()
	result := make(map[types.NamespacedName]*aiv1alpha1.SchedulerProfile)
	for key, info := range s.schedulerProfiles {
		if info.profile != nil {
			result[key] = info.profile
		}
	}
	return result
}

// GetModelServerCountForSchedulerProfile returns the number of ModelServers
// that currently reference the given SchedulerProfile.
func (s *store) GetModelServerCountForSchedulerProfile(name types.NamespacedName) int {
	s.schedulerProfilesMu.RLock()
	defer s.schedulerProfilesMu.RUnlock()
	if info := s.schedulerProfiles[name]; info != nil {
		return info.modelServers.Len()
	}
	return 0
}

// GetModelServersForSchedulerProfile returns the ModelServers that currently
// reference the given SchedulerProfile.
func (s *store) GetModelServersForSchedulerProfile(name types.NamespacedName) []types.NamespacedName {
	s.schedulerProfilesMu.RLock()
	defer s.schedulerProfilesMu.RUnlock()
	if info := s.schedulerProfiles[name]; info != nil {
		return info.modelServers.UnsortedList()
	}
	return nil
}

// GetPodsByModelServer returns all pods, including draining ones.
func (s *store) GetPodsByModelServer(name types.NamespacedName) ([]*PodInfo, error) {
	value, ok := s.modelServer.Load(name)
	if !ok {
		return nil, fmt.Errorf("model server not found: %v", name)
	}
	ms := value.(*modelServer)

	podNames := ms.getPods()
	pods := make([]*PodInfo, 0, len(podNames))

	for _, podName := range podNames {
		if value, ok := s.pods.Load(podName); ok {
			pods = append(pods, value.(*PodInfo))
		}
	}

	return pods, nil
}

// GetSchedulablePodsByModelServer returns pods eligible for traffic routing (excludes draining).
func (s *store) GetSchedulablePodsByModelServer(name types.NamespacedName) ([]*PodInfo, error) {
	pods, err := s.GetPodsByModelServer(name)
	if err != nil {
		return nil, err
	}
	schedulable := make([]*PodInfo, 0, len(pods))
	for _, pi := range pods {
		if pi.IsDraining() {
			continue
		}
		schedulable = append(schedulable, pi)
	}
	return schedulable, nil
}

func (s *store) AddOrUpdateExternalModelProvider(provider *aiv1alpha1.ExternalModelProvider) error {
	s.externalModelProviders.Store(utils.GetNamespaceName(provider), provider)
	return nil
}

func (s *store) DeleteExternalModelProvider(name types.NamespacedName) error {
	s.externalModelProviders.Delete(name)
	return nil
}

func (s *store) GetExternalModelProvider(name types.NamespacedName) *aiv1alpha1.ExternalModelProvider {
	if value, ok := s.externalModelProviders.Load(name); ok {
		return value.(*aiv1alpha1.ExternalModelProvider)
	}
	return nil
}

func (s *store) GetAllExternalModelProviders() map[types.NamespacedName]*aiv1alpha1.ExternalModelProvider {
	result := make(map[types.NamespacedName]*aiv1alpha1.ExternalModelProvider)
	s.externalModelProviders.Range(func(key, value any) bool {
		if namespacedName, ok := key.(types.NamespacedName); ok {
			result[namespacedName] = value.(*aiv1alpha1.ExternalModelProvider)
		}
		return true
	})
	return result
}

func (s *store) AddOrUpdateSecret(secret *corev1.Secret) error {
	s.secrets.Store(utils.GetNamespaceName(secret), secret)
	return nil
}

func (s *store) DeleteSecret(name types.NamespacedName) error {
	s.secrets.Delete(name)
	return nil
}

func (s *store) GetSecret(name types.NamespacedName) *corev1.Secret {
	if value, ok := s.secrets.Load(name); ok {
		return value.(*corev1.Secret)
	}
	return nil
}

// GetDecodePods returns all decode pods for a given model server
func (s *store) GetDecodePods(modelServerName types.NamespacedName) ([]*PodInfo, error) {
	value, ok := s.modelServer.Load(modelServerName)
	if !ok {
		return nil, fmt.Errorf("model server not found: %v", modelServerName)
	}
	ms := value.(*modelServer)

	decodePodNames := ms.getAllDecodePods()
	decodePods := make([]*PodInfo, 0, len(decodePodNames))

	for _, podName := range decodePodNames {
		if value, ok := s.pods.Load(podName); ok {
			pi := value.(*PodInfo)
			if pi.IsDraining() {
				continue
			}
			decodePods = append(decodePods, pi)
		}
	}

	return decodePods, nil
}

// GetPrefillPods returns all prefill pods for a given model server
func (s *store) GetPrefillPods(modelServerName types.NamespacedName) ([]*PodInfo, error) {
	value, ok := s.modelServer.Load(modelServerName)
	if !ok {
		return nil, fmt.Errorf("model server not found: %v", modelServerName)
	}
	ms := value.(*modelServer)

	prefillPodNames := ms.getAllPrefillPods()
	prefillPods := make([]*PodInfo, 0, len(prefillPodNames))

	for _, podName := range prefillPodNames {
		if value, ok := s.pods.Load(podName); ok {
			pi := value.(*PodInfo)
			if pi.IsDraining() {
				continue
			}
			prefillPods = append(prefillPods, pi)
		}
	}

	return prefillPods, nil
}

// GetPrefillPodsForDecodeGroup returns prefill pods that match the same PD group as the decode pod
func (s *store) GetPrefillPodsForDecodeGroup(modelServerName types.NamespacedName, decodePodName types.NamespacedName) ([]*PodInfo, error) {
	value, ok := s.modelServer.Load(modelServerName)
	if !ok {
		return nil, fmt.Errorf("model server not found: %v", modelServerName)
	}
	ms := value.(*modelServer)

	pod, ok := s.pods.Load(decodePodName)
	if !ok {
		return nil, fmt.Errorf("pod not found: %v", decodePodName)
	}
	podInfo := pod.(*PodInfo)

	prefillPodNames := ms.getPrefillPodsForDecodeGroup(podInfo)
	prefillPods := make([]*PodInfo, 0, len(prefillPodNames))
	for _, podName := range prefillPodNames {
		if value, ok := s.pods.Load(podName); ok {
			pi := value.(*PodInfo)
			if pi.IsDraining() {
				continue
			}
			prefillPods = append(prefillPods, pi)
		}
	}

	return prefillPods, nil
}

type inferenceEngineConflict struct {
	signature    string
	declarations string
	winner       types.NamespacedName
	winnerEngine string
}

func sortModelServers(
	modelServers []*aiv1alpha1.ModelServer,
) []*aiv1alpha1.ModelServer {
	candidates := make([]*aiv1alpha1.ModelServer, 0, len(modelServers))
	for _, ms := range modelServers {
		if ms != nil {
			candidates = append(candidates, ms)
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		a := candidates[i]
		b := candidates[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	return candidates
}

func resolveInferenceEngine(
	modelServers []*aiv1alpha1.ModelServer,
) (string, *inferenceEngineConflict) {
	candidates := sortModelServers(modelServers)

	if len(candidates) == 0 {
		return "", nil
	}

	winner := candidates[0]
	winnerName := utils.GetNamespaceName(winner)
	engine := string(winner.Spec.InferenceEngine)

	hasConflict := false
	for _, ms := range candidates[1:] {
		if string(ms.Spec.InferenceEngine) != engine {
			hasConflict = true
			break
		}
	}

	if !hasConflict {
		return engine, nil
	}

	declarations := make([]string, 0, len(candidates))
	for _, ms := range candidates {
		declaredEngine := string(ms.Spec.InferenceEngine)
		declarations = append(
			declarations,
			fmt.Sprintf("%s=%q", utils.GetNamespaceName(ms), declaredEngine),
		)
	}

	declarationDetails := strings.Join(declarations, ", ")
	signature := fmt.Sprintf(
		"winner=%s|%s",
		winnerName,
		strings.Join(declarations, "\x00"),
	)

	return engine, &inferenceEngineConflict{
		signature:    signature,
		declarations: declarationDetails,
		winner:       winnerName,
		winnerEngine: engine,
	}
}

func (s *store) reportInferenceEngineConflict(
	podInfo *PodInfo,
	podName types.NamespacedName,
	conflict *inferenceEngineConflict,
) {
	signature := ""
	if conflict != nil {
		signature = conflict.signature
	}

	if !podInfo.updateEngineConflictSignature(signature) || conflict == nil {
		return
	}

	klog.Warningf(
		"conflicting inference engines for Pod %s: [%s]; selected oldest ModelServer %s with engine %q",
		podName,
		conflict.declarations,
		conflict.winner,
		conflict.winnerEngine,
	)
}

func (s *store) podModelServers(podInfo *PodInfo) []*aiv1alpha1.ModelServer {
	podName := podInfo.GetPodNamespacedName()
	if podName.Name == "" {
		return nil
	}

	modelServers := make([]*aiv1alpha1.ModelServer, 0)

	for msName := range podInfo.GetModelServers() {
		value, ok := s.modelServer.Load(msName)
		if !ok {
			continue
		}

		ms, selectsPod := value.(*modelServer).getModelServerForPod(podName)
		if !selectsPod {
			continue
		}

		modelServers = append(modelServers, ms)
	}

	return modelServers
}

func (s *store) resolvePodInferenceEngine(podInfo *PodInfo) string {
	podName := podInfo.GetPodNamespacedName()
	if podName.Name == "" {
		return ""
	}

	modelServers := s.podModelServers(podInfo)

	engine, conflict := resolveInferenceEngine(modelServers)
	s.reportInferenceEngineConflict(podInfo, podName, conflict)
	return engine
}

func (s *store) AddOrUpdatePod(pod *corev1.Pod, modelServers []*aiv1alpha1.ModelServer) error {
	podName := utils.GetNamespaceName(pod)

	newModelServers := sets.New[types.NamespacedName]()
	for _, ms := range modelServers {
		if ms == nil {
			continue
		}

		modelServerName := utils.GetNamespaceName(ms)
		newModelServers.Insert(modelServerName)
		if value, ok := s.modelServer.Load(modelServerName); ok {
			ms := value.(*modelServer)
			ms.addPod(podName)
			// Categorize the pod for PDGroup scheduling
			klog.V(4).Infof("Categorizing pod %s for PDGroup scheduling, model server %s", podName, modelServerName)
			ms.categorizePodForPDGroup(podName, pod.Labels)
		}
	}
	engine, conflict := resolveInferenceEngine(modelServers)

	if value, ok := s.pods.Load(podName); ok {
		// Update existing pod in place — preserve runtime metrics and models.
		oldPodInfo := value.(*PodInfo)
		oldModelServers := oldPodInfo.GetModelServers()
		// Handle the case where the pod no longer belongs to some model servers
		for msName := range oldModelServers.Difference(newModelServers) {
			if value, ok := s.modelServer.Load(msName); ok {
				ms := value.(*modelServer)
				ms.deletePod(podName)
				// Remove from PDGroup categorizations
				ms.removePodFromPDGroups(podName)
			}
		}

		oldUID := oldPodInfo.GetPod().UID

		engineChanged := oldPodInfo.updatePodAndReportEngineChange(
			pod,
			engine,
			newModelServers,
		)

		if pod.UID != oldUID {
			// The pod was recreated under the same name without leaving the
			// store; its count must not include the old pod's requests.
			s.refreshPodOnFlightRequests(oldPodInfo)
		}
		s.reportInferenceEngineConflict(oldPodInfo, podName, conflict)

		s.triggerCallbacks("Pod", EventData{
			EventType: EventUpdate,
			Pod:       podName,
		})

		if engineChanged {
			s.recheckSessionBoostQueues()
		}

		return nil
	}

	// New pod — create PodInfo and fetch initial metrics.
	newPodInfo := &PodInfo{
		Pod:         pod,
		engine:      engine,
		modelServer: newModelServers,
		models:      sets.New[string](),
	}
	s.pods.Store(podName, newPodInfo)
	// Requests sent before the pod left the store, for example while it was
	// NotReady for a moment, may still be in flight.
	s.refreshPodOnFlightRequests(newPodInfo)
	s.reportInferenceEngineConflict(newPodInfo, podName, conflict)
	s.triggerCallbacks("Pod", EventData{
		EventType: EventAdd,
		Pod:       podName,
	})
	metricsUpdated := s.updatePodMetrics(newPodInfo)
	modelsUpdated := s.updatePodModels(newPodInfo)
	// Recheck once both are in: the pod only counts toward a model's capacity
	// after its models are known.
	if metricsUpdated || modelsUpdated {
		s.recheckSessionBoostQueues()
	}

	return nil
}

func (s *store) AppendModelServerToPod(pod *corev1.Pod, modelServers []*aiv1alpha1.ModelServer) error {
	podName := utils.GetNamespaceName(pod)

	// Get existing podInfo, return error if pod doesn't exist
	value, ok := s.pods.Load(podName)
	if !ok {
		return fmt.Errorf("pod %s not found in store, cannot append modelserver", podName)
	}

	podInfo := value.(*PodInfo)

	// Append new modelservers only
	for _, ms := range modelServers {
		modelServerName := utils.GetNamespaceName(ms)

		// Only add if not already present
		if !podInfo.HasModelServer(modelServerName) {
			podInfo.AddModelServer(modelServerName)

			// Update modelServer object to include this pod
			if value, ok := s.modelServer.Load(modelServerName); ok {
				msObj := value.(*modelServer)
				msObj.addPod(podName)
				// Categorize the pod for PDGroup scheduling
				klog.V(4).Infof("Categorizing pod %s for PDGroup scheduling, model server %s", podName, modelServerName)
				msObj.categorizePodForPDGroup(podName, pod.Labels)
				s.triggerCallbacks("ModelServer", EventData{
					EventType:   EventUpdate,
					ModelServer: modelServerName,
				})
			}
		}
	}
	if podInfo.setEngineAndReportChange(s.resolvePodInferenceEngine(podInfo)) {
		s.recheckSessionBoostQueues()
	}
	return nil
}

func (s *store) DeletePod(podName types.NamespacedName) error {
	if value, ok := s.pods.Load(podName); ok {
		pod := value.(*PodInfo)
		modelServers := pod.GetModelServers()
		for modelServerName := range modelServers {
			if value, ok := s.modelServer.Load(modelServerName); ok {
				ms := value.(*modelServer)
				ms.deletePod(podName)
				// Remove from PDGroup categorizations
				ms.removePodFromPDGroups(podName)
			} else {
				klog.V(4).Infof("model server %s not found for pod %s, maybe already deleted", modelServerName, podName)
			}
		}
		s.pods.Delete(podName)
		// Removing the last pod serving a model changes the checker's answer
		// (no pods -> allow), and no later scrape will signal it.
		s.recheckSessionBoostQueues()
		// The pod's on-flight count stays until its requests finish, so that it
		// is right if the pod comes back while they are in flight.
	}

	s.triggerCallbacks("Pod", EventData{
		EventType: EventDelete,
		Pod:       podName,
	})

	return nil
}

// Model routing methods
func (s *store) AddOrUpdateModelRoute(mr *aiv1alpha1.ModelRoute) error {
	s.routeMutex.Lock()
	key := mr.Namespace + "/" + mr.Name
	_, _, queueCleanupCandidates := s.removeModelRouteFromIndexesLocked(key)

	s.routeInfo[key] = &modelRouteInfo{
		model: mr.Spec.ModelName,
		loras: mr.Spec.LoraAdapters,
	}

	if mr.Spec.ModelName != "" {
		// Check if this ModelRoute already exists in the slice
		routes := s.routes[mr.Spec.ModelName]
		found := false
		for i, route := range routes {
			if route.Namespace == mr.Namespace && route.Name == mr.Name {
				routes[i] = mr // Update existing
				sortModelRoutesInPlace(routes)
				s.routes[mr.Spec.ModelName] = routes // Update the map
				found = true
				break
			}
		}
		if !found {
			routes = append(routes, mr)
			sortModelRoutesInPlace(routes)
			s.routes[mr.Spec.ModelName] = routes
		}
	}

	for _, lora := range mr.Spec.LoraAdapters {
		// Check if this ModelRoute already exists in the slice
		loraRoutes := s.loraRoutes[lora]
		found := false
		for i, route := range loraRoutes {
			if route.Namespace == mr.Namespace && route.Name == mr.Name {
				loraRoutes[i] = mr // Update existing
				sortModelRoutesInPlace(loraRoutes)
				s.loraRoutes[lora] = loraRoutes // Update the map
				found = true
				break
			}
		}
		if !found {
			loraRoutes = append(loraRoutes, mr)
			sortModelRoutesInPlace(loraRoutes)
			s.loraRoutes[lora] = loraRoutes
		}
	}

	// Update gateway model routes mapping
	for _, parentRef := range mr.Spec.ParentRefs {
		if parentRef.Kind != nil && *parentRef.Kind == "Gateway" {
			gatewayName := string(parentRef.Name)
			gatewayNamespace := mr.Namespace
			if parentRef.Namespace != nil {
				gatewayNamespace = string(*parentRef.Namespace)
			}
			gatewayKey := fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName)

			if s.gatewayModelRoutes[gatewayKey] == nil {
				s.gatewayModelRoutes[gatewayKey] = sets.New[string]()
			}
			s.gatewayModelRoutes[gatewayKey].Insert(key)
		}
	}

	var queuesToClean []string
	for _, name := range queueCleanupCandidates {
		if len(s.routes[name]) == 0 && len(s.loraRoutes[name]) == 0 {
			queuesToClean = append(queuesToClean, name)
		}
	}
	s.routeMutex.Unlock()

	s.cleanRequestWaitingQueues(queuesToClean)
	s.gcRegexCache()

	s.triggerCallbacks("ModelRoute", EventData{
		EventType:  EventUpdate,
		ModelName:  mr.Spec.ModelName,
		ModelRoute: mr,
	})
	return nil
}

func (s *store) removeModelRouteFromIndexesLocked(namespacedName string) (string, *aiv1alpha1.ModelRoute, []string) {
	info := s.routeInfo[namespacedName]
	var modelName string
	var deletedRoute *aiv1alpha1.ModelRoute
	// Collect all model/lora names that may have associated queues (for cleanup after unlock)
	var queueCleanupCandidates []string
	if info != nil {
		modelName = info.model
		// Remove from routes map
		if modelName != "" {
			routes := s.routes[modelName]
			newRoutes := make([]*aiv1alpha1.ModelRoute, 0, len(routes))
			for _, route := range routes {
				routeKey := route.Namespace + "/" + route.Name
				if routeKey != namespacedName {
					newRoutes = append(newRoutes, route)
				} else {
					deletedRoute = route
				}
			}
			if len(newRoutes) == 0 {
				delete(s.routes, modelName)
				queueCleanupCandidates = append(queueCleanupCandidates, modelName)
			} else {
				s.routes[modelName] = newRoutes
			}
		}
		// Remove from loraRoutes map
		for _, lora := range info.loras {
			loraRoutes := s.loraRoutes[lora]
			newLoraRoutes := make([]*aiv1alpha1.ModelRoute, 0, len(loraRoutes))
			for _, route := range loraRoutes {
				routeKey := route.Namespace + "/" + route.Name
				if routeKey != namespacedName {
					newLoraRoutes = append(newLoraRoutes, route)
				} else if deletedRoute == nil {
					deletedRoute = route
				}
			}
			if len(newLoraRoutes) == 0 {
				delete(s.loraRoutes, lora)
				queueCleanupCandidates = append(queueCleanupCandidates, lora)
			} else {
				s.loraRoutes[lora] = newLoraRoutes
			}
		}
	}

	// Remove from gateway model routes mapping
	if deletedRoute != nil {
		for _, parentRef := range deletedRoute.Spec.ParentRefs {
			if parentRef.Kind != nil && *parentRef.Kind == "Gateway" {
				gatewayName := string(parentRef.Name)
				gatewayNamespace := deletedRoute.Namespace
				if parentRef.Namespace != nil {
					gatewayNamespace = string(*parentRef.Namespace)
				}
				gatewayKey := fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName)

				if routeSet, exists := s.gatewayModelRoutes[gatewayKey]; exists {
					routeSet.Delete(namespacedName)
					if routeSet.Len() == 0 {
						delete(s.gatewayModelRoutes, gatewayKey)
					}
				}
			}
		}
	}

	return modelName, deletedRoute, queueCleanupCandidates
}

func (s *store) cleanRequestWaitingQueues(names []string) {
	for _, name := range names {
		val, _ := s.requestWaitingQueue.LoadAndDelete(name)
		if val != nil {
			queue, _ := val.(*RequestPriorityQueue)
			queue.Close()
			klog.Infof("deleted waiting queue for model %s", name)
		}
	}
}

func sortModelRoutesInPlace(routes []*aiv1alpha1.ModelRoute) {
	sort.Slice(routes, func(i, j int) bool {
		ti, tj := routes[i].CreationTimestamp.Time, routes[j].CreationTimestamp.Time
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		ri, rj := routes[i].ResourceVersion, routes[j].ResourceVersion
		if ri != rj {
			return ri < rj
		}
		return routes[i].Namespace+"/"+routes[i].Name < routes[j].Namespace+"/"+routes[j].Name
	})
}

func (s *store) DeleteModelRoute(namespacedName string) error {
	s.routeMutex.Lock()
	modelName, deletedRoute, queueCleanupCandidates := s.removeModelRouteFromIndexesLocked(namespacedName)
	delete(s.routeInfo, namespacedName)
	s.routeMutex.Unlock()

	// Clean up associated waiting queues for both base model and all lora adapters
	s.cleanRequestWaitingQueues(queueCleanupCandidates)
	s.gcRegexCache()

	// Trigger callbacks outside the lock to avoid potential deadlocks
	s.triggerCallbacks("ModelRoute", EventData{
		EventType:  EventDelete,
		ModelName:  modelName,
		ModelRoute: deletedRoute,
	})
	return nil
}

func (s *store) MatchModelTarget(model string, req *http.Request, gatewayKey string) (ModelTarget, bool, *aiv1alpha1.ModelRoute, *aiv1alpha1.Rule, error) {
	mr, rule, isLora, err := s.matchModelRoute(model, req, gatewayKey)
	if err != nil {
		return ModelTarget{}, false, nil, nil, err
	}
	dst, err := s.selectDestination(rule.TargetModels)
	if err != nil {
		return ModelTarget{}, false, nil, nil, err
	}
	target, err := modelTargetFromDestination(mr.Namespace, dst)
	if err != nil {
		return ModelTarget{}, false, nil, nil, err
	}
	return target, isLora, mr, rule, nil
}

func (s *store) matchModelRoute(model string, req *http.Request, gatewayKey string) (*aiv1alpha1.ModelRoute, *aiv1alpha1.Rule, bool, error) {
	s.routeMutex.RLock()
	defer s.routeMutex.RUnlock()

	var isLora bool
	var candidateRoutes []*aiv1alpha1.ModelRoute

	// Try to find routes by model name first
	routes, ok := s.routes[model]
	if ok {
		candidateRoutes = routes
		isLora = false
	} else {
		// Try to find routes by lora name
		loraRoutes, ok := s.loraRoutes[model]
		if !ok {
			return nil, nil, false, fmt.Errorf("not found route rules for model %s", model)
		}
		candidateRoutes = loraRoutes
		isLora = true
	}

	// candidateRoutes are kept sorted oldest-first by AddOrUpdateModelRoute
	for _, mr := range candidateRoutes {
		// Check parentRefs if specified
		if len(mr.Spec.ParentRefs) > 0 {
			// If gatewayKey is provided (not empty), check if ModelRoute matches the specific gateway
			if gatewayKey != "" {
				if !s.matchesSpecificGateway(mr, gatewayKey) {
					continue // Try next ModelRoute
				}
			} else {
				// If ModelRoute has parentRefs but gatewayKey is empty, skip it
				continue // Skip ModelRoute with parentRefs when gatewayKey is not specified
			}
		} else if gatewayKey != "" && !strings.HasPrefix(gatewayKey, mr.Namespace+"/") {
			// ModelRoutes without parentRefs only attach to Gateways in the same namespace
			continue
		}

		// Try to match rules
		rule, err := s.selectRule(model, req, mr.Spec.Rules)
		if err != nil {
			continue // Try next ModelRoute
		}
		if rule == nil || len(rule.TargetModels) == 0 {
			continue
		}
		if _, err := toWeightedSlice(rule.TargetModels); err != nil {
			continue
		}
		return mr, rule, isLora, nil
	}

	// No matching ModelRoute found
	return nil, nil, false, fmt.Errorf("no matching ModelRoute found for model %s", model)
}

func modelTargetFromDestination(namespace string, target *aiv1alpha1.TargetModel) (ModelTarget, error) {
	if target == nil {
		return ModelTarget{}, fmt.Errorf("target backend must not be nil")
	}
	hasModelServer := target.ModelServerName != ""
	hasExternalProvider := target.ExternalModelProviderName != ""
	if hasModelServer == hasExternalProvider {
		return ModelTarget{}, fmt.Errorf("exactly one target backend must be set")
	}
	if hasExternalProvider {
		return ModelTarget{
			Kind: ModelTargetKindExternalModelProvider,
			Name: types.NamespacedName{Namespace: namespace, Name: target.ExternalModelProviderName},
		}, nil
	}
	return ModelTarget{
		Kind: ModelTargetKindModelServer,
		Name: types.NamespacedName{Namespace: namespace, Name: target.ModelServerName},
	}, nil
}

// matchesSpecificGateway checks if the ModelRoute matches a specific gateway
func (s *store) matchesSpecificGateway(mr *aiv1alpha1.ModelRoute, gatewayKey string) bool {
	s.gatewayMutex.RLock()
	defer s.gatewayMutex.RUnlock()

	gatewayObj := s.gateways[gatewayKey]
	if gatewayObj == nil {
		return false
	}

	for _, parentRef := range mr.Spec.ParentRefs {
		if !isGatewayParentRef(parentRef) {
			continue
		}

		// Get namespace from parentRef, default to ModelRoute's namespace
		namespace := mr.Namespace
		if parentRef.Namespace != nil {
			namespace = string(*parentRef.Namespace)
		}

		// Get name from parentRef
		name := string(parentRef.Name)
		key := fmt.Sprintf("%s/%s", namespace, name)

		// Check if this parentRef matches the specified gateway
		if key == gatewayKey {
			// If sectionName is specified, check if the listener exists in the gateway
			if parentRef.SectionName != nil {
				sectionName := string(*parentRef.SectionName)
				for _, listener := range gatewayObj.Spec.Listeners {
					if string(listener.Name) == sectionName {
						return true
					}
				}
			} else {
				// No sectionName specified, match any listener
				return true
			}
		}
	}

	return false
}

func (s *store) selectRule(modelName string, req *http.Request, rules []*aiv1alpha1.Rule) (*aiv1alpha1.Rule, error) {
	for _, rule := range rules {
		if rule.ModelMatch == nil {
			return rule, nil
		}

		// Check Model match if specified
		if rule.ModelMatch.Body != nil && rule.ModelMatch.Body.Model != nil {
			// Perform exact match on Model
			if modelName != *rule.ModelMatch.Body.Model {
				continue // Skip this rule if model name doesn't match
			}
		}

		headersMatched := true
		for key, sm := range rule.ModelMatch.Headers {
			reqValue := req.Header.Get(key)
			if !s.matchString(sm, reqValue) {
				headersMatched = false
				break
			}
		}
		if !headersMatched {
			continue
		}

		uriMatched := true
		if uriMatch := rule.ModelMatch.Uri; uriMatch != nil {
			if !s.matchString(uriMatch, req.URL.Path) {
				uriMatched = false
			}
		}

		if !uriMatched {
			continue
		}

		return rule, nil
	}

	return nil, fmt.Errorf("failed to find a matching rule")
}

// compiledPattern caches a compile result, including failures
type compiledPattern struct {
	re  *regexp.Regexp
	err error
}

// compileRegex returns the compiled pattern, compiling it on first use
func (s *store) compileRegex(pattern string) (*regexp.Regexp, error) {
	if v, ok := s.regexCache.Load(pattern); ok {
		cp := v.(*compiledPattern)
		return cp.re, cp.err
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		klog.Warningf("invalid regex %q in ModelRoute match, treating as no match: %v", pattern, err)
	}
	v, _ := s.regexCache.LoadOrStore(pattern, &compiledPattern{re: re, err: err})
	cp := v.(*compiledPattern)
	return cp.re, cp.err
}

// collectRouteRegexes adds every regex pattern referenced by mr to out
func collectRouteRegexes(mr *aiv1alpha1.ModelRoute, out map[string]struct{}) {
	for _, rule := range mr.Spec.Rules {
		if rule == nil || rule.ModelMatch == nil {
			continue
		}
		for _, sm := range rule.ModelMatch.Headers {
			if sm != nil && sm.Regex != nil {
				out[*sm.Regex] = struct{}{}
			}
		}
		if uri := rule.ModelMatch.Uri; uri != nil && uri.Regex != nil {
			out[*uri.Regex] = struct{}{}
		}
	}
}

// gcRegexCache drops compiled patterns that no ModelRoute references any more
func (s *store) gcRegexCache() {
	live := make(map[string]struct{})
	s.routeMutex.RLock()
	for _, routes := range s.routes {
		for _, mr := range routes {
			collectRouteRegexes(mr, live)
		}
	}
	for _, routes := range s.loraRoutes {
		for _, mr := range routes {
			collectRouteRegexes(mr, live)
		}
	}
	s.routeMutex.RUnlock()

	s.regexCache.Range(func(key, _ any) bool {
		if _, ok := live[key.(string)]; !ok {
			s.regexCache.Delete(key)
		}
		return true
	})
}

func (s *store) matchString(sm *aiv1alpha1.StringMatch, value string) bool {
	switch {
	case sm.Exact != nil:
		return value == *sm.Exact
	case sm.Prefix != nil:
		return strings.HasPrefix(value, *sm.Prefix)
	case sm.Regex != nil:
		re, err := s.compileRegex(*sm.Regex)
		if err != nil {
			return false
		}
		return re.MatchString(value)
	default:
		return true
	}
}

func (s *store) selectDestination(targets []*aiv1alpha1.TargetModel) (*aiv1alpha1.TargetModel, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("no target models specified in rule")
	}

	weightedSlice, err := toWeightedSlice(targets)
	if err != nil {
		return nil, err
	}

	index, err := selectFromWeightedSlice(weightedSlice)
	if err != nil {
		return nil, err
	}

	return targets[index], nil
}

func toWeightedSlice(targets []*aiv1alpha1.TargetModel) ([]uint32, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("no target models specified")
	}
	for _, target := range targets {
		if target == nil {
			return nil, fmt.Errorf("target model must not be nil")
		}
	}

	var isWeighted bool
	if targets[0].Weight != nil {
		isWeighted = true
	}

	res := make([]uint32, len(targets))

	for i, target := range targets {
		if (isWeighted && target.Weight == nil) || (!isWeighted && target.Weight != nil) {
			return nil, fmt.Errorf("the weight field in targetModel must be either fully specified or not specified")
		}

		if isWeighted {
			res[i] = *target.Weight
		} else {
			// If weight is not specified, set to 1.
			res[i] = 1
		}
	}

	return res, nil
}

func selectFromWeightedSlice(weights []uint32) (int, error) {
	if len(weights) == 0 {
		return 0, fmt.Errorf("no weights provided")
	}

	totalWeight := 0
	for _, weight := range weights {
		totalWeight += int(weight)
	}

	if totalWeight == 0 {
		return 0, fmt.Errorf("total weight is zero")
	}

	randomNum := rand.Intn(totalWeight)

	for i, weight := range weights {
		randomNum -= int(weight)
		if randomNum < 0 {
			return i, nil
		}
	}

	return 0, nil
}

func (s *store) updatePodMetrics(pod *PodInfo) bool {
	engine, podObj, previousHistogram := pod.runtimeSnapshot()
	if engine == "" {
		klog.V(2).Info("failed to find backend in pod")
		return false
	}
	if podObj == nil {
		klog.V(2).Info("failed to find pod")
		return false
	}
	if podObj.Status.PodIP == "" {
		return false
	}

	port := s.getPodWorkloadPort(pod)
	gaugeMetrics, histogramMetrics := s.getPodRuntimeInspector().GetPodMetrics(
		engine,
		podObj,
		port,
		previousHistogram,
	)

	return pod.updateMetricsIfEngine(
		engine,
		gaugeMetrics,
		histogramMetrics,
	)
}
func (s *store) updatePodModels(podInfo *PodInfo) bool {
	engine, podObj, _ := podInfo.runtimeSnapshot()
	if engine == "" {
		klog.V(2).Info("failed to find backend in pod")
		return false
	}
	if podObj == nil {
		klog.V(2).Info("failed to find pod")
		return false
	}
	if podObj.Status.PodIP == "" {
		return false
	}

	port := s.getPodWorkloadPort(podInfo)
	models, err := s.getPodRuntimeInspector().GetPodModels(engine, podObj, port)
	if err != nil {
		klog.V(4).Infof(
			"failed to get models of pod %s/%s: %v",
			podObj.GetNamespace(),
			podObj.GetName(),
			err,
		)
		return false
	}

	return podInfo.updateModelsIfEngine(engine, models)
}

func (s *store) getPodWorkloadPort(podInfo *PodInfo) uint32 {
	modelServers := sortModelServers(s.podModelServers(podInfo))

	var fallback int32
	if len(modelServers) > 0 {
		fallback = modelServers[0].Spec.WorkloadPort.Port
	}
	// Statically configured endpoints may carry their own port, which overrides
	// `spec.workloadPort.port` and is the only port when the latter is unset.
	if port := utils.EndpointPort(podInfo.GetPod(), fallback); port > 0 {
		return uint32(port)
	}
	return 0
}

func getPreviousHistogram(podinfo *PodInfo) map[string]*dto.Histogram {
	podinfo.mutex.RLock()
	defer podinfo.mutex.RUnlock()

	return getPreviousHistogramLocked(podinfo)
}

// getPreviousHistogramLocked requires podinfo.mutex to be held for reading or writing.
func getPreviousHistogramLocked(podinfo *PodInfo) map[string]*dto.Histogram {
	previousHistogram := make(map[string]*dto.Histogram)

	if podinfo.TimePerOutputToken != nil {
		previousHistogram[utils.TPOT] = podinfo.TimePerOutputToken
	}
	if podinfo.TimeToFirstToken != nil {
		previousHistogram[utils.TTFT] = podinfo.TimeToFirstToken
	}

	maps.Copy(previousHistogram, podinfo.histogramSeries)
	return previousHistogram
}

func updateGaugeMetricsInfo(podinfo *PodInfo, metricsInfo map[string]float64) {
	podinfo.mutex.Lock()
	defer podinfo.mutex.Unlock()

	updateGaugeMetricsInfoLocked(podinfo, metricsInfo)
}

func updateGaugeMetricsInfoLocked(podinfo *PodInfo, metricsInfo map[string]float64) {
	for _, name := range metricsName {
		if updateFunc, exist := gaugeUpdateFuncs[name]; exist {
			updateFunc(podinfo, metricsInfo[name])
		} else {
			klog.V(4).Infof("Unknown metric: %s", name)
		}
	}
}

func updateHistogramMetrics(podinfo *PodInfo, histogramMetrics map[string]*dto.Histogram) {
	podinfo.mutex.Lock()
	defer podinfo.mutex.Unlock()

	updateHistogramMetricsLocked(podinfo, histogramMetrics)
}

func updateHistogramMetricsLocked(podinfo *PodInfo, histogramMetrics map[string]*dto.Histogram) {
	for _, name := range histogramMetricsName {
		if updateFunc, exist := histogramUpdateFuncs[name]; exist {
			updateFunc(podinfo, histogramMetrics[name])
		} else {
			klog.V(4).Infof("Unknown histogram metric: %s", name)
		}
	}

	podinfo.histogramSeries = make(map[string]*dto.Histogram)
	for name, histogram := range histogramMetrics {
		if _, known := histogramUpdateFuncs[name]; !known {
			podinfo.histogramSeries[name] = histogram
		}
	}
}

// RegisterCallback registers a callback function for a specific resource and
// returns a function that unregisters it.
func (s *store) RegisterCallback(kind string, callback CallbackFunc) (unregister func()) {
	id := s.nextCallbackID.Add(1)
	s.callbacksMu.Lock()
	s.callbacks[kind] = append(s.callbacks[kind], callbackEntry{id: id, fn: callback})
	s.callbacksMu.Unlock()

	return func() {
		s.callbacksMu.Lock()
		defer s.callbacksMu.Unlock()
		for i, entry := range s.callbacks[kind] {
			if entry.id == id {
				s.callbacks[kind] = slices.Delete(s.callbacks[kind], i, i+1)
				return
			}
		}
	}
}

// triggerCallbacks executes all registered callbacks for a specific event type
func (s *store) triggerCallbacks(kind string, data EventData) {
	s.callbacksMu.RLock()
	callbacks := make([]CallbackFunc, 0, len(s.callbacks[kind]))
	for _, entry := range s.callbacks[kind] {
		callbacks = append(callbacks, entry.fn)
	}
	s.callbacksMu.RUnlock()
	for _, callback := range callbacks {
		go callback(data)
	}
}

// PodInfo methods for thread-safe access to mutable fields

// GetPod returns the current pod pointer. The returned object must be treated as read-only.
func (p *PodInfo) GetPod() *corev1.Pod {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.Pod
}

// GetPodLabels returns the current pod labels. The returned map must be treated as read-only.
func (p *PodInfo) GetPodLabels() map[string]string {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.Pod == nil || len(p.Pod.Labels) == 0 {
		return nil
	}
	return p.Pod.Labels
}

// GetPodNamespacedName returns the current pod namespace/name.
func (p *PodInfo) GetPodNamespacedName() types.NamespacedName {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.Pod == nil {
		return types.NamespacedName{}
	}
	return types.NamespacedName{Namespace: p.Pod.Namespace, Name: p.Pod.Name}
}

// updateEngineLocked invalidates runtime state when the inference engine changes.
// The caller must hold p.mutex.
func (p *PodInfo) updateEngineLocked(engine string) bool {
	if p.engine == engine {
		return false
	}

	p.engine = engine

	p.GPUCacheUsage = 0
	p.RequestWaitingNum = 0
	p.RequestRunningNum = 0

	p.TPOT = 0
	p.TTFT = 0
	p.TimePerOutputToken = nil
	p.TimeToFirstToken = nil
	p.histogramSeries = nil

	p.models = sets.New[string]()

	return true
}

// UpdatePod replaces pod metadata tracked by PodInfo. Runtime metrics and models
// are preserved when the inference engine is unchanged and invalidated when it changes.
func (p *PodInfo) UpdatePod(
	pod *corev1.Pod,
	engine string,
	modelServers sets.Set[types.NamespacedName],
) {
	p.updatePodAndReportEngineChange(pod, engine, modelServers)
}

func (p *PodInfo) updatePodAndReportEngineChange(
	pod *corev1.Pod,
	engine string,
	modelServers sets.Set[types.NamespacedName],
) bool {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.Pod = pod
	engineChanged := p.updateEngineLocked(engine)
	p.modelServer = modelServers
	return engineChanged
}

// GetModels returns a copy of the models set
func (p *PodInfo) GetModels() sets.Set[string] {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	result := sets.New[string]()
	for model := range p.models {
		result.Insert(model)
	}
	return result
}

// Contains checks if a model exists in the models set
func (p *PodInfo) Contains(model string) bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	return p.models != nil && p.models.Has(model)
}

// UpdateModels updates the models set with a new list of models
func (p *PodInfo) UpdateModels(models []string) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.models = sets.New[string](models...)
}

// RemoveModel removes a model from the models set
func (p *PodInfo) RemoveModel(model string) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if p.models != nil {
		p.models.Delete(model)
	}
}

// GetModelServers returns a copy of the modelServer set
func (p *PodInfo) GetModelServers() sets.Set[types.NamespacedName] {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	result := sets.New[types.NamespacedName]()
	for ms := range p.modelServer {
		result.Insert(ms)
	}
	return result
}

// AddModelServer adds a model server to the modelServer set
func (p *PodInfo) AddModelServer(ms types.NamespacedName) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if p.modelServer == nil {
		p.modelServer = sets.New[types.NamespacedName]()
	}
	p.modelServer.Insert(ms)
}

// RemoveModelServer removes a model server from the modelServer set
func (p *PodInfo) RemoveModelServer(ms types.NamespacedName) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.modelServer != nil {
		p.modelServer.Delete(ms)
	}
}

// HasModelServer checks if a model server exists in the modelServer set
func (p *PodInfo) HasModelServer(ms types.NamespacedName) bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	return p.modelServer != nil && p.modelServer.Has(ms)
}

// GetModelServerCount returns the number of model servers
func (p *PodInfo) GetModelServerCount() int {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	if p.modelServer == nil {
		return 0
	}
	return p.modelServer.Len()
}

// GetModelsList returns all models as a slice
func (p *PodInfo) GetModelsList() []string {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	if p.models == nil {
		return nil
	}
	return p.models.UnsortedList()
}

// GetModelServersList returns all model servers as a slice
func (p *PodInfo) GetModelServersList() []types.NamespacedName {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	if p.modelServer == nil {
		return nil
	}
	return p.modelServer.UnsortedList()
}

func (p *PodInfo) runtimeSnapshot() (
	engine string,
	pod *corev1.Pod,
	previousHistogram map[string]*dto.Histogram,
) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	return p.engine, p.Pod, getPreviousHistogramLocked(p)
}

// GetEngine returns the inference engine name
func (p *PodInfo) GetEngine() string {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.engine
}

// SetEngine updates the inference engine name.
func (p *PodInfo) SetEngine(engine string) {
	p.setEngineAndReportChange(engine)
}

func (p *PodInfo) setEngineAndReportChange(engine string) bool {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return p.updateEngineLocked(engine)
}

func (p *PodInfo) updateEngineConflictSignature(signature string) bool {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if p.engineConflictSignature == signature {
		return false
	}

	p.engineConflictSignature = signature
	return signature != ""
}

func (p *PodInfo) updateMetricsIfEngine(
	engine string,
	gaugeMetrics map[string]float64,
	histogramMetrics map[string]*dto.Histogram,
) bool {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if p.engine != engine {
		return false
	}

	if gaugeMetrics != nil {
		updateGaugeMetricsInfoLocked(p, gaugeMetrics)
	}

	if histogramMetrics != nil {
		updateHistogramMetricsLocked(p, histogramMetrics)
	}

	return gaugeMetrics != nil
}

func (p *PodInfo) updateModelsIfEngine(engine string, models []string) bool {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	if p.engine != engine {
		return false
	}

	p.models = sets.New[string](models...)
	return true
}

// GetGPUCacheUsage returns the GPU cache usage
func (p *PodInfo) GetGPUCacheUsage() float64 {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.GPUCacheUsage
}

// GetRequestWaitingNum returns the number of waiting requests
func (p *PodInfo) GetRequestWaitingNum() float64 {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.RequestWaitingNum
}

// GetRequestRunningNum returns the number of running requests
func (p *PodInfo) GetRequestRunningNum() float64 {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.RequestRunningNum
}

// IsDraining reports whether the Pod is terminating; draining Pods stay
// tracked but are excluded from scheduling candidates.
func (p *PodInfo) IsDraining() bool {
	pod := p.GetPod()
	return pod != nil && pod.DeletionTimestamp != nil
}

// SetOnFlightRequestNum atomically stores a new value for the in-flight counter.
// The store computes it from this router's count and the other routers' counts.
func (p *PodInfo) SetOnFlightRequestNum(v int64) {
	p.onFlightRequestNum.Store(v)
}

// GetOnFlightRequestNum returns the number of requests in flight to this pod:
// those of this router, plus those of the other routers if a Redis counter is
// configured.
func (p *PodInfo) GetOnFlightRequestNum() int64 {
	return p.onFlightRequestNum.Load()
}

// GetTPOT returns the time per output token
func (p *PodInfo) GetTPOT() float64 {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.TPOT
}

// GetTTFT returns the time to first token
func (p *PodInfo) GetTTFT() float64 {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.TTFT
}

// Debug interface implementations

// GetAllModelRoutes returns all ModelRoutes in the store
func (s *store) GetAllModelRoutes() map[string]*aiv1alpha1.ModelRoute {
	s.routeMutex.RLock()
	defer s.routeMutex.RUnlock()

	result := make(map[string]*aiv1alpha1.ModelRoute)
	// Use routeInfo to get all ModelRoutes by their namespaced name
	for key, info := range s.routeInfo {
		// Find the ModelRoute by checking routes or loraRoutes
		var foundRoute *aiv1alpha1.ModelRoute
		if info.model != "" {
			if routes, ok := s.routes[info.model]; ok {
				// Find the route matching this key
				for _, route := range routes {
					routeKey := route.Namespace + "/" + route.Name
					if routeKey == key {
						foundRoute = route
						break
					}
				}
			}
		}
		// If not found in routes, check loraRoutes
		if foundRoute == nil {
			for _, lora := range info.loras {
				if loraRoutes, ok := s.loraRoutes[lora]; ok {
					// Find the route matching this key
					for _, route := range loraRoutes {
						routeKey := route.Namespace + "/" + route.Name
						if routeKey == key {
							foundRoute = route
							break
						}
					}
					if foundRoute != nil {
						break
					}
				}
			}
		}
		if foundRoute != nil {
			result[key] = foundRoute
		}
	}
	return result
}

// GetModelNames returns all model names registered via ModelRoutes,
// including both base model names and LoRA adapter names.
func (s *store) GetModelNames() []string {
	s.routeMutex.RLock()
	defer s.routeMutex.RUnlock()

	names := make([]string, 0, len(s.routes)+len(s.loraRoutes))
	for name := range s.routes {
		names = append(names, name)
	}
	for name := range s.loraRoutes {
		names = append(names, name)
	}
	sort.Strings(names)
	return slices.Compact(names)
}

// HasModel reports whether a base model or LoRA adapter is registered.
func (s *store) HasModel(name string) bool {
	s.routeMutex.RLock()
	defer s.routeMutex.RUnlock()

	if _, exists := s.routes[name]; exists {
		return true
	}
	_, exists := s.loraRoutes[name]
	return exists
}

// GetAllModelServers returns all ModelServers in the store
func (s *store) GetAllModelServers() map[types.NamespacedName]*aiv1alpha1.ModelServer {
	result := make(map[types.NamespacedName]*aiv1alpha1.ModelServer)
	s.modelServer.Range(func(key, value any) bool {
		if namespacedName, ok := key.(types.NamespacedName); ok {
			if ms, ok := value.(*modelServer); ok {
				result[namespacedName] = ms.getModelServer()
			}
		}
		return true
	})
	return result
}

// GetAllPods returns all Pods in the store
func (s *store) GetAllPods() map[types.NamespacedName]*PodInfo {
	result := make(map[types.NamespacedName]*PodInfo)
	s.pods.Range(func(key, value any) bool {
		if namespacedName, ok := key.(types.NamespacedName); ok {
			if podInfo, ok := value.(*PodInfo); ok {
				result[namespacedName] = podInfo
			}
		}
		return true
	})
	return result
}

// GetModelRoute returns a specific ModelRoute by namespacedName
func (s *store) GetModelRoute(namespacedName string) *aiv1alpha1.ModelRoute {
	s.routeMutex.RLock()
	defer s.routeMutex.RUnlock()

	info, exists := s.routeInfo[namespacedName]
	if !exists {
		return nil
	}

	// Try to find the route from the primary model
	if info.model != "" {
		if routes, ok := s.routes[info.model]; ok {
			// Find the route matching this namespacedName
			for _, route := range routes {
				routeKey := route.Namespace + "/" + route.Name
				if routeKey == namespacedName {
					return route
				}
			}
		}
	}

	// Try to find the route from lora adapters
	for _, lora := range info.loras {
		if loraRoutes, ok := s.loraRoutes[lora]; ok {
			// Find the route matching this namespacedName
			for _, route := range loraRoutes {
				routeKey := route.Namespace + "/" + route.Name
				if routeKey == namespacedName {
					return route
				}
			}
		}
	}

	return nil
}

// Gateway methods (using standard Gateway API)

func (s *store) AddOrUpdateGateway(gateway *gatewayv1.Gateway) error {
	key := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)

	s.gatewayMutex.Lock()
	s.gateways[key] = gateway
	s.gatewayMutex.Unlock()

	klog.V(4).Infof("Added or updated Gateway: %s", key)

	// Trigger callback outside the lock to avoid potential deadlocks
	s.triggerCallbacks("Gateway", EventData{
		EventType: EventAdd,
		Gateway:   types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name},
	})

	return nil
}

func (s *store) DeleteGateway(key string) error {
	// Extract namespace and name before deletion
	parts := strings.Split(key, "/")
	var namespace, name string
	if len(parts) == 2 {
		namespace, name = parts[0], parts[1]
	}

	s.gatewayMutex.Lock()
	delete(s.gateways, key)
	s.gatewayMutex.Unlock()

	klog.V(4).Infof("Deleted Gateway: %s", key)

	// Trigger callback outside the lock to avoid potential deadlocks
	if namespace != "" && name != "" {
		s.triggerCallbacks("Gateway", EventData{
			EventType: EventDelete,
			Gateway:   types.NamespacedName{Namespace: namespace, Name: name},
		})
	}

	return nil
}

func (s *store) GetGateway(key string) *gatewayv1.Gateway {
	s.gatewayMutex.RLock()
	defer s.gatewayMutex.RUnlock()

	return s.gateways[key]
}

func (s *store) GetGatewaysByNamespace(namespace string) []*gatewayv1.Gateway {
	s.gatewayMutex.RLock()
	defer s.gatewayMutex.RUnlock()

	var result []*gatewayv1.Gateway
	for key, gateway := range s.gateways {
		if strings.HasPrefix(key, namespace+"/") {
			result = append(result, gateway)
		}
	}
	return result
}

func (s *store) GetAllGateways() []*gatewayv1.Gateway {
	s.gatewayMutex.RLock()
	defer s.gatewayMutex.RUnlock()

	var result []*gatewayv1.Gateway
	for _, gateway := range s.gateways {
		result = append(result, gateway)
	}
	return result
}

// InferencePool methods (using Gateway API Inference Extension)

func (s *store) AddOrUpdateInferencePool(inferencePool *inferencev1.InferencePool) error {
	key := fmt.Sprintf("%s/%s", inferencePool.ObjectMeta.Namespace, inferencePool.ObjectMeta.Name)

	s.inferencePoolMutex.Lock()
	s.inferencePools[key] = inferencePool
	s.inferencePoolMutex.Unlock()

	klog.V(4).Infof("Added or updated InferencePool: %s", key)
	return nil
}

func (s *store) DeleteInferencePool(key string) error {
	s.inferencePoolMutex.Lock()
	delete(s.inferencePools, key)
	s.inferencePoolMutex.Unlock()

	klog.V(4).Infof("Deleted InferencePool: %s", key)
	return nil
}

func (s *store) GetInferencePool(key string) *inferencev1.InferencePool {
	s.inferencePoolMutex.RLock()
	defer s.inferencePoolMutex.RUnlock()

	return s.inferencePools[key]
}

func (s *store) GetAllInferencePools() []*inferencev1.InferencePool {
	s.inferencePoolMutex.RLock()
	defer s.inferencePoolMutex.RUnlock()

	var result []*inferencev1.InferencePool
	for _, inferencePool := range s.inferencePools {
		result = append(result, inferencePool)
	}
	return result
}

func (s *store) GetPodsByInferencePool(name types.NamespacedName) ([]*PodInfo, error) {
	key := fmt.Sprintf("%s/%s", name.Namespace, name.Name)

	s.inferencePoolMutex.RLock()
	ip, exists := s.inferencePools[key]
	s.inferencePoolMutex.RUnlock()

	if !exists {
		return nil, fmt.Errorf("inferencepool not found: %v", name)
	}

	// Convert LabelSelector to metav1.LabelSelector for compatibility
	matchLabels := make(map[string]string)
	for k, v := range ip.Spec.Selector.MatchLabels {
		matchLabels[string(k)] = string(v)
	}
	labelSelector := &metav1.LabelSelector{
		MatchLabels: matchLabels,
	}
	selector, err := metav1.LabelSelectorAsSelector(labelSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid selector: %w", err)
	}

	var pods []*PodInfo
	s.pods.Range(func(key, value interface{}) bool {
		podInfo := value.(*PodInfo)
		pod := podInfo.GetPod()
		if pod != nil && pod.Namespace == name.Namespace && !podInfo.IsDraining() && selector.Matches(labels.Set(podInfo.GetPodLabels())) {
			pods = append(pods, podInfo)
		}
		return true
	})

	return pods, nil
}

// HTTPRoute methods (using standard Gateway API)

func (s *store) AddOrUpdateHTTPRoute(httpRoute *gatewayv1.HTTPRoute) error {
	key := fmt.Sprintf("%s/%s", httpRoute.Namespace, httpRoute.Name)

	s.httpRouteMutex.Lock()
	oldRoute := s.httpRoutes[key]
	s.httpRoutes[key] = httpRoute

	// Update gateway routes mapping
	if oldRoute != nil {
		for _, parentRef := range oldRoute.Spec.ParentRefs {
			if isGatewayParentRef(parentRef) {
				gatewayName := string(parentRef.Name)
				gatewayNamespace := oldRoute.Namespace
				if parentRef.Namespace != nil {
					gatewayNamespace = string(*parentRef.Namespace)
				}
				gatewayKey := fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName)

				if routeSet, exists := s.gatewayRoutes[gatewayKey]; exists {
					routeSet.Delete(key)
					if routeSet.Len() == 0 {
						delete(s.gatewayRoutes, gatewayKey)
					}
				}
			}
		}
	}
	for _, parentRef := range httpRoute.Spec.ParentRefs {
		if isGatewayParentRef(parentRef) {
			gatewayName := string(parentRef.Name)
			gatewayNamespace := httpRoute.Namespace
			if parentRef.Namespace != nil {
				gatewayNamespace = string(*parentRef.Namespace)
			}
			gatewayKey := fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName)

			if s.gatewayRoutes[gatewayKey] == nil {
				s.gatewayRoutes[gatewayKey] = sets.New[string]()
			}
			s.gatewayRoutes[gatewayKey].Insert(key)
		}
	}

	s.httpRouteMutex.Unlock()

	klog.V(4).Infof("Added or updated HTTPRoute: %s", key)
	return nil
}

func isGatewayParentRef(parentRef gatewayv1.ParentReference) bool {
	if parentRef.Group != nil && string(*parentRef.Group) != gatewayv1.GroupName {
		return false
	}
	return parentRef.Kind == nil || *parentRef.Kind == "Gateway"
}

func (s *store) DeleteHTTPRoute(key string) error {
	s.httpRouteMutex.Lock()
	_, exists := s.httpRoutes[key]
	if exists {
		// Remove from gateway routes mapping
		for gatewayKey, routeSet := range s.gatewayRoutes {
			routeSet.Delete(key)
			if routeSet.Len() == 0 {
				delete(s.gatewayRoutes, gatewayKey)
			}
		}
		delete(s.httpRoutes, key)
	}
	s.httpRouteMutex.Unlock()

	if exists {
		klog.V(4).Infof("Deleted HTTPRoute: %s", key)
	}
	return nil
}

func (s *store) GetHTTPRoute(key string) *gatewayv1.HTTPRoute {
	s.httpRouteMutex.RLock()
	defer s.httpRouteMutex.RUnlock()

	return s.httpRoutes[key]
}

func (s *store) GetAllHTTPRoutes() []*gatewayv1.HTTPRoute {
	s.httpRouteMutex.RLock()
	defer s.httpRouteMutex.RUnlock()

	var result []*gatewayv1.HTTPRoute
	for _, httpRoute := range s.httpRoutes {
		result = append(result, httpRoute)
	}
	return result
}

func (s *store) GetHTTPRoutesByGateway(gatewayKey string) []*gatewayv1.HTTPRoute {
	s.httpRouteMutex.RLock()
	defer s.httpRouteMutex.RUnlock()

	var result []*gatewayv1.HTTPRoute
	if routeSet, exists := s.gatewayRoutes[gatewayKey]; exists {
		for routeKey := range routeSet {
			if hr, ok := s.httpRoutes[routeKey]; ok {
				result = append(result, hr)
			}
		}
	}
	return result
}
