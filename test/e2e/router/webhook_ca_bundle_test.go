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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	"github.com/volcano-sh/kthena/test/e2e/framework"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
)

const (
	routerValidatingWebhookName = "kthena-router-validating-webhook"
	routerWebhookCertSecretName = "kthena-router-webhook-certs"
	routerDeploymentName        = "kthena-router"
	routerPodSelector           = "app.kubernetes.io/component=kthena-router"
)

// TestKthenaRouterWebhookCABundleBackfillAfterWebhookCreation reproduces the Helm install
// ordering where the router Deployment starts before its ValidatingWebhookConfiguration is
// created. It deletes the webhook configuration, restarts the router pod while it is absent,
// then recreates it without a caBundle. The router must backfill the caBundle from the
// certificate Secret without a pod restart and serve ModelRoute admission requests.
func TestKthenaRouterWebhookCABundleBackfillAfterWebhookCreation(t *testing.T) {
	ctx := context.Background()
	kubeClient := testCtx.KubeClient

	secret, err := kubeClient.CoreV1().Secrets(kthenaNamespace).Get(ctx, routerWebhookCertSecretName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get router webhook certificate secret")
	expectedCA := secret.Data["ca.crt"]
	require.NotEmpty(t, expectedCA, "router webhook certificate secret must contain ca.crt")

	originalWebhook, err := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
		ctx, routerValidatingWebhookName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get original router ValidatingWebhookConfiguration")

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		restoreRouterValidatingWebhookConfiguration(cleanupCtx, t, originalWebhook)
		if err := utils.WaitForDeploymentReadyE(cleanupCtx, kubeClient, kthenaNamespace, routerDeploymentName, 2*time.Minute); err != nil {
			t.Errorf("kthena-router deployment did not become ready during cleanup: %v", err)
		}
		if err := utils.WaitForRouterValidatingWebhookE(cleanupCtx, testCtx.KthenaClient, testNamespace,
			routercontext.ModelServer1_5bName, "probe-model"); err != nil {
			t.Errorf("kthena-router validating webhook did not become ready during cleanup: %v", err)
		}
		if err := framework.RestartRouterPortForwards(kthenaNamespace); err != nil {
			t.Errorf("failed to restart router port-forwards during cleanup: %v", err)
		}
	})

	t.Log("Deleting kthena-router ValidatingWebhookConfiguration to simulate it does not exist yet")
	require.NoError(t, kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Delete(
		ctx, routerValidatingWebhookName, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, err := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
			ctx, routerValidatingWebhookName, metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	}, time.Minute, time.Second, "router ValidatingWebhookConfiguration was not deleted")

	t.Log("Restarting kthena-router while its webhook configuration is absent")
	pods, err := kubeClient.CoreV1().Pods(kthenaNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: routerPodSelector,
	})
	require.NoError(t, err, "Failed to list kthena-router pods")
	require.NotEmpty(t, pods.Items, "No kthena-router pods found")
	oldPods := make(map[string]struct{}, len(pods.Items))
	for _, pod := range pods.Items {
		oldPods[pod.Name] = struct{}{}
		require.NoError(t, kubeClient.CoreV1().Pods(kthenaNamespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}),
			"Failed to delete kthena-router pod %s", pod.Name)
	}
	// Wait until a restarted pod is running and has actually attempted the backfill while
	// the webhook configuration is still absent, so recreating it exercises the retry path.
	// Re-list pods on every poll in case the container is restarted.
	require.Eventually(t, func() bool {
		pods, err := kubeClient.CoreV1().Pods(kthenaNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: routerPodSelector,
		})
		if err != nil {
			return false
		}
		for _, pod := range pods.Items {
			if _, isOld := oldPods[pod.Name]; isOld {
				continue
			}
			if pod.Status.Phase != corev1.PodRunning {
				continue
			}
			logs, err := kubeClient.CoreV1().Pods(kthenaNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
			if err != nil {
				continue
			}
			if strings.Contains(string(logs), "ValidatingWebhookConfiguration "+routerValidatingWebhookName+" not found, will retry") {
				return true
			}
		}
		return false
	}, 3*time.Minute, 2*time.Second, "kthena-router did not restart and wait for the missing webhook configuration")

	t.Log("Recreating kthena-router ValidatingWebhookConfiguration with empty caBundle, as Helm does")
	webhook := originalWebhook.DeepCopy()
	webhook.ResourceVersion = ""
	webhook.UID = ""
	webhook.CreationTimestamp = metav1.Time{}
	webhook.DeletionTimestamp = nil
	webhook.DeletionGracePeriodSeconds = nil
	webhook.Generation = 0
	webhook.ManagedFields = nil
	for i := range webhook.Webhooks {
		webhook.Webhooks[i].ClientConfig.CABundle = nil
	}
	_, err = kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(ctx, webhook, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to recreate router ValidatingWebhookConfiguration without caBundle")

	require.Eventually(t, func() bool {
		current, err := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
			ctx, routerValidatingWebhookName, metav1.GetOptions{})
		if err != nil || len(current.Webhooks) == 0 {
			return false
		}
		for _, wh := range current.Webhooks {
			if !bytes.Equal(wh.ClientConfig.CABundle, expectedCA) {
				return false
			}
		}
		return true
	}, 2*time.Minute, time.Second, "kthena-router did not backfill caBundle into its recreated webhook configuration")

	require.NoError(t, utils.WaitForDeploymentReadyE(ctx, kubeClient, kthenaNamespace, routerDeploymentName, 2*time.Minute),
		"kthena-router did not become ready after caBundle backfill")
	require.NoError(t, utils.WaitForRouterValidatingWebhookE(ctx, testCtx.KthenaClient, testNamespace,
		routercontext.ModelServer1_5bName, "probe-model"),
		"ModelRoute admission should succeed after router caBundle backfill")
}

func restoreRouterValidatingWebhookConfiguration(ctx context.Context, t *testing.T, original *admissionregistrationv1.ValidatingWebhookConfiguration) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := testCtx.KubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
			ctx, original.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			obj := original.DeepCopy()
			obj.ResourceVersion = ""
			obj.UID = ""
			obj.CreationTimestamp = metav1.Time{}
			obj.DeletionTimestamp = nil
			obj.DeletionGracePeriodSeconds = nil
			obj.Generation = 0
			obj.ManagedFields = nil
			_, err = testCtx.KubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(ctx, obj, metav1.CreateOptions{})
			return err
		}
		if err != nil {
			return err
		}
		current.Webhooks = original.Webhooks
		current.Labels = original.Labels
		current.Annotations = original.Annotations
		_, err = testCtx.KubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		t.Errorf("failed to restore router ValidatingWebhookConfiguration %s: %v", original.Name, err)
	}
}
