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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	pdPrefillDurationMetric = "kthena_router_request_prefill_duration_seconds"
	pdDecodeDurationMetric  = "kthena_router_request_decode_duration_seconds"
	pdChatCompletionsPath   = "/v1/chat/completions"
	pdMetricsWaitPeriod     = 30 * time.Second

	// pdPoolLabelKey groups the pods of several ModelServings under a single ModelServer.
	pdPoolLabelKey = "e2e.kthena.io/pd-pool"
	// pdAdvancedRequests is the number of requests sent per scenario. Scores are not evenly
	// spread across idle decode pods (one pod is typically tried first for ~85% of requests),
	// so this is large enough for every decode pod of the ModelServer to be tried first.
	pdAdvancedRequests = 60
	// pdInjectedFailureMessage is the body of the simulator's injected server_error (HTTP 503).
	pdInjectedFailureMessage = "The server is overloaded or not ready yet."
	// pdAllAttemptsFailedMessage is returned by the router when no prefill/decode pair succeeded
	// and no decode upstream error is available to forward.
	pdAllAttemptsFailedMessage = "all prefill/decode attempts failed"
)

var (
	// pdSuccessLogPattern matches the V(4) router log emitted after a prefill/decode pair served a request.
	pdSuccessLogPattern = regexp.MustCompile(`kv connector run successful for prefill pod (\S+), decode pod (\S+),`)
	// pdFailureLogPattern matches the router error log emitted when a prefill/decode pair failed.
	pdFailureLogPattern = regexp.MustCompile(`proxy failed for prefill pod (\S+), decode pod (\S+):`)
	// pdInjectedFailureArgs make the simulator fail every inference request with HTTP 503.
	pdInjectedFailureArgs = []string{"--failure-injection-rate=100", "--failure-types=server_error"}
)

// pdPair is a prefill/decode pod pair reported by the router logs.
type pdPair struct {
	prefill string
	decode  string
}

// pdChatResponse is the raw outcome of a single chat request.
type pdChatResponse struct {
	status int
	header http.Header
	body   string
}

// verifyPDDisaggregatedChat verifies that non-streaming and streaming chat requests are served
// through the prefill/decode disaggregated path: both responses must carry generated content and
// the router must record one prefill and one decode phase per request.
func verifyPDDisaggregatedChat(t *testing.T, chatURL, metricsURL, modelName string) {
	t.Helper()
	prefillBefore, decodeBefore, err := pdPhaseCounts(metricsURL, modelName)
	require.NoError(t, err, "Failed to read PD phase metrics")

	resp, err := sendPDChat(chatURL, modelName, "Hello", false)
	require.NoError(t, err, "Failed to send non-streaming chat request")
	require.Equal(t, http.StatusOK, resp.status, "unexpected non-streaming response: %s", resp.body)
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.body), &completion), "non-streaming response is not a chat completion: %s", resp.body)
	require.NotEmpty(t, completion.Choices, "non-streaming response has no choices: %s", resp.body)
	require.NotEmpty(t, completion.Choices[0].Message.Content, "non-streaming response has no content: %s", resp.body)
	require.Positive(t, completion.Usage.CompletionTokens, "non-streaming response reports no completion tokens: %s", resp.body)

	resp, err = sendPDChat(chatURL, modelName, "Hello", true)
	require.NoError(t, err, "Failed to send streaming chat request")
	require.Equal(t, http.StatusOK, resp.status, "unexpected streaming response: %s", resp.body)
	require.Contains(t, resp.header.Get("Content-Type"), "text/event-stream", "streaming response is not an event stream")
	content, done, err := parseChatStream(resp.body)
	require.NoError(t, err, "Failed to parse streaming response: %s", resp.body)
	require.True(t, done, "streaming response did not end with [DONE]: %s", resp.body)
	require.NotEmpty(t, content, "streaming response has no content: %s", resp.body)

	// Phase metrics are only recorded by the KV connectors, so they prove that both requests
	// went through a prefill pod and then a decode pod. They are recorded after the response is
	// written, hence the wait.
	var prefillAfter, decodeAfter uint64
	require.Eventually(t, func() bool {
		var err error
		prefillAfter, decodeAfter, err = pdPhaseCounts(metricsURL, modelName)
		return err == nil && prefillAfter >= prefillBefore+2 && decodeAfter >= decodeBefore+2
	}, pdMetricsWaitPeriod, time.Second, "expected 2 more prefill and decode phases")
	t.Logf("PD phases for %s: prefill %d -> %d, decode %d -> %d", modelName, prefillBefore, prefillAfter, decodeBefore, decodeAfter)
}

// TestModelRoutePrefillDecodeAdvancedShared verifies PD disaggregated scheduling across several
// PD groups: prefill/decode pairs never cross a group, a failed pair is retried on another
// pair, and the expected error is returned to the client once every pair has failed.
func TestModelRoutePrefillDecodeAdvancedShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	if kthenaNamespace == "" {
		t.Skip("kthena namespace required for router deployment patch")
	}

	// The pair selection is only logged at V(4).
	patchRouterContainer(t, testCtx, testNamespace, kthenaNamespace, "verbose logging", func(c *corev1.Container) {
		c.Args = append(append([]string{}, c.Args...), routerVerboseLogFlag)
	})
	routerPods := utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace)
	require.Len(t, routerPods, 1, "PD e2e expects a single kthena-router replica")
	routerPod := routerPods[0]

	chatURL, _, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closePF)

	suffix := utils.RandomString(5)
	pool := "pd-adv-" + suffix
	healthy := deployPDModelServing(t, testCtx, testNamespace, "pd-ok-"+suffix, pool, 2, nil, nil)
	faultyDecode := deployPDModelServing(t, testCtx, testNamespace, "pd-bad-d-"+suffix, pool, 1, nil, pdInjectedFailureArgs)
	faultyPrefill := deployPDModelServing(t, testCtx, testNamespace, "pd-bad-p-"+suffix, "", 1, pdInjectedFailureArgs, nil)
	for _, name := range []string{healthy, faultyDecode, faultyPrefill} {
		utils.WaitForModelServingReady(t, context.Background(), testCtx.KthenaClient, testNamespace, name)
	}
	pods := listPDPods(t, testCtx, testNamespace, healthy, faultyDecode, faultyPrefill)

	t.Run("PairsStayWithinPDGroup", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, healthy,
			map[string]string{workloadv1alpha1.ModelServingNameLabelKey: healthy})
		waitForPDChatStatus(t, chatURL, modelName, http.StatusOK, "")

		since := metav1.Now()
		for i := 0; i < pdAdvancedRequests; i++ {
			sendPDChatExpectStatus(t, chatURL, modelName, i, http.StatusOK)
		}

		pairs := pdPairsFromLogs(t, testCtx, kthenaNamespace, routerPod, since, pdSuccessLogPattern, pods.of(healthy))
		require.GreaterOrEqual(t, len(pairs), pdAdvancedRequests, "expected a served pair per request")
		decodeGroups := map[string]int{}
		for _, pair := range pairs {
			pods.requireSameGroup(t, pair)
			decodeGroups[pods.group(pair.decode)]++
		}
		t.Logf("Requests served per PD group: %v", decodeGroups)
		require.Len(t, decodeGroups, 2, "expected both PD groups to serve requests, got %v", decodeGroups)
	})

	t.Run("RetriesAnotherPairWhenDecodeFails", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, pool,
			map[string]string{pdPoolLabelKey: pool})
		waitForPDChatStatus(t, chatURL, modelName, http.StatusOK, "")

		since := metav1.Now()
		for i := 0; i < pdAdvancedRequests; i++ {
			sendPDChatExpectStatus(t, chatURL, modelName, i, http.StatusOK)
		}

		poolPods := pods.of(healthy, faultyDecode)
		failed := pdPairsFromLogs(t, testCtx, kthenaNamespace, routerPod, since, pdFailureLogPattern, poolPods)
		require.NotEmpty(t, failed, "expected the faulty decode pod to be tried at least once")
		for _, pair := range failed {
			require.Equal(t, faultyDecode, pods.servingOf(pair.decode), "only the faulty decode pod should fail: %+v", pair)
			pods.requireSameGroup(t, pair)
		}
		served := pdPairsFromLogs(t, testCtx, kthenaNamespace, routerPod, since, pdSuccessLogPattern, poolPods)
		t.Logf("Failed attempts on the faulty decode pod: %d, served requests: %d", len(failed), len(served))
		require.GreaterOrEqual(t, len(served), pdAdvancedRequests, "expected a served pair per request")
		for _, pair := range served {
			require.Equal(t, healthy, pods.servingOf(pair.decode), "the faulty decode pod must not serve requests: %+v", pair)
			pods.requireSameGroup(t, pair)
		}
	})

	t.Run("ForwardsDecodeErrorWhenAllPairsFail", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, faultyDecode,
			map[string]string{workloadv1alpha1.ModelServingNameLabelKey: faultyDecode})
		since := metav1.Now()
		waitForPDChatStatus(t, chatURL, modelName, http.StatusServiceUnavailable, pdInjectedFailureMessage)

		failed := pdPairsFromLogs(t, testCtx, kthenaNamespace, routerPod, since, pdFailureLogPattern, pods.of(faultyDecode))
		require.NotEmpty(t, failed, "expected a failed attempt on the faulty decode pod")
	})

	t.Run("ReturnsErrorWhenAllPrefillsFail", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, faultyPrefill,
			map[string]string{workloadv1alpha1.ModelServingNameLabelKey: faultyPrefill})
		since := metav1.Now()
		waitForPDChatStatus(t, chatURL, modelName, http.StatusInternalServerError, pdAllAttemptsFailedMessage)

		failed := pdPairsFromLogs(t, testCtx, kthenaNamespace, routerPod, since, pdFailureLogPattern, pods.of(faultyPrefill))
		require.NotEmpty(t, failed, "expected a failed attempt on the faulty prefill pod")
	})
}

// deployPDModelServing creates a single-node PD ModelServing with the given number of PD groups.
// A non-empty pool label lets one ModelServer select several ModelServings; prefillArgs and
// decodeArgs are appended to the simulator arguments of the corresponding role.
func deployPDModelServing(t *testing.T, testCtx *routercontext.RouterTestContext, namespace, name, pool string, groups int32, prefillArgs, decodeArgs []string) string {
	t.Helper()
	modelServing := utils.LoadYAMLFromFile[workloadv1alpha1.ModelServing](filepath.Join(routercontext.TestDataDir, modelServingVLLMPDDisaggregationFixture))
	modelServing.Name = name
	modelServing.Namespace = namespace
	modelServing.Spec.Replicas = ptr.To(groups)
	for i := range modelServing.Spec.Template.Roles {
		role := &modelServing.Spec.Template.Roles[i]
		if pool != "" {
			role.EntryTemplate.Metadata.Labels[pdPoolLabelKey] = pool
		}
		extraArgs := decodeArgs
		if role.Name == "prefill" {
			extraArgs = prefillArgs
		}
		container := &role.EntryTemplate.Spec.Containers[0]
		container.Args = append(container.Args, extraArgs...)
	}

	_, err := testCtx.KthenaClient.WorkloadV1alpha1().ModelServings(namespace).Create(context.Background(), modelServing, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelServing %s", name)
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.WorkloadV1alpha1().ModelServings(namespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelServing %s/%s: %v", namespace, name, err)
		}
	})
	return name
}

// deployPDRoute creates a PD ModelServer selecting the given pod labels and a ModelRoute named
// after it, and returns the ModelRoute model name.
func deployPDRoute(t *testing.T, testCtx *routercontext.RouterTestContext, namespace string, useGatewayAPI bool, kthenaNamespace, name string, matchLabels map[string]string) string {
	t.Helper()
	ctx := context.Background()

	modelServer := utils.LoadYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(routercontext.TestDataDir, modelServerVLLMPDDisaggregationFixture))
	modelServer.Name = name
	modelServer.Namespace = namespace
	modelServer.Spec.WorkloadSelector.MatchLabels = matchLabels
	_, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(namespace).Create(ctx, modelServer, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelServer %s", name)
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(namespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelServer %s/%s: %v", namespace, name, err)
		}
	})

	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, modelRouteVLLMPDDisaggregationFixture))
	modelRoute.Name = name
	modelRoute.Namespace = namespace
	modelRoute.Spec.ModelName = name
	modelRoute.Spec.Rules[0].TargetModels[0].ModelServerName = name
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)
	_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(namespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute %s", name)
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(namespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", namespace, name, err)
		}
	})
	return name
}

// pdPods indexes the pods of the PD ModelServings under test by name.
type pdPods map[string]corev1.Pod

func listPDPods(t *testing.T, testCtx *routercontext.RouterTestContext, namespace string, modelServings ...string) pdPods {
	t.Helper()
	selector := fmt.Sprintf("%s in (%s)", workloadv1alpha1.ModelServingNameLabelKey, strings.Join(modelServings, ","))
	pods := pdPods{}
	for _, pod := range utils.ListPodsByLabel(t, testCtx.KubeClient, namespace, selector) {
		pods[pod.Name] = pod
	}
	require.NotEmpty(t, pods, "no pods found for ModelServings %v", modelServings)
	return pods
}

// of returns the names of the pods owned by the given ModelServings.
func (p pdPods) of(modelServings ...string) map[string]bool {
	names := map[string]bool{}
	for name, pod := range p {
		for _, ms := range modelServings {
			if pod.Labels[workloadv1alpha1.ModelServingNameLabelKey] == ms {
				names[name] = true
			}
		}
	}
	return names
}

func (p pdPods) group(name string) string {
	return p[name].Labels[workloadv1alpha1.GroupNameLabelKey]
}

func (p pdPods) servingOf(name string) string {
	return p[name].Labels[workloadv1alpha1.ModelServingNameLabelKey]
}

// requireSameGroup requires the pair to be a prefill pod and a decode pod of the same PD group.
func (p pdPods) requireSameGroup(t *testing.T, pair pdPair) {
	t.Helper()
	const roleLabel = "modelserving.volcano.sh/rolename"
	require.Equal(t, "P-instance", p[pair.prefill].Labels[roleLabel], "%s is not a prefill pod", pair.prefill)
	require.Equal(t, "D-instance", p[pair.decode].Labels[roleLabel], "%s is not a decode pod", pair.decode)
	require.NotEmpty(t, p.group(pair.decode), "decode pod %s has no PD group", pair.decode)
	require.Equal(t, p.group(pair.decode), p.group(pair.prefill), "prefill pod %s and decode pod %s are in different PD groups", pair.prefill, pair.decode)
}

// pdPairsFromLogs returns the prefill/decode pairs matched by pattern in the router logs since the
// given time, keeping only pairs whose decode pod is in decodePods.
func pdPairsFromLogs(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace string, routerPod corev1.Pod, since metav1.Time, pattern *regexp.Regexp, decodePods map[string]bool) []pdPair {
	t.Helper()
	var pairs []pdPair
	for _, match := range pattern.FindAllStringSubmatch(routerPodLogs(t, testCtx, kthenaNamespace, routerPod, since), -1) {
		if decodePods[match[2]] {
			pairs = append(pairs, pdPair{prefill: match[1], decode: match[2]})
		}
	}
	return pairs
}

// waitForPDChatStatus waits until the route is programmed and a request returns the expected
// status with a body containing bodySubstring.
func waitForPDChatStatus(t *testing.T, chatURL, modelName string, status int, bodySubstring string) {
	t.Helper()
	var last *pdChatResponse
	var lastErr error
	require.Eventually(t, func() bool {
		last, lastErr = sendPDChat(chatURL, modelName, "Hello", false)
		return lastErr == nil && last.status == status && strings.Contains(last.body, bodySubstring)
	}, 3*time.Minute, 2*time.Second, "model %s did not return HTTP %d with %q", modelName, status, bodySubstring)
	t.Logf("Model %s returned HTTP %d: %s", modelName, last.status, last.body)
}

// sendPDChatExpectStatus sends one non-streaming request with a unique prompt, so that the
// prefix cache does not pin all requests to the same pods.
func sendPDChatExpectStatus(t *testing.T, chatURL, modelName string, i, status int) {
	t.Helper()
	resp, err := sendPDChat(chatURL, modelName, fmt.Sprintf("PD request %d %s", i, utils.RandomString(8)), false)
	require.NoError(t, err, "Failed to send chat request %d", i)
	require.Equal(t, status, resp.status, "unexpected response for request %d: %s", i, resp.body)
}

// sendPDChat sends a single chat request without retries.
func sendPDChat(chatURL, modelName, prompt string, stream bool) (*pdChatResponse, error) {
	body, err := json.Marshal(utils.ChatCompletionsRequest{
		Model:     modelName,
		Messages:  []utils.ChatMessage{utils.NewChatMessage("user", prompt)},
		Stream:    stream,
		MaxTokens: utils.DefaultChatMaxTokens,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, chatURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &pdChatResponse{status: resp.StatusCode, header: resp.Header, body: string(respBody)}, nil
}

// parseChatStream concatenates the delta content of a chat completions event stream and reports
// whether the stream was terminated by [DONE].
func parseChatStream(body string) (string, bool, error) {
	var content strings.Builder
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		data, ok := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return content.String(), true, nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return "", false, fmt.Errorf("invalid stream chunk %q: %w", data, err)
		}
		for _, choice := range chunk.Choices {
			content.WriteString(choice.Delta.Content)
		}
	}
	return content.String(), false, scanner.Err()
}

// pdPhaseCounts returns the number of successful prefill and decode phases recorded by the router
// for the model.
func pdPhaseCounts(metricsURL, modelName string) (uint64, uint64, error) {
	metrics, err := backendmetrics.ParseMetricsURL(metricsURL)
	if err != nil {
		return 0, 0, err
	}
	labels := map[string]string{"model": modelName, "path": pdChatCompletionsPath, "status_code": "200"}
	return utils.GetHistogramCount(metrics, pdPrefillDurationMetric, labels),
		utils.GetHistogramCount(metrics, pdDecodeDurationMetric, labels), nil
}
