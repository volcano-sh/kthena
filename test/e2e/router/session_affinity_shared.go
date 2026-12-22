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

// TestSessionAffinityModeShared covers Hard/Soft session affinity with the same
// experiment setup as TestSessionStickyShared: 1.5B sticky fixtures, random score,
// Filter disabled, header X-Sticky-Session, and selected_pod from router access logs.
//
//  1. SoftSourceStickiness
//     The same Soft session stays on one backend across repeated requests.
//  2. SoftSessionKeyIsolation
//     Two Soft session keys bind independently and do not share a backend.
//  3. SoftFailoverDeletesStaleBinding
//     After the bound Pod is deleted, the Soft session moves and keeps the new binding.
//  4. BusyReplicaHardSoftTradeoff
//     Switch to least-request scoring and the latency plugin mock, then load the
//     bound backend so router on-flight counts are observable.
//     4.1 HardKeepsBusyBackend
//         Hard keeps the bound backend even when it is busy.
//     4.2 WeakSoftMovesOffBusyBackend
//         Low-weight Soft leaves the busy backend; after load stops, the session
//         stays on a new backend rather than returning to the original one.
//     4.3 StrongSoftKeepsBusyBackend
//         High-weight Soft keeps the bound backend even when it is busy.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	plugincontext "github.com/volcano-sh/kthena/test/e2e/router/router-plugins/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const sessionAffinityLoadRouterYAML = `scheduler:
  pluginConfig:
  - name: least-request
    args:
      maxWaitingRequests: 100
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: least-request
          weight: 2
sessionSticky:
  backend: memory
`

func TestSessionAffinityModeShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	if kthenaNamespace == "" {
		t.Skip("kthena namespace required for router config patch")
	}
	ctx := context.Background()

	origCM, err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Get(ctx, "kthena-router-config", metav1.GetOptions{})
	require.NoError(t, err)
	origData := origCM.Data["routerConfiguration"]
	require.NotEmpty(t, origData)

	utils.SessionStickyUpdateRouterConfigMapData(t, testCtx.KubeClient, kthenaNamespace, utils.SessionStickyE2ERouterYAMLMemory())
	utils.SessionStickyRolloutRestartRouterAndWait(t, testCtx.KubeClient, testCtx.KthenaClient, kthenaNamespace, testCtx.Namespace, routercontext.ModelServer1_5bName, defaultScalingTimeout)

	routerConn := utils.SessionStickyConnectRouter(t, kthenaNamespace)
	reconnectRouter := func() {
		routerConn.Close()
		routerConn = utils.SessionStickyConnectRouter(t, kthenaNamespace)
	}
	reconnectRouter()
	t.Cleanup(func() {
		routerConn.Close()
		cctx := context.Background()
		if cm, err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Get(cctx, "kthena-router-config", metav1.GetOptions{}); err == nil {
			cm.Data["routerConfiguration"] = origData
			_, _ = testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Update(cctx, cm, metav1.UpdateOptions{})
		}
		utils.SessionStickyRolloutRestartRouterAndWait(t, testCtx.KubeClient, testCtx.KthenaClient, kthenaNamespace, testCtx.Namespace, routercontext.ModelServer1_5bName, defaultScalingTimeout)
	})

	softWeight := int32(2)
	createdMS := utils.SessionStickyCreateModelServer(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, func(m *networkingv1alpha1.ModelServer) {
		m.Name = "deepseek-sticky-soft"
		m.Spec.TrafficPolicy.SessionSticky.Mode = networkingv1alpha1.SessionAffinityModeSoft
		m.Spec.TrafficPolicy.SessionSticky.Weight = &softWeight
	})
	utils.SessionStickyRegisterModelServerCleanup(t, testCtx.KthenaClient, testNamespace, createdMS)

	created := utils.SessionStickyCreateModelRoute(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, kthenaNamespace, useGatewayAPI, func(m *networkingv1alpha1.ModelRoute) {
		m.Name = "deepseek-sticky-soft"
		m.Spec.ModelName = "deepseek-sticky-soft"
		m.Spec.Rules[0].TargetModels = []*networkingv1alpha1.TargetModel{{ModelServerName: createdMS.Name}}
	})
	utils.SessionStickyRegisterModelRouteCleanup(t, testCtx.KthenaClient, testNamespace, created)

	messages := []utils.ChatMessage{utils.NewChatMessage("user", "Hi")}
	utils.WaitForChatModelReady(t, routerConn.URL, created.Spec.ModelName, messages, 5*time.Minute)

	t.Run("SoftSourceStickiness", func(t *testing.T) {
		hdr := map[string]string{"X-Sticky-Session": "sa01-soft-header"}
		var first string
		for range 6 {
			got := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages, hdr)
			require.NotEmpty(t, got)
			if first == "" {
				first = got
			} else {
				require.Equal(t, first, got, "same session must stick to the same pod within the Soft ModelServer")
			}
		}
	})

	t.Run("SoftSessionKeyIsolation", func(t *testing.T) {
		var keyA, keyB string
		var a, b utils.SessionStickyBackend
		require.Eventually(t, func() bool {
			keyA = "sa02-key-a-" + utils.RandomString(6)
			keyB = "sa02-key-b-" + utils.RandomString(6)
			a = utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages,
				map[string]string{"X-Sticky-Session": keyA})
			b = utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages,
				map[string]string{"X-Sticky-Session": keyB})
			return a.Pod != "" && b.Pod != "" && a.Pod != b.Pod
		}, 3*time.Minute, 400*time.Millisecond,
			"two fresh Soft session keys should land on different backends (random score + multiple replicas)")
		second := utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages,
			map[string]string{"X-Sticky-Session": keyA})
		require.Equal(t, a.Pod, second.Pod, "returning to first Soft session key must not adopt second key binding")
	})

	t.Run("SoftFailoverDeletesStaleBinding", func(t *testing.T) {
		hdr := map[string]string{"X-Sticky-Session": "sa03-soft-failover"}
		stickyPod := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages, hdr)
		require.NotEmpty(t, stickyPod)
		pod, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).Get(ctx, stickyPod, metav1.GetOptions{})
		require.NoError(t, err, "expected sticky backend pod %s to exist", stickyPod)
		deployName := pod.Labels["app"]
		require.NotEmpty(t, deployName, "sticky backend pod %s missing app label", stickyPod)
		err = testCtx.KubeClient.CoreV1().Pods(testNamespace).Delete(ctx, stickyPod, metav1.DeleteOptions{})
		require.NoError(t, err, "expected to delete the sticky backend pod %s", stickyPod)
		require.Eventually(t, func() bool {
			pods, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{
				LabelSelector: "app=" + deployName,
			})
			if err != nil {
				return false
			}
			ready := 0
			for _, pod := range pods.Items {
				if pod.Name == stickyPod {
					return false
				}
				if utils.IsPodReady(pod) {
					ready++
				}
			}
			return ready >= 3
		}, defaultScalingTimeout, time.Second, "deleted backend %s should be replaced by three ready pods", stickyPod)
		newPod := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages, hdr)
		require.NotEmpty(t, newPod)
		require.NotEqual(t, stickyPod, newPod, "after backend loss same Soft session must not route to deleted pod name")
		require.Equal(t, newPod, utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages, hdr),
			"Soft failover must persist the replacement binding")
	})

	t.Run("BusyReplicaHardSoftTradeoff", func(t *testing.T) {
		utils.SessionStickyPatchRouterConfigAndRollout(t, testCtx.KubeClient, testCtx.KthenaClient,
			kthenaNamespace, testCtx.Namespace, sessionAffinityLoadRouterYAML,
			routercontext.ModelServer1_5bName, defaultScalingTimeout, reconnectRouter)
		defer utils.SessionStickyPatchRouterConfigAndRollout(t, testCtx.KubeClient, testCtx.KthenaClient,
			kthenaNamespace, testCtx.Namespace, utils.SessionStickyE2ERouterYAMLMemory(),
			routercontext.ModelServer1_5bName, defaultScalingTimeout, reconnectRouter)

		ensurePluginMockDeployment(t, testCtx, testNamespace)
		pods := utils.ListReadyPodsByLabel(t, testCtx.KubeClient, testNamespace, "app="+plugincontext.DeploymentName)
		require.GreaterOrEqual(t, len(pods), 2, "plugin mock needs at least two ready pods")

		weakWeight := int32(1)
		strongWeight := int32(3)
		hardRoute := createLatencyStickyRoute(t, testCtx, testNamespace, kthenaNamespace, useGatewayAPI,
			"sa-hard-busy", networkingv1alpha1.SessionAffinityModeHard, nil)
		weakSoftRoute := createLatencyStickyRoute(t, testCtx, testNamespace, kthenaNamespace, useGatewayAPI,
			"sa-soft-busy-weak", networkingv1alpha1.SessionAffinityModeSoft, &weakWeight)
		strongSoftRoute := createLatencyStickyRoute(t, testCtx, testNamespace, kthenaNamespace, useGatewayAPI,
			"sa-soft-busy-strong", networkingv1alpha1.SessionAffinityModeSoft, &strongWeight)
		utils.WaitForChatModelReady(t, routerConn.URL, hardRoute.Spec.ModelName, messages, 5*time.Minute)
		utils.WaitForChatModelReady(t, routerConn.URL, weakSoftRoute.Spec.ModelName, messages, 5*time.Minute)
		utils.WaitForChatModelReady(t, routerConn.URL, strongSoftRoute.Spec.ModelName, messages, 5*time.Minute)

		t.Run("HardKeepsBusyBackend", func(t *testing.T) {
			hdr := map[string]string{"X-Sticky-Session": "sa04-hard-busy"}
			bound := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, hardRoute.Spec.ModelName, messages, hdr)
			require.NotEmpty(t, bound)
			stop := startRouterSessionLoad(t, routerConn.URL, hardRoute.Spec.ModelName, hdr["X-Sticky-Session"], 6)
			defer stop()
			time.Sleep(3 * time.Second)
			for range 4 {
				got := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, hardRoute.Spec.ModelName, messages, hdr)
				require.Equal(t, bound, got, "Hard affinity must keep the bound pod even when it is busy")
			}
		})

		t.Run("WeakSoftMovesOffBusyBackend", func(t *testing.T) {
			hdr := map[string]string{"X-Sticky-Session": "sa05-soft-busy-weak"}
			bound := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, weakSoftRoute.Spec.ModelName, messages, hdr)
			require.NotEmpty(t, bound)
			stop := startRouterSessionLoad(t, routerConn.URL, weakSoftRoute.Spec.ModelName, hdr["X-Sticky-Session"], 6)
			defer stop()

			// Concurrent Soft requests can rebind more than once while the bound
			// backend is busy, so the in-load destination is not the persistence
			// witness. Load only needs to show that the session left the busy pod.
			require.Eventually(t, func() bool {
				got := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, weakSoftRoute.Spec.ModelName, messages, hdr)
				return got != "" && got != bound
			}, 45*time.Second, time.Second, "weak Soft affinity must leave a busy bound pod")
			stop()

			var persisted string
			require.Eventually(t, func() bool {
				got := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, weakSoftRoute.Spec.ModelName, messages, hdr)
				if got == "" || got == bound {
					return false
				}
				for range 3 {
					if utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, weakSoftRoute.Spec.ModelName, messages, hdr) != got {
						return false
					}
				}
				persisted = got
				return persisted != "" && persisted != bound
			}, 15*time.Second, 500*time.Millisecond, "Soft migration must rebind the session onto a new backend")
			require.Equal(t, persisted, utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, weakSoftRoute.Spec.ModelName, messages, hdr),
				"Soft rebind must persist after load stops")
		})

		t.Run("StrongSoftKeepsBusyBackend", func(t *testing.T) {
			hdr := map[string]string{"X-Sticky-Session": "sa06-soft-busy-strong"}
			bound := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, strongSoftRoute.Spec.ModelName, messages, hdr)
			require.NotEmpty(t, bound)
			stop := startRouterSessionLoad(t, routerConn.URL, strongSoftRoute.Spec.ModelName, hdr["X-Sticky-Session"], 6)
			defer stop()
			time.Sleep(3 * time.Second)
			for range 4 {
				got := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, strongSoftRoute.Spec.ModelName, messages, hdr)
				require.Equal(t, bound, got, "strong Soft affinity must keep the bound pod even when it is busy")
			}
		})
	})
}

func ensurePluginMockDeployment(t *testing.T, testCtx *routercontext.RouterTestContext, namespace string) {
	t.Helper()
	ctx := context.Background()
	_, err := testCtx.KubeClient.AppsV1().Deployments(namespace).Get(ctx, plugincontext.DeploymentName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		dep := utils.LoadYAMLFromFile[appsv1.Deployment](filepath.Join(plugincontext.TestDataDir, "LLM-Mock-plugins.yaml"))
		dep.Namespace = namespace
		_, err = testCtx.KubeClient.AppsV1().Deployments(namespace).Create(ctx, dep, metav1.CreateOptions{})
	}
	require.NoError(t, err)
	utils.WaitForDeploymentReady(t, ctx, testCtx.KubeClient, namespace, plugincontext.DeploymentName, 3, 5*time.Minute)
}

func createLatencyStickyRoute(
	t *testing.T,
	testCtx *routercontext.RouterTestContext,
	testNamespace, kthenaNamespace string,
	useGatewayAPI bool,
	name string,
	mode networkingv1alpha1.SessionAffinityMode,
	weight *int32,
) *networkingv1alpha1.ModelRoute {
	t.Helper()
	ctx := context.Background()
	model := plugincontext.ModelName
	ms := utils.SessionStickyCreateModelServer(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, func(m *networkingv1alpha1.ModelServer) {
		m.Name = name
		m.Spec.Model = &model
		m.Spec.WorkloadSelector.MatchLabels = map[string]string{"app": plugincontext.DeploymentName}
		m.Spec.TrafficPolicy.SessionSticky.Mode = mode
		m.Spec.TrafficPolicy.SessionSticky.Weight = weight
	})
	utils.SessionStickyRegisterModelServerCleanup(t, testCtx.KthenaClient, testNamespace, ms)
	route := utils.SessionStickyCreateModelRoute(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, kthenaNamespace, useGatewayAPI, func(m *networkingv1alpha1.ModelRoute) {
		m.Name = name
		m.Spec.ModelName = name
		m.Spec.Rules[0].TargetModels = []*networkingv1alpha1.TargetModel{{ModelServerName: ms.Name}}
	})
	utils.SessionStickyRegisterModelRouteCleanup(t, testCtx.KthenaClient, testNamespace, route)
	return route
}

// startRouterSessionLoad keeps concurrent long requests on the bound session so
// least-request can observe on-flight work on that backend.
func startRouterSessionLoad(t *testing.T, routerURL, model, sessionKey string, concurrency int) func() {
	t.Helper()
	body, err := json.Marshal(map[string]interface{}{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "Hi"}},
		"max_tokens": 128,
		"stream":     true,
	})
	require.NoError(t, err)

	client := &http.Client{Timeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, routerURL, bytes.NewReader(body))
				if err != nil {
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Sticky-Session", sessionKey)
				resp, err := client.Do(req)
				if resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				if err != nil && ctx.Err() != nil {
					return
				}
			}
		}()
	}
	time.Sleep(2 * time.Second)
	return func() {
		cancel()
		wg.Wait()
	}
}
