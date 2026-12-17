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

package tokenizer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	"github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

func TestModelServerWatcherScope(t *testing.T) {
	modelServer := func(namespace, name string, lbls map[string]string) *networkingv1alpha1.ModelServer {
		return &networkingv1alpha1.ModelServer{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: lbls},
		}
	}
	objects := []*networkingv1alpha1.ModelServer{
		modelServer("team-a", "selected", map[string]string{"team": "a"}),
		modelServer("team-a", "unlabeled", nil),
		modelServer("team-b", "other", map[string]string{"team": "a"}),
	}

	tests := []struct {
		name      string
		namespace string
		selector  string
		want      []string
		wantErr   bool
	}{
		{name: "no scope", want: []string{"team-a/selected", "team-a/unlabeled", "team-b/other"}},
		{name: "namespace only", namespace: "team-a", want: []string{"team-a/selected", "team-a/unlabeled"}},
		{name: "labels without namespace", selector: "team=a", wantErr: true},
		{name: "namespace and label selector", namespace: "team-a", selector: "team=a", want: []string{"team-a/selected"}},
		{name: "invalid label selector", namespace: "team-a", selector: "team=(", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, ms := range objects {
				_, err := client.NetworkingV1alpha1().ModelServers(ms.Namespace).Create(t.Context(), ms, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			// A closed manager ignores model updates, so no renderer is spawned.
			manager := NewRendererManager(Config{})
			manager.closed = true

			w, err := NewModelServerWatcher(client, Config{WatchNamespace: tt.namespace, WatchLabelSelector: tt.selector}, manager)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			stopCh := make(chan struct{})
			defer close(stopCh)
			w.factory.Start(stopCh)
			require.True(t, cache.WaitForCacheSync(stopCh, w.synced))

			servers, err := w.lister.List(labels.Everything())
			require.NoError(t, err)
			var got []string
			for _, ms := range servers {
				got = append(got, ms.Namespace+"/"+ms.Name)
			}
			assert.ElementsMatch(t, tt.want, got)
		})
	}
}
