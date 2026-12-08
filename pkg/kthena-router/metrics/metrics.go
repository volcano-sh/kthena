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

package metrics

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	// Label names
	LabelModel         = "model"
	LabelPath          = "path"
	LabelStatusCode    = "status_code"
	LabelErrorType     = "error_type"
	LabelTokenType     = "token_type"
	LabelPlugin        = "plugin"
	LabelType          = "type"
	LabelLimitType     = "limit_type"
	LabelModelRoute    = "model_route"
	LabelModelServer   = "model_server"
	LabelBackendType   = "backend_type"
	LabelBackendName   = "backend_name"
	LabelUpstreamModel = "upstream_model"
	LabelEngine        = "engine"
	LabelUserID        = "user_id"
	LabelStage         = "stage"
	LabelField         = "field"
	LabelScope         = "scope"
	LabelResult        = "result"

	UnknownModel            = "unknown"
	UnknownPath             = "other"
	FairnessAggregateUserID = "_all"

	// kvcache-aware error stage values
	StageTokenize = "tokenize"

	// Scheduler chain build scopes and results.
	ChainScopeProfile = "profile"
	ChainScopeGlobal  = "global"
	ChainBuildSuccess = "success"
	ChainBuildFailure = "failure"
	StageRedis        = "redis"

	// Token type values
	TokenTypeInput  = "input"
	TokenTypeOutput = "output"

	// Plugin type values
	PluginTypeFilter = "filter"
	PluginTypeScore  = "score"

	// Limit type values
	LimitTypeInputTokens  = "input_tokens"
	LimitTypeOutputTokens = "output_tokens"
	LimitTypeRequests     = "requests"

	// Backend type values
	BackendTypeNone             = "none"
	BackendTypeModelServer      = "model_server"
	BackendTypeExternalProvider = "external_provider"
	BackendTypeInferencePool    = "inference_pool"
	BackendTypeUnresolved       = "unresolved"
	DestinationLabelValueNone   = "none"
)

// DestinationLabels identifies the backend selected for a routed request.
// Keeping the four labels together prevents callers from accidentally mixing
// values when recording different metric families for the same destination.
type DestinationLabels struct {
	ModelRoute    string
	BackendType   string
	BackendName   string
	UpstreamModel string
}

// Metrics holds all Prometheus metrics for the kthena-router
type Metrics struct {
	// Request counters
	RequestsTotal prometheus.CounterVec

	// Request duration histograms
	RequestDuration        prometheus.HistogramVec
	RequestPrefillDuration prometheus.HistogramVec
	RequestDecodeDuration  prometheus.HistogramVec

	// Token metrics
	TokensTotal prometheus.CounterVec

	// Scheduler plugin duration metrics
	SchedulerPluginDuration prometheus.HistogramVec

	// Rate limiting metrics
	RateLimitExceeded prometheus.CounterVec

	// Request and scheduling metrics.
	// activeRequests is the source of truth (inc/dec, shutdown drain count).
	// ActiveRequests is the Prometheus GaugeFunc that reads activeRequests on scrape.
	activeRequests           atomic.Int64
	ActiveRequests           prometheus.GaugeFunc
	ActiveDownstreamRequests prometheus.GaugeVec
	ActiveUpstreamRequests   prometheus.GaugeVec
	FairnessQueueSize        prometheus.GaugeVec
	FairnessQueueDuration    prometheus.HistogramVec

	// Fairness queue detailed metrics
	FairnessQueueCancelledTotal       prometheus.CounterVec
	FairnessQueueDequeueTotal         prometheus.CounterVec
	FairnessQueueInflight             prometheus.GaugeVec
	FairnessQueuePriorityRefreshTotal prometheus.CounterVec
	FairnessQueueHeapRebuildTotal     prometheus.CounterVec

	// Tokenizer unsupported engine metrics
	TokenizerUnsupportedEngineTotal prometheus.CounterVec

	// Scheduler chain build metrics
	SchedulerChainBuildsTotal prometheus.CounterVec

	// Access log metrics
	AccessLogClaimMissingTotal prometheus.CounterVec

	// prefix-cache score plugin metrics
	PrefixCacheMatchRatio     prometheus.HistogramVec
	PrefixCacheEvictionsTotal prometheus.CounterVec
	PrefixCacheEntries        prometheus.GaugeFunc
	prefixCacheProvidersMu    sync.Mutex
	prefixCacheProviders      map[uint64]func() float64
	nextPrefixCacheProviderID atomic.Uint64

	// kvcache-aware score plugin metrics
	KVCacheMatchRatio       prometheus.HistogramVec
	KVCacheRedisDuration    prometheus.HistogramVec
	KVCacheTokenizeDuration prometheus.HistogramVec
	KVCacheErrorsTotal      prometheus.CounterVec

	// Session boost queue metrics
	SessionBoostQueueSize           prometheus.GaugeVec
	SessionBoostQueueDuration       prometheus.HistogramVec
	SessionBoostQueueCancelledTotal prometheus.CounterVec
	SessionBoostQueueDequeueTotal   prometheus.CounterVec
	SessionBoostQueueInflight       prometheus.GaugeVec
}

// NewMetrics creates a new Metrics instance with all Prometheus metrics registered
func NewMetrics() *Metrics {
	m := &Metrics{
		RequestsTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_requests_total",
				Help: "Total number of HTTP requests processed by the router",
			},
			[]string{LabelModel, LabelPath, LabelStatusCode, LabelErrorType, LabelModelRoute, LabelBackendType, LabelBackendName, LabelUpstreamModel},
		),

		RequestDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_request_duration_seconds",
				Help:    "End-to-end request processing latency distribution for all requests",
				Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
			},
			[]string{LabelModel, LabelPath, LabelStatusCode, LabelModelRoute, LabelBackendType, LabelBackendName, LabelUpstreamModel},
		),

		RequestPrefillDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_request_prefill_duration_seconds",
				Help:    "Prefill phase processing latency distribution for PD-disaggregated requests",
				Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
			},
			[]string{LabelModel, LabelPath, LabelStatusCode},
		),

		RequestDecodeDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_request_decode_duration_seconds",
				Help:    "Decode phase processing latency distribution for PD-disaggregated requests",
				Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
			},
			[]string{LabelModel, LabelPath, LabelStatusCode},
		),

		TokensTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_tokens_total",
				Help: "Total tokens processed/generated",
			},
			[]string{LabelModel, LabelPath, LabelTokenType, LabelModelRoute, LabelBackendType, LabelBackendName, LabelUpstreamModel},
		),

		SchedulerPluginDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_scheduler_plugin_duration_seconds",
				Help:    "Processing time per scheduler plugin",
				Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5},
			},
			[]string{LabelModel, LabelPlugin, LabelType},
		),

		RateLimitExceeded: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_rate_limit_exceeded_total",
				Help: "Number of requests rejected due to rate limiting",
			},
			[]string{LabelModel, LabelLimitType, LabelPath},
		),

		ActiveDownstreamRequests: *promauto.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kthena_router_active_downstream_requests",
				Help: "Current number of active downstream requests (from clients to router)",
			},
			[]string{LabelModel},
		),

		ActiveUpstreamRequests: *promauto.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kthena_router_active_upstream_requests",
				Help: "Current number of active upstream requests (from router to upstream backends)",
			},
			[]string{LabelModelServer, LabelModelRoute, LabelBackendType, LabelBackendName, LabelUpstreamModel},
		),

		FairnessQueueSize: *promauto.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kthena_router_fairness_queue_size",
				Help: "Current fairness queue size for pending requests, aggregated across users",
			},
			[]string{LabelModel, LabelUserID},
		),

		FairnessQueueDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_fairness_queue_duration_seconds",
				Help:    "Time requests spend in fairness queue before processing, aggregated across users",
				Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
			},
			[]string{LabelModel, LabelUserID},
		),

		FairnessQueueCancelledTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_fairness_queue_cancelled_total",
				Help: "Total number of requests cancelled or timed out while in fairness queue, aggregated across users",
			},
			[]string{LabelModel, LabelUserID},
		),

		FairnessQueueDequeueTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_fairness_queue_dequeue_total",
				Help: "Total number of requests successfully dequeued from fairness queue, aggregated across users",
			},
			[]string{LabelModel, LabelUserID},
		),

		FairnessQueueInflight: *promauto.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kthena_router_fairness_queue_inflight",
				Help: "Current number of in-flight requests gated by fairness queue semaphore",
			},
			[]string{LabelModel},
		),

		FairnessQueuePriorityRefreshTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_fairness_queue_priority_refresh_total",
				Help: "Total number of dequeue-time priority refresh-and-reinsert operations",
			},
			[]string{LabelModel},
		),

		FairnessQueueHeapRebuildTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_fairness_queue_heap_rebuild_total",
				Help: "Total number of full heap rebuild operations due to priority drift",
			},
			[]string{LabelModel},
		),

		TokenizerUnsupportedEngineTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_tokenizer_unsupported_engine_total",
				Help: "Number of tokenizer lookups where no pod had a supported inference engine",
			},
			[]string{LabelModel, LabelEngine},
		),

		SchedulerChainBuildsTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_scheduler_chain_builds_total",
				Help: "Total number of scheduler plugin chain builds attempted, per scope (profile or global) and outcome",
			},
			[]string{LabelScope, LabelResult},
		),

		AccessLogClaimMissingTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_access_log_claim_missing_total",
				Help: "Number of requests with a validated JWT whose access log entry omits a configured claim field because the token has no usable value for the claim",
			},
			[]string{LabelField},
		),

		PrefixCacheMatchRatio: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_prefix_cache_match_ratio",
				Help:    "Fraction of the prompt's blocks the best-matching candidate pod had already cached, per prefix-cache match attempt (0 = miss)",
				Buckets: []float64{0, 0.1, 0.25, 0.5, 0.75, 0.9, 0.95, 0.99, 1.0},
			},
			[]string{LabelModel},
		),

		PrefixCacheEvictionsTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_prefix_cache_evictions_total",
				Help: "Number of (prefix block, pod) entries evicted from a per-pod cache when it reached capacity; excludes entries removed when a pod is deleted",
			},
			[]string{LabelModel},
		),

		KVCacheMatchRatio: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_kvcache_aware_match_ratio",
				Help:    "Fraction of the prompt's blocks whose KV cache the best-matching candidate pod already held, per kvcache-aware match attempt (0 = miss)",
				Buckets: []float64{0, 0.1, 0.25, 0.5, 0.75, 0.9, 0.95, 0.99, 1.0},
			},
			[]string{LabelModel},
		),

		KVCacheRedisDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_kvcache_aware_redis_duration_seconds",
				Help:    "Time spent in the batched Redis lookup during a kvcache-aware match attempt",
				Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5},
			},
			[]string{LabelModel},
		),

		KVCacheTokenizeDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_kvcache_aware_tokenize_duration_seconds",
				Help:    "Time spent tokenizing the prompt during a kvcache-aware match attempt",
				Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5},
			},
			[]string{LabelModel},
		),

		KVCacheErrorsTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_kvcache_aware_errors_total",
				Help: "Number of kvcache-aware match attempts aborted by an error, labelled by failing stage (tokenize or redis)",
			},
			[]string{LabelModel, LabelStage},
		),

		SessionBoostQueueSize: *promauto.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kthena_router_session_boost_queue_size",
				Help: "Current session boost queue size for pending requests",
			},
			[]string{LabelModel},
		),

		SessionBoostQueueDuration: *promauto.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "kthena_router_session_boost_queue_duration_seconds",
				Help:    "Time requests spend in session boost queue before processing",
				Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
			},
			[]string{LabelModel},
		),

		SessionBoostQueueCancelledTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_session_boost_queue_cancelled_total",
				Help: "Total number of requests cancelled or timed out while in session boost queue",
			},
			[]string{LabelModel},
		),

		SessionBoostQueueDequeueTotal: *promauto.NewCounterVec(
			prometheus.CounterOpts{
				Name: "kthena_router_session_boost_queue_dequeue_total",
				Help: "Total number of requests successfully dequeued from session boost queue",
			},
			[]string{LabelModel},
		),

		SessionBoostQueueInflight: *promauto.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kthena_router_session_boost_queue_inflight",
				Help: "Current number of in-flight requests gated by session boost queue",
			},
			[]string{LabelModel},
		),
	}

	m.ActiveRequests = promauto.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "kthena_router_active_requests",
			Help: "Current number of active requests being handled by the router",
		},
		func() float64 {
			return float64(m.activeRequests.Load())
		},
	)

	m.prefixCacheProviders = make(map[uint64]func() float64)
	m.PrefixCacheEntries = promauto.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "kthena_router_prefix_cache_entries",
			Help: "Total prefix-cache occupancy: number of (prefix block, pod) entries currently stored across all pods; a block cached on N pods is counted N times (once per pod)",
		},
		m.sumPrefixCacheEntries,
	)

	return m
}

// RegisterPrefixCacheEntriesProvider registers a provider whose value is
// summed into the prefix_cache_entries gauge at scrape time. Multiple
// prefix-cache plugin instances live at once (one per SchedulerProfile
// chain), so providers accumulate instead of overwriting. The returned
// function unregisters it; callers must invoke it when their store is closed.
func (m *Metrics) RegisterPrefixCacheEntriesProvider(provider func() float64) (unregister func()) {
	m.prefixCacheProvidersMu.Lock()
	defer m.prefixCacheProvidersMu.Unlock()
	id := m.nextPrefixCacheProviderID.Add(1)
	m.prefixCacheProviders[id] = provider
	return func() {
		m.prefixCacheProvidersMu.Lock()
		defer m.prefixCacheProvidersMu.Unlock()
		delete(m.prefixCacheProviders, id)
	}
}

// sumPrefixCacheEntries sums all registered providers at scrape time. The
// providers are invoked after releasing the map lock: a provider walks its
// plugin's LRU state, and holding the lock through that would stall
// registration/unregistration for the whole scrape.
func (m *Metrics) sumPrefixCacheEntries() float64 {
	m.prefixCacheProvidersMu.Lock()
	providers := make([]func() float64, 0, len(m.prefixCacheProviders))
	for _, provider := range m.prefixCacheProviders {
		providers = append(providers, provider)
	}
	m.prefixCacheProvidersMu.Unlock()
	var sum float64
	for _, provider := range providers {
		sum += provider()
	}
	return sum
}

func (m *Metrics) RecordPrefixCacheMatchRatio(model string, ratio float64) {
	m.PrefixCacheMatchRatio.WithLabelValues(model).Observe(ratio)
}

func (m *Metrics) RecordPrefixCacheEviction(model string) {
	m.PrefixCacheEvictionsTotal.WithLabelValues(model).Inc()
}

func (m *Metrics) RecordKVCacheMatchRatio(model string, ratio float64) {
	m.KVCacheMatchRatio.WithLabelValues(model).Observe(ratio)
}

func (m *Metrics) RecordKVCacheRedisDuration(model string, duration time.Duration) {
	m.KVCacheRedisDuration.WithLabelValues(model).Observe(duration.Seconds())
}

func (m *Metrics) RecordKVCacheTokenizeDuration(model string, duration time.Duration) {
	m.KVCacheTokenizeDuration.WithLabelValues(model).Observe(duration.Seconds())
}

func (m *Metrics) RecordKVCacheError(model, stage string) {
	m.KVCacheErrorsTotal.WithLabelValues(model, stage).Inc()
}

// RecordRequest records a completed request with all relevant metrics
func (m *Metrics) RecordRequest(model, path, statusCode, errorType string, duration time.Duration) {
	m.RecordRequestForDestination(model, path, statusCode, errorType, DestinationLabels{}, duration)
}

// RecordRequestForDestination records a completed request with backend destination labels.
func (m *Metrics) RecordRequestForDestination(
	model, path, statusCode, errorType string,
	destination DestinationLabels,
	duration time.Duration,
) {
	destination = destination.normalized()
	m.RequestsTotal.WithLabelValues(
		model,
		path,
		statusCode,
		errorType,
		destination.ModelRoute,
		destination.BackendType,
		destination.BackendName,
		destination.UpstreamModel,
	).Inc()
	m.RequestDuration.WithLabelValues(
		model,
		path,
		statusCode,
		destination.ModelRoute,
		destination.BackendType,
		destination.BackendName,
		destination.UpstreamModel,
	).Observe(duration.Seconds())
}

// RecordPrefillDuration records prefill phase duration for PD-disaggregated requests
func (m *Metrics) RecordPrefillDuration(model, path, statusCode string, duration time.Duration) {
	m.RequestPrefillDuration.WithLabelValues(model, path, statusCode).Observe(duration.Seconds())
}

// RecordDecodeDuration records decode phase duration for PD-disaggregated requests
func (m *Metrics) RecordDecodeDuration(model, path, statusCode string, duration time.Duration) {
	m.RequestDecodeDuration.WithLabelValues(model, path, statusCode).Observe(duration.Seconds())
}

// RecordTokens records input and output token counts
func (m *Metrics) RecordTokens(model, path string, inputTokens, outputTokens int) {
	m.RecordTokensForDestination(model, path, DestinationLabels{}, inputTokens, outputTokens)
}

// RecordTokensForDestination records input and output token counts with backend destination labels.
func (m *Metrics) RecordTokensForDestination(
	model, path string,
	destination DestinationLabels,
	inputTokens, outputTokens int,
) {
	destination = destination.normalized()
	if inputTokens > 0 {
		m.TokensTotal.WithLabelValues(
			model,
			path,
			TokenTypeInput,
			destination.ModelRoute,
			destination.BackendType,
			destination.BackendName,
			destination.UpstreamModel,
		).Add(float64(inputTokens))
	}
	if outputTokens > 0 {
		m.TokensTotal.WithLabelValues(
			model,
			path,
			TokenTypeOutput,
			destination.ModelRoute,
			destination.BackendType,
			destination.BackendName,
			destination.UpstreamModel,
		).Add(float64(outputTokens))
	}
}

// RecordRateLimitExceeded records when a request is rejected due to rate limiting
func (m *Metrics) RecordRateLimitExceeded(model, limitType, path string) {
	m.RateLimitExceeded.WithLabelValues(model, limitType, path).Inc()
}

// RecordSchedulerChainBuild records the outcome of a scheduler plugin chain
// build attempt (success or failure) in the given scope (profile or global).
func (m *Metrics) RecordSchedulerChainBuild(scope, result string) {
	m.SchedulerChainBuildsTotal.WithLabelValues(scope, result).Inc()
}

// RecordSchedulerPluginDuration records the processing time for a specific scheduler plugin
func (m *Metrics) RecordSchedulerPluginDuration(model, pluginName, pluginType string, duration time.Duration) {
	m.SchedulerPluginDuration.WithLabelValues(model, pluginName, pluginType).Observe(duration.Seconds())
}

// SetActiveRequests sets the current number of active router requests.
func (m *Metrics) SetActiveRequests(count float64) {
	m.activeRequests.Store(int64(count))
}

// IncActiveRequests increments the active request count by 1.
func (m *Metrics) IncActiveRequests() {
	m.activeRequests.Add(1)
}

// DecActiveRequests decrements the active request count by 1.
func (m *Metrics) DecActiveRequests() {
	m.activeRequests.Add(-1)
}

// ActiveRequestsCount returns the current value of the active requests atomic counter.
func (m *Metrics) ActiveRequestsCount() int64 {
	return m.activeRequests.Load()
}

// SetActiveDownstreamRequests sets the current number of active downstream requests
func (m *Metrics) SetActiveDownstreamRequests(model string, count float64) {
	m.ActiveDownstreamRequests.WithLabelValues(model).Set(count)
}

// SetActiveUpstreamRequests sets the current number of active upstream requests
func (m *Metrics) SetActiveUpstreamRequests(modelServer, modelRoute string, count float64) {
	m.SetActiveUpstreamRequestsForDestination(DestinationLabels{
		ModelRoute:  modelRoute,
		BackendType: BackendTypeModelServer,
		BackendName: modelServer,
	}, count)
}

// SetActiveUpstreamRequestsForDestination sets active upstream requests with backend destination labels.
func (m *Metrics) SetActiveUpstreamRequestsForDestination(destination DestinationLabels, count float64) {
	destination = destination.normalized()
	modelServer := activeUpstreamModelServerLabel(destination)
	m.ActiveUpstreamRequests.WithLabelValues(
		modelServer,
		destination.ModelRoute,
		destination.BackendType,
		destination.BackendName,
		destination.UpstreamModel,
	).Set(count)
}

// IncActiveDownstreamRequests increments the active downstream requests counter
func (m *Metrics) IncActiveDownstreamRequests(model string) {
	m.ActiveDownstreamRequests.WithLabelValues(model).Inc()
}

// DecActiveDownstreamRequests decrements the active downstream requests counter
func (m *Metrics) DecActiveDownstreamRequests(model string) {
	m.ActiveDownstreamRequests.WithLabelValues(model).Dec()
}

// IncActiveUpstreamRequests increments the active upstream requests counter
func (m *Metrics) IncActiveUpstreamRequests(modelServer, modelRoute string) {
	m.IncActiveUpstreamRequestsForDestination(DestinationLabels{
		ModelRoute:  modelRoute,
		BackendType: BackendTypeModelServer,
		BackendName: modelServer,
	})
}

// IncActiveUpstreamRequestsForDestination increments active upstream requests with backend destination labels.
func (m *Metrics) IncActiveUpstreamRequestsForDestination(destination DestinationLabels) {
	destination = destination.normalized()
	modelServer := activeUpstreamModelServerLabel(destination)
	m.ActiveUpstreamRequests.WithLabelValues(
		modelServer,
		destination.ModelRoute,
		destination.BackendType,
		destination.BackendName,
		destination.UpstreamModel,
	).Inc()
}

// DecActiveUpstreamRequests decrements the active upstream requests counter
func (m *Metrics) DecActiveUpstreamRequests(modelServer, modelRoute string) {
	m.DecActiveUpstreamRequestsForDestination(DestinationLabels{
		ModelRoute:  modelRoute,
		BackendType: BackendTypeModelServer,
		BackendName: modelServer,
	})
}

// DecActiveUpstreamRequestsForDestination decrements active upstream requests with backend destination labels.
func (m *Metrics) DecActiveUpstreamRequestsForDestination(destination DestinationLabels) {
	destination = destination.normalized()
	modelServer := activeUpstreamModelServerLabel(destination)
	m.ActiveUpstreamRequests.WithLabelValues(
		modelServer,
		destination.ModelRoute,
		destination.BackendType,
		destination.BackendName,
		destination.UpstreamModel,
	).Dec()
}

// IncFairnessQueueSize increments the fairness queue size. Raw user identifiers
// are deliberately collapsed into one bounded label value.
func (m *Metrics) IncFairnessQueueSize(model, _ string) {
	m.FairnessQueueSize.WithLabelValues(model, FairnessAggregateUserID).Inc()
}

// DecFairnessQueueSize decrements the fairness queue size
func (m *Metrics) DecFairnessQueueSize(model, _ string) {
	m.FairnessQueueSize.WithLabelValues(model, FairnessAggregateUserID).Dec()
}

// SetFairnessQueueSize sets the current fairness queue size
func (m *Metrics) SetFairnessQueueSize(model, _ string, size float64) {
	m.FairnessQueueSize.WithLabelValues(model, FairnessAggregateUserID).Set(size)
}

// RecordFairnessQueueDuration records the time a request spent in fairness queue
func (m *Metrics) RecordFairnessQueueDuration(model, _ string, duration time.Duration) {
	m.FairnessQueueDuration.WithLabelValues(model, FairnessAggregateUserID).Observe(duration.Seconds())
}

// IncFairnessQueueCancelled increments the fairness queue cancelled counter
func (m *Metrics) IncFairnessQueueCancelled(model, _ string) {
	m.FairnessQueueCancelledTotal.WithLabelValues(model, FairnessAggregateUserID).Inc()
}

// IncFairnessQueueDequeue increments the fairness queue dequeue counter
func (m *Metrics) IncFairnessQueueDequeue(model, _ string) {
	m.FairnessQueueDequeueTotal.WithLabelValues(model, FairnessAggregateUserID).Inc()
}

// IncFairnessQueueInflight increments the fairness queue inflight gauge
func (m *Metrics) IncFairnessQueueInflight(model string) {
	m.FairnessQueueInflight.WithLabelValues(model).Inc()
}

// DecFairnessQueueInflight decrements the fairness queue inflight gauge
func (m *Metrics) DecFairnessQueueInflight(model string) {
	m.FairnessQueueInflight.WithLabelValues(model).Dec()
}

// IncFairnessQueuePriorityRefresh increments the priority refresh counter
func (m *Metrics) IncFairnessQueuePriorityRefresh(model string) {
	m.FairnessQueuePriorityRefreshTotal.WithLabelValues(model).Inc()
}

// RecordTokenizerUnsupportedEngine records a tokenizer failure due to an unsupported inference engine
func (m *Metrics) RecordTokenizerUnsupportedEngine(model, engine string) {
	m.TokenizerUnsupportedEngineTotal.WithLabelValues(model, engine).Inc()
}

// RecordAccessLogClaimMissing records that a request with a validated JWT has
// no usable value for the claim behind the configured claim field field.
func (m *Metrics) RecordAccessLogClaimMissing(field string) {
	m.AccessLogClaimMissingTotal.WithLabelValues(field).Inc()
}

// IncFairnessQueueHeapRebuild increments the heap rebuild counter
func (m *Metrics) IncFairnessQueueHeapRebuild(model string) {
	m.FairnessQueueHeapRebuildTotal.WithLabelValues(model).Inc()
}

// IncSessionBoostQueueSize increments the session boost queue size
func (m *Metrics) IncSessionBoostQueueSize(model string) {
	m.SessionBoostQueueSize.WithLabelValues(model).Inc()
}

// DecSessionBoostQueueSize decrements the session boost queue size
func (m *Metrics) DecSessionBoostQueueSize(model string) {
	m.SessionBoostQueueSize.WithLabelValues(model).Dec()
}

// RecordSessionBoostQueueDuration records the time a request spent in session boost queue
func (m *Metrics) RecordSessionBoostQueueDuration(model string, duration time.Duration) {
	m.SessionBoostQueueDuration.WithLabelValues(model).Observe(duration.Seconds())
}

// IncSessionBoostQueueCancelled increments the session boost queue cancelled counter
func (m *Metrics) IncSessionBoostQueueCancelled(model string) {
	m.SessionBoostQueueCancelledTotal.WithLabelValues(model).Inc()
}

// IncSessionBoostQueueDequeue increments the session boost queue dequeue counter
func (m *Metrics) IncSessionBoostQueueDequeue(model string) {
	m.SessionBoostQueueDequeueTotal.WithLabelValues(model).Inc()
}

// IncSessionBoostQueueInflight increments the session boost queue inflight gauge
func (m *Metrics) IncSessionBoostQueueInflight(model string) {
	m.SessionBoostQueueInflight.WithLabelValues(model).Inc()
}

// DecSessionBoostQueueInflight decrements the session boost queue inflight gauge
func (m *Metrics) DecSessionBoostQueueInflight(model string) {
	m.SessionBoostQueueInflight.WithLabelValues(model).Dec()
}

// RequestMetricsRecorder is a helper struct to record detailed metrics for individual requests
type RequestMetricsRecorder struct {
	metrics            *Metrics
	model              string
	path               string
	destination        DestinationLabels
	destinationBound   bool
	pendingInputTokens int
	startTime          time.Time
	prefillStartTime   *time.Time
	decodeStartTime    *time.Time
}

// NewRequestMetricsRecorder creates a new recorder for a specific request
func NewRequestMetricsRecorder(metrics *Metrics, model, path string) *RequestMetricsRecorder {
	return &RequestMetricsRecorder{
		metrics:   metrics,
		model:     model,
		path:      path,
		startTime: time.Now(),
	}
}

// SetPathLabel replaces the `path` label used for this request's metrics.
// Routing happens after the recorder is created, so the router sets the final
// value once the route that serves the request is known. It must be called
// before BindDestination so tokens buffered while routing are attributed to the
// same path.
func (r *RequestMetricsRecorder) SetPathLabel(path string) {
	if path != "" {
		r.path = path
	}
}

// BindDestination sets backend labels for request-scoped metrics and flushes
// input tokens that were measured before routing selected a backend.
func (r *RequestMetricsRecorder) BindDestination(destination DestinationLabels) {
	r.destination = destination.normalized()
	r.destinationBound = true
	if r.pendingInputTokens > 0 {
		r.metrics.RecordTokensForDestination(r.model, r.path, r.destination, r.pendingInputTokens, 0)
		r.pendingInputTokens = 0
	}
}

// RecordInputTokens records input token usage for this request
func (r *RequestMetricsRecorder) RecordInputTokens(tokens int) {
	if tokens <= 0 {
		return
	}
	if !r.destinationBound {
		r.pendingInputTokens += tokens
		return
	}
	r.metrics.RecordTokensForDestination(r.model, r.path, r.destination, tokens, 0)
}

// RecordOutputTokens records output token usage for this request
func (r *RequestMetricsRecorder) RecordOutputTokens(tokens int) {
	if tokens <= 0 {
		return
	}
	r.metrics.RecordTokensForDestination(r.model, r.path, r.destination, 0, tokens)
}

// RecordRateLimitExceeded records when rate limiting is applied
func (r *RequestMetricsRecorder) RecordRateLimitExceeded(limitType string) {
	r.metrics.RecordRateLimitExceeded(r.model, limitType, r.path)
}

// StartPrefillPhase marks the start of prefill phase for PD-disaggregated requests
func (r *RequestMetricsRecorder) StartPrefillPhase() {
	now := time.Now()
	r.prefillStartTime = &now
}

// FinishPrefillPhase marks the end of prefill phase and records duration
func (r *RequestMetricsRecorder) FinishPrefillPhase(statusCode string) {
	if r.prefillStartTime != nil {
		duration := time.Since(*r.prefillStartTime)
		r.metrics.RecordPrefillDuration(r.model, r.path, statusCode, duration)
	}
}

// StartDecodePhase marks the start of decode phase for PD-disaggregated requests
func (r *RequestMetricsRecorder) StartDecodePhase() {
	now := time.Now()
	r.decodeStartTime = &now
}

// FinishDecodePhase marks the end of decode phase and records duration
func (r *RequestMetricsRecorder) FinishDecodePhase(statusCode string) {
	if r.decodeStartTime != nil {
		duration := time.Since(*r.decodeStartTime)
		r.metrics.RecordDecodeDuration(r.model, r.path, statusCode, duration)
	}
}

// Finish completes the request recording with final status
func (r *RequestMetricsRecorder) Finish(statusCode, errorType string) {
	if !r.destinationBound && r.pendingInputTokens > 0 {
		r.metrics.RecordTokensForDestination(r.model, r.path, DestinationLabels{}, r.pendingInputTokens, 0)
		r.pendingInputTokens = 0
	}
	duration := time.Since(r.startTime)
	r.metrics.RecordRequestForDestination(r.model, r.path, statusCode, errorType, r.destination, duration)
}

// RecordSchedulerPluginDuration records the execution time for a scheduler plugin
func (r *RequestMetricsRecorder) RecordSchedulerPluginDuration(pluginName, pluginType string, duration time.Duration) {
	r.metrics.RecordSchedulerPluginDuration(r.model, pluginName, pluginType, duration)
}

// RecordFairnessQueueDuration records the time spent in fairness queue
func (r *RequestMetricsRecorder) RecordFairnessQueueDuration(userID string, duration time.Duration) {
	r.metrics.RecordFairnessQueueDuration(r.model, userID, duration)
}

func (r *RequestMetricsRecorder) RecordPrefixCacheMatchRatio(ratio float64) {
	r.metrics.RecordPrefixCacheMatchRatio(r.model, ratio)
}

func (r *RequestMetricsRecorder) RecordKVCacheMatchRatio(ratio float64) {
	r.metrics.RecordKVCacheMatchRatio(r.model, ratio)
}

func (r *RequestMetricsRecorder) RecordKVCacheRedisDuration(duration time.Duration) {
	r.metrics.RecordKVCacheRedisDuration(r.model, duration)
}

func (r *RequestMetricsRecorder) RecordKVCacheTokenizeDuration(duration time.Duration) {
	r.metrics.RecordKVCacheTokenizeDuration(r.model, duration)
}

func (r *RequestMetricsRecorder) RecordKVCacheError(stage string) {
	r.metrics.RecordKVCacheError(r.model, stage)
}

// IncActiveUpstreamRequests increments the active upstream requests counter for this request
func (r *RequestMetricsRecorder) IncActiveUpstreamRequests() {
	if r.destinationBound {
		r.metrics.IncActiveUpstreamRequestsForDestination(r.destination)
	}
}

// DecActiveUpstreamRequests decrements the active upstream requests counter for this request
func (r *RequestMetricsRecorder) DecActiveUpstreamRequests() {
	if r.destinationBound {
		r.metrics.DecActiveUpstreamRequestsForDestination(r.destination)
	}
}

// Global metrics instance
var DefaultMetrics = NewMetrics()

func (destination DestinationLabels) normalized() DestinationLabels {
	if destination.ModelRoute == "" {
		destination.ModelRoute = DestinationLabelValueNone
	}
	if destination.BackendType == "" {
		destination.BackendType = BackendTypeUnresolved
	}
	if destination.BackendName == "" {
		destination.BackendName = DestinationLabelValueNone
	}
	if destination.UpstreamModel == "" {
		destination.UpstreamModel = DestinationLabelValueNone
	}
	return destination
}

func activeUpstreamModelServerLabel(destination DestinationLabels) string {
	if destination.BackendType == BackendTypeModelServer {
		return destination.BackendName
	}
	return DestinationLabelValueNone
}
