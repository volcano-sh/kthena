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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
)

func TestRouterWebhookWaitsRetryEveryPath(t *testing.T) {
	waits := map[string]func(*testing.T, *clientset.Clientset) error{
		"WaitForRouterValidatingWebhookE": func(_ *testing.T, client *clientset.Clientset) error {
			return WaitForRouterValidatingWebhookE(context.Background(), client, "test", "server", "model")
		},
		"WaitForKthenaRouterModelRouteValidatingWebhook": func(t *testing.T, client *clientset.Clientset) error {
			return WaitForKthenaRouterModelRouteValidatingWebhook(context.Background(), client, "test", "server", "probe-", time.Millisecond, time.Minute, t.Logf)
		},
	}
	for name, waitFor := range waits {
		for _, resource := range []string{"modelroutes", "modelservers", "externalmodelproviders"} {
			t.Run(name+"/"+resource, func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					if path.Base(r.URL.Path) == resource && calls.Add(1) == 1 {
						status := apierrors.NewInternalError(errors.New("failed calling webhook: context deadline exceeded")).Status()
						status.Kind, status.APIVersion = "Status", "v1"
						w.WriteHeader(http.StatusInternalServerError)
						_ = json.NewEncoder(w).Encode(status)
						return
					}
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write(body)
				}))
				t.Cleanup(server.Close)
				client, err := clientset.NewForConfig(&rest.Config{Host: server.URL})
				require.NoError(t, err)

				require.NoError(t, waitFor(t, client))
				assert.EqualValues(t, 2, calls.Load(), "calls to the %s webhook", resource)
			})
		}
	}
}
