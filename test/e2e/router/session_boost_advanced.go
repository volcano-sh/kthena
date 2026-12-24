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
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	sessionBoostMockName = "session-boost-mock"
	// sessionBoostMockModel is both the ModelRoute model name and the model served by the mock, so
	// the session-boost queue (keyed by the requested model) counts the mock pods as its backends.
	sessionBoostMockModel = "kthena-mock-session-boost"
	// sessionBoostMockTokenLatency is the mock's inter-token latency (see LLM-Mock-session-boost.yaml).
	sessionBoostMockTokenLatency = 100 * time.Millisecond

	sessionBoostAdvancedTimeout     = 5 * time.Second
	sessionBoostAdvancedMaxSessions = 2
)

const (
	sessionBoostQueueSizeMetric      = "kthena_router_session_boost_queue_size"
	sessionBoostQueueInflightMetric  = "kthena_router_session_boost_queue_inflight"
	sessionBoostQueueCancelledMetric = "kthena_router_session_boost_queue_cancelled_total"
)

// chatResult is the outcome of a chat request sent from a background goroutine.
type chatResult struct {
	name     string
	status   int
	body     string
	err      error
	duration time.Duration
}

// sessionBoostAdvancedEnv holds what the session-boost backpressure subtests share.
type sessionBoostAdvancedEnv struct {
	testCtx         *routercontext.RouterTestContext
	testNamespace   string
	kthenaNamespace string
	routerPod       corev1.Pod
	chatURL         string
	metricsURL      string
}

// TestSessionBoostAdvancedShared verifies the session-boost backpressure behavior against a
// dedicated single-replica mock backend whose response time is controlled by the prompt length:
// the per-pod inflight limit, priority of boosted follow-ups in a saturated queue, client
// cancellation and queue-wait timeout of queued requests, LRU eviction of completed sessions,
// and scaling of the inflight limit with the number of backend pods.
func TestSessionBoostAdvancedShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	if kthenaNamespace == "" {
		t.Skip("kthena namespace required for router deployment patch")
	}
	ctx := context.Background()

	deployment := utils.LoadYAMLFromFile[appsv1.Deployment](filepath.Join(routercontext.TestDataDir, "LLM-Mock-session-boost.yaml"))
	deployment.Namespace = testNamespace
	_, err := testCtx.KubeClient.AppsV1().Deployments(testNamespace).Create(ctx, deployment, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create session boost mock deployment")
	t.Cleanup(func() {
		if err := testCtx.KubeClient.AppsV1().Deployments(testNamespace).Delete(context.Background(), sessionBoostMockName, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete Deployment %s/%s: %v", testNamespace, sessionBoostMockName, err)
		}
	})

	modelServer := utils.LoadYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(routercontext.TestDataDir, "ModelServer-session-boost.yaml"))
	modelServer.Namespace = testNamespace
	// The previous test may have just restarted the router, and its cleanup only probes the ModelRoute webhook.
	require.NoError(t, utils.WaitForKthenaRouterModelServerValidatingWebhook(ctx, testCtx.KthenaClient, modelServer, 3*time.Second, 4*time.Minute, t.Logf),
		"kthena-router ModelServer validating webhook did not become ready")
	_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, modelServer, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create session boost ModelServer")
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Delete(context.Background(), sessionBoostMockName, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelServer %s/%s: %v", testNamespace, sessionBoostMockName, err)
		}
	})

	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = testNamespace
	modelRoute.Name = sessionBoostMockName
	modelRoute.Spec.ModelName = sessionBoostMockModel
	modelRoute.Spec.Rules[0].TargetModels[0].ModelServerName = sessionBoostMockName
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)
	_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create session boost ModelRoute")
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(context.Background(), sessionBoostMockName, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", testNamespace, sessionBoostMockName, err)
		}
	})

	utils.WaitForDeploymentReady(t, ctx, testCtx.KubeClient, testNamespace, sessionBoostMockName, 1, 2*time.Minute)

	const (
		claudeHeader = "X-Claude-Code-Session-Id"
		threadHeader = "thread-id"
	)
	enableRouterSessionBoost(t, testCtx, testNamespace, kthenaNamespace,
		claudeHeader+","+threadHeader+","+sessionBoostHeader,
		corev1.EnvVar{Name: "SESSION_BOOST_INFLIGHT_PER_POD", Value: "1"},
		corev1.EnvVar{Name: "SESSION_BOOST_TIMEOUT", Value: sessionBoostAdvancedTimeout.String()},
		corev1.EnvVar{Name: "SESSION_BOOST_MAX_SESSIONS", Value: fmt.Sprint(sessionBoostAdvancedMaxSessions)},
	)

	routerPods := utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace)
	require.Len(t, routerPods, 1, "session boost e2e expects a single kthena-router replica")

	chatURL, metricsURL, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closePF)

	env := &sessionBoostAdvancedEnv{
		testCtx:         testCtx,
		testNamespace:   testNamespace,
		kthenaNamespace: kthenaNamespace,
		routerPod:       routerPods[0],
		chatURL:         chatURL,
		metricsURL:      metricsURL,
	}
	utils.WaitForChatModelReady(t, chatURL, sessionBoostMockModel, shortSessionBoostMessages(), 2*time.Minute)

	t.Run("FirstNonEmptySessionHeader", func(t *testing.T) {
		env.waitForQueueIdle(t)
		suffix := utils.RandomString(8)
		a, b, b2 := "sb-a-"+suffix, "sb-b-"+suffix, "sb-b2-"+suffix
		steps := []struct {
			headers map[string]string
			boosted bool
		}{
			{map[string]string{threadHeader: b}, false},
			{map[string]string{claudeHeader: a, threadHeader: b}, false}, // A new session wins over a completed thread.
			{map[string]string{claudeHeader: a}, true},
			{map[string]string{threadHeader: b}, true},
			{map[string]string{claudeHeader: a, threadHeader: b2}, true},
			{map[string]string{threadHeader: b2}, false}, // Only the selected ID was recorded.
		}
		since := metav1.Now()
		for i, step := range steps {
			step.headers["X-Request-ID"] = fmt.Sprintf("sb-headers-%s-%d", suffix, i+1)
			sendSessionBoostChat(t, chatURL, sessionBoostMockModel, shortSessionBoostMessages(), step.headers)
			env.waitForQueueIdle(t)
		}

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			logs, err := podLogs(testCtx, kthenaNamespace, env.routerPod, since)
			require.NoError(c, err, "Failed to read kthena-router logs")
			for _, step := range steps {
				id := step.headers["X-Request-ID"]
				prefix := "[SessionBoost] request dequeued: reqID=" + id + " "
				if !assert.Equal(c, 1, strings.Count(logs, prefix), "dequeue count for %s", id) {
					continue
				}
				_, rest, _ := strings.Cut(logs, prefix)
				line, _, _ := strings.Cut(rest, "\n")
				assert.Contains(c, line, fmt.Sprintf(" sessionBoost=%t ", step.boosted), "request %s", id)
			}
			for id, count := range map[string]int{a: 2, b: 1, b2: 0} {
				assert.Equal(c, count, strings.Count(logs, sessionBoostPromotedLog(id)), "promotion count for %s", id)
			}
		}, sessionBoostLogWaitPeriod, time.Second)
	})

	// With SESSION_BOOST_INFLIGHT_PER_POD=1 and one backend pod, a single request occupies the
	// only inflight slot and the following ones wait in the queue.
	t.Run("InflightLimitPerPod", func(t *testing.T) {
		env.waitForQueueIdle(t)
		results, sampled := env.sendConcurrentAndSample(t, 4, 10)
		for _, r := range results {
			require.NoError(t, r.err, "request %s failed", r.name)
			require.Equal(t, http.StatusOK, r.status, "request %s: %s", r.name, r.body)
		}
		require.Equal(t, 1.0, sampled.maxInflight, "inflight must not exceed SESSION_BOOST_INFLIGHT_PER_POD x pods")
		require.GreaterOrEqual(t, sampled.maxQueueSize, 1.0, "requests beyond the inflight limit should wait in the queue")
		env.waitForQueueIdle(t)
	})

	t.Run("BoostedFollowUpIsDequeuedFirst", func(t *testing.T) {
		env.waitForQueueIdle(t)
		sessionID := "sb-priority-" + utils.RandomString(6)
		since := metav1.Now()
		sendSessionBoostChat(t, chatURL, sessionBoostMockModel, shortSessionBoostMessages(), map[string]string{sessionBoostHeader: sessionID})

		blocker := env.startBlocker(t, 3*time.Second)
		results := make(chan chatResult, 3)
		var wg sync.WaitGroup
		// Each request carries its own X-Request-ID so its admission can be found in the
		// router's "request dequeued" log. With a single inflight slot a queued request is
		// only admitted after the previous one has released the slot, so the log order is
		// the dequeue order.
		requestIDs := map[string]string{}
		send := func(name, session string) {
			requestIDs[name] = "sb-priority-" + name + "-" + utils.RandomString(6)
			env.sendAsync(&wg, results, name, shortSessionBoostMessages(),
				map[string]string{sessionBoostHeader: session, "X-Request-ID": requestIDs[name]}, 30*time.Second)
		}
		for i := range 2 {
			send(fmt.Sprintf("new-session-%d", i), "sb-new-"+utils.RandomString(6))
			env.waitForQueueSize(t, float64(i+1))
		}
		send("follow-up", sessionID)
		env.waitForQueueSize(t, 3)

		wg.Wait()
		close(results)
		requireBlockerOK(t, blocker)
		for r := range results {
			require.NoError(t, r.err, "request %s failed", r.name)
			require.Equal(t, http.StatusOK, r.status, "request %s: %s", r.name, r.body)
		}

		logs := routerPodLogs(t, testCtx, kthenaNamespace, env.routerPod, since)
		dequeuedAt := func(name string) int {
			idx := strings.Index(logs, fmt.Sprintf("request dequeued: reqID=%s ", requestIDs[name]))
			require.GreaterOrEqual(t, idx, 0, "request %s (reqID=%s) was not dequeued", name, requestIDs[name])
			return idx
		}
		followUp := dequeuedAt("follow-up")
		for i := range 2 {
			name := fmt.Sprintf("new-session-%d", i)
			require.Less(t, followUp, dequeuedAt(name), "the boosted follow-up should be dequeued before %s, which was queued earlier", name)
		}
		require.Equal(t, 1, strings.Count(logs, sessionBoostPromotedLog(sessionID)))
		env.waitForQueueIdle(t)
	})

	t.Run("ClientCancelWhileQueued", func(t *testing.T) {
		env.waitForQueueIdle(t)
		baseline := env.scrapeCounter(t, sessionBoostQueueCancelledMetric)
		blocker := env.startBlocker(t, 4*time.Second)

		_, _, err := doSessionBoostChat(chatURL, sessionBoostMockModel, shortSessionBoostMessages(), utils.DefaultChatMaxTokens, nil, time.Second)
		require.Error(t, err, "the client should give up while the request is still queued")

		env.requireQueueCleanupWhileBlocked(t, baseline, "the cancelled request")

		requireBlockerOK(t, blocker)
		env.waitForQueueIdle(t)
		sendSessionBoostChat(t, chatURL, sessionBoostMockModel, shortSessionBoostMessages(), nil)
	})

	t.Run("QueueWaitTimeoutReturnsGatewayTimeout", func(t *testing.T) {
		env.waitForQueueIdle(t)
		baseline := env.scrapeCounter(t, sessionBoostQueueCancelledMetric)
		blocker := env.startBlocker(t, sessionBoostAdvancedTimeout+5*time.Second)

		start := time.Now()
		status, body, err := doSessionBoostChat(chatURL, sessionBoostMockModel, shortSessionBoostMessages(), utils.DefaultChatMaxTokens, nil, 30*time.Second)
		waited := time.Since(start)
		require.NoError(t, err)
		require.Equal(t, http.StatusGatewayTimeout, status, "unexpected response body: %s", body)
		require.GreaterOrEqual(t, waited, sessionBoostAdvancedTimeout, "the request should be rejected only after SESSION_BOOST_TIMEOUT")

		env.requireQueueCleanupWhileBlocked(t, baseline, "the timed-out request")

		requireBlockerOK(t, blocker)
		env.waitForQueueIdle(t)
	})

	t.Run("LeastRecentlyCompletedSessionIsEvicted", func(t *testing.T) {
		env.waitForQueueIdle(t)
		suffix := utils.RandomString(6)
		sessions := []string{"sb-lru-a-" + suffix, "sb-lru-b-" + suffix, "sb-lru-c-" + suffix}
		since := metav1.Now()
		// SESSION_BOOST_MAX_SESSIONS=2: completing a third session evicts the first one.
		for _, s := range sessions {
			sendSessionBoostChat(t, chatURL, sessionBoostMockModel, shortSessionBoostMessages(), map[string]string{sessionBoostHeader: s})
		}
		waitForRouterPodLogs(t, testCtx, kthenaNamespace, env.routerPod, since, fmt.Sprintf("[SessionTracker] evicted LRU session %q", sessions[0]), 1)

		sendSessionBoostChat(t, chatURL, sessionBoostMockModel, shortSessionBoostMessages(), map[string]string{sessionBoostHeader: sessions[0]})
		sendSessionBoostChat(t, chatURL, sessionBoostMockModel, shortSessionBoostMessages(), map[string]string{sessionBoostHeader: sessions[2]})
		waitForRouterPodLogs(t, testCtx, kthenaNamespace, env.routerPod, since, sessionBoostPromotedLog(sessions[2]), 1)
		require.Zero(t, countRouterPodLogs(t, testCtx, kthenaNamespace, env.routerPod, since, sessionBoostPromotedLog(sessions[0])),
			"an evicted session must not be boosted")
	})

	// Runs last because it scales the mock backend out.
	t.Run("InflightLimitScalesWithPods", func(t *testing.T) {
		env.waitForQueueIdle(t)
		require.NoError(t, utils.UpdateDeploymentAndWaitForRollout(ctx, testCtx.KubeClient, testNamespace, sessionBoostMockName, func(d *appsv1.Deployment) {
			d.Spec.Replicas = ptr.To[int32](2)
		}, 2*time.Minute), "Failed to scale out the session boost mock")

		// The router learns about the new pod asynchronously, so retry the burst until the
		// higher limit is observed. It must never exceed SESSION_BOOST_INFLIGHT_PER_POD x pods.
		// The condition runs in a separate goroutine, so it records the highest inflight value
		// and the limit is asserted afterwards on the test goroutine.
		var maxObserved float64
		require.Eventually(t, func() bool {
			results, sampled := env.sendConcurrentAndSample(t, 4, 10)
			maxObserved = max(maxObserved, sampled.maxInflight)
			for _, r := range results {
				if r.err != nil || r.status != http.StatusOK {
					t.Logf("request %s: status=%d err=%v body=%s", r.name, r.status, r.err, r.body)
					return false
				}
			}
			t.Logf("observed max inflight=%.0f with 2 backend pods", sampled.maxInflight)
			return sampled.maxInflight == 2
		}, 2*time.Minute, time.Second, "inflight limit should scale to SESSION_BOOST_INFLIGHT_PER_POD x 2 pods")
		require.LessOrEqual(t, maxObserved, 2.0, "inflight must not exceed SESSION_BOOST_INFLIGHT_PER_POD x pods")
		env.waitForQueueIdle(t)
	})
}

// shortSessionBoostMessages returns a one-word prompt that the mock answers almost immediately.
func shortSessionBoostMessages() []utils.ChatMessage {
	return []utils.ChatMessage{utils.NewChatMessage("user", "Hello")}
}

// slowSessionBoostRequest returns a prompt and max_tokens for which the echo-mode mock takes
// about d to respond, because each echoed word costs one inter-token latency.
func slowSessionBoostRequest(d time.Duration) ([]utils.ChatMessage, int) {
	words := int(d/sessionBoostMockTokenLatency) + 1
	return []utils.ChatMessage{utils.NewChatMessage("user", strings.TrimSpace(strings.Repeat("hold ", words)))}, words
}

// startBlocker sends a request that occupies an inflight slot for about d and waits until it
// has been admitted. The returned channel yields its result.
func (e *sessionBoostAdvancedEnv) startBlocker(t *testing.T, d time.Duration) <-chan chatResult {
	t.Helper()
	messages, maxTokens := slowSessionBoostRequest(d)
	result := make(chan chatResult, 1)
	go func() {
		start := time.Now()
		status, body, err := doSessionBoostChat(e.chatURL, sessionBoostMockModel, messages, maxTokens, nil, d+30*time.Second)
		result <- chatResult{name: "blocker", status: status, body: body, err: err, duration: time.Since(start)}
	}()
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		return err == nil && e.gauge(m, sessionBoostQueueInflightMetric) == 1 && e.gauge(m, sessionBoostQueueSizeMetric) == 0
	}, 10*time.Second, 50*time.Millisecond, "blocker request was not admitted")
	return result
}

func requireBlockerOK(t *testing.T, blocker <-chan chatResult) {
	t.Helper()
	r := <-blocker
	require.NoError(t, r.err, "blocker request failed")
	require.Equal(t, http.StatusOK, r.status, "blocker request: %s", r.body)
}

// sendAsync sends a chat request in the background and reports its result when it completes.
func (e *sessionBoostAdvancedEnv) sendAsync(wg *sync.WaitGroup, results chan<- chatResult, name string, messages []utils.ChatMessage, headers map[string]string, timeout time.Duration) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		status, body, err := doSessionBoostChat(e.chatURL, sessionBoostMockModel, messages, utils.DefaultChatMaxTokens, headers, timeout)
		results <- chatResult{name: name, status: status, body: body, err: err, duration: time.Since(start)}
	}()
}

type queueSamples struct {
	maxInflight  float64
	maxQueueSize float64
}

// sendConcurrentAndSample sends n concurrent requests that each take about tokens inter-token
// latencies, and samples the queue gauges until all of them complete.
func (e *sessionBoostAdvancedEnv) sendConcurrentAndSample(t *testing.T, n, tokens int) ([]chatResult, queueSamples) {
	t.Helper()
	messages, maxTokens := slowSessionBoostRequest(time.Duration(tokens-1) * sessionBoostMockTokenLatency)
	results := make(chan chatResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, body, err := doSessionBoostChat(e.chatURL, sessionBoostMockModel, messages, maxTokens, nil, 30*time.Second)
			results <- chatResult{name: fmt.Sprintf("request-%d", i), status: status, body: body, err: err}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	var sampled queueSamples
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for running := true; running; {
		select {
		case <-done:
			running = false
		case <-ticker.C:
			m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
			if err != nil {
				continue
			}
			sampled.maxInflight = max(sampled.maxInflight, e.gauge(m, sessionBoostQueueInflightMetric))
			sampled.maxQueueSize = max(sampled.maxQueueSize, e.gauge(m, sessionBoostQueueSizeMetric))
		}
	}
	close(results)
	var out []chatResult
	for r := range results {
		out = append(out, r)
	}
	return out, sampled
}

func (e *sessionBoostAdvancedEnv) waitForQueueSize(t *testing.T, want float64) {
	t.Helper()
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		return err == nil && e.gauge(m, sessionBoostQueueSizeMetric) == want
	}, 10*time.Second, 50*time.Millisecond, "session boost queue size did not reach %.0f", want)
}

func (e *sessionBoostAdvancedEnv) waitForQueueIdle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		return err == nil && e.gauge(m, sessionBoostQueueSizeMetric) == 0 && e.gauge(m, sessionBoostQueueInflightMetric) == 0
	}, 30*time.Second, 200*time.Millisecond, "session boost queue did not become idle")
}

// requireQueueCleanupWhileBlocked waits until one more request has been counted as cancelled
// and the queue is empty, and requires that this happened while the blocker still held the
// only inflight slot, i.e. the abandoned request was removed without waiting for capacity.
func (e *sessionBoostAdvancedEnv) requireQueueCleanupWhileBlocked(t *testing.T, baseline float64, what string) {
	t.Helper()
	var inflightAtCleanup float64
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		if err != nil {
			return false
		}
		if e.counter(m, sessionBoostQueueCancelledMetric)-baseline != 1 || e.gauge(m, sessionBoostQueueSizeMetric) != 0 {
			return false
		}
		inflightAtCleanup = e.gauge(m, sessionBoostQueueInflightMetric)
		return true
	}, 15*time.Second, 200*time.Millisecond, "%s should be removed from the queue and counted as cancelled", what)
	require.Equal(t, 1.0, inflightAtCleanup, "%s should be removed from the queue while the blocker still holds the inflight slot", what)
}

func (e *sessionBoostAdvancedEnv) scrapeCounter(t *testing.T, name string) float64 {
	t.Helper()
	m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
	require.NoError(t, err, "Failed to fetch router metrics")
	return e.counter(m, name)
}

func (e *sessionBoostAdvancedEnv) gauge(m map[string]*dto.MetricFamily, name string) float64 {
	return utils.GetGaugeValue(m, name, map[string]string{"model": sessionBoostMockModel})
}

func (e *sessionBoostAdvancedEnv) counter(m map[string]*dto.MetricFamily, name string) float64 {
	return utils.GetCounterValue(m, name, map[string]string{"model": sessionBoostMockModel})
}
