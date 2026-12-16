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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	pdPrefillDurationMetric = "kthena_router_request_prefill_duration_seconds"
	pdDecodeDurationMetric  = "kthena_router_request_decode_duration_seconds"
	pdChatCompletionsPath   = "/v1/chat/completions"
	pdMetricsWaitPeriod     = 30 * time.Second

	// pdPoolLabelKey groups the pods of several ModelServings under a single ModelServer.
	pdPoolLabelKey = "e2e.kthena.io/pd-pool"
	// pdBatchRequests is the number of requests sent per batch. The router uses the random
	// scheduler in these tests, so each request tries a uniformly chosen decode pod first: a
	// batch misses one of two PD groups with probability 2^-9, and never tries the faulty decode
	// pod first (one of three decode pods) with probability (2/3)^10, about 1.7%.
	pdBatchRequests = 10
	// pdMaxBatches bounds the batches sent until every PD group, or the faulty decode pod, has
	// been tried first. It keeps a spurious failure below a probability of 1e-8.
	pdMaxBatches = 5
	// pdLogWaitPeriod bounds how long router log lines take to become readable through the
	// Kubernetes log endpoint.
	pdLogWaitPeriod = 30 * time.Second
	// pdInjectedFailureMessage is the body of the simulator's injected server_error (HTTP 503).
	pdInjectedFailureMessage = "The server is overloaded or not ready yet."
	// pdAllAttemptsFailedMessage is returned by the router when no prefill/decode pair succeeded
	// and no upstream error response is available to forward.
	pdAllAttemptsFailedMessage = "all prefill/decode attempts failed"
	// pdUnreachablePrefillPort is a port the prefill simulator listens on instead of the
	// ModelServer workload port, so that prefill requests fail to connect.
	pdUnreachablePrefillPort = 8001
	// pdSchedulerConfigDir is where the random scheduler config is mounted in the router.
	pdSchedulerConfigDir = "/etc/kthena/e2e-scheduler"
)

var (
	// pdSuccessLogPattern matches the V(4) router log emitted after a prefill/decode pair served a request.
	pdSuccessLogPattern = regexp.MustCompile(`kv connector run successful for prefill pod (?P<prefill>\S+), decode pod (?P<decode>\S+),`)
	// pdFailureLogPattern matches the router error log emitted when a prefill/decode pair failed.
	pdFailureLogPattern = regexp.MustCompile(`proxy failed for prefill pod (?P<prefill>\S+), decode pod (?P<decode>\S+):`)
	// pdAccessLogPattern matches the router access log of a successful chat request and captures
	// the pair it reports.
	pdAccessLogPattern = regexp.MustCompile(`"POST /v1/chat/completions HTTP/1\.1" 200 .*selected_pod=(?P<decode>\S+) selected_prefill_pod=(?P<prefill>\S+)`)
	// pdInjectedFailureArgs make the simulator fail every inference request with HTTP 503.
	pdInjectedFailureArgs = []string{"--failure-injection-rate=100", "--failure-types=server_error"}
	// pdDecodeFailures makes the decode simulator fail every request with HTTP 503.
	pdDecodeFailures = func(role string, c *corev1.Container) {
		if role == "decode" {
			c.Args = append(c.Args, pdInjectedFailureArgs...)
		}
	}
	// pdUnreachablePrefill makes the prefill simulator listen on a port other than the
	// ModelServer workload port, so the router fails to connect without an upstream response.
	pdUnreachablePrefill = func(role string, c *corev1.Container) {
		if role != "prefill" {
			return
		}
		for i, arg := range c.Args {
			if strings.HasPrefix(arg, "--port=") {
				c.Args[i] = fmt.Sprintf("--port=%d", pdUnreachablePrefillPort)
			}
		}
		c.Ports = []corev1.ContainerPort{{ContainerPort: pdUnreachablePrefillPort}}
		c.ReadinessProbe.HTTPGet.Port = intstr.FromInt32(pdUnreachablePrefillPort)
	}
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

	// The pair selection is only logged at V(4). The random scheduler makes every decode pod
	// equally likely to be tried first, so that each PD group and the faulty decode pod are used.
	schedulerConfig := createPDSchedulerConfig(t, testCtx, kthenaNamespace)
	patchRouterContainer(t, testCtx, testNamespace, kthenaNamespace, "verbose logging and random scheduling", func(spec *corev1.PodSpec, c *corev1.Container) {
		spec.Volumes = append(spec.Volumes, corev1.Volume{
			Name: schedulerConfig,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: schedulerConfig}},
			},
		})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: schedulerConfig, MountPath: pdSchedulerConfigDir, ReadOnly: true})
		c.Args = append(append([]string{}, c.Args...), routerVerboseLogFlag,
			"--router-config="+pdSchedulerConfigDir+"/"+utils.RouterConfigKey)
	})
	routerPods := utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace)
	require.Len(t, routerPods, 1, "PD e2e expects a single kthena-router replica")
	logs := pdRouterLogs{testCtx: testCtx, namespace: kthenaNamespace, pod: routerPods[0].Name}

	chatURL, _, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closePF)

	suffix := utils.RandomString(5)
	pool := "pd-adv-" + suffix
	healthy := deployPDModelServing(t, testCtx, testNamespace, "pd-ok-"+suffix, pool, 2, nil)
	faultyDecode := deployPDModelServing(t, testCtx, testNamespace, "pd-bad-d-"+suffix, pool, 1, pdDecodeFailures)
	unreachablePrefill := deployPDModelServing(t, testCtx, testNamespace, "pd-bad-p-"+suffix, "", 1, pdUnreachablePrefill)
	for _, name := range []string{healthy, faultyDecode, unreachablePrefill} {
		utils.WaitForModelServingReady(t, context.Background(), testCtx.KthenaClient, testNamespace, name)
	}
	pods := listPDPods(t, testCtx, testNamespace, healthy, faultyDecode, unreachablePrefill)

	t.Run("PairsStayWithinPDGroup", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, healthy,
			map[string]string{workloadv1alpha1.ModelServingNameLabelKey: healthy})
		healthyPods := pods.of(healthy)
		warmup := time.Now()
		waitForPDChatStatus(t, chatURL, modelName, http.StatusOK, "")
		// The warmup pair is logged after its response, so wait for it before starting a batch.
		logs.waitForPairs(t, warmup, pdSuccessLogPattern, healthyPods, 1)

		decodeGroups := map[string]int{}
		sent := 0
		for batch := 0; len(decodeGroups) < 2; batch++ {
			require.Less(t, batch, pdMaxBatches, "expected both PD groups to serve requests, got %v after %d requests", decodeGroups, sent)
			start := time.Now()
			sendPDBatch(t, chatURL, modelName, sent, http.StatusOK)
			sent += pdBatchRequests

			pairs := logs.waitForPairs(t, start, pdSuccessLogPattern, healthyPods, pdBatchRequests)
			require.Len(t, pairs, pdBatchRequests, "expected exactly one served pair per request")
			logs.requireAccessLogPairs(t, start, healthyPods, pairs)
			for _, pair := range pairs {
				pods.requireSameGroup(t, pair)
				decodeGroups[pods.group(pair.decode)]++
			}
		}
		t.Logf("Requests served per PD group: %v", decodeGroups)
	})

	t.Run("RetriesAnotherPairWhenDecodeFails", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, pool,
			map[string]string{pdPoolLabelKey: pool})
		poolPods := pods.of(healthy, faultyDecode)
		warmup := time.Now()
		waitForPDChatStatus(t, chatURL, modelName, http.StatusOK, "")
		logs.waitForPairs(t, warmup, pdSuccessLogPattern, poolPods, 1)

		failedAttempts := 0
		sent := 0
		for batch := 0; failedAttempts == 0; batch++ {
			require.Less(t, batch, pdMaxBatches, "expected the faulty decode pod to be tried in %d requests", sent)
			start := time.Now()
			sendPDBatch(t, chatURL, modelName, sent, http.StatusOK)
			sent += pdBatchRequests

			served := logs.waitForPairs(t, start, pdSuccessLogPattern, poolPods, pdBatchRequests)
			require.Len(t, served, pdBatchRequests, "expected exactly one served pair per request")
			// After a retry the access log must report the pair that served the request.
			logs.requireAccessLogPairs(t, start, poolPods, served)
			for _, pair := range served {
				require.Equal(t, healthy, pods.servingOf(pair.decode), "the faulty decode pod must not serve requests: %+v", pair)
				pods.requireSameGroup(t, pair)
			}
			// A failed attempt is logged before the request is retried, so it is readable once
			// the pair that served the request is.
			failed, err := logs.pairs(start, pdFailureLogPattern, poolPods)
			require.NoError(t, err, "Failed to read kthena-router logs")
			require.LessOrEqual(t, len(failed), pdBatchRequests, "expected at most one failed attempt per request")
			for _, pair := range failed {
				require.Equal(t, faultyDecode, pods.servingOf(pair.decode), "only the faulty decode pod should fail: %+v", pair)
				pods.requireSameGroup(t, pair)
			}
			failedAttempts += len(failed)
		}
		t.Logf("Failed attempts on the faulty decode pod: %d in %d requests", failedAttempts, sent)
	})

	t.Run("ForwardsDecodeErrorWhenAllPairsFail", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, faultyDecode,
			map[string]string{workloadv1alpha1.ModelServingNameLabelKey: faultyDecode})
		start := time.Now()
		waitForPDChatStatus(t, chatURL, modelName, http.StatusServiceUnavailable, pdInjectedFailureMessage)

		for _, pair := range logs.waitForPairs(t, start, pdFailureLogPattern, pods.of(faultyDecode), 1) {
			pods.requireSameGroup(t, pair)
		}
	})

	t.Run("ReturnsErrorWhenPrefillIsUnreachable", func(t *testing.T) {
		modelName := deployPDRoute(t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace, unreachablePrefill,
			map[string]string{workloadv1alpha1.ModelServingNameLabelKey: unreachablePrefill})
		start := time.Now()
		waitForPDChatStatus(t, chatURL, modelName, http.StatusInternalServerError, pdAllAttemptsFailedMessage)

		for _, pair := range logs.waitForPairs(t, start, pdFailureLogPattern, pods.of(unreachablePrefill), 1) {
			pods.requireSameGroup(t, pair)
		}
	})
}

// createPDSchedulerConfig creates a router config that only uses the random score plugin and
// returns the ConfigMap name.
func createPDSchedulerConfig(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace string) string {
	t.Helper()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "pd-e2e-scheduler-" + utils.RandomString(5), Namespace: kthenaNamespace},
		Data:       map[string]string{utils.RouterConfigKey: schedulerOnlyRandom},
	}
	_, err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Create(context.Background(), cm, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create router scheduler ConfigMap")
	// Registered before the router is patched, so it runs after the router is restored.
	t.Cleanup(func() {
		if err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Delete(context.Background(), cm.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ConfigMap %s/%s: %v", kthenaNamespace, cm.Name, err)
		}
	})
	return cm.Name
}

// deployPDModelServing creates a single-node PD ModelServing with the given number of PD groups.
// A non-empty pool label lets one ModelServer select several ModelServings; a non-nil mutate is
// applied to the simulator container of each role.
func deployPDModelServing(t *testing.T, testCtx *routercontext.RouterTestContext, namespace, name, pool string, groups int32, mutate func(role string, c *corev1.Container)) string {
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
		if mutate != nil {
			mutate(role.Name, &role.EntryTemplate.Spec.Containers[0])
		}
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

// pdRouterLogs reads the prefill/decode pairs reported by a kthena-router pod.
type pdRouterLogs struct {
	testCtx   *routercontext.RouterTestContext
	namespace string
	// pod is the name of the router pod.
	pod string
}

// pairs returns the prefill/decode pairs matched by pattern in the router log lines written after
// start, keeping only pairs whose decode pod is in decodePods. PodLogOptions.SinceTime has second
// granularity, so lines are filtered by their own timestamps instead.
func (l pdRouterLogs) pairs(start time.Time, pattern *regexp.Regexp, decodePods map[string]bool) ([]pdPair, error) {
	since := metav1.NewTime(start.Add(-time.Second))
	raw, err := l.testCtx.KubeClient.CoreV1().Pods(l.namespace).GetLogs(l.pod, &corev1.PodLogOptions{
		Container:  routerContainerName,
		SinceTime:  &since,
		Timestamps: true,
	}).Do(context.Background()).Raw()
	if err != nil {
		return nil, err
	}
	var pairs []pdPair
	for _, line := range strings.Split(string(raw), "\n") {
		timestamp, message, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		written, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil || !written.After(start) {
			continue
		}
		match := pattern.FindStringSubmatch(message)
		if match == nil {
			continue
		}
		pair := pdPair{prefill: match[pattern.SubexpIndex("prefill")], decode: match[pattern.SubexpIndex("decode")]}
		if decodePods[pair.decode] {
			pairs = append(pairs, pair)
		}
	}
	return pairs, nil
}

// waitForPairs waits until at least minPairs pairs written after start are readable, since
// container logs are persisted asynchronously, and returns them.
func (l pdRouterLogs) waitForPairs(t *testing.T, start time.Time, pattern *regexp.Regexp, decodePods map[string]bool, minPairs int) []pdPair {
	t.Helper()
	var pairs []pdPair
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		pairs, err = l.pairs(start, pattern, decodePods)
		require.NoError(c, err, "Failed to read kthena-router logs")
		assert.GreaterOrEqual(c, len(pairs), minPairs, "router log lines matching %q", pattern)
	}, pdLogWaitPeriod, time.Second)
	return pairs
}

// requireAccessLogPairs requires the access logs written after start to report exactly the
// served pairs, one per request.
func (l pdRouterLogs) requireAccessLogPairs(t *testing.T, start time.Time, decodePods map[string]bool, served []pdPair) {
	t.Helper()
	logged := l.waitForPairs(t, start, pdAccessLogPattern, decodePods, len(served))
	require.ElementsMatch(t, served, logged, "access log pairs differ from the pairs that served the requests")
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

// sendPDBatch sends pdBatchRequests non-streaming requests numbered from first, and requires each
// to return status.
func sendPDBatch(t *testing.T, chatURL, modelName string, first, status int) {
	t.Helper()
	for i := first; i < first+pdBatchRequests; i++ {
		resp, err := sendPDChat(chatURL, modelName, fmt.Sprintf("PD request %d %s", i, utils.RandomString(8)), false)
		require.NoError(t, err, "Failed to send chat request %d", i)
		require.Equal(t, status, resp.status, "unexpected response for request %d: %s", i, resp.body)
	}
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
