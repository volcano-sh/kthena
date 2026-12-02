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
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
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
	kvCacheFixtureName             = "router-plugin-kvcache-mock"
	kvCacheFixtureAppLabel         = kvCacheFixtureName
	kvCacheRuntimeContainer        = "kthena-runtime"
	routerContainerPort            = "8080" // kthenaRouter.port in the Helm chart; the Service exposes it as 80
	kvCacheSyncModeEnv             = "KV_EVENT_SYNC_MODE"
	kvCacheStreamWaitTimeout       = 90 * time.Second
	kvCacheOwnershipProbeAttempts  = 5
	kvCacheOwnershipProbeInterval  = 2 * time.Second
	kvCacheMemoryEngineCacheSize   = "32"
	kvCacheMatchRatioMetric        = "kthena_router_kvcache_aware_match_ratio"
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

// kvCacheReadinessGate is a pod readiness gate the memory-mode tests flip to make a pod NotReady.
const kvCacheReadinessGate corev1.PodConditionType = "kthena.volcano.sh/e2e-ready"

func listReadyMockPods(t *testing.T, kube kubernetes.Interface, namespace string) []corev1.Pod {
	t.Helper()
	ready := utils.ListReadyPodsByLabel(t, kube, namespace, "app="+plugincontext.DeploymentName)
	require.NotEmpty(t, ready, "no ready mock pods")
	return ready
}

func setupKVCacheFixture(t *testing.T, kube kubernetes.Interface, namespace, redisNamespace string) []corev1.Pod {
	t.Helper()
	return createKVCacheFixture(t, kube, namespace, false, "", func(container *corev1.Container) {
		redisHostSet := false
		for j := range container.Env {
			if container.Env[j].Name == "REDIS_HOST" {
				container.Env[j].Value = fmt.Sprintf("redis-server.%s.svc.cluster.local", redisNamespace)
				redisHostSet = true
			}
		}
		require.True(t, redisHostSet, "KV-cache fixture Runtime needs REDIS_HOST")
	})
}

// setupKVCacheMemoryFixture deploys the KV-cache fixture with the runtime sidecar streaming
// KV events to routers (KV_EVENT_SYNC_MODE=memory) and without any Redis settings.
func setupKVCacheMemoryFixture(t *testing.T, kube kubernetes.Interface, namespace string, gated bool) []corev1.Pod {
	t.Helper()
	return createKVCacheFixture(t, kube, namespace, gated, kvCacheMemoryEngineCacheSize, func(container *corev1.Container) {
		env := make([]corev1.EnvVar, 0, len(container.Env)+1)
		for _, e := range container.Env {
			if e.Name != "REDIS_HOST" && e.Name != "REDIS_PORT" {
				env = append(env, e)
			}
		}
		container.Env = append(env, corev1.EnvVar{Name: kvCacheSyncModeEnv, Value: "memory"})
	})
}

// setKVCacheEngineCacheSize overrides the simulated engine's KV cache capacity in blocks.
func setKVCacheEngineCacheSize(t *testing.T, statefulSet *appsv1.StatefulSet, size string) {
	t.Helper()
	const flag = "--kv-cache-size="
	replaced := false
	for i := range statefulSet.Spec.Template.Spec.Containers {
		container := &statefulSet.Spec.Template.Spec.Containers[i]
		for j, arg := range container.Args {
			if strings.HasPrefix(arg, flag) {
				container.Args[j] = flag + size
				replaced = true
			}
		}
	}
	require.True(t, replaced, "KV-cache fixture needs a %s argument", flag)
}

// createKVCacheFixture deploys the KV-cache mock fixture. engineCacheSize, when set, raises the engine cache. With gated set, pods also need the
// kvCacheReadinessGate condition, which the test flips to make a pod NotReady without restarting it.
func createKVCacheFixture(t *testing.T, kube kubernetes.Interface, namespace string, gated bool, engineCacheSize string, configureRuntime func(*corev1.Container)) []corev1.Pod {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	statefulSet := utils.LoadYAMLFromFile[appsv1.StatefulSet](filepath.Join(plugincontext.TestDataDir, "LLM-Mock-plugins-kvcache.yaml"))
	statefulSet.Namespace = namespace
	runtimeFound := false
	for i := range statefulSet.Spec.Template.Spec.Containers {
		container := &statefulSet.Spec.Template.Spec.Containers[i]
		if container.Name != kvCacheRuntimeContainer {
			continue
		}
		configureRuntime(container)
		runtimeFound = true
	}
	require.True(t, runtimeFound, "KV-cache fixture needs a %s container", kvCacheRuntimeContainer)
	if engineCacheSize != "" {
		setKVCacheEngineCacheSize(t, statefulSet, engineCacheSize)
	}

	if gated {
		statefulSet.Spec.Template.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: kvCacheReadinessGate}}
	}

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
	if gated {
		go openKVCacheReadinessGate(ctx, kube, namespace)
	}

	require.Eventually(t, func() bool {
		current, err := kube.AppsV1().StatefulSets(namespace).Get(ctx, kvCacheFixtureName, metav1.GetOptions{})
		return err == nil && current.Status.ReadyReplicas == pluginMockReplicaCount
	}, 5*time.Minute, time.Second, "KV-cache fixture should have %d ready pods", pluginMockReplicaCount)
	pods := utils.ListReadyPodsByLabel(t, kube, namespace, "app="+kvCacheFixtureAppLabel)
	require.Len(t, pods, pluginMockReplicaCount, "KV-cache fixture needs %d mock pods", pluginMockReplicaCount)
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

// setKVCacheReadinessGate sets the readiness gate condition of a pod, making it Ready or NotReady.
func setKVCacheReadinessGate(ctx context.Context, kube kubernetes.Interface, pod corev1.Pod, ready bool) error {
	latest, err := kube.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	condition := corev1.PodCondition{Type: kvCacheReadinessGate, Status: status, LastTransitionTime: metav1.Now()}
	found := false
	for i := range latest.Status.Conditions {
		if latest.Status.Conditions[i].Type == kvCacheReadinessGate {
			latest.Status.Conditions[i] = condition
			found = true
		}
	}
	if !found {
		latest.Status.Conditions = append(latest.Status.Conditions, condition)
	}
	_, err = kube.CoreV1().Pods(pod.Namespace).UpdateStatus(ctx, latest, metav1.UpdateOptions{})
	return err
}

// openKVCacheReadinessGate marks every new fixture pod as gate-ready until the context ends.
func openKVCacheReadinessGate(ctx context.Context, kube kubernetes.Interface, namespace string) {
	for ctx.Err() == nil {
		pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + kvCacheFixtureAppLabel})
		if err == nil {
			for _, pod := range pods.Items {
				hasGate := false
				for _, c := range pod.Status.Conditions {
					if c.Type == kvCacheReadinessGate {
						hasGate = true
					}
				}
				if !hasGate && pod.DeletionTimestamp == nil {
					_ = setKVCacheReadinessGate(ctx, kube, pod, true)
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// countSelectedPodInRouterPodLogs counts access log lines of one router pod that selected the given pod.
func countSelectedPodInRouterPodLogs(t *testing.T, kube kubernetes.Interface, routerPod corev1.Pod, podName string, since metav1.Time) int {
	t.Helper()
	raw, err := kube.CoreV1().Pods(routerPod.Namespace).GetLogs(routerPod.Name, &corev1.PodLogOptions{SinceTime: &since}).Do(context.Background()).Raw()
	require.NoError(t, err)
	return strings.Count(string(raw), "selected_pod="+podName)
}

// The memory mode helpers below match log lines of the runtime sidecar, because the sidecar exposes no
// status endpoint and the router has no way to show its index. The strings come from
// python/kthena/runtime/memory_kv_manager.py: "Router registered: id=", "Router stream ended: id=" and
// "Runtime memory stream - Model: ". Update these tests when those messages change.

// runtimeLogsSince returns the kthena-runtime sidecar logs of a pod since the given time.
func runtimeLogsSince(t *testing.T, kube kubernetes.Interface, pod corev1.Pod, since metav1.Time) string {
	t.Helper()
	raw, err := kube.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container: kvCacheRuntimeContainer,
		SinceTime: &since,
	}).Do(context.Background()).Raw()
	if err != nil {
		return ""
	}
	return string(raw)
}

// waitForRouterRegistration waits until every sidecar logs a stream registration from each router pod.
// Each stream starts with the sidecar's full block index, so a registered router has current state.
func waitForRouterRegistration(t *testing.T, kube kubernetes.Interface, pods []corev1.Pod, routerPods []corev1.Pod, since metav1.Time) {
	t.Helper()
	require.NotEmpty(t, routerPods)
	for _, pod := range pods {
		for _, routerPod := range routerPods {
			routerID := routerPod.Namespace + "/" + routerPod.Name
			require.Eventuallyf(t, func() bool {
				return strings.Contains(runtimeLogsSince(t, kube, pod, since), "Router registered: id="+routerID)
			}, kvCacheStreamWaitTimeout, time.Second,
				"sidecar of pod %s did not log a registration from router %s", pod.Name, routerID)
		}
	}
}

// warmKVCacheMemory sends the prompt directly to the pod and waits until its sidecar has streamed the
// resulting blocks to the registered routers. Observing the sidecar log avoids probing through the
// router, which would warm other pods on a miss.
func warmKVCacheMemory(t *testing.T, kube kubernetes.Interface, pod corev1.Pod, model, prompt string) {
	t.Helper()
	since := metav1.NewTime(time.Now())
	utils.DirectChatToPod(t, pod, model, prompt, 1)
	streamed := fmt.Sprintf("Runtime memory stream - Model: %s, Pod: %s.%s", model, pod.Name, pod.Namespace)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(runtimeLogsSince(t, kube, pod, since), streamed)
	}, kvCacheStreamWaitTimeout, time.Second,
		"sidecar of pod %s did not stream KV blocks to routers", pod.Name)
}

// kvCacheMatchCounts scrapes the router and returns how many kvcache-aware match attempts it has
// recorded for the model and how many of them were misses (match ratio 0).
func kvCacheMatchCounts(metricsURL, model string) (total, misses float64, err error) {
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(metricsURL)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, 0, err
	}
	modelLabel := fmt.Sprintf(`model=%q`, model)
	for _, line := range strings.Split(string(body), "\n") {
		isCount := strings.HasPrefix(line, kvCacheMatchRatioMetric+"_count{")
		isMissBucket := strings.HasPrefix(line, kvCacheMatchRatioMetric+"_bucket{") && strings.Contains(line, `le="0"`)
		if !(isCount || isMissBucket) || !strings.Contains(line, modelLabel) {
			continue
		}
		fields := strings.Fields(line)
		value, parseErr := strconv.ParseFloat(fields[len(fields)-1], 64)
		if parseErr != nil {
			return 0, 0, parseErr
		}
		if isCount {
			total += value
		} else {
			misses += value
		}
	}
	return total, misses, nil
}

// confirmKVCacheOwnership waits until routerPod has applied the blocks a pod streamed. The sidecar logs
// only show that events were queued, and the selected pod cannot show it either because a miss can pick
// the owner on a tie. The router's own match ratio can: a probe prompt that only the owner holds is
// scored as a hit (ratio above 0) only once the router has indexed the owner's blocks. The pod streams
// its blocks in order, so a router that has applied the probe has applied everything streamed before it,
// including the prompts under test. Each probe is unique and short, led by a distinct token: a probe
// that races ahead of the router only warms another pod for its own prompt and never for the prompts
// under test. chatURL must reach routerPod. Probes are capped so they stay within the engine cache.
func confirmKVCacheOwnership(t *testing.T, kube kubernetes.Interface, chatURL, model string, pod, routerPod corev1.Pod) {
	t.Helper()
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(routerPod.Namespace, routerPod.Name, localPort, utils.RouterMetricsPort)
	require.NoError(t, err, "port-forward to router metrics")
	defer pf.Close()
	metricsURL := fmt.Sprintf("http://127.0.0.1:%s/metrics", localPort)

	for attempt := 0; attempt < kvCacheOwnershipProbeAttempts; attempt++ {
		prompt := fmt.Sprintf("probe%d%s kvcache ownership check", attempt, utils.RandomString(6))
		warmKVCacheMemory(t, kube, pod, model, prompt)
		totalBefore, missesBefore, err := kvCacheMatchCounts(metricsURL, model)
		require.NoError(t, err, "read router match ratio metric")
		_ = utils.CheckChatCompletionsWithURLAndHeaders(t, chatURL, model, []utils.ChatMessage{utils.NewChatMessage("user", prompt)}, nil)
		totalAfter, missesAfter, err := kvCacheMatchCounts(metricsURL, model)
		require.NoError(t, err, "read router match ratio metric")
		if (totalAfter-totalBefore)-(missesAfter-missesBefore) >= 1 {
			return
		}
		time.Sleep(kvCacheOwnershipProbeInterval)
	}
	require.FailNowf(t, "router did not apply the KV blocks streamed by the pod", "pod=%s router=%s", pod.Name, routerPod.Name)
}

// assertKVCacheHitRouting sends the warmed prompt through the router and expects most requests on the owning pod.
func assertKVCacheHitRouting(t *testing.T, kube kubernetes.Interface, kthenaNamespace, chatURL, model, prompt string, warmedPod corev1.Pod, pods []corev1.Pod) {
	t.Helper()
	hitSince := metav1.NewTime(time.Now())
	utils.SendRouterChatRequests(t, chatURL, model, prompt, kvCacheRoutingRequestCount)
	time.Sleep(2 * time.Second)

	warmedCount := utils.CountSelectedPodInRouterLogs(t, kube, kthenaNamespace, warmedPod.Name, hitSince)
	hitRouted := utils.CountSelectedPodsInRouterLogs(t, kube, kthenaNamespace, hitSince, pods)
	t.Logf("kvcache-aware hit: warmed pod %s selected %d/%d (of %d log lines)", warmedPod.Name, warmedCount, kvCacheRoutingRequestCount, hitRouted)
	require.GreaterOrEqual(t, hitRouted, kvCacheRoutingRequestCount/2, "expected access logs for cache-hit requests")
	require.GreaterOrEqual(t, float64(warmedCount)/float64(hitRouted), 0.9)
}

// assertKVCacheMissRouting sends unique prompts and expects no single pod to take most of them.
func assertKVCacheMissRouting(t *testing.T, kube kubernetes.Interface, kthenaNamespace, chatURL, model string, pods []corev1.Pod) {
	t.Helper()
	missSince := metav1.NewTime(time.Now())
	for i := 0; i < kvCacheRoutingRequestCount; i++ {
		// Keep each miss prompt unique so routed requests do not warm later probes.
		missPrompt := fmt.Sprintf("miss-%03d kvcache probe", i)
		utils.SendRouterChatRequests(t, chatURL, model, missPrompt, 1)
	}
	time.Sleep(2 * time.Second)

	maxMissCount := 0
	missRouted := 0
	for _, pod := range pods {
		selectedCount := utils.CountSelectedPodInRouterLogs(t, kube, kthenaNamespace, pod.Name, missSince)
		missRouted += selectedCount
		if selectedCount > maxMissCount {
			maxMissCount = selectedCount
		}
	}
	t.Logf("kvcache-aware miss: dominant pod selected %d/%d (of %d log lines)", maxMissCount, kvCacheRoutingRequestCount, missRouted)
	require.GreaterOrEqual(t, missRouted, kvCacheRoutingRequestCount/2, "expected access logs for cache-miss requests")
	require.Less(t, float64(maxMissCount)/float64(missRouted), 0.9)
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
	schedulerKVCacheAwareMemory = `scheduler:
  pluginConfig:
  - name: kvcache-aware
    args:
      indexMode: memory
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
