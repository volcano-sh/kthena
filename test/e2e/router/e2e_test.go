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
	"fmt"
	"os"
	"testing"

	"github.com/volcano-sh/kthena/test/e2e/framework"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	plugincontext "github.com/volcano-sh/kthena/test/e2e/router/router-plugins/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
)

var (
	testCtx         *routercontext.RouterTestContext
	testNamespace   string
	kthenaNamespace string
)

// TestMain runs setup and cleanup for all tests in this package.
func TestMain(m *testing.M) {
	testNamespace = "kthena-e2e-router-" + utils.RandomString(5)

	config := framework.NewDefaultConfig()
	kthenaNamespace = config.Namespace
	// Router tests need networking enabled
	config.NetworkingEnabled = true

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

	// Create test namespace
	if err := testCtx.CreateTestNamespace(); err != nil {
		fmt.Printf("Failed to create test namespace: %v\n", err)
		_ = framework.UninstallKthena(config.Namespace)
		os.Exit(1)
	}

	// Setup common components
	if err := testCtx.SetupCommonComponents(); err != nil {
		fmt.Printf("Failed to setup common components: %v\n", err)
		_ = testCtx.DeleteTestNamespace()
		_ = framework.UninstallKthena(config.Namespace)
		os.Exit(1)
	}

	if err := plugincontext.SetupPluginComponents(testCtx.KubeClient, testCtx.KthenaClient, testNamespace); err != nil {
		fmt.Printf("Failed to setup plugin components: %v\n", err)
		_ = testCtx.CleanupCommonComponents()
		_ = testCtx.DeleteTestNamespace()
		_ = framework.UninstallKthena(config.Namespace)
		os.Exit(1)
	}

	// Run tests
	code := m.Run()

	// Cleanup common components
	if err := testCtx.CleanupCommonComponents(); err != nil {
		fmt.Printf("Failed to cleanup common components: %v\n", err)
	}

	// Delete test namespace
	if err := testCtx.DeleteTestNamespace(); err != nil {
		fmt.Printf("Failed to delete test namespace: %v\n", err)
	}

	if err := framework.UninstallKthena(config.Namespace); err != nil {
		fmt.Printf("Failed to uninstall kthena: %v\n", err)
	}

	os.Exit(code)
}

// NOTE: Most test cases in this package should follow the same pattern as the existing cases:
// 1. Implement the test logic in shared.go as a Shared function (e.g., TestModelRouteSimpleShared)
// 2. Call the shared function from router/e2e_test.go with useGatewayAPI=false (no ParentRefs)
// 3. Call the shared function from gateway-api/e2e_test.go with useGatewayAPI=true (with ParentRefs to default Gateway)
//
// This pattern allows code reuse and ensures that tests work both with and without Gateway API.
// Only Gateway API-specific tests (like TestDuplicateModelName)
// should be implemented directly in gateway-api/e2e_test.go without sharing.

// TestModelRouteSimple tests a simple ModelRoute deployment and access.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteSimple(t *testing.T) {
	TestModelRouteSimpleShared(t, testCtx, testNamespace, false, "")
}

// TestModelRouteMultiModels tests ModelRoute with multiple models.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteMultiModels(t *testing.T) {
	TestModelRouteMultiModelsShared(t, testCtx, testNamespace, false, "")
}

// TestModelRouteResponses tests POST /v1/responses routing through a ModelRoute.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteResponses(t *testing.T) {
	TestModelRouteResponsesShared(t, testCtx, testNamespace, false, "")
}

// TestModelRouteMultimodalPrefixCache verifies media-aware prefix-cache affinity
// for a multimodal Chat Completions request.
func TestModelRouteMultimodalPrefixCache(t *testing.T) {
	TestModelRouteMultimodalPrefixCacheShared(t, testCtx, testNamespace, false, "")
}

// TestModelRoutePrefillDecodeDisaggregation tests PD disaggregation with ModelServing, ModelServer, and ModelRoute.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRoutePrefillDecodeDisaggregation(t *testing.T) {
	TestModelRoutePrefillDecodeDisaggregationShared(t, testCtx, testNamespace, false, "")
}

// TestModelRoutePrefillDecodeMultinode tests PD disaggregation with a multi-node ModelServing.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRoutePrefillDecodeMultinode(t *testing.T) {
	TestModelRoutePrefillDecodeMultinodeShared(t, testCtx, testNamespace, false, "")
}

// TestModelRouteSglangPrefillDecodeDisaggregation tests SGLang PD disaggregation with ModelServing, ModelServer, and ModelRoute.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteSglangPrefillDecodeDisaggregation(t *testing.T) {
	TestModelRouteSglangPrefillDecodeDisaggregationShared(t, testCtx, testNamespace, false, "")
}

// TestModelRoutePrefillDecodeAdvanced verifies PD group pairing, retries on another
// prefill/decode pair and the error returned once every pair has failed.
func TestModelRoutePrefillDecodeAdvanced(t *testing.T) {
	TestModelRoutePrefillDecodeAdvancedShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestModelRouteSubset tests ModelRoute with subset routing.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteSubset(t *testing.T) {
	TestModelRouteSubsetShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestModelRouteWithRateLimit tests local rate limiting enforced by the Kthena Router.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteWithRateLimit(t *testing.T) {
	TestModelRouteWithRateLimitShared(t, testCtx, testNamespace, false, "")
}

// TestModelRouteWithGlobalRateLimit tests global rate limiting enforced by the Kthena Router.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteWithGlobalRateLimit(t *testing.T) {
	TestModelRouteWithGlobalRateLimitShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestModelRouteLora tests ModelRoute with LoRA adapter routing.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestModelRouteLora(t *testing.T) {
	TestModelRouteLoraShared(t, testCtx, testNamespace, false, "")
}

// TestModelRouteDuplicatePreferOldest tests that duplicate ModelRoutes for the same model
// are evaluated oldest-first and the first match wins; after the oldest is deleted, the newer takes over.
func TestModelRouteDuplicatePreferOldest(t *testing.T) {
	TestModelRouteDuplicatePreferOldestShared(t, testCtx, testNamespace, false, "")
}

// TestMetrics tests router metrics collection.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestMetrics(t *testing.T) {
	TestMetricsShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestRateLimitMetrics tests rate limiting metrics accuracy.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestRateLimitMetrics(t *testing.T) {
	TestRateLimitMetricsShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestSglangMetrics verifies that the runtime can correctly scrape and parse SGLang metrics
// from the sglang-mock deployment.
func TestSglangMetrics(t *testing.T) {
	TestSglangMetricsShared(t, testCtx, testNamespace)
}

// TestRouterConfigUpdate verifies that updating the router's ConfigMap and restarting
// the router deployment causes the new configuration to take effect.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestRouterConfigUpdate(t *testing.T) {
	TestRouterConfigUpdateShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestSessionSticky runs session affinity e2e (random scheduler + debug pod header).
func TestSessionSticky(t *testing.T) {
	TestSessionStickyShared(t, testCtx, testNamespace, false, kthenaNamespace)
	TestSessionAffinityModeShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestSessionBoost verifies the basic session boost scheduling behavior.
// This test runs the shared test function without Gateway API (no ParentRefs).
func TestSessionBoost(t *testing.T) {
	TestSessionBoostShared(t, testCtx, testNamespace, false, kthenaNamespace)
}

// TestSessionBoostAdvanced verifies session boost backpressure: inflight limit, queue ordering,
// cancellation, queue-wait timeout and LRU eviction.
func TestSessionBoostAdvanced(t *testing.T) {
	TestSessionBoostAdvancedShared(t, testCtx, testNamespace, false, kthenaNamespace)
}
