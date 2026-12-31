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
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
)

func TestSessionBoostIsolatesModelServers(t *testing.T) {
	for _, tt := range []struct {
		name    string
		moveToB bool
	}{
		{name: "independent limits"},
		{name: "route updated while queued", moveToB: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testSessionBoostRouting(t, tt.moveToB)
		})
	}
}

func testSessionBoostRouting(t *testing.T, moveToB bool) {
	t.Helper()
	const slots = 1
	t.Setenv("ENABLE_SESSION_BOOST", "true")
	t.Setenv("SESSION_BOOST_INFLIGHT_PER_POD", strconv.Itoa(slots))
	t.Setenv("SESSION_BOOST_GRACE_PERIOD", "0s")
	t.Setenv("SESSION_BOOST_TIMEOUT", "1s")
	prevBoost, prevFairness := EnableSessionBoost, EnableFairnessScheduling
	EnableSessionBoost, EnableFairnessScheduling = true, false
	defer func() { EnableSessionBoost, EnableFairnessScheduling = prevBoost, prevFairness }()

	store := datastore.New()
	r := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.Run(ctx)

	release := make(chan struct{})
	var callsA, callsB atomic.Int32
	for _, name := range []string{"a", "b"} {
		srv := httptest.NewServer(withMetricsEndpoint(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if name == "a" {
				callsA.Add(1)
				select {
				case <-release:
				case <-req.Context().Done():
					return
				}
			} else {
				callsB.Add(1)
			}
			fmt.Fprintf(w, `{"id":%q}`, name)
		})))
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)
		port, err := strconv.Atoi(u.Port())
		require.NoError(t, err)
		server := &aiv1alpha1.ModelServer{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: aiv1alpha1.ModelServerSpec{
				Model:           &name,
				WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(port)},
				InferenceEngine: "vLLM",
			},
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Status:     corev1.PodStatus{PodIP: u.Hostname(), Phase: corev1.PodRunning},
		}
		podName := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
		require.NoError(t, store.AddOrUpdateModelServer(server, sets.New(podName)))
		require.NoError(t, store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{server}))
	}

	lane := "A"
	route := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "chat",
			Rules: []*aiv1alpha1.Rule{
				{
					ModelMatch: &aiv1alpha1.ModelMatch{
						Headers: map[string]*aiv1alpha1.StringMatch{"X-Lane": {Exact: &lane}},
					},
					TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "a"}},
				},
				{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "b"}}},
			},
		},
	}
	require.NoError(t, store.AddOrUpdateModelRoute(route))

	handler := r.HandlerFunc()
	request := func(header string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		body := strings.NewReader(`{"model":"chat","messages":[{"role":"user","content":"hello"}]}`)
		c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", body)
		c.Request.Header.Set("Content-Type", "application/json")
		if header != "" {
			c.Request.Header.Set("X-Lane", header)
		}
		handler(c)
		return w
	}
	probe := func(phase string) {
		t.Helper()
		before := callsB.Load()
		resp := request("")
		t.Logf("%s: calls A=%d B status=%d new B calls=%d body=%s", phase, callsA.Load(), resp.Code, callsB.Load()-before, resp.Body.String())
		assert.Equal(t, http.StatusOK, resp.Code, phase)
		assert.Equal(t, int32(1), callsB.Load()-before)
	}
	probe("before")

	// Hold twice A's capacity open. Wait for every request to reach either
	// the backend or the queue before probing B.
	var wg sync.WaitGroup
	finish := sync.OnceFunc(func() {
		close(release)
		wg.Wait()
	})
	defer finish()
	for range 2 * slots {
		wg.Go(func() {
			resp := request("A")
			assert.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		})
	}
	require.Eventually(t, func() bool {
		n := int(callsA.Load())
		if n < slots {
			return false
		}
		for _, q := range store.GetRequestWaitingQueueStats() {
			n += q.Length
		}
		return n == 2*slots
	}, 5*time.Second, time.Millisecond)
	probe("saturated")
	assert.Equal(t, int32(slots), callsA.Load(), "A must not borrow B's slots")

	beforeRelease := callsB.Load()
	if moveToB {
		updated := route.DeepCopy()
		updated.Spec.Rules[0].TargetModels[0].ModelServerName = "b"
		require.NoError(t, store.AddOrUpdateModelRoute(updated))
	}
	finish()
	if moveToB {
		assert.Equal(t, int32(slots), callsA.Load())
		assert.Equal(t, int32(slots), callsB.Load()-beforeRelease, "queued requests should follow the updated route")
	} else {
		assert.Equal(t, int32(2*slots), callsA.Load())
		assert.Equal(t, beforeRelease, callsB.Load())
	}
	assert.Empty(t, store.GetRequestWaitingQueueStats())
	probe("after")
}
