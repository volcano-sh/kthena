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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jwt"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/test/e2e/framework"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const (
	fairnessMockName = "fairness-mock"
	// fairnessModel is both the ModelRoute model name and the model served by the mock, so
	// the fairness queue and the token usage recorded per user share the same model key.
	fairnessModel = "kthena-mock-fairness"
	// fairnessMockTokenLatency is the mock's inter-token latency (see LLM-Mock-fairness.yaml).
	fairnessMockTokenLatency = 100 * time.Millisecond

	fairnessJWKSName = "fairness-jwks"
	fairnessIssuer   = "https://fairness.e2e.kthena.io"
	fairnessAudience = "kthena-router-e2e"
	fairnessKeyID    = "fairness-e2e"

	// fairnessMaxConcurrent and fairnessQueueTimeout configure FAIRNESS_MAX_CONCURRENT and
	// FAIRNESS_QUEUE_TIMEOUT. A single slot lets one slow request hold back the others.
	fairnessMaxConcurrent = 1
	fairnessQueueTimeout  = 5 * time.Second

	// routerConfigVolume is the kthena-router volume that holds the router configuration.
	routerConfigVolume = "scheduler-config"
)

const (
	fairnessQueueSizeMetric      = "kthena_router_fairness_queue_size"
	fairnessQueueInflightMetric  = "kthena_router_fairness_queue_inflight"
	fairnessQueueDequeueMetric   = "kthena_router_fairness_queue_dequeue_total"
	fairnessQueueDurationMetric  = "kthena_router_fairness_queue_duration_seconds"
	activeUpstreamRequestsMetric = "kthena_router_active_upstream_requests"
)

// fairnessEnv holds what the fairness scheduling subtests share.
type fairnessEnv struct {
	// key signs the JWTs that identify users; the router trusts its public key. When nil,
	// the router runs without authentication and requests carry no user.
	key jwk.Key
	// model is the model requests are sent to and metrics are filtered by.
	model      string
	routerPod  corev1.Pod
	chatURL    string
	metricsURL string
}

// TestFairnessScheduling verifies user fairness scheduling on kthena-router: requests are
// authenticated with JWTs, served through the per-model fairness queue, limited by
// FAIRNESS_MAX_CONCURRENT, ordered by the recent token usage of their users and rejected
// after FAIRNESS_QUEUE_TIMEOUT, and the router refuses to start when session boost is
// also enabled.
func TestFairnessScheduling(t *testing.T) {
	ctx := context.Background()
	suffix := utils.RandomString(5)

	t.Run("RejectsSessionBoost", func(t *testing.T) {
		image, pullPolicy := kthenaRouterImage(t)
		routerConfig := createStandaloneConfigMap(t, testNamespace, "fairness-exclusive-config-"+suffix,
			map[string]string{filepath.Base(standaloneRouterCfg): schedulerOnlyRandom})
		resources := createStandaloneConfigMap(t, testNamespace, "fairness-exclusive-resources-"+suffix, nil)
		pod := standaloneRouterPod(testNamespace, "fairness-exclusive-"+suffix, image, pullPolicy, routerConfig, resources)
		pod.Spec.RestartPolicy = corev1.RestartPolicyNever
		pod.Spec.Containers[0].Env = []corev1.EnvVar{
			{Name: "ENABLE_FAIRNESS_SCHEDULING", Value: "true"},
			{Name: "ENABLE_SESSION_BOOST", Value: "true"},
		}
		createPod(t, pod)

		require.Eventually(t, func() bool {
			got, err := testCtx.KubeClient.CoreV1().Pods(testNamespace).Get(ctx, pod.Name, metav1.GetOptions{})
			return err == nil && got.Status.Phase == corev1.PodFailed
		}, standaloneStartTimeout, time.Second, "router must exit when fairness scheduling and session boost are both enabled")
		logs, err := standalonePodLogs(testNamespace, pod.Name, nil)
		require.NoError(t, err)
		assert.Contains(t, logs, "ENABLE_FAIRNESS_SCHEDULING and ENABLE_SESSION_BOOST are mutually exclusive")
	})

	key := newFairnessSigningKey(t)
	jwksURL := deployFairnessJWKS(t, key)
	deployFairnessBackend(t)
	routerConfig := createFairnessRouterConfig(t, "fairness-router-config-"+suffix, jwksURL)
	env := startFairnessRouter(t, key, routerConfig,
		corev1.EnvVar{Name: "FAIRNESS_MAX_CONCURRENT", Value: fmt.Sprint(fairnessMaxConcurrent)},
		corev1.EnvVar{Name: "FAIRNESS_QUEUE_TIMEOUT", Value: fairnessQueueTimeout.String()},
	)
	chatURL, metricsURL := env.chatURL, env.metricsURL

	t.Run("RejectsUnauthenticatedRequests", func(t *testing.T) {
		otherKey := newFairnessSigningKey(t)
		tests := []struct {
			name    string
			headers map[string]string
		}{
			{name: "missing token"},
			{name: "untrusted signing key", headers: bearer(signFairnessToken(t, otherKey, "intruder", fairnessAudience, time.Hour))},
			{name: "wrong audience", headers: bearer(signFairnessToken(t, key, "intruder", "another-audience", time.Hour))},
			{name: "expired token", headers: bearer(signFairnessToken(t, key, "intruder", fairnessAudience, -time.Minute))},
		}
		baseline := env.scrape(t)
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				status, body, err := doSessionBoostChat(chatURL, fairnessModel, shortFairnessMessages(), utils.DefaultChatMaxTokens, tt.headers, 30*time.Second)
				require.NoError(t, err)
				assert.Equal(t, http.StatusUnauthorized, status, "unexpected response body: %s", body)
			})
		}
		assert.Equal(t, env.counter(baseline, fairnessQueueDequeueMetric), env.counter(env.scrape(t), fairnessQueueDequeueMetric),
			"unauthenticated requests must not reach the fairness queue")
	})

	t.Run("RequestsServedThroughQueue", func(t *testing.T) {
		env.waitForQueueIdle(t)
		const numRequests = 3
		user := "fairness-user-" + utils.RandomString(6)
		since := metav1.Now()
		baseline := env.scrape(t)

		requestIDs := make([]string, numRequests)
		for i := range requestIDs {
			requestIDs[i] = fmt.Sprintf("fairness-served-%d-%s", i, utils.RandomString(6))
			env.chat(t, user, requestIDs[i], shortFairnessMessages(), utils.DefaultChatMaxTokens)
		}

		require.Eventually(t, func() bool {
			current, err := backendmetrics.ParseMetricsURL(metricsURL)
			if err != nil {
				return false
			}
			dequeueDelta := env.counter(current, fairnessQueueDequeueMetric) - env.counter(baseline, fairnessQueueDequeueMetric)
			durationDelta := env.histogramCount(current, fairnessQueueDurationMetric) - env.histogramCount(baseline, fairnessQueueDurationMetric)
			return dequeueDelta == numRequests && durationDelta == numRequests &&
				env.gauge(current, fairnessQueueSizeMetric) == 0 && env.gauge(current, fairnessQueueInflightMetric) == 0
		}, 15*time.Second, 200*time.Millisecond, "fairness queue metrics did not reflect the served requests")

		// The dequeue log carries the user resolved from the JWT subject.
		logs := routerPodLogs(t, testCtx, kthenaNamespace, env.routerPod, since)
		for _, id := range requestIDs {
			assert.Contains(t, logs, fmt.Sprintf("[FairnessScheduling] request dequeued: reqID=%s user=%s model=%s ", id, user, fairnessModel))
		}
	})

	t.Run("ConcurrencyIsLimited", func(t *testing.T) {
		env.waitForQueueIdle(t)
		const numRequests = 4
		messages, maxTokens := echoFairnessRequest(time.Second)
		results := make(chan chatResult, numRequests)
		var wg sync.WaitGroup
		for i := range numRequests {
			env.chatAsync(t, &wg, results, fmt.Sprintf("request-%d", i), "fairness-concurrent-"+utils.RandomString(6), messages, maxTokens)
		}
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()

		// The fairness inflight gauge may briefly read one over the limit while a released
		// permit is handed to the next request, so measure the concurrent upstream requests
		// of the route instead; they end before the request releases its permit.
		var maxUpstream, maxQueueSize float64
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for running := true; running; {
			select {
			case <-done:
				running = false
			case <-ticker.C:
				m, err := backendmetrics.ParseMetricsURL(metricsURL)
				if err != nil {
					continue
				}
				maxUpstream = max(maxUpstream, utils.GetGaugeValue(m, activeUpstreamRequestsMetric,
					map[string]string{"model_route": testNamespace + "/" + fairnessMockName}))
				maxQueueSize = max(maxQueueSize, env.gauge(m, fairnessQueueSizeMetric))
			}
		}
		close(results)
		for r := range results {
			require.NoError(t, r.err, "request %s failed", r.name)
			require.Equal(t, http.StatusOK, r.status, "request %s: %s", r.name, r.body)
		}
		require.Equal(t, float64(fairnessMaxConcurrent), maxUpstream, "concurrent upstream requests must not exceed FAIRNESS_MAX_CONCURRENT")
		require.GreaterOrEqual(t, maxQueueSize, 1.0, "requests beyond FAIRNESS_MAX_CONCURRENT should wait in the queue")
		env.waitForQueueIdle(t)
	})

	t.Run("LighterUserIsDequeuedFirst", func(t *testing.T) {
		env.waitForQueueIdle(t)
		suffix := utils.RandomString(6)
		heavyUser, lightUser := "fairness-heavy-"+suffix, "fairness-light-"+suffix

		// Both users send the same number of requests, but the heavy user's use more
		// tokens, so only token usage tells the users apart.
		heavyMessages, heavyMaxTokens := echoFairnessRequest(time.Second)
		for i := range 2 {
			env.chat(t, heavyUser, fmt.Sprintf("fairness-warmup-heavy-%d-%s", i, suffix), heavyMessages, heavyMaxTokens)
			env.chat(t, lightUser, fmt.Sprintf("fairness-warmup-light-%d-%s", i, suffix), shortFairnessMessages(), utils.DefaultChatMaxTokens)
		}

		dequeuedAt := env.admissionOrder(t, []queuedRequest{
			{name: "heavy-1", user: heavyUser},
			{name: "heavy-2", user: heavyUser},
			{name: "light", user: lightUser},
		})
		require.Less(t, dequeuedAt("light"), dequeuedAt("heavy-1"), "the user with less recent usage should be served first")
		require.Less(t, dequeuedAt("heavy-1"), dequeuedAt("heavy-2"), "requests of the same user should be served in arrival order")
		env.waitForQueueIdle(t)
	})

	t.Run("QueueWaitTimeoutReturnsGatewayTimeout", func(t *testing.T) {
		env.waitForQueueIdle(t)
		blocker := env.startBlocker(t, fairnessQueueTimeout+5*time.Second)

		start := time.Now()
		status, body, err := doSessionBoostChat(chatURL, fairnessModel, shortFairnessMessages(), utils.DefaultChatMaxTokens,
			env.userHeaders(t, "fairness-timeout-"+utils.RandomString(6), ""), 30*time.Second)
		waited := time.Since(start)
		require.NoError(t, err)
		require.Equal(t, http.StatusGatewayTimeout, status, "unexpected response body: %s", body)
		require.GreaterOrEqual(t, waited, fairnessQueueTimeout, "the request should be rejected only after FAIRNESS_QUEUE_TIMEOUT")

		requireBlockerOK(t, blocker)
		env.waitForQueueIdle(t)
		// The timed-out request must not keep the only slot: a new request is served
		// instead of timing out as well.
		env.chat(t, "fairness-after-timeout-"+utils.RandomString(6), "", shortFairnessMessages(), utils.DefaultChatMaxTokens)
	})
}

// newFairnessSigningKey returns a private key whose public part the router trusts through
// the JWKS endpoint.
func newFairnessSigningKey(t *testing.T) jwk.Key {
	t.Helper()
	raw, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	key, err := jwk.Import(raw)
	require.NoError(t, err)
	require.NoError(t, key.Set(jwk.KeyIDKey, fairnessKeyID))
	require.NoError(t, key.Set(jwk.AlgorithmKey, jwa.ES256()))
	return key
}

// signFairnessToken returns a JWT identifying subject, valid for ttl (negative for an
// expired token).
func signFairnessToken(t *testing.T, key jwk.Key, subject, audience string, ttl time.Duration) string {
	t.Helper()
	now := time.Now()
	token, err := jwt.NewBuilder().
		Issuer(fairnessIssuer).
		Audience([]string{audience}).
		Subject(subject).
		IssuedAt(now.Add(min(ttl, 0) - time.Minute)).
		Expiration(now.Add(ttl)).
		Build()
	require.NoError(t, err)
	signed, err := jwt.Sign(token, jwt.WithKey(jwa.ES256(), key))
	require.NoError(t, err)
	return string(signed)
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// deployFairnessJWKS serves the public part of key from the mock provider's admin port and
// returns the in-cluster JWKS URL.
func deployFairnessJWKS(t *testing.T, key jwk.Key) string {
	t.Helper()
	ctx := context.Background()
	image := os.Getenv(externalProviderMockImageEnv)
	require.NotEmpty(t, image, "%s must name the mock image loaded into Kind", externalProviderMockImageEnv)

	publicKey, err := key.PublicKey()
	require.NoError(t, err)
	set := jwk.NewSet()
	require.NoError(t, set.AddKey(publicKey))
	jwks, err := json.Marshal(set)
	require.NoError(t, err)

	labels := map[string]string{"app": fairnessJWKSName}
	service := utils.LoadYAMLFromFile[corev1.Service](filepath.Join(routercontext.TestDataDir, "ExternalProvider-Mock-Service.yaml"))
	service.Namespace = testNamespace
	service.Name = fairnessJWKSName
	service.Spec.Selector = labels
	_, err = testCtx.KubeClient.CoreV1().Services(testNamespace).Create(ctx, service, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create JWKS Service")
	t.Cleanup(func() {
		if routerUsesTemporaryConfig(t) {
			return
		}
		if err := testCtx.KubeClient.CoreV1().Services(testNamespace).Delete(context.Background(), fairnessJWKSName, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete Service %s/%s: %v", testNamespace, fairnessJWKSName, err)
		}
	})

	deployment := utils.LoadYAMLFromFile[appsv1.Deployment](filepath.Join(routercontext.TestDataDir, "ExternalProvider-Mock-Deployment.yaml"))
	deployment.Namespace = testNamespace
	deployment.Name = fairnessJWKSName
	deployment.Spec.Selector.MatchLabels = labels
	deployment.Spec.Template.Labels = labels
	require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
	container := &deployment.Spec.Template.Spec.Containers[0]
	container.Image = image
	container.Env = append(container.Env, corev1.EnvVar{Name: "MOCK_JWKS", Value: string(jwks)})
	_, err = testCtx.KubeClient.AppsV1().Deployments(testNamespace).Create(ctx, deployment, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create JWKS Deployment")
	t.Cleanup(func() {
		if routerUsesTemporaryConfig(t) {
			return
		}
		if err := testCtx.KubeClient.AppsV1().Deployments(testNamespace).Delete(context.Background(), fairnessJWKSName, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete Deployment %s/%s: %v", testNamespace, fairnessJWKSName, err)
		}
	})
	utils.WaitForDeploymentReady(t, ctx, testCtx.KubeClient, testNamespace, fairnessJWKSName, 1, 2*time.Minute)

	return fmt.Sprintf("http://%s.%s.svc:8080/.well-known/jwks.json", fairnessJWKSName, testNamespace)
}

// deployFairnessBackend deploys the slow echo mock and routes fairnessModel to it.
func deployFairnessBackend(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	deployment := utils.LoadYAMLFromFile[appsv1.Deployment](filepath.Join(routercontext.TestDataDir, "LLM-Mock-fairness.yaml"))
	deployment.Namespace = testNamespace
	_, err := testCtx.KubeClient.AppsV1().Deployments(testNamespace).Create(ctx, deployment, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create fairness mock deployment")
	t.Cleanup(func() {
		if err := testCtx.KubeClient.AppsV1().Deployments(testNamespace).Delete(context.Background(), fairnessMockName, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete Deployment %s/%s: %v", testNamespace, fairnessMockName, err)
		}
	})

	modelServer := utils.LoadYAMLFromFile[networkingv1alpha1.ModelServer](filepath.Join(routercontext.TestDataDir, "ModelServer-fairness.yaml"))
	modelServer.Namespace = testNamespace
	_, err = testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Create(ctx, modelServer, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create fairness ModelServer")
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelServers(testNamespace).Delete(context.Background(), fairnessMockName, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelServer %s/%s: %v", testNamespace, fairnessMockName, err)
		}
	})

	createFairnessModelRoute(t, fairnessMockName, fairnessModel)
	utils.WaitForDeploymentReady(t, ctx, testCtx.KubeClient, testNamespace, fairnessMockName, 1, 2*time.Minute)
}

// createFairnessModelRoute routes model to the fairness mock. The router rewrites the model
// name to the one the mock serves, while the fairness queue and token usage stay keyed by model.
func createFairnessModelRoute(t *testing.T, name, model string) {
	t.Helper()
	modelRoute := utils.LoadYAMLFromFile[networkingv1alpha1.ModelRoute](filepath.Join(routercontext.TestDataDir, "ModelRouteSimple.yaml"))
	modelRoute.Namespace = testNamespace
	modelRoute.Name = name
	modelRoute.Spec.ModelName = model
	modelRoute.Spec.Rules[0].TargetModels[0].ModelServerName = fairnessMockName
	_, err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Create(context.Background(), modelRoute, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create ModelRoute %s", name)
	t.Cleanup(func() {
		if err := testCtx.KthenaClient.NetworkingV1alpha1().ModelRoutes(testNamespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ModelRoute %s/%s: %v", testNamespace, name, err)
		}
	})
}

// createFairnessRouterConfig copies the installed router configuration into a new ConfigMap
// and enables JWT authentication against jwksURL, since fairness scheduling identifies users
// by the JWT subject.
func createFairnessRouterConfig(t *testing.T, name, jwksURL string) string {
	t.Helper()
	ctx := context.Background()
	installed, err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Get(ctx, utils.RouterConfigMapName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get router configuration")

	config := map[string]any{}
	require.NoError(t, yaml.Unmarshal([]byte(installed.Data[utils.RouterConfigKey]), &config))
	config["auth"] = map[string]any{
		"issuer":    fairnessIssuer,
		"audiences": []string{fairnessAudience},
		"jwksUri":   jwksURL,
	}
	data, err := yaml.Marshal(config)
	require.NoError(t, err)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: kthenaNamespace},
		Data:       map[string]string{utils.RouterConfigKey: string(data)},
	}
	_, err = testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Create(ctx, cm, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to create fairness router configuration")
	t.Cleanup(func() {
		if routerUsesTemporaryConfig(t) {
			return
		}
		if err := testCtx.KubeClient.CoreV1().ConfigMaps(kthenaNamespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Logf("Warning: Failed to delete ConfigMap %s/%s: %v", kthenaNamespace, name, err)
		}
	})
	return name
}

// routerUsesTemporaryConfig reports whether the kthena-router Deployment still mounts a
// router configuration other than the installed one, for example because restoring it
// failed. The temporary configuration and the JWKS endpoint it points to must then be kept,
// or the router would reject every request and its new pods could not start.
func routerUsesTemporaryConfig(t *testing.T) bool {
	t.Helper()
	deploy, err := testCtx.KubeClient.AppsV1().Deployments(kthenaNamespace).Get(context.Background(), utils.RouterDeploymentName, metav1.GetOptions{})
	if err != nil {
		t.Errorf("Failed to get kthena-router deployment, keeping its fairness test dependencies: %v", err)
		return true
	}
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == routerConfigVolume && v.ConfigMap != nil && v.ConfigMap.Name != utils.RouterConfigMapName {
			t.Errorf("kthena-router still uses ConfigMap %s/%s, keeping its fairness test dependencies", kthenaNamespace, v.ConfigMap.Name)
			return true
		}
	}
	return false
}

// startFairnessRouter enables fairness scheduling on kthena-router with the given router
// configuration and fairness environment variables, and waits until it serves fairnessModel.
// key must be nil when routerConfig is empty, since the installed configuration has no
// authentication.
func startFairnessRouter(t *testing.T, key jwk.Key, routerConfig string, fairnessEnvVars ...corev1.EnvVar) *fairnessEnv {
	t.Helper()
	enableRouterFairness(t, routerConfig, fairnessEnvVars...)

	// Fairness state is per router replica, so log and metric assertions require a single replica.
	routerPods := utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace)
	require.Len(t, routerPods, 1, "fairness e2e expects a single kthena-router replica")
	chatURL, metricsURL, closePF := utils.SetupRouterPortForwardAfterRestart(t, kthenaNamespace)
	t.Cleanup(closePF)

	env := &fairnessEnv{key: key, model: fairnessModel, routerPod: routerPods[0], chatURL: chatURL, metricsURL: metricsURL}
	env.waitForModelReady(t)
	return env
}

// enableRouterFairness enables fairness scheduling on kthena-router with fairnessEnvVars,
// switches it to the routerConfig ConfigMap when set, raises the log verbosity so dequeue
// decisions are logged, and restores the original pod spec on cleanup.
func enableRouterFairness(t *testing.T, routerConfig string, fairnessEnvVars ...corev1.EnvVar) {
	t.Helper()
	ctx := context.Background()

	deploy, err := testCtx.KubeClient.AppsV1().Deployments(kthenaNamespace).Get(ctx, utils.RouterDeploymentName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get kthena-router deployment")
	original := deploy.Spec.Template.Spec.DeepCopy()

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		t.Log("Restoring kthena-router deployment without fairness scheduling...")
		err := utils.UpdateDeploymentAndWaitForRollout(cleanupCtx, testCtx.KubeClient, kthenaNamespace, utils.RouterDeploymentName, func(d *appsv1.Deployment) {
			d.Spec.Template.Spec = *original.DeepCopy()
		}, utils.RouterRolloutTimeout)
		if err != nil {
			// The router may still use the temporary configuration, whose ConfigMap and
			// JWKS endpoint are kept by routerUsesTemporaryConfig.
			t.Errorf("Failed to restore kthena-router deployment: %v", err)
			return
		}
		// The rollouts replaced the router pod that the suite-wide port-forwards were bound to.
		if err := framework.RestartRouterPortForwards(kthenaNamespace); err != nil {
			t.Logf("Warning: Failed to re-establish suite-wide router port-forwards: %v", err)
		}
		if err := utils.WaitForKthenaRouterModelRouteValidatingWebhook(cleanupCtx, testCtx.KthenaClient, testNamespace, routercontext.ModelServer1_5bName, "fairness-webhook-probe-", 3*time.Second, 4*time.Minute, t.Logf); err != nil {
			t.Logf("Warning: kthena-router webhook not ready after restore: %v", err)
		}
	})

	t.Log("Enabling fairness scheduling on kthena-router deployment...")
	err = utils.UpdateDeploymentAndWaitForRollout(ctx, testCtx.KubeClient, kthenaNamespace, utils.RouterDeploymentName, func(d *appsv1.Deployment) {
		spec := &d.Spec.Template.Spec
		for i := range spec.Volumes {
			if routerConfig != "" && spec.Volumes[i].Name == routerConfigVolume && spec.Volumes[i].ConfigMap != nil {
				spec.Volumes[i].ConfigMap.Name = routerConfig
			}
		}
		c := findContainer(d, routerContainerName)
		if c == nil {
			return
		}
		env := make([]corev1.EnvVar, 0, len(c.Env)+len(fairnessEnvVars)+1)
		for _, e := range c.Env {
			// Session boost is mutually exclusive with fairness scheduling.
			if e.Name == "ENABLE_FAIRNESS_SCHEDULING" || e.Name == "ENABLE_SESSION_BOOST" ||
				strings.HasPrefix(e.Name, "FAIRNESS_") || strings.HasPrefix(e.Name, "SESSION_BOOST_") {
				continue
			}
			env = append(env, e)
		}
		env = append(env, corev1.EnvVar{Name: "ENABLE_FAIRNESS_SCHEDULING", Value: "true"})
		c.Env = append(env, fairnessEnvVars...)
		c.Args = append(c.Args, sessionBoostLogVerbosity)
	}, utils.RouterRolloutTimeout)
	require.NoError(t, err, "Failed to enable fairness scheduling on kthena-router")

	require.NoError(t, utils.WaitForKthenaRouterModelRouteValidatingWebhook(ctx, testCtx.KthenaClient, testNamespace, routercontext.ModelServer1_5bName, "fairness-webhook-probe-", 3*time.Second, 4*time.Minute, t.Logf),
		"kthena-router ModelRoute validating webhook did not become ready after enabling fairness scheduling")
}

// shortFairnessMessages returns a one-word prompt that the mock answers almost immediately.
func shortFairnessMessages() []utils.ChatMessage {
	return []utils.ChatMessage{utils.NewChatMessage("user", "Hello")}
}

// echoFairnessRequest returns a prompt and max_tokens for which the echo-mode mock takes
// about d to respond, because each echoed word costs one inter-token latency.
func echoFairnessRequest(d time.Duration) ([]utils.ChatMessage, int) {
	words := int(d/fairnessMockTokenLatency) + 1
	return []utils.ChatMessage{utils.NewChatMessage("user", strings.TrimSpace(strings.Repeat("hold ", words)))}, words
}

// userHeaders authenticates a request as user. requestID is sent as X-Request-ID when set.
func (e *fairnessEnv) userHeaders(t *testing.T, user, requestID string) map[string]string {
	t.Helper()
	headers := map[string]string{}
	if e.key != nil {
		headers = bearer(signFairnessToken(t, e.key, user, fairnessAudience, time.Hour))
	}
	if requestID != "" {
		headers["X-Request-ID"] = requestID
	}
	return headers
}

// waitForModelReady waits until the router serves requests for e.model.
func (e *fairnessEnv) waitForModelReady(t *testing.T) {
	t.Helper()
	headers := e.userHeaders(t, "fairness-probe", "")
	require.Eventually(t, func() bool {
		status, body, err := doSessionBoostChat(e.chatURL, e.model, shortFairnessMessages(), utils.DefaultChatMaxTokens, headers, 10*time.Second)
		if err != nil || status != http.StatusOK {
			t.Logf("waiting for %s: status=%d err=%v body=%s", e.model, status, err, body)
			return false
		}
		return true
	}, 2*time.Minute, 2*time.Second, "router did not serve requests for %s", e.model)
}

// chat sends a single authenticated chat request without retries and requires it to succeed.
func (e *fairnessEnv) chat(t *testing.T, user, requestID string, messages []utils.ChatMessage, maxTokens int) {
	t.Helper()
	status, body, err := doSessionBoostChat(e.chatURL, e.model, messages, maxTokens, e.userHeaders(t, user, requestID), 30*time.Second)
	require.NoError(t, err, "Failed to send chat request")
	require.Equal(t, http.StatusOK, status, "unexpected chat response: %s", body)
}

// chatAsync sends an authenticated chat request in the background and reports its result.
func (e *fairnessEnv) chatAsync(t *testing.T, wg *sync.WaitGroup, results chan<- chatResult, name, user string, messages []utils.ChatMessage, maxTokens int) {
	t.Helper()
	e.chatAsyncWithHeaders(wg, results, name, e.userHeaders(t, user, ""), messages, maxTokens)
}

// chatAsyncWithID is chatAsync with an explicit X-Request-ID, so the request can be found in router logs.
func (e *fairnessEnv) chatAsyncWithID(t *testing.T, wg *sync.WaitGroup, results chan<- chatResult, name, user, requestID string, messages []utils.ChatMessage, maxTokens int) {
	t.Helper()
	e.chatAsyncWithHeaders(wg, results, name, e.userHeaders(t, user, requestID), messages, maxTokens)
}

func (e *fairnessEnv) chatAsyncWithHeaders(wg *sync.WaitGroup, results chan<- chatResult, name string, headers map[string]string, messages []utils.ChatMessage, maxTokens int) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		status, body, err := doSessionBoostChat(e.chatURL, e.model, messages, maxTokens, headers, 30*time.Second)
		results <- chatResult{name: name, status: status, body: body, err: err, duration: time.Since(start)}
	}()
}

// queuedRequest is a short request that admissionOrder queues on behalf of user.
type queuedRequest struct {
	name string
	user string
}

// admissionOrder makes the requests wait in the fairness queue together, in the given
// arrival order, while a blocker holds the only slot, requires all of them to succeed, and
// returns a function that reports when a request was admitted, comparable between requests.
func (e *fairnessEnv) admissionOrder(t *testing.T, requests []queuedRequest) func(name string) int {
	t.Helper()
	suffix := utils.RandomString(6)
	since := metav1.Now()
	// Keep the blocker short enough that the last request is admitted within
	// FAIRNESS_QUEUE_TIMEOUT of the basic test.
	blocker := e.startBlocker(t, time.Duration(len(requests)+1)*time.Second)
	// While waiting for a free slot, the dispatcher already holds the next request it
	// dequeued. Hand it a filler request so that the measured requests all wait in the
	// priority queue together.
	dequeued := e.dequeuedCount(t)
	results := make(chan chatResult, len(requests)+1)
	var wg sync.WaitGroup
	e.chatAsync(t, &wg, results, "filler", "fairness-filler-"+suffix, shortFairnessMessages(), utils.DefaultChatMaxTokens)
	e.waitForDequeuedCount(t, dequeued+1)
	requestIDs := map[string]string{}
	for i, r := range requests {
		requestIDs[r.name] = "fairness-order-" + r.name + "-" + suffix
		e.chatAsyncWithID(t, &wg, results, r.name, r.user, requestIDs[r.name], shortFairnessMessages(), utils.DefaultChatMaxTokens)
		e.waitForQueueSize(t, float64(i+1))
	}

	wg.Wait()
	close(results)
	requireBlockerOK(t, blocker)
	for r := range results {
		require.NoError(t, r.err, "request %s failed", r.name)
		require.Equal(t, http.StatusOK, r.status, "request %s: %s", r.name, r.body)
	}

	// With a single slot every request is admitted only after the previous one has
	// released it, so the order of the "request dequeued" logs is the admission order.
	logs := routerPodLogs(t, testCtx, kthenaNamespace, e.routerPod, since)
	return func(name string) int {
		idx := strings.Index(logs, fmt.Sprintf("request dequeued: reqID=%s ", requestIDs[name]))
		require.GreaterOrEqual(t, idx, 0, "request %s (reqID=%s) was not dequeued", name, requestIDs[name])
		return idx
	}
}

// startBlocker sends a request that occupies the only fairness slot for about d and waits
// until it has been admitted. The returned channel yields its result.
func (e *fairnessEnv) startBlocker(t *testing.T, d time.Duration) <-chan chatResult {
	t.Helper()
	messages, maxTokens := echoFairnessRequest(d)
	headers := e.userHeaders(t, "fairness-blocker-"+utils.RandomString(6), "")
	result := make(chan chatResult, 1)
	go func() {
		start := time.Now()
		status, body, err := doSessionBoostChat(e.chatURL, e.model, messages, maxTokens, headers, d+30*time.Second)
		result <- chatResult{name: "blocker", status: status, body: body, err: err, duration: time.Since(start)}
	}()
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		return err == nil && e.gauge(m, fairnessQueueInflightMetric) == fairnessMaxConcurrent && e.gauge(m, fairnessQueueSizeMetric) == 0
	}, 10*time.Second, 50*time.Millisecond, "blocker request was not admitted")
	return result
}

func (e *fairnessEnv) waitForQueueSize(t *testing.T, want float64) {
	t.Helper()
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		return err == nil && e.gauge(m, fairnessQueueSizeMetric) == want
	}, 10*time.Second, 50*time.Millisecond, "fairness queue size did not reach %.0f", want)
}

func (e *fairnessEnv) waitForQueueIdle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		return err == nil && e.gauge(m, fairnessQueueSizeMetric) == 0 && e.gauge(m, fairnessQueueInflightMetric) == 0
	}, 30*time.Second, 200*time.Millisecond, "fairness queue did not become idle")
}

// dequeuedCount returns how many requests the dispatcher has taken off the queue so far.
func (e *fairnessEnv) dequeuedCount(t *testing.T) float64 {
	t.Helper()
	return e.counter(e.scrape(t), fairnessQueueDequeueMetric)
}

func (e *fairnessEnv) waitForDequeuedCount(t *testing.T, want float64) {
	t.Helper()
	require.Eventually(t, func() bool {
		m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
		return err == nil && e.counter(m, fairnessQueueDequeueMetric) == want
	}, 10*time.Second, 50*time.Millisecond, "fairness dispatcher did not take %.0f requests off the queue", want)
}

func (e *fairnessEnv) scrape(t *testing.T) map[string]*dto.MetricFamily {
	t.Helper()
	m, err := backendmetrics.ParseMetricsURL(e.metricsURL)
	require.NoError(t, err, "Failed to fetch router metrics")
	return m
}

func (e *fairnessEnv) gauge(m map[string]*dto.MetricFamily, name string) float64 {
	return utils.GetGaugeValue(m, name, map[string]string{"model": e.model})
}

func (e *fairnessEnv) counter(m map[string]*dto.MetricFamily, name string) float64 {
	return utils.GetCounterValue(m, name, map[string]string{"model": e.model})
}

func (e *fairnessEnv) histogramCount(m map[string]*dto.MetricFamily, name string) uint64 {
	return utils.GetHistogramCount(m, name, map[string]string{"model": e.model})
}
