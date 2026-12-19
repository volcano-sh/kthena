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

package sidecar

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/test/e2e/framework"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	plugincontext "github.com/volcano-sh/kthena/test/e2e/router/router-plugins/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	testCtx         *routercontext.RouterTestContext
	testNamespace   string
	kthenaNamespace string
)

// TestMain installs kthena with the tokenizer service as a router sidecar.
func TestMain(m *testing.M) {
	testNamespace = "kthena-e2e-tokenizer-sidecar-" + utils.RandomString(5)

	config := framework.NewDefaultConfig()
	kthenaNamespace = config.Namespace
	config.TokenizerMode = "sidecar"
	config.TokenizerModels = map[string]string{plugincontext.ModelName: "stub"}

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

func TestRouterKVCacheAwareWithTokenizerSidecar(t *testing.T) {
	ctx := context.Background()
	_, err := testCtx.KubeClient.AppsV1().Deployments(kthenaNamespace).Get(ctx, utils.TokenizerName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "sidecar mode must not create the standalone tokenizer Deployment, got: %v", err)

	route := utils.CreateModelRouteFromFile(t, ctx, testCtx.KthenaClient, plugincontext.TestDataDir, testNamespace, "ModelRoute-plugins.yaml")
	chatURL, metricsURL, restore := utils.ApplySchedulerConfig(t, testCtx.KubeClient, testCtx.KthenaClient,
		kthenaNamespace, testNamespace, utils.KVCacheTokenizerSchedulerConfig("http://127.0.0.1:"+utils.TokenizerPort, false),
		plugincontext.ModelServerName, plugincontext.ModelName)
	t.Cleanup(restore)

	// The rollout restarted the sidecar, so wait for its renderer before routing.
	routerPod := utils.GetRouterPod(t, testCtx.KubeClient, kthenaNamespace)
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(kthenaNamespace, routerPod.Name, localPort, utils.TokenizerPort)
	require.NoError(t, err, "port-forward to tokenizer sidecar")
	t.Cleanup(pf.Close)
	utils.WaitForTokenizerModelReady(t, "http://127.0.0.1:"+localPort, plugincontext.ModelName)

	utils.SendRouterChatRequests(t, chatURL, route.Spec.ModelName, "hello tokenizer sidecar", 3)
	require.Zero(t, utils.KVCacheTokenizeErrors(t, metricsURL), "fallback is disabled, so every request must be tokenized by the sidecar")
}
