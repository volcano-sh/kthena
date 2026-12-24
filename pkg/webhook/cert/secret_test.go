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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestEnsureCertificateCreatesSecret(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()

	caBundle, err := EnsureCertificate(ctx, client, "default", "webhook-certs", []string{"webhook.default.svc"})
	assert.NoError(t, err)
	assert.NotEmpty(t, caBundle)
}

func TestEnsureCertificateReusesExistingSecret(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()

	existingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "webhook-certs",
			Namespace: "default",
		},
		Data: map[string][]byte{
			CAKey: []byte("existing-ca"),
		},
	}
	_, err := client.CoreV1().Secrets("default").Create(ctx, existingSecret, metav1.CreateOptions{})
	assert.NoError(t, err)

	caBundle, err := EnsureCertificate(ctx, client, "default", "webhook-certs", []string{"webhook.default.svc"})
	assert.NoError(t, err)
	assert.Equal(t, []byte("existing-ca"), caBundle)
}

func TestEnsureCertificateRequiresDNSNames(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()

	_, err := EnsureCertificate(ctx, client, "default", "webhook-certs", []string{})
	assert.Error(t, err)
}

func TestLoadCertBundleFromSecret(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "webhook-certs",
			Namespace: "default",
		},
		Data: map[string][]byte{
			TLSCertKey: []byte("cert-data"),
			TLSKeyKey:  []byte("key-data"),
			CAKey:      []byte("ca-data"),
		},
	}
	_, err := client.CoreV1().Secrets("default").Create(ctx, secret, metav1.CreateOptions{})
	assert.NoError(t, err)

	bundle, err := LoadCertBundleFromSecret(ctx, client, "default", "webhook-certs")
	assert.NoError(t, err)
	assert.NotNil(t, bundle)
	assert.Equal(t, []byte("cert-data"), bundle.CertPEM)
	assert.Equal(t, []byte("key-data"), bundle.KeyPEM)
	assert.Equal(t, []byte("ca-data"), bundle.CAPEM)
}

func TestLoadCertBundleFromSecretReturnsNilForMissingSecret(t *testing.T) {
	client := fake.NewSimpleClientset()
	ctx := context.Background()

	bundle, err := LoadCertBundleFromSecret(ctx, client, "default", "missing")
	assert.NoError(t, err)
	assert.Nil(t, bundle)
}

func TestUpdateValidatingWebhookCABundleReconcile(t *testing.T) {
	tests := []struct {
		name       string
		existingCA []byte
		desiredCA  []byte
		expectCA   []byte
	}{
		{
			name:       "empty caBundle gets filled",
			existingCA: []byte{},
			desiredCA:  []byte("new-ca-cert"),
			expectCA:   []byte("new-ca-cert"),
		},
		{
			name:       "matching caBundle stays unchanged",
			existingCA: []byte("same-ca-cert"),
			desiredCA:  []byte("same-ca-cert"),
			expectCA:   []byte("same-ca-cert"),
		},
		{
			name:       "stale non-empty caBundle gets overwritten",
			existingCA: []byte("old-ca-cert"),
			desiredCA:  []byte("new-ca-cert"),
			expectCA:   []byte("new-ca-cert"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webhookConfig := &admissionregistrationv1.ValidatingWebhookConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-validating-webhook",
				},
				Webhooks: []admissionregistrationv1.ValidatingWebhook{
					{
						ClientConfig: admissionregistrationv1.WebhookClientConfig{
							CABundle: tt.existingCA,
						},
					},
				},
			}

			client := fake.NewSimpleClientset(webhookConfig)

			err := UpdateValidatingWebhookCABundle(
				context.Background(),
				client,
				"test-validating-webhook",
				tt.desiredCA,
			)
			assert.NoError(t, err)

			result, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
				context.Background(),
				"test-validating-webhook",
				metav1.GetOptions{},
			)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectCA, result.Webhooks[0].ClientConfig.CABundle)
		})
	}
}

func TestUpdateMutatingWebhookCABundleReconcile(t *testing.T) {
	tests := []struct {
		name       string
		existingCA []byte
		desiredCA  []byte
		expectCA   []byte
	}{
		{
			name:       "empty caBundle gets filled",
			existingCA: []byte{},
			desiredCA:  []byte("new-ca-cert"),
			expectCA:   []byte("new-ca-cert"),
		},
		{
			name:       "matching caBundle stays unchanged",
			existingCA: []byte("same-ca-cert"),
			desiredCA:  []byte("same-ca-cert"),
			expectCA:   []byte("same-ca-cert"),
		},
		{
			name:       "stale non-empty caBundle gets overwritten",
			existingCA: []byte("old-ca-cert"),
			desiredCA:  []byte("new-ca-cert"),
			expectCA:   []byte("new-ca-cert"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webhookConfig := &admissionregistrationv1.MutatingWebhookConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-mutating-webhook",
				},
				Webhooks: []admissionregistrationv1.MutatingWebhook{
					{
						ClientConfig: admissionregistrationv1.WebhookClientConfig{
							CABundle: tt.existingCA,
						},
					},
				},
			}

			client := fake.NewSimpleClientset(webhookConfig)

			err := UpdateMutatingWebhookCABundle(
				context.Background(),
				client,
				"test-mutating-webhook",
				tt.desiredCA,
			)
			assert.NoError(t, err)

			result, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(
				context.Background(),
				"test-mutating-webhook",
				metav1.GetOptions{},
			)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectCA, result.Webhooks[0].ClientConfig.CABundle)
		})
	}
}

func TestUpdateWebhookCABundleUpdatesAllWebhooks(t *testing.T) {
	withShortRetry(t)

	desiredCA := []byte("new-ca-cert")

	tests := []struct {
		name      string
		kind      string
		update    func(context.Context, *fake.Clientset) error
		getResult func(*fake.Clientset) ([][]byte, error)
	}{
		{
			name: "validating webhook",
			kind: "validatingwebhookconfigurations",
			update: func(ctx context.Context, client *fake.Clientset) error {
				return UpdateValidatingWebhookCABundle(ctx, client, "test-validating-webhook", desiredCA)
			},
			getResult: func(client *fake.Clientset) ([][]byte, error) {
				result, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
					context.Background(), "test-validating-webhook", metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				bundles := make([][]byte, 0, len(result.Webhooks))
				for _, webhook := range result.Webhooks {
					bundles = append(bundles, webhook.ClientConfig.CABundle)
				}
				return bundles, nil
			},
		},
		{
			name: "mutating webhook",
			kind: "mutatingwebhookconfigurations",
			update: func(ctx context.Context, client *fake.Clientset) error {
				return UpdateMutatingWebhookCABundle(ctx, client, "test-mutating-webhook", desiredCA)
			},
			getResult: func(client *fake.Clientset) ([][]byte, error) {
				result, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(
					context.Background(), "test-mutating-webhook", metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				bundles := make([][]byte, 0, len(result.Webhooks))
				for _, webhook := range result.Webhooks {
					bundles = append(bundles, webhook.ClientConfig.CABundle)
				}
				return bundles, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var client *fake.Clientset
			if tt.kind == "validatingwebhookconfigurations" {
				client = fake.NewSimpleClientset(&admissionregistrationv1.ValidatingWebhookConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: "test-validating-webhook"},
					Webhooks: []admissionregistrationv1.ValidatingWebhook{
						{ClientConfig: admissionregistrationv1.WebhookClientConfig{CABundle: desiredCA}},
						{ClientConfig: admissionregistrationv1.WebhookClientConfig{}},
						{ClientConfig: admissionregistrationv1.WebhookClientConfig{CABundle: []byte("stale-ca")}},
					},
				})
			} else {
				client = fake.NewSimpleClientset(&admissionregistrationv1.MutatingWebhookConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: "test-mutating-webhook"},
					Webhooks: []admissionregistrationv1.MutatingWebhook{
						{ClientConfig: admissionregistrationv1.WebhookClientConfig{CABundle: desiredCA}},
						{ClientConfig: admissionregistrationv1.WebhookClientConfig{}},
						{ClientConfig: admissionregistrationv1.WebhookClientConfig{CABundle: []byte("stale-ca")}},
					},
				})
			}

			err := tt.update(context.Background(), client)
			assert.NoError(t, err)

			bundles, err := tt.getResult(client)
			assert.NoError(t, err)
			assert.Len(t, bundles, 3)
			for i, bundle := range bundles {
				assert.Equal(t, desiredCA, bundle, "webhook %d caBundle mismatch", i)
			}
		})
	}
}

func TestUpdateValidatingWebhookCABundleNotFound(t *testing.T) {
	withShortRetry(t)
	client := fake.NewSimpleClientset()
	getCalls := 0
	client.PrependReactor("get", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls++
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := UpdateValidatingWebhookCABundle(
		ctx,
		client,
		"nonexistent-webhook",
		[]byte("ca-cert"),
	)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Greater(t, getCalls, 1, "expected the missing webhook configuration lookup to be retried")
}

func TestUpdateMutatingWebhookCABundleNotFound(t *testing.T) {
	withShortRetry(t)
	client := fake.NewSimpleClientset()
	getCalls := 0
	client.PrependReactor("get", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls++
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := UpdateMutatingWebhookCABundle(
		ctx,
		client,
		"nonexistent-webhook",
		[]byte("ca-cert"),
	)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Greater(t, getCalls, 1, "expected the missing webhook configuration lookup to be retried")
}

func withShortRetry(t *testing.T) {
	t.Helper()
	oldInterval, oldTimeout := webhookCABundleRetryInterval, webhookCABundleRetryTimeout
	webhookCABundleRetryInterval = 5 * time.Millisecond
	webhookCABundleRetryTimeout = time.Second
	t.Cleanup(func() {
		webhookCABundleRetryInterval = oldInterval
		webhookCABundleRetryTimeout = oldTimeout
	})
}

func TestUpdateWebhookCABundleRetriesUntilWebhookExists(t *testing.T) {
	withShortRetry(t)

	desiredCA := []byte("new-ca-cert")

	// First Get fails with NotFound and the retry succeeds. Without the retry loop in
	// Update*WebhookCABundle, the error would be swallowed/skipped and caBundle would
	// remain empty, so these assertions would fail.
	tests := []struct {
		name      string
		kind      string
		webhook   string
		update    func(context.Context, *fake.Clientset) error
		getResult func(*fake.Clientset) ([]byte, error)
	}{
		{
			name:    "validating webhook created after startup",
			kind:    "validatingwebhookconfigurations",
			webhook: "test-validating-webhook",
			update: func(ctx context.Context, client *fake.Clientset) error {
				return UpdateValidatingWebhookCABundle(ctx, client, "test-validating-webhook", desiredCA)
			},
			getResult: func(client *fake.Clientset) ([]byte, error) {
				result, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
					context.Background(), "test-validating-webhook", metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return result.Webhooks[0].ClientConfig.CABundle, nil
			},
		},
		{
			name:    "mutating webhook created after startup",
			kind:    "mutatingwebhookconfigurations",
			webhook: "test-mutating-webhook",
			update: func(ctx context.Context, client *fake.Clientset) error {
				return UpdateMutatingWebhookCABundle(ctx, client, "test-mutating-webhook", desiredCA)
			},
			getResult: func(client *fake.Clientset) ([]byte, error) {
				result, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(
					context.Background(), "test-mutating-webhook", metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return result.Webhooks[0].ClientConfig.CABundle, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var config runtime.Object
			var newConfig func() runtime.Object
			if tt.kind == "validatingwebhookconfigurations" {
				newConfig = func() runtime.Object {
					return &admissionregistrationv1.ValidatingWebhookConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: tt.webhook},
						Webhooks:   []admissionregistrationv1.ValidatingWebhook{{}},
					}
				}
			} else {
				newConfig = func() runtime.Object {
					return &admissionregistrationv1.MutatingWebhookConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: tt.webhook},
						Webhooks:   []admissionregistrationv1.MutatingWebhook{{}},
					}
				}
			}
			config = newConfig()
			client := fake.NewSimpleClientset(config)

			getCalls := 0
			client.PrependReactor("get", tt.kind, func(action k8stesting.Action) (bool, runtime.Object, error) {
				getCalls++
				if getCalls == 1 {
					return true, nil, apierrors.NewNotFound(
						schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: tt.kind}, tt.webhook)
				}
				return false, nil, nil
			})
			updateCalls := 0
			client.PrependReactor("update", tt.kind, func(action k8stesting.Action) (bool, runtime.Object, error) {
				updateCalls++
				return false, nil, nil
			})

			err := tt.update(context.Background(), client)
			assert.NoError(t, err)
			assert.Equal(t, 2, getCalls, "expected one failed Get followed by one successful retry")
			assert.Equal(t, 1, updateCalls, "expected caBundle to be written once the retry succeeds")

			caBundle, err := tt.getResult(client)
			assert.NoError(t, err)
			assert.Equal(t, desiredCA, caBundle)
		})
	}
}

func TestUpdateValidatingWebhookCABundleConflictSucceedsWhenAnotherReplicaWroteCA(t *testing.T) {
	withShortRetry(t)

	desiredCA := []byte("new-ca-cert")
	webhookConfig := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-validating-webhook"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{{}},
	}
	client := fake.NewSimpleClientset(webhookConfig)

	// Get 1 reads the empty caBundle before the conflict. The retry Get 2 sees the CA
	// bundle written by the winning replica.
	getCalls := 0
	client.PrependReactor("get", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls++
		if getCalls < 2 {
			return false, nil, nil
		}
		updated := webhookConfig.DeepCopy()
		updated.Webhooks[0].ClientConfig.CABundle = desiredCA
		return true, updated, nil
	})
	updateCalls := 0
	client.PrependReactor("update", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateCalls++
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations"},
			"test-validating-webhook", nil)
	})

	err := UpdateValidatingWebhookCABundle(context.Background(), client, "test-validating-webhook", desiredCA)
	assert.NoError(t, err)
	assert.Equal(t, 1, updateCalls, "should not update again after conflict when caBundle already matches")
}

func TestUpdateValidatingWebhookCABundleRetriesConflictAndUpdates(t *testing.T) {
	withShortRetry(t)

	desiredCA := []byte("new-ca-cert")
	webhookConfig := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-validating-webhook"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{{}},
	}
	client := fake.NewSimpleClientset(webhookConfig)

	updateCalls := 0
	client.PrependReactor("update", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateCalls++
		if updateCalls == 1 {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations"},
				"test-validating-webhook", nil)
		}
		return false, nil, nil
	})

	err := UpdateValidatingWebhookCABundle(context.Background(), client, "test-validating-webhook", desiredCA)
	assert.NoError(t, err)
	assert.Equal(t, 2, updateCalls, "expected the conflict to be retried with a fresh object")

	result, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(
		context.Background(), "test-validating-webhook", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, desiredCA, result.Webhooks[0].ClientConfig.CABundle)
}

func TestUpdateMutatingWebhookCABundleConflictSucceedsWhenAnotherReplicaWroteCA(t *testing.T) {
	withShortRetry(t)

	desiredCA := []byte("new-ca-cert")
	webhookConfig := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mutating-webhook"},
		Webhooks:   []admissionregistrationv1.MutatingWebhook{{}},
	}
	client := fake.NewSimpleClientset(webhookConfig)

	// Get 1 reads the empty caBundle before the conflict. The retry Get 2 sees the CA
	// bundle written by the winning replica.
	getCalls := 0
	client.PrependReactor("get", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls++
		if getCalls < 2 {
			return false, nil, nil
		}
		updated := webhookConfig.DeepCopy()
		updated.Webhooks[0].ClientConfig.CABundle = desiredCA
		return true, updated, nil
	})
	updateCalls := 0
	client.PrependReactor("update", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateCalls++
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "mutatingwebhookconfigurations"},
			"test-mutating-webhook", nil)
	})

	err := UpdateMutatingWebhookCABundle(context.Background(), client, "test-mutating-webhook", desiredCA)
	assert.NoError(t, err)
	assert.Equal(t, 1, updateCalls, "should not update again after conflict when caBundle already matches")
}

func TestUpdateMutatingWebhookCABundleRetriesConflictAndUpdates(t *testing.T) {
	withShortRetry(t)

	desiredCA := []byte("new-ca-cert")
	webhookConfig := &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mutating-webhook"},
		Webhooks:   []admissionregistrationv1.MutatingWebhook{{}},
	}
	client := fake.NewSimpleClientset(webhookConfig)

	updateCalls := 0
	client.PrependReactor("update", "mutatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateCalls++
		if updateCalls == 1 {
			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "mutatingwebhookconfigurations"},
				"test-mutating-webhook", nil)
		}
		return false, nil, nil
	})

	err := UpdateMutatingWebhookCABundle(context.Background(), client, "test-mutating-webhook", desiredCA)
	assert.NoError(t, err)
	assert.Equal(t, 2, updateCalls, "expected the conflict to be retried with a fresh object")

	result, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(
		context.Background(), "test-mutating-webhook", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, desiredCA, result.Webhooks[0].ClientConfig.CABundle)
}

func TestUpdateValidatingWebhookCABundleNonConflictUpdateError(t *testing.T) {
	withShortRetry(t)

	desiredCA := []byte("new-ca-cert")
	webhookConfig := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "test-validating-webhook"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{{}},
	}
	client := fake.NewSimpleClientset(webhookConfig)

	updateCalls := 0
	client.PrependReactor("update", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateCalls++
		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations"},
			"test-validating-webhook", nil)
	})

	err := UpdateValidatingWebhookCABundle(context.Background(), client, "test-validating-webhook", desiredCA)
	assert.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "expected Forbidden error, got %v", err)
	assert.Equal(t, 1, updateCalls)
}

func TestUpdateValidatingWebhookCABundleFailsFastOnNonRetryableError(t *testing.T) {
	withShortRetry(t)

	client := fake.NewSimpleClientset()
	getCalls := 0
	client.PrependReactor("get", "validatingwebhookconfigurations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls++
		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations"},
			"test-validating-webhook", nil)
	})

	err := UpdateValidatingWebhookCABundle(context.Background(), client, "test-validating-webhook", []byte("ca"))
	assert.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "expected Forbidden error, got %v", err)
	assert.Equal(t, 1, getCalls)
}

func TestUpdateValidatingWebhookCABundleStopsOnContextCancel(t *testing.T) {
	withShortRetry(t)
	webhookCABundleRetryTimeout = time.Minute

	client := fake.NewSimpleClientset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := UpdateValidatingWebhookCABundle(ctx, client, "test-validating-webhook", []byte("ca"))
	assert.Error(t, err)
}
