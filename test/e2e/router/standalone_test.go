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
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

const (
	standaloneRouterPort  = 8080
	standaloneMetricsPort = 9090
	standaloneDebugPort   = 15000
	standaloneBackendPort = 8000
	standaloneConfigDir   = "/etc/kthena/resources"
	standaloneRouterCfg   = "/etc/kthena/router/routerConfiguration.yaml"
	// standaloneNamespace is where the router places resources whose manifest omits
	// metadata.namespace.
	standaloneNamespace   = "default"
	standaloneServedModel = "deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B"
	standaloneRequests    = 12
	standalonePDRequests  = 20
	// standaloneMaxBatches bounds how many request batches are sent while waiting for random
	// scheduling to use every expected endpoint or PD group.
	standaloneMaxBatches = 5
	// standaloneReloadTimeout bounds how long a ConfigMap change takes to reach the mounted
	// directory and to be picked up by the next directory sync.
	standaloneReloadTimeout = 3 * time.Minute
	standaloneReloadAnno    = "e2e.kthena.volcano.sh/resources-revision"
	standaloneStartTimeout  = 3 * time.Minute
	standaloneVerboseLog    = "--v=4"
)

var standalonePDPairRE = regexp.MustCompile(`kv connector run successful for prefill pod (\S+), decode pod (\S+),`)

// standaloneRouter is a kthena-router started with --config-source=file next to the
// suite-wide router. It reads its ModelRoutes and ModelServers from a ConfigMap mounted as
// the resource directory, and it has no service account token, so it cannot reach the API
// server.
type standaloneRouter struct {
	namespace     string
	pod           string
	resourcesName string
	chatURL       string
	metricsURL    string
	debugURL      string
}

// TestRouterStandalone covers the router reading its resources from a directory instead of
// the Kubernetes API server: startup without API server access, routing to static
// endpoints, hot reload of the directory, rejection of invalid snapshots and
// prefill/decode disaggregation over static endpoints.
func TestRouterStandalone(t *testing.T) {
	ctx := context.Background()
	suffix := utils.RandomString(5)

	backends := deployStaticBackends(t, testNamespace, "standalone-backend-"+suffix, 4)
	image, pullPolicy := kthenaRouterImage(t)

	routerConfig := createStandaloneConfigMap(t, testNamespace, "standalone-router-config-"+suffix,
		map[string]string{filepath.Base(standaloneRouterCfg): schedulerOnlyRandom})
	resources := createStandaloneConfigMap(t, testNamespace, "standalone-resources-"+suffix, nil)

	t.Run("RejectsGatewayAPI", func(t *testing.T) {
		pod := standaloneRouterPod(testNamespace, "standalone-router-gw-"+suffix, image, pullPolicy,
			routerConfig, resources, "--enable-gateway-api=true")
		pod.Spec.RestartPolicy = corev1.RestartPolicyNever
		createPod(t, pod)

		require.Eventually(t, func() bool {
			got, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).Get(ctx, pod.Name, metav1.GetOptions{})
			return err == nil && got.Status.Phase == corev1.PodFailed
		}, standaloneStartTimeout, time.Second, "router must exit when Gateway API is enabled with file resources")
		logs, err := standalonePodLogs(testNamespace, pod.Name, nil)
		require.NoError(t, err)
		assert.Contains(t, logs, "--enable-gateway-api is not supported with --config-source=file")
	})

	modelServer := "standalone-ms-" + suffix
	model := "standalone-" + suffix
	baseResources := []any{
		staticModelServer(modelServer, nil, staticEndpoint("ep-0", backends[0], false), staticEndpoint("ep-1", backends[1], true)),
		staticModelRoute(model, model, modelServer),
	}
	sr := startStandaloneRouter(t, "standalone-router-"+suffix, image, pullPolicy, routerConfig, resources, baseResources)

	t.Run("RunsWithoutAPIServer", func(t *testing.T) {
		pod, err := testCtx.KubeClient.CoreV1().Pods(sr.namespace).Get(ctx, sr.pod, metav1.GetOptions{})
		require.NoError(t, err)
		for _, mount := range pod.Spec.Containers[0].VolumeMounts {
			require.NotEqual(t, "/var/run/secrets/kubernetes.io/serviceaccount", mount.MountPath,
				"standalone router must not get API server credentials")
		}
		logs, err := standalonePodLogs(sr.namespace, sr.pod, nil)
		require.NoError(t, err)
		assert.Contains(t, logs, "Webhook server is disabled because --config-source=file")
		assert.Contains(t, logs, "Reading resources from directory "+standaloneConfigDir)
	})

	t.Run("RoutesToStaticEndpoints", func(t *testing.T) {
		ms, status, err := sr.getModelServer(modelServer)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		require.ElementsMatch(t,
			[]string{endpointPodKey(modelServer, "ep-0"), endpointPodKey(modelServer, "ep-1")}, ms.AssociatedPods)

		labels := map[string]string{
			"model":       model,
			"path":        "/v1/chat/completions",
			"status_code": "200",
			"model_route": standaloneNamespace + "/" + model,
		}
		baseline, err := sr.counter("kthena_router_requests_total", labels)
		require.NoError(t, err)

		entries := sr.chatUntilSeen(t, model, endpointName(modelServer, "ep-0"), endpointName(modelServer, "ep-1"))
		for _, entry := range entries {
			assert.Equal(t, standaloneNamespace+"/"+modelServer, entry.ModelServer)
		}

		require.Eventually(t, func() bool {
			current, err := sr.counter("kthena_router_requests_total", labels)
			return err == nil && current-baseline == float64(len(entries))
		}, 15*time.Second, time.Second, "kthena_router_requests_total should count every request")
	})

	t.Run("AppliesManifestChanges", func(t *testing.T) {
		extraModel := "standalone-extra-" + suffix
		sr.apply(t,
			staticModelServer(modelServer, nil, staticEndpoint("ep-1", backends[1], true), staticEndpoint("ep-2", backends[2], false)),
			staticModelRoute(model, model, modelServer),
			staticModelRoute(extraModel, extraModel, modelServer),
		)
		require.Eventually(t, func() bool {
			ms, _, err := sr.getModelServer(modelServer)
			return err == nil && sameElements(ms.AssociatedPods,
				[]string{endpointPodKey(modelServer, "ep-1"), endpointPodKey(modelServer, "ep-2")})
		}, standaloneReloadTimeout, time.Second, "added and removed endpoints should be applied without restart")

		utils.WaitForChatModelReady(t, sr.chatURL, extraModel, standaloneMessages(), standaloneReloadTimeout)
		sr.chatUntilSeen(t, model, endpointName(modelServer, "ep-1"), endpointName(modelServer, "ep-2"))

		sr.apply(t, baseResources...)
		require.Eventually(t, func() bool {
			status, _, err := doSessionBoostChat(sr.chatURL, extraModel, standaloneMessages(), utils.DefaultChatMaxTokens, nil, 10*time.Second)
			return err == nil && status == http.StatusNotFound
		}, standaloneReloadTimeout, time.Second, "removed ModelRoute should stop routing")

		pod, err := testCtx.KubeClient.CoreV1().Pods(sr.namespace).Get(ctx, sr.pod, metav1.GetOptions{})
		require.NoError(t, err)
		require.Zero(t, pod.Status.ContainerStatuses[0].RestartCount, "manifest changes must not restart the router")
	})

	t.Run("KeepsLastGoodSnapshotOnInvalidManifest", func(t *testing.T) {
		lateModel := "standalone-late-" + suffix
		invalid := staticModelServer("standalone-invalid-"+suffix, map[string]string{"app": "invalid"},
			staticEndpoint("ep-0", backends[0], false))

		since := metav1.Now()
		sr.apply(t, append(append([]any{}, baseResources...), staticModelRoute(lateModel, lateModel, modelServer), invalid)...)
		require.Eventually(t, func() bool {
			logs, err := standalonePodLogs(sr.namespace, sr.pod, &since)
			return err == nil && strings.Contains(logs, "failed to reload resources from "+standaloneConfigDir) &&
				strings.Contains(logs, "endpoints and workloadSelector.matchLabels are mutually exclusive")
		}, standaloneReloadTimeout, time.Second, "invalid manifest should be reported")

		// The invalid document rejects the whole snapshot, so the valid route that was added
		// together with it is not applied either, while the last good snapshot keeps serving.
		status, body, err := doSessionBoostChat(sr.chatURL, lateModel, standaloneMessages(), utils.DefaultChatMaxTokens, nil, 10*time.Second)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, status, "route from a rejected snapshot must not be served: %s", body)
		require.Len(t, sr.chat(t, model, 3), 3)
		_, status, err = sr.getModelServer(invalid.Name)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, status, "ModelServer from a rejected snapshot must not be loaded")

		sr.apply(t, append(append([]any{}, baseResources...), staticModelRoute(lateModel, lateModel, modelServer))...)
		utils.WaitForChatModelReady(t, sr.chatURL, lateModel, standaloneMessages(), standaloneReloadTimeout)
	})

	t.Run("PrefillDecodeDisaggregation", func(t *testing.T) {
		pdServer := "standalone-pd-" + suffix
		pdModel := "standalone-pd-" + suffix
		groups := map[string]string{}
		var endpoints []networkingv1alpha1.Endpoint
		for i, group := range []string{"group-a", "group-b"} {
			prefill := staticEndpoint("prefill-"+group, backends[2*i], false)
			prefill.Labels = map[string]string{"role": "prefill", "pd-group": group}
			decode := staticEndpoint("decode-"+group, backends[2*i+1], false)
			decode.Labels = map[string]string{"role": "decode", "pd-group": group}
			endpoints = append(endpoints, prefill, decode)
			groups[endpointName(pdServer, prefill.Name)] = group
			groups[endpointName(pdServer, decode.Name)] = group
		}
		pd := staticModelServer(pdServer, nil, endpoints...)
		pd.Spec.WorkloadSelector = &networkingv1alpha1.WorkloadSelector{
			PDGroup: &networkingv1alpha1.PDGroup{
				GroupKey:      "pd-group",
				PrefillLabels: map[string]string{"role": "prefill"},
				DecodeLabels:  map[string]string{"role": "decode"},
			},
		}
		sr.apply(t, append(append([]any{}, baseResources...), pd, staticModelRoute(pdModel, pdModel, pdServer))...)

		require.Eventually(t, func() bool {
			ms, _, err := sr.getModelServer(pdServer)
			return err == nil && sameElements(ms.PrefillPods, []string{endpointPodKey(pdServer, "prefill-group-a"), endpointPodKey(pdServer, "prefill-group-b")}) &&
				sameElements(ms.DecodePods, []string{endpointPodKey(pdServer, "decode-group-a"), endpointPodKey(pdServer, "decode-group-b")})
		}, standaloneReloadTimeout, time.Second, "endpoint labels should assign prefill and decode roles")
		utils.WaitForChatModelReady(t, sr.chatURL, pdModel, standaloneMessages(), standaloneReloadTimeout)

		labels := map[string]string{"model": pdModel, "path": "/v1/chat/completions", "status_code": "200"}
		baselinePrefill, baselineDecode, err := sr.pdHistogramCounts(labels)
		require.NoError(t, err)
		seenGroups := map[string]bool{}
		sent := 0
		for batch := 0; len(seenGroups) < 2; batch++ {
			require.Less(t, batch, standaloneMaxBatches, "random scheduling should use both PD groups, got %v after %d requests", seenGroups, sent)
			since := metav1.Now()
			sr.chatWithoutAccessLog(t, pdModel, standalonePDRequests)
			sent += standalonePDRequests

			var pairs [][]string
			require.Eventually(t, func() bool {
				logs, err := standalonePodLogs(sr.namespace, sr.pod, &since)
				if err != nil {
					return false
				}
				pairs = standalonePDPairRE.FindAllStringSubmatch(logs, -1)
				return len(pairs) >= standalonePDRequests
			}, 30*time.Second, time.Second, "every request should be served by a prefill/decode pair")
			for _, pair := range pairs {
				prefill, decode := pair[1], pair[2]
				require.True(t, strings.HasPrefix(prefill, pdServer+":prefill-"), "unexpected prefill endpoint %s", prefill)
				require.True(t, strings.HasPrefix(decode, pdServer+":decode-"), "unexpected decode endpoint %s", decode)
				require.Equal(t, groups[prefill], groups[decode], "prefill %s and decode %s must share a PD group", prefill, decode)
				seenGroups[groups[decode]] = true
			}
		}

		require.Eventually(t, func() bool {
			prefill, decode, err := sr.pdHistogramCounts(labels)
			return err == nil && prefill-baselinePrefill >= uint64(sent) && decode-baselineDecode >= uint64(sent)
		}, 15*time.Second, time.Second, "prefill and decode duration metrics should record every request")
	})
}

// TestModelServerStaticEndpoints verifies ModelServer spec.endpoints on the API server backed
// router: instances addressed by DNS name with a per-endpoint port or by IP with the
// workloadPort fallback, endpoint updates, and webhook validation.
func TestModelServerStaticEndpoints(t *testing.T) {
	ctx := context.Background()
	suffix := utils.RandomString(5)
	WaitForKthenaRouterValidatingWebhook(t, ctx, testCtx.KthenaClient, testNamespace)
	// Earlier tests in the suite may restart the router, which breaks the suite-wide
	// port-forward, so connect to the current router pod.
	routerURL, _, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closePF)

	t.Run("RejectsEndpointsWithMatchLabels", func(t *testing.T) {
		invalid := staticModelServer("static-ep-invalid-"+suffix, map[string]string{"app": "invalid"},
			networkingv1alpha1.Endpoint{Name: "ep-0", Address: "10.0.0.1"})
		invalid.Namespace = testNamespace
		_, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, invalid, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "endpoints and workloadSelector.matchLabels are mutually exclusive")
	})

	backendName := "static-ep-backend-" + suffix
	backends := deployStaticBackends(t, testNamespace, backendName, 2)
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: backendName, Namespace: testNamespace},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": backendName},
			Ports: []corev1.ServicePort{{
				Name:       "http",
				Port:       80,
				TargetPort: intstr.FromInt32(standaloneBackendPort),
			}},
		},
	}
	_, err := testCtx.KubeClient.CoreV1().Services(testNamespace).Create(ctx, service, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = testCtx.KubeClient.CoreV1().Services(testNamespace).Delete(context.Background(), service.Name, metav1.DeleteOptions{})
	})

	// The Service only exposes port 80, so the request reaches the backends only if the
	// per-endpoint port overrides workloadPort.
	dnsEndpoint := networkingv1alpha1.Endpoint{
		Name:    "dns",
		Address: fmt.Sprintf("%s.%s.svc.cluster.local", service.Name, testNamespace),
		Port:    ptr.To[int32](80),
	}
	ms := staticModelServer("static-ep-"+suffix, nil, dnsEndpoint)
	ms.Namespace = testNamespace
	created, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, ms, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Delete(context.Background(), created.Name, metav1.DeleteOptions{})
	})

	route := staticModelRoute("static-ep-"+suffix, "static-ep-"+suffix, created.Name)
	route.Namespace = testNamespace
	_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, route, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(context.Background(), route.Name, metav1.DeleteOptions{})
	})

	messages := standaloneMessages()
	t.Run("RoutesToDNSEndpointWithPort", func(t *testing.T) {
		utils.WaitForChatModelReady(t, routerURL, route.Spec.ModelName, messages, standaloneStartTimeout)
		for range 3 {
			pod := utils.SelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerURL, route.Spec.ModelName, messages, nil)
			require.Equal(t, endpointName(created.Name, dnsEndpoint.Name), pod)
		}
	})

	t.Run("AppliesEndpointUpdates", func(t *testing.T) {
		// The IP endpoint has no port and falls back to workloadPort.
		ipEndpoint := staticEndpoint("ip", backends[1], false)
		current, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Get(ctx, created.Name, metav1.GetOptions{})
		require.NoError(t, err)
		current.Spec.Endpoints = []networkingv1alpha1.Endpoint{ipEndpoint}
		_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Update(ctx, current, metav1.UpdateOptions{})
		require.NoError(t, err)

		want := endpointName(created.Name, ipEndpoint.Name)
		deadline := time.Now().Add(time.Minute)
		for utils.SelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerURL, route.Spec.ModelName, messages, nil) != want {
			require.True(t, time.Now().Before(deadline), "updated endpoints should be applied")
			time.Sleep(time.Second)
		}
		// The update replaces the endpoint list at once, so the removed endpoint is gone as
		// soon as the new one is used.
		for range 3 {
			pod := utils.SelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerURL, route.Spec.ModelName, messages, nil)
			require.Equal(t, want, pod, "removed endpoint must not be scheduled")
		}
	})
}

func standaloneMessages() []utils.ChatMessage {
	return []utils.ChatMessage{utils.NewChatMessage("user", "Hello")}
}

// deployStaticBackends deploys mock model servers that are addressed through static
// endpoints and returns their ready pods sorted by name.
func deployStaticBackends(t *testing.T, namespace, name string, replicas int32) []corev1.Pod {
	t.Helper()
	ctx := context.Background()
	deploy := utils.LoadYAMLFromFile[appsv1.Deployment](filepath.Join(routercontext.TestDataDir, "LLM-Mock-ds1.5b.yaml"))
	deploy.Name = name
	deploy.Namespace = namespace
	deploy.Spec.Replicas = ptr.To(replicas)
	deploy.Spec.Selector.MatchLabels = map[string]string{"app": name}
	deploy.Spec.Template.Labels = map[string]string{"app": name}
	_, err := testCtx.KubeClient.AppsV1().Deployments(namespace).Create(ctx, deploy, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		utils.DeleteDeploymentAndWait(t, testCtx.KubeClient, namespace, name, 2*time.Minute)
	})

	var pods []corev1.Pod
	require.Eventually(t, func() bool {
		list, err := testCtx.KubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + name})
		if err != nil {
			return false
		}
		pods = pods[:0]
		for _, pod := range list.Items {
			if utils.IsPodReady(pod) {
				pods = append(pods, pod)
			}
		}
		return len(pods) == int(replicas)
	}, standaloneStartTimeout, time.Second, "static endpoint backends should become ready")
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })
	return pods
}

// kthenaRouterImage returns the image of the suite-wide router, so the standalone router
// runs the build under test.
func kthenaRouterImage(t *testing.T) (string, corev1.PullPolicy) {
	t.Helper()
	deploy, err := testCtx.KubeClient.AppsV1().Deployments(kthenaNamespace).Get(context.Background(), utils.RouterDeploymentName, metav1.GetOptions{})
	require.NoError(t, err)
	container := findContainer(deploy, routerContainerName)
	require.NotNil(t, container, "kthena-router container not found")
	return container.Image, container.ImagePullPolicy
}

func createStandaloneConfigMap(t *testing.T, namespace, name string, data map[string]string) string {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: data}
	_, err := testCtx.KubeClient.CoreV1().ConfigMaps(namespace).Create(context.Background(), cm, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = testCtx.KubeClient.CoreV1().ConfigMaps(namespace).Delete(context.Background(), name, metav1.DeleteOptions{})
	})
	return name
}

func standaloneRouterPod(namespace, name, image string, pullPolicy corev1.PullPolicy, routerConfig, resources string, extraArgs ...string) *corev1.Pod {
	args := []string{
		fmt.Sprintf("--port=%d", standaloneRouterPort),
		fmt.Sprintf("--metrics-port=%d", standaloneMetricsPort),
		fmt.Sprintf("--debug-port=%d", standaloneDebugPort),
		"--config-source=file",
		"--config-dir=" + standaloneConfigDir,
		"--config-sync-period=1s",
		"--router-config=" + standaloneRouterCfg,
		standaloneVerboseLog,
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: ptr.To(false),
			Containers: []corev1.Container{{
				Name:            routerContainerName,
				Image:           image,
				ImagePullPolicy: pullPolicy,
				Args:            append(args, extraArgs...),
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
						Path: "/readyz",
						Port: intstr.FromInt32(standaloneRouterPort),
					}},
					PeriodSeconds: 1,
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "router-config", MountPath: filepath.Dir(standaloneRouterCfg), ReadOnly: true},
					{Name: "resources", MountPath: standaloneConfigDir, ReadOnly: true},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "router-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: routerConfig},
				}}},
				{Name: "resources", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: resources},
				}}},
			},
		},
	}
}

func createPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	_, err := testCtx.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = testCtx.KubeClient.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{
			GracePeriodSeconds: ptr.To[int64](0),
		})
	})
}

func startStandaloneRouter(t *testing.T, name, image string, pullPolicy corev1.PullPolicy, routerConfig, resources string, objects []any) *standaloneRouter {
	t.Helper()
	ctx := context.Background()
	sr := &standaloneRouter{namespace: testNamespace, pod: name, resourcesName: resources}
	sr.write(t, objects...)

	createPod(t, standaloneRouterPod(testNamespace, name, image, pullPolicy, routerConfig, resources))
	require.Eventually(t, func() bool {
		pod, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				return true
			}
		}
		return false
	}, standaloneStartTimeout, time.Second, "standalone router should become ready")

	forward := func(podPort int) string {
		localPort := utils.AllocateLocalPort(t)
		pf, err := utils.SetupPortForwardToPod(testNamespace, name, localPort, fmt.Sprint(podPort))
		require.NoError(t, err)
		t.Cleanup(pf.Close)
		return "http://127.0.0.1:" + localPort
	}
	sr.chatURL = forward(standaloneRouterPort) + "/v1/chat/completions"
	sr.metricsURL = forward(standaloneMetricsPort) + "/metrics"
	sr.debugURL = forward(standaloneDebugPort)
	return sr
}

// write replaces the manifests in the resource ConfigMap.
func (sr *standaloneRouter) write(t *testing.T, objects ...any) {
	t.Helper()
	ctx := context.Background()
	data := map[string]string{}
	for i, obj := range objects {
		raw, err := yaml.Marshal(obj)
		require.NoError(t, err)
		data[fmt.Sprintf("resource-%02d.yaml", i)] = string(raw)
	}
	cm, err := testCtx.KubeClient.CoreV1().ConfigMaps(sr.namespace).Get(ctx, sr.resourcesName, metav1.GetOptions{})
	require.NoError(t, err)
	cm.Data = data
	_, err = testCtx.KubeClient.CoreV1().ConfigMaps(sr.namespace).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// apply replaces the manifests and nudges the kubelet to refresh the mounted ConfigMap
// right away: a pod update triggers a pod sync, which remounts ConfigMap volumes instead of
// waiting for the periodic kubelet sync.
func (sr *standaloneRouter) apply(t *testing.T, objects ...any) {
	t.Helper()
	sr.write(t, objects...)
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, standaloneReloadAnno, utils.RandomString(8))
	_, err := testCtx.KubeClient.CoreV1().Pods(sr.namespace).Patch(context.Background(), sr.pod, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	require.NoError(t, err)
}

// chat sends count requests to model, requires them to succeed and returns their access log
// entries.
func (sr *standaloneRouter) chat(t *testing.T, model string, count int) map[string]accessLogRouting {
	t.Helper()
	since := metav1.Now()
	ids := sr.chatWithoutAccessLog(t, model, count)

	entries := map[string]accessLogRouting{}
	require.Eventually(t, func() bool {
		logs, err := standalonePodLogs(sr.namespace, sr.pod, &since)
		if err != nil {
			return false
		}
		for _, line := range strings.Split(logs, "\n") {
			entry, ok := utils.ParseRouterAccessLogLine([]byte(line))
			if ok && ids[entry.RequestID] {
				entries[entry.RequestID] = accessLogRouting{SelectedPod: entry.SelectedPod, ModelServer: entry.ModelServer}
			}
		}
		return len(entries) == count
	}, 30*time.Second, time.Second, "every request should be written to the access log")
	return entries
}

// chatUntilSeen sends batches of requests to model until every endpoint in want has been
// selected, and returns the access log entries of all requests. It fails as soon as an
// endpoint outside want is selected.
func (sr *standaloneRouter) chatUntilSeen(t *testing.T, model string, want ...string) []accessLogRouting {
	t.Helper()
	expected := map[string]bool{}
	for _, endpoint := range want {
		expected[endpoint] = true
	}
	var entries []accessLogRouting
	seen := map[string]int{}
	for range standaloneMaxBatches {
		for _, entry := range sr.chat(t, model, standaloneRequests) {
			require.True(t, expected[entry.SelectedPod], "unexpected endpoint %s selected, want one of %v", entry.SelectedPod, want)
			seen[entry.SelectedPod]++
			entries = append(entries, entry)
		}
		if len(seen) == len(expected) {
			return entries
		}
	}
	require.Failf(t, "not every endpoint was selected", "want %v, got %v after %d requests", want, seen, len(entries))
	return nil
}

func (sr *standaloneRouter) chatWithoutAccessLog(t *testing.T, model string, count int) map[string]bool {
	t.Helper()
	ids := map[string]bool{}
	for i := range count {
		id := fmt.Sprintf("e2e-standalone-%s-%d", utils.RandomString(8), i)
		ids[id] = true
		status, body, err := doSessionBoostChat(sr.chatURL, model, standaloneMessages(), utils.DefaultChatMaxTokens,
			map[string]string{"x-request-id": id}, 30*time.Second)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status, "unexpected response: %s", body)
	}
	return ids
}

type accessLogRouting struct {
	SelectedPod string
	ModelServer string
}

type debugModelServer struct {
	AssociatedPods []string `json:"associatedPods"`
	PrefillPods    []string `json:"prefillPods"`
	DecodePods     []string `json:"decodePods"`
}

// getModelServer reads a ModelServer from the router debug endpoint. It does not assert, so
// it can be polled.
func (sr *standaloneRouter) getModelServer(name string) (debugModelServer, int, error) {
	var ms debugModelServer
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(fmt.Sprintf("%s/debug/config_dump/namespaces/%s/modelservers/%s", sr.debugURL, standaloneNamespace, name))
	if err != nil {
		return ms, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ms, resp.StatusCode, nil
	}
	return ms, resp.StatusCode, json.NewDecoder(resp.Body).Decode(&ms)
}

func (sr *standaloneRouter) counter(name string, labels map[string]string) (float64, error) {
	metrics, err := backendmetrics.ParseMetricsURL(sr.metricsURL)
	if err != nil {
		return 0, err
	}
	return utils.GetCounterValue(metrics, name, labels), nil
}

func (sr *standaloneRouter) pdHistogramCounts(labels map[string]string) (prefill, decode uint64, err error) {
	metrics, err := backendmetrics.ParseMetricsURL(sr.metricsURL)
	if err != nil {
		return 0, 0, err
	}
	return utils.GetHistogramCount(metrics, "kthena_router_request_prefill_duration_seconds", labels),
		utils.GetHistogramCount(metrics, "kthena_router_request_decode_duration_seconds", labels), nil
}

// standalonePodLogs returns the router container logs of the pod, since the given time when
// set.
func standalonePodLogs(namespace, pod string, since *metav1.Time) (string, error) {
	logs, err := testCtx.KubeClient.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: routerContainerName,
		SinceTime: since,
	}).Do(context.Background()).Raw()
	return string(logs), err
}

// staticEndpoint addresses pod by IP. withPort sets the port on the endpoint instead of
// relying on the workloadPort fallback.
func staticEndpoint(name string, pod corev1.Pod, withPort bool) networkingv1alpha1.Endpoint {
	endpoint := networkingv1alpha1.Endpoint{Name: name, Address: pod.Status.PodIP}
	if withPort {
		endpoint.Port = ptr.To[int32](standaloneBackendPort)
	}
	return endpoint
}

func staticModelServer(name string, matchLabels map[string]string, endpoints ...networkingv1alpha1.Endpoint) *networkingv1alpha1.ModelServer {
	ms := &networkingv1alpha1.ModelServer{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkingv1alpha1.SchemeGroupVersion.String(), Kind: networkingv1alpha1.ModelServerKind},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: networkingv1alpha1.ModelServerSpec{
			Model:           ptr.To(standaloneServedModel),
			InferenceEngine: "vLLM",
			Endpoints:       endpoints,
			WorkloadPort:    networkingv1alpha1.WorkloadPort{Port: standaloneBackendPort},
			TrafficPolicy:   &networkingv1alpha1.TrafficPolicy{Timeout: &metav1.Duration{Duration: 10 * time.Second}},
		},
	}
	if matchLabels != nil {
		ms.Spec.WorkloadSelector = &networkingv1alpha1.WorkloadSelector{MatchLabels: matchLabels}
	}
	return ms
}

func staticModelRoute(name, model, modelServer string) *networkingv1alpha1.ModelRoute {
	return &networkingv1alpha1.ModelRoute{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkingv1alpha1.SchemeGroupVersion.String(), Kind: networkingv1alpha1.ModelRouteKind},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: networkingv1alpha1.ModelRouteSpec{
			ModelName: model,
			Rules: []*networkingv1alpha1.Rule{{
				Name:         "default",
				TargetModels: []*networkingv1alpha1.TargetModel{{ModelServerName: modelServer}},
			}},
		},
	}
}

// endpointName is the name the router gives to a static endpoint in scheduling, logs and
// debug output.
func endpointName(modelServer, endpoint string) string {
	return modelServer + ":" + endpoint
}

func endpointPodKey(modelServer, endpoint string) string {
	return standaloneNamespace + "/" + endpointName(modelServer, endpoint)
}

func sameElements(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	a := append([]string(nil), got...)
	b := append([]string(nil), want...)
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
