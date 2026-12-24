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

package cert

import (
	"bytes"
	"context"
	"fmt"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	// TLSCertKey is the key for the TLS certificate in the secret
	TLSCertKey = "tls.crt"
	// TLSKeyKey is the key for the TLS private key in the secret
	TLSKeyKey = "tls.key"
	// CAKey is the key for the CA certificate in the secret
	CAKey = "ca.crt"
)

// Retry settings for CA bundle backfill. These are variables so tests can shorten them.
var (
	webhookCABundleRetryInterval = time.Second
	webhookCABundleRetryTimeout  = 5 * time.Minute
)

// EnsureCertificate ensures that a certificate exists for the webhook server.
// If the secret doesn't exist, it generates a new certificate and creates the secret.
// If the secret already exists, it returns without error (reusing existing certificate).
// Returns the CA bundle bytes that can be used to update webhook configurations.
func EnsureCertificate(ctx context.Context, kubeClient kubernetes.Interface, namespace, secretName string, dnsNames []string) ([]byte, error) {
	if len(dnsNames) == 0 {
		return nil, fmt.Errorf("dnsNames cannot be empty")
	}

	klog.Infof("Ensuring certificate exists in secret %s/%s", namespace, secretName)

	// Try to get the existing secret
	secret, err := kubeClient.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err == nil {
		// Secret exists, use it and return the CA bundle
		klog.Infof("Found existing secret %s/%s, using existing certificate", namespace, secretName)
		caBundle, ok := secret.Data[CAKey]
		if !ok {
			return nil, fmt.Errorf("secret %s/%s does not contain %s", namespace, secretName, CAKey)
		}
		return caBundle, nil
	}

	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get secret %s/%s: %w", namespace, secretName, err)
	}

	// Secret doesn't exist, generate new certificate
	klog.Infof("Secret %s/%s not found, generating new certificate", namespace, secretName)
	certBundle, err := GenerateSelfSignedCertificate(dnsNames)
	if err != nil {
		return nil, fmt.Errorf("failed to generate certificate: %w", err)
	}

	// Create the secret
	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			TLSCertKey: certBundle.CertPEM,
			TLSKeyKey:  certBundle.KeyPEM,
			CAKey:      certBundle.CAPEM,
		},
	}

	_, err = kubeClient.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Another pod created the secret concurrently, fetch it to get the CA bundle
			klog.Infof("Secret %s/%s was created by another pod, fetching CA bundle", namespace, secretName)
			secret, err = kubeClient.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
			if err != nil {
				return nil, fmt.Errorf("failed to get secret after concurrent creation: %w", err)
			}
			caBundle, ok := secret.Data[CAKey]
			if !ok {
				return nil, fmt.Errorf("secret %s/%s does not contain %s", namespace, secretName, CAKey)
			}
			return caBundle, nil
		}
		return nil, fmt.Errorf("failed to create secret %s/%s: %w", namespace, secretName, err)
	}

	klog.Infof("Successfully created secret %s/%s with generated certificate", namespace, secretName)
	return certBundle.CAPEM, nil
}

func updateWebhookCABundle[T any](ctx context.Context, kind, name string,
	get func(context.Context) (T, error), apply func(T) bool, update func(context.Context, T) error) error {
	err := wait.PollUntilContextTimeout(ctx, webhookCABundleRetryInterval, webhookCABundleRetryTimeout, true,
		func(ctx context.Context) (bool, error) {
			obj, err := get(ctx)
			if err != nil {
				if apierrors.IsNotFound(err) {
					klog.Infof("%s %s not found, will retry: %v", kind, name, err)
					return false, nil
				}
				return false, fmt.Errorf("failed to get %s %s: %w", kind, name, err)
			}
			if !apply(obj) {
				klog.Infof("%s %s already has CA bundle, skipping update", kind, name)
				return true, nil
			}
			if err := update(ctx, obj); err != nil {
				if apierrors.IsConflict(err) {
					klog.Infof("Conflict updating %s %s, will retry: %v", kind, name, err)
					return false, nil
				}
				return false, fmt.Errorf("failed to update %s %s: %w", kind, name, err)
			}
			klog.Infof("Successfully updated %s %s with CA bundle", kind, name)
			return true, nil
		})
	if err != nil {
		return fmt.Errorf("failed to update %s %s CA bundle: %w", kind, name, err)
	}
	return nil
}

// UpdateValidatingWebhookCABundle waits for the ValidatingWebhookConfiguration to exist and
// updates it with the provided CA bundle. Helm may create the Deployment before the webhook
// configuration, so NotFound and Conflict errors are retried until the timeout elapses.
func UpdateValidatingWebhookCABundle(ctx context.Context, kubeClient kubernetes.Interface, webhookName string, caBundle []byte) error {
	return updateWebhookCABundle(ctx, "ValidatingWebhookConfiguration", webhookName,
		func(ctx context.Context) (*admissionregistrationv1.ValidatingWebhookConfiguration, error) {
			return kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, webhookName, metav1.GetOptions{})
		},
		func(webhook *admissionregistrationv1.ValidatingWebhookConfiguration) bool {
			updated := false
			for i := range webhook.Webhooks {
				if !bytes.Equal(webhook.Webhooks[i].ClientConfig.CABundle, caBundle) {
					webhook.Webhooks[i].ClientConfig.CABundle = caBundle
					updated = true
				}
			}
			return updated
		},
		func(ctx context.Context, webhook *admissionregistrationv1.ValidatingWebhookConfiguration) error {
			_, err := kubeClient.AdmissionregistrationV1().ValidatingWebhookConfigurations().Update(ctx, webhook, metav1.UpdateOptions{})
			return err
		})
}

// UpdateMutatingWebhookCABundle waits for the MutatingWebhookConfiguration to exist and
// updates it with the provided CA bundle. Helm may create the Deployment before the webhook
// configuration, so NotFound and Conflict errors are retried until the timeout elapses.
func UpdateMutatingWebhookCABundle(ctx context.Context, kubeClient kubernetes.Interface, webhookName string, caBundle []byte) error {
	return updateWebhookCABundle(ctx, "MutatingWebhookConfiguration", webhookName,
		func(ctx context.Context) (*admissionregistrationv1.MutatingWebhookConfiguration, error) {
			return kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, webhookName, metav1.GetOptions{})
		},
		func(webhook *admissionregistrationv1.MutatingWebhookConfiguration) bool {
			updated := false
			for i := range webhook.Webhooks {
				if !bytes.Equal(webhook.Webhooks[i].ClientConfig.CABundle, caBundle) {
					webhook.Webhooks[i].ClientConfig.CABundle = caBundle
					updated = true
				}
			}
			return updated
		},
		func(ctx context.Context, webhook *admissionregistrationv1.MutatingWebhookConfiguration) error {
			_, err := kubeClient.AdmissionregistrationV1().MutatingWebhookConfigurations().Update(ctx, webhook, metav1.UpdateOptions{})
			return err
		})
}

// LoadCertBundleFromSecret tries to read key cert bundle from a Kubernetes Secret.
func LoadCertBundleFromSecret(ctx context.Context, kubeClient kubernetes.Interface, namespace, secretName string) (*CertBundle, error) {
	s, err := kubeClient.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if s.Data == nil {
		return nil, nil
	}

	var bundle CertBundle
	if b, ok := s.Data[TLSCertKey]; ok && len(b) > 0 {
		bundle.CertPEM = b
	}
	if b, ok := s.Data[TLSKeyKey]; ok && len(b) > 0 {
		bundle.KeyPEM = b
	}
	if b, ok := s.Data[CAKey]; ok && len(b) > 0 {
		bundle.CAPEM = b
	}
	return &bundle, nil
}
