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

package controller

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"

	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

// NewExternalModelProviderSecretInformerFactory creates a dedicated informer
// factory that only caches Secrets explicitly enabled for external providers.
// No other informer should be created from this factory because its selector is
// specific to credential Secrets. The selector limits normal cache contents; it
// is not an authorization boundary because Kubernetes RBAC is not label-aware.
// An empty namespace watches Secrets in all namespaces.
func NewExternalModelProviderSecretInformerFactory(kubeClient kubernetes.Interface, namespace string) informers.SharedInformerFactory {
	selector := labels.Set{
		networkingv1alpha1.ExternalModelProviderSecretLabelKey: networkingv1alpha1.ExternalModelProviderSecretLabelValue,
	}.AsSelector().String()

	return informers.NewSharedInformerFactoryWithOptions(
		kubeClient,
		0,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.LabelSelector = selector
		}),
	)
}
