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

package controller_manager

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
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/volcano-sh/kthena/test/e2e/utils"
)

const (
	controllerValidatingWebhookName = "kthena-controller-manager-validating-webhook"
	controllerMutatingWebhookName   = "kthena-controller-manager-mutating-webhook"
	controllerWebhookCertSecretName = "kthena-controller-manager-webhook-certs"
	controllerManagerDeploymentName = "kthena-controller-manager"
	controllerManagerPodSelector    = "app.kubernetes.io/component=kthena-controller-manager"
)

// TestControllerManagerCABundleBackfillAfterWebhookCreation reproduces the Helm install
// ordering where the controller-manager Deployment starts before the webhook configurations
// are created. It deletes the webhook configurations, restarts the controller-manager pod
// while they are absent, then recreates them without a caBundle. The controller-manager must
// backfill the caBundle from the certificate Secret and accept admissions without a pod restart.
func TestControllerManagerCABundleBackfillAfterWebhookCreation(t *testing.T) {
	ctx, kthenaClient, kubeClient := setupControllerManagerE2ETest(t)

	secret, err := kubeClient.CoreV1().Secrets(kthenaNamespace).Get(ctx, controllerWebhookCertSecretName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get webhook certificate secret")
	expectedCA := secret.Data["ca.crt"]
	require.NotEmpty(t, expectedCA, "webhook certificate secret must contain ca.crt")

	originalValidating, err := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
		ctx, controllerValidatingWebhookName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get original ValidatingWebhookConfiguration")
	originalMutating, err := kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(
		ctx, controllerMutatingWebhookName, metav1.GetOptions{})
	require.NoError(t, err, "Failed to get original MutatingWebhookConfiguration")

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		restoreValidatingWebhookConfiguration(cleanupCtx, t, kubeClient, originalValidating)
		restoreMutatingWebhookConfiguration(cleanupCtx, t, kubeClient, originalMutating)
		if err := utils.WaitForDeploymentReadyE(cleanupCtx, kubeClient, kthenaNamespace, controllerManagerDeploymentName, 2*time.Minute); err != nil {
			t.Errorf("controller-manager deployment did not become ready during cleanup: %v", err)
		}
		if err := waitForWebhookReadyE(cleanupCtx, kthenaClient, testNamespace); err != nil {
			t.Errorf("controller-manager webhook did not become ready during cleanup: %v", err)
		}
	})

	t.Log("Deleting controller-manager webhook configurations to simulate they do not exist yet")
	require.NoError(t, kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Delete(
		ctx, controllerValidatingWebhookName, metav1.DeleteOptions{}))
	require.NoError(t, kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(
		ctx, controllerMutatingWebhookName, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		_, errV := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, controllerValidatingWebhookName, metav1.GetOptions{})
		_, errM := kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, controllerMutatingWebhookName, metav1.GetOptions{})
		return apierrors.IsNotFound(errV) && apierrors.IsNotFound(errM)
	}, time.Minute, time.Second, "webhook configurations were not deleted")

	t.Log("Restarting controller-manager while webhook configurations are absent")
	pods, err := kubeClient.CoreV1().Pods(kthenaNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: controllerManagerPodSelector,
	})
	require.NoError(t, err, "Failed to list controller-manager pods")
	require.NotEmpty(t, pods.Items, "No controller-manager pods found")
	oldPods := make(map[string]struct{}, len(pods.Items))
	for _, pod := range pods.Items {
		oldPods[pod.Name] = struct{}{}
		require.NoError(t, kubeClient.CoreV1().Pods(kthenaNamespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}),
			"Failed to delete controller-manager pod %s", pod.Name)
	}
	// Wait until a restarted pod is running and has actually attempted the backfill while
	// the webhook configurations are still absent, so recreating them exercises the retry
	// path. Re-list pods on every poll in case the container is restarted by its liveness probe.
	require.Eventually(t, func() bool {
		pods, err := kubeClient.CoreV1().Pods(kthenaNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: controllerManagerPodSelector,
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
			if strings.Contains(string(logs), "ValidatingWebhookConfiguration "+controllerValidatingWebhookName+" not found, will retry") {
				return true
			}
		}
		return false
	}, 3*time.Minute, 2*time.Second, "controller-manager did not restart and wait for the missing webhook configurations")

	t.Log("Recreating webhook configurations with empty caBundle, as Helm does")
	validating := originalValidating.DeepCopy()
	resetWebhookObjectMeta(&validating.ObjectMeta)
	for i := range validating.Webhooks {
		validating.Webhooks[i].ClientConfig.CABundle = nil
	}
	_, err = kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(ctx, validating, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to recreate ValidatingWebhookConfiguration without caBundle")

	mutating := originalMutating.DeepCopy()
	resetWebhookObjectMeta(&mutating.ObjectMeta)
	for i := range mutating.Webhooks {
		mutating.Webhooks[i].ClientConfig.CABundle = nil
	}
	_, err = kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(ctx, mutating, metav1.CreateOptions{})
	require.NoError(t, err, "Failed to recreate MutatingWebhookConfiguration without caBundle")

	require.Eventually(t, func() bool {
		vwc, err := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, controllerValidatingWebhookName, metav1.GetOptions{})
		if err != nil || len(vwc.Webhooks) == 0 {
			return false
		}
		for _, webhook := range vwc.Webhooks {
			if !bytes.Equal(webhook.ClientConfig.CABundle, expectedCA) {
				return false
			}
		}
		mwc, err := kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, controllerMutatingWebhookName, metav1.GetOptions{})
		if err != nil || len(mwc.Webhooks) == 0 {
			return false
		}
		for _, webhook := range mwc.Webhooks {
			if !bytes.Equal(webhook.ClientConfig.CABundle, expectedCA) {
				return false
			}
		}
		return true
	}, 2*time.Minute, time.Second, "controller-manager did not backfill caBundle into recreated webhook configurations")

	require.NoError(t, utils.WaitForDeploymentReadyE(ctx, kubeClient, kthenaNamespace, controllerManagerDeploymentName, 2*time.Minute),
		"controller-manager did not become ready after caBundle backfill")

	probe := createModelServingWithMaxUnavailable("webhook-ca-backfill-"+utils.RandomString(5), 0, 3)
	_, err = kthenaClient.WorkloadV1alpha1().ModelServings(testNamespace).Create(ctx, probe, metav1.CreateOptions{DryRun: []string{"All"}})
	require.NoError(t, err, "ModelServing admission should succeed after caBundle backfill")
}

func resetWebhookObjectMeta(meta *metav1.ObjectMeta) {
	meta.ResourceVersion = ""
	meta.UID = ""
	meta.CreationTimestamp = metav1.Time{}
	meta.DeletionTimestamp = nil
	meta.DeletionGracePeriodSeconds = nil
	meta.Generation = 0
	meta.ManagedFields = nil
}

func restoreValidatingWebhookConfiguration(ctx context.Context, t *testing.T, kubeClient kubernetes.Interface, original *admissionregistrationv1.ValidatingWebhookConfiguration) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, original.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			obj := original.DeepCopy()
			resetWebhookObjectMeta(&obj.ObjectMeta)
			_, err = kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(ctx, obj, metav1.CreateOptions{})
			return err
		}
		if err != nil {
			return err
		}
		current.Webhooks = original.Webhooks
		current.Labels = original.Labels
		current.Annotations = original.Annotations
		_, err = kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		t.Errorf("failed to restore ValidatingWebhookConfiguration %s: %v", original.Name, err)
	}
}

func restoreMutatingWebhookConfiguration(ctx context.Context, t *testing.T, kubeClient kubernetes.Interface, original *admissionregistrationv1.MutatingWebhookConfiguration) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, original.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			obj := original.DeepCopy()
			resetWebhookObjectMeta(&obj.ObjectMeta)
			_, err = kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(ctx, obj, metav1.CreateOptions{})
			return err
		}
		if err != nil {
			return err
		}
		current.Webhooks = original.Webhooks
		current.Labels = original.Labels
		current.Annotations = original.Annotations
		_, err = kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		t.Errorf("failed to restore MutatingWebhookConfiguration %s: %v", original.Name, err)
	}
}
