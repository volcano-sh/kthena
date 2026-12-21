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
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/test/e2e/framework"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
)

const (
	watchScopeLabelKey   = "e2e.kthena.io/router-scope"
	watchScopeLabelValue = "selected"
	watchScopeWait       = 2 * time.Minute
)

// TestRouterWatchScope verifies that a router with watchScope only serves the
// ModelRoutes in the configured namespace that carry the configured labels,
// follows label changes, and only tracks the Pods of selected ModelServers.
func TestRouterWatchScope(t *testing.T) {
	ctx := context.Background()
	kube := testCtx.KubeClient
	suffix := utils.RandomString(5)
	selected := map[string]string{watchScopeLabelKey: watchScopeLabelValue}
	messages := []utils.ChatMessage{utils.NewChatMessage("user", "Hello")}

	// A namespace outside the scope, with its own backend, ModelServer and ModelRoute.
	otherNamespace := testNamespace + "-other"
	require.NoError(t, utils.CreateTestNamespace(kube, otherNamespace))
	t.Cleanup(func() {
		if err := utils.DeleteTestNamespaceAndWait(kube, otherNamespace, 3*time.Minute); err != nil {
			t.Logf("Warning: failed to delete namespace %s: %v", otherNamespace, err)
		}
	})
	backend := utils.LoadYAMLFromFile[appsv1.Deployment](filepath.Join(routercontext.TestDataDir, "LLM-Mock-ds1.5b.yaml"))
	backend.Namespace = otherNamespace
	backend.Spec.Replicas = ptr.To[int32](1)
	_, err := kube.AppsV1().Deployments(otherNamespace).Create(ctx, backend, metav1.CreateOptions{})
	require.NoError(t, err, "create backend in %s", otherNamespace)
	utils.WaitForDeploymentReady(t, ctx, kube, otherNamespace, backend.Name, 1, 5*time.Minute)

	otherServer := createWatchScopeModelServer(t, otherNamespace, "watch-scope-other-"+suffix, selected)
	otherModel := createWatchScopeModelRoute(t, otherNamespace, "watch-scope-other-"+suffix, otherServer, selected)

	// In the scoped namespace: a selected ModelServer and ModelRoute, and an unselected ModelRoute.
	inServer := createWatchScopeModelServer(t, testNamespace, "watch-scope-in-"+suffix, selected)
	inModel := createWatchScopeModelRoute(t, testNamespace, "watch-scope-in-"+suffix, inServer, selected)
	unlabeledModel := createWatchScopeModelRoute(t, testNamespace, "watch-scope-unlabeled-"+suffix, inServer, nil)

	// Without a scope, the router serves every model. Earlier tests may have
	// restarted the router, so do not rely on the suite-wide port-forward.
	baselineURL, _, closeBaselinePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closeBaselinePF)
	for _, model := range []string{inModel, unlabeledModel, otherModel} {
		utils.WaitForChatModelReady(t, baselineURL, model, messages, watchScopeWait)
	}

	scope := fmt.Sprintf("watchScope:\n  namespace: %s\n  labelSelector:\n    matchLabels:\n      %s: %s\n",
		testNamespace, watchScopeLabelKey, watchScopeLabelValue)
	chatURL := applyRouterWatchScope(t, scope)

	t.Run("OnlySelectedModelRoutesAreServed", func(t *testing.T) {
		utils.WaitForChatModelReady(t, chatURL, inModel, messages, watchScopeWait)
		assertRouteNotFound(t, chatURL, unlabeledModel, messages)
		assertRouteNotFound(t, chatURL, otherModel, messages)
	})

	t.Run("OnlyPodsOfSelectedModelServersAreTracked", func(t *testing.T) {
		pods := routerDebugPods(t)
		require.NotEmpty(t, pods, "the router must track the Pods of the selected ModelServer")
		for _, pod := range pods {
			assert.Equal(t, testNamespace, pod.Namespace, "pod %s is outside the watch namespace", pod.Name)
			assert.Equal(t, []string{testNamespace + "/" + inServer}, pod.ModelServers,
				"pod %s/%s must belong only to the selected ModelServer", pod.Namespace, pod.Name)
		}
	})

	t.Run("ModelServerLabelChangesAreFollowed", func(t *testing.T) {
		// Keep the route selected throughout so a missing route cannot mask a missing backend.
		servers := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace)
		setServerLabel := func(value *string) {
			t.Helper()
			patch, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"labels": map[string]*string{watchScopeLabelKey: value}},
			})
			require.NoError(t, err)
			_, err = servers.Patch(ctx, inServer, types.MergePatchType, patch, metav1.PatchOptions{})
			require.NoError(t, err)
		}

		setServerLabel(nil)
		want := "can't find model server: " + testNamespace + "/" + inServer
		err := wait.PollUntilContextTimeout(ctx, time.Second, watchScopeWait, true, func(context.Context) (bool, error) {
			resp := utils.SendChatRequestWithURL(t, chatURL, inModel, messages)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				return false, nil
			}
			var reason string
			if err := json.NewDecoder(resp.Body).Decode(&reason); err != nil {
				return false, err
			}
			require.Equal(t, want, reason)
			return len(routerDebugPods(t)) == 0, nil
		})
		require.NoError(t, err, "unselected ModelServer and its Pods should leave the router cache")

		setServerLabel(ptr.To(watchScopeLabelValue))
		utils.WaitForChatModelReady(t, chatURL, inModel, messages, watchScopeWait)
		pods := routerDebugPods(t)
		require.NotEmpty(t, pods)
		for _, pod := range pods {
			assert.Equal(t, []string{testNamespace + "/" + inServer}, pod.ModelServers)
		}
	})

	t.Run("ModelRouteLabelChangesAreFollowed", func(t *testing.T) {
		setModelRouteLabels(t, testNamespace, unlabeledModel, selected)
		utils.WaitForChatModelReady(t, chatURL, unlabeledModel, messages, watchScopeWait)

		setModelRouteLabels(t, testNamespace, inModel, nil)
		require.Eventually(t, func() bool {
			resp := utils.SendChatRequestWithURL(t, chatURL, inModel, messages)
			defer resp.Body.Close()
			return resp.StatusCode == http.StatusNotFound
		}, watchScopeWait, time.Second, "ModelRoute %s should no longer be served once its label is removed", inModel)
	})
}

func createWatchScopeModelServer(t *testing.T, namespace, name string, labels map[string]string) string {
	t.Helper()
	ctx := context.Background()
	modelServer := utils.LoadYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(routercontext.TestDataDir, "ModelServer-ds1.5b.yaml"))
	modelServer.Namespace = namespace
	modelServer.Name = name
	modelServer.Labels = labels
	_, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(namespace).Create(ctx, modelServer, metav1.CreateOptions{})
	require.NoError(t, err, "create ModelServer %s/%s", namespace, name)
	t.Cleanup(func() {
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(namespace).Delete(context.Background(), name, metav1.DeleteOptions{})
	})
	return name
}

// createWatchScopeModelRoute creates a ModelRoute whose name is also its model name.
func createWatchScopeModelRoute(t *testing.T, namespace, name, modelServerName string, labels map[string]string) string {
	t.Helper()
	ctx := context.Background()
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = namespace
	modelRoute.Name = name
	modelRoute.Labels = labels
	modelRoute.Spec.ModelName = name
	modelRoute.Spec.Rules[0].TargetModels[0].ModelServerName = modelServerName
	_, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(namespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "create ModelRoute %s/%s", namespace, name)
	t.Cleanup(func() {
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(namespace).Delete(context.Background(), name, metav1.DeleteOptions{})
	})
	return name
}

func setModelRouteLabels(t *testing.T, namespace, name string, labels map[string]string) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		modelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(namespace).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		modelRoute.Labels = labels
		_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(namespace).Update(context.Background(), modelRoute, metav1.UpdateOptions{})
		return err
	})
	require.NoError(t, err, "update labels of ModelRoute %s/%s", namespace, name)
}

func assertRouteNotFound(t *testing.T, url, model string, messages []utils.ChatMessage) {
	t.Helper()
	resp := utils.SendChatRequestWithURL(t, url, model, messages)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "model %s is outside the watch scope and must not be served", model)
}

// applyRouterWatchScope appends scope to the router configuration, restarts
// the router, and returns the chat URL of the restarted router. The original
// configuration is restored, and the router restarted, on cleanup.
func applyRouterWatchScope(t *testing.T, scope string) string {
	t.Helper()
	ctx := context.Background()
	kube := testCtx.KubeClient
	configMaps := kube.CoreV1().ConfigMaps(kthenaNamespace)

	cm, err := configMaps.Get(ctx, utils.RouterConfigMapName, metav1.GetOptions{})
	require.NoError(t, err)
	original := cm.Data[utils.RouterConfigKey]

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latest, err := configMaps.Get(cleanupCtx, utils.RouterConfigMapName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			latest.Data[utils.RouterConfigKey] = original
			_, err = configMaps.Update(cleanupCtx, latest, metav1.UpdateOptions{})
			return err
		})
		if err != nil {
			t.Logf("Warning: failed to restore the router configuration: %v", err)
			return
		}
		// The rest of the suite expects a router that watches the whole cluster.
		if err := utils.RolloutRestartDeployment(cleanupCtx, kube, kthenaNamespace, utils.RouterDeploymentName, utils.RouterRolloutTimeout); err != nil {
			t.Logf("Warning: failed to restart the router: %v", err)
			return
		}
		if err := framework.RestartRouterPortForwards(kthenaNamespace); err != nil {
			t.Logf("Warning: failed to re-establish suite-wide router port-forwards: %v", err)
		}
		if err := utils.WaitForRouterValidatingWebhookE(cleanupCtx, testCtx.KthenaClient, testNamespace, routercontext.ModelServer1_5bName, "deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B"); err != nil {
			t.Logf("Warning: kthena-router webhook not ready after restore: %v", err)
		}
	})

	cm.Data[utils.RouterConfigKey] = original + "\n" + scope
	_, err = configMaps.Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err, "update router configuration")
	require.NoError(t, utils.RolloutRestartDeployment(ctx, kube, kthenaNamespace, utils.RouterDeploymentName, utils.RouterRolloutTimeout))
	utils.WaitForRouterValidatingWebhook(t, ctx, testCtx.KthenaClient, testNamespace, routercontext.ModelServer1_5bName, "deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B")

	chatURL, _, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closePF)
	return chatURL
}

type routerDebugPod struct {
	Name         string   `json:"name"`
	Namespace    string   `json:"namespace"`
	ModelServers []string `json:"modelServers"`
}

// routerDebugPods returns the Pods the router tracks, from its debug endpoint.
func routerDebugPods(t *testing.T) []routerDebugPod {
	t.Helper()
	routerPod := utils.GetRouterPod(t, testCtx.KubeClient, kthenaNamespace)
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForwardToPod(routerPod.Namespace, routerPod.Name, localPort, utils.RouterDebugPort)
	require.NoError(t, err, "port-forward to the router debug port")
	defer pf.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + localPort + "/debug/config_dump/pods")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var body struct {
		Pods []routerDebugPod `json:"pods"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return body.Pods
}
