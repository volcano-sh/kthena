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
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// fairnessSecondModel is routed to the same mock as fairnessModel but has its own
	// fairness queue and token usage.
	fairnessSecondModel = "kthena-mock-fairness-second"

	// fairnessRequestNumWeight is FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT. It is far larger
	// than the token usage of the test requests, so the number of recent requests of a
	// user dominates its priority.
	fairnessRequestNumWeight = 1000
	// fairnessMaxQPS is FAIRNESS_MAX_QPS in QPS mode.
	fairnessMaxQPS = 2

	fairnessCancelledMetric = "kthena_router_fairness_queue_cancelled_total"
)

// TestFairnessSchedulingAdvanced verifies fairness scheduling behavior beyond the basic flow:
// per-model queues and usage, client cancellation while queued, request-count weighting,
// the fixed-rate QPS mode, and requests without a user identity.
func TestFairnessSchedulingAdvanced(t *testing.T) {
	suffix := utils.RandomString(5)
	key := newFairnessSigningKey(t)
	jwksURL := deployFairnessJWKS(t, key)
	deployFairnessBackend(t)
	createFairnessModelRoute(t, fairnessMockName+"-second", fairnessSecondModel)
	routerConfig := createFairnessRouterConfig(t, "fairness-advanced-config-"+suffix, jwksURL)

	t.Run("ConcurrencyGated", func(t *testing.T) {
		env := startFairnessRouter(t, key, routerConfig,
			corev1.EnvVar{Name: "FAIRNESS_MAX_CONCURRENT", Value: fmt.Sprint(fairnessMaxConcurrent)},
			corev1.EnvVar{Name: "FAIRNESS_QUEUE_TIMEOUT", Value: "30s"},
			corev1.EnvVar{Name: "FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT", Value: fmt.Sprint(fairnessRequestNumWeight)},
		)
		second := *env
		second.model = fairnessSecondModel
		second.waitForModelReady(t)

		t.Run("ModelsAreScheduledIndependently", func(t *testing.T) {
			env.waitForQueueIdle(t)
			second.waitForQueueIdle(t)

			// A busy slot of one model does not hold back requests for another model.
			blocker := env.startBlocker(t, 5*time.Second)
			second.chat(t, "fairness-other-model-"+utils.RandomString(6), "", shortFairnessMessages(), utils.DefaultChatMaxTokens)
			select {
			case r := <-blocker:
				t.Fatalf("request for %s waited for the slot of %s (blocker finished after %v)", fairnessSecondModel, fairnessModel, r.duration)
			default:
			}
			requireBlockerOK(t, blocker)

			// Usage of one model does not lower the priority of the user on another model,
			// so both users are served in arrival order there.
			heavyUser, lightUser := "fairness-heavy-"+utils.RandomString(6), "fairness-light-"+utils.RandomString(6)
			messages, maxTokens := echoFairnessRequest(time.Second)
			for range 2 {
				env.chat(t, heavyUser, "", messages, maxTokens)
			}
			dequeuedAt := second.admissionOrder(t, []queuedRequest{
				{name: "heavy", user: heavyUser},
				{name: "light", user: lightUser},
			})
			require.Less(t, dequeuedAt("heavy"), dequeuedAt("light"),
				"usage on %s must not lower the priority of the user on %s", fairnessModel, fairnessSecondModel)
			second.waitForQueueIdle(t)
		})

		t.Run("CancelledRequestIsNotAdmitted", func(t *testing.T) {
			env.waitForQueueIdle(t)
			since := metav1.Now()
			baseline := env.scrape(t)
			blocker := env.startBlocker(t, 5*time.Second)
			// The dispatcher takes the filler off the queue while it waits for the slot, so
			// the cancelled request is still queued when the client goes away.
			dequeued := env.dequeuedCount(t)
			results := make(chan chatResult, 1)
			var wg sync.WaitGroup
			env.chatAsync(t, &wg, results, "filler", "fairness-filler-"+utils.RandomString(6), shortFairnessMessages(), utils.DefaultChatMaxTokens)
			env.waitForDequeuedCount(t, dequeued+1)

			requestID := "fairness-cancelled-" + utils.RandomString(6)
			_, _, err := doSessionBoostChat(env.chatURL, env.model, shortFairnessMessages(), utils.DefaultChatMaxTokens,
				env.userHeaders(t, "fairness-cancel-"+utils.RandomString(6), requestID), time.Second)
			require.Error(t, err, "the client should give up while the request is queued")

			requireBlockerOK(t, blocker)
			wg.Wait()
			close(results)
			for r := range results {
				require.NoError(t, r.err, "request %s failed", r.name)
				require.Equal(t, http.StatusOK, r.status, "request %s: %s", r.name, r.body)
			}
			require.Eventually(t, func() bool {
				m, err := backendmetrics.ParseMetricsURL(env.metricsURL)
				return err == nil && env.counter(m, fairnessCancelledMetric)-env.counter(baseline, fairnessCancelledMetric) == 1 &&
					env.gauge(m, fairnessQueueSizeMetric) == 0 && env.gauge(m, fairnessQueueInflightMetric) == 0
			}, 15*time.Second, 200*time.Millisecond, "the cancelled request should be dropped from the fairness queue")

			logs := routerPodLogs(t, testCtx, kthenaNamespace, env.routerPod, since)
			require.NotContains(t, logs, fmt.Sprintf("request dequeued: reqID=%s ", requestID), "a cancelled request must not be admitted")
			env.chat(t, "fairness-after-cancel-"+utils.RandomString(6), "", shortFairnessMessages(), utils.DefaultChatMaxTokens)
		})

		t.Run("RequestCountRaisesPriorityValue", func(t *testing.T) {
			env.waitForQueueIdle(t)
			chattyUser, bulkyUser := "fairness-chatty-"+utils.RandomString(6), "fairness-bulky-"+utils.RandomString(6)

			var chattyTokens float64
			for range 3 {
				chattyTokens += env.chatUsage(t, chattyUser, shortFairnessMessages(), utils.DefaultChatMaxTokens)
			}
			bulkyMessages, bulkyMaxTokens := echoFairnessRequest(1500 * time.Millisecond)
			bulkyTokens := env.chatUsage(t, bulkyUser, bulkyMessages, bulkyMaxTokens)
			// With token usage alone the chatty user would be served first.
			require.Less(t, chattyTokens, bulkyTokens, "the chatty user must have used fewer tokens than the bulky user")

			dequeuedAt := env.admissionOrder(t, []queuedRequest{
				{name: "chatty", user: chattyUser},
				{name: "bulky", user: bulkyUser},
			})
			require.Less(t, dequeuedAt("bulky"), dequeuedAt("chatty"),
				"with FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT the user with fewer recent requests should be served first")
			env.waitForQueueIdle(t)
		})
	})

	t.Run("QPSModeWithoutAuthentication", func(t *testing.T) {
		// The installed router configuration has no authentication, so requests carry no user.
		env := startFairnessRouter(t, nil, "",
			corev1.EnvVar{Name: "FAIRNESS_MAX_CONCURRENT", Value: "0"},
			corev1.EnvVar{Name: "FAIRNESS_MAX_QPS", Value: fmt.Sprint(fairnessMaxQPS)},
			corev1.EnvVar{Name: "FAIRNESS_QUEUE_TIMEOUT", Value: "30s"},
		)

		t.Run("DequeueRateIsLimited", func(t *testing.T) {
			env.waitForQueueIdle(t)
			const numRequests = 6
			baseline := env.scrape(t)
			results := make(chan chatResult, numRequests)
			var wg sync.WaitGroup
			for i := range numRequests {
				env.chatAsync(t, &wg, results, fmt.Sprintf("request-%d", i), "", shortFairnessMessages(), utils.DefaultChatMaxTokens)
			}
			wg.Wait()
			close(results)

			var durations []time.Duration
			for r := range results {
				require.NoError(t, r.err, "request %s failed", r.name)
				require.Equal(t, http.StatusOK, r.status, "request %s: %s", r.name, r.body)
				durations = append(durations, r.duration)
			}
			// The first request is released on arrival and a pending tick may release one
			// more right away; every further request waits for the next tick.
			interval := time.Second / fairnessMaxQPS
			require.GreaterOrEqual(t, slices.Max(durations), (numRequests-3)*interval,
				"requests should be released at most FAIRNESS_MAX_QPS per second (durations: %v)", durations)
			current := env.scrape(t)
			require.Equal(t, float64(numRequests), env.counter(current, fairnessQueueDequeueMetric)-env.counter(baseline, fairnessQueueDequeueMetric))
			require.Zero(t, env.gauge(current, fairnessQueueInflightMetric), "QPS mode does not gate admission on in-flight requests")
		})

		t.Run("RequestsWithoutUserAreServedInArrivalOrder", func(t *testing.T) {
			env.waitForQueueIdle(t)
			const numRequests = 4
			since := metav1.Now()
			baseline := env.scrape(t)
			enqueued := func(m map[string]*dto.MetricFamily) float64 {
				return env.counter(m, fairnessQueueDequeueMetric) - env.counter(baseline, fairnessQueueDequeueMetric) +
					env.gauge(m, fairnessQueueSizeMetric)
			}

			results := make(chan chatResult, numRequests)
			var wg sync.WaitGroup
			requestIDs := make([]string, numRequests)
			for i := range requestIDs {
				requestIDs[i] = fmt.Sprintf("fairness-anonymous-%d-%s", i, utils.RandomString(6))
				env.chatAsyncWithID(t, &wg, results, requestIDs[i], "", requestIDs[i], shortFairnessMessages(), utils.DefaultChatMaxTokens)
				require.Eventually(t, func() bool {
					m, err := backendmetrics.ParseMetricsURL(env.metricsURL)
					return err == nil && enqueued(m) == float64(i+1)
				}, 10*time.Second, 20*time.Millisecond, "request %s was not enqueued", requestIDs[i])
			}
			wg.Wait()
			close(results)
			for r := range results {
				require.NoError(t, r.err, "request %s failed", r.name)
				require.Equal(t, http.StatusOK, r.status, "request %s: %s", r.name, r.body)
			}

			logs := routerPodLogs(t, testCtx, kthenaNamespace, env.routerPod, since)
			previous := -1
			for _, id := range requestIDs {
				idx := strings.Index(logs, fmt.Sprintf("request dequeued: reqID=%s user= model=%s ", id, env.model))
				require.GreaterOrEqual(t, idx, 0, "request %s was not dequeued without a user", id)
				require.Greater(t, idx, previous, "requests without a user should be served in arrival order")
				previous = idx
			}
		})
	})
}

// chatUsage sends a chat request as user and returns the weighted token usage the router
// records for it, using the default FAIRNESS_INPUT_TOKEN_WEIGHT and FAIRNESS_OUTPUT_TOKEN_WEIGHT.
func (e *fairnessEnv) chatUsage(t *testing.T, user string, messages []utils.ChatMessage, maxTokens int) float64 {
	t.Helper()
	status, body, err := doSessionBoostChat(e.chatURL, e.model, messages, maxTokens, e.userHeaders(t, user, ""), 30*time.Second)
	require.NoError(t, err, "Failed to send chat request")
	require.Equal(t, http.StatusOK, status, "unexpected chat response: %s", body)
	var resp struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &resp), "unexpected chat response: %s", body)
	require.Positive(t, resp.Usage.PromptTokens, "the response must report token usage: %s", body)
	return float64(resp.Usage.PromptTokens) + 2*float64(resp.Usage.CompletionTokens)
}
