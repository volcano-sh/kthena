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
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/sglang"
	routermetrics "github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins"
	"github.com/volcano-sh/kthena/pkg/kthena-router/sessionsticky"
	routerutils "github.com/volcano-sh/kthena/pkg/kthena-router/utils"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/restmapper"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	defaultMetricsURL     = "http://127.0.0.1:9090/metrics"
	defaultScalingTimeout = 3 * time.Minute

	modelServingVLLMPDDisaggregationFixture   = "ModelServing-ds1.5b-pd-disaggregation.yaml"
	modelServerVLLMPDDisaggregationFixture    = "ModelServer-ds1.5b-pd-disaggregation.yaml"
	modelRouteVLLMPDDisaggregationFixture     = "ModelRoute-ds1.5b-pd-disaggregation.yaml"
	modelServingVLLMPDMultinodeFixture        = "ModelServing-ds1.5b-pd-multinode.yaml"
	modelServerVLLMPDMultinodeFixture         = "ModelServer-ds1.5b-pd-multinode.yaml"
	modelRouteVLLMPDMultinodeFixture          = "ModelRoute-ds1.5b-pd-multinode.yaml"
	modelServingSGLangPDDisaggregationFixture = "ModelServing-sglang-pd-disaggregation.yaml"
	modelServerSGLangPDDisaggregationFixture  = "ModelServer-sglang-pd-disaggregation.yaml"
	modelRouteSGLangPDDisaggregationFixture   = "ModelRoute-sglang-pd-disaggregation.yaml"
)

type pdDisaggregationFixtures struct {
	modelServing string
	modelServer  string
	modelRoute   string
}

// WaitForKthenaRouterValidatingWebhook polls until a DryRun ModelRoute create reaches the
// validating webhook (avoids flaky tests while cert-manager / deployment finishes).
func WaitForKthenaRouterValidatingWebhook(t *testing.T, ctx context.Context, kthenaClient *clientset.Clientset, namespace string) {
	t.Helper()
	utils.WaitForRouterValidatingWebhook(t, ctx, kthenaClient, namespace, routercontext.ModelServer1_5bName, "probe-model")
}

func ensureRedis(t *testing.T, kubeClient kubernetes.Interface, namespace string) func() {
	t.Helper()
	ctx := context.Background()

	config, err := utils.GetKubeConfig()
	require.NoError(t, err, "Failed to get kubeconfig")

	dynamicClient, err := dynamic.NewForConfig(config)
	require.NoError(t, err, "Failed to create dynamic client")

	redisManifestPath := filepath.Join(routercontext.TestDataDir, "redis-standalone.yaml")

	redisObjects := utils.LoadUnstructuredYAMLFromFile(redisManifestPath)
	require.NotEmpty(t, redisObjects, "Redis manifest is empty")

	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(kubeClient.Discovery()))
	type createdResourceRef struct {
		gvr       schema.GroupVersionResource
		namespace string
		name      string
	}
	createdRefs := make([]createdResourceRef, 0, len(redisObjects))
	var redisDeploymentName string
	var redisDeploymentCreated bool

	for _, obj := range redisObjects {
		if obj.GetKind() == "Deployment" && redisDeploymentName == "" {
			redisDeploymentName = obj.GetName()
		}
		gvk := obj.GroupVersionKind()
		mapping, mapErr := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		require.NoError(t, mapErr, "Failed to map GVK %s", gvk.String())

		resourceClient := dynamicClient.Resource(mapping.Resource)
		namespaceToUse := obj.GetNamespace()
		resource := func() dynamic.ResourceInterface {
			if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
				if namespaceToUse == "" {
					namespaceToUse = namespace
					obj.SetNamespace(namespaceToUse)
				}
				return resourceClient.Namespace(namespaceToUse)
			}
			return resourceClient
		}()

		_, createErr := resource.Create(ctx, obj, metav1.CreateOptions{})
		if createErr != nil {
			require.True(t, apierrors.IsAlreadyExists(createErr), "Failed to create %s/%s: %v", gvk.Kind, obj.GetName(), createErr)
			continue
		}

		createdRefs = append(createdRefs, createdResourceRef{
			gvr:       mapping.Resource,
			namespace: namespaceToUse,
			name:      obj.GetName(),
		})
		if obj.GetKind() == "Deployment" {
			redisDeploymentCreated = true
		}
	}

	require.NotEmpty(t, redisDeploymentName, "Redis Deployment not found in manifest")

	utils.WaitForDeploymentReady(t, ctx, kubeClient, namespace, redisDeploymentName, 1, 2*time.Minute)
	localPort := utils.AllocateLocalPort(t)
	pf, err := utils.SetupPortForward(namespace, "redis-server", localPort, "6379")
	require.NoError(t, err, "Failed to port-forward Redis")
	defer pf.Close()
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:" + localPort})
	defer client.Close()
	require.Eventually(t, func() bool {
		pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return client.Ping(pingCtx).Err() == nil
	}, 30*time.Second, time.Second, "Redis did not accept connections")
	t.Log("Redis is ready")

	return func() {
		cleanupCtx := context.Background()
		for i := len(createdRefs) - 1; i >= 0; i-- {
			ref := createdRefs[i]
			resourceClient := dynamicClient.Resource(ref.gvr)
			if ref.namespace != "" {
				_ = resourceClient.Namespace(ref.namespace).Delete(cleanupCtx, ref.name, metav1.DeleteOptions{})
			} else {
				_ = resourceClient.Delete(cleanupCtx, ref.name, metav1.DeleteOptions{})
			}
		}
		if redisDeploymentCreated {
			require.Eventually(t, func() bool {
				pods, err := kubeClient.CoreV1().Pods(namespace).List(cleanupCtx, metav1.ListOptions{
					LabelSelector: "app.kubernetes.io/component=redis-server",
				})
				return err == nil && len(pods.Items) == 0
			}, 2*time.Minute, time.Second, "Redis pods should be deleted")
		}
	}
}

func scaleRouterDeployment(t *testing.T, kubeClient kubernetes.Interface, namespace string, replicas int32) func() {
	t.Helper()
	ctx := context.Background()
	const deploymentName = "kthena-router"

	deployment, err := kubeClient.AppsV1().Deployments(namespace).Get(ctx, deploymentName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get kthena-router deployment")

	originalReplicas := int32(1)
	if deployment.Spec.Replicas != nil {
		originalReplicas = *deployment.Spec.Replicas
	}
	if originalReplicas != replicas {
		t.Logf("Scaling kthena-router from %d to %d replicas", originalReplicas, replicas)
		deployment.Spec.Replicas = &replicas
		_, err = kubeClient.AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
		require.NoError(t, err, "Failed to scale kthena-router deployment")
	}

	utils.WaitForDeploymentReady(t, ctx, kubeClient, namespace, deploymentName, replicas, defaultScalingTimeout)
	t.Log("kthena-router deployment is ready")

	return func() {
		if originalReplicas == replicas {
			return
		}
		restoreCtx := context.Background()
		deploy, err := kubeClient.AppsV1().Deployments(namespace).Get(restoreCtx, deploymentName, metav1.GetOptions{})
		if err != nil {
			return
		}
		deploy.Spec.Replicas = &originalReplicas
		_, _ = kubeClient.AppsV1().Deployments(namespace).Update(restoreCtx, deploy, metav1.UpdateOptions{})
	}
}

// setupModelRouteWithGatewayAPI configures ModelRoute with ParentRefs to default Gateway if useGatewayAPI is true.
func setupModelRouteWithGatewayAPI(modelRoute *networkingv1alpha1.ModelRoute, useGatewayAPI bool, kthenaNamespace string) {
	if useGatewayAPI {
		ktNamespace := gatewayv1.Namespace(kthenaNamespace)
		if len(modelRoute.Spec.ParentRefs) > 0 {
			// Update existing parentRefs namespace
			for i := range modelRoute.Spec.ParentRefs {
				modelRoute.Spec.ParentRefs[i].Namespace = &ktNamespace
			}
		} else {
			// Add parentRefs to default Gateway
			modelRoute.Spec.ParentRefs = []gatewayv1.ParentReference{
				{
					Name:      "default",
					Namespace: &ktNamespace,
					Kind:      func() *gatewayv1.Kind { k := gatewayv1.Kind("Gateway"); return &k }(),
				},
			}
		}
	}
}

// TestModelRouteSimpleShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestModelRouteSimpleShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()

	// Deploy ModelRoute
	t.Log("Deploying ModelRoute...")
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = testNamespace

	// Configure ParentRefs if using Gateway API
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	// Register cleanup function to delete ModelRoute after test completes
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	// Test accessing the model route (with retry logic)
	messages := []utils.ChatMessage{
		utils.NewChatMessage("user", "Hello"),
	}
	resp := utils.CheckChatCompletions(t, modelRoute.Spec.ModelName, messages)

	// When Gateway API is enabled, ensure access log includes the Gateway key.
	if useGatewayAPI && kthenaNamespace != "" && resp.StatusCode == 200 {
		routerPod := utils.GetRouterPod(t, testCtx.KubeClient, kthenaNamespace)
		expectedGateway := fmt.Sprintf("%s/%s", kthenaNamespace, "default")
		utils.WaitForPodLogsContain(
			t,
			testCtx.KubeClient,
			kthenaNamespace,
			routerPod.Name,
			90*time.Second,
			[]string{" gateway=" + expectedGateway},
			90*time.Second,
			2*time.Second,
		)
	}
}

// TestModelRouteResponsesShared exercises POST /v1/responses (OpenAI Responses API)
// end to end through a ModelRoute -> ModelServer, against the shared llm-d-inference-sim
// backend which serves /v1/responses natively. It verifies non-streaming and
// streaming behavior, native usage fields, and that opaque Responses request
// fields survive routing.
func TestModelRouteResponsesShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()

	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteResponses.yaml"))
	modelRoute.Namespace = testNamespace
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	modelName := modelRoute.Spec.ModelName
	// The route is served by the same backend as /v1/chat/completions; wait for it
	// to become routable using the existing chat-completions readiness probe.
	utils.WaitForChatModelReady(t, utils.DefaultRouterURL, modelName, []utils.ChatMessage{utils.NewChatMessage("user", "ready?")}, 3*time.Minute)

	responsesURL := strings.Replace(utils.DefaultRouterURL, "/v1/chat/completions", "/v1/responses", 1)
	// The ModelServer rewrites the request model to this upstream name.
	const upstreamModel = "deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B"

	postResponses := func(t *testing.T, body string) (*http.Response, string) {
		t.Helper()
		client := &http.Client{Timeout: 30 * time.Second}
		var resp *http.Response
		var text string
		for attempt := 0; attempt < 5; attempt++ {
			req, err := http.NewRequest(http.MethodPost, responsesURL, strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err = client.Do(req)
			if err != nil {
				t.Logf("attempt %d: %v, retrying...", attempt+1, err)
				time.Sleep(2 * time.Second)
				continue
			}
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			text = string(raw)
			if resp.StatusCode == http.StatusOK {
				break
			}
			t.Logf("attempt %d: status %d body %s, retrying...", attempt+1, resp.StatusCode, text)
			time.Sleep(2 * time.Second)
		}
		return resp, text
	}

	// A structured-list input plus fields that only exist in the Responses API.
	const inputAndInstructions = `"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply OK"}]}],` +
		`"instructions":"Be brief.","metadata":{"trace":"e2e"},"max_output_tokens":16`

	t.Run("NonStreaming", func(t *testing.T) {
		resp, body := postResponses(t, `{"model":"`+modelName+`",`+inputAndInstructions+`}`)
		require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
		t.Logf("responses body: %s", body)

		var parsed struct {
			Object string `json:"object"`
			Model  string `json:"model"`
			Usage  struct {
				InputTokens  *int `json:"input_tokens"`
				OutputTokens *int `json:"output_tokens"`
				TotalTokens  *int `json:"total_tokens"`
			} `json:"usage"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &parsed))
		assert.Equal(t, "response", parsed.Object)
		assert.Equal(t, upstreamModel, parsed.Model, "response echoes the rewritten upstream model")
		assert.NotNil(t, parsed.Usage.InputTokens, "Responses usage.input_tokens is populated")
		assert.NotNil(t, parsed.Usage.OutputTokens, "Responses usage.output_tokens is populated")
		assert.NotNil(t, parsed.Usage.TotalTokens, "Responses usage.total_tokens is populated")
	})

	t.Run("Streaming", func(t *testing.T) {
		resp, body := postResponses(t, `{"model":"`+modelName+`","stream":true,`+inputAndInstructions+`}`)
		require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
		t.Logf("responses stream: %s", body)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
		assert.Contains(t, body, "response.completed", "terminal Responses event is forwarded")
		assert.Contains(t, body, `"output_tokens"`, "usage is present on the terminal streaming event")
		assert.NotContains(t, body, "[DONE]", "Responses SSE must not require a Chat Completions [DONE] marker")
	})
}

// TestModelRouteMultiModelsShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestModelRouteMultiModelsShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()

	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteMultiModels.yaml"))
	modelRoute.Namespace = testNamespace

	// Configure ParentRefs if using Gateway API
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	messages := []utils.ChatMessage{
		utils.NewChatMessage("user", "Hello"),
	}

	t.Run("PremiumHeaderRoutesTo7BModel", func(t *testing.T) {
		headers := map[string]string{"user-type": "premium"}
		resp := utils.CheckChatCompletionsWithHeaders(t, modelRoute.Spec.ModelName, messages, headers)
		assert.Equal(t, 200, resp.StatusCode)
		assert.NotEmpty(t, resp.Body)
		assert.Contains(t, resp.Body, "DeepSeek-R1-Distill-Qwen-7B", "Expected response from 7B model")
	})

	t.Run("DefaultRequestsRouteTo1_5BModel", func(t *testing.T) {
		resp := utils.CheckChatCompletions(t, modelRoute.Spec.ModelName, messages)
		assert.Equal(t, 200, resp.StatusCode)
		assert.NotEmpty(t, resp.Body)
		assert.Contains(t, resp.Body, "DeepSeek-R1-Distill-Qwen-1.5B", "Expected response from 1.5B model")
	})

	t.Run("HeaderMatchingRulePriority", func(t *testing.T) {
		headers := map[string]string{"user-type": "premium"}
		resp := utils.CheckChatCompletionsWithHeaders(t, modelRoute.Spec.ModelName, messages, headers)
		assert.Equal(t, 200, resp.StatusCode)
		assert.NotEmpty(t, resp.Body)
		assert.Contains(t, resp.Body, "DeepSeek-R1-Distill-Qwen-7B", "Premium header should route to 7B model")
	})

	t.Run("DefaultBehaviorWhenNoRulesMatch", func(t *testing.T) {
		headers := map[string]string{"user-type": "basic"}
		resp := utils.CheckChatCompletionsWithHeaders(t, modelRoute.Spec.ModelName, messages, headers)
		assert.Equal(t, 200, resp.StatusCode)
		assert.NotEmpty(t, resp.Body)
		assert.Contains(t, resp.Body, "DeepSeek-R1-Distill-Qwen-1.5B", "Non-matching header should fall back to 1.5B model")
	})

	t.Run("EmptyHeaderValueFallsToDefault", func(t *testing.T) {
		headers := map[string]string{"user-type": ""}
		resp := utils.CheckChatCompletionsWithHeaders(t, modelRoute.Spec.ModelName, messages, headers)
		assert.Equal(t, 200, resp.StatusCode)
		assert.NotEmpty(t, resp.Body)
		assert.Contains(t, resp.Body, "DeepSeek-R1-Distill-Qwen-1.5B", "Empty header should fall back to 1.5B model")
	})
}

// TestModelRoutePrefillDecodeDisaggregationShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestModelRoutePrefillDecodeDisaggregationShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	testModelRoutePrefillDecodeDisaggregationSharedWithFixtures(
		t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace,
		pdDisaggregationFixtures{
			modelServing: modelServingVLLMPDDisaggregationFixture,
			modelServer:  modelServerVLLMPDDisaggregationFixture,
			modelRoute:   modelRouteVLLMPDDisaggregationFixture,
		},
	)
}

// TestModelRoutePrefillDecodeMultinodeShared verifies PD disaggregation on a multi-node ModelServing.
func TestModelRoutePrefillDecodeMultinodeShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	testModelRoutePrefillDecodeDisaggregationSharedWithFixtures(
		t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace,
		pdDisaggregationFixtures{
			modelServing: modelServingVLLMPDMultinodeFixture,
			modelServer:  modelServerVLLMPDMultinodeFixture,
			modelRoute:   modelRouteVLLMPDMultinodeFixture,
		},
	)
}

// TestModelRouteSglangPrefillDecodeDisaggregationShared verifies SGLang PD disaggregation using
// the same end-to-end flow as vLLM PD tests. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestModelRouteSglangPrefillDecodeDisaggregationShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	testModelRoutePrefillDecodeDisaggregationSharedWithFixtures(
		t, testCtx, testNamespace, useGatewayAPI, kthenaNamespace,
		pdDisaggregationFixtures{
			modelServing: modelServingSGLangPDDisaggregationFixture,
			modelServer:  modelServerSGLangPDDisaggregationFixture,
			modelRoute:   modelRouteSGLangPDDisaggregationFixture,
		},
	)
}

func testModelRoutePrefillDecodeDisaggregationSharedWithFixtures(
	t *testing.T,
	testCtx *routercontext.RouterTestContext,
	testNamespace string,
	useGatewayAPI bool,
	kthenaNamespace string,
	fixtures pdDisaggregationFixtures,
) {
	ctx := context.Background()

	// Deploy ModelServing
	t.Log("Deploying ModelServing for PD disaggregation...")
	modelServing := utils.LoadYAMLFromFile[workloadv1alpha1.ModelServing](filepath.Join(routercontext.TestDataDir, fixtures.modelServing))
	modelServing.Namespace = testNamespace
	createdModelServing, err := testCtx.KthenaClient.WorkloadV1alpha1().ModelServings(testNamespace).Create(ctx, modelServing, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelServing")
	assert.NotNil(t, createdModelServing)
	t.Logf("Created ModelServing: %s/%s", createdModelServing.Namespace, createdModelServing.Name)

	// Register cleanup function to delete ModelServing after test completes
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelServing: %s/%s", createdModelServing.Namespace, createdModelServing.Name)
		if err := testCtx.KthenaClient.WorkloadV1alpha1().ModelServings(testNamespace).Delete(cleanupCtx, createdModelServing.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelServing %s/%s: %v", createdModelServing.Namespace, createdModelServing.Name, err)
		}
	})

	// Wait for ModelServing to be ready
	utils.WaitForModelServingReady(t, ctx, testCtx.KthenaClient, testNamespace, createdModelServing.Name)

	// Deploy ModelServer
	t.Log("Deploying ModelServer for PD disaggregation...")
	modelServer := utils.LoadYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(routercontext.TestDataDir, fixtures.modelServer))
	modelServer.Namespace = testNamespace
	createdModelServer, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, modelServer, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelServer")
	assert.NotNil(t, createdModelServer)
	t.Logf("Created ModelServer: %s/%s", createdModelServer.Namespace, createdModelServer.Name)

	// Register cleanup function to delete ModelServer after test completes
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelServer: %s/%s", createdModelServer.Namespace, createdModelServer.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Delete(cleanupCtx, createdModelServer.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelServer %s/%s: %v", createdModelServer.Namespace, createdModelServer.Name, err)
		}
	})

	// Deploy ModelRoute
	t.Log("Deploying ModelRoute for PD disaggregation...")
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, fixtures.modelRoute))
	modelRoute.Namespace = testNamespace

	// Configure ParentRefs if using Gateway API
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	// Register cleanup function to delete ModelRoute after test completes
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	// Test accessing the model route (with retry logic)
	messages := []utils.ChatMessage{
		utils.NewChatMessage("user", "Hello"),
	}

	// Wait for the python mocker server in the pod to fully start up and bind to its port.
	// Without this, CheckChatCompletions' 65s limit might be exceeded if image pull + startup is slow.
	utils.WaitForChatModelReady(t, utils.DefaultRouterURL, modelRoute.Spec.ModelName, messages, 3*time.Minute)

	verifyPDDisaggregatedChat(t, utils.DefaultRouterURL, defaultMetricsURL, modelRoute.Spec.ModelName)
}

// subsetCanaryBackendCountsFromRouterLogs counts canary traffic to each mock pool using
// router access logs (selected_pod). Chat response bodies no longer differ when both
// backends use the same HuggingFace model id without -v1/-v2 suffixes.
func subsetCanaryBackendCountsFromRouterLogs(t *testing.T, kube kubernetes.Interface, kthenaNamespace string, since *metav1.Time) (v1, v2 int) {
	t.Helper()
	sinceTime := metav1.Now()
	if since != nil {
		sinceTime = *since
	}
	logs := utils.RouterLogsSince(t, kube, kthenaNamespace, sinceTime)
	// Pod names are deployment-prefixed: deepseek-r1-1-5b-v1-<rs>-<suffix>
	return strings.Count(logs, "selected_pod=deepseek-r1-1-5b-v1-"),
		strings.Count(logs, "selected_pod=deepseek-r1-1-5b-v2-")
}

// TestModelRouteSubsetShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestModelRouteSubsetShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()

	// Deploy Canary versions of ModelServer and LLM-Mock
	t.Log("Deploying Canary ModelServers and LLM-Mock deployments...")

	// Deploy Canary LLM-Mock deployments from YAML file
	canaryDeployments := utils.LoadMultiResourceYAMLFromFile[appsv1.Deployment](filepath.Join(routercontext.TestDataDir, "LLM-Mock-ds1.5b-Canary.yaml"))
	require.Len(t, canaryDeployments, 2, "Canary YAML should contain 2 deployments")

	deploymentV1 := canaryDeployments[0]
	deploymentV1.Namespace = testNamespace
	_, err := testCtx.KubeClient.AppsV1().Deployments(testNamespace).Create(ctx, deploymentV1, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create Canary deployment v1")

	deploymentV2 := canaryDeployments[1]
	deploymentV2.Namespace = testNamespace
	_, err = testCtx.KubeClient.AppsV1().Deployments(testNamespace).Create(ctx, deploymentV2, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create Canary deployment v2")

	// Wait for deployments to be ready
	utils.WaitForDeploymentReady(t, ctx, testCtx.KubeClient, testNamespace, "deepseek-r1-1-5b-v1", 1, 2*time.Minute)
	utils.WaitForDeploymentReady(t, ctx, testCtx.KubeClient, testNamespace, "deepseek-r1-1-5b-v2", 1, 2*time.Minute)

	// Deploy Canary ModelServers from YAML file
	canaryModelServers := utils.LoadMultiResourceYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(routercontext.TestDataDir, "ModelServer-ds1.5b-Canary.yaml"))
	require.Len(t, canaryModelServers, 2, "Canary YAML should contain 2 ModelServers")

	modelServerV1 := canaryModelServers[0]
	modelServerV1.Namespace = testNamespace
	_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, modelServerV1, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create Canary ModelServer v1")

	modelServerV2 := canaryModelServers[1]
	modelServerV2.Namespace = testNamespace
	_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, modelServerV2, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create Canary ModelServer v2")

	// Cleanup Canary resources
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Log("Cleaning up Canary resources...")
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Delete(cleanupCtx, "deepseek-r1-1-5b-v1", metav1.DeleteOptions{})
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Delete(cleanupCtx, "deepseek-r1-1-5b-v2", metav1.DeleteOptions{})
		_ = testCtx.KubeClient.AppsV1().Deployments(testNamespace).Delete(cleanupCtx, "deepseek-r1-1-5b-v1", metav1.DeleteOptions{})
		_ = testCtx.KubeClient.AppsV1().Deployments(testNamespace).Delete(cleanupCtx, "deepseek-r1-1-5b-v2", metav1.DeleteOptions{})
	})

	// Create ModelRoute with Canary ModelServer names
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSubset.yaml"))
	modelRoute.Namespace = testNamespace

	// Configure ParentRefs if using Gateway API
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	// Register cleanup function to delete ModelRoute after test completes
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	messages := []utils.ChatMessage{
		utils.NewChatMessage("user", "Hello"),
	}

	t.Run("WeightedTrafficDistribution", func(t *testing.T) {
		const (
			totalRequests = 500
			maxRetries    = 5 // gateway-api conformance/utils/weight retries on statistical variance
			sumTolerance  = 0.01
		)
		expectedV1Ratio := 0.70
		expectedV2Ratio := 0.30
		maxDeviation := 0.05

		for attempt := 0; attempt < maxRetries; attempt++ {
			sinceTime := metav1.NewTime(time.Now().Add(-2 * time.Second))
			for i := 0; i < totalRequests; i++ {
				resp := utils.CheckChatCompletionsQuiet(t, modelRoute.Spec.ModelName, messages)
				assert.Equal(t, 200, resp.StatusCode)
				assert.NotEmpty(t, resp.Body)
			}

			v1Count, v2Count := subsetCanaryBackendCountsFromRouterLogs(t, testCtx.KubeClient, kthenaNamespace, &sinceTime)
			totalFromLogs := v1Count + v2Count
			if totalFromLogs < int(0.85*float64(totalRequests)) {
				t.Logf("Traffic distribution test failed (%d/%d): expected router access logs to cover most requests (got %d lines, v1=%d v2=%d)",
					attempt+1, maxRetries, totalFromLogs, v1Count, v2Count)
				continue
			}
			if v1Count == 0 || v2Count == 0 {
				t.Logf("Traffic distribution test failed (%d/%d): both backends must receive traffic (v1=%d v2=%d)", attempt+1, maxRetries, v1Count, v2Count)
				continue
			}

			v1Ratio := float64(v1Count) / float64(totalFromLogs)
			v2Ratio := float64(v2Count) / float64(totalFromLogs)
			if v1Ratio < expectedV1Ratio-maxDeviation || v1Ratio > expectedV1Ratio+maxDeviation ||
				v2Ratio < expectedV2Ratio-maxDeviation || v2Ratio > expectedV2Ratio+maxDeviation ||
				v1Ratio+v2Ratio < 1.0-sumTolerance || v1Ratio+v2Ratio > 1.0+sumTolerance {
				t.Logf("Traffic distribution test failed (%d/%d): v1=%.1f%% v2=%.1f%% (expected %.0f:%.0f ±%.0f%%)",
					attempt+1, maxRetries, v1Ratio*100, v2Ratio*100, expectedV1Ratio*100, expectedV2Ratio*100, maxDeviation*100)
				continue
			}

			assert.GreaterOrEqual(t, v1Ratio, expectedV1Ratio-maxDeviation)
			assert.LessOrEqual(t, v1Ratio, expectedV1Ratio+maxDeviation)
			assert.GreaterOrEqual(t, v2Ratio, expectedV2Ratio-maxDeviation)
			assert.LessOrEqual(t, v2Ratio, expectedV2Ratio+maxDeviation)
			assert.InDelta(t, 1.0, v1Ratio+v2Ratio, sumTolerance)
			t.Logf("Weight distribution statistics verified (attempt %d/%d):", attempt+1, maxRetries)
			t.Logf("  Total requests: %d, log lines (v1+v2): %d", totalRequests, totalFromLogs)
			t.Logf("  deepseek-r1-1-5b-v1: %d requests (%.1f%%, expected %.1f%%)", v1Count, v1Ratio*100, expectedV1Ratio*100)
			t.Logf("  deepseek-r1-1-5b-v2: %d requests (%.1f%%, expected %.1f%%)", v2Count, v2Ratio*100, expectedV2Ratio*100)
			return
		}
		t.Fatalf("weighted distribution failed after %d attempts", maxRetries)
	})

	t.Run("WeightSumNot100Percent", func(t *testing.T) {
		// Update ModelRoute with weights that don't sum to 100%
		// Weights are relative, so 50:30 means 5/8 and 3/8 traffic distribution
		updatedModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
		require.NoError(t, err)

		// Modify weights to 50:30 (relative weights, will result in 5/8 and 3/8 distribution)
		weight50 := uint32(50)
		weight30 := uint32(30)
		updatedModelRoute.Spec.Rules[0].TargetModels[0].Weight = &weight50
		updatedModelRoute.Spec.Rules[0].TargetModels[1].Weight = &weight30

		_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Update(ctx, updatedModelRoute, metav1.UpdateOptions{})
		require.NoError(t, err, "Failed to update ModelRoute")

		// Wait for the update to propagate - verify by sending test requests until they succeed
		require.Eventually(t, func() bool {
			resp := utils.CheckChatCompletions(t, modelRoute.Spec.ModelName, messages)
			return resp.StatusCode == 200 && resp.Body != "" &&
				strings.Contains(resp.Body, `"choices"`) &&
				strings.Contains(resp.Body, "deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B")
		}, 1*time.Minute, 2*time.Second, "ModelRoute update should propagate and requests should route successfully")

		// The above 200 OK does not guarantee Envoy has fully converged on the new 50:30 weights,
		// because the old 70:30 weights also returned 200 OK. Wait an additional 5 seconds
		// for the Envoy cluster weight update to propagate so we don't skew our distribution sample.
		time.Sleep(5 * time.Second)

		const (
			totalRequests = 500
			maxRetries    = 5
			sumTolerance  = 0.01
		)
		expectedV1Ratio := 0.625
		expectedV2Ratio := 0.375
		maxDeviation := 0.05
		distributionOK := false

		for attempt := 0; attempt < maxRetries; attempt++ {
			// Ensure we only look at logs from requests we are about to make.
			// time.Now() is safer than time.Now().Add(-2s) because it avoids
			// including logs from previous attempts.
			sinceTime := metav1.Now()
			for i := 0; i < totalRequests; i++ {
				resp := utils.CheckChatCompletionsQuiet(t, modelRoute.Spec.ModelName, messages)
				assert.Equal(t, 200, resp.StatusCode)
				assert.NotEmpty(t, resp.Body)
			}

			v1Count, v2Count := subsetCanaryBackendCountsFromRouterLogs(t, testCtx.KubeClient, kthenaNamespace, &sinceTime)
			totalFromLogs := v1Count + v2Count
			if totalFromLogs < int(0.85*float64(totalRequests)) {
				t.Logf("Traffic distribution test failed (%d/%d): expected router access logs to cover most requests (got %d lines, v1=%d v2=%d)",
					attempt+1, maxRetries, totalFromLogs, v1Count, v2Count)
				continue
			}
			if v1Count == 0 || v2Count == 0 {
				t.Logf("Traffic distribution test failed (%d/%d): both backends must receive traffic (v1=%d v2=%d)", attempt+1, maxRetries, v1Count, v2Count)
				continue
			}

			v1Ratio := float64(v1Count) / float64(totalFromLogs)
			v2Ratio := float64(v2Count) / float64(totalFromLogs)
			if v1Ratio < expectedV1Ratio-maxDeviation || v1Ratio > expectedV1Ratio+maxDeviation ||
				v2Ratio < expectedV2Ratio-maxDeviation || v2Ratio > expectedV2Ratio+maxDeviation ||
				v1Ratio+v2Ratio < 1.0-sumTolerance || v1Ratio+v2Ratio > 1.0+sumTolerance {
				t.Logf("Traffic distribution test failed (%d/%d): v1=%.1f%% v2=%.1f%% (expected %.1f:%.1f ±%.0f%%)",
					attempt+1, maxRetries, v1Ratio*100, v2Ratio*100, expectedV1Ratio*100, expectedV2Ratio*100, maxDeviation*100)
				continue
			}

			assert.GreaterOrEqual(t, v1Ratio, expectedV1Ratio-maxDeviation)
			assert.LessOrEqual(t, v1Ratio, expectedV1Ratio+maxDeviation)
			assert.GreaterOrEqual(t, v2Ratio, expectedV2Ratio-maxDeviation)
			assert.LessOrEqual(t, v2Ratio, expectedV2Ratio+maxDeviation)
			assert.InDelta(t, 1.0, v1Ratio+v2Ratio, sumTolerance)
			t.Logf("Normalized weight distribution verified (attempt %d/%d, 50:30 -> 5/8:3/8):", attempt+1, maxRetries)
			t.Logf("  Total requests: %d, log lines (v1+v2): %d", totalRequests, totalFromLogs)
			t.Logf("  deepseek-r1-1-5b-v1: %d requests (%.1f%%, expected %.1f%%)", v1Count, v1Ratio*100, expectedV1Ratio*100)
			t.Logf("  deepseek-r1-1-5b-v2: %d requests (%.1f%%, expected %.1f%%)", v2Count, v2Ratio*100, expectedV2Ratio*100)
			distributionOK = true
			break
		}
		if !distributionOK {
			t.Fatalf("weighted distribution failed after %d attempts", maxRetries)
		}

		// Restore original weights - re-fetch to avoid conflict
		updatedModelRoute, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
		require.NoError(t, err)
		weight70 := uint32(70)
		weight30Restore := uint32(30)
		updatedModelRoute.Spec.Rules[0].TargetModels[0].Weight = &weight70
		updatedModelRoute.Spec.Rules[0].TargetModels[1].Weight = &weight30Restore
		_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Update(ctx, updatedModelRoute, metav1.UpdateOptions{})
		require.NoError(t, err, "Failed to restore ModelRoute weights")
	})
}

// TestModelRouteWithRateLimitShared tests ModelRoute rate limiting (input/output tokens, reset, window).
func TestModelRouteWithRateLimitShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayApi bool, kthenaNamespace string) {
	const (
		rateLimitWindowSeconds = 60
		windowResetBuffer      = 10 * time.Second
		inputTokenLimit        = 30
		outputTokenLimit       = 100
		tokensPerRequest       = 10
	)
	ctx := context.Background()

	standardMessage := []utils.ChatMessage{
		utils.NewChatMessage("user", "hello world"),
	}

	// Test 1: Verify input token rate limit enforcement
	t.Run("VerifyInputTokenRateLimitEnforcement", func(t *testing.T) {
		t.Log("Test 1: Verifying input token rate limit")

		modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteWithRateLimit.yaml"))
		modelRoute.Namespace = testNamespace
		// Only test input rate limit; remove output limit to avoid 429 "output token rate limit exceeded"
		if modelRoute.Spec.RateLimit != nil {
			modelRoute.Spec.RateLimit.OutputTokensPerUnit = nil
		}
		setupModelRouteWithGatewayAPI(modelRoute, useGatewayApi, kthenaNamespace)

		createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create ModelRoute")

		t.Cleanup(func() {
			cleanupCtx := context.Background()
			if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
				t.Logf("Warning: Failed to delete ModelRoute: %v", err)
			}
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "ModelRoute should be created")

		quotaRequests := inputTokenLimit / tokensPerRequest

		// Warm up: absorb routing eventual consistency (404)
		// before the quota-counting loop begins. This request consumes one quota token.
		warmUpResp := utils.SendChatRequestUntilRouterProgrammed(t, createdModelRoute.Spec.ModelName, standardMessage)
		warmUpBody, warmUpErr := io.ReadAll(warmUpResp.Body)
		warmUpResp.Body.Close()
		require.NoError(t, warmUpErr, "Failed to read warm-up response body")
		require.Equal(t, http.StatusOK, warmUpResp.StatusCode,
			"Warm-up request should succeed. Response: %s", string(warmUpBody))
		t.Log("Data plane warm-up succeeded (consumed 1 quota token)")

		// Send remaining quota requests; count successes until rate-limited.
		successCount := 1 // warm-up already consumed 1 token
		for i := 1; i < quotaRequests+2; i++ {
			resp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
			responseBody, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, readErr, "Failed to read response body on request %d", i+1)

			if resp.StatusCode == http.StatusTooManyRequests {
				assert.Contains(t, strings.ToLower(string(responseBody)), "rate limit",
					"Rate limit error response must contain descriptive message")
				break
			}
			require.Equal(t, http.StatusOK, resp.StatusCode,
				"Request %d should succeed or be rate-limited. Response: %s", i+1, string(responseBody))
			successCount++
		}

		assert.InDelta(t, quotaRequests, successCount, 1,
			"Expected ~%d successful requests before rate limiting (got %d)", quotaRequests, successCount)
		t.Logf("Input token rate limit enforced after %d quota-consuming requests", successCount)
	})

	// Test 2 Verify rate limit window accuracy and persistence
	t.Run("VerifyRateLimitWindowAccuracy", func(t *testing.T) {
		t.Log("Test 2: Verifying rate limit window accuracy...")

		modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteWithRateLimit.yaml"))
		modelRoute.Namespace = testNamespace
		modelRoute.Name = modelRoute.Name + "-test2"
		modelRoute.Spec.ModelName = modelRoute.Spec.ModelName + "-test2"
		// Only test input rate limit; remove output limit to avoid 429 "output token rate limit exceeded"
		if modelRoute.Spec.RateLimit != nil {
			modelRoute.Spec.RateLimit.OutputTokensPerUnit = nil
		}
		setupModelRouteWithGatewayAPI(modelRoute, useGatewayApi, kthenaNamespace)

		createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create ModelRoute")

		t.Cleanup(func() {
			cleanupCtx := context.Background()
			if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
				t.Logf("Warning: Failed to delete ModelRoute: %v", err)
			}
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "ModelRoute should be created")

		quotaRequests := inputTokenLimit / tokensPerRequest

		// Warm up: absorb routing eventual consistency (404).
		warmUpResp := utils.SendChatRequestUntilRouterProgrammed(t, createdModelRoute.Spec.ModelName, standardMessage)
		warmUpResp.Body.Close()
		require.Equal(t, http.StatusOK, warmUpResp.StatusCode, "Warm-up request should succeed")

		// Consume full quota
		successCount := 1 // warm-up consumed 1 token
		for i := 1; i < quotaRequests+2; i++ {
			resp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
			resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests {
				break
			}
			assert.Equal(t, http.StatusOK, resp.StatusCode, "Request %d should succeed", i+1)
			successCount++
		}
		assert.InDelta(t, quotaRequests, successCount, 1,
			"Expected ~%d successful requests before rate limiting (got %d)", quotaRequests, successCount)

		// Verify rate limit is active
		rateLimitedResp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
		rateLimitedResp.Body.Close()
		assert.Equal(t, http.StatusTooManyRequests, rateLimitedResp.StatusCode,
			"Rate limit should be active after exhausting quota")

		const halfWindowDuration = 10 * time.Second
		t.Logf("Waiting %v (within rate limit window)...", halfWindowDuration)
		time.Sleep(halfWindowDuration)

		midWindowResp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
		midWindowResp.Body.Close()
		assert.Equal(t, http.StatusTooManyRequests, midWindowResp.StatusCode,
			"Rate limit should persist within the time window")

		// Verify rate limit resets after window expiration
		remainingWindowDuration := (rateLimitWindowSeconds * time.Second) - halfWindowDuration + windowResetBuffer
		t.Logf("Waiting additional %v for window reset (total: %v)...",
			remainingWindowDuration, halfWindowDuration+remainingWindowDuration)
		time.Sleep(remainingWindowDuration)

		postWindowResp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
		postWindowResp.Body.Close()
		assert.Equal(t, http.StatusOK, postWindowResp.StatusCode,
			"Request should succeed after rate limit window expires")

		t.Log(" Rate limit window accuracy verified")
	})

	// Test 3: Verify rate limit reset mechanism
	t.Run("VerifyRateLimitResetMechanism", func(t *testing.T) {
		t.Log("Test 3: Verifying rate limit reset mechanism...")

		modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteWithRateLimit.yaml"))
		modelRoute.Namespace = testNamespace
		modelRoute.Name = modelRoute.Name + "-test3"
		modelRoute.Spec.ModelName = modelRoute.Spec.ModelName + "-test3"
		// Only test input rate limit; remove output limit to avoid 429 "output token rate limit exceeded"
		if modelRoute.Spec.RateLimit != nil {
			modelRoute.Spec.RateLimit.OutputTokensPerUnit = nil
		}
		setupModelRouteWithGatewayAPI(modelRoute, useGatewayApi, kthenaNamespace)

		createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create ModelRoute")

		t.Cleanup(func() {
			cleanupCtx := context.Background()
			if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
				t.Logf("Warning: Failed to delete ModelRoute: %v", err)
			}
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "ModelRoute should be created")

		quotaRequests := inputTokenLimit / tokensPerRequest

		// Warm up: absorb routing eventual consistency (404).
		warmUpResp := utils.SendChatRequestUntilRouterProgrammed(t, createdModelRoute.Spec.ModelName, standardMessage)
		warmUpResp.Body.Close()
		require.Equal(t, http.StatusOK, warmUpResp.StatusCode, "Warm-up request should succeed")

		successCount := 1 // warm-up consumed 1 token
		for i := 1; i < quotaRequests+2; i++ {
			resp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
			resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests {
				break
			}
			assert.Equal(t, http.StatusOK, resp.StatusCode, "Request %d should succeed", i+1)
			successCount++
		}
		assert.InDelta(t, quotaRequests, successCount, 1,
			"Expected ~%d successful requests before rate limiting (got %d)", quotaRequests, successCount)

		// Confirm rate limiting is active
		preResetResp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
		preResetResp.Body.Close()
		assert.Equal(t, http.StatusTooManyRequests, preResetResp.StatusCode,
			"Rate limit should be active before window reset")

		// Wait for complete window reset
		windowResetDuration := (rateLimitWindowSeconds * time.Second) + windowResetBuffer
		t.Logf("Waiting %v for complete rate limit window reset...", windowResetDuration)
		time.Sleep(windowResetDuration)

		// After window reset, full quota is restored — send until rate-limited again.
		fullQuotaRequests := inputTokenLimit / tokensPerRequest
		postResetSuccess := 0
		for i := 0; i < fullQuotaRequests+2; i++ {
			resp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
			resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests {
				break
			}
			assert.Equal(t, http.StatusOK, resp.StatusCode, "Request %d should succeed after reset", i+1)
			postResetSuccess++
		}
		assert.InDelta(t, fullQuotaRequests, postResetSuccess, 1,
			"Expected ~%d successful requests after reset (got %d)", fullQuotaRequests, postResetSuccess)

		t.Logf("Rate limit reset mechanism verified (quota restored: %d requests)", postResetSuccess)
	})

	// Test 4: Verify output token rate limit enforcement
	t.Run("VerifyOutputTokenRateLimitEnforcement", func(t *testing.T) {
		t.Log("Test 4: Verifying output token rate limit (100 tokens/minute)...")

		modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteWithRateLimit.yaml"))
		modelRoute.Namespace = testNamespace
		modelRoute.Name = modelRoute.Name + "-test4"
		modelRoute.Spec.ModelName = modelRoute.Spec.ModelName + "-test4"
		outputLimit := uint32(outputTokenLimit)
		modelRoute.Spec.RateLimit.InputTokensPerUnit = nil
		modelRoute.Spec.RateLimit.OutputTokensPerUnit = &outputLimit
		setupModelRouteWithGatewayAPI(modelRoute, useGatewayApi, kthenaNamespace)

		createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create ModelRoute")

		t.Cleanup(func() {
			cleanupCtx := context.Background()
			if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
				t.Logf("Warning: Failed to delete ModelRoute: %v", err)
			}
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "ModelRoute should be created")

		longerPrompt := []utils.ChatMessage{
			utils.NewChatMessage("user", "Write a detailed explanation of rate limiting, covering token buckets, "+
				"sliding windows, fixed windows, burst handling, refill rates, distributed coordination, "+
				"and how an inference router should charge input and output tokens per model."),
		}

		// Send requests until we hit the output token limit
		var successfulRequests int
		var totalResponseSize int
		var rateLimited bool

		for attempt := 0; attempt < 20; attempt++ {
			resp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, longerPrompt)
			responseBody, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()

			require.NoError(t, readErr, "Failed to read response body")

			if resp.StatusCode == http.StatusOK {
				successfulRequests++
				totalResponseSize += len(responseBody)
				t.Logf("Request %d succeeded, response size: %d bytes (total: %d bytes)",
					attempt+1, len(responseBody), totalResponseSize)
			} else if resp.StatusCode == http.StatusTooManyRequests {
				t.Logf("Output rate limited after %d requests", successfulRequests)
				assert.Contains(t, strings.ToLower(string(responseBody)), "output token rate limit",
					"Rate limit error should come from the output token limit")
				rateLimited = true
				break
			} else if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusServiceUnavailable {
				t.Logf("Data plane not ready (status %d), retrying attempt %d...", resp.StatusCode, attempt+1)
				time.Sleep(1 * time.Second)
			} else {
				t.Fatalf("Unexpected HTTP status %d on attempt %d: %s", resp.StatusCode, attempt+1, string(responseBody))
			}
		}

		// Verify output rate limiting was enforced
		assert.True(t, rateLimited, "Expected output rate limiting to be enforced")
		assert.Greater(t, successfulRequests, 0,
			"Expected at least one successful request before output rate limiting")

		t.Logf(" Output token rate limit enforced after %d requests", successfulRequests)
	})
}

// TestModelRouteWithGlobalRateLimitShared tests global rate limiting (Redis-backed).
func TestModelRouteWithGlobalRateLimitShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayApi bool, kthenaNamespace string) {
	const (
		inputTokenLimit = 300
		maxRequests     = 20
	)
	ctx := context.Background()

	redisCleanup := ensureRedis(t, testCtx.KubeClient, kthenaNamespace)
	t.Cleanup(redisCleanup)

	scaleCleanup := scaleRouterDeployment(t, testCtx.KubeClient, kthenaNamespace, 3)
	t.Cleanup(scaleCleanup)

	standardMessage := []utils.ChatMessage{
		utils.NewChatMessage("user", "hi"),
	}

	buildModelRoute := func(name, modelName, redisAddr string) *networkingv1alpha1.ModelRoute {
		modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteWithGlobalRateLimit.yaml"))
		modelRoute.Namespace = testNamespace
		modelRoute.Name = name
		modelRoute.Spec.ModelName = modelName
		if modelRoute.Spec.RateLimit != nil {
			inputLimit := uint32(inputTokenLimit)
			modelRoute.Spec.RateLimit.InputTokensPerUnit = &inputLimit
			modelRoute.Spec.RateLimit.Unit = networkingv1alpha1.Minute
			modelRoute.Spec.RateLimit.OutputTokensPerUnit = nil // only test input limit; avoid output limit 429
			if modelRoute.Spec.RateLimit.Global != nil && modelRoute.Spec.RateLimit.Global.Redis != nil {
				modelRoute.Spec.RateLimit.Global.Redis.Address = redisAddr
			}
		}
		setupModelRouteWithGatewayAPI(modelRoute, useGatewayApi, kthenaNamespace)
		return modelRoute
	}

	t.Run("VerifyRedisConnectionConfiguration", func(t *testing.T) {
		modelName := "deepseek-global-redis-" + utils.RandomString(5)
		redisAddr := fmt.Sprintf("redis-server.%s.svc.cluster.local:6379", kthenaNamespace)
		modelRoute := buildModelRoute("deepseek-global-redis", modelName, redisAddr)

		createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create ModelRoute")
		t.Cleanup(func() {
			cleanupCtx := context.Background()
			_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{})
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "ModelRoute should be created")

		// Warm up: absorb routing eventual consistency (404).
		warmUpResp := utils.SendChatRequestUntilRouterProgrammed(t, createdModelRoute.Spec.ModelName, standardMessage)
		warmUpResp.Body.Close()
		require.Equal(t, http.StatusOK, warmUpResp.StatusCode, "Warm-up request should succeed")

		var successCount int
		successCount++ // warm-up consumed 1 token
		for i := 1; i < maxRequests; i++ {
			resp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				successCount++
				continue
			}
			assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "Expected rate limit after successes")
			break
		}
		assert.Greater(t, successCount, 0, "Expected at least one successful request before rate limiting")
	})

	t.Run("VerifyGlobalRateLimitSharingAcrossInstances", func(t *testing.T) {
		modelName := "deepseek-global-sharing-" + utils.RandomString(5)
		redisAddr := fmt.Sprintf("redis-server.%s.svc.cluster.local:6379", kthenaNamespace)
		modelRoute := buildModelRoute("deepseek-global-sharing", modelName, redisAddr)

		createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create ModelRoute")
		t.Cleanup(func() {
			cleanupCtx := context.Background()
			_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{})
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "ModelRoute should be created")

		pods := utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace)
		require.GreaterOrEqual(t, len(pods), 3, "Need at least three router pods for global sharing test")

		pf1, err := utils.SetupPortForwardToPod(kthenaNamespace, pods[0].Name, "18080", "8080")
		require.NoError(t, err, "Failed to port-forward to router pod 1")
		t.Cleanup(pf1.Close)

		pf2, err := utils.SetupPortForwardToPod(kthenaNamespace, pods[1].Name, "18081", "8080")
		require.NoError(t, err, "Failed to port-forward to router pod 2")
		t.Cleanup(pf2.Close)

		pf3, err := utils.SetupPortForwardToPod(kthenaNamespace, pods[2].Name, "18082", "8080")
		require.NoError(t, err, "Failed to port-forward to router pod 3")
		t.Cleanup(pf3.Close)

		urls := []string{
			"http://127.0.0.1:18080/v1/chat/completions",
			"http://127.0.0.1:18081/v1/chat/completions",
			"http://127.0.0.1:18082/v1/chat/completions",
		}

		successByURL := make(map[string]int)
		for i := 0; i < maxRequests; i++ {
			url := urls[i%len(urls)]
			resp := utils.SendChatRequestWithRetry(t, url, createdModelRoute.Spec.ModelName, standardMessage, nil)
			if resp.StatusCode == http.StatusOK {
				successByURL[url]++
				continue
			}
			assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "Global rate limit should be enforced across instances")
			break
		}
		assert.Greater(t, successByURL[urls[0]]+successByURL[urls[1]]+successByURL[urls[2]], 0, "Expected successful requests before rate limiting")
	})

	t.Run("VerifyFallbackWhenRedisUnavailable", func(t *testing.T) {
		modelName := "deepseek-global-fallback-" + utils.RandomString(5)
		redisAddr := "redis-server.invalid.svc.cluster.local:6379"
		modelRoute := buildModelRoute("deepseek-global-fallback", modelName, redisAddr)

		createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create ModelRoute")
		t.Cleanup(func() {
			cleanupCtx := context.Background()
			_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{})
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdModelRoute.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "ModelRoute should be created")

		// Warm up: absorb routing eventual consistency (404).
		warmUpResp := utils.SendChatRequestUntilRouterProgrammed(t, createdModelRoute.Spec.ModelName, standardMessage)
		warmUpResp.Body.Close()
		require.Equal(t, http.StatusOK, warmUpResp.StatusCode, "Warm-up request should succeed without Redis")

		for i := 1; i < 5; i++ {
			resp := utils.SendChatRequest(t, createdModelRoute.Spec.ModelName, standardMessage)
			resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode, "Request %d should succeed without Redis", i+1)
		}
	})

	t.Run("VerifyMultipleModelRoutesSharingGlobalRateLimit", func(t *testing.T) {
		modelName := "deepseek-global-multi-" + utils.RandomString(5)
		redisAddr := fmt.Sprintf("redis-server.%s.svc.cluster.local:6379", kthenaNamespace)

		premiumRoute := buildModelRoute("deepseek-global-premium", modelName, redisAddr)
		premium := "premium"
		premiumRoute.Spec.Rules[0].ModelMatch = &networkingv1alpha1.ModelMatch{
			Headers: map[string]*networkingv1alpha1.StringMatch{
				"user-type": {Exact: &premium},
			},
		}

		defaultRoute := buildModelRoute("deepseek-global-default", modelName, redisAddr)

		createdPremium, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, premiumRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create premium ModelRoute")
		t.Cleanup(func() {
			cleanupCtx := context.Background()
			_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdPremium.Name, metav1.DeleteOptions{})
		})

		createdDefault, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, defaultRoute, metav1.CreateOptions{})
		require.NoError(t, err, "Failed to create default ModelRoute")
		t.Cleanup(func() {
			cleanupCtx := context.Background()
			_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdDefault.Name, metav1.DeleteOptions{})
		})

		require.Eventually(t, func() bool {
			mr, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Get(ctx, createdPremium.Name, metav1.GetOptions{})
			return err == nil && mr != nil
		}, 2*time.Minute, 2*time.Second, "Premium ModelRoute should be created")

		headers := map[string]string{"user-type": "premium"}
		var premiumSuccess, defaultSuccess int
		for i := 0; i < maxRequests; i++ {
			var resp *utils.ChatCompletionsResponse
			if i%2 == 0 {
				resp = utils.SendChatRequestWithRetry(t, utils.DefaultRouterURL, modelName, standardMessage, headers)
				if resp.StatusCode == http.StatusOK {
					premiumSuccess++
					continue
				}
			} else {
				resp = utils.SendChatRequestWithRetry(t, utils.DefaultRouterURL, modelName, standardMessage, nil)
				if resp.StatusCode == http.StatusOK {
					defaultSuccess++
					continue
				}
			}
			assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "Rate limit should be shared across ModelRoutes")
			break
		}
		assert.Greater(t, premiumSuccess, 0, "Expected premium requests to succeed before rate limiting")
		assert.Greater(t, defaultSuccess, 0, "Expected default requests to succeed before rate limiting")
	})
}

// TestModelRouteLoraShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestModelRouteLoraShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()

	// Deploy ModelRoute with LoRA adapters
	t.Log("Deploying ModelRoute with LoRA adapters...")
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteLora.yaml"))
	modelRoute.Namespace = testNamespace

	// Configure ParentRefs if using Gateway API
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	// Register cleanup function to delete ModelRoute after test completes
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	// Set up port-forward to LLM-Mock pod to load LoRA adapters directly
	// Note: /v1/load_lora_adapter is a management endpoint that should be called directly on the pod, not through the router
	t.Log("Setting up port-forward to LLM-Mock pod for LoRA adapter loading...")
	podList, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=deepseek-r1-7b",
	})
	require.NoError(t, err, "Failed to list LLM-Mock pods")
	require.Greater(t, len(podList.Items), 0, "At least one LLM-Mock pod should be available")

	podName := podList.Items[0].Name
	t.Logf("Using pod %s for LoRA adapter loading", podName)

	pf, err := utils.SetupPortForwardToPod(testNamespace, podName, "9000", "8000")
	require.NoError(t, err, "Failed to setup port-forward to LLM-Mock pod")
	defer pf.Close()

	t.Log("Loading LoRA adapters on backend...")
	utils.LoadLoRAAdapter(t, "http://127.0.0.1:9000", "lora-A", "/models/lora-A")
	utils.LoadLoRAAdapter(t, "http://127.0.0.1:9000", "lora-B", "/models/lora-B")
	t.Log("LoRA adapters loaded successfully")

	messages := []utils.ChatMessage{
		utils.NewChatMessage("user", "Hello"),
	}

	t.Log("Waiting for Router to discover LoRA adapters on pods...")
	utils.WaitForChatModelReady(t, utils.DefaultRouterURL, "lora-A", messages, 60*time.Second)
	utils.WaitForChatModelReady(t, utils.DefaultRouterURL, "lora-B", messages, 60*time.Second)

	// Verify LoRA adapter parameter passing and support for multiple LoRA adapters
	t.Run("VerifyLoRAAdapterParameterPassing", func(t *testing.T) {
		t.Log("Testing LoRA adapter parameter passing in requests...")

		// Test with lora-A - verify route matching works
		t.Run("TestWithLoraA", func(t *testing.T) {
			t.Log("Testing request with lora-A adapter...")
			resp := utils.CheckChatCompletions(t, "lora-A", messages)

			// Verify LLM-Mock accepts LoRA adapter names and processes the request successfully
			assert.Equal(t, 200, resp.StatusCode, "Expected HTTP 200 for successful LoRA adapter request")
			assert.NotEmpty(t, resp.Body, "Response body should not be empty")
			assert.NotContains(t, resp.Body, "route not found", "Route should be matched, not 'route not found'")
			// Verify response contains the LoRA adapter name in the model field
			assert.Contains(t, resp.Body, "lora-A", "Response should contain the LoRA adapter name 'lora-A'")
		})

		// Test with lora-B - verify route matching works
		t.Run("TestWithLoraB", func(t *testing.T) {
			t.Log("Testing request with lora-B adapter...")
			resp := utils.CheckChatCompletions(t, "lora-B", messages)

			// Verify LLM-Mock accepts LoRA adapter names and processes the request successfully
			assert.Equal(t, 200, resp.StatusCode, "Expected HTTP 200 for successful LoRA adapter request")
			assert.NotEmpty(t, resp.Body, "Response body should not be empty")
			assert.NotContains(t, resp.Body, "route not found", "Route should be matched, not 'route not found'")
			// Verify response contains the LoRA adapter name in the model field
			assert.Contains(t, resp.Body, "lora-B", "Response should contain the LoRA adapter name 'lora-B'")
		})
	})

	// Verify error handling when LoRA adapter doesn't exist
	t.Run("VerifyErrorHandlingForNonExistentAdapter", func(t *testing.T) {
		t.Log("Testing error handling for non-existent LoRA adapter...")
		messages := []utils.ChatMessage{
			utils.NewChatMessage("user", "Hello"),
		}

		resp := utils.SendChatRequest(t, "lora-NonExistent", messages)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err, "Failed to read response body")

		// Non-existent LoRA adapter should return 404
		require.Equal(t, http.StatusNotFound, resp.StatusCode, "Expected HTTP 404 status code for non-existent LoRA adapter")
		require.Contains(t, string(body), "route not found", "Expected route-not-found response body")
		t.Logf("Non-existent adapter error handling verified: StatusCode=%d, Response=%s", resp.StatusCode, body)
	})

	// Unload LoRA adapters after test is complete
	t.Log("Unloading LoRA adapters after test...")
	utils.UnloadLoRAAdapter(t, "http://127.0.0.1:9000", "lora-A")
	utils.UnloadLoRAAdapter(t, "http://127.0.0.1:9000", "lora-B")
	t.Log("LoRA adapters unloaded successfully")
}

// TestModelRouteDuplicatePreferOldestShared verifies that when multiple ModelRoutes
// exist for the same model name, the router evaluates them oldest-first (CreationTimestamp)
// and the first matching route wins; after the oldest route is deleted, the next one takes over.
func TestModelRouteDuplicatePreferOldestShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()
	const duplicateModelName = "dup-model"
	weight100 := uint32(100)

	// Create "prebuilt" route first so it gets older CreationTimestamp (oldest-first wins).
	prebuiltRoute := &networkingv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      "prebuilt-route",
		},
		Spec: networkingv1alpha1.ModelRouteSpec{
			ModelName: duplicateModelName,
			Rules: []*networkingv1alpha1.Rule{
				{
					Name: "default",
					TargetModels: []*networkingv1alpha1.TargetModel{
						{ModelServerName: routercontext.ModelServer1_5bName, Weight: &weight100},
					},
				},
			},
		},
	}
	setupModelRouteWithGatewayAPI(prebuiltRoute, useGatewayAPI, kthenaNamespace)
	createdPrebuilt, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, prebuiltRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create prebuilt ModelRoute")
	t.Logf("Created ModelRoute: %s/%s (oldest)", createdPrebuilt.Namespace, createdPrebuilt.Name)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdPrebuilt.Name, metav1.DeleteOptions{})
	})

	// Ensure second route has strictly newer CreationTimestamp (API server uses second precision).
	time.Sleep(2 * time.Second)

	// Create "newer" route second (newer CreationTimestamp).
	newerRoute := &networkingv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      "newer-route",
		},
		Spec: networkingv1alpha1.ModelRouteSpec{
			ModelName: duplicateModelName,
			Rules: []*networkingv1alpha1.Rule{
				{
					Name: "default",
					TargetModels: []*networkingv1alpha1.TargetModel{
						{ModelServerName: routercontext.ModelServer7bName, Weight: &weight100},
					},
				},
			},
		},
	}
	setupModelRouteWithGatewayAPI(newerRoute, useGatewayAPI, kthenaNamespace)
	createdNewer, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, newerRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create newer ModelRoute")
	t.Logf("Created ModelRoute: %s/%s (newer)", createdNewer.Namespace, createdNewer.Name)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdNewer.Namespace, createdNewer.Name)
		_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdNewer.Name, metav1.DeleteOptions{})
	})

	messages := []utils.ChatMessage{utils.NewChatMessage("user", "Hello")}

	// 1) Oldest route should win: traffic goes to 1.5B backend.
	t.Run("PreferOldestRoute", func(t *testing.T) {
		resp := utils.CheckChatCompletions(t, duplicateModelName, messages)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Contains(t, resp.Body, "DeepSeek-R1-Distill-Qwen-1.5B", "Oldest route (prebuilt) should be used; response should be from 1.5B model")
	})

	// 2) Delete oldest route; newer route should take over (7B).
	err = testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(ctx, createdPrebuilt.Name, metav1.DeleteOptions{})
	require.NoError(t, err, "Failed to delete prebuilt ModelRoute")
	t.Log("Deleted prebuilt ModelRoute; expecting newer route to take over")

	// Wait for router to reconcile.
	require.Eventually(t, func() bool {
		resp := utils.SendChatRequestWithRetry(t, utils.DefaultRouterURL, duplicateModelName, messages, nil)
		return resp.StatusCode == 200 && strings.Contains(resp.Body, "DeepSeek-R1-Distill-Qwen-7B")
	}, 2*time.Minute, 2*time.Second, "After deleting oldest route, requests should hit 7B model")

	t.Run("NewerTakesOverAfterOldestDeleted", func(t *testing.T) {
		resp := utils.CheckChatCompletions(t, duplicateModelName, messages)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Contains(t, resp.Body, "DeepSeek-R1-Distill-Qwen-7B", "Newer route should take over after prebuilt is deleted")
	})
}

// TestMetricsShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestMetricsShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()

	// Deploy ModelRoute
	t.Log("Deploying ModelRoute...")
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = testNamespace

	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	messages := []utils.ChatMessage{
		utils.NewChatMessage("user", "Hello"),
	}

	t.Run("VerifyRequestCountAndLatencyMetrics", func(t *testing.T) {
		modelName := modelRoute.Spec.ModelName
		labels := map[string]string{
			"model":       modelName,
			"path":        "/v1/chat/completions",
			"status_code": "200",
		}

		utils.WaitForChatModelReady(t, utils.DefaultRouterURL, modelName, messages, 60*time.Second)

		// Capture baseline metrics
		baselineMetrics, err := backendmetrics.ParseMetricsURL(defaultMetricsURL)
		require.NoError(t, err, "Failed to fetch baseline metrics")

		baselineRequestCount := utils.GetCounterValue(baselineMetrics, "kthena_router_requests_total", labels)
		baselineLatencyCount := utils.GetHistogramCount(baselineMetrics, "kthena_router_request_duration_seconds", labels)

		// Send requests
		for range 3 {
			resp := utils.SendChatRequest(t, modelName, messages)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close(), "Failed to close response body")
			require.NoError(t, err, "Failed to read response body")
			require.Equal(t, 200, resp.StatusCode, "Request failed with body: %s", string(body))
		}

		// Verify metrics incremented by exactly numRequests
		require.Eventually(t, func() bool {
			currentMetrics, err := backendmetrics.ParseMetricsURL(defaultMetricsURL)
			if err != nil {
				return false
			}

			currentRequestCount := utils.GetCounterValue(currentMetrics, "kthena_router_requests_total", labels)
			currentLatencyCount := utils.GetHistogramCount(currentMetrics, "kthena_router_request_duration_seconds", labels)

			requestDelta := currentRequestCount - baselineRequestCount
			latencyDelta := currentLatencyCount - baselineLatencyCount

			t.Logf("Request count: baseline=%.0f, current=%.0f, difference=%.0f (expected %d)",
				baselineRequestCount, currentRequestCount, requestDelta, 3)
			t.Logf("Latency count: baseline=%d, current=%d, difference=%d (expected %d)",
				baselineLatencyCount, currentLatencyCount, latencyDelta, 3)

			return requestDelta == float64(3) && latencyDelta == uint64(3)
		}, 15*time.Second, time.Second, "Metrics did not increment by expected amount")
	})

	t.Run("VerifyErrorMetrics", func(t *testing.T) {
		nonExistentModel := "non-existent-model-xyz"
		labels := map[string]string{
			"error_type":  "route_not_found",
			"model":       routermetrics.UnknownModel,
			"status_code": "404",
		}

		baselineMetrics, err := backendmetrics.ParseMetricsURL(defaultMetricsURL)
		require.NoError(t, err, "Failed to fetch baseline metrics")

		baselineErrorCount := utils.GetCounterValue(baselineMetrics, "kthena_router_requests_total", labels)

		resp := utils.SendChatRequest(t, nonExistentModel, messages)
		defer resp.Body.Close()
		assert.Equal(t, 404, resp.StatusCode)

		require.Eventually(t, func() bool {
			currentMetrics, err := backendmetrics.ParseMetricsURL(defaultMetricsURL)
			if err != nil {
				return false
			}

			currentErrorCount := utils.GetCounterValue(currentMetrics, "kthena_router_requests_total", labels)
			errorDelta := currentErrorCount - baselineErrorCount

			t.Logf("Error count: baseline=%.0f, current=%.0f, difference=%.0f (expected 1)",
				baselineErrorCount, currentErrorCount, errorDelta)

			return errorDelta == 1
		}, 15*time.Second, time.Second, "Error metric did not increment")
	})
}

// TestSglangMetricsShared verifies that the kthena runtime can correctly scrape and parse
// SGLang metrics from the sglang-mock deployment. It uses port-forward to access pod
func TestSglangMetricsShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string) {
	pods := utils.ListPodsByLabel(t, testCtx.KubeClient, testNamespace, "app=sglang-mock")
	require.NotEmpty(t, pods, "No sglang-mock pods found - ensure SetupCommonComponents deployed LLM-Mock-sglang")

	// Find first running pod with PodIP
	var targetPod *corev1.Pod
	for i := range pods {
		if pods[i].Status.Phase == corev1.PodRunning && pods[i].Status.PodIP != "" {
			targetPod = &pods[i]
			break
		}
	}
	require.NotNil(t, targetPod, "No running sglang-mock pod with PodIP found")

	pf, err := utils.SetupPortForwardToPod(testNamespace, targetPod.Name, "30300", "30000")
	require.NoError(t, err, "Failed to setup port-forward to sglang-mock pod")
	defer pf.Close()

	const sglangMockModel = "Qwen/Qwen3-8B"
	chatURL := "http://127.0.0.1:30300/v1/chat/completions"
	// Echo mode returns the user message as completion tokens; a short prompt yields only one
	// token and does not populate sglang:inter_token_latency_seconds (needs >= 2 output tokens).
	chatResp := utils.SendChatRequestWithRetry(t, chatURL, sglangMockModel, []utils.ChatMessage{
		utils.NewChatMessage("user", "hello world this is a longer echo test message for metrics"),
	}, nil)
	require.Equal(t, http.StatusOK, chatResp.StatusCode, "sglang-mock chat request failed: %s", chatResp.Body)

	metricsURL := "http://127.0.0.1:30300/metrics"
	engine := sglang.NewSglangEngine()
	require.Eventually(t, func() bool {
		allMetrics, err := backendmetrics.ParseMetricsURL(metricsURL)
		if err != nil {
			return false
		}
		if _, ok := allMetrics[sglang.TTFT]; !ok {
			return false
		}
		if _, ok := allMetrics[sglang.TPOT]; !ok {
			return false
		}
		histogramMetrics, _ := engine.GetHistogramPodMetrics(allMetrics, nil)
		_, hasTTFT := histogramMetrics[routerutils.TTFT]
		_, hasTPOT := histogramMetrics[routerutils.TPOT]
		return hasTTFT && hasTPOT
	}, 15*time.Second, 500*time.Millisecond, "histogram metrics not populated after chat request")

	allMetrics, err := backendmetrics.ParseMetricsURL(metricsURL)
	require.NoError(t, err, "Failed to fetch metrics from sglang-mock via port-forward")
	require.NotEmpty(t, allMetrics, "No metrics returned from sglang-mock")

	countMetrics := engine.GetCountMetricsInfo(allMetrics)
	assert.Contains(t, countMetrics, routerutils.KVCacheUsage,
		"Missing gpu_usage (sglang:token_usage) in count metrics")
	assert.Contains(t, countMetrics, routerutils.RequestWaitingNum,
		"Missing request_waiting_num (sglang:num_queue_reqs) in count metrics")

	histogramMetrics, _ := engine.GetHistogramPodMetrics(allMetrics, nil)
	assert.Contains(t, histogramMetrics, routerutils.TTFT,
		"Missing TTFT (sglang:time_to_first_token_seconds) in histogram metrics")
	assert.Contains(t, histogramMetrics, routerutils.TPOT,
		"Missing TPOT (sglang:inter_token_latency_seconds) in histogram metrics")

	t.Logf("Pod %s: kv_cache_usage=%.4f, request_waiting_num=%.0f, TTFT=%.6f, TPOT=%.6f",
		targetPod.Name,
		countMetrics[routerutils.KVCacheUsage],
		countMetrics[routerutils.RequestWaitingNum],
		histogramMetrics[routerutils.TTFT],
		histogramMetrics[routerutils.TPOT])
}

// TestRateLimitMetricsShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestRateLimitMetricsShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()

	// Deploy ModelRoute with rate limiting
	t.Log("Deploying ModelRoute with rate limiting...")
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteWithRateLimit.yaml"))
	modelRoute.Namespace = testNamespace

	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	t.Run("VerifyRateLimitExceededMetrics", func(t *testing.T) {
		messages := []utils.ChatMessage{
			utils.NewChatMessage("user", "hello world"),
		}
		modelName := modelRoute.Spec.ModelName

		rateLimitLabels := map[string]string{
			"model": modelName,
			"path":  "/v1/chat/completions",
		}
		requestLabels := map[string]string{
			"model":       modelName,
			"path":        "/v1/chat/completions",
			"status_code": "429",
		}

		baselineMetrics, err := backendmetrics.ParseMetricsURL(defaultMetricsURL)
		require.NoError(t, err, "Failed to fetch baseline metrics")

		baselineRateLimitCount := utils.GetCounterValue(baselineMetrics, "kthena_router_rate_limit_exceeded_total", rateLimitLabels)
		baselineRequestCount := utils.GetCounterValue(baselineMetrics, "kthena_router_requests_total", requestLabels)

		// First request with retry to ensure route is ready
		utils.CheckChatCompletions(t, modelName, messages)

		// Subsequent requests without retry to capture 429 responses
		var successCount, rateLimitedCount int
		for range 10 {
			resp := utils.SendChatRequest(t, modelName, messages)
			switch resp.StatusCode {
			case 200:
				successCount++
			case 429:
				rateLimitedCount++
			}
			resp.Body.Close()
			time.Sleep(100 * time.Millisecond)
		}

		t.Logf("Requests: %d successful, %d rate-limited", successCount, rateLimitedCount)

		require.Eventually(t, func() bool {
			currentMetrics, err := backendmetrics.ParseMetricsURL(defaultMetricsURL)
			if err != nil {
				return false
			}

			currentRateLimitCount := utils.GetCounterValue(currentMetrics, "kthena_router_rate_limit_exceeded_total", rateLimitLabels)
			currentRequestCount := utils.GetCounterValue(currentMetrics, "kthena_router_requests_total", requestLabels)

			rateLimitDelta := currentRateLimitCount - baselineRateLimitCount
			requestDelta := currentRequestCount - baselineRequestCount

			t.Logf("Rate limit exceeded: baseline=%.0f, current=%.0f, difference=%.0f (expected %d)",
				baselineRateLimitCount, currentRateLimitCount, rateLimitDelta, rateLimitedCount)
			t.Logf("429 requests: baseline=%.0f, current=%.0f, difference=%.0f (expected %d)",
				baselineRequestCount, currentRequestCount, requestDelta, rateLimitedCount)

			return rateLimitDelta == float64(rateLimitedCount) && requestDelta == float64(rateLimitedCount)
		}, 15*time.Second, time.Second, "Rate limit metrics did not match expected values")
	})
}

// TestRouterConfigUpdateShared is a shared test function that can be used by both
// router and gateway-api test suites. When useGatewayAPI is true, it configures ModelRoute
// with ParentRefs to the default Gateway.
func TestRouterConfigUpdateShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
	ctx := context.Background()
	const configMapName = "kthena-router-config"
	const routerDeploymentName = "kthena-router"
	const routerConfigKey = "routerConfiguration"

	// Deploy ModelRoute
	t.Log("Deploying ModelRoute...")

	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = testNamespace

	// Configure ParentRefs if using Gateway API
	setupModelRouteWithGatewayAPI(modelRoute, useGatewayAPI, kthenaNamespace)

	createdModelRoute, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(ctx, modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute")
	assert.NotNil(t, createdModelRoute)
	t.Logf("Created ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)

	// Register cleanup function to delete ModelRoute after test completes
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Logf("Cleaning up ModelRoute: %s/%s", createdModelRoute.Namespace, createdModelRoute.Name)
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(cleanupCtx, createdModelRoute.Name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", createdModelRoute.Namespace, createdModelRoute.Name, err)
		}
	})

	messages := []utils.ChatMessage{
		utils.NewChatMessage("user", "Hello"),
	}

	// Verify routing works with the initial (default) config.
	t.Run("VerifyInitialConfig", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err, "Failed to find an available port")
		initialRouterPort := fmt.Sprintf("%d", listener.Addr().(*net.TCPAddr).Port)
		listener.Close()

		pf, err := utils.SetupPortForward(kthenaNamespace, routerDeploymentName, initialRouterPort, "80")
		require.NoError(t, err, "Failed to setup initial port-forward")
		defer pf.Close()

		initialRouterURL := fmt.Sprintf("http://127.0.0.1:%s/v1/chat/completions", initialRouterPort)

		resp := utils.CheckChatCompletionsWithURL(t, initialRouterURL, modelRoute.Spec.ModelName, messages)
		assert.Equal(t, 200, resp.StatusCode, "Routing should work with initial config")
	})

	// Save the original ConfigMap data for restoration after test.
	cm, err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Get(ctx, configMapName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get router ConfigMap")
	originalConfigData := cm.Data[routerConfigKey]
	require.NotEmpty(t, originalConfigData, "Router configuration should not be empty")

	// Register cleanup to restore original ConfigMap, restart router, and
	// re-establish port-forward for subsequent tests.
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Log("Restoring original router ConfigMap...")

		latestCM, err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Get(cleanupCtx, configMapName, metav1.GetOptions{})
		if err != nil {
			t.Logf("Warning: Failed to get ConfigMap for restoration: %v", err)
			return
		}
		latestCM.Data[routerConfigKey] = originalConfigData
		if _, err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Update(cleanupCtx, latestCM, metav1.UpdateOptions{}); err != nil {
			t.Logf("Warning: Failed to restore original ConfigMap: %v", err)
			return
		}

		// Rollout-restart router so the deployment replaces pods gracefully with the restored config.
		if err := utils.RolloutRestartDeployment(cleanupCtx, testCtx.KubeClient, kthenaNamespace, routerDeploymentName, defaultScalingTimeout); err != nil {
			t.Logf("warning: cleanup failed to restart router: %v", err)
		}

		// Wait for the router to become ready with the restored config.
		if err := utils.WaitForDeploymentReadyE(cleanupCtx, testCtx.KubeClient, kthenaNamespace, routerDeploymentName, defaultScalingTimeout); err != nil {
			t.Logf("warning: cleanup failed to wait for router deployment readiness: %v", err)
		}
	})

	// Update the ConfigMap with a new scheduler configuration:
	// use only least-request as score plugin (remove gpu-usage, least-latency, prefix-cache)
	// and increase maxWaitingRequests from 10 to 100.
	updatedConfig := `scheduler:
  pluginConfig:
  - name: least-request
    args:
      maxWaitingRequests: 100
  plugins:
    Filter:
      enabled:
        - least-request
    Score:
      enabled:
        - name: least-request
          weight: 1`

	// Re-fetch the ConfigMap to get the latest ResourceVersion and avoid optimistic concurrency conflicts.
	cm, err = testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Get(ctx, configMapName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to re-fetch router ConfigMap")
	t.Log("Updating router ConfigMap with new scheduler configuration...")
	cm.Data[routerConfigKey] = updatedConfig
	_, err = testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err, "Failed to update router ConfigMap")

	// Record pre-restart pod names to confirm they get replaced.
	preRestartPods := utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace)
	preRestartPodNames := make(map[string]bool, len(preRestartPods))
	for _, pod := range preRestartPods {
		preRestartPodNames[pod.Name] = true
	}

	// Retrieve the deployment to determine its label selector and replica count.
	deployment, err := testCtx.KubeClient.AppsV1().Deployments(kthenaNamespace).Get(ctx, routerDeploymentName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get router deployment")
	routerPodSelector := ""
	for k, v := range deployment.Spec.Selector.MatchLabels {
		if routerPodSelector != "" {
			routerPodSelector += ","
		}
		routerPodSelector += k + "=" + v
	}
	expectedReplicas := int32(1)
	if deployment.Spec.Replicas != nil {
		expectedReplicas = *deployment.Spec.Replicas
	}

	t.Log("Triggering rollout restart for router deployment...")
	err = utils.RolloutRestartDeployment(ctx, testCtx.KubeClient, kthenaNamespace, routerDeploymentName, defaultScalingTimeout)
	require.NoError(t, err, "Failed to rollout restart router deployment")

	// Wait for pre-restart pods to be replaced by new ones.
	require.Eventually(t, func() bool {
		pods, err := testCtx.KubeClient.CoreV1().Pods(kthenaNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: routerPodSelector,
		})
		if err != nil {
			return false
		}
		for _, pod := range pods.Items {
			if preRestartPodNames[pod.Name] {
				return false
			}
		}
		return len(pods.Items) > 0
	}, defaultScalingTimeout, 2*time.Second, "Pre-restart pods should be replaced")

	// Wait for the deployment to be ready with the new pods.
	utils.WaitForDeploymentReady(t, ctx, testCtx.KubeClient, kthenaNamespace, routerDeploymentName, expectedReplicas, defaultScalingTimeout)
	t.Log("Router deployment is ready after restart")

	// Set up independent inference and metrics port-forwards to the restarted router.
	restartedRouterURL, restartedMetricsURL, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	defer closePF()

	// Verify routing works after config update and restart.
	WaitForKthenaRouterValidatingWebhook(t, ctx, testCtx.KthenaClient, kthenaNamespace)

	t.Run("VerifyUpdatedConfig", func(t *testing.T) {
		resp := utils.CheckChatCompletionsWithURL(t, restartedRouterURL, modelRoute.Spec.ModelName, messages)
		assert.Equal(t, 200, resp.StatusCode, "Routing should work after config update and restart")
	})

	// Verify the updated config took effect by checking scheduler plugin metrics.
	// After restart, only the configured score plugins should appear in metrics.
	t.Run("VerifyPluginMetricsAfterConfigUpdate", func(t *testing.T) {
		// With the updated config, only "least-request" should be active as a score plugin.
		require.Eventually(t, func() bool {
			metricsData, err := backendmetrics.ParseMetricsURL(restartedMetricsURL)
			if err != nil {
				return false
			}
			activeCount := utils.GetHistogramCount(metricsData, "kthena_router_scheduler_plugin_duration_seconds", map[string]string{
				"plugin": plugins.LeastRequestPluginName,
				"type":   "score",
			})
			return activeCount > 0
		}, 30*time.Second, time.Second, "Expected least-request score plugin to be active in metrics")

		metricsData, err := backendmetrics.ParseMetricsURL(restartedMetricsURL)
		require.NoError(t, err, "Failed to fetch metrics after config update")

		// Removed plugins should not appear in fresh metrics after restart.
		for _, removedPlugin := range []string{plugins.PrefixCachePluginName, plugins.GPUCacheUsagePluginName, plugins.LeastLatencyPluginName} {
			count := utils.GetHistogramCount(metricsData, "kthena_router_scheduler_plugin_duration_seconds", map[string]string{
				"plugin": removedPlugin,
				"type":   "score",
			})
			assert.Equal(t, uint64(0), count, "Plugin %q should not be active after config update", removedPlugin)
		}
	})
}

// TestSessionStickyShared implements proposal E2E-SS-01..10.
func TestSessionStickyShared(t *testing.T, testCtx *routercontext.RouterTestContext, testNamespace string, useGatewayAPI bool, kthenaNamespace string) {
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

	createdMS := utils.SessionStickyCreateModelServer(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, nil)
	utils.SessionStickyRegisterModelServerCleanup(t, testCtx.KthenaClient, testNamespace, createdMS)

	created := utils.SessionStickyCreateModelRoute(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, kthenaNamespace, useGatewayAPI, nil)
	utils.SessionStickyRegisterModelRouteCleanup(t, testCtx.KthenaClient, testNamespace, created)

	messages := []utils.ChatMessage{utils.NewChatMessage("user", "Hi")}
	utils.WaitForChatModelReady(t, routerConn.URL, created.Spec.ModelName, messages, 5*time.Minute)

	t.Run("NativeHarnessSessions", func(t *testing.T) {
		// 1. Launch the real harness against the router through the test proxy.
		// 2. Drop tools/tool_choice and keep only requests with a native session header.
		// 3. Same-session requests must stick to one selected pod.
		testNativeHarnessSessions(t, testCtx, kthenaNamespace, routerConn.URL, created.Spec.ModelName)
	})

	t.Run("SourceStickiness", func(t *testing.T) {
		cases := []struct {
			name      string
			urlSuffix string
			hdr       map[string]string
		}{
			{name: "Header", hdr: map[string]string{"X-Sticky-Session": "ss01-header"}},
			{name: "Query", urlSuffix: "?sticky_q=ss01-query"},
			{name: "Cookie", hdr: map[string]string{"Cookie": "sticky_sid=ss01-cookie"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				url := routerConn.URL + tc.urlSuffix
				var first string
				for range 6 {
					got := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, url, created.Spec.ModelName, messages, tc.hdr)
					require.NotEmpty(t, got)
					if first == "" {
						first = got
					} else {
						require.Equal(t, first, got, "same session must stick to the same pod within the ModelServer")
					}
				}
			})
		}
		t.Run("HeaderPrecedenceOverQuery", func(t *testing.T) {
			hdr := map[string]string{"X-Sticky-Session": "ss01-header-wins"}
			base := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages, hdr)
			require.NotEmpty(t, base)
			url := routerConn.URL + "?sticky_q=ss01-query-ignored"
			withBoth := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, url, created.Spec.ModelName, messages, hdr)
			require.Equal(t, base, withBoth, "first matching source in spec is Header; query must not change session key")
		})
	})

	t.Run("SessionKeyIsolation", func(t *testing.T) {
		var keyA, keyB string
		var a, b utils.SessionStickyBackend
		require.Eventually(t, func() bool {
			keyA = "ss02-key-a-" + utils.RandomString(6)
			keyB = "ss02-key-b-" + utils.RandomString(6)
			a = utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages,
				map[string]string{"X-Sticky-Session": keyA})
			b = utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages,
				map[string]string{"X-Sticky-Session": keyB})
			return a.Pod != "" && b.Pod != "" && a.Pod != b.Pod
		}, 3*time.Minute, 400*time.Millisecond,
			"two fresh session keys should land on different backends (random score + multiple replicas)")
		second := utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages,
			map[string]string{"X-Sticky-Session": keyA})
		require.Equal(t, a.Pod, second.Pod, "returning to first session key must not adopt second key binding")
	})

	t.Run("NoStickyKeyLoadSpread", func(t *testing.T) {
		seenPods := map[string]struct{}{}
		for range 8 {
			got := utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages, nil)
			require.NotEmpty(t, got.Pod)
			seenPods[got.Pod] = struct{}{}
		}
		require.GreaterOrEqual(t, len(seenPods), 2, "without sticky header expect LB spread across pods of the ModelServer")
	})

	t.Run("NoSessionStickyConfigIgnoresStickyLikeHeader", func(t *testing.T) {
		mr := utils.SessionStickyCreateModelRoute(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, kthenaNamespace, useGatewayAPI, func(m *networkingv1alpha1.ModelRoute) {
			m.Name = "deepseek-ss04"
			m.Spec.ModelName = "deepseek-ss04"
			m.Spec.Rules[0].TargetModels = []*networkingv1alpha1.TargetModel{
				{ModelServerName: routercontext.ModelServer1_5bName},
			}
		})
		utils.SessionStickyRegisterModelRouteCleanup(t, testCtx.KthenaClient, testNamespace, mr)
		utils.WaitForChatModelReady(t, routerConn.URL, mr.Spec.ModelName, messages, 5*time.Minute)
		hdr := map[string]string{"X-Sticky-Session": "ss04-should-be-ignored"}
		seen := map[string]struct{}{}
		for range 8 {
			p := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, mr.Spec.ModelName, messages, hdr)
			require.NotEmpty(t, p)
			seen[p] = struct{}{}
		}
		require.GreaterOrEqual(t, len(seen), 2, "ModelServer without sessionSticky must not pin by client header")
	})

	t.Run("ShortTTLAllowsRebindAfterExpiry", func(t *testing.T) {
		ttl := int32(2)
		ms := utils.SessionStickyCreateModelServer(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, func(m *networkingv1alpha1.ModelServer) {
			m.Name = "deepseek-sticky-ttl"
			m.Spec.TrafficPolicy.SessionSticky.SessionAffinitySeconds = &ttl
		})
		utils.SessionStickyRegisterModelServerCleanup(t, testCtx.KthenaClient, testNamespace, ms)
		mr := utils.SessionStickyCreateModelRoute(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, kthenaNamespace, useGatewayAPI, func(m *networkingv1alpha1.ModelRoute) {
			m.Name = "deepseek-sticky-ttl"
			m.Spec.ModelName = "deepseek-sticky-ttl"
			m.Spec.Rules[0].TargetModels = []*networkingv1alpha1.TargetModel{
				{ModelServerName: ms.Name},
			}
		})
		utils.SessionStickyRegisterModelRouteCleanup(t, testCtx.KthenaClient, testNamespace, mr)
		utils.WaitForChatModelReady(t, routerConn.URL, mr.Spec.ModelName, messages, 5*time.Minute)
		hdr := map[string]string{"X-Sticky-Session": "ss05-ttl"}

		// One bind + one refresh check; avoid hammering requests so TTL is not extended until sleep ends.
		before := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, mr.Spec.ModelName, messages, hdr)
		require.NotEmpty(t, before)
		require.Equal(t, before, utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, mr.Spec.ModelName, messages, hdr),
			"within TTL same session must stay pinned")

		// Last Commit refreshed TTL; wait >2s so MemoryStore Get drops the binding before re-schedule.
		time.Sleep(4 * time.Second)

		after := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, mr.Spec.ModelName, messages, hdr)
		require.NotEmpty(t, after)
		utils.SessionStickyWaitBindingExpiredLog(t, testCtx.KubeClient, kthenaNamespace)
	})

	t.Run("FailoverDeletesStaleBinding", func(t *testing.T) {
		hdr := map[string]string{"X-Sticky-Session": "ss06-failover"}
		stickyPod := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, created.Spec.ModelName, messages, hdr)
		require.NotEmpty(t, stickyPod)
		pod, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).Get(ctx, stickyPod, metav1.GetOptions{})
		require.NoError(t, err, "expected sticky backend pod %s to exist", stickyPod)
		deployName := pod.Labels["app"]
		require.NotEmpty(t, deployName, "sticky backend pod %s missing app label", stickyPod)
		err = testCtx.KubeClient.CoreV1().Pods(testNamespace).Delete(ctx, stickyPod, metav1.DeleteOptions{})
		require.NoError(t, err, "expected to delete the sticky backend pod %s", stickyPod)
		// Deployment ReadyReplicas can still include the deleted pod until its status catches up.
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
		require.NotEqual(t, stickyPod, newPod, "after backend loss same session must not route to deleted pod name")
	})

	t.Run("AdmissionRejectEmptySources", func(t *testing.T) {
		bad := createdMS.DeepCopy()
		bad.Name = "e2e-ss07-bad-" + utils.RandomString(5)
		bad.ResourceVersion = ""
		bad.Spec.TrafficPolicy.SessionSticky = &networkingv1alpha1.SessionSticky{Sources: []networkingv1alpha1.SessionKeySource{}}
		_, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, bad, metav1.CreateOptions{})
		require.Error(t, err)
	})

	t.Run("PDPairStickinessAndFailover", func(t *testing.T) {
		t.Log("Deploying PD stack for SS-08...")
		pdServingName := "e2e-ss08-pd-" + utils.RandomString(6)
		pdModelServerName := pdServingName + "-server"
		sessionKey := "ss08-pd-" + utils.RandomString(8)

		redisCleanup := ensureRedis(t, testCtx.KubeClient, kthenaNamespace)
		defer redisCleanup()
		utils.SessionStickyPatchRouterConfigAndRollout(t, testCtx.KubeClient, testCtx.KthenaClient,
			kthenaNamespace, testCtx.Namespace, utils.SessionStickyE2ERouterYAMLRedis("redis-server:6379"),
			routercontext.ModelServer1_5bName, defaultScalingTimeout, reconnectRouter)
		defer utils.SessionStickyPatchRouterConfigAndRollout(t, testCtx.KubeClient, testCtx.KthenaClient,
			kthenaNamespace, testCtx.Namespace, utils.SessionStickyE2ERouterYAMLMemory(),
			routercontext.ModelServer1_5bName, defaultScalingTimeout, reconnectRouter)

		redisPort := utils.AllocateLocalPort(t)
		redisForward, err := utils.SetupPortForward(kthenaNamespace, "redis-server", redisPort, "6379")
		require.NoError(t, err)
		defer redisForward.Close()
		stickyStore, err := sessionsticky.NewRedisStore("127.0.0.1:" + redisPort)
		require.NoError(t, err)
		defer func() { require.NoError(t, stickyStore.Close()) }()
		storeKey := sessionsticky.MappingKey(types.NamespacedName{
			Namespace: testNamespace,
			Name:      pdModelServerName,
		}, sessionKey)

		modelServing := utils.LoadYAMLFromFile[workloadv1alpha1.ModelServing](filepath.Join(routercontext.TestDataDir, "ModelServing-ds1.5b-pd-disaggregation.yaml"))
		modelServing.Name = pdServingName
		modelServing.Namespace = testNamespace
		for i := range modelServing.Spec.Template.Roles {
			role := &modelServing.Spec.Template.Roles[i]
			role.Replicas = ptr.To[int32](2)
			delete(role.EntryTemplate.Metadata.Labels, workloadv1alpha1.GroupNameLabelKey)
			role.EntryTemplate.Metadata.Labels["app"] = pdServingName
		}
		_, err = testCtx.KthenaClient.WorkloadV1alpha1().ModelServings(testNamespace).Create(ctx, modelServing, metav1.CreateOptions{})
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = testCtx.KthenaClient.WorkloadV1alpha1().ModelServings(testNamespace).Delete(context.Background(), pdServingName, metav1.DeleteOptions{})
		})
		utils.WaitForModelServingReady(t, ctx, testCtx.KthenaClient, testNamespace, pdServingName)

		modelServer := utils.LoadYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(routercontext.TestDataDir, "ModelServer-ds1.5b-pd-disaggregation.yaml"))
		modelServer.Name = pdModelServerName
		modelServer.Namespace = testNamespace
		modelServer.Spec.WorkloadSelector.MatchLabels = map[string]string{"app": pdServingName}
		if modelServer.Spec.TrafficPolicy == nil {
			modelServer.Spec.TrafficPolicy = &networkingv1alpha1.TrafficPolicy{}
		}
		modelServer.Spec.TrafficPolicy.SessionSticky = &networkingv1alpha1.SessionSticky{
			Sources: []networkingv1alpha1.SessionKeySource{
				{Type: networkingv1alpha1.SessionKeySourceHeader, Name: "X-Sticky-Session"},
			},
		}
		_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, modelServer, metav1.CreateOptions{})
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Delete(context.Background(), pdModelServerName, metav1.DeleteOptions{})
		})

		mr := utils.SessionStickyCreateModelRoute(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, kthenaNamespace, useGatewayAPI, func(m *networkingv1alpha1.ModelRoute) {
			m.Name = pdServingName
			m.Spec.ModelName = pdServingName
			if len(m.Spec.Rules) > 0 {
				m.Spec.Rules[0].TargetModels = []*networkingv1alpha1.TargetModel{
					{ModelServerName: pdModelServerName},
				}
			}
		})
		utils.SessionStickyRegisterModelRouteCleanup(t, testCtx.KthenaClient, testNamespace, mr)
		utils.WaitForChatModelReady(t, routerConn.URL, mr.Spec.ModelName, messages, 5*time.Minute)

		hdr := map[string]string{"X-Sticky-Session": sessionKey}
		_ = utils.CheckChatCompletionsWithURLAndHeaders(t, routerConn.URL, mr.Spec.ModelName, messages, hdr)
		firstBinding, ok := stickyStore.Get(ctx, storeKey)
		require.True(t, ok)
		require.True(t, firstBinding.ValidPD())
		require.Equal(t, pdModelServerName, firstBinding.ModelServer)
		for range 3 {
			_ = utils.CheckChatCompletionsWithURLAndHeaders(t, routerConn.URL, mr.Spec.ModelName, messages, hdr)
			nextBinding, found := stickyStore.Get(ctx, storeKey)
			require.True(t, found)
			require.Equal(t, firstBinding, nextBinding,
				"same session must stick to the same prefill/decode pair")
		}

		boundPrefill, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).Get(ctx, firstBinding.PrefillPod, metav1.GetOptions{})
		require.NoError(t, err)
		boundPrefill.Labels["modelserving.volcano.sh/rolename"] = "disabled"
		_, err = testCtx.KubeClient.CoreV1().Pods(testNamespace).Update(ctx, boundPrefill, metav1.UpdateOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			resp := utils.SendChatRequestWithRetryQuiet(t, routerConn.URL, mr.Spec.ModelName, messages, hdr)
			if resp.StatusCode != http.StatusOK || resp.Body == "" ||
				strings.Contains(strings.ToLower(resp.Body), "error") {
				return false
			}
			reboundBinding, found := stickyStore.Get(ctx, storeKey)
			return found && reboundBinding.ValidPD() && reboundBinding.PrefillPod != firstBinding.PrefillPod
		}, 30*time.Second, 500*time.Millisecond, "same session must rebind after the prefill pod becomes unselectable")

		reboundBinding, found := stickyStore.Get(ctx, storeKey)
		require.True(t, found)
		require.True(t, reboundBinding.ValidPD())
		require.NotEqual(t, firstBinding.PrefillPod, reboundBinding.PrefillPod,
			"making the bound prefill pod unselectable must replace the complete pair")
	})

	t.Run("StickyDoesNotOverrideModelRouteWeights", func(t *testing.T) {
		w50 := uint32(50)
		mr := utils.SessionStickyCreateModelRoute(t, ctx, testCtx.KthenaClient, routercontext.TestDataDir, testNamespace, kthenaNamespace, useGatewayAPI, func(m *networkingv1alpha1.ModelRoute) {
			m.Name = "deepseek-ss09"
			m.Spec.ModelName = "deepseek-ss09"
			m.Spec.Rules[0].TargetModels = []*networkingv1alpha1.TargetModel{
				{ModelServerName: createdMS.Name, Weight: &w50},
				{ModelServerName: routercontext.ModelServer7bName, Weight: &w50},
			}
		})
		utils.SessionStickyRegisterModelRouteCleanup(t, testCtx.KthenaClient, testNamespace, mr)
		utils.WaitForChatModelReady(t, routerConn.URL, mr.Spec.ModelName, messages, 5*time.Minute)
		hdr := map[string]string{"X-Sticky-Session": "ss09-same-key"}
		stickyMS := testNamespace + "/" + createdMS.Name
		unstickyMS := testNamespace + "/" + routercontext.ModelServer7bName
		podsByMS := map[string]map[string]struct{}{
			stickyMS:   {},
			unstickyMS: {},
		}
		hitsByMS := map[string]int{}
		const (
			minStickyHits   = 2
			minUnstickyHits = 8
			maxRequests     = 40
		)
		for range maxRequests {
			got := utils.SessionStickySelectedBackendAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, routerConn.URL, mr.Spec.ModelName, messages, hdr)
			require.NotEmpty(t, got.ModelServer)
			require.NotEmpty(t, got.Pod)
			require.Contains(t, podsByMS, got.ModelServer, "unexpected ModelServer %s", got.ModelServer)
			podsByMS[got.ModelServer][got.Pod] = struct{}{}
			hitsByMS[got.ModelServer]++
			if hitsByMS[stickyMS] >= minStickyHits && hitsByMS[unstickyMS] >= minUnstickyHits {
				break
			}
		}
		require.GreaterOrEqual(t, hitsByMS[stickyMS], minStickyHits, "need hits on sticky ModelServer %s", stickyMS)
		require.GreaterOrEqual(t, hitsByMS[unstickyMS], minUnstickyHits, "need hits on unsticky ModelServer %s", unstickyMS)
		require.Len(t, podsByMS[stickyMS], 1, "sticky ModelServer must pin the same pod for one session key")
		require.GreaterOrEqual(t, len(podsByMS[unstickyMS]), 2, "unsticky ModelServer must not pin; expect pod spread")
	})

	t.Run("MultiReplicaRedisStickyStore", func(t *testing.T) {
		redisCleanup := ensureRedis(t, testCtx.KubeClient, kthenaNamespace)
		defer redisCleanup()

		undoScale := scaleRouterDeployment(t, testCtx.KubeClient, kthenaNamespace, 2)
		defer undoScale()

		preRolloutPodNames := utils.SessionStickyPreRolloutRouterPodNames(t, testCtx.KubeClient, kthenaNamespace)

		redisAddr := "redis-server:6379"
		utils.SessionStickyPatchRouterConfigAndRollout(t, testCtx.KubeClient, testCtx.KthenaClient, kthenaNamespace, testCtx.Namespace, utils.SessionStickyE2ERouterYAMLRedis(redisAddr), routercontext.ModelServer1_5bName, defaultScalingTimeout, reconnectRouter)
		defer func() {
			utils.SessionStickyPatchRouterConfigAndRollout(t, testCtx.KubeClient, testCtx.KthenaClient, kthenaNamespace, testCtx.Namespace, utils.SessionStickyE2ERouterYAMLMemory(), routercontext.ModelServer1_5bName, defaultScalingTimeout, reconnectRouter)
		}()

		routerPods := utils.SessionStickyWaitRouterReplicasAfterRollout(
			t, testCtx.KubeClient, kthenaNamespace, preRolloutPodNames, 2, 2, defaultScalingTimeout)

		pf0, err := utils.SetupPortForwardToPod(kthenaNamespace, routerPods[0].Name, "18080", "8080")
		require.NoError(t, err)
		defer pf0.Close()

		pf1, err := utils.SetupPortForwardToPod(kthenaNamespace, routerPods[1].Name, "18081", "8080")
		require.NoError(t, err)
		defer pf1.Close()

		url0 := "http://127.0.0.1:18080/v1/chat/completions"
		url1 := "http://127.0.0.1:18081/v1/chat/completions"
		hdr := map[string]string{"X-Sticky-Session": "ss10-redis-shared"}

		// Establish binding via router replica 0 (writes to Redis).
		first := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, url0, created.Spec.ModelName, messages, hdr)
		require.NotEmpty(t, first)

		// Same session via router replica 1 must read Redis and pin to the same backend.
		second := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, url1, created.Spec.ModelName, messages, hdr)
		require.Equal(t, first, second, "Redis sticky store must share binding across router replicas")

		for i := range 6 {
			url := url0
			if i%2 == 1 {
				url = url1
			}
			pod := utils.SessionStickySelectedPodAfterChatURLHeaders(t, testCtx.KubeClient, kthenaNamespace, url, created.Spec.ModelName, messages, hdr)
			require.Equal(t, first, pod, "alternating router replicas must keep the same backend for one session key")
		}
	})
}
