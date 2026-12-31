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
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/test/e2e/framework"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	sessionBoostHeader    = "X-Session-ID"
	sessionBoostModelName = "deepseek-session-boost"
	routerContainerName   = "kthena-router"
	// routerVerboseLogFlag enables the V(4) router logs that the tests assert on.
	routerVerboseLogFlag      = "--v=4"
	sessionBoostLogWaitPeriod = 30 * time.Second
)

// TestSessionBoostShared verifies the basic behavior of the session-boost scheduling strategy:
// requests are served through the per-model session-boost queue, and a follow-up request from a
// session whose previous turn completed is promoted, while first turns and requests without the
// session header are not.
func TestSessionBoostShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	if kthenaNamespace == "" {
		t.Skip("kthena namespace required for router deployment patch")
	}
	ctx := context.Background()

	enableRouterSessionBoost(t, testCtx, testNamespace, kthenaNamespace, sessionBoostHeader)

	// Session-boost state is per router replica, so log and metric assertions require a single replica.
	routerPods := utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace)
	require.Len(t, routerPods, 1, "session boost e2e expects a single kthena-router replica")
	routerPod := routerPods[0]

	chatURL, metricsURL, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closePF)

	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = testNamespace
	modelRoute.Name = sessionBoostModelName
	modelRoute.Spec.ModelName = sessionBoostModelName
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(context.Background(), createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	modelName := createdModelRoute.Spec.ModelName
	messages := []utils.ChatMessage{utils.NewChatMessage("user", "Hello")}
	utils.WaitForChatModelReady(t, chatURL, modelName, messages, 2*time.Minute)

	t.Run("RequestsServedThroughQueue", func(t *testing.T) {
		const numRequests = 3
		labels := map[string]string{"model": modelName}

		baseline, err := backendmetrics.ParseMetricsURL(metricsURL)
		require.NoError(t, err, "Failed to fetch baseline metrics")
		baselineDequeue := utils.GetCounterValue(baseline, "kthena_router_session_boost_queue_dequeue_total", labels)
		baselineDuration := utils.GetHistogramCount(baseline, "kthena_router_session_boost_queue_duration_seconds", labels)

		for range numRequests {
			sendSessionBoostChat(t, chatURL, modelName, messages, nil)
		}

		require.Eventually(t, func() bool {
			current, err := backendmetrics.ParseMetricsURL(metricsURL)
			if err != nil {
				return false
			}
			dequeueDelta := utils.GetCounterValue(current, "kthena_router_session_boost_queue_dequeue_total", labels) - baselineDequeue
			durationDelta := utils.GetHistogramCount(current, "kthena_router_session_boost_queue_duration_seconds", labels) - baselineDuration
			queueSize := utils.GetGaugeValue(current, "kthena_router_session_boost_queue_size", labels)
			inflight := utils.GetGaugeValue(current, "kthena_router_session_boost_queue_inflight", labels)
			t.Logf("session boost queue: dequeue delta=%.0f, duration count delta=%d, size=%.0f, inflight=%.0f (expected %d, %d, 0, 0)",
				dequeueDelta, durationDelta, queueSize, inflight, numRequests, numRequests)
			return dequeueDelta == numRequests && durationDelta == numRequests && queueSize == 0 && inflight == 0
		}, 15*time.Second, time.Second, "session boost queue metrics did not reflect the served requests")
	})

	t.Run("FollowUpRequestIsBoosted", func(t *testing.T) {
		sessionID := "sb-follow-up-" + utils.RandomString(6)
		headers := map[string]string{sessionBoostHeader: sessionID}
		promoted := sessionBoostPromotedLog(sessionID)
		since := metav1.Now()

		sendSessionBoostChat(t, chatURL, modelName, messages, headers)
		require.Zero(t, countRouterPodLogs(t, testCtx, kthenaNamespace, routerPod, since, promoted),
			"the first turn of a session must not be boosted")

		followUp := append(append([]utils.ChatMessage{}, messages...),
			utils.NewChatMessage("assistant", "Hi!"),
			utils.NewChatMessage("user", "Tell me about Kubernetes"))
		sendSessionBoostChat(t, chatURL, modelName, followUp, headers)
		waitForRouterPodLogs(t, testCtx, kthenaNamespace, routerPod, since, promoted, 1)
	})

	t.Run("NewSessionIsNotBoosted", func(t *testing.T) {
		completedSession := "sb-completed-" + utils.RandomString(6)
		newSession := "sb-new-" + utils.RandomString(6)
		since := metav1.Now()

		sendSessionBoostChat(t, chatURL, modelName, messages, map[string]string{sessionBoostHeader: completedSession})
		sendSessionBoostChat(t, chatURL, modelName, messages, map[string]string{sessionBoostHeader: newSession})
		// A follow-up of the completed session acts as a marker that the router logs above have been flushed.
		sendSessionBoostChat(t, chatURL, modelName, messages, map[string]string{sessionBoostHeader: completedSession})
		waitForRouterPodLogs(t, testCtx, kthenaNamespace, routerPod, since, sessionBoostPromotedLog(completedSession), 1)

		require.Zero(t, countRouterPodLogs(t, testCtx, kthenaNamespace, routerPod, since, sessionBoostPromotedLog(newSession)),
			"a session must not be boosted by the completion of a different session")
	})

	t.Run("RequestWithoutSessionHeaderIsNotBoosted", func(t *testing.T) {
		// Pod log SinceTime has second granularity, so compare against a baseline instead of zero.
		since := metav1.Now()
		boostLog := "[SessionBoost] session boost:"
		baseline := countRouterPodLogs(t, testCtx, kthenaNamespace, routerPod, since, boostLog)
		for range 2 {
			sendSessionBoostChat(t, chatURL, modelName, messages, nil)
		}
		require.Equal(t, baseline, countRouterPodLogs(t, testCtx, kthenaNamespace, routerPod, since, boostLog),
			"requests without the session header must not be boosted")
	})

	t.Run("UnknownModelReturnsNotFound", func(t *testing.T) {
		resp := utils.SendChatRequestWithURL(t, chatURL, "session-boost-unknown-model", messages)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, "unexpected response body: %s", string(body))
	})
}

// enableRouterSessionBoost enables session boost on the kthena-router Deployment, raises the log
// verbosity so boost decisions are logged, and restores the original container spec on cleanup.
// sessionHeaders sets the ordered list of header names in one environment variable.
func enableRouterSessionBoost(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace, kthenaNamespace, sessionHeaders string, extraEnv ...corev1.EnvVar) {
	t.Helper()
	patchRouterContainer(t, testCtx, testNamespace, kthenaNamespace, "session boost", func(_ *corev1.PodSpec, c *corev1.Container) {
		env := make([]corev1.EnvVar, 0, len(c.Env)+2+len(extraEnv))
		for _, e := range c.Env {
			// Fairness scheduling is mutually exclusive with session boost.
			if e.Name == "ENABLE_FAIRNESS_SCHEDULING" || e.Name == "ENABLE_SESSION_BOOST" || strings.HasPrefix(e.Name, "SESSION_BOOST_") {
				continue
			}
			env = append(env, e)
		}
		env = append(env,
			corev1.EnvVar{Name: "ENABLE_SESSION_BOOST", Value: "true"},
			corev1.EnvVar{Name: "SESSION_BOOST_HEADER", Value: sessionHeaders},
		)
		c.Env = append(env, extraEnv...)
		c.Args = append(append([]string{}, c.Args...), routerVerboseLogFlag)
	})
}

// patchRouterContainer applies mutate to the kthena-router pod spec and container, waits for the
// rollout and the router webhook, and restores the original pod spec on cleanup. feature is only
// used in log and failure messages.
func patchRouterContainer(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace, kthenaNamespace, feature string, mutate func(spec *corev1.PodSpec, c *corev1.Container)) {
	t.Helper()
	ctx := context.Background()

	deploy, err := testCtx.KubeClient.AppsV1().Deployments(kthenaNamespace).Get(ctx, utils.RouterDeploymentName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get kthena-router deployment")
	require.NotNil(t, findContainer(deploy, routerContainerName), "kthena-router container not found")
	original := deploy.Spec.Template.Spec.DeepCopy()

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Restoring kthena-router deployment without %s...", feature)
		err := utils.UpdateDeploymentAndWaitForRollout(cleanupCtx, testCtx.KubeClient, kthenaNamespace, utils.RouterDeploymentName, func(d *appsv1.Deployment) {
			d.Spec.Template.Spec = *original.DeepCopy()
		}, utils.RouterRolloutTimeout)
		if err != nil {
			t.Logf("Warning: Failed to restore kthena-router deployment: %v", err)
			return
		}
		// The rollouts replaced the router pod that the suite-wide port-forwards were bound to.
		if err := framework.RestartRouterPortForwards(kthenaNamespace); err != nil {
			t.Logf("Warning: Failed to re-establish suite-wide router port-forwards: %v", err)
		}
		if err := utils.WaitForKthenaRouterModelRouteValidatingWebhook(cleanupCtx, testCtx.KthenaClient, testNamespace, routercontext.ModelServer1_5bName, "router-webhook-probe-", 3*time.Second, 4*time.Minute, t.Logf); err != nil {
			t.Logf("Warning: kthena-router webhook not ready after restore: %v", err)
		}
	})

	t.Logf("Enabling %s on kthena-router deployment...", feature)
	err = utils.UpdateDeploymentAndWaitForRollout(ctx, testCtx.KubeClient, kthenaNamespace, utils.RouterDeploymentName, func(d *appsv1.Deployment) {
		if c := findContainer(d, routerContainerName); c != nil {
			mutate(&d.Spec.Template.Spec, c)
		}
	}, utils.RouterRolloutTimeout)
	require.NoError(t, err, "Failed to enable %s on kthena-router", feature)

	require.NoError(t, utils.WaitForKthenaRouterModelRouteValidatingWebhook(ctx, testCtx.KthenaClient, testNamespace, routercontext.ModelServer1_5bName, "router-webhook-probe-", 3*time.Second, 4*time.Minute, t.Logf),
		"kthena-router ModelRoute validating webhook did not become ready after enabling %s", feature)
}

// sendSessionBoostChat sends a single chat request without retries, so that every measured request
// is counted exactly once by the session-boost queue metrics and logs.
func sendSessionBoostChat(t *testing.T, url, modelName string, messages []utils.ChatMessage, headers map[string]string) {
	t.Helper()
	status, body, err := doSessionBoostChat(url, modelName, messages, utils.DefaultChatMaxTokens, headers, 30*time.Second)
	require.NoError(t, err, "Failed to send chat request")
	require.Equal(t, http.StatusOK, status, "unexpected chat response: %s", body)
}

// doSessionBoostChat sends a single chat request without retries and returns the response status
// and body. It does not assert, so it can be used from goroutines.
func doSessionBoostChat(url, modelName string, messages []utils.ChatMessage, maxTokens int, headers map[string]string, timeout time.Duration) (int, string, error) {
	body, err := json.Marshal(utils.ChatCompletionsRequest{
		Model:     modelName,
		Messages:  messages,
		MaxTokens: maxTokens,
	})
	if err != nil {
		return 0, "", err
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(respBody), nil
}

func findContainer(deploy *appsv1.Deployment, name string) *corev1.Container {
	for i := range deploy.Spec.Template.Spec.Containers {
		if deploy.Spec.Template.Spec.Containers[i].Name == name {
			return &deploy.Spec.Template.Spec.Containers[i]
		}
	}
	return nil
}

// sessionBoostPromotedLog is the V(4) router log emitted when a request of the session is boosted.
func sessionBoostPromotedLog(sessionID string) string {
	return fmt.Sprintf("[SessionBoost] session boost: sessionID=%s promoted", sessionID)
}

func countRouterPodLogs(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace string, pod corev1.Pod, since metav1.Time, substring string) int {
	t.Helper()
	count, err := countPodLogs(testCtx, kthenaNamespace, pod, since, substring)
	require.NoError(t, err, "Failed to read kthena-router logs")
	return count
}

func waitForRouterPodLogs(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace string, pod corev1.Pod, since metav1.Time, substring string, want int) {
	t.Helper()
	require.Eventually(t, func() bool {
		count, err := countPodLogs(testCtx, kthenaNamespace, pod, since, substring)
		return err == nil && count == want
	}, sessionBoostLogWaitPeriod, time.Second, "expected %d occurrence(s) of %q in kthena-router logs", want, substring)
}

func routerPodLogs(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace string, pod corev1.Pod, since metav1.Time) string {
	t.Helper()
	logs, err := podLogs(testCtx, kthenaNamespace, pod, since)
	require.NoError(t, err, "Failed to read kthena-router logs")
	return logs
}

func countPodLogs(testCtx *routercontext.RouterTestContext, namespace string, pod corev1.Pod, since metav1.Time, substring string) (int, error) {
	logs, err := podLogs(testCtx, namespace, pod, since)
	if err != nil {
		return 0, err
	}
	return strings.Count(logs, substring), nil
}

func podLogs(testCtx *routercontext.RouterTestContext, namespace string, pod corev1.Pod, since metav1.Time) (string, error) {
	logs, err := testCtx.KubeClient.CoreV1().Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container: routerContainerName,
		SinceTime: &since,
	}).Do(context.Background()).Raw()
	if err != nil {
		return "", err
	}
	return string(logs), nil
}
