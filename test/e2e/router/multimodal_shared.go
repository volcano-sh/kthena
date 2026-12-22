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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	multimodalPrefixProbeCount = 20
	prefixCacheMatchRatioName  = "kthena_router_prefix_cache_match_ratio"
	multimodalBasePrompt       = "Describe the attached image."
)

type prefixCacheMatchSnapshot struct {
	count    uint64
	sum      float64
	fullHits uint64
	misses   uint64
}

// TestModelRouteMultimodalPrefixCacheShared verifies that the Router uses the
// media in a Chat Completions request when computing prefix-cache affinity. The
// existing three-replica inference simulator accepts multimodal content and
// records Router request outcomes, so no multimodal-specific mock image is
// needed for this scenario.
//
// This test intentionally does not cover kvcache-aware media block matches.
// The simulator used by LLM-Mock-plugins-kvcache.yaml incorporates multimodal
// features into its internal block hashes, but its BlockStored KV events do not
// expose the media identifiers in extra_keys. The runtime sidecar therefore
// cannot reconstruct the media-aware hashes that the Router indexes. Covering
// that path requires a simulator that emits the same multimodal extra_keys as
// vLLM, or a real vLLM fixture; until then, this test exercises prefix-cache,
// whose media identity comes directly from the client request.
func TestModelRouteMultimodalPrefixCacheShared(
	t *testing.T,
	testCtx *routercontext.RouterTestContext,
	testNamespace string,
	useGatewayAPI bool,
	kthenaNamespace string,
) {
	ctx := context.Background()
	pods := utils.ListReadyPodsByLabel(t, testCtx.KubeClient, testNamespace, "app="+routercontext.Deployment1_5bName)
	require.Len(t, pods, 3, "multimodal prefix-cache test needs the existing three-replica mock")

	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = testNamespace
	modelRoute.Name = "deepseek-multimodal"
	modelRoute.Spec.ModelName = "deepseek-multimodal-" + utils.RandomString(6)
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "create multimodal ModelRoute")
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	model := createdModelRoute.Spec.ModelName
	utils.WaitForChatModelReady(t, utils.DefaultRouterURL, model, []utils.ChatMessage{utils.NewChatMessage("user", "ready")}, 3*time.Minute)

	const image = "https://example.com/multimodal-prefix-cache.png"
	require.Eventually(t, func() bool {
		return multimodalChatStatus(t, model, image, multimodalBasePrompt) == http.StatusOK
	}, 30*time.Second, time.Second, "multimodal ModelRoute was not ready")

	beforeExact := readPrefixCacheMatchSnapshot(t, model)
	for range multimodalPrefixProbeCount {
		require.Equal(t, http.StatusOK, multimodalChatStatus(t, model, image, multimodalBasePrompt))
	}
	afterExact := readPrefixCacheMatchSnapshot(t, model)
	require.Equal(t, beforeExact.count+multimodalPrefixProbeCount, afterExact.count,
		"prefix-cache should score every multimodal request")
	require.Equal(t, beforeExact.fullHits+multimodalPrefixProbeCount, afterExact.fullHits,
		"repeating the same image and prompt should be an exact prefix-cache hit")
	require.Equal(t, beforeExact.misses, afterExact.misses,
		"repeating the same image and prompt should not be a prefix-cache miss")

	beforeSharedImage := readPrefixCacheMatchSnapshot(t, model)
	for i := range multimodalPrefixProbeCount {
		require.Equal(t, http.StatusOK,
			multimodalChatStatus(t, model, image, fmt.Sprintf("Question %02d: describe the attached image.", i)))
	}
	afterSharedImage := readPrefixCacheMatchSnapshot(t, model)
	require.Equal(t, beforeSharedImage.count+multimodalPrefixProbeCount, afterSharedImage.count)
	require.Equal(t, beforeSharedImage.misses, afterSharedImage.misses,
		"changing text after the image must not hide the shared media prefix")
	require.Greater(t, afterSharedImage.sum, beforeSharedImage.sum,
		"requests sharing an image should retain a non-zero prefix match")

	beforeDifferentImages := readPrefixCacheMatchSnapshot(t, model)
	for i := range multimodalPrefixProbeCount {
		require.Equal(t, http.StatusOK,
			multimodalChatStatus(t, model, fmt.Sprintf("https://example.com/multimodal-%02d.png", i), multimodalBasePrompt))
	}
	afterDifferentImages := readPrefixCacheMatchSnapshot(t, model)
	require.Equal(t, beforeDifferentImages.count+multimodalPrefixProbeCount, afterDifferentImages.count)
	require.Equal(t, beforeDifferentImages.misses+multimodalPrefixProbeCount, afterDifferentImages.misses,
		"the same text with different images must not be a prefix-cache hit")
	require.InDelta(t, beforeDifferentImages.sum, afterDifferentImages.sum, 1e-9,
		"different images with the same text must add no prefix-cache match ratio")
}

func multimodalChatStatus(t *testing.T, model, image, prompt string) int {
	t.Helper()
	body, err := json.Marshal(map[string]interface{}{
		"model": model,
		"messages": []interface{}{
			map[string]interface{}{
				"role": "user",
				"content": []interface{}{
					map[string]interface{}{
						"type":      "image_url",
						"image_url": map[string]interface{}{"url": image},
					},
					map[string]interface{}{"type": "text", "text": prompt},
				},
			},
		},
		"max_tokens": utils.DefaultChatMaxTokens,
		"stream":     false,
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, utils.DefaultRouterURL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0
	}
	if resp.StatusCode != http.StatusOK {
		t.Logf("multimodal request returned %d: %s", resp.StatusCode, responseBody)
	}
	return resp.StatusCode
}

func readPrefixCacheMatchSnapshot(t *testing.T, model string) prefixCacheMatchSnapshot {
	t.Helper()
	allMetrics, err := backendmetrics.ParseMetricsURL(defaultMetricsURL)
	require.NoError(t, err, "fetch Router metrics")
	labels := map[string]string{"model": model}
	return prefixCacheMatchSnapshot{
		count:    utils.GetHistogramCount(allMetrics, prefixCacheMatchRatioName, labels),
		sum:      utils.GetHistogramSum(allMetrics, prefixCacheMatchRatioName, labels),
		fullHits: utils.GetHistogramBucketCount(allMetrics, prefixCacheMatchRatioName, labels, 1) - utils.GetHistogramBucketCount(allMetrics, prefixCacheMatchRatioName, labels, 0.99),
		misses:   utils.GetHistogramBucketCount(allMetrics, prefixCacheMatchRatioName, labels, 0),
	}
}
