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
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/tokenization"
	plugincontext "github.com/volcano-sh/kthena/test/e2e/router/router-plugins/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	pluginMockReplicaCount         = 3
	leastRequestMaxWaitingRequests = 1
	leastRequestLoadWaitTimeout    = 60 * time.Second
	gpuCacheUsageBusyMin           = 0.1
	gpuCacheUsageIdleMax           = 0.05
	gpuCacheUsageLoadWaitTimeout   = 90 * time.Second
	gpuCacheUsageLoadConcurrency   = 2
	gpuCacheUsageLoadMaxTokens     = 256
	pendingFixtureAppLabel         = "router-plugin-pending-mock"
	pendingFixtureRequestCount     = 10
	kvCacheFixtureName             = "router-plugin-kvcache-mock"
	kvCacheFixtureAppLabel         = kvCacheFixtureName
	kvCacheOwnershipWaitTimeout    = 90 * time.Second
	kvCacheMappingPrefix           = "vllm:kv:block"
	kvCacheOwnershipPrefix         = "matrix:kv:block"
	kvCacheBlockSize               = 8
	kvCacheRoutingRequestCount     = 200
	mixedPluginDominantWeight      = 101 // one more than either plugin's maximum score
)

type kvCacheOwnership struct {
	mappingKey   string
	ownershipKey string
	owner        string
}

func listReadyMockPods(t *testing.T, kube kubernetes.Interface, namespace string) []corev1.Pod {
	t.Helper()
	ready := utils.ListReadyPodsByLabel(t, kube, namespace, "app="+plugincontext.DeploymentName)
	require.NotEmpty(t, ready, "no ready mock pods")
	return ready
}

func setupKVCacheFixture(t *testing.T, kube kubernetes.Interface, namespace, redisNamespace string) []corev1.Pod {
	t.Helper()
	ctx := context.Background()
	statefulSet := utils.LoadYAMLFromFile[appsv1.StatefulSet](filepath.Join(plugincontext.TestDataDir, "LLM-Mock-plugins-kvcache.yaml"))
	statefulSet.Namespace = namespace
	redisHostSet := false
	for i := range statefulSet.Spec.Template.Spec.Containers {
		container := &statefulSet.Spec.Template.Spec.Containers[i]
		if container.Name != "kthena-runtime" {
			continue
		}
		for j := range container.Env {
			if container.Env[j].Name == "REDIS_HOST" {
				container.Env[j].Value = fmt.Sprintf("redis-server.%s.svc.cluster.local", redisNamespace)
				redisHostSet = true
			}
		}
	}
	require.True(t, redisHostSet, "KV-cache fixture Runtime needs REDIS_HOST")

	_, err := kube.AppsV1().StatefulSets(namespace).Create(ctx, statefulSet, metav1.CreateOptions{})
	require.NoError(t, err, "create KV-cache fixture")
	t.Cleanup(func() {
		foreground := metav1.DeletePropagationForeground
		_ = kube.AppsV1().StatefulSets(namespace).Delete(context.Background(), kvCacheFixtureName, metav1.DeleteOptions{PropagationPolicy: &foreground})
		require.Eventually(t, func() bool {
			pods, err := kube.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{LabelSelector: "app=" + kvCacheFixtureAppLabel})
			return err == nil && len(pods.Items) == 0
		}, 2*time.Minute, time.Second, "KV-cache fixture pods should be deleted")
	})

	require.Eventually(t, func() bool {
		current, err := kube.AppsV1().StatefulSets(namespace).Get(ctx, kvCacheFixtureName, metav1.GetOptions{})
		return err == nil && current.Status.ReadyReplicas == pluginMockReplicaCount
	}, 5*time.Minute, time.Second, "KV-cache fixture should have %d ready pods", pluginMockReplicaCount)
	pods := utils.ListReadyPodsByLabel(t, kube, namespace, "app="+kvCacheFixtureAppLabel)
	require.Len(t, pods, pluginMockReplicaCount, "KV-cache fixture needs %d mock pods", pluginMockReplicaCount)
	return pods
}

// setupPendingWeightFixture deploys the two mocks for the least-request
// pendingRequestWeight test and returns the light pod (reports running=0) and
// the busy pod (reports running=10).
func setupPendingWeightFixture(t *testing.T, kube kubernetes.Interface, namespace string) (corev1.Pod, corev1.Pod) {
	t.Helper()
	ctx := context.Background()
	kinds := []string{"light", "busy"}
	deployments := make([]*appsv1.Deployment, 0, len(kinds))
	for _, kind := range kinds {
		deployment := utils.LoadYAMLFromFile[appsv1.Deployment](filepath.Join(plugincontext.TestDataDir, "LLM-Mock-plugins-pending-"+kind+".yaml"))
		deployment.Namespace = namespace
		deployments = append(deployments, deployment)
	}
	t.Cleanup(func() {
		foreground := metav1.DeletePropagationForeground
		for _, deployment := range deployments {
			_ = kube.AppsV1().Deployments(namespace).Delete(context.Background(), deployment.Name, metav1.DeleteOptions{PropagationPolicy: &foreground})
		}
		require.Eventually(t, func() bool {
			list, err := kube.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{LabelSelector: "app=" + pendingFixtureAppLabel})
			return err == nil && len(list.Items) == 0
		}, 2*time.Minute, time.Second, "pendingRequestWeight mock pods should be deleted")
	})
	for _, deployment := range deployments {
		_, err := kube.AppsV1().Deployments(namespace).Create(ctx, deployment, metav1.CreateOptions{})
		require.NoError(t, err, "create %s", deployment.Name)
	}

	pods := map[string]corev1.Pod{}
	for _, kind := range kinds {
		require.Eventually(t, func() bool {
			list, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "router-plugin-pending=" + kind})
			if err != nil || len(list.Items) != 1 || !utils.IsPodReady(list.Items[0]) {
				return false
			}
			pods[kind] = list.Items[0]
			return true
		}, 5*time.Minute, time.Second, "%s mock should have one ready pod", kind)
	}
	return pods["light"], pods["busy"]
}

// waitForRunningSamples waits until the router's running count for each mock
// equals the given value.
func waitForRunningSamples(t *testing.T, kube kubernetes.Interface, kthenaNamespace string, want map[*corev1.Pod]float64) {
	t.Helper()
	routerPod := utils.GetRouterPod(t, kube, kthenaNamespace)
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(routerPod.Namespace, routerPod.Name, localPort, utils.RouterDebugPort)
	require.NoError(t, err, "port-forward to router debug API")
	defer pf.Close()

	debugBaseURL := fmt.Sprintf("http://127.0.0.1:%s", localPort)
	require.Eventually(t, func() bool {
		for pod, running := range want {
			got, ok := fetchRouterPodMetricsViaDebug(t, debugBaseURL, *pod)
			if !ok || got.RequestRunningNum != running {
				return false
			}
		}
		return true
	}, 60*time.Second, time.Second, "router should see the running count each mock reports")
}

// sendHeldRouterRequests sends count requests through the router, startEvery
// apart, with request IDs requestIDPrefix-0, requestIDPrefix-1, and so on. The
// mocks hold each request for several seconds, so every request is scheduled
// while the earlier ones are still in flight. It returns the status of each
// response, or 0 when a request failed.
func sendHeldRouterRequests(t *testing.T, chatURL, model, requestIDPrefix string, count int, startEvery time.Duration) []int {
	t.Helper()
	body, err := json.Marshal(utils.ChatCompletionsRequest{
		Model:     model,
		Messages:  []utils.ChatMessage{utils.NewChatMessage("user", "hi")},
		MaxTokens: utils.DefaultChatMaxTokens,
	})
	require.NoError(t, err)

	client := &http.Client{Timeout: 60 * time.Second}
	codes := make([]int, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, chatURL, bytes.NewReader(body))
			if err != nil {
				t.Logf("held request %d: %v", i, err)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-request-id", fmt.Sprintf("%s-%d", requestIDPrefix, i))
			resp, err := client.Do(req)
			if err != nil {
				t.Logf("held request %d: %v", i, err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			codes[i] = resp.StatusCode
		}(i)
		if i < count-1 {
			time.Sleep(startEvery)
		}
	}
	wg.Wait()
	return codes
}

// heldRequestPods returns the pod the router logged for each request ID
// requestIDPrefix-0 .. requestIDPrefix-(count-1), in that order, or "" for a
// request it has not logged. It does not fail the test, so it can be polled.
func heldRequestPods(kube kubernetes.Interface, routerPod *corev1.Pod, since metav1.Time, requestIDPrefix string, count int) []string {
	pods := make([]string, count)
	raw, err := kube.CoreV1().Pods(routerPod.Namespace).GetLogs(routerPod.Name, &corev1.PodLogOptions{SinceTime: &since}).Do(context.Background()).Raw()
	if err != nil {
		return pods
	}
	byID := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		entry, ok := utils.ParseRouterAccessLogLine([]byte(line))
		if !ok || entry.SelectedPod == "" {
			continue
		}
		// A retried request also raised another pod's onFlight count, so
		// mark it instead of counting it for the pod chosen first.
		if entry.UpstreamAttempts != 1 {
			byID[entry.RequestID] = fmt.Sprintf("%s after %d attempts", entry.SelectedPod, entry.UpstreamAttempts)
			continue
		}
		byID[entry.RequestID] = entry.SelectedPod
	}
	for i := range pods {
		pods[i] = byID[fmt.Sprintf("%s-%d", requestIDPrefix, i)]
	}
	return pods
}

func setupKVCacheRedisClient(t *testing.T, redisNamespace string) *redis.Client {
	t.Helper()
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForward(redisNamespace, "redis-server", localPort, "6379")
	require.NoError(t, err, "port-forward to Redis")

	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:" + localPort})
	t.Cleanup(func() {
		_ = client.Close()
		pf.Close()
	})
	return client
}

func kvCachePromptHashes(t *testing.T, pod corev1.Pod, model, prompt string) []string {
	t.Helper()
	tokenize := newKVCacheTokenizer(t, pod, model)
	return kvCacheBlockHashes(tokenize(prompt), true)
}

// newKVCacheTokenizer returns a function that tokenizes a chat prompt the way
// the router does, through one port-forward to pod.
func newKVCacheTokenizer(t *testing.T, pod corev1.Pod, model string) func(prompt string) []uint32 {
	t.Helper()
	tokenizerPort := utils.AllocateLocalPort(t)
	tokenizerPF, err := utils.SetupPortForwardToPod(pod.Namespace, pod.Name, tokenizerPort, "8000")
	require.NoError(t, err, "port-forward to tokenizer")
	t.Cleanup(tokenizerPF.Close)

	tokenizer, err := tokenization.NewRemoteTokenizer(tokenization.RemoteTokenizerConfig{
		Engine:   tokenization.EngineVLLM,
		Endpoint: "http://127.0.0.1:" + tokenizerPort,
		Model:    model,
	})
	require.NoError(t, err, "create tokenizer")
	extendedTokenizer, ok := tokenizer.(tokenization.ExtendedTokenizer)
	require.True(t, ok, "vLLM tokenizer must support chat templates")

	return func(prompt string) []uint32 {
		t.Helper()
		tokenizeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		result, err := extendedTokenizer.TokenizeWithOptions(tokenizeCtx, tokenization.TokenizeInput{
			Type:                tokenization.ChatInput,
			Messages:            []common.Message{{Role: "user", Content: prompt}},
			AddGenerationPrompt: true,
		})
		require.NoError(t, err, "tokenize KV-cache prompt")
		require.GreaterOrEqual(t, len(result.Tokens), kvCacheBlockSize, "KV-cache prompt must contain a complete block")
		tokens := make([]uint32, len(result.Tokens))
		for i, tokenID := range result.Tokens {
			tokens[i] = uint32(tokenID)
		}
		return tokens
	}
}

// kvCacheBlockHashes returns the standardized hashes of the complete blocks of
// tokens. chained includes the previous block's hash, as Kthena does now;
// without it each block is hashed by its tokens alone, as earlier versions did.
func kvCacheBlockHashes(tokens []uint32, chained bool) []string {
	hashes := make([]string, 0, len(tokens)/kvCacheBlockSize)
	var parentHash uint64
	tokenBytes := make([]byte, 0, 8+kvCacheBlockSize*4)
	for start := 0; start+kvCacheBlockSize <= len(tokens); start += kvCacheBlockSize {
		tokenBytes = tokenBytes[:0]
		if chained && start > 0 {
			tokenBytes = binary.BigEndian.AppendUint64(tokenBytes, parentHash)
		}
		for _, tokenID := range tokens[start : start+kvCacheBlockSize] {
			tokenBytes = binary.BigEndian.AppendUint32(tokenBytes, tokenID)
		}
		sum := sha256.Sum256(tokenBytes)
		parentHash = binary.BigEndian.Uint64(sum[:8]) & 0x7FFFFFFFFFFFFFFF
		hashes = append(hashes, fmt.Sprintf("%d", parentHash))
	}
	return hashes
}

func waitForKVCacheOwnership(t *testing.T, pod corev1.Pod, client *redis.Client, model, prompt string) kvCacheOwnership {
	t.Helper()
	return waitForKVCacheHashOwnership(t, pod, client, model, prompt, kvCachePromptHashes(t, pod, model, prompt)[0])
}

// waitForKVCacheHashOwnership waits until pod owns one of expectedHashes.
func waitForKVCacheHashOwnership(t *testing.T, pod corev1.Pod, client *redis.Client, model, prompt string, expectedHashes ...string) kvCacheOwnership {
	t.Helper()
	owner := pod.Name + "." + pod.Namespace
	mappingPattern := fmt.Sprintf("%s:%s@*", kvCacheMappingPrefix, owner)
	var observedMappings map[string]string
	var lastRedisErr error
	deadline := time.Now().Add(kvCacheOwnershipWaitTimeout)
	for time.Now().Before(deadline) {
		// Re-send while polling because ZMQ may drop an event before the subscriber is ready.
		utils.DirectChatToPod(t, pod, model, prompt, 1)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		observedMappings = make(map[string]string)
		iter := client.Scan(ctx, 0, mappingPattern, 0).Iterator()
		for iter.Next(ctx) {
			mappingKey := iter.Val()
			standardHash, err := client.Get(ctx, mappingKey).Result()
			if err != nil {
				lastRedisErr = err
				continue
			}
			observedMappings[mappingKey] = standardHash
			if !slices.Contains(expectedHashes, standardHash) {
				continue
			}

			ownershipKey := fmt.Sprintf("%s:%s@%s", kvCacheOwnershipPrefix, model, standardHash)
			exists, err := client.HExists(ctx, ownershipKey, owner).Result()
			if err == nil && exists {
				cancel()
				return kvCacheOwnership{mappingKey: mappingKey, ownershipKey: ownershipKey, owner: owner}
			} else if err != nil {
				lastRedisErr = err
			}
		}
		if err := iter.Err(); err != nil {
			lastRedisErr = err
		}
		cancel()
		time.Sleep(time.Second)
	}
	require.FailNowf(t, "KV-cache ownership not found",
		"owner=%s expected standardized hashes=%v observed engine mappings=%v last Redis error=%v",
		owner, expectedHashes, observedMappings, lastRedisErr)
	return kvCacheOwnership{}
}

func waitForKVCacheOwnershipRemoved(t *testing.T, client *redis.Client, ownership kvCacheOwnership) {
	t.Helper()
	var mappingExists int64
	var ownerExists bool
	var lastRedisErr error
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mappingExists, lastRedisErr = client.Exists(ctx, ownership.mappingKey).Result()
		if lastRedisErr != nil {
			return false
		}
		ownerExists, lastRedisErr = client.HExists(ctx, ownership.ownershipKey, ownership.owner).Result()
		return lastRedisErr == nil && mappingExists == 0 && !ownerExists
	}, kvCacheOwnershipWaitTimeout, time.Second,
		"KV-cache ownership was not removed: mapping=%s exists=%d ownership=%s owner=%s exists=%t last Redis error=%v",
		ownership.mappingKey, mappingExists, ownership.ownershipKey, ownership.owner, ownerExists, lastRedisErr)
}

func scanKVCacheKeys(ctx context.Context, client *redis.Client, pattern string) ([]string, error) {
	var keys []string
	iter := client.Scan(ctx, 0, pattern, 0).Iterator()
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	return keys, iter.Err()
}

func logKVCacheDiagnostics(t *testing.T, kube kubernetes.Interface, client *redis.Client, testNamespace, kthenaNamespace, model string) {
	t.Helper()
	if !t.Failed() {
		return
	}

	if client != nil {
		redisCtx, redisCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer redisCancel()
		mappingKeys, mappingErr := scanKVCacheKeys(redisCtx, client, kvCacheMappingPrefix+":*")
		ownershipKeys, ownershipErr := scanKVCacheKeys(redisCtx, client, fmt.Sprintf("%s:%s@*", kvCacheOwnershipPrefix, model))
		sort.Strings(mappingKeys)
		sort.Strings(ownershipKeys)
		t.Logf("KV-cache Redis mappings: keys=%v error=%v", mappingKeys, mappingErr)
		for _, key := range mappingKeys {
			value, err := client.Get(redisCtx, key).Result()
			t.Logf("KV-cache Redis mapping: key=%s value=%s error=%v", key, value, err)
		}
		t.Logf("KV-cache Redis ownership: keys=%v error=%v", ownershipKeys, ownershipErr)
		for _, key := range ownershipKeys {
			owners, err := client.HGetAll(redisCtx, key).Result()
			t.Logf("KV-cache Redis ownership: key=%s owners=%v error=%v", key, owners, err)
		}
	}

	ctx, kubeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer kubeCancel()
	podQueries := []struct {
		namespace string
		selector  string
	}{
		{testNamespace, "app=" + kvCacheFixtureAppLabel},
		{kthenaNamespace, "app.kubernetes.io/component=kthena-router"},
		{kthenaNamespace, "app.kubernetes.io/component=redis-server"},
	}
	tailLines := int64(200)
	for _, query := range podQueries {
		pods, err := kube.CoreV1().Pods(query.namespace).List(ctx, metav1.ListOptions{LabelSelector: query.selector})
		if err != nil {
			t.Logf("KV-cache diagnostic pods: namespace=%s selector=%s error=%v", query.namespace, query.selector, err)
			continue
		}
		for _, pod := range pods.Items {
			t.Logf("KV-cache diagnostic pod: %s/%s phase=%s ready=%t", pod.Namespace, pod.Name, pod.Status.Phase, utils.IsPodReady(pod))
			for _, status := range pod.Status.ContainerStatuses {
				t.Logf("KV-cache diagnostic container: %s/%s/%s ready=%t restarts=%d state=%+v",
					pod.Namespace, pod.Name, status.Name, status.Ready, status.RestartCount, status.State)
				logs, err := kube.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
					Container: status.Name,
					TailLines: &tailLines,
				}).DoRaw(ctx)
				t.Logf("KV-cache diagnostic logs: %s/%s/%s error=%v\n%s", pod.Namespace, pod.Name, status.Name, err, logs)
			}
		}
	}
	for _, namespace := range []string{testNamespace, kthenaNamespace} {
		events, err := kube.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Logf("KV-cache diagnostic events: namespace=%s error=%v", namespace, err)
			continue
		}
		for _, event := range events.Items {
			t.Logf("KV-cache diagnostic event: namespace=%s object=%s/%s reason=%s message=%s",
				namespace, event.InvolvedObject.Kind, event.InvolvedObject.Name, event.Reason, event.Message)
		}
	}
}

func waitForAllKVCacheOwnershipRemoved(t *testing.T, client *redis.Client, pod corev1.Pod, model string) {
	t.Helper()
	owner := pod.Name + "." + pod.Namespace
	mappingPattern := fmt.Sprintf("%s:%s@*", kvCacheMappingPrefix, owner)
	ownershipPattern := fmt.Sprintf("%s:%s@*", kvCacheOwnershipPrefix, model)
	var mappingKeys, ownedKeys []string
	var lastRedisErr error
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mappingKeys, lastRedisErr = scanKVCacheKeys(ctx, client, mappingPattern)
		if lastRedisErr != nil {
			return false
		}
		ownedKeys = ownedKeys[:0]
		keys, err := scanKVCacheKeys(ctx, client, ownershipPattern)
		if err != nil {
			lastRedisErr = err
			return false
		}
		for _, key := range keys {
			exists, err := client.HExists(ctx, key, owner).Result()
			if err != nil {
				lastRedisErr = err
				return false
			}
			if exists {
				ownedKeys = append(ownedKeys, key)
			}
		}
		return len(mappingKeys) == 0 && len(ownedKeys) == 0
	}, kvCacheOwnershipWaitTimeout, time.Second,
		"KV-cache state was not cleared: owner=%s mappings=%v ownership=%v last Redis error=%v",
		owner, mappingKeys, ownedKeys, lastRedisErr)
}

func postKVCacheLifecycle(t *testing.T, pod corev1.Pod, path string) {
	t.Helper()
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(pod.Namespace, pod.Name, localPort, "8000")
	require.NoError(t, err, "port-forward to KV-cache simulator")
	defer pf.Close()

	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%s%s", localPort, path), nil)
	require.NoError(t, err)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
}

func waitForSchedulerPluginInMetrics(t *testing.T, metricsURL, pluginName, pluginType string) {
	t.Helper()
	require.Eventually(t, func() bool {
		metricsData, err := backendmetrics.ParseMetricsURL(metricsURL)
		if err != nil {
			return false
		}
		return utils.GetHistogramCount(metricsData, "kthena_router_scheduler_plugin_duration_seconds", map[string]string{
			"plugin": pluginName,
			"type":   pluginType,
		}) > 0
	}, 30*time.Second, time.Second)
}

type routerPodMetricsSnapshot struct {
	RequestWaitingNum float64
	RequestRunningNum float64
	GPUCacheUsage     float64
	TPOT              float64
	TTFT              float64
}

func fetchRouterPodMetricsViaDebug(t *testing.T, debugBaseURL string, pod corev1.Pod) (routerPodMetricsSnapshot, bool) {
	t.Helper()
	url := fmt.Sprintf("%s/debug/config_dump/namespaces/%s/pods/%s", debugBaseURL, pod.Namespace, pod.Name)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return routerPodMetricsSnapshot{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return routerPodMetricsSnapshot{}, false
	}
	var parsed struct {
		Metrics *struct {
			RequestWaitingNum float64 `json:"requestWaitingNum"`
			RequestRunningNum float64 `json:"requestRunningNum"`
			GPUCacheUsage     float64 `json:"gpuCacheUsage"`
			TPOT              float64 `json:"tpot"`
			TTFT              float64 `json:"ttft"`
		} `json:"metrics"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil || parsed.Metrics == nil {
		return routerPodMetricsSnapshot{}, false
	}
	return routerPodMetricsSnapshot{
		RequestWaitingNum: parsed.Metrics.RequestWaitingNum,
		RequestRunningNum: parsed.Metrics.RequestRunningNum,
		GPUCacheUsage:     parsed.Metrics.GPUCacheUsage,
		TPOT:              parsed.Metrics.TPOT,
		TTFT:              parsed.Metrics.TTFT,
	}, true
}

func waitForLeastLatencyMetricsSeparation(t *testing.T, kube kubernetes.Interface, kthenaNamespace string, fastPods, slowPods []corev1.Pod) {
	t.Helper()
	require.NotEmpty(t, fastPods)
	require.NotEmpty(t, slowPods)

	routerPod := utils.GetRouterPod(t, kube, kthenaNamespace)
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(routerPod.Namespace, routerPod.Name, localPort, utils.RouterDebugPort)
	require.NoError(t, err, "port-forward to router debug API")
	defer pf.Close()

	debugBaseURL := fmt.Sprintf("http://127.0.0.1:%s", localPort)
	require.Eventually(t, func() bool {
		maxFastTTFT := 0.0
		maxFastTPOT := 0.0
		for _, fastPod := range fastPods {
			fastMetrics, ok := fetchRouterPodMetricsViaDebug(t, debugBaseURL, fastPod)
			if !ok || fastMetrics.TTFT <= 0 || fastMetrics.TPOT <= 0 {
				return false
			}
			if fastMetrics.TTFT > maxFastTTFT {
				maxFastTTFT = fastMetrics.TTFT
			}
			if fastMetrics.TPOT > maxFastTPOT {
				maxFastTPOT = fastMetrics.TPOT
			}
		}

		allSlowMeasuredAndSlower := true
		for _, slowPod := range slowPods {
			slowMetrics, ok := fetchRouterPodMetricsViaDebug(t, debugBaseURL, slowPod)
			if !ok || slowMetrics.TTFT <= 0 || slowMetrics.TPOT <= 0 || slowMetrics.TTFT <= maxFastTTFT || slowMetrics.TPOT <= maxFastTPOT {
				allSlowMeasuredAndSlower = false
				break
			}
		}
		if allSlowMeasuredAndSlower {
			t.Logf("least-latency metrics ready: max fast ttft=%.4f tpot=%.4f", maxFastTTFT, maxFastTPOT)
		}
		return allSlowMeasuredAndSlower
	}, 45*time.Second, time.Second,
		"router should observe non-zero latency metrics where slow pods are slower than all fast pods")
}

func waitForRouterGPUCacheSeparation(t *testing.T, kube kubernetes.Interface, kthenaNamespace string, hotPods, coldPods []corev1.Pod) {
	t.Helper()
	require.NotEmpty(t, hotPods)
	require.NotEmpty(t, coldPods)

	routerPod := utils.GetRouterPod(t, kube, kthenaNamespace)
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(routerPod.Namespace, routerPod.Name, localPort, utils.RouterDebugPort)
	require.NoError(t, err, "port-forward to router debug API")
	defer pf.Close()

	debugBaseURL := fmt.Sprintf("http://127.0.0.1:%s", localPort)

	require.Eventually(t, func() bool {
		for _, pod := range hotPods {
			metrics, ok := fetchRouterPodMetricsViaDebug(t, debugBaseURL, pod)
			if !ok || metrics.GPUCacheUsage < gpuCacheUsageBusyMin {
				return false
			}
		}
		for _, pod := range coldPods {
			metrics, ok := fetchRouterPodMetricsViaDebug(t, debugBaseURL, pod)
			if !ok || metrics.GPUCacheUsage >= gpuCacheUsageIdleMax {
				return false
			}
		}
		return true
	}, gpuCacheUsageLoadWaitTimeout, 2*time.Second,
		"router should observe hot pods with gpu cache usage >= %.2f and cold pods with usage < %.2f",
		gpuCacheUsageBusyMin, gpuCacheUsageIdleMax)
}

func waitForLeastRequestLoadSeparation(t *testing.T, kube kubernetes.Interface, kthenaNamespace string, busyPods []corev1.Pod, idlePod corev1.Pod, maxWaitingRequests int) {
	t.Helper()
	require.NotEmpty(t, busyPods)
	require.Greater(t, maxWaitingRequests, 0)
	threshold := float64(maxWaitingRequests)

	routerPod := utils.GetRouterPod(t, kube, kthenaNamespace)
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(routerPod.Namespace, routerPod.Name, localPort, utils.RouterDebugPort)
	require.NoError(t, err, "port-forward to router debug API")
	defer pf.Close()

	debugBaseURL := fmt.Sprintf("http://127.0.0.1:%s", localPort)
	require.Eventually(t, func() bool {
		allBusySaturated := true
		for _, busyPod := range busyPods {
			busy, okBusy := fetchRouterPodMetricsViaDebug(t, debugBaseURL, busyPod)
			if !okBusy || busy.RequestWaitingNum < threshold {
				allBusySaturated = false
				break
			}
		}
		idle, okIdle := fetchRouterPodMetricsViaDebug(t, debugBaseURL, idlePod)
		if !okIdle {
			return false
		}
		idleFree := idle.RequestWaitingNum < threshold
		if allBusySaturated && idleFree {
			for _, busyPod := range busyPods {
				busy, _ := fetchRouterPodMetricsViaDebug(t, debugBaseURL, busyPod)
				t.Logf("least-request load ready: busy %s waiting=%.0f running=%.0f",
					busyPod.Name, busy.RequestWaitingNum, busy.RequestRunningNum)
			}
			t.Logf("least-request load ready: idle %s waiting=%.0f running=%.0f",
				idlePod.Name, idle.RequestWaitingNum, idle.RequestRunningNum)
		}
		return allBusySaturated && idleFree
	}, leastRequestLoadWaitTimeout, 2*time.Second,
		"all busy pods should have request_waiting >= %d and idle pod %s should have request_waiting < %d",
		maxWaitingRequests, idlePod.Name, maxWaitingRequests)
}

const (
	schedulerKVCacheAware = `scheduler:
  pluginConfig:
  - name: kvcache-aware
    args:
      blockSizeToHash: 8
      maxBlocksToMatch: 128
  - name: least-request
    args:
      maxWaitingRequests: 10
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: kvcache-aware
          weight: 1
        - name: least-request
          weight: 1`

	schedulerOnlyPrefixCache = `scheduler:
  pluginConfig:
  - name: prefix-cache
    args:
      blockSizeToHash: 64
      maxBlocksToMatch: 128
      maxHashCacheSize: 50000
      topKMatches: 5
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: prefix-cache
          weight: 1`

	schedulerOnlyLeastRequest = `scheduler:
  pluginConfig:
  - name: least-request
    args:
      maxWaitingRequests: 1
  plugins:
    Filter:
      enabled:
        - least-request
    Score:
      enabled:
        - name: least-request
          weight: 1`

	// schedulerLeastRequestPendingWeight1 scores with least-request alone,
	// with pendingRequestWeight 1.
	schedulerLeastRequestPendingWeight1 = `scheduler:
  pluginConfig:
  - name: least-request
    args:
      maxWaitingRequests: 10
      pendingRequestWeight: 1
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: least-request
          weight: 1`

	schedulerOnlyLeastLatency = `scheduler:
  pluginConfig:
  - name: least-latency
    args:
      TTFTTPOTWeightFactor: 0.5
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: least-latency
          weight: 1`

	schedulerOnlyLoraAffinity = `scheduler:
  pluginConfig: []
  plugins:
    Filter:
      enabled:
        - lora-affinity
    Score:
      enabled:
        - name: random
          weight: 1`

	schedulerOnlyRandom = `scheduler:
  pluginConfig: []
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: random
          weight: 1`

	schedulerOnlyGPUCacheUsage = `scheduler:
  pluginConfig: []
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: gpu-usage
          weight: 1`
)

func schedulerKVCacheAndGPUUsage(kvCacheWeight, gpuUsageWeight int) string {
	return fmt.Sprintf(`scheduler:
  pluginConfig:
  - name: kvcache-aware
    args:
      blockSizeToHash: 8
      maxBlocksToMatch: 128
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: kvcache-aware
          weight: %d
        - name: gpu-usage
          weight: %d`, kvCacheWeight, gpuUsageWeight)
}
