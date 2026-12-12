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
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	kthenainformers "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

var scopeLabels = map[string]string{"router": "team-a"}

func scopeMeta(namespace, name string, objLabels map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: objLabels}
}

func namespacedNames(objs []metav1.Object) []string {
	names := make([]string, 0, len(objs))
	for _, obj := range objs {
		names = append(names, obj.GetNamespace()+"/"+obj.GetName())
	}
	sort.Strings(names)
	return names
}

func TestWatchScopeKthenaInformers(t *testing.T) {
	selector := labels.SelectorFromSet(scopeLabels).String()
	tests := []struct {
		name  string
		scope WatchScope
		want  []string
	}{
		{
			name:  "cluster wide",
			scope: WatchScope{},
			want:  []string{"a/labeled", "a/unlabeled", "b/labeled"},
		},
		{
			name:  "namespace only",
			scope: WatchScope{Namespace: "a"},
			want:  []string{"a/labeled", "a/unlabeled"},
		},
		{
			name:  "label selector only",
			scope: WatchScope{LabelSelector: selector},
			want:  []string{"a/labeled", "b/labeled"},
		},
		{
			name:  "namespace and label selector",
			scope: WatchScope{Namespace: "a", LabelSelector: selector},
			want:  []string{"a/labeled"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objs []runtime.Object
			for _, meta := range []metav1.ObjectMeta{
				scopeMeta("a", "labeled", scopeLabels),
				scopeMeta("a", "unlabeled", nil),
				scopeMeta("b", "labeled", scopeLabels),
			} {
				objs = append(objs,
					&aiv1alpha1.ModelRoute{ObjectMeta: meta},
					&aiv1alpha1.ModelServer{ObjectMeta: meta},
					&aiv1alpha1.ExternalModelProvider{ObjectMeta: meta},
				)
			}
			client := kthenafake.NewSimpleClientset(objs...)
			factory := kthenainformers.NewSharedInformerFactoryWithOptions(client, 0, tc.scope.KthenaInformerOptions()...)
			networking := factory.Networking().V1alpha1()
			modelRoutes := networking.ModelRoutes()
			modelServers := networking.ModelServers()
			providers := networking.ExternalModelProviders()
			// Informers must be requested before the factory starts them.
			synced := []cache.InformerSynced{
				modelRoutes.Informer().HasSynced, modelServers.Informer().HasSynced, providers.Informer().HasSynced,
			}

			stop := make(chan struct{})
			defer close(stop)
			factory.Start(stop)
			require.True(t, waitForCacheSync(t, 5*time.Second, synced...))

			routeList, err := modelRoutes.Lister().List(labels.Everything())
			require.NoError(t, err)
			serverList, err := modelServers.Lister().List(labels.Everything())
			require.NoError(t, err)
			providerList, err := providers.Lister().List(labels.Everything())
			require.NoError(t, err)

			var routes, servers, externalProviders []metav1.Object
			for _, obj := range routeList {
				routes = append(routes, obj)
			}
			for _, obj := range serverList {
				servers = append(servers, obj)
			}
			for _, obj := range providerList {
				externalProviders = append(externalProviders, obj)
			}
			assert.Equal(t, tc.want, namespacedNames(routes), "ModelRoutes")
			assert.Equal(t, tc.want, namespacedNames(servers), "ModelServers")
			assert.Equal(t, tc.want, namespacedNames(externalProviders), "ExternalModelProviders")

			for _, action := range client.Actions() {
				list, ok := action.(k8stesting.ListAction)
				if !ok {
					continue
				}
				assert.Equal(t, tc.scope.Namespace, list.GetNamespace(), "list namespace of %s", list.GetResource().Resource)
				assert.Equal(t, tc.scope.LabelSelector, list.GetListRestrictions().Labels.String(), "list label selector of %s", list.GetResource().Resource)
			}
		})
	}
}

func TestWatchScopeKubeInformers(t *testing.T) {
	secretLabels := map[string]string{
		aiv1alpha1.ExternalModelProviderSecretLabelKey: aiv1alpha1.ExternalModelProviderSecretLabelValue,
	}
	// The label selector of the scope must not filter Pods or credential Secrets.
	scope := WatchScope{Namespace: "a", LabelSelector: labels.SelectorFromSet(scopeLabels).String()}
	kubeClient := kubefake.NewSimpleClientset(
		&corev1.Pod{ObjectMeta: scopeMeta("a", "pod", nil)},
		&corev1.Pod{ObjectMeta: scopeMeta("b", "pod", nil)},
		&corev1.Secret{ObjectMeta: scopeMeta("a", "secret", secretLabels)},
		&corev1.Secret{ObjectMeta: scopeMeta("b", "secret", secretLabels)},
	)

	podFactory := informers.NewSharedInformerFactoryWithOptions(kubeClient, 0, scope.KubeInformerOptions()...)
	pods := podFactory.Core().V1().Pods()
	secretFactory := NewExternalModelProviderSecretInformerFactory(kubeClient, scope.Namespace)
	secrets := secretFactory.Core().V1().Secrets()
	synced := []cache.InformerSynced{pods.Informer().HasSynced, secrets.Informer().HasSynced}

	stop := make(chan struct{})
	defer close(stop)
	podFactory.Start(stop)
	secretFactory.Start(stop)
	require.True(t, waitForCacheSync(t, 5*time.Second, synced...))

	podList, err := pods.Lister().List(labels.Everything())
	require.NoError(t, err)
	secretList, err := secrets.Lister().List(labels.Everything())
	require.NoError(t, err)

	var gotPods, gotSecrets []metav1.Object
	for _, obj := range podList {
		gotPods = append(gotPods, obj)
	}
	for _, obj := range secretList {
		gotSecrets = append(gotSecrets, obj)
	}
	assert.Equal(t, []string{"a/pod"}, namespacedNames(gotPods))
	assert.Equal(t, []string{"a/secret"}, namespacedNames(gotSecrets))
}
