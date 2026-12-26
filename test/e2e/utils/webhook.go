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

package utils

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

// webhookProbeAttemptTimeout bounds one probe so a hung attempt is retried on a new connection.
const webhookProbeAttemptTimeout = 5 * time.Second

// WaitForRouterValidatingWebhook polls until the router answers on every webhook the tests write to.
func WaitForRouterValidatingWebhook(
	t *testing.T,
	ctx context.Context,
	kthenaClient *clientset.Clientset,
	namespace, modelServerName, modelName string,
) {
	t.Helper()
	t.Log("Waiting for kthena-router validating webhook to accept requests")
	err := WaitForRouterValidatingWebhookE(ctx, kthenaClient, namespace, modelServerName, modelName)
	require.NoError(t, err, "kthena-router validating webhook did not become ready in time")
}

// WaitForRouterValidatingWebhookE is like WaitForRouterValidatingWebhook but returns an error.
func WaitForRouterValidatingWebhookE(
	ctx context.Context,
	kthenaClient *clientset.Clientset,
	namespace, modelServerName, modelName string,
) error {
	logf := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	probe := webhookProbeRoute(namespace, "webhook-ready-probe-", modelServerName, modelName)
	return waitForRouterWebhooks(ctx, kthenaClient, probe, defaultPollingInterval, 2*time.Minute, logf)
}

func webhookProbeRoute(namespace, namePrefix, modelServerName, modelName string) *networkingv1alpha1.ModelRoute {
	weight100 := uint32(100)
	return &networkingv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      namePrefix + RandomString(5),
		},
		Spec: networkingv1alpha1.ModelRouteSpec{
			ModelName: modelName,
			Rules: []*networkingv1alpha1.Rule{
				{
					Name: "default",
					TargetModels: []*networkingv1alpha1.TargetModel{
						{ModelServerName: modelServerName, Weight: &weight100},
					},
				},
			},
		},
	}
}

// waitForRouterWebhooks dry-run creates one object per webhook path until the router answers each.
func waitForRouterWebhooks(ctx context.Context, kthenaClient *clientset.Clientset, route *networkingv1alpha1.ModelRoute, pollInterval, timeout time.Duration, logf func(string, ...any)) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := kthenaClient.NetworkingV1alpha1()
	dryRun := metav1.CreateOptions{DryRun: []string{"All"}}
	server := &networkingv1alpha1.ModelServer{
		ObjectMeta: route.ObjectMeta,
		Spec: networkingv1alpha1.ModelServerSpec{
			InferenceEngine:  networkingv1alpha1.VLLM,
			WorkloadSelector: &networkingv1alpha1.WorkloadSelector{MatchLabels: map[string]string{"app": route.Name}},
			WorkloadPort:     networkingv1alpha1.WorkloadPort{Port: 8000},
		},
	}
	provider := &networkingv1alpha1.ExternalModelProvider{
		ObjectMeta: route.ObjectMeta,
		Spec: networkingv1alpha1.ExternalModelProviderSpec{
			ProviderType: networkingv1alpha1.OpenAI,
			BaseURL:      "https://probe.example.com",
		},
	}
	// The API server keeps separate connections per webhook path, so each path needs its own probe.
	probes := []struct {
		kind   string
		create func(context.Context) error
	}{
		{"ModelRoute", func(ctx context.Context) error {
			_, err := client.ModelRoutes(route.Namespace).Create(ctx, route, dryRun)
			return err
		}},
		{"ModelServer", func(ctx context.Context) error {
			_, err := client.ModelServers(route.Namespace).Create(ctx, server, dryRun)
			return err
		}},
		{"ExternalModelProvider", func(ctx context.Context) error {
			_, err := client.ExternalModelProviders(route.Namespace).Create(ctx, provider, dryRun)
			return err
		}},
	}
	for _, probe := range probes {
		var lastErr error
		err := wait.PollUntilContextCancel(waitCtx, pollInterval, true, func(ctx context.Context) (bool, error) {
			attemptCtx, cancelAttempt := context.WithTimeout(ctx, webhookProbeAttemptTimeout)
			defer cancelAttempt()
			lastErr = probe.create(attemptCtx)
			if lastErr == nil {
				return true, nil
			}
			if !isTransientWebhookError(lastErr) {
				return false, lastErr
			}
			if logf != nil {
				logf("kthena-router %s validating webhook not ready yet, retrying: %v", probe.kind, lastErr)
			}
			return false, nil
		})
		if err != nil {
			return fmt.Errorf("kthena-router %s validating webhook: %w (last error: %v)", probe.kind, err, lastErr)
		}
	}
	return nil
}

func isTransientWebhookError(err error) bool {
	errStr := err.Error()
	return strings.Contains(errStr, "failed calling webhook") ||
		strings.Contains(errStr, "connect: connection refused") ||
		strings.Contains(errStr, "i/o timeout") ||
		strings.Contains(errStr, "context deadline exceeded") ||
		strings.Contains(errStr, "Client.Timeout exceeded") ||
		strings.Contains(errStr, "awaiting headers") ||
		strings.Contains(errStr, "EOF") ||
		strings.Contains(errStr, "connection reset by peer") ||
		strings.Contains(errStr, "no endpoints available")
}

// WaitForKthenaRouterModelRouteValidatingWebhook also waits for the other webhooks the tests write to.
// modelServerName must reference an existing ModelServer in namespace. probeNamePrefix is prepended to a random suffix.
// logf may be nil. Zero pollInterval defaults to 2s; zero timeout defaults to 4m.
func WaitForKthenaRouterModelRouteValidatingWebhook(ctx context.Context, kthenaClient *clientset.Clientset, namespace, modelServerName, probeNamePrefix string, pollInterval, timeout time.Duration, logf func(string, ...any)) error {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	if timeout <= 0 {
		timeout = 4 * time.Minute
	}
	if probeNamePrefix == "" {
		probeNamePrefix = "webhook-ready-probe-"
	}
	probe := webhookProbeRoute(namespace, probeNamePrefix, modelServerName, "probe-model")
	return waitForRouterWebhooks(ctx, kthenaClient, probe, pollInterval, timeout, logf)
}
