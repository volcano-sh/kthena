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

package standalone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/test/e2e/framework"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	plugincontext "github.com/volcano-sh/kthena/test/e2e/router/router-plugins/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// lifecycleModel is mapped to a tokenizer source but has no ModelServer until
// TestTokenizerUnloadsDeletedModelServer creates one.
const lifecycleModel = "tokenizer-lifecycle-model"

var (
	testCtx         *routercontext.RouterTestContext
	testNamespace   string
	kthenaNamespace string
)

// TestMain installs kthena with the tokenizer service in standalone mode.
func TestMain(m *testing.M) {
	testNamespace = "kthena-e2e-tokenizer-" + utils.RandomString(5)

	config := framework.NewDefaultConfig()
	kthenaNamespace = config.Namespace
	config.TokenizerMode = "standalone"
	config.TokenizerModels = map[string]string{
		plugincontext.ModelName: "stub",
		lifecycleModel:          "stub",
	}

	if err := framework.InstallKthena(config); err != nil {
		fmt.Printf("Failed to install kthena: %v\n", err)
		os.Exit(1)
	}

	var err error
	testCtx, err = routercontext.NewRouterTestContext(testNamespace)
	if err != nil {
		fmt.Printf("Failed to create router test context: %v\n", err)
		_ = framework.UninstallKthena(config.Namespace)
		os.Exit(1)
	}

	if err := testCtx.CreateTestNamespace(); err != nil {
		fmt.Printf("Failed to create test namespace: %v\n", err)
		_ = framework.UninstallKthena(config.Namespace)
		os.Exit(1)
	}

	if err := plugincontext.SetupPluginComponents(testCtx.KubeClient, testCtx.KthenaClient, testNamespace); err != nil {
		fmt.Printf("Failed to setup plugin components: %v\n", err)
		_ = testCtx.DeleteTestNamespace()
		_ = framework.UninstallKthena(config.Namespace)
		os.Exit(1)
	}

	code := m.Run()

	if err := testCtx.DeleteTestNamespace(); err != nil {
		fmt.Printf("Failed to delete test namespace: %v\n", err)
	}
	if err := framework.UninstallKthena(config.Namespace); err != nil {
		fmt.Printf("Failed to uninstall kthena: %v\n", err)
	}

	os.Exit(code)
}

// tokenizerURL port-forwards to the kthena-tokenizer Service.
func tokenizerURL(t *testing.T) string {
	t.Helper()
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForward(kthenaNamespace, utils.TokenizerName, localPort, utils.TokenizerPort)
	require.NoError(t, err, "port-forward to tokenizer service")
	t.Cleanup(pf.Close)
	return "http://127.0.0.1:" + localPort
}

func TestTokenizerTokenize(t *testing.T) {
	baseURL := tokenizerURL(t)
	utils.WaitForTokenizerModelReady(t, baseURL, plugincontext.ModelName)

	client := &http.Client{Timeout: 10 * time.Second}
	tokenize := func(model string) *http.Response {
		body, err := json.Marshal(map[string]string{"model": model, "prompt": "one two three"})
		require.NoError(t, err)
		resp, err := client.Post(baseURL+"/tokenize", "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	resp := tokenize(plugincontext.ModelName)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Count int `json:"count"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.Equal(t, 3, out.Count, "the renderer stub returns one token per word")

	require.Equal(t, http.StatusServiceUnavailable, tokenize("unmapped-model").StatusCode)
}

func TestRouterKVCacheAwareWithTokenizerService(t *testing.T) {
	utils.WaitForTokenizerModelReady(t, tokenizerURL(t), plugincontext.ModelName)
	route := utils.CreateModelRouteFromFile(t, context.Background(), testCtx.KthenaClient, plugincontext.TestDataDir, testNamespace, "ModelRoute-plugins.yaml")

	serviceEndpoint := fmt.Sprintf("http://%s.%s.svc:%s", utils.TokenizerName, kthenaNamespace, utils.TokenizerPort)
	const unreachableEndpoint = "http://no-such-tokenizer.invalid:8100"
	tests := []struct {
		name             string
		endpoint         string
		fallbackToEngine bool
		wantErrors       bool
	}{
		// With fallback disabled, scoring without errors means the service tokenized every request.
		{name: "tokenizer service", endpoint: serviceEndpoint},
		{name: "unreachable service without fallback", endpoint: unreachableEndpoint, wantErrors: true},
		{name: "unreachable service with engine fallback", endpoint: unreachableEndpoint, fallbackToEngine: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chatURL, metricsURL, restore := utils.ApplySchedulerConfig(t, testCtx.KubeClient, testCtx.KthenaClient,
				kthenaNamespace, testNamespace, utils.KVCacheTokenizerSchedulerConfig(tc.endpoint, tc.fallbackToEngine),
				plugincontext.ModelServerName, plugincontext.ModelName)
			t.Cleanup(restore)

			utils.SendRouterChatRequests(t, chatURL, route.Spec.ModelName, "hello tokenizer service", 3)

			tokenizeErrors := utils.KVCacheTokenizeErrors(t, metricsURL)
			if tc.wantErrors {
				require.Positive(t, tokenizeErrors)
			} else {
				require.Zero(t, tokenizeErrors)
			}
		})
	}
}

func TestTokenizerUnloadsDeletedModelServer(t *testing.T) {
	ctx := context.Background()
	baseURL := tokenizerURL(t)
	modelServers := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace)

	ms := utils.LoadYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(plugincontext.TestDataDir, "ModelServer-plugins.yaml"))
	ms.Name = "tokenizer-lifecycle"
	ms.Namespace = testNamespace
	ms.Spec.Model = ptr.To(lifecycleModel)
	_, err := modelServers.Create(ctx, ms, metav1.CreateOptions{})
	require.NoError(t, err)
	utils.WaitForTokenizerModelReady(t, baseURL, lifecycleModel)
	restarts := tokenizerRestarts(t)

	require.NoError(t, modelServers.Delete(ctx, ms.Name, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		status, err := utils.TokenizerModelStatus(baseURL, lifecycleModel)
		return err == nil && status == ""
	}, time.Minute, 2*time.Second, "renderer for %q was not unloaded", lifecycleModel)
	// Poll in the test goroutine: tokenizerRestarts uses require, which must not run inside require.Never.
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		require.Equal(t, restarts, tokenizerRestarts(t), "tokenizer container restarted while unloading")
	}
	utils.WaitForTokenizerModelReady(t, baseURL, plugincontext.ModelName)
}

func tokenizerRestarts(t *testing.T) int32 {
	t.Helper()
	pods, err := testCtx.KubeClient.CoreV1().Pods(kthenaNamespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/component=" + utils.TokenizerName,
	})
	require.NoError(t, err)
	require.NotEmpty(t, pods.Items)
	var restarts int32
	for _, pod := range pods.Items {
		for _, cs := range pod.Status.ContainerStatuses {
			restarts += cs.RestartCount
		}
	}
	return restarts
}
