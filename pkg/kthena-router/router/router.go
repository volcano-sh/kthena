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

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/accesslog"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/connectors"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/filters/auth"
	"github.com/volcano-sh/kthena/pkg/kthena-router/filters/ratelimit"
	"github.com/volcano-sh/kthena/pkg/kthena-router/filters/tokenizer"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/providers"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
	"github.com/volcano-sh/kthena/pkg/kthena-router/sessionsticky"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

const (
	// Context keys for gin context
	GatewayKey             = "gatewayKey"
	GatewayListenerNameKey = "gatewayListenerName"
	GatewayListenerPortKey = "gatewayListenerPort"
	PromptKey              = "promptKey" // store parsed ChatMessage, which will be reused

	successfulRequestFinishReason = "successful_request"
	failedRequestFinishReason     = "request_failed"
	clientCancelledFinishReason   = "client_cancelled"
	clientCancelledStatusCode     = 499
	serverShutdownFinishReason    = "server_shutdown"
)

// ErrForcedDrain identifies cancellation caused by the router forcibly
// closing active requests after the graceful-drain timeout.
var ErrForcedDrain = errors.New("router forced drain timeout")

type requestContextCancellationError struct {
	err error
}

func (e *requestContextCancellationError) Error() string {
	return e.err.Error()
}

func (e *requestContextCancellationError) Unwrap() error {
	return e.err
}

func markRequestContextCancellation(err error) error {
	if errors.Is(err, context.Canceled) {
		return &requestContextCancellationError{err: err}
	}
	return err
}

func classifyRequestContextCancellation(c *gin.Context, requestErr error) {
	if errors.Is(context.Cause(c.Request.Context()), ErrForcedDrain) {
		klog.V(4).Infof(
			"request cancelled by forced drain reqID: %s: %v",
			c.Request.Header.Get("x-request-id"),
			requestErr,
		)

		c.Set("finishReason", serverShutdownFinishReason)
		if !c.Writer.Written() {
			c.Status(http.StatusServiceUnavailable)
		}
		accesslog.SetError(c, serverShutdownFinishReason, requestErr.Error())
		accesslog.SetErrorOrigin(c, "router")
		return
	}

	klog.V(4).Infof(
		"client request cancelled reqID: %s: %v",
		c.Request.Header.Get("x-request-id"),
		requestErr,
	)

	c.Set("finishReason", clientCancelledFinishReason)
	if !c.Writer.Written() {
		c.Status(clientCancelledStatusCode)
	}
	accesslog.SetError(c, clientCancelledFinishReason, requestErr.Error())
	accesslog.SetErrorOrigin(c, "client")
}

func markClientRequestCancellation(c *gin.Context) error {
	requestErr := c.Request.Context().Err()
	if !errors.Is(requestErr, context.Canceled) {
		return nil
	}

	return markRequestContextCancellation(requestErr)
}

// renderableAPIs maps the paths of the APIs the engine can render a prompt of
// to those APIs.
var renderableAPIs = map[string]common.API{
	"/v1/chat/completions": common.APIChatCompletions,
	"/v1/responses":        common.APIResponses,
	"/v1/messages":         common.APIMessages,
}

func requestFinishReason(c *gin.Context) string {
	if reason, exists := c.Get("finishReason"); exists {
		if value, ok := reason.(string); ok && value != "" {
			return value
		}
	}
	if c.Writer.Status() >= http.StatusBadRequest {
		return failedRequestFinishReason
	}
	return successfulRequestFinishReason
}

func getEnvBool(key string, fallback bool) bool {
	if value, ok := os.LookupEnv(key); ok {
		if boolValue, err := strconv.ParseBool(value); err == nil {
			return boolValue
		}
	}
	return fallback
}

// EnableFairnessScheduling enables the router's per-model user-fairness queue,
// which orders requests by each user's recent token usage. EnableSessionBoost
// enables session-aware boosting to maximize prefix cache reuse. The two are
// mutually exclusive scheduling strategies; enable at most one.
var EnableFairnessScheduling = getEnvBool("ENABLE_FAIRNESS_SCHEDULING", false)
var EnableSessionBoost = getEnvBool("ENABLE_SESSION_BOOST", false)

type Router struct {
	// apiExtension is nil unless a feature such as the batch API installs one.
	apiExtension APIExtension

	scheduler       scheduler.Scheduler
	chainManager    *scheduler.PluginChainManager
	authenticator   *auth.JWTAuthenticator
	store           datastore.Store
	loadRateLimiter *ratelimit.TokenRateLimiter
	accessLogger    accesslog.AccessLogger
	metrics         *metrics.Metrics
	tokenizer       tokenizer.Tokenizer

	// KV Connector management
	connectorFactory *connectors.Factory

	// Per-ModelServer upstream transports (nil entries fall back to shared
	// proxyTransport/upstreamTransport).
	transportRegistry *common.TransportRegistry

	// Priority queue configuration
	queueTimeout      time.Duration
	tokenWeight       float64 // Weight for token-based priority in the fairness strategy (default 1.0)
	requestNumWeight  float64 // Weight for request-count-based priority in the fairness strategy (default 0.0)
	inputTokenWeight  float64 // Weight for current-request input tokens in fairness priority (default 1.0)
	outputTokenWeight float64 // Weight for current-request requested output tokens in fairness priority (default 2.0)

	// Session-boost queue-wait timeout. A request that waits in the session-boost
	// queue longer than sessionBoostTimeout is rejected with HTTP 504 instead of
	// waiting indefinitely for backend capacity. It defaults to 30s; a non-positive
	// value disables the timeout (the request is bounded only by client disconnect).
	sessionBoostTimeout time.Duration

	sessionStickyStore sessionsticky.Store

	// includeUpstreamUsage records upstream-reported input and cached-input
	// token counts in the access log (accessLog.includeUpstreamUsage).
	includeUpstreamUsage bool

	// claimFields reads accessLog.claimFields from the validated JWT; nil when
	// no claim field is configured or none could be logged.
	claimFields *accesslog.ClaimFieldExtractor

	// watchScope limits the objects the router controllers watch; nil
	// watches the whole cluster.
	watchScope *conf.WatchScopeConfig
}

// ActiveRequestCount returns the number of requests currently being handled by the router.
func (r *Router) ActiveRequestCount() int64 {
	return r.metrics.ActiveRequestsCount()
}

func NewRouter(store datastore.Store, routerConfigPath string, transportRegistry *common.TransportRegistry) *Router {
	// User fairness and session boost are mutually exclusive scheduling strategies.
	// Enabling both is a configuration error.
	if EnableFairnessScheduling && EnableSessionBoost {
		klog.Fatalf("ENABLE_FAIRNESS_SCHEDULING and ENABLE_SESSION_BOOST are mutually exclusive; enable only one")
	}

	// Create a unified rate limiter for all models
	loadRateLimiter := ratelimit.NewTokenRateLimiter()

	// Use global metrics instance
	metricsInstance := metrics.DefaultMetrics

	// Initialize tokenizer
	tokenizerInstance := tokenizer.NewSimpleEstimateTokenizer()

	store.RegisterCallback("ModelRoute", func(data datastore.EventData) {
		switch data.EventType {
		case datastore.EventAdd, datastore.EventUpdate:
			if data.ModelRoute == nil || data.ModelRoute.Spec.RateLimit == nil {
				return
			}
			klog.Infof("add or update rate limit for model %s", data.ModelName)

			// Configure the unified rate limiter for this model
			if err := loadRateLimiter.AddOrUpdateLimiter(data.ModelName, data.ModelRoute.Spec.RateLimit); err != nil {
				klog.Errorf("failed to configure rate limiter for model %s: %v", data.ModelName, err)
			}

		case datastore.EventDelete:
			klog.Infof("delete rate limit for model %s", data.ModelName)
			loadRateLimiter.DeleteLimiter(data.ModelName)
		}
	})

	routerConfig, err := conf.ParseRouterConfig(routerConfigPath)
	if err != nil {
		klog.Fatalf("failed to parse router config: %v", err)
	}

	chainManager, err := scheduler.NewPluginChainManager(store, routerConfig)
	if err != nil {
		klog.Fatalf("plugin chain manager: %v", err)
	}

	sessionStickyStore, err := sessionsticky.NewStore(routerConfig.SessionSticky)
	if err != nil {
		klog.Fatalf("session sticky store: %v", err)
	}

	// Initialize access logger with configuration from environment variables
	accessLogConfig := &accesslog.AccessLoggerConfig{
		Enabled: true,
		Format:  accesslog.FormatText,
		Output:  "stdout",
	}

	// Read access log configuration from environment variables
	if enabled := os.Getenv("ACCESS_LOG_ENABLED"); enabled != "" {
		if enabledBool, err := strconv.ParseBool(enabled); err == nil {
			accessLogConfig.Enabled = enabledBool
		}
	}

	if format := os.Getenv("ACCESS_LOG_FORMAT"); format != "" {
		if format == "json" {
			accessLogConfig.Format = accesslog.FormatJSON
		} else if format == "text" {
			accessLogConfig.Format = accesslog.FormatText
		}
	}

	if output := os.Getenv("ACCESS_LOG_OUTPUT"); output != "" {
		accessLogConfig.Output = output
	}

	accessLogger, err := accesslog.NewAccessLogger(accessLogConfig)
	if err != nil {
		klog.Fatalf("failed to create access logger: %v", err)
	}
	authenticator := auth.NewJWTAuthenticator(routerConfig)
	for _, note := range inactiveAccessLogOptions(routerConfig.AccessLog, accessLogConfig.Enabled, authenticator.IsEnabled()) {
		klog.Info(note)
	}
	claimFields := newClaimFieldExtractor(routerConfig.AccessLog, accessLogConfig.Enabled, authenticator.IsEnabled(),
		metricsInstance.RecordAccessLogClaimMissing)

	inputTokenWeight, outputTokenWeight := datastore.ParseFairnessTokenWeights()

	return &Router{
		store:             store,
		scheduler:         scheduler.NewScheduler(store),
		chainManager:      chainManager,
		authenticator:     authenticator,
		loadRateLimiter:   loadRateLimiter,
		accessLogger:      accessLogger,
		metrics:           metricsInstance,
		tokenizer:         tokenizerInstance,
		connectorFactory:  connectors.NewDefaultFactory(),
		transportRegistry: transportRegistry,
		queueTimeout:      parseQueueTimeout(),
		tokenWeight:       parseEnvFloat("FAIRNESS_PRIORITY_TOKEN_WEIGHT", 1.0),
		requestNumWeight:  parseEnvFloat("FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT", 0.0),
		inputTokenWeight:  inputTokenWeight,
		outputTokenWeight: outputTokenWeight,

		sessionBoostTimeout: parseSessionBoostTimeout(),
		sessionStickyStore:  sessionStickyStore,

		includeUpstreamUsage: routerConfig.AccessLog.IncludeUpstreamUsage,
		claimFields:          claimFields,
		watchScope:           routerConfig.WatchScope,
	}
}

// WatchScope returns the watchScope section of the router configuration, or
// nil when it is not configured.
func (r *Router) WatchScope() *conf.WatchScopeConfig {
	return r.watchScope
}

// inactiveAccessLogOptions explains each configured accessLog option that
// takes no effect: with access logging disabled nothing is logged, and claim
// fields are read only from a JWT the router validated, so they need JWT
// authentication.
func inactiveAccessLogOptions(cfg conf.AccessLogConfig, accessLogEnabled, jwtEnabled bool) []string {
	var notes []string
	if cfg.IncludeUpstreamUsage && !accessLogEnabled {
		notes = append(notes, "accessLog.includeUpstreamUsage is set but access logging is disabled; upstream usage is not logged")
	}
	if len(cfg.ClaimFields) > 0 {
		if !accessLogEnabled {
			notes = append(notes, "accessLog.claimFields is set but access logging is disabled; claim fields are not logged")
		}
		if !jwtEnabled {
			notes = append(notes, "accessLog.claimFields is set but JWT authentication is disabled (auth.jwksUri is empty); claim fields are not logged")
		}
	}
	return notes
}

// newClaimFieldExtractor returns the extractor for cfg.ClaimFields, or nil
// when no claim field is configured or inactiveAccessLogOptions explains why
// none can be logged; claims are then neither read nor counted as missing.
func newClaimFieldExtractor(cfg conf.AccessLogConfig, accessLogEnabled, jwtEnabled bool,
	onMissing func(field string)) *accesslog.ClaimFieldExtractor {
	if !accessLogEnabled || !jwtEnabled {
		return nil
	}
	return accesslog.NewClaimFieldExtractor(cfg.ClaimFields, onMissing)
}

// recordUpstreamUsage copies the upstream-reported input and cached-input
// token counts from usage into the access log when includeUpstreamUsage is
// set and the request is a Chat Completions or Completions request. A count
// the upstream did not report is left out of the log.
func (r *Router) recordUpstreamUsage(accessCtx *accesslog.AccessLogContext, usage providers.TokenUsage) {
	if !r.includeUpstreamUsage || !isUpstreamUsagePath(accessCtx.Path) {
		return
	}
	accessCtx.SetUpstreamUsage(
		reportedTokenCount(usage.PromptTokens, usage.PromptTokensReported),
		reportedTokenCount(usage.CachedPromptTokens, usage.CachedPromptTokensReported),
	)
}

// isUpstreamUsagePath reports whether p, the client-facing path recorded by
// the access-log middleware, is an API whose upstream usage is logged. Other
// /v1/* paths reaching a model server, such as /v1/embeddings, are parsed with
// the same OpenAI usage parser but are not covered yet.
func isUpstreamUsagePath(p string) bool {
	return p == "/v1/chat/completions" || p == "/v1/completions"
}

func reportedTokenCount(count int, reported bool) *int {
	if !reported {
		return nil
	}
	return &count
}

// PluginChainManager exposes the router's plugin chain manager for the controllers.
func (r *Router) PluginChainManager() *scheduler.PluginChainManager {
	return r.chainManager
}

const defaultQueueTimeout = 60 * time.Second

func parseQueueTimeout() time.Duration {
	if s, ok := os.LookupEnv("FAIRNESS_QUEUE_TIMEOUT"); ok {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
		klog.Warningf("Invalid FAIRNESS_QUEUE_TIMEOUT %q, using default %v", s, defaultQueueTimeout)
	}
	return defaultQueueTimeout
}

// defaultSessionBoostTimeout is the session-boost queue-wait timeout applied
// when SESSION_BOOST_TIMEOUT is not set. It is enabled by default so that a
// session-boost request does not wait indefinitely for backend capacity.
const defaultSessionBoostTimeout = 30 * time.Second

// parseSessionBoostTimeout reads the session-boost queue-wait timeout from the
// SESSION_BOOST_TIMEOUT environment variable. A request that waits in the
// session-boost queue longer than the timeout is rejected with HTTP 504. The
// timeout defaults to defaultSessionBoostTimeout (30s) when the variable is
// unset. Setting it to a non-positive duration (e.g. "0s") disables the timeout,
// in which case a session-boost request is bounded only by client disconnect. An
// invalid value falls back to the default.
func parseSessionBoostTimeout() time.Duration {
	if s, ok := os.LookupEnv("SESSION_BOOST_TIMEOUT"); ok {
		if d, err := time.ParseDuration(s); err == nil {
			// A non-positive duration explicitly disables the timeout.
			return d
		}
		klog.Warningf("Invalid SESSION_BOOST_TIMEOUT %q, using default %v", s, defaultSessionBoostTimeout)
	}
	return defaultSessionBoostTimeout
}

func parseEnvFloat(key string, fallback float64) float64 {
	if s, ok := os.LookupEnv(key); ok {
		if v, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
			return v
		}
		klog.Warningf("Invalid %s %q, using default %v", key, s, fallback)
	}
	return fallback
}

type fairnessPriorityBreakdown struct {
	historicalUsage       float64
	inputTokens           float64
	requestedOutputTokens float64
	estimatedRequestCost  float64
	finalPriority         float64
}

func validNonNegativeFinite(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func parseNonNegativeFiniteTokenCount(raw interface{}) float64 {
	switch v := raw.(type) {
	case float64:
		return validNonNegativeFinite(v)
	case float32:
		return validNonNegativeFinite(float64(v))
	case int:
		return validNonNegativeFinite(float64(v))
	case int8:
		return validNonNegativeFinite(float64(v))
	case int16:
		return validNonNegativeFinite(float64(v))
	case int32:
		return validNonNegativeFinite(float64(v))
	case int64:
		return validNonNegativeFinite(float64(v))
	case uint:
		return validNonNegativeFinite(float64(v))
	case uint8:
		return validNonNegativeFinite(float64(v))
	case uint16:
		return validNonNegativeFinite(float64(v))
	case uint32:
		return validNonNegativeFinite(float64(v))
	case uint64:
		return validNonNegativeFinite(float64(v))
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0
		}
		return validNonNegativeFinite(f)
	default:
		return 0
	}
}

// resolveRequestedOutputTokens resolves the output token budget.
// For Responses API requests (isResponses == true): max_output_tokens -> max_completion_tokens -> max_tokens -> 0.
// Otherwise: max_completion_tokens -> max_tokens -> 0.
func resolveRequestedOutputTokens(req ModelRequest, isResponses bool) float64 {
	if req == nil {
		return 0
	}
	fields := []string{"max_completion_tokens", "max_tokens"}
	if isResponses {
		fields = []string{"max_output_tokens", "max_completion_tokens", "max_tokens"}
	}
	for _, field := range fields {
		if raw, exists := req[field]; exists && raw != nil {
			return parseNonNegativeFiniteTokenCount(raw)
		}
	}
	return 0
}

func (r *Router) calculateRequestPriority(userID, modelName string, inputTokens int, modelRequest ModelRequest, isResponses bool) fairnessPriorityBreakdown {
	historicalUsage, err := datastore.CalculateFairnessPriority(r.store, userID, modelName, r.tokenWeight, r.requestNumWeight)
	if err != nil {
		klog.Warningf("failed to calculate fairness priority for user=%s model=%s: %v", userID, modelName, err)
		historicalUsage = 0
	}

	effectiveInputTokens := validNonNegativeFinite(float64(inputTokens))
	requestedOutputTokens := resolveRequestedOutputTokens(modelRequest, isResponses)
	inputCost := datastore.MulBoundedPriority(r.inputTokenWeight, effectiveInputTokens)
	outputCost := datastore.MulBoundedPriority(r.outputTokenWeight, requestedOutputTokens)
	estimatedRequestCost := datastore.AddBoundedPriority(inputCost, outputCost)
	finalPriority := datastore.AddBoundedPriority(historicalUsage, estimatedRequestCost)

	return fairnessPriorityBreakdown{
		historicalUsage:       historicalUsage,
		inputTokens:           effectiveInputTokens,
		requestedOutputTokens: requestedOutputTokens,
		estimatedRequestCost:  estimatedRequestCost,
		finalPriority:         finalPriority,
	}
}

// APIExtension serves OpenAI endpoints that are not model requests, such as the batch API.
type APIExtension interface {
	// Handles reports whether the extension answers this method and path.
	Handles(method, path string) bool
	// Serve answers one request that Handles accepted.
	Serve(c *gin.Context)
}

// SetAPIExtension installs an extension; call it before the listeners start.
func (r *Router) SetAPIExtension(extension APIExtension) {
	r.apiExtension = extension
}

type ModelRequest map[string]interface{}

func (r *Router) HandlerFunc() gin.HandlerFunc {
	return func(c *gin.Context) {
		r.metrics.IncActiveRequests()
		defer r.metrics.DecActiveRequests()

		// Handle /v1/models endpoint (OpenAI-compatible model listing)
		if c.Request.Method == http.MethodGet &&
			(c.Request.URL.Path == "/v1/models" || c.Request.URL.Path == "/models") {
			r.ListModels(c)
			return
		}

		// An extension is only offered /v1/ paths, the ones authentication covers.
		if r.apiExtension != nil && strings.HasPrefix(c.Request.URL.Path, "/v1/") &&
			r.apiExtension.Handles(c.Request.Method, c.Request.URL.Path) {
			r.apiExtension.Serve(c)
			return
		}

		// Step 1: Parse and validate request
		modelRequest, err := ParseModelRequest(c)
		if err != nil {
			accesslog.SetError(c, "request_parsing", err.Error())
			return
		}

		// step 2: Detection of rate limit
		modelName := modelRequest["model"].(string)

		// Set model name in access log
		accesslog.SetModelName(c, modelName)

		// Store model name in context for metrics middleware
		c.Set("model", modelName)

		// Create metrics recorder for this request
		path := requestPathLabel(c)
		hasModel := r.store.HasModel(modelName)
		metricsModel := metrics.UnknownModel
		if hasModel {
			metricsModel = modelName
		}
		metricsRecorder := metrics.NewRequestMetricsRecorder(r.metrics, metricsModel, path)

		// Increment downstream request count at request start
		r.metrics.IncActiveDownstreamRequests(metricsModel)
		defer func() {
			// Decrement downstream request count when request completes
			r.metrics.DecActiveDownstreamRequests(metricsModel)
			if metricsRecorder != nil {
				statusCode := strconv.Itoa(c.Writer.Status())
				metricsRecorder.Finish(statusCode, requestFinishReason(c))
			}
		}()

		prompt, err := utils.ParsePrompt(modelRequest)
		if err != nil {
			accesslog.SetError(c, "prompt_parsing", "prompt not found")
			c.AbortWithStatusJSON(http.StatusNotFound, "prompt not found")
			c.Set("finishReason", "prompt_parsing")
			return
		}
		if api, ok := renderableAPIs[c.Request.URL.Path]; ok {
			prompt.Request = modelRequest
			prompt.API = api
		}
		// Store parsed prompt to avoid re-parsing in doLoadbalance.
		c.Set(PromptKey, prompt)
		promptStr := utils.GetPromptString(prompt)

		// Calculate input tokens for metrics using tokenizer
		inputTokens, err := r.tokenizer.CalculateTokenNum(promptStr)
		if err != nil {
			klog.Errorf("failed to calculate token number: %v", err)
			inputTokens = len(promptStr) / 4 // fallback estimation
		}

		// Calculate and set input tokens for access log
		accesslog.SetTokenCounts(c, inputTokens, 0)

		// Mark end of request processing phase
		accesslog.MarkRequestProcessingEnd(c)

		// Record input tokens immediately
		metricsRecorder.RecordInputTokens(inputTokens)

		// Apply rate limiting using the unified rate limiter
		if err := r.loadRateLimiter.RateLimit(modelName, promptStr); err != nil {
			var errorMsg string
			var errorType string
			var tokenType string
			switch err.(type) {
			case *ratelimit.InputRateLimitExceededError:
				errorMsg = "input token rate limit exceeded"
				errorType = "input_rate_limit"
				tokenType = metrics.LimitTypeInputTokens
			case *ratelimit.OutputRateLimitExceededError:
				errorMsg = "output token rate limit exceeded"
				errorType = "output_rate_limit"
				tokenType = metrics.LimitTypeOutputTokens
			default:
				errorMsg = "token usage exceeds rate limit"
				errorType = "rate_limit"
				tokenType = metrics.LimitTypeRequests
			}
			accesslog.SetError(c, errorType, errorMsg)

			// Record rate limit exceeded
			metricsRecorder.RecordRateLimitExceeded(tokenType)
			c.AbortWithStatusJSON(http.StatusTooManyRequests, errorMsg)
			c.Set("finishReason", "rate_limit")
			return
		}

		requestID := uuid.New().String()
		if c.Request.Header.Get("x-request-id") == "" {
			c.Request.Header.Set("x-request-id", requestID)
		}

		// Store metrics recorder in context for use in other functions
		c.Set("metricsRecorder", metricsRecorder)

		// step 3.1: direct load balancing when neither fairness scheduling nor
		// session boost is enabled. doLoadbalance validates the route itself
		// (a model may be routable via InferencePool/HTTPRoute even without a
		// registered ModelRoute), so HasModel is not checked here.
		if !EnableFairnessScheduling && !EnableSessionBoost {
			_ = r.doLoadbalance(c, modelRequest)
			return
		}

		// step 3.2: queue scheduling. The queue orders requests by the active
		// strategy: per-user fairness or session boost (mutually exclusive).
		//
		// Reject models with no registered ModelRoute here, before
		// handleFairnessScheduling, so store.Enqueue can never be reached for
		// an unregistered model name — which would otherwise leak a
		// model-specific queue and goroutine forever, since queue cleanup is
		// tied to the ModelRoute lifecycle. Fairness/session-boost priority is
		// computed from ModelRoute-level rate-limit configuration, so (unlike
		// the direct load-balancing path above) an InferencePool-only route
		// cannot be scheduled through this path anyway. Using the same
		// response and route_not_found observability labeling as the
		// equivalent unregistered-model case in doLoadbalance keeps both
		// paths consistent for callers and metrics/logging.
		if !hasModel {
			accesslog.SetError(c, "route_not_found", "route not found")
			c.AbortWithStatusJSON(http.StatusNotFound, "route not found")
			c.Set("finishReason", "route_not_found")
			return
		}

		if err := r.handleFairnessScheduling(c, modelRequest, requestID, modelName, inputTokens); err != nil {
			var requestCancellation *requestContextCancellationError
			if errors.As(err, &requestCancellation) {
				return
			}

			accesslog.SetError(c, "scheduling", err.Error())
			c.Set("finishReason", "scheduling")
			return
		}
	}
}

func (r *Router) doLoadbalance(c *gin.Context, modelRequest ModelRequest) error {
	modelName := modelRequest["model"].(string)

	// Check if this is an InferencePool request from HTTPRoute
	var pods []*datastore.PodInfo
	var port int32
	var modelServerName types.NamespacedName
	var modelTarget datastore.ModelTarget
	var modelRoute *v1alpha1.ModelRoute
	var matchedRule *v1alpha1.Rule
	var modelServer *v1alpha1.ModelServer
	var inferencePoolFullName string

	// Get gateway key from context if available (set by Gateway listener)
	var gatewayKey string
	if key, exists := c.Get(GatewayKey); exists {
		if k, ok := key.(string); ok {
			gatewayKey = k
		}
	}
	if gatewayKey != "" {
		accesslog.SetGatewayAPIInfo(c, gatewayKey, "", "")
	}

	var isLora bool
	var err error
	modelTarget, isLora, modelRoute, matchedRule, err = r.store.MatchModelTarget(modelName, c.Request, gatewayKey)
	if err != nil {
		accesslog.SetError(c, "model_route_matching", fmt.Sprintf("failed to match model route target: %v", err))
	}

	if err == nil && strings.HasPrefix(c.Request.URL.Path, "/v1/") {
		// The matched ModelRoute serves this request. Attribute it to the `uri`
		// match value of the rule that matched, so /v1 paths other than the
		// router-owned endpoints keep a bounded label instead of "other".
		setRequestPathLabel(c, modelRouteURIMatchValue(matchedRule))

		if modelTarget.Kind == datastore.ModelTargetKindExternalModelProvider {
			provider := r.store.GetExternalModelProvider(modelTarget.Name)
			if provider == nil {
				klog.Errorf("failed to get external model provider: %v", modelTarget.Name)
				accesslog.SetError(c, "provider_discovery", fmt.Sprintf("can't find external model provider: %v", modelTarget.Name))
				accesslog.SetErrorOrigin(c, "router")
				c.Set("finishReason", "provider_discovery")
				c.AbortWithStatusJSON(http.StatusNotFound, fmt.Sprintf("can't find external model provider: %v", modelTarget.Name))
				return nil
			}

			modelRouteName := ""
			if modelRoute != nil {
				modelRouteName = fmt.Sprintf("%s/%s", modelRoute.Namespace, modelRoute.Name)
				c.Set("modelRouteName", modelRouteName)
			}
			accesslog.SetRequestRouting(c, modelRouteName, "", "")
			if err := r.proxyExternalProvider(c, c.Request, provider, modelRequest, modelName); err != nil {
				var requestCancellation *requestContextCancellationError
				if errors.As(err, &requestCancellation) {
					classifyRequestContextCancellation(c, requestCancellation.err)
					return requestCancellation
				}

				klog.Errorf("external provider request failed reqID: %s: %v", c.Request.Header.Get("x-request-id"), err)
				var proxyErr *externalProxyError
				if errors.As(err, &proxyErr) {
					accesslog.SetError(c, proxyErr.reason, proxyErr.message)
					if proxyErr.origin != "" {
						accesslog.SetErrorOrigin(c, proxyErr.origin)
					}
					c.Set("finishReason", proxyErr.reason)
					if !c.Writer.Written() {
						c.AbortWithStatusJSON(proxyErr.statusCode, proxyErr.message)
					}
					return nil
				}

				accesslog.SetError(c, "external_provider_proxy", "external provider request processing failed")
				accesslog.SetErrorOrigin(c, "router")
				c.Set("finishReason", "external_provider_proxy")
				if !c.Writer.Written() {
					c.AbortWithStatusJSON(http.StatusInternalServerError, "request processing failed")
				}
			}
			return nil
		}

		modelServerName = modelTarget.Name
		// Regular ModelServer request
		// step 3: Find pods and model server details
		klog.V(4).Infof("modelServer is %v, is_lora: %v", modelServerName, isLora)

		pods, modelServer, err = r.getPodsAndServer(modelServerName)
		if err != nil {
			klog.Errorf("failed to get pods and model server: %v, %v", modelServerName, err)
		}
		if modelServer == nil {
			accesslog.SetError(c, "pod_discovery", fmt.Sprintf("can't find model server: %v", modelServerName))
			c.AbortWithStatusJSON(http.StatusNotFound, fmt.Sprintf("can't find model server: %v", modelServerName))
			c.Set("finishReason", "pod_discovery")
			return fmt.Errorf("can't find model server: %v", modelServerName)
		}
		if len(pods) == 0 {
			accesslog.SetError(c, "pod_discovery", fmt.Sprintf("no available pods for model server: %v", modelServerName))
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, fmt.Sprintf("no available pods for model server: %v", modelServerName))
			c.Set("finishReason", "pod_discovery")
			return fmt.Errorf("no available pods for model server: %v", modelServerName)
		}

		model := modelServer.Spec.Model
		if model != nil && !isLora {
			modelRequest["model"] = *model
		}

		port = modelServer.Spec.WorkloadPort.Port
	} else if matched, inferencePoolName, httpRouteErr := r.handleHTTPRoute(c, gatewayKey); httpRouteErr != nil {
		klog.Errorf("failed to select InferencePool for matched HTTPRoute: %v", httpRouteErr)
		accesslog.SetError(c, "inference_pool_selection", httpRouteErr.Error())
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, httpRouteErr.Error())
		c.Set("finishReason", "inference_pool_selection")
		return httpRouteErr
	} else if matched {
		// If ModelRoute is not matched, try to match HTTPRoute

		// Get InferencePool from store
		inferencePoolKey := fmt.Sprintf("%s/%s", inferencePoolName.Namespace, inferencePoolName.Name)
		inferencePoolFullName = inferencePoolKey
		inferencePool := r.store.GetInferencePool(inferencePoolKey)
		if inferencePool == nil {
			klog.Errorf("failed to get inference pool: %v", inferencePoolName)
			accesslog.SetError(c, "inference_pool_discovery", fmt.Sprintf("can't find inference pool: %v", inferencePoolName))
			c.AbortWithStatusJSON(http.StatusNotFound, fmt.Sprintf("can't find inference pool: %v", inferencePoolName))
			c.Set("finishReason", "inference_pool_discovery")
			return fmt.Errorf("can't find inference pool: %v", inferencePoolName)
		}

		// Get pods from InferencePool
		pods, err = r.store.GetPodsByInferencePool(inferencePoolName)
		if err != nil {
			klog.Errorf("failed to get pods for inference pool: %v, %v", inferencePoolName, err)
			if r.store.GetInferencePool(inferencePoolKey) == nil {
				accesslog.SetError(c, "inference_pool_discovery", fmt.Sprintf("can't find inference pool: %v", inferencePoolName))
				c.AbortWithStatusJSON(http.StatusNotFound, fmt.Sprintf("can't find inference pool: %v", inferencePoolName))
				c.Set("finishReason", "inference_pool_discovery")
				return fmt.Errorf("can't find inference pool %v: %w", inferencePoolName, err)
			}
			accesslog.SetError(c, "pod_discovery", fmt.Sprintf("failed to get pods for inference pool: %v", inferencePoolName))
			c.AbortWithStatusJSON(http.StatusInternalServerError, fmt.Sprintf("failed to get pods for inference pool: %v", inferencePoolName))
			c.Set("finishReason", "pod_discovery")
			return fmt.Errorf("failed to get pods for inference pool %v: %w", inferencePoolName, err)
		}
		if len(pods) == 0 {
			klog.Errorf("no available pods for inference pool: %v", inferencePoolName)
			accesslog.SetError(c, "pod_discovery", fmt.Sprintf("no available pods for inference pool: %v", inferencePoolName))
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, fmt.Sprintf("no available pods for inference pool: %v", inferencePoolName))
			c.Set("finishReason", "pod_discovery")
			return fmt.Errorf("no available pods for inference pool: %v", inferencePoolName)
		}

		// Get target port from InferencePool
		if len(inferencePool.Spec.TargetPorts) == 0 {
			klog.Errorf("inference pool %v has no target ports", inferencePoolName)
			accesslog.SetError(c, "port_discovery", fmt.Sprintf("inference pool %v has no target ports", inferencePoolName))
			c.AbortWithStatusJSON(http.StatusBadRequest, fmt.Sprintf("inference pool %v has no target ports", inferencePoolName))
			c.Set("finishReason", "port_discovery")
			return fmt.Errorf("inference pool %v has no target ports", inferencePoolName)
		}
		// Use the first target port
		port = int32(inferencePool.Spec.TargetPorts[0].Number)

		klog.V(4).Infof("InferencePool is %v, pods count: %d, port: %d", inferencePoolName, len(pods), port)
	} else {
		accesslog.SetError(c, "route_not_found", "route not found")
		c.AbortWithStatusJSON(http.StatusNotFound, "route not found")
		c.Set("finishReason", "route_not_found")
		return fmt.Errorf("route not found")
	}

	// Common scheduling logic for both ModelServer and InferencePool
	var prompt *common.ChatMessage
	if cached, exists := c.Get(PromptKey); exists {
		var ok bool
		if prompt, ok = cached.(*common.ChatMessage); !ok {
			accesslog.SetError(c, "prompt_parsing", "internal error: invalid prompt type")
			c.AbortWithStatusJSON(http.StatusInternalServerError, "internal error")
			return fmt.Errorf("invalid prompt type")
		}
	} else {
		accesslog.SetError(c, "prompt_parsing", "prompt not found")
		c.AbortWithStatusJSON(http.StatusNotFound, "prompt not found")
		return fmt.Errorf("prompt not found")
	}

	// Get metrics recorder from gin context
	var metricsRecorder *metrics.RequestMetricsRecorder
	if recorder, exists := c.Get("metricsRecorder"); exists {
		if rec, ok := recorder.(*metrics.RequestMetricsRecorder); ok {
			metricsRecorder = rec
		}
	}

	// Get PDGroup if available (only for ModelServer)
	var pdGroup *v1alpha1.PDGroup
	if modelServer != nil && modelServer.Spec.WorkloadSelector != nil {
		pdGroup = modelServer.Spec.WorkloadSelector.PDGroup
	}

	sessionHeader := r.store.GetSessionIDHeader()
	var sessionID string
	if sessionHeader != "" {
		sessionID = c.Request.Header.Get(sessionHeader)
	}

	upstreamModelForMetrics := modelName
	if modelServer != nil && modelServer.Spec.Model != nil && !isLora {
		upstreamModelForMetrics = *modelServer.Spec.Model
	}

	var stickySpec *v1alpha1.SessionSticky
	var sessionKey, stickyStoreKey string
	var stickyBinding sessionsticky.Binding
	var stickyBindingOK bool
	stickySpec, sessionKey, stickyStoreKey, stickyBinding, stickyBindingOK = r.lookupSessionStickyBinding(c, modelServer)
	stickyBindingFound := stickyBindingOK
	// PD sticky requires a complete Prefill/Decode binding; aggregated uses Pod only.
	if stickyBindingOK && pdGroup != nil {
		stickyBindingOK = stickyBinding.ValidPD()
	}

	ctx := &framework.Context{
		RequestContext:  c.Request.Context(),
		Model:           modelName,
		Prompt:          prompt,
		SessionID:       sessionID,
		ModelServerName: modelServerName,
		UpstreamModel:   upstreamModelForMetrics,
		PDGroup:         pdGroup,
		MetricsRecorder: metricsRecorder,
	}
	// Resolve and acquire the plugin chain here (the ModelServer object is
	// already at hand) and carry it on the context; Schedule and RunPostHooks
	// reuse it. AcquireProfile marks the chain in use atomically with the
	// lookup, so a chain returned here is guaranteed not retired/closed by a
	// concurrent profile update or delete. A ModelServer without a profile
	// reference serves on the global chain; a broken reference fails the
	// request instead of falling back.
	chain, resolveErr := r.chainManager.AcquireProfile(modelServer)
	if resolveErr != nil {
		klog.V(4).Infof("model %s: modelserver %s: failed to resolve scheduler profile: %v",
			modelName, modelServer.Name, resolveErr)
		accesslog.SetError(c, "scheduling", resolveErr.Error())
		c.AbortWithStatusJSON(http.StatusServiceUnavailable,
			fmt.Sprintf("failed to resolve scheduler profile: %v", resolveErr))
		return fmt.Errorf("failed to resolve scheduler profile: %w", resolveErr)
	}

	// Released when doLoadbalance returns — RunPostHooks runs inside
	// this call stack, so the close of a replaced chain waits until
	// every in-flight request finished its post hooks.
	defer chain.Release()
	ctx.ScheduleChain = chain

	if stickyBindingOK {
		ctx.StickyPodName = stickyBinding.Pod
		ctx.StickyPrefillPodName = stickyBinding.PrefillPod
	}

	err = r.scheduler.Schedule(ctx, pods)
	if err != nil {
		accesslog.SetError(c, "scheduling", fmt.Sprintf("can't schedule to target pod: %v", err))
		// Schedule fails when no pod can take this request right now: every pod
		// was filtered out (least-request: all saturated; lora-affinity: none has
		// the model loaded), the PD model server has no decode pods or no valid
		// prefill-decode pair, or the model server went away mid-request. None of
		// these is a problem with the request, so answer 503 like the
		// no-available-pods case above.
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, fmt.Sprintf("can't schedule to target pod: %v", err))
		return fmt.Errorf("can't schedule to target pod: %v", err)
	}
	r.finalizeSessionSticky(c, ctx, stickySpec, sessionKey, stickyStoreKey, stickyBinding, stickyBindingFound, modelServerName.Name)

	// Set complete request routing information in access log
	modelServerFullName := ""
	if modelServer != nil {
		modelServerFullName = fmt.Sprintf("%s/%s", modelServerName.Namespace, modelServerName.Name)
	}
	modelRouteName := ""
	if modelRoute != nil {
		modelRouteName = fmt.Sprintf("%s/%s", modelRoute.Namespace, modelRoute.Name)
		// Set the model route name in context for upstream connections
		c.Set("modelRouteName", modelRouteName)
	}

	if len(ctx.BestPods) > 0 {
		selectedPod := ctx.BestPods[0].GetPodNamespacedName().Name
		accesslog.SetRequestRouting(c, modelRouteName, modelServerFullName, selectedPod)
	} else {
		// Set routing info even if no pod is selected (for error cases)
		accesslog.SetRequestRouting(c, modelRouteName, modelServerFullName, "")
	}
	backendType := metrics.BackendTypeModelServer
	backendName := modelServerFullName
	upstreamModel := ctx.UpstreamModel
	if modelServer == nil {
		backendType = metrics.BackendTypeInferencePool
		backendName = inferencePoolFullName
	}
	accesslog.SetBackendInfo(c, backendType, backendName, upstreamModel)
	modelIsRegistered := r.store.HasModel(modelName)
	destination := metrics.DestinationLabels{
		ModelRoute:    modelRouteName,
		BackendType:   backendType,
		BackendName:   backendName,
		UpstreamModel: upstreamModelLabelForMetrics(modelServer, modelName, isLora, modelIsRegistered),
	}
	if recorder, exists := c.Get("metricsRecorder"); exists {
		if rec, ok := recorder.(*metrics.RequestMetricsRecorder); ok {
			rec.BindDestination(destination)
		}
	}

	req := c.Request
	upstreamTimeout := upstreamTimeoutFor(modelServer)
	if err := r.proxyModelEndpoint(c, req, ctx, modelRequest, port, upstreamTimeout); err != nil {
		var requestCancellation *requestContextCancellationError
		if errors.As(err, &requestCancellation) {
			requestErr := requestCancellation.err
			classifyRequestContextCancellation(c, requestErr)
			return requestErr
		}

		klog.Errorf("request failed reqID: %s: %v", c.Request.Header.Get("x-request-id"), err)
		accesslog.SetError(c, "proxy", "request processing failed")

		if !c.Writer.Written() {
			c.AbortWithStatusJSON(http.StatusInternalServerError, "request processing failed")
		}

		return err
	}
	return nil
}

// upstreamTimeoutFor returns the timeout configured on the ModelServer, or zero
func upstreamTimeoutFor(ms *v1alpha1.ModelServer) time.Duration {
	if ms == nil || ms.Spec.TrafficPolicy == nil || ms.Spec.TrafficPolicy.Timeout == nil {
		return 0
	}
	return ms.Spec.TrafficPolicy.Timeout.Duration
}

// transportFor returns the per-ModelServer upstream transport, or nil when no
// connectionPool is configured (callers fall back to a shared transport).
func (r *Router) transportFor(name types.NamespacedName) *http.Transport {
	if r.transportRegistry == nil {
		return nil
	}
	return r.transportRegistry.Get(name)
}

func sessionStickyFromModelServer(ms *v1alpha1.ModelServer) *v1alpha1.SessionSticky {
	if ms == nil || ms.Spec.TrafficPolicy == nil {
		return nil
	}
	return ms.Spec.TrafficPolicy.SessionSticky
}

func (r *Router) lookupSessionStickyBinding(c *gin.Context, modelServer *v1alpha1.ModelServer) (
	stickySpec *v1alpha1.SessionSticky, sessionKey, stickyStoreKey string, binding sessionsticky.Binding, ok bool,
) {
	stickySpec = sessionStickyFromModelServer(modelServer)
	if stickySpec == nil || r.sessionStickyStore == nil {
		return stickySpec, "", "", sessionsticky.Binding{}, false
	}
	sessionKey, stickyStoreKey, binding, ok = sessionsticky.LookupBinding(
		c,
		types.NamespacedName{Namespace: modelServer.Namespace, Name: modelServer.Name},
		stickySpec,
		r.sessionStickyStore,
	)
	return stickySpec, sessionKey, stickyStoreKey, binding, ok
}

// finalizeSessionSticky runs post-schedule session affinity bookkeeping (clear stale bindings, commit winner).
func (r *Router) finalizeSessionSticky(
	c *gin.Context,
	ctx *framework.Context,
	stickySpec *v1alpha1.SessionSticky,
	sessionKey, stickyStoreKey string,
	prev sessionsticky.Binding,
	prevOK bool,
	selectedModelServer string,
) {
	// No backing store or session key could not be resolved from the request.
	if r.sessionStickyStore == nil || sessionKey == "" || stickyStoreKey == "" {
		return
	}

	// ModelServer has no session sticky or scheduling did not pick a pod to bind.
	if stickySpec == nil || selectedModelServer == "" {
		return
	}
	selected := sessionsticky.Binding{ModelServer: selectedModelServer}
	if ctx.PDGroup != nil {
		if len(ctx.PrefillPods) == 0 || len(ctx.DecodePods) == 0 ||
			ctx.PrefillPods[0] == nil || ctx.DecodePods[0] == nil {
			klog.Warningf("session sticky: skip commit for PD modelServer %q: missing selectable prefill/decode pair after schedule (prefill=%d decode=%d)",
				selectedModelServer, len(ctx.PrefillPods), len(ctx.DecodePods))
			return
		}
		selected.PrefillPod = ctx.PrefillPods[0].GetPodNamespacedName().Name
		selected.Pod = ctx.DecodePods[0].GetPodNamespacedName().Name
	} else {
		var podName string
		if len(ctx.BestPods) > 0 && ctx.BestPods[0] != nil {
			podName = ctx.BestPods[0].GetPodNamespacedName().Name
		}
		if podName == "" {
			klog.Warningf("session sticky: skip commit for modelServer %q: no selectable pod after schedule",
				selectedModelServer)
			return
		}
		selected.Pod = podName
	}
	reqCtx := c.Request.Context()
	if prevOK && !prev.Equal(selected) {
		r.sessionStickyStore.Delete(reqCtx, stickyStoreKey)
		klog.InfoS("session sticky: mapped binding no longer selectable, cleared",
			"key", stickyStoreKey, "prev", prev.String(), "selected", selected.String())
	}

	ttl := sessionsticky.TTL(stickySpec)
	if _, err := r.sessionStickyStore.Commit(reqCtx, stickyStoreKey, selected, ttl); err != nil {
		klog.Errorf("session sticky commit: %v", err)
	}
}

func ParseModelRequest(c *gin.Context) (ModelRequest, error) {
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, err.Error())
		return nil, err
	}
	var modelRequest ModelRequest
	decoder := json.NewDecoder(bytes.NewReader(bodyBytes))
	decoder.UseNumber()
	if err := decoder.Decode(&modelRequest); err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, err.Error())
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		c.AbortWithStatusJSON(http.StatusBadRequest, "invalid request body")
		return nil, fmt.Errorf("invalid request body")
	}
	c.Set(common.RawRequestBodyKey, bodyBytes)
	c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	modelName, ok := modelRequest["model"].(string)
	if !ok || strings.TrimSpace(modelName) == "" {
		c.AbortWithStatusJSON(http.StatusNotFound, "model not found")
		return nil, fmt.Errorf("model not found")
	}
	klog.V(4).Infof("model name is %v", modelName)

	return modelRequest, nil
}

func (r *Router) getPodsAndServer(modelServerName types.NamespacedName) ([]*datastore.PodInfo, *v1alpha1.ModelServer, error) {
	modelServer := r.store.GetModelServer(modelServerName)
	if modelServer == nil {
		return nil, nil, fmt.Errorf("can't find model server: %v", modelServerName)
	}

	pods, err := r.store.GetSchedulablePodsByModelServer(modelServerName)
	if err != nil {
		return nil, nil, fmt.Errorf("can't find target pods of model server: %v, err: %w", modelServerName, err)
	}
	return pods, modelServer, nil
}

// handleHTTPRoute handles HTTPRoute matching for non-/v1/ paths.
// It returns whether a route matched, the selected InferencePool, and an error
// when a matched rule has no eligible InferencePool backend.
func (r *Router) handleHTTPRoute(c *gin.Context, gatewayKey string) (bool, types.NamespacedName, error) {
	matchResult, matched := r.findHTTPRouteMatch(c, gatewayKey)
	if !matched {
		return false, types.NamespacedName{}, nil
	}

	// Attribute request metrics to the path template of the rule that matched:
	// this is the HTTPRoute that serves the request.
	setRequestPathLabel(c, matchResult.matchedPathTemplate)

	// Record Gateway API match into access log (gatewayKey is already "namespace/name").
	httpRouteKey := fmt.Sprintf("%s/%s", matchResult.route.Namespace, matchResult.route.Name)
	accesslog.SetGatewayAPIInfo(c, gatewayKey, httpRouteKey, "")

	// Store the matched prefix in context for URL rewriting
	if matchResult.matchedPrefix != "" {
		c.Set("matchedPrefix", matchResult.matchedPrefix)
	}

	inferencePoolName, found := inferencePoolFromHTTPRouteRule(matchResult.route, matchResult.rule)
	if !found {
		return true, types.NamespacedName{}, fmt.Errorf("matched HTTPRoute %s/%s has no eligible InferencePool backend", matchResult.route.Namespace, matchResult.route.Name)
	}

	// Record InferencePool match into access log.
	inferencePoolKey := fmt.Sprintf("%s/%s", inferencePoolName.Namespace, inferencePoolName.Name)
	accesslog.SetGatewayAPIInfo(c, "", "", inferencePoolKey)

	// Apply HTTPURLRewriteFilter from the same rule that matched the request.
	if matchResult.rule.Filters != nil {
		for _, filter := range matchResult.rule.Filters {
			if filter.Type == gatewayv1.HTTPRouteFilterURLRewrite && filter.URLRewrite != nil {
				r.applyURLRewrite(c, filter.URLRewrite)
			}
		}
	}

	return true, inferencePoolName, nil
}

// applyURLRewrite applies HTTPURLRewriteFilter to the request
func (r *Router) applyURLRewrite(c *gin.Context, urlRewrite *gatewayv1.HTTPURLRewriteFilter) {
	// Apply hostname rewrite
	if urlRewrite.Hostname != nil {
		newHostname := string(*urlRewrite.Hostname)
		c.Request.Host = newHostname
		klog.V(4).Infof("Rewrote hostname to: %s", newHostname)
	}

	// Apply path rewrite
	if urlRewrite.Path != nil {
		originalPath := c.Request.URL.Path
		newPath := originalPath

		switch urlRewrite.Path.Type {
		case gatewayv1.FullPathHTTPPathModifier:
			// Replace the full path
			if urlRewrite.Path.ReplaceFullPath != nil {
				newPath = *urlRewrite.Path.ReplaceFullPath
				klog.V(4).Infof("Rewrote full path from %s to %s", originalPath, newPath)
			}

		case gatewayv1.PrefixMatchHTTPPathModifier:
			// Replace the matched prefix with the specified replacement
			if urlRewrite.Path.ReplacePrefixMatch != nil {
				// Get the matched prefix from context
				prefix, exists := c.Get("matchedPrefix")
				if !exists {
					klog.Errorf("matchedPrefix not found in context for path rewrite")
					break
				}
				matchedPrefix, ok := prefix.(string)
				if !ok || matchedPrefix == "" {
					klog.Errorf("matchedPrefix is not a valid string in context")
					break
				}
				// Replace the matched prefix
				replacement := *urlRewrite.Path.ReplacePrefixMatch
				newPath = replacement + strings.TrimPrefix(originalPath, matchedPrefix)
				klog.V(4).Infof("Rewrote path prefix from %s to %s (matched prefix: %s)", originalPath, newPath, matchedPrefix)
			}
		}

		// Update the request path
		c.Request.URL.Path = newPath
		// Also update the raw path to maintain consistency
		c.Request.URL.RawPath = ""
	}
}

func (r *Router) proxy(
	c *gin.Context,
	req *http.Request,
	ctx *framework.Context,
	stream bool,
	port int32,
	timeout time.Duration,
	rt http.RoundTripper,
	onUsage func(u providers.TokenUsage),
) error {
	// Only stop retries when the original client request is cancelled;
	// connectors may use their own contexts internally.
	requestCtx := c.Request.Context()
	if err := requestCtx.Err(); err != nil {
		return markRequestContextCancellation(err)
	}
	// Capture body bytes once so each retry attempt gets a fresh reader.
	// transport.RoundTrip drains req.Body on every call, so reusing the same
	// request across loop iterations sends an empty body to subsequent pods.
	var bodyBytes []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return fmt.Errorf("failed to read request body: %w", err)
		}
		bodyBytes = b
	}

	// Set when an attempt fails with a captured (not yet written) upstream
	// error, so it can still be forwarded to the client below if every retry
	// fails.
	var lastUpstreamErr *connectors.DecodeUpstreamError

	for i := 0; i < len(ctx.BestPods); i++ {
		if err := requestCtx.Err(); err != nil {
			return markRequestContextCancellation(err)
		}
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		pod := ctx.BestPods[i]
		podObj := pod.GetPod()
		accesslog.StartUpstreamAttempt(c, i+1, podObj.Name, "")
		onFlightPod := datastore.OnFlightPodOf(podObj)

		// Track this request as in-flight to the chosen pod.
		r.store.IncrPodOnFlightRequests(onFlightPod)

		if ctx.MetricsRecorder != nil {
			ctx.MetricsRecorder.IncActiveUpstreamRequests()
		}

		// Request dispatched to the pod.
		err := proxyRequest(c, req, podObj.Status.PodIP, utils.EndpointPort(podObj, port), stream, timeout, rt, onUsage)

		if ctx.MetricsRecorder != nil {
			ctx.MetricsRecorder.DecActiveUpstreamRequests()
		}

		// Request is complete (success or failure) — decrement on-flight counter.
		r.store.DecrPodOnFlightRequests(onFlightPod)

		if err != nil {
			if requestErr := requestCtx.Err(); requestErr != nil {
				return markRequestContextCancellation(requestErr)
			}
			klog.Errorf(" pod request error: %v", err)
			if c.Writer.Written() {
				return err
			}
			var upstreamErr *connectors.DecodeUpstreamError
			if errors.As(err, &upstreamErr) {
				// Retry all 4xx like 5xx: a 400 can still succeed on another
				// pod (e.g. mixed max_model_len during a rollout).
				lastUpstreamErr = upstreamErr
			}
			continue
		}

		// record in prefix cache
		r.scheduler.RunPostHooks(ctx, i)
		return nil
	}
	if lastUpstreamErr != nil {
		lastUpstreamErr.WriteTo(c)
		c.Set("finishReason", "proxy")
		return lastUpstreamErr
	}
	c.AbortWithStatusJSON(http.StatusServiceUnavailable, "request to all pods failed")
	c.Set("finishReason", "proxy")
	return fmt.Errorf("request to all pods failed")
}

func (r *Router) proxyModelEndpoint(
	c *gin.Context,
	req *http.Request,
	ctx *framework.Context,
	modelRequest ModelRequest,
	port int32,
	timeout time.Duration,
) error {
	// Mark start of upstream processing
	accesslog.MarkUpstreamStart(c)
	defer accesslog.MarkUpstreamEnd(c)

	// Get metrics recorder from context
	var metricsRecorder *metrics.RequestMetricsRecorder
	if recorder, exists := c.Get("metricsRecorder"); exists {
		if rec, ok := recorder.(*metrics.RequestMetricsRecorder); ok {
			metricsRecorder = rec
		}
	}

	// Resolve the per-ModelServer transport. May be nil (no connectionPool
	// configured, or InferencePool/external path); callers fall back to the
	// shared proxyTransport/upstreamTransport.
	rt := r.transportFor(ctx.ModelServerName)
	// Stash it for the PD-disaggregated connectors path; upstreamRoundTripper
	// falls back to upstreamTransport when nil.
	c.Set(common.UpstreamTransportKey, rt)

	// proxy to pd aggregated pod
	if ctx.BestPods != nil {
		effRT := http.RoundTripper(proxyTransport)
		if rt != nil {
			effRT = rt
		}
		// build request
		decodeRequest, err := connectors.BuildDecodeRequest(c, req, modelRequest)
		if err != nil {
			return fmt.Errorf("failed to build decode request: %w", err)
		}
		stream := isStreaming(modelRequest)
		modelName := ctx.Model
		userID := c.GetString(common.UserIdKey)
		err = r.proxy(c, decodeRequest, ctx, stream, port, timeout, effRT, func(usage providers.TokenUsage) {
			if usage.TotalTokens <= 0 {
				return
			}
			// Record output tokens for rate limiting
			if r.loadRateLimiter != nil {
				r.loadRateLimiter.RecordOutputTokens(modelName, usage.CompletionTokens)
			}
			// Update access log with output tokens
			if accessCtx := accesslog.GetAccessLogContext(c); accessCtx != nil {
				accessCtx.SetTokenCounts(accessCtx.InputTokens, usage.CompletionTokens)
				r.recordUpstreamUsage(accessCtx, usage)
			}

			// Record output token metrics
			if metricsRecorder != nil {
				// Record output tokens
				metricsRecorder.RecordOutputTokens(usage.CompletionTokens)
			}
			if userID == "" || modelName == "" {
				return
			}
			_ = r.store.UpdateTokenCount(userID, modelName, float64(usage.PromptTokens), float64(usage.CompletionTokens))
		})

		return err
	}

	// Get appropriate connector for this model server
	kvConnector, err := r.getKVConnector(ctx.ModelServerName)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, fmt.Sprintf("failed to get KV connector: %v", err))
		return fmt.Errorf("failed to get KV connector: %w", err)
	}

	// PD disaggregated mode - use KV connector
	return r.proxyToPDDisaggregated(c, req, ctx, kvConnector, modelRequest, port, timeout)
}

func (r *Router) proxyExternalProvider(
	c *gin.Context,
	req *http.Request,
	provider *v1alpha1.ExternalModelProvider,
	modelRequest ModelRequest,
	modelName string,
) error {
	accesslog.MarkUpstreamStart(c)
	defer accesslog.MarkUpstreamEnd(c)

	providerName := fmt.Sprintf("%s/%s", provider.Namespace, provider.Name)
	upstreamModel := providers.UpstreamModelName(provider, modelName)
	accesslog.SetBackendInfo(c, metrics.BackendTypeExternalProvider, providerName, upstreamModel)

	modelRouteName := ""
	if routeName, exists := c.Get("modelRouteName"); exists {
		if name, ok := routeName.(string); ok {
			modelRouteName = name
		}
	}
	var metricsRecorder *metrics.RequestMetricsRecorder
	if recorder, exists := c.Get("metricsRecorder"); exists {
		if rec, ok := recorder.(*metrics.RequestMetricsRecorder); ok {
			metricsRecorder = rec
			rec.BindDestination(metrics.DestinationLabels{
				ModelRoute:    modelRouteName,
				BackendType:   metrics.BackendTypeExternalProvider,
				BackendName:   providerName,
				UpstreamModel: upstreamModel,
			})
		}
	}

	secret, err := r.getProviderSecret(provider)
	if err != nil {
		klog.Errorf("failed to get credentials for external provider %s: %v", providerName, err)
		return newExternalProxyError(http.StatusServiceUnavailable, "provider_config", fmt.Sprintf("external provider %s is not ready", providerName))
	}

	adapter, err := providers.NewAdapter(provider.Spec.ProviderType)
	if err != nil {
		klog.Errorf("failed to create adapter for external provider %s: %v", providerName, err)
		var configurationError *providers.ConfigurationError
		if errors.As(err, &configurationError) {
			return newExternalProxyError(http.StatusServiceUnavailable, "provider_config", fmt.Sprintf("external provider %s is not ready", providerName))
		}
		return newExternalProxyError(http.StatusInternalServerError, "provider_request_build", "failed to build external provider request")
	}
	upstreamRequest, err := adapter.BuildRequest(c, req, provider, secret, modelRequest)
	if err != nil {
		klog.Errorf("failed to build request for external provider %s: %v", providerName, err)
		var unsupportedPath *providers.UnsupportedPathError
		if errors.As(err, &unsupportedPath) {
			return newExternalProxyError(http.StatusBadRequest, "request_protocol", unsupportedPath.Error())
		}
		var configurationError *providers.ConfigurationError
		if errors.As(err, &configurationError) {
			return newExternalProxyError(http.StatusServiceUnavailable, "provider_config", fmt.Sprintf("external provider %s is not ready", providerName))
		}
		return newExternalProxyError(http.StatusInternalServerError, "provider_request_build", "failed to build external provider request")
	}

	userID := c.GetString(common.UserIdKey)
	responseParser := adapter.ResponseParser(c, req.URL.Path)

	accesslog.SetUpstreamInfo(c, 0, 1)
	if metricsRecorder != nil {
		metricsRecorder.IncActiveUpstreamRequests()
		defer metricsRecorder.DecActiveUpstreamRequests()
	}

	return proxyExternalRequest(c, upstreamRequest, responseParser, provider.Spec.InsecureSkipVerify, isStreaming(modelRequest), providerName, func(usage providers.TokenUsage) {
		if usage.TotalTokens <= 0 {
			return
		}
		if r.loadRateLimiter != nil {
			r.loadRateLimiter.RecordOutputTokens(modelName, usage.CompletionTokens)
		}
		if accessCtx := accesslog.GetAccessLogContext(c); accessCtx != nil {
			accessCtx.SetTokenCounts(accessCtx.InputTokens, usage.CompletionTokens)
			r.recordUpstreamUsage(accessCtx, usage)
		}
		if metricsRecorder != nil {
			metricsRecorder.RecordOutputTokens(usage.CompletionTokens)
		}
		if userID == "" || modelName == "" {
			return
		}
		_ = r.store.UpdateTokenCount(userID, modelName, float64(usage.PromptTokens), float64(usage.CompletionTokens))
	})
}

func (r *Router) getProviderSecret(provider *v1alpha1.ExternalModelProvider) (*corev1.Secret, error) {
	if provider.Spec.Auth == nil {
		return nil, nil
	}
	secretName := types.NamespacedName{Namespace: provider.Namespace, Name: provider.Spec.Auth.SecretRef.Name}
	secret := r.store.GetSecret(secretName)
	if secret == nil {
		return nil, fmt.Errorf("secret %s not found", secretName)
	}
	return secret, nil
}

type externalProxyError struct {
	statusCode int
	reason     string
	message    string
	origin     string
}

func newExternalProxyError(statusCode int, reason, message string) *externalProxyError {
	origin := "router"
	if reason == "upstream_response" {
		origin = "upstream"
	}
	return &externalProxyError{statusCode: statusCode, reason: reason, message: message, origin: origin}
}

func (e *externalProxyError) Error() string {
	return e.message
}

type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

type modelsResponse struct {
	Object string        `json:"object"`
	Data   []modelObject `json:"data"`
}

// ListModels implements the OpenAI-compatible GET /v1/models endpoint.
// It returns all model names registered via ModelRoutes.
func (r *Router) ListModels(c *gin.Context) {
	modelNames := r.store.GetModelNames()

	data := make([]modelObject, 0, len(modelNames))
	for _, name := range modelNames {
		data = append(data, modelObject{
			ID:      name,
			Object:  "model",
			Created: 0,
			OwnedBy: "kthena",
		})
	}

	c.JSON(http.StatusOK, modelsResponse{
		Object: "list",
		Data:   data,
	})
}

func (r *Router) Auth() gin.HandlerFunc {
	return r.authenticator.Authenticate()
}

func (r *Router) AccessLog() gin.HandlerFunc {
	return accesslog.AccessLogMiddleware(r.accessLogger, r.claimFields)
}

// proxyRequest proxies the request to the model server pods, returns response to downstream.
func proxyRequest(
	c *gin.Context,
	req *http.Request,
	podIP string,
	port int32,
	stream bool,
	timeout time.Duration,
	rt http.RoundTripper,
	onUsage func(u providers.TokenUsage),
) error {
	resp, err := doRequest(req, podIP, port, timeout, rt)
	if resp != nil {
		defer resp.Body.Close()
		accesslog.SetUpstreamInfo(c, resp.StatusCode, 0)
	}
	if err != nil {
		return fmt.Errorf("decode request error: %w", err)
	}
	path := originalRequestPath(c, req)
	if isResponsesRequest(c, req) {
		path = "/v1/responses"
	}
	parser := providers.DefaultAdapter().ResponseParser(c, path)
	return forwardResponseWithUsageParser(c, resp, stream, parser, onUsage)
}

// originalRequestPath returns the client-facing request path used for wire
// protocol detection (e.g. selecting the OpenAI Responses vs Chat Completions
// response parser). It prefers the path recorded by the access-log middleware,
// which always runs before HTTPRoute matching and so captures the path before
// any URLRewrite filter can mutate req.URL.Path in place; it falls back to
// req.URL.Path when no access-log context is set.
func originalRequestPath(c *gin.Context, req *http.Request) string {
	if c != nil {
		if accessCtx := accesslog.GetAccessLogContext(c); accessCtx != nil && accessCtx.Path != "" {
			return accessCtx.Path
		}
	}
	return req.URL.Path
}

// isResponsesPath reports whether p targets the OpenAI Responses API endpoint.
// It mirrors the exact-match convention used by the provider adapters.
func isResponsesPath(p string) bool {
	return p == "/v1/responses"
}

// isResponsesRequest reports whether req targets the OpenAI Responses API. It
// checks both the original client-facing path and the current (possibly
// URLRewrite-mutated) request path, so a canonical client using /v1/responses
// directly and an HTTPRoute that rewrites a custom public path (e.g.
// /llm/v1/responses) to canonical /v1/responses are both recognized.
func isResponsesRequest(c *gin.Context, req *http.Request) bool {
	return isResponsesPath(originalRequestPath(c, req)) || isResponsesPath(req.URL.Path)
}

func proxyExternalRequest(
	c *gin.Context,
	req *http.Request,
	parser providers.ResponseUsageParser,
	insecureSkipVerify bool,
	stream bool,
	providerName string,
	onUsage func(u providers.TokenUsage),
) error {
	return proxyExternalRequestWithDo(
		c, req, parser, insecureSkipVerify, stream,
		providerName, onUsage, providers.Do,
	)
}

func proxyExternalRequestWithDo(
	c *gin.Context,
	req *http.Request,
	parser providers.ResponseUsageParser,
	insecureSkipVerify bool,
	stream bool,
	providerName string,
	onUsage func(u providers.TokenUsage),
	do func(*http.Request, bool) (*http.Response, error),
) error {
	resp, err := do(req, insecureSkipVerify)
	if err != nil {
		if cancellationErr := markClientRequestCancellation(c); cancellationErr != nil {
			return cancellationErr
		}

		klog.Errorf("external provider %s transport request failed: %v", providerName, err)
		statusCode := http.StatusBadGateway
		if isTimeoutError(err) {
			statusCode = http.StatusGatewayTimeout
		}
		return newExternalProxyError(statusCode, "upstream_transport", fmt.Sprintf("external provider %s request failed", providerName))
	}
	defer resp.Body.Close()

	accesslog.SetUpstreamInfo(c, resp.StatusCode, 1)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		accesslog.SetError(c, "upstream_response", fmt.Sprintf("provider %s returned HTTP %d", providerName, resp.StatusCode))
		accesslog.SetErrorOrigin(c, "upstream")
		c.Set("finishReason", "upstream_response")
	}

	if err := forwardResponseWithUsageParser(c, resp, stream, parser, onUsage); err != nil {
		if cancellationErr := markClientRequestCancellation(c); cancellationErr != nil {
			return cancellationErr
		}
		return newExternalProxyError(http.StatusBadGateway, "response_forwarding", fmt.Sprintf("failed to forward response from external provider %s", providerName))
	}
	return nil
}

// forwardResponseWithUsageParser writes the response status/headers, then forwards
// the body via the shared parser-driven stream/body helpers in providers, which own
// the SSE forwarding loop generic over providers.ResponseUsageParser.
func forwardResponseWithUsageParser(
	c *gin.Context,
	resp *http.Response,
	stream bool,
	parser providers.ResponseUsageParser,
	onUsage func(providers.TokenUsage),
) error {
	copyResponseHeaders(c, resp.Header, stream)
	c.Status(resp.StatusCode)

	if stream {
		_, err := providers.ForwardStream(c, resp.Body, parser, onUsage)
		return err
	}

	_, err := providers.ForwardBody(c, resp.Body, parser, onUsage)
	return err
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func copyResponseHeaders(c *gin.Context, headers http.Header, stream bool) {
	dynamicHopByHopHeaders := connectionHeaderTokens(headers)
	for key, values := range headers {
		if shouldSkipResponseHeader(key, stream, dynamicHopByHopHeaders) {
			continue
		}
		for _, value := range values {
			c.Writer.Header().Add(key, value)
		}
	}
}

func shouldSkipResponseHeader(header string, stream bool, dynamicHopByHopHeaders map[string]struct{}) bool {
	if stream && strings.EqualFold(header, "Content-Length") {
		return true
	}
	if _, ok := dynamicHopByHopHeaders[http.CanonicalHeaderKey(header)]; ok {
		return true
	}
	for _, reserved := range hopByHopResponseHeaders {
		if strings.EqualFold(header, reserved) {
			return true
		}
	}
	return false
}

func connectionHeaderTokens(headers http.Header) map[string]struct{} {
	tokens := map[string]struct{}{}
	for _, value := range headers.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			tokens[http.CanonicalHeaderKey(token)] = struct{}{}
		}
	}
	return tokens
}

var hopByHopResponseHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"TE",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// cancelOnClose releases the request context once the caller is done with the body.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func doRequest(
	req *http.Request,
	podIP string,
	port int32,
	timeout time.Duration,
	rt http.RoundTripper,
) (*http.Response, error) {
	// step 1: change request URL to prefill pod URL.
	req.URL.Host = net.JoinHostPort(podIP, strconv.Itoa(int(port)))

	// step 2: use http.Transport to do request to prefill pod.
	// One budget for dial, TLS, request upload and the header wait. Cancelling once
	// headers arrive would close the body too, so release it on Body.Close instead
	cancel := context.CancelFunc(func() {})
	if timeout > 0 {
		var ctx context.Context
		ctx, cancel = context.WithCancel(req.Context())
		timer := time.AfterFunc(timeout, cancel)
		defer timer.Stop()
		req = req.WithContext(ctx)
	}

	resp, err := rt.RoundTrip(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if timeout > 0 {
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return resp, fmt.Errorf("failed to read decode error response with status %d: %w", resp.StatusCode, readErr)
		}
		return resp, &connectors.DecodeUpstreamError{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Body: body}
	}
	return resp, nil
}

// isStreaming checks if the given model request has streaming enabled
func isStreaming(modelRequest ModelRequest) bool {
	if v, ok := modelRequest["stream"]; ok {
		if stream, isBool := v.(bool); isBool && stream {
			return true
		}
	}
	return false
}

// getKVConnector gets the appropriate KV connector for a model server
func (r *Router) getKVConnector(modelServerName types.NamespacedName) (connectors.KVConnector, error) {
	modelServer := r.store.GetModelServer(modelServerName)
	if modelServer == nil {
		return nil, fmt.Errorf("model server %s not found", modelServerName)
	}

	// Determine connector type from ModelServer CRD.
	// If kvConnector is explicitly set, use it; otherwise infer from inferenceEngine.
	connectorType := v1alpha1.ConnectorTypeHTTP
	if modelServer.Spec.KVConnector != nil && modelServer.Spec.KVConnector.Type != "" {
		connectorType = modelServer.Spec.KVConnector.Type
	} else if modelServer.Spec.InferenceEngine == v1alpha1.SGLang {
		connectorType = connectors.ConnectorTypeSGLang
	} else if modelServer.Spec.InferenceEngine == v1alpha1.TensorRTLLM {
		connectorType = connectors.ConnectorTypeTensorRTLLM
	}

	connector := r.connectorFactory.GetConnector(connectorType)
	if connector == nil {
		return nil, fmt.Errorf("failed to get connector %s", connectorType)
	}

	return connector, nil
}

// proxyToPDDisaggregated handles PD disaggregated routing using KV connectors
func (r *Router) proxyToPDDisaggregated(
	c *gin.Context,
	req *http.Request,
	ctx *framework.Context,
	kvConnector connectors.KVConnector,
	modelRequest ModelRequest,
	port int32,
	timeout time.Duration,
) error {
	// Only stop retries when the original client request is cancelled;
	// connectors may use their own contexts internally.
	requestCtx := c.Request.Context()
	if err := requestCtx.Err(); err != nil {
		return markRequestContextCancellation(err)
	}
	// Get metrics recorder from context
	var metricsRecorder *metrics.RequestMetricsRecorder
	if recorder, exists := c.Get("metricsRecorder"); exists {
		if rec, ok := recorder.(*metrics.RequestMetricsRecorder); ok {
			metricsRecorder = rec
		}
	}

	// Try multiple prefill/decode pairs
	maxRetry := len(ctx.DecodePods)
	if len(ctx.PrefillPods) < maxRetry {
		maxRetry = len(ctx.PrefillPods)
	}

	// Set when an attempt fails with a captured (not yet written) decode upstream
	// error, so it can still be forwarded to the client below if every retry fails.
	var lastResponsesErr *connectors.DecodeUpstreamError

	for i := 0; i < maxRetry; i++ {
		if err := requestCtx.Err(); err != nil {
			return markRequestContextCancellation(err)
		}

		if ctx.PrefillPods[i] == nil || ctx.DecodePods[i] == nil {
			continue
		}
		prefillPod := ctx.PrefillPods[i].GetPod()
		decodePod := ctx.DecodePods[i].GetPod()
		accesslog.StartUpstreamAttempt(c, i+1, decodePod.Name, prefillPod.Name)

		// Build addresses for prefill and decode pods
		prefillAddr := net.JoinHostPort(prefillPod.Status.PodIP, strconv.Itoa(int(utils.EndpointPort(prefillPod, port))))
		decodeAddr := net.JoinHostPort(decodePod.Status.PodIP, strconv.Itoa(int(utils.EndpointPort(decodePod, port))))

		klog.V(4).Infof("Attempting PD disaggregated request: prefill=%s, decode=%s", prefillAddr, decodeAddr)

		// Build on-flight hooks so the connector can update the per-pod counters
		// at the precise point each phase starts and ends.
		prefillOnFlightPod := datastore.OnFlightPodOf(prefillPod)
		decodeOnFlightPod := datastore.OnFlightPodOf(decodePod)
		hooks := &connectors.OnFlightHooks{
			IncrPrefill: func() { r.store.IncrPodOnFlightRequests(prefillOnFlightPod) },
			DecrPrefill: func() { r.store.DecrPodOnFlightRequests(prefillOnFlightPod) },
			IncrDecode:  func() { r.store.IncrPodOnFlightRequests(decodeOnFlightPod) },
			DecrDecode:  func() { r.store.DecrPodOnFlightRequests(decodeOnFlightPod) },
		}

		// Execute the PD disaggregated proxy operation
		outputTokens, err := kvConnector.Proxy(c, modelRequest, prefillAddr, decodeAddr, timeout, hooks)
		if c.Writer.Written() {
			accesslog.SetUpstreamInfo(c, c.Writer.Status(), 0)
		}

		if err != nil {
			if requestErr := requestCtx.Err(); requestErr != nil {
				return markRequestContextCancellation(requestErr)
			}
			klog.Errorf("proxy failed for prefill pod %s, decode pod %s: %v",
				prefillPod.Name, decodePod.Name, err)

			if c.Writer.Written() {
				return err
			}

			var nonRetryable *connectors.NonRetryableError
			if errors.As(err, &nonRetryable) {
				return err
			}

			var responsesErr *connectors.DecodeUpstreamError
			if errors.As(err, &responsesErr) {
				// Retry all 4xx like 5xx: a 400 can still succeed on another
				// pair (e.g. mixed max_model_len during a rollout).
				lastResponsesErr = responsesErr
			}

			continue
		}

		// Record output tokens for rate limiting
		if outputTokens > 0 && r.loadRateLimiter != nil {
			r.loadRateLimiter.RecordOutputTokens(ctx.Model, outputTokens)
		}

		// Record output token metrics
		if metricsRecorder != nil {
			metricsRecorder.RecordOutputTokens(outputTokens)
		}

		// Record successful operation in cache
		r.scheduler.RunPostHooks(ctx, i)

		klog.V(4).Infof("kv connector run successful for prefill pod %s, decode pod %s, output tokens: %d",
			prefillPod.Name, decodePod.Name, outputTokens)

		return nil
	}

	if !c.Writer.Written() {
		// Every retry failed. Forward the last 5xx/connection response's actual
		// status/headers/body instead of a generic 500. 4xx is forwarded earlier,
		// so lastResponsesErr only holds 5xx here.
		if lastResponsesErr != nil {
			lastResponsesErr.WriteTo(c)
			return lastResponsesErr
		}
		c.AbortWithStatusJSON(http.StatusInternalServerError, "all prefill/decode attempts failed")
	}
	return fmt.Errorf("all prefill/decode attempts failed")
}

// handleFairnessScheduling handles the fairness scheduling flow for requests.
// The caller (HandlerFunc) validates that modelName has a registered
// ModelRoute before invoking this function, so Enqueue can never be reached
// for an unregistered model name.
func (r *Router) handleFairnessScheduling(c *gin.Context, modelRequest ModelRequest, requestID string, modelName string, inputTokens int) error {
	// Extract session ID from HTTP header for multi-turn conversation tracking.
	sessionHeader := r.store.GetSessionIDHeader()
	var sessionID string
	if sessionHeader != "" {
		sessionID = c.Request.Header.Get(sessionHeader)
	}
	// Use the request ID from header if available, otherwise fall back to the generated one
	if headerReqID := c.Request.Header.Get("X-Request-ID"); headerReqID != "" {
		requestID = headerReqID
	}

	var userId string
	if userIdVal, ok := c.Get(common.UserIdKey); ok {
		if s, ok := userIdVal.(string); ok {
			userId = s
		}
	}
	if userId == "" {
		klog.Warningf("user ID not found in request %s", requestID)
	}

	// logPrefix reflects the active scheduling strategy so log lines emitted from
	// this shared handler are attributed to the right queue (session boost vs
	// user fairness).
	logPrefix := "[FairnessScheduling]"
	if EnableSessionBoost {
		logPrefix = "[SessionBoost]"
	}

	klog.V(4).Infof("%s incoming request: reqID=%s user=%s model=%s",
		logPrefix, requestID, userId, modelName)

	// Create the request-scoped context that also drives the queue's cancellation
	// cleanup (CancelCh). The queue-wait deadline differs by strategy:
	//   - Fairness mode: bounded by FAIRNESS_QUEUE_TIMEOUT; exceeding it returns 504.
	//   - Session-boost mode: FAIRNESS_QUEUE_TIMEOUT does NOT apply. SESSION_BOOST_TIMEOUT
	//     (default 30s) bounds the wait and exceeding it returns 504; setting it to a
	//     non-positive value disables the timeout, leaving the request bounded only by
	//     client disconnect.
	var reqCtx context.Context
	var cancel context.CancelFunc
	if EnableSessionBoost {
		if r.sessionBoostTimeout > 0 {
			reqCtx, cancel = context.WithTimeout(c.Request.Context(), r.sessionBoostTimeout)
		} else {
			reqCtx, cancel = context.WithCancel(c.Request.Context())
		}
	} else {
		reqCtx, cancel = context.WithTimeout(c.Request.Context(), r.queueTimeout)
	}
	defer cancel()

	var pri float64
	var priorityOffset float64
	if EnableSessionBoost {
		// In session-boost mode the queue orders by session boost, not per-user
		// priority, so skip the token-tracker priority computation entirely.
		pri = 0
	} else if userId != "" {
		isResponses := c != nil && c.Request != nil && isResponsesRequest(c, c.Request)
		breakdown := r.calculateRequestPriority(userId, modelName, inputTokens, modelRequest, isResponses)
		pri = breakdown.finalPriority
		priorityOffset = breakdown.estimatedRequestCost
		klog.V(4).Infof(
			"%s calculated request priority: requestID=%s userID=%s model=%s historicalUsage=%.4f inputTokens=%.0f requestedOutputTokens=%.0f estimatedRequestCost=%.4f finalPriority=%.4f",
			logPrefix,
			requestID,
			userId,
			modelName,
			breakdown.historicalUsage,
			breakdown.inputTokens,
			breakdown.requestedOutputTokens,
			breakdown.estimatedRequestCost,
			breakdown.finalPriority,
		)
	} else {
		// Assign lowest priority to unauthenticated requests so they don't
		// starve authenticated users (lower value = higher priority).
		pri = math.MaxFloat64
	}
	var queueClosed atomic.Bool
	queueReq := &datastore.Request{
		UserID:         userId,
		ModelName:      modelName,
		SessionID:      sessionID,
		Priority:       pri,
		PriorityOffset: priorityOffset,
		RequestTime:    time.Now(),
		NotifyChan:     make(chan struct{}),
		CancelCh:       reqCtx.Done(),
		Cancel:         func() { queueClosed.Store(true); cancel() },
	}

	if err := r.store.Enqueue(queueReq); err != nil {
		klog.Errorf("%s failed to enqueue: reqID=%s sessionID=%s user=%s model=%s err=%v",
			logPrefix, requestID, sessionID, userId, modelName, err)
		c.AbortWithStatusJSON(http.StatusInternalServerError, fmt.Sprintf("failed to enqueue request: %v", err))
		return fmt.Errorf("failed to enqueue request: %v", err)
	}

	handleQueueCancellation := func() error {
		// Abandon() atomically coordinates with the dequeue loop: if admission raced
		// in first it releases the inflight permit we own; otherwise it marks the
		// request abandoned so the loop skips admission and no permit can leak.
		queueReq.Abandon()
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			// Exceeded the queue-wait timeout. In session-boost mode this is expected
			// load-shedding when SESSION_BOOST_TIMEOUT is set, and under sustained
			// overload it can fire for many requests, so log at a verbose level to avoid
			// flooding the logs. In fairness mode the FAIRNESS_QUEUE_TIMEOUT is unexpected
			// and logs at error level.
			if EnableSessionBoost {
				klog.V(2).Infof("%s request rejected after exceeding queue-wait timeout: reqID=%s sessionID=%s user=%s model=%s timeout=%v",
					logPrefix, requestID, sessionID, userId, modelName, r.sessionBoostTimeout)
			} else {
				klog.Errorf("%s request timed out in queue: reqID=%s sessionID=%s user=%s model=%s timeout=%v",
					logPrefix, requestID, sessionID, userId, modelName, r.queueTimeout)
			}
			c.AbortWithStatusJSON(http.StatusGatewayTimeout, "Request processing timed out in queue")
			return fmt.Errorf("request processing timed out in queue")
		}

		if errors.Is(context.Cause(c.Request.Context()), ErrForcedDrain) {
			requestErr := fmt.Errorf("request cancelled while waiting in queue: %w", reqCtx.Err())
			classifyRequestContextCancellation(c, requestErr)
			return markRequestContextCancellation(requestErr)
		}

		if queueClosed.Load() {
			klog.V(2).Infof("%s request rejected because the queue closed: reqID=%s sessionID=%s user=%s model=%s",
				logPrefix, requestID, sessionID, userId, modelName)
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, "Request queue closed while waiting")
			return fmt.Errorf("request queue closed while waiting")
		}

		requestErr := fmt.Errorf("request cancelled while waiting in queue: %w", reqCtx.Err())
		classifyRequestContextCancellation(c, requestErr)
		return markRequestContextCancellation(requestErr)
	}

	select {
	case <-queueReq.NotifyChan:
		if queueReq.Release != nil {
			defer queueReq.Release()
		}

		if reqCtx.Err() != nil {
			return handleQueueCancellation()
		}
		klog.V(4).Infof("%s request dequeued: reqID=%s user=%s model=%s sessionBoost=%v waitTime=%v",
			logPrefix, requestID, userId, modelName, queueReq.SessionBoost, time.Since(queueReq.RequestTime))
		lbErr := r.doLoadbalance(c, modelRequest)

		// After a successful proxy, mark the session request as completed so follow-up
		// requests from the same session get priority boost for prefix cache. Skip on
		// failure: a failed request did not warm any backend prefix cache.
		if lbErr == nil && sessionID != "" {
			r.store.MarkSessionRequestCompleted(modelName, sessionID)
		}
		return nil
	case <-reqCtx.Done():
		return handleQueueCancellation()
	}
}
