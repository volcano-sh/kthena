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
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	inferencev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/accesslog"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/connectors"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/providers"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/sessionsticky"
	"github.com/volcano-sh/kthena/pkg/kthena-router/testutil"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	klog.InitFlags(nil)
	flag.Set("v", "4")
	flag.Parse()
	exitCode := m.Run()
	os.Exit(exitCode)
}

func TestRouter_FinalizeSessionSticky_ReplacesModeMismatchedBinding(t *testing.T) {
	store := sessionsticky.NewMemoryStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	router := &Router{sessionStickyStore: store}
	key := "sticky:model-route:session"
	prev := sessionsticky.Binding{ModelServer: "ms", Pod: "old-decode"}
	_, err := store.Commit(t.Context(), key, prev, time.Minute)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx := &framework.Context{
		PDGroup: &aiv1alpha1.PDGroup{},
		PrefillPods: []*datastore.PodInfo{
			datastore.NewPodInfo(&corev1.Pod{ObjectMeta: v1.ObjectMeta{Name: "new-prefill"}}, ""),
		},
		DecodePods: []*datastore.PodInfo{
			datastore.NewPodInfo(&corev1.Pod{ObjectMeta: v1.ObjectMeta{Name: "new-decode"}}, ""),
		},
	}

	router.finalizeSessionSticky(
		c,
		ctx,
		&aiv1alpha1.SessionSticky{},
		"session",
		key,
		prev,
		true,
		"ms",
	)

	got, ok := store.Get(t.Context(), key)
	require.True(t, ok)
	require.Equal(t, sessionsticky.Binding{
		ModelServer: "ms",
		Pod:         "new-decode",
		PrefillPod:  "new-prefill",
	}, got)
}

// TestRouter_FinalizeSessionSticky_CommitsPodWhileItIsUpdated commits the
// selected pod while another goroutine replaces it, as the ModelServer
// controller does; with -race it fails if the commit reads PodInfo.Pod without
// the PodInfo lock.
func TestRouter_FinalizeSessionSticky_CommitsPodWhileItIsUpdated(t *testing.T) {
	store := sessionsticky.NewMemoryStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	router := &Router{sessionStickyStore: store}
	key := "sticky:model-route:session"

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	podInfo := testutil.PodInfoWithEngine("pod-a", "default", "10.0.0.1", "")
	ctx := &framework.Context{BestPods: []*datastore.PodInfo{podInfo}}

	updated := make(chan struct{})
	go func() {
		defer close(updated)
		podInfo.UpdatePod(podInfo.GetPod().DeepCopy(), "", nil)
	}()
	router.finalizeSessionSticky(
		c,
		ctx,
		&aiv1alpha1.SessionSticky{},
		"session",
		key,
		sessionsticky.Binding{},
		false,
		"ms",
	)
	<-updated

	got, ok := store.Get(t.Context(), key)
	require.True(t, ok)
	require.Equal(t, sessionsticky.Binding{ModelServer: "ms", Pod: "pod-a"}, got)
}

func withMetricsEndpoint(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			fmt.Fprint(w, "# TYPE up gauge\nup 1\n")
			return
		}
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		if r.URL.Path != "/v1/chat/completions" && r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusOK)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

type closeNotifyRecorder struct {
	*httptest.ResponseRecorder
	closeCh chan bool
}

func (r *closeNotifyRecorder) CloseNotify() <-chan bool {
	return r.closeCh
}

// setupTestRouter initializes a router and its dependencies for testing.
// It uses a mock HTTP server as the backend, following the community's recommendation
// to avoid hacky dependency injection.
func setupTestRouter(t *testing.T, backendHandler http.Handler) (*Router, datastore.Store, *httptest.Server) {
	gin.SetMode(gin.TestMode)

	backend := httptest.NewServer(withMetricsEndpoint(backendHandler))
	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

	return router, store, backend
}

type modelServerDeletedStore struct {
	datastore.Store
	modelServer *aiv1alpha1.ModelServer
}

func (s *modelServerDeletedStore) GetModelServer(types.NamespacedName) *aiv1alpha1.ModelServer {
	return s.modelServer
}

func (s *modelServerDeletedStore) GetPodsByModelServer(name types.NamespacedName) ([]*datastore.PodInfo, error) {
	return nil, fmt.Errorf("model server not found: %v", name)
}

type inferencePoolDeletedStore struct {
	datastore.Store
	inferencePool *inferencev1.InferencePool
	getCalls      atomic.Int32
}

func (s *inferencePoolDeletedStore) GetInferencePool(string) *inferencev1.InferencePool {
	if s.getCalls.Add(1) == 1 {
		return s.inferencePool
	}
	return nil
}

func (s *inferencePoolDeletedStore) GetPodsByInferencePool(name types.NamespacedName) ([]*datastore.PodInfo, error) {
	return nil, fmt.Errorf("inferencepool not found: %v", name)
}

func TestRouter_HandleHTTPRoute_PathPrefix(t *testing.T) {
	pathType := gatewayv1.PathMatchPathPrefix
	kind := gatewayv1.Kind("Gateway")
	group := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind

	tests := []struct {
		name           string
		prefix         string
		path           string
		defaultType    bool
		defaultValue   bool
		expectedMatch  bool
		expectedPrefix string
	}{
		{
			name:           "root matches root",
			prefix:         "/",
			path:           "/",
			expectedMatch:  true,
			expectedPrefix: "/",
		},
		{
			name:           "root matches nested path",
			prefix:         "/",
			path:           "/foo/bar",
			expectedMatch:  true,
			expectedPrefix: "/",
		},
		{
			name:           "prefix matches exact path",
			prefix:         "/foo",
			path:           "/foo",
			expectedMatch:  true,
			expectedPrefix: "/foo",
		},
		{
			name:           "prefix matches path with trailing slash",
			prefix:         "/foo",
			path:           "/foo/",
			expectedMatch:  true,
			expectedPrefix: "/foo",
		},
		{
			name:           "prefix matches nested path element",
			prefix:         "/foo",
			path:           "/foo/bar",
			expectedMatch:  true,
			expectedPrefix: "/foo",
		},
		{
			name:           "trailing slash prefix matches exact path",
			prefix:         "/foo/",
			path:           "/foo",
			expectedMatch:  true,
			expectedPrefix: "/foo",
		},
		{
			name:           "trailing slash prefix matches nested path",
			prefix:         "/foo/",
			path:           "/foo/bar",
			expectedMatch:  true,
			expectedPrefix: "/foo",
		},
		{
			name:          "prefix does not match partial segment",
			prefix:        "/foo",
			path:          "/foobar",
			expectedMatch: false,
		},
		{
			name:          "prefix does not match partial nested segment",
			prefix:        "/foo",
			path:          "/foo-bar/baz",
			expectedMatch: false,
		},
		{
			name:          "prefix with more path elements does not match shorter path",
			prefix:        "/a/b/c",
			path:          "/abc",
			expectedMatch: false,
		},
		{
			name:          "prefix with one path element does not match nested path text",
			prefix:        "/abc",
			path:          "/a/b/c",
			expectedMatch: false,
		},
		{
			name:          "prefix matching is case sensitive",
			prefix:        "/foo",
			path:          "/Foo",
			expectedMatch: false,
		},
		{
			name:           "missing type defaults to path prefix",
			prefix:         "/foo",
			path:           "/foo/bar",
			defaultType:    true,
			expectedMatch:  true,
			expectedPrefix: "/foo",
		},
		{
			name:           "missing value defaults to root",
			path:           "/foo/bar",
			defaultValue:   true,
			expectedMatch:  true,
			expectedPrefix: "/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := datastore.New()
			router := &Router{store: store}
			pathMatch := &gatewayv1.HTTPPathMatch{}
			if !tt.defaultType {
				pathMatch.Type = &pathType
			}
			if !tt.defaultValue {
				pathMatch.Value = &tt.prefix
			}
			route := &gatewayv1.HTTPRoute{
				ObjectMeta: v1.ObjectMeta{Name: "route", Namespace: "default"},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{
							{
								Name: "gw",
								Kind: &kind,
							},
						},
					},
					Rules: []gatewayv1.HTTPRouteRule{
						{
							Matches: []gatewayv1.HTTPRouteMatch{
								{
									Path: pathMatch,
								},
							},
							BackendRefs: []gatewayv1.HTTPBackendRef{
								{
									BackendRef: gatewayv1.BackendRef{
										BackendObjectReference: gatewayv1.BackendObjectReference{
											Group: &group,
											Kind:  &backendKind,
											Name:  "pool",
										},
									},
								},
							},
						},
					},
				},
			}
			assert.NoError(t, store.AddOrUpdateHTTPRoute(route))

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest(http.MethodPost, tt.path, nil)

			matched, pool, err := router.handleHTTPRoute(c, "default/gw")
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedMatch, matched)
			if !tt.expectedMatch {
				return
			}
			assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "pool"}, pool)
			prefix, exists := c.Get("matchedPrefix")
			assert.True(t, exists)
			assert.Equal(t, tt.expectedPrefix, prefix)
		})
	}
}

func TestRouter_HandleHTTPRoute_UsesMatchedRuleBackend(t *testing.T) {
	pathType := gatewayv1.PathMatchPathPrefix
	kind := gatewayv1.Kind("Gateway")
	group := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind
	prefixA := "/a"
	prefixB := "/b"
	store := datastore.New()
	router := &Router{store: store}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name: "gw",
						Kind: &kind,
					},
				},
			},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &prefixA,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool-a",
								},
							},
						},
					},
				},
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &prefixB,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool-b",
								},
							},
						},
					},
				},
			},
		},
	}
	assert.NoError(t, store.AddOrUpdateHTTPRoute(route))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/b/chat", nil)

	matched, pool, err := router.handleHTTPRoute(c, "default/gw")
	assert.NoError(t, err)
	assert.True(t, matched)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "pool-b"}, pool)
}

func TestRouter_HandleHTTPRoute_PrefersLongestPrefix(t *testing.T) {
	pathType := gatewayv1.PathMatchPathPrefix
	kind := gatewayv1.Kind("Gateway")
	group := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind
	rootPrefix := "/"
	chatPrefix := "/chat"
	store := datastore.New()
	router := &Router{store: store}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name: "gw",
						Kind: &kind,
					},
				},
			},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &rootPrefix,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool-root",
								},
							},
						},
					},
				},
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &chatPrefix,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool-chat",
								},
							},
						},
					},
				},
			},
		},
	}
	assert.NoError(t, store.AddOrUpdateHTTPRoute(route))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/chat/completions", nil)

	matched, pool, err := router.handleHTTPRoute(c, "default/gw")
	assert.NoError(t, err)
	assert.True(t, matched)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "pool-chat"}, pool)
	prefix, exists := c.Get("matchedPrefix")
	assert.True(t, exists)
	assert.Equal(t, "/chat", prefix)
}

func TestRouter_HandleHTTPRoute_UsesMatchedRuleURLRewrite(t *testing.T) {
	pathType := gatewayv1.PathMatchPathPrefix
	rewriteType := gatewayv1.PrefixMatchHTTPPathModifier
	kind := gatewayv1.Kind("Gateway")
	group := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind
	prefixA := "/a"
	prefixB := "/b"
	wrongPrefix := "/wrong"
	rightPrefix := "/right"
	store := datastore.New()
	router := &Router{store: store}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name: "gw",
						Kind: &kind,
					},
				},
			},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &prefixA,
							},
						},
					},
					Filters: []gatewayv1.HTTPRouteFilter{
						{
							Type: gatewayv1.HTTPRouteFilterURLRewrite,
							URLRewrite: &gatewayv1.HTTPURLRewriteFilter{
								Path: &gatewayv1.HTTPPathModifier{
									Type:               rewriteType,
									ReplacePrefixMatch: &wrongPrefix,
								},
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool-a",
								},
							},
						},
					},
				},
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &prefixB,
							},
						},
					},
					Filters: []gatewayv1.HTTPRouteFilter{
						{
							Type: gatewayv1.HTTPRouteFilterURLRewrite,
							URLRewrite: &gatewayv1.HTTPURLRewriteFilter{
								Path: &gatewayv1.HTTPPathModifier{
									Type:               rewriteType,
									ReplacePrefixMatch: &rightPrefix,
								},
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool-b",
								},
							},
						},
					},
				},
			},
		},
	}
	assert.NoError(t, store.AddOrUpdateHTTPRoute(route))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/b/chat", nil)

	matched, pool, err := router.handleHTTPRoute(c, "default/gw")
	assert.NoError(t, err)
	assert.True(t, matched)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "pool-b"}, pool)
	assert.Equal(t, "/right/chat", c.Request.URL.Path)
}

func TestRouter_HandleHTTPRoute_HostnameMatch(t *testing.T) {
	pathType := gatewayv1.PathMatchPathPrefix
	kind := gatewayv1.Kind("Gateway")
	group := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind
	path := "/chat"
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name: "gw",
						Kind: &kind,
					},
				},
			},
			Hostnames: []gatewayv1.Hostname{"api.example.com"},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &path,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool",
								},
							},
						},
					},
				},
			},
		},
	}
	wildcardRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{
			Name:      "wildcard-route",
			Namespace: "default",
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name: "gw",
						Kind: &kind,
					},
				},
			},
			Hostnames: []gatewayv1.Hostname{"*.example.com"},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &path,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &group,
									Kind:  &backendKind,
									Name:  "pool-wildcard",
								},
							},
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name          string
		routes        []*gatewayv1.HTTPRoute
		host          string
		expectedMatch bool
		expectedPool  types.NamespacedName
	}{
		{
			name:          "hostname matches",
			routes:        []*gatewayv1.HTTPRoute{route},
			host:          "api.example.com:8080",
			expectedMatch: true,
			expectedPool:  types.NamespacedName{Namespace: "default", Name: "pool"},
		},
		{
			name:          "hostname mismatch",
			routes:        []*gatewayv1.HTTPRoute{route},
			host:          "other.example.com",
			expectedMatch: false,
		},
		{
			name:          "wildcard hostname matches",
			routes:        []*gatewayv1.HTTPRoute{wildcardRoute},
			host:          "api.example.com",
			expectedMatch: true,
			expectedPool:  types.NamespacedName{Namespace: "default", Name: "pool-wildcard"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := datastore.New()
			router := &Router{store: store}
			for _, route := range tt.routes {
				assert.NoError(t, store.AddOrUpdateHTTPRoute(route))
			}

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest(http.MethodPost, "/chat", nil)
			c.Request.Host = tt.host

			matched, pool, err := router.handleHTTPRoute(c, "default/gw")
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedMatch, matched)
			if tt.expectedMatch {
				assert.Equal(t, tt.expectedPool, pool)
			}
		})
	}
}

func TestRouter_HandlerFunc_AggregatedMode(t *testing.T) {
	// 1. Setup backend mock server
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		var reqBody ModelRequest
		json.Unmarshal(body, &reqBody)
		assert.Equal(t, "test-model-base", reqBody["model"]) // Model name overwritten
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"response-id"}`)
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	// 2. Populate store
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("test-model-base"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
			// No WorkloadSelector means aggregated mode
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "test-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ModelServerName: "ms-1"},
					},
				},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(types.NamespacedName{Name: "pod-1", Namespace: "default"}))
	store.AddOrUpdatePod(pod1, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	// 3. Create request
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	reqBody := `{"model": "test-model", "prompt": "hello"}`
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	requestsBefore := requestCounterValue(t, router, "test-model", "/v1/chat/completions", "200", "successful_request")

	// 4. Execute handler
	router.HandlerFunc()(c)

	// 5. Assertions
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"response-id"`)
	assert.Equal(t, float64(1), requestCounterValue(t, router, "test-model", "/v1/chat/completions", "200", "successful_request")-requestsBefore)
}

// TestRouter_HandlerFunc_MultiModalChat verifies that a chat request carrying
// media reaches the model server with its content parts unchanged.
func TestRouter_HandlerFunc_MultiModalChat(t *testing.T) {
	content := []interface{}{
		map[string]interface{}{"type": "text", "text": "Compare these images."},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "https://example.com/cat.png?size=large&fmt=png"}},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}},
	}
	var gotContent interface{}
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&reqBody))
		assert.Equal(t, "test-model-base", reqBody["model"])
		messages, ok := reqBody["messages"].([]interface{})
		require.True(t, ok)
		require.Len(t, messages, 1)
		gotContent = messages[0].(map[string]interface{})["content"]
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"mm-response"}`)
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendPort, _ := strconv.Atoi(backendURL.Port())
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-mm", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("test-model-base"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-mm", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-mm", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "test-model",
			Rules:     []*aiv1alpha1.Rule{{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-mm"}}}},
		},
	}
	store.AddOrUpdateModelServer(modelServer, sets.New(types.NamespacedName{Name: "pod-mm", Namespace: "default"}))
	store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	reqBody, err := json.Marshal(map[string]interface{}{
		"model":    "test-model",
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": content}},
	})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"mm-response"`)
	assert.Equal(t, content, gotContent)
	prompt, ok := c.Get(PromptKey)
	require.True(t, ok)
	assert.True(t, prompt.(*common.ChatMessage).HasMultiModal())
	assert.Equal(t, common.APIChatCompletions, prompt.(*common.ChatMessage).API)
	chatRequest := prompt.(*common.ChatMessage).Request
	require.NotNil(t, chatRequest, "a Chat Completions prompt keeps its request for rendering")
	assert.Equal(t, content, chatRequest["messages"].([]interface{})[0].(map[string]interface{})["content"])
}

// TestRouter_HandlerFunc_UsesPerModelServerTransport verifies that when a
// ModelServer has a per-ModelServer transport registered, the aggregated
// forwarding path uses it instead of the shared default and still succeeds.
func TestRouter_HandlerFunc_UsesPerModelServerTransport(t *testing.T) {
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"per-ms-response"}`)
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	msName := types.NamespacedName{Name: "ms-pool", Namespace: "default"}
	perHost := int32(128)
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-pool", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("test-model-base"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
			TrafficPolicy: &aiv1alpha1.TrafficPolicy{
				ConnectionPool: &aiv1alpha1.ConnectionPool{MaxIdleConnectionsPerHost: &perHost},
			},
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-pool", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-pool", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "test-model",
			Rules:     []*aiv1alpha1.Rule{{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-pool"}}}},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(types.NamespacedName{Name: "pod-pool", Namespace: "default"}))
	store.AddOrUpdatePod(pod1, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	// Populate the registry as the controller would on a ModelServer update.
	router.transportRegistry.Update(msName, &aiv1alpha1.ConnectionPool{MaxIdleConnectionsPerHost: &perHost})
	rt := router.transportFor(msName)
	require.NotNil(t, rt, "per-ModelServer transport should be registered")
	assert.Equal(t, 128, rt.MaxIdleConnsPerHost)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"test-model","prompt":"hi"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"per-ms-response"`)
}

func TestRouter_HandlerFunc_InferencePoolAccessLogDestination(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody ModelRequest
		json.Unmarshal(body, &reqBody)
		assert.Equal(t, "pool-model", reqBody["model"])
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"pool-response"}`)
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendPort, _ := strconv.Atoi(backendURL.Port())
	pool := &inferencev1.InferencePool{
		ObjectMeta: v1.ObjectMeta{Name: "pool", Namespace: "default"},
		Spec: inferencev1.InferencePoolSpec{
			TargetPorts: []inferencev1.Port{{Number: inferencev1.PortNumber(backendPort)}},
			Selector: inferencev1.LabelSelector{MatchLabels: map[inferencev1.LabelKey]inferencev1.LabelValue{
				"app": "pool",
			}},
			EndpointPickerRef: inferencev1.EndpointPickerRef{Name: "pool-picker"},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      "pool-pod",
			Namespace: "default",
			Labels:    map[string]string{"app": "pool"},
		},
		Status: corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
	}
	pathType := gatewayv1.PathMatchPathPrefix
	pathPrefix := "/v1"
	parentKind := gatewayv1.Kind("Gateway")
	backendGroup := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "pool-route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: "gw",
				Kind: &parentKind,
			}}},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{
					Type:  &pathType,
					Value: &pathPrefix,
				}}},
				BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{
					BackendObjectReference: gatewayv1.BackendObjectReference{
						Group: &backendGroup,
						Kind:  &backendKind,
						Name:  "pool",
					},
				}}},
			}},
		},
	}
	assert.NoError(t, store.AddOrUpdateInferencePool(pool))
	assert.NoError(t, store.AddOrUpdatePod(pod, nil))
	assert.NoError(t, store.AddOrUpdateHTTPRoute(route))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"pool-model","prompt":"hello"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(GatewayKey, "default/gw")
	accessCtx := accesslog.NewAccessLogContext("pool-request", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "pool-model")
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	activeLabels := []string{
		metrics.DestinationLabelValueNone,
		metrics.DestinationLabelValueNone,
		metrics.BackendTypeInferencePool,
		"default/pool",
		metrics.UnknownModel,
	}
	activeBefore := externalGaugeValue(t, &router.metrics.ActiveUpstreamRequests, activeLabels...)
	done := make(chan struct{})
	go func() {
		router.HandlerFunc()(c)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for inference pool upstream request")
	}
	assert.Equal(t, activeBefore+1, externalGaugeValue(t, &router.metrics.ActiveUpstreamRequests, activeLabels...))

	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for inference pool request completion")
	}

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, metrics.BackendTypeInferencePool, accessCtx.BackendType)
	assert.Equal(t, "default/pool", accessCtx.BackendName)
	assert.Equal(t, "pool-model", accessCtx.UpstreamModel)
	assert.Equal(t, 1, accessCtx.UpstreamAttempts)
	assert.Equal(t, http.StatusOK, accessCtx.UpstreamStatusCode)
	assert.Equal(t, activeBefore, externalGaugeValue(t, &router.metrics.ActiveUpstreamRequests, activeLabels...))
}

func TestRouter_HandlerFunc_ExternalOpenAIProvider(t *testing.T) {
	providerModel := "gpt-4o-mini"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))
		assert.Equal(t, "", r.Header.Get("Cookie"))

		body, _ := io.ReadAll(r.Body)
		var reqBody ModelRequest
		assert.NoError(t, json.Unmarshal(body, &reqBody))
		assert.Equal(t, providerModel, reqBody["model"])
		assert.NotContains(t, reqBody, "include_usage")
		assert.NotContains(t, reqBody, "stream_options")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"external-response","usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`)
	}))
	defer upstream.Close()

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "openai-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType:       aiv1alpha1.OpenAI,
			BaseURL:            upstream.URL,
			Model:              &providerModel,
			InsecureSkipVerify: true,
			Auth: &aiv1alpha1.ProviderAuth{
				SecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "provider-secret"},
					Key:                  "api-key",
				},
			},
		},
	}))
	assert.NoError(t, store.AddOrUpdateSecret(&corev1.Secret{
		ObjectMeta: v1.ObjectMeta{Name: "provider-secret", Namespace: "default"},
		Data: map[string][]byte{
			"api-key": []byte("provider-key"),
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-external", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "external-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "openai-provider"},
					},
				},
			},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model":"external-model","messages":[{"role":"user","content":"hello"}]}`
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", "Bearer downstream")
	c.Request.Header.Set("Cookie", "session=downstream")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"external-response"`)
}

func TestRouter_HandlerFunc_ExternalOpenAIResponsesProvider(t *testing.T) {
	providerModel := "gpt-5.6-sol"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/responses", r.URL.Path)
		assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))

		body, _ := io.ReadAll(r.Body)
		var reqBody ModelRequest
		assert.NoError(t, json.Unmarshal(body, &reqBody))
		assert.Equal(t, providerModel, reqBody["model"])
		assert.Equal(t, "Reply OK", reqBody["input"])
		assert.Equal(t, false, reqBody["stream"])
		assert.NotContains(t, reqBody, "include_usage")
		assert.NotContains(t, reqBody, "stream_options")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"resp_1","object":"response","model":"gpt-5.6-sol","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15}}`)
	}))
	defer upstream.Close()

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "responses-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType:       aiv1alpha1.OpenAI,
			BaseURL:            upstream.URL + "/v1",
			Model:              &providerModel,
			InsecureSkipVerify: true,
			Auth: &aiv1alpha1.ProviderAuth{SecretRef: corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "responses-secret"},
				Key:                  "api-key",
			}},
		},
	}))
	assert.NoError(t, store.AddOrUpdateSecret(&corev1.Secret{
		ObjectMeta: v1.ObjectMeta{Name: "responses-secret", Namespace: "default"},
		Data:       map[string][]byte{"api-key": []byte("provider-key")},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "responses-route", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "responses-model",
			Rules: []*aiv1alpha1.Rule{{TargetModels: []*aiv1alpha1.TargetModel{{
				ExternalModelProviderName: "responses-provider",
			}}}},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model":"responses-model","input":"Reply OK","max_output_tokens":16,"stream":false}`
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	accessCtx := accesslog.NewAccessLogContext("responses-request", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "responses-model")
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"resp_1"`)
	assert.Equal(t, metrics.BackendTypeExternalProvider, accessCtx.BackendType)
	assert.Equal(t, "default/responses-provider", accessCtx.BackendName)
	assert.Equal(t, providerModel, accessCtx.UpstreamModel)
	assert.Equal(t, 1, accessCtx.UpstreamAttempts)
	assert.Equal(t, http.StatusOK, accessCtx.UpstreamStatusCode)
	assert.Equal(t, 3, accessCtx.OutputTokens)
}

func TestRouter_HandlerFunc_ExternalAnthropicProvider(t *testing.T) {
	providerModel := "claude-3-5-sonnet-latest"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/messages", r.URL.Path)
		assert.Equal(t, "provider-key", r.Header.Get("x-api-key"))
		assert.Equal(t, "", r.Header.Get("Authorization"))
		assert.Equal(t, "2023-06-01", r.Header.Get("anthropic-version"))

		body, _ := io.ReadAll(r.Body)
		var reqBody ModelRequest
		assert.NoError(t, json.Unmarshal(body, &reqBody))
		assert.Equal(t, providerModel, reqBody["model"])
		assert.NotContains(t, reqBody, "include_usage")
		assert.NotContains(t, reqBody, "stream_options")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"msg_1","type":"message","model":"claude","usage":{"input_tokens":7,"output_tokens":9}}`)
	}))
	defer upstream.Close()

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "anthropic-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType:       aiv1alpha1.Anthropic,
			BaseURL:            upstream.URL,
			Model:              &providerModel,
			InsecureSkipVerify: true,
			Auth: &aiv1alpha1.ProviderAuth{
				SecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "provider-secret"},
					Key:                  "api-key",
				},
			},
			Headers: map[string]string{
				"anthropic-version": "2023-06-01",
			},
		},
	}))
	assert.NoError(t, store.AddOrUpdateSecret(&corev1.Secret{
		ObjectMeta: v1.ObjectMeta{Name: "provider-secret", Namespace: "default"},
		Data: map[string][]byte{
			"api-key": []byte("provider-key"),
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-anthropic", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "anthropic-router",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "anthropic-provider"},
					},
				},
			},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model":"anthropic-router","messages":[{"role":"user","content":"hello"}],"max_tokens":64}`
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", "Bearer downstream")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"id":"msg_1"`)
}

func TestRouter_HandlerFunc_ExternalProviderProtocolMismatch(t *testing.T) {
	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "openai-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType: aiv1alpha1.OpenAI,
			BaseURL:      "https://api.openai.example",
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-external", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "external-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "openai-provider"},
					},
				},
			},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model":"external-model","messages":[{"role":"user","content":"hello"}]}`
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	reason, ok := c.Get("finishReason")
	assert.True(t, ok)
	assert.Equal(t, "request_protocol", reason)
}

func TestRouter_HandlerFunc_ExternalProviderMissingSecret(t *testing.T) {
	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "openai-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType: aiv1alpha1.OpenAI,
			BaseURL:      "https://api.openai.example",
			Auth: &aiv1alpha1.ProviderAuth{
				SecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "provider-secret"},
					Key:                  "api-key",
				},
			},
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-external", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "external-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "openai-provider"},
					},
				},
			},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model":"external-model","messages":[{"role":"user","content":"hello"}]}`
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	reason, ok := c.Get("finishReason")
	assert.True(t, ok)
	assert.Equal(t, "provider_config", reason)
}

func TestRouter_HandlerFunc_ExternalProviderMissingSecretKey(t *testing.T) {
	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "openai-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType: aiv1alpha1.OpenAI,
			BaseURL:      "https://api.openai.example",
			Auth: &aiv1alpha1.ProviderAuth{
				SecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "provider-secret"},
					Key:                  "api-key",
				},
			},
		},
	}))
	assert.NoError(t, store.AddOrUpdateSecret(&corev1.Secret{
		ObjectMeta: v1.ObjectMeta{Name: "provider-secret", Namespace: "default"},
		Data: map[string][]byte{
			"other": []byte("provider-key"),
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-external", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "external-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "openai-provider"},
					},
				},
			},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model":"external-model","messages":[{"role":"user","content":"hello"}]}`
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	reason, ok := c.Get("finishReason")
	assert.True(t, ok)
	assert.Equal(t, "provider_config", reason)
}

func TestRouter_HandlerFunc_ExternalProviderPreservesRawBodyWhenUnchanged(t *testing.T) {
	reqBody := `{"model":"anthropic-router","messages":[{"role":"user","content":"hello"}],"metadata":{"trace_id":9007199254740993123}}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		assert.Equal(t, reqBody, string(body))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"msg_1","type":"message","model":"claude","usage":{"input_tokens":7,"output_tokens":9}}`)
	}))
	defer upstream.Close()

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "anthropic-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType:       aiv1alpha1.Anthropic,
			BaseURL:            upstream.URL,
			InsecureSkipVerify: true,
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-anthropic", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "anthropic-router",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "anthropic-provider"},
					},
				},
			},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestRouter_HandlerFunc_ExternalProviderPassesThroughNon2xx(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":"rate limited"}`)
	}))
	defer upstream.Close()

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "openai-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType:       aiv1alpha1.OpenAI,
			BaseURL:            upstream.URL,
			InsecureSkipVerify: true,
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-external", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "external-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "openai-provider"},
					},
				},
			},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model":"external-model","messages":[{"role":"user","content":"hello"}]}`
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Contains(t, w.Body.String(), `"error":"rate limited"`)
	assert.Empty(t, w.Header().Get("Connection"))
	reason, ok := c.Get("finishReason")
	assert.True(t, ok)
	assert.Equal(t, "upstream_response", reason)
}

func TestRouter_HandlerFunc_ExternalProviderInvalidConfiguration(t *testing.T) {
	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "invalid-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType: aiv1alpha1.OpenAI,
			BaseURL:      "://invalid",
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-external", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "external-model",
			Rules: []*aiv1alpha1.Rule{{
				TargetModels: []*aiv1alpha1.TargetModel{{ExternalModelProviderName: "invalid-provider"}},
			}},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"external-model","messages":[{"role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	reason, ok := c.Get("finishReason")
	assert.True(t, ok)
	assert.Equal(t, "provider_config", reason)
	assert.NotContains(t, w.Body.String(), "://invalid")
}

func TestRouter_HandlerFunc_ExternalProviderResponseForwardingFailure(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"partial":true}`)
	}))
	defer upstream.Close()

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
	assert.NoError(t, store.AddOrUpdateExternalModelProvider(&aiv1alpha1.ExternalModelProvider{
		ObjectMeta: v1.ObjectMeta{Name: "openai-provider", Namespace: "default"},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType:       aiv1alpha1.OpenAI,
			BaseURL:            upstream.URL,
			InsecureSkipVerify: true,
		},
	}))
	assert.NoError(t, store.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-external", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "external-model",
			Rules: []*aiv1alpha1.Rule{{
				TargetModels: []*aiv1alpha1.TargetModel{{ExternalModelProviderName: "openai-provider"}},
			}},
		},
	}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"external-model","messages":[{"role":"user","content":"hello"}]}`))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	reason, ok := c.Get("finishReason")
	assert.True(t, ok)
	assert.Equal(t, "response_forwarding", reason)
}

func TestProxyExternalRequest_AnthropicStreamAggregatesUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude\",\"usage\":{\"input_tokens\":11,\"output_tokens\":1}}}\n")
		fmt.Fprint(w, "\n")
		fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":22}}\n")
		fmt.Fprint(w, "\n")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n")
		fmt.Fprint(w, "\n")
	}))
	defer upstream.Close()

	w := &closeNotifyRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		closeCh:          make(chan bool),
	}
	c, _ := gin.CreateTestContext(w)
	req, err := http.NewRequest(http.MethodPost, upstream.URL, nil)
	assert.NoError(t, err)

	adapter, err := providers.NewAdapter(aiv1alpha1.Anthropic)
	assert.NoError(t, err)

	var got providers.TokenUsage
	err = proxyExternalRequest(c, req, adapter.ResponseParser(c, "/v1/messages"), false, true, "default/anthropic-provider", func(usage providers.TokenUsage) {
		got = usage
	})
	assert.NoError(t, err)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"message_start"`)
	assert.Equal(t, 11, got.PromptTokens)
	assert.Equal(t, 22, got.CompletionTokens)
	assert.Equal(t, 33, got.TotalTokens)
}

func TestProxyExternalRequest_OpenAIResponsesStreamAggregatesUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "event: response.created\n")
		fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n")
		fmt.Fprint(w, "\n")
		fmt.Fprint(w, "event: response.completed\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"model\":\"gpt-5.6-sol\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3,\"total_tokens\":15}}}\n")
		fmt.Fprint(w, "\n")
	}))
	defer upstream.Close()

	for _, providerType := range []aiv1alpha1.ExternalProviderType{aiv1alpha1.OpenAI, ""} {
		providerType := providerType
		t.Run(fmt.Sprintf("provider type %q", providerType), func(t *testing.T) {
			w := &closeNotifyRecorder{
				ResponseRecorder: httptest.NewRecorder(),
				closeCh:          make(chan bool),
			}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			upstreamRequest, err := http.NewRequest(http.MethodPost, upstream.URL, nil)
			assert.NoError(t, err)
			adapter, err := providers.NewAdapter(providerType)
			assert.NoError(t, err)

			var got providers.TokenUsage
			callbackCount := 0
			err = proxyExternalRequest(c, upstreamRequest, adapter.ResponseParser(c, "/v1/responses"), false, true, "default/openai-provider", func(usage providers.TokenUsage) {
				got = usage
				callbackCount++
			})
			assert.NoError(t, err)

			assert.Equal(t, http.StatusOK, w.Code)
			assert.Contains(t, w.Body.String(), "event: response.created")
			assert.Contains(t, w.Body.String(), "event: response.completed")
			assert.Contains(t, w.Body.String(), `"type":"response.completed"`)
			assert.Equal(t, 1, callbackCount)
			assert.Equal(t, 12, got.PromptTokens)
			assert.Equal(t, 3, got.CompletionTokens)
			assert.Equal(t, 15, got.TotalTokens)
		})
	}
}

func TestForwardResponseWithUsageParser_OpenAIUsageEventForwarding(t *testing.T) {
	usageOnlyEvent := `data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`
	usageWithChoiceEvent := `data: {"choices":[{"delta":{"content":"tail"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`
	tests := []struct {
		name             string
		clientUsage      bool
		usageEvent       string
		wantUsageEvent   bool
		wantFinishReason bool
	}{
		{
			name:           "router injected usage-only event is omitted",
			usageEvent:     usageOnlyEvent,
			wantUsageEvent: false,
		},
		{
			name:             "router injected usage with choices is forwarded",
			usageEvent:       usageWithChoiceEvent,
			wantUsageEvent:   true,
			wantFinishReason: true,
		},
		{
			name:           "client requested usage-only event is forwarded",
			clientUsage:    true,
			usageEvent:     usageOnlyEvent,
			wantUsageEvent: true,
		},
	}

	adapter := providers.DefaultAdapter()
	provider := &aiv1alpha1.ExternalModelProvider{
		Spec: aiv1alpha1.ExternalModelProviderSpec{BaseURL: "https://api.example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &closeNotifyRecorder{
				ResponseRecorder: httptest.NewRecorder(),
				closeCh:          make(chan bool),
			}
			c, _ := gin.CreateTestContext(w)
			modelRequest := map[string]interface{}{"model": "test-model", "stream": true}
			if tt.clientUsage {
				modelRequest["stream_options"] = map[string]interface{}{"include_usage": true}
			}
			upstreamRequest := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			_, err := adapter.BuildRequest(c, upstreamRequest, provider, nil, modelRequest)
			if !assert.NoError(t, err) {
				return
			}
			body := strings.Join([]string{
				`data: {"choices":[{"delta":{"content":"hello"}}]}`,
				"",
				tt.usageEvent,
				"",
				"data: [DONE]",
				"",
			}, "\n")
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}

			var got providers.TokenUsage
			callbackCount := 0
			err = forwardResponseWithUsageParser(c, resp, true, adapter.ResponseParser(c, "/v1/chat/completions"), func(usage providers.TokenUsage) {
				got = usage
				callbackCount++
			})

			assert.NoError(t, err)
			assert.Contains(t, w.Body.String(), `"content":"hello"`)
			assert.Contains(t, w.Body.String(), "data: [DONE]")
			assert.Equal(t, tt.wantUsageEvent, strings.Contains(w.Body.String(), `"total_tokens":12`))
			assert.Equal(t, tt.wantFinishReason, strings.Contains(w.Body.String(), `"finish_reason":"stop"`))
			assert.Equal(t, tt.wantFinishReason, strings.Contains(w.Body.String(), `"content":"tail"`))
			assert.Equal(t, 1, callbackCount)
			assert.Equal(t, providers.TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12, PromptTokensReported: true}, got)
		})
	}
}

func TestCopyResponseHeadersPreservesMultipleValues(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	headers := http.Header{}
	headers.Add("Set-Cookie", "session=first")
	headers.Add("Set-Cookie", "preference=second")

	copyResponseHeaders(c, headers, false)

	assert.Equal(t, []string{"session=first", "preference=second"}, w.Header().Values("Set-Cookie"))
}

func TestRouter_HandlerFunc_DisaggregatedMode(t *testing.T) {
	// 1. Setup backend mock server
	prefillReqs := 0
	decodeReqs := 0
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody ModelRequest
		json.Unmarshal(body, &reqBody)

		// Check if this is a prefill request (stream key removed) or decode request (stream key present)
		if _, hasStream := reqBody["stream"]; !hasStream {
			// Prefill request - stream key is deleted
			prefillReqs++
			assert.Equal(t, "test-model-base", reqBody["model"])
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"id":"prefill-resp"}`)
		} else {
			// Decode request - stream key is present
			decodeReqs++
			assert.Equal(t, "test-model-base", reqBody["model"])
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `data: {"id":"decode-resp"}`)
		}
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	// 2. Populate store
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("test-model-base"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				PDGroup: &aiv1alpha1.PDGroup{
					GroupKey:      "group",
					DecodeLabels:  map[string]string{"app": "decode"},
					PrefillLabels: map[string]string{"app": "prefill"},
				},
			},
		},
	}
	decodePod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      "decode-pod-1",
			Namespace: "default",
			Labels:    map[string]string{"app": "decode", "group": "test-group"},
		},
		Status: corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	prefillPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      "prefill-pod-1",
			Namespace: "default",
			Labels:    map[string]string{"app": "prefill", "group": "test-group"},
		},
		Status: corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}

	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "test-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ModelServerName: "ms-1"},
					},
				},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(
		types.NamespacedName{Name: "decode-pod-1", Namespace: "default"},
		types.NamespacedName{Name: "prefill-pod-1", Namespace: "default"},
	))
	store.AddOrUpdatePod(decodePod, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdatePod(prefillPod, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	// 3. Create request
	w := connectors.CreateTestResponseRecorder()
	c, _ := gin.CreateTestContext(w)

	reqBody := `{"model": "test-model", "prompt": "hello", "stream": true}`
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	accessCtx := accesslog.NewAccessLogContext("pd-request", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "test-model")
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	// 4. Execute handler
	router.HandlerFunc()(c)

	// 5. Assertions
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, prefillReqs)
	assert.Equal(t, 1, decodeReqs)
	assert.Contains(t, w.Body.String(), `data: {"id":"decode-resp"}`)
	assert.Equal(t, "decode-pod-1", accessCtx.SelectedPod)
	assert.Equal(t, "prefill-pod-1", accessCtx.SelectedPrefillPod)
}

// --- OpenAI Responses API (/v1/responses) end-to-end routing ---

// responsesSSE builds a minimal Responses SSE stream ending in the given terminal
// event. usageJSON is either "" or a leading-comma usage fragment.
func responsesSSE(terminalEvent, usageJSON string) string {
	return "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_1"}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"OK"}` + "\n\n" +
		"event: " + terminalEvent + "\n" +
		`data: {"type":"` + terminalEvent + `","response":{"id":"resp_1"` + usageJSON + `}}` + "\n\n"
}

const responsesUsageJSON = `,"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}`

// registerResponsesModelServer wires ModelRoute -> ModelServer -> one Pod, all
// pointing at backendURL. A non-empty upstreamModel makes the ModelServer rewrite
// the request model.
func registerResponsesModelServer(t *testing.T, store datastore.Store, backendURL *url.URL, routeModel, upstreamModel string) {
	t.Helper()
	backendPort, _ := strconv.Atoi(backendURL.Port())
	spec := aiv1alpha1.ModelServerSpec{
		WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
		InferenceEngine: "vLLM",
	}
	if upstreamModel != "" {
		spec.Model = &upstreamModel
	}
	ms := &aiv1alpha1.ModelServer{ObjectMeta: v1.ObjectMeta{Name: "resp-ms", Namespace: "default"}, Spec: spec}
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "resp-pod", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
	}
	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "resp-mr", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: routeModel,
			Rules:     []*aiv1alpha1.Rule{{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "resp-ms"}}}},
		},
	}
	assert.NoError(t, store.AddOrUpdateModelServer(ms, sets.New(types.NamespacedName{Name: "resp-pod", Namespace: "default"})))
	assert.NoError(t, store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
	assert.NoError(t, store.AddOrUpdateModelRoute(mr))
}

func outputTokenMetricValue(t *testing.T, router *Router, model, path string) float64 {
	t.Helper()
	ch := make(chan prometheus.Metric)
	go func() {
		router.metrics.TokensTotal.Collect(ch)
		close(ch)
	}()
	var value float64
	for collected := range ch {
		metric := &dto.Metric{}
		if err := collected.Write(metric); err != nil {
			t.Fatalf("Write: %v", err)
		}
		labels := make(map[string]string, len(metric.Label))
		for _, label := range metric.Label {
			labels[label.GetName()] = label.GetValue()
		}
		if labels[metrics.LabelModel] == model &&
			labels[metrics.LabelPath] == path &&
			labels[metrics.LabelTokenType] == metrics.TokenTypeOutput {
			value += metric.GetCounter().GetValue()
		}
	}
	return value
}

// doResponsesRequest runs a /v1/responses request through the full router handler
// with an access-log context attached, and returns the recorder and context.
func doResponsesRequest(t *testing.T, router *Router, body string) (*connectors.TestResponseRecorder, *accesslog.AccessLogContext) {
	t.Helper()
	w := connectors.CreateTestResponseRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	accessCtx := accesslog.NewAccessLogContext("responses-request", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "")
	c.Set(accesslog.AccessLogContextKey, accessCtx)
	router.HandlerFunc()(c)
	return w, accessCtx
}

func TestRouter_HandlerFunc_Responses_AggregatedModelServer(t *testing.T) {
	t.Run("non-streaming", func(t *testing.T) {
		var seen map[string]interface{}
		backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/responses", r.URL.Path)
			raw, _ := io.ReadAll(r.Body)
			assert.NoError(t, json.Unmarshal(raw, &seen))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"resp_1","object":"response","status":"completed","usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`)
		})
		router, store, backend := setupTestRouter(t, backendHandler)
		defer backend.Close()
		backendURL, _ := url.Parse(backend.URL)
		registerResponsesModelServer(t, store, backendURL, "responses-model", "")

		w, accessCtx := doResponsesRequest(t, router, `{"model":"responses-model","input":"hi there","instructions":"be brief"}`)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"id":"resp_1"`)
		assert.Equal(t, "responses-model", seen["model"], "model is not rewritten when ModelServer has no Model override")
		assert.Equal(t, "hi there", seen["input"])
		assert.Equal(t, "be brief", seen["instructions"])
		assert.NotContains(t, seen, "include_usage")
		assert.NotContains(t, seen, "stream_options")
		assert.NotContains(t, seen, "max_tokens")
		assert.Equal(t, 7, accessCtx.OutputTokens, "usage.output_tokens feeds output-token accounting")
	})

	streamingCases := []struct {
		name       string
		terminal   string
		usageJSON  string
		wantOutput int
	}{
		{"response.completed with usage", "response.completed", responsesUsageJSON, 7},
		{"response.incomplete with usage", "response.incomplete", responsesUsageJSON, 7},
		{"response.failed with usage", "response.failed", responsesUsageJSON, 7},
		{"terminal event without usage is not fabricated", "response.completed", "", 0},
	}
	for _, tc := range streamingCases {
		t.Run("streaming/"+tc.name, func(t *testing.T) {
			body := responsesSSE(tc.terminal, tc.usageJSON)
			var seen map[string]interface{}
			backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1/responses", r.URL.Path)
				raw, _ := io.ReadAll(r.Body)
				assert.NoError(t, json.Unmarshal(raw, &seen))
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, body)
			})
			router, store, backend := setupTestRouter(t, backendHandler)
			defer backend.Close()
			backendURL, _ := url.Parse(backend.URL)
			registerResponsesModelServer(t, store, backendURL, "responses-model", "")

			w, accessCtx := doResponsesRequest(t, router, `{"model":"responses-model","input":"hi","stream":true}`)

			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, true, seen["stream"], "streaming flag is forwarded unchanged")
			assert.NotContains(t, seen, "stream_options")
			// SSE forwarded verbatim, no data: [DONE] required or added.
			assert.Equal(t, body, w.Body.String())
			assert.NotContains(t, w.Body.String(), "[DONE]")
			assert.Contains(t, w.Body.String(), "event: "+tc.terminal)
			assert.Equal(t, tc.wantOutput, accessCtx.OutputTokens)
		})
	}
}

func TestRouter_HandlerFunc_Responses_InferencePool(t *testing.T) {
	setup := func(t *testing.T, backendHandler http.Handler) (*Router, *httptest.Server) {
		t.Helper()
		router, store, backend := setupTestRouter(t, backendHandler)
		backendURL, _ := url.Parse(backend.URL)
		backendPort, _ := strconv.Atoi(backendURL.Port())
		pool := &inferencev1.InferencePool{
			ObjectMeta: v1.ObjectMeta{Name: "resp-pool", Namespace: "default"},
			Spec: inferencev1.InferencePoolSpec{
				TargetPorts: []inferencev1.Port{{Number: inferencev1.PortNumber(backendPort)}},
				Selector: inferencev1.LabelSelector{MatchLabels: map[inferencev1.LabelKey]inferencev1.LabelValue{
					"app": "resp-pool",
				}},
				EndpointPickerRef: inferencev1.EndpointPickerRef{Name: "picker"},
			},
		}
		pod := &corev1.Pod{
			ObjectMeta: v1.ObjectMeta{Name: "resp-pool-pod", Namespace: "default", Labels: map[string]string{"app": "resp-pool"}},
			Status:     corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
		}
		pathType := gatewayv1.PathMatchPathPrefix
		prefix := "/v1"
		parentKind := gatewayv1.Kind("Gateway")
		backendGroup := inferencePoolBackendGroup
		backendKind := inferencePoolBackendKind
		route := &gatewayv1.HTTPRoute{
			ObjectMeta: v1.ObjectMeta{Name: "resp-pool-route", Namespace: "default"},
			Spec: gatewayv1.HTTPRouteSpec{
				CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "gw", Kind: &parentKind}}},
				Rules: []gatewayv1.HTTPRouteRule{{
					Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &prefix}}},
					BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
						Group: &backendGroup, Kind: &backendKind, Name: "resp-pool",
					}}}},
				}},
			},
		}
		assert.NoError(t, store.AddOrUpdateInferencePool(pool))
		assert.NoError(t, store.AddOrUpdatePod(pod, nil))
		assert.NoError(t, store.AddOrUpdateHTTPRoute(route))
		return router, backend
	}

	runInferencePoolRequest := func(t *testing.T, router *Router, body string) (*connectors.TestResponseRecorder, *accesslog.AccessLogContext) {
		t.Helper()
		w := connectors.CreateTestResponseRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(GatewayKey, "default/gw")
		accessCtx := accesslog.NewAccessLogContext("resp-pool", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "")
		c.Set(accesslog.AccessLogContextKey, accessCtx)
		router.HandlerFunc()(c)
		return w, accessCtx
	}

	t.Run("non-streaming", func(t *testing.T) {
		var seen map[string]interface{}
		router, backend := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/responses", r.URL.Path)
			raw, _ := io.ReadAll(r.Body)
			assert.NoError(t, json.Unmarshal(raw, &seen))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"resp_1","usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`)
		}))
		defer backend.Close()

		w, accessCtx := runInferencePoolRequest(t, router, `{"model":"pool-model","input":"hi"}`)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"id":"resp_1"`)
		assert.Equal(t, "pool-model", seen["model"], "InferencePool routing does not rewrite the model")
		assert.NotContains(t, seen, "include_usage")
		assert.Equal(t, 7, accessCtx.OutputTokens)
	})

	t.Run("streaming", func(t *testing.T) {
		body := responsesSSE("response.completed", responsesUsageJSON)
		router, backend := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, body)
		}))
		defer backend.Close()

		w, accessCtx := runInferencePoolRequest(t, router, `{"model":"pool-model","input":"hi","stream":true}`)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, body, w.Body.String())
		assert.NotContains(t, w.Body.String(), "[DONE]")
		assert.Equal(t, 7, accessCtx.OutputTokens)
	})
}

// TestRouter_HandlerFunc_Responses_InferencePool_URLRewrite covers the review concern that
// an HTTPRoute URLRewrite filter changes req.URL.Path before the response is parsed, which
// could make a "/v1/responses" request no longer be recognized as Responses API. The backend
// here receives the rewritten path, but the response must still be parsed as Responses (SSE
// forwarded without requiring "data: [DONE]", usage.output_tokens reaching the access log).
func TestRouter_HandlerFunc_Responses_InferencePool_URLRewrite(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := responsesSSE("response.completed", responsesUsageJSON)
	var receivedPath string
	// Built directly rather than via setupTestRouter: its withMetricsEndpoint test
	// wrapper only forwards exact "/v1/chat/completions" or "/v1/responses" paths to
	// the real handler, which would swallow the deliberately-rewritten backend path
	// this test needs to observe.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, body)
	}))
	defer backend.Close()
	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

	backendURL, _ := url.Parse(backend.URL)
	backendPort, _ := strconv.Atoi(backendURL.Port())
	pool := &inferencev1.InferencePool{
		ObjectMeta: v1.ObjectMeta{Name: "resp-pool-rewrite", Namespace: "default"},
		Spec: inferencev1.InferencePoolSpec{
			TargetPorts: []inferencev1.Port{{Number: inferencev1.PortNumber(backendPort)}},
			Selector: inferencev1.LabelSelector{MatchLabels: map[inferencev1.LabelKey]inferencev1.LabelValue{
				"app": "resp-pool-rewrite",
			}},
			EndpointPickerRef: inferencev1.EndpointPickerRef{Name: "picker"},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "resp-pool-rewrite-pod", Namespace: "default", Labels: map[string]string{"app": "resp-pool-rewrite"}},
		Status:     corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
	}
	pathType := gatewayv1.PathMatchPathPrefix
	prefix := "/v1"
	parentKind := gatewayv1.Kind("Gateway")
	backendGroup := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind
	rewriteType := gatewayv1.FullPathHTTPPathModifier
	rewrittenPath := "/backend/rewritten-path"
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "resp-pool-rewrite-route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "gw", Kind: &parentKind}}},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &prefix}}},
				Filters: []gatewayv1.HTTPRouteFilter{{
					Type: gatewayv1.HTTPRouteFilterURLRewrite,
					URLRewrite: &gatewayv1.HTTPURLRewriteFilter{
						Path: &gatewayv1.HTTPPathModifier{Type: rewriteType, ReplaceFullPath: &rewrittenPath},
					},
				}},
				BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
					Group: &backendGroup, Kind: &backendKind, Name: "resp-pool-rewrite",
				}}}},
			}},
		},
	}
	assert.NoError(t, store.AddOrUpdateInferencePool(pool))
	assert.NoError(t, store.AddOrUpdatePod(pod, nil))
	assert.NoError(t, store.AddOrUpdateHTTPRoute(route))

	w := connectors.CreateTestResponseRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"pool-model","input":"hi","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(GatewayKey, "default/gw")
	accessCtx := accesslog.NewAccessLogContext("resp-pool-rewrite", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "")
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	router.HandlerFunc()(c)

	assert.Equal(t, rewrittenPath, receivedPath, "the backend must receive the rewritten path")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, body, w.Body.String(), "Responses SSE is still forwarded verbatim despite the rewritten backend path")
	assert.NotContains(t, w.Body.String(), "[DONE]")
	assert.Equal(t, 7, accessCtx.OutputTokens, "usage.output_tokens must still be parsed as Responses usage")
}

// TestRouter_HandlerFunc_Responses_InferencePool_URLRewrite_CustomPublicPath covers the
// opposite URLRewrite direction from the test above: a custom public path (e.g.
// /llm/v1/responses) rewritten by an HTTPRoute to the canonical upstream path
// "/v1/responses". The original client-facing path alone no longer identifies this as
// a Responses request, so the response parser selection must also recognize the
// rewritten path once it matches "/v1/responses".
func TestRouter_HandlerFunc_Responses_InferencePool_URLRewrite_CustomPublicPath(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := responsesSSE("response.completed", responsesUsageJSON)
	var receivedPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, body)
	}))
	defer backend.Close()
	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

	backendURL, _ := url.Parse(backend.URL)
	backendPort, _ := strconv.Atoi(backendURL.Port())
	pool := &inferencev1.InferencePool{
		ObjectMeta: v1.ObjectMeta{Name: "resp-pool-rewrite-custom", Namespace: "default"},
		Spec: inferencev1.InferencePoolSpec{
			TargetPorts: []inferencev1.Port{{Number: inferencev1.PortNumber(backendPort)}},
			Selector: inferencev1.LabelSelector{MatchLabels: map[inferencev1.LabelKey]inferencev1.LabelValue{
				"app": "resp-pool-rewrite-custom",
			}},
			EndpointPickerRef: inferencev1.EndpointPickerRef{Name: "picker"},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "resp-pool-rewrite-custom-pod", Namespace: "default", Labels: map[string]string{"app": "resp-pool-rewrite-custom"}},
		Status:     corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
	}
	pathType := gatewayv1.PathMatchPathPrefix
	prefix := "/llm/v1"
	parentKind := gatewayv1.Kind("Gateway")
	backendGroup := inferencePoolBackendGroup
	backendKind := inferencePoolBackendKind
	rewriteType := gatewayv1.FullPathHTTPPathModifier
	rewrittenPath := "/v1/responses"
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "resp-pool-rewrite-custom-route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "gw", Kind: &parentKind}}},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &prefix}}},
				Filters: []gatewayv1.HTTPRouteFilter{{
					Type: gatewayv1.HTTPRouteFilterURLRewrite,
					URLRewrite: &gatewayv1.HTTPURLRewriteFilter{
						Path: &gatewayv1.HTTPPathModifier{Type: rewriteType, ReplaceFullPath: &rewrittenPath},
					},
				}},
				BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
					Group: &backendGroup, Kind: &backendKind, Name: "resp-pool-rewrite-custom",
				}}}},
			}},
		},
	}
	assert.NoError(t, store.AddOrUpdateInferencePool(pool))
	assert.NoError(t, store.AddOrUpdatePod(pod, nil))
	assert.NoError(t, store.AddOrUpdateHTTPRoute(route))

	w := connectors.CreateTestResponseRecorder()
	c, _ := gin.CreateTestContext(w)
	// The public path is custom; the HTTPRoute above rewrites it to canonical /v1/responses.
	c.Request, _ = http.NewRequest(http.MethodPost, "/llm/v1/responses", bytes.NewBufferString(`{"model":"pool-model","input":"hi","stream":true}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(GatewayKey, "default/gw")
	accessCtx := accesslog.NewAccessLogContext("resp-pool-rewrite-custom", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "")
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	router.HandlerFunc()(c)

	assert.Equal(t, rewrittenPath, receivedPath, "the backend must receive the rewritten canonical path")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, body, w.Body.String(), "Responses SSE is still forwarded verbatim despite the custom public path")
	assert.NotContains(t, w.Body.String(), "[DONE]")
	assert.Equal(t, 7, accessCtx.OutputTokens, "usage.output_tokens must be parsed as Responses usage "+
		"even though the original public path was custom")
}

func TestRouter_HandlerFunc_Responses_Disaggregated(t *testing.T) {
	setup := func(t *testing.T, backendHandler http.Handler) (*Router, datastore.Store, *httptest.Server) {
		t.Helper()
		router, store, backend := setupTestRouter(t, backendHandler)
		backendURL, _ := url.Parse(backend.URL)
		backendIP := backendURL.Hostname()
		backendPort, _ := strconv.Atoi(backendURL.Port())
		ms := &aiv1alpha1.ModelServer{
			ObjectMeta: v1.ObjectMeta{Name: "resp-pd-ms", Namespace: "default"},
			Spec: aiv1alpha1.ModelServerSpec{
				Model:           func(s string) *string { return &s }("backend-model"),
				WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
				InferenceEngine: "vLLM",
				WorkloadSelector: &aiv1alpha1.WorkloadSelector{PDGroup: &aiv1alpha1.PDGroup{
					GroupKey:      "group",
					DecodeLabels:  map[string]string{"app": "decode"},
					PrefillLabels: map[string]string{"app": "prefill"},
				}},
			},
		}
		decodePod := &corev1.Pod{
			ObjectMeta: v1.ObjectMeta{Name: "resp-decode", Namespace: "default", Labels: map[string]string{"app": "decode", "group": "g"}},
			Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
		}
		prefillPod := &corev1.Pod{
			ObjectMeta: v1.ObjectMeta{Name: "resp-prefill", Namespace: "default", Labels: map[string]string{"app": "prefill", "group": "g"}},
			Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
		}
		mr := &aiv1alpha1.ModelRoute{
			ObjectMeta: v1.ObjectMeta{Name: "resp-pd-mr", Namespace: "default"},
			Spec: aiv1alpha1.ModelRouteSpec{
				ModelName: "responses-pd-model",
				Rules:     []*aiv1alpha1.Rule{{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "resp-pd-ms"}}}},
			},
		}
		store.AddOrUpdateModelServer(ms, sets.New(
			types.NamespacedName{Name: "resp-decode", Namespace: "default"},
			types.NamespacedName{Name: "resp-prefill", Namespace: "default"},
		))
		store.AddOrUpdatePod(decodePod, []*aiv1alpha1.ModelServer{ms})
		store.AddOrUpdatePod(prefillPod, []*aiv1alpha1.ModelServer{ms})
		store.AddOrUpdateModelRoute(mr)
		return router, store, backend
	}

	t.Run("streaming", func(t *testing.T) {
		var prefill, decode map[string]interface{}
		decodeSSE := responsesSSE("response.completed", responsesUsageJSON)
		router, _, backend := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/responses", r.URL.Path)
			raw, _ := io.ReadAll(r.Body)
			var body map[string]interface{}
			assert.NoError(t, json.Unmarshal(raw, &body))
			if body["max_output_tokens"] == float64(1) {
				prefill = body
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"prefill"}`)
				return
			}
			decode = body
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, decodeSSE)
		}))
		defer backend.Close()

		before := outputTokenMetricValue(t, router, "responses-pd-model", "/v1/responses")

		w := connectors.CreateTestResponseRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"responses-pd-model","input":"hi","stream":true}`))
		c.Request.Header.Set("Content-Type", "application/json")
		accessCtx := accesslog.NewAccessLogContext("responses-pd-request", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "")
		c.Set(accesslog.AccessLogContextKey, accessCtx)
		router.HandlerFunc()(c)

		assert.Equal(t, http.StatusOK, w.Code)
		// prefill: protocol-correct one-token cap, no Chat Completions fields.
		assert.Equal(t, float64(1), prefill["max_output_tokens"])
		assert.NotContains(t, prefill, "max_tokens")
		assert.NotContains(t, prefill, "max_completion_tokens")
		assert.NotContains(t, prefill, "stream")
		assert.NotContains(t, prefill, "stream_options")
		assert.Equal(t, "backend-model", prefill["model"])
		// decode: no Chat Completions usage fields, opaque input preserved.
		assert.NotContains(t, decode, "include_usage")
		assert.NotContains(t, decode, "stream_options")
		assert.Equal(t, "hi", decode["input"])
		assert.Equal(t, "backend-model", decode["model"])
		// client-visible SSE forwarded verbatim.
		assert.Equal(t, decodeSSE, w.Body.String())
		assert.NotContains(t, w.Body.String(), "[DONE]")
		// output_tokens from the terminal event reaches decoder output-token accounting.
		assert.Equal(t, float64(7), outputTokenMetricValue(t, router, "responses-pd-model", "/v1/responses")-before)
	})

	t.Run("non-streaming", func(t *testing.T) {
		var prefill, decode map[string]interface{}
		router, _, backend := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]interface{}
			assert.NoError(t, json.Unmarshal(raw, &body))
			w.Header().Set("Content-Type", "application/json")
			if body["max_output_tokens"] == float64(1) {
				prefill = body
				fmt.Fprint(w, `{"id":"prefill"}`)
				return
			}
			decode = body
			fmt.Fprint(w, `{"id":"resp_1","usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`)
		}))
		defer backend.Close()

		before := outputTokenMetricValue(t, router, "responses-pd-model", "/v1/responses")
		w, _ := doResponsesRequest(t, router, `{"model":"responses-pd-model","input":"hi","max_output_tokens":64}`)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"id":"resp_1"`)
		assert.Equal(t, float64(1), prefill["max_output_tokens"])
		assert.NotContains(t, prefill, "max_tokens")
		assert.NotContains(t, decode, "include_usage")
		assert.Equal(t, float64(64), decode["max_output_tokens"], "decode keeps the client's output cap")
		assert.Equal(t, float64(7), outputTokenMetricValue(t, router, "responses-pd-model", "/v1/responses")-before)
	})
}

func TestRouter_HandlerFunc_Responses_ModelRewrite(t *testing.T) {
	var seen map[string]interface{}
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		assert.NoError(t, json.Unmarshal(raw, &seen))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp_1","usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`)
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()
	backendURL, _ := url.Parse(backend.URL)
	registerResponsesModelServer(t, store, backendURL, "responses-model", "backend-model")

	body := `{"model":"responses-model","input":"hi","instructions":"brief","previous_response_id":"resp_prev","tools":[{"type":"web_search"}]}`
	w, accessCtx := doResponsesRequest(t, router, body)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "backend-model", seen["model"], "model is rewritten to the ModelServer's Model")
	assert.Equal(t, "hi", seen["input"])
	assert.Equal(t, "brief", seen["instructions"])
	assert.Equal(t, "resp_prev", seen["previous_response_id"])
	assert.Equal(t, []interface{}{map[string]interface{}{"type": "web_search"}}, seen["tools"])
	assert.NotContains(t, seen, "include_usage")
	assert.NotContains(t, seen, "stream_options")
	assert.NotContains(t, seen, "max_tokens")
	assert.Equal(t, 7, accessCtx.OutputTokens)
}

func TestRouter_HandlerFunc_Responses_PreservesOpaqueFields(t *testing.T) {
	reqBody := `{"model":"responses-model","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],` +
		`"instructions":"be brief","previous_response_id":"resp_prev",` +
		`"tools":[{"type":"function","name":"lookup"}],"metadata":{"trace":"abc"},` +
		`"reasoning":{"effort":"high"}}`

	var rawSeen []byte
	var seen map[string]interface{}
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawSeen, _ = io.ReadAll(r.Body)
		assert.NoError(t, json.Unmarshal(rawSeen, &seen))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp_1","usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`)
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()
	backendURL, _ := url.Parse(backend.URL)
	registerResponsesModelServer(t, store, backendURL, "responses-model", "") // no rewrite

	w, _ := doResponsesRequest(t, router, reqBody)

	assert.Equal(t, http.StatusOK, w.Code)
	// No model rewrite -> all fields preserved (key order may differ after re-marshalling).
	assert.JSONEq(t, reqBody, string(rawSeen))
	// Representative Responses fields survive and are not converted to Chat Completions fields.
	assert.Contains(t, seen, "input")
	assert.Equal(t, "be brief", seen["instructions"])
	assert.Equal(t, "resp_prev", seen["previous_response_id"])
	assert.Contains(t, seen, "tools")
	assert.Equal(t, map[string]interface{}{"trace": "abc"}, seen["metadata"])
	assert.Equal(t, map[string]interface{}{"effort": "high"}, seen["reasoning"])
	for _, cc := range []string{"stream_options", "include_usage", "max_tokens", "max_completion_tokens", "messages"} {
		assert.NotContains(t, seen, cc)
	}
}

func TestRouter_HandlerFunc_ModelNotFound(t *testing.T) {
	router, _, backend := setupTestRouter(t, nil)
	defer backend.Close()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	reqBody := `{"model": "non-existent-model", "prompt": "hello"}`
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "route not found")
}

func countMetricsWithModelPrefix(t *testing.T, prefix string) int {
	t.Helper()

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	count := 0
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == metrics.LabelModel && strings.HasPrefix(label.GetValue(), prefix) {
					count++
				}
			}
		}
	}
	return count
}

func requestCounterValue(t *testing.T, router *Router, model, path, statusCode, errorType string) float64 {
	t.Helper()

	metricsCh := make(chan prometheus.Metric)
	go func() {
		router.metrics.RequestsTotal.Collect(metricsCh)
		close(metricsCh)
	}()

	var value float64
	for collected := range metricsCh {
		metric := &dto.Metric{}
		if err := collected.Write(metric); err != nil {
			t.Fatalf("Write: %v", err)
		}
		labels := make(map[string]string, len(metric.Label))
		for _, label := range metric.Label {
			labels[label.GetName()] = label.GetValue()
		}
		if labels[metrics.LabelModel] == model &&
			labels[metrics.LabelPath] == path &&
			labels[metrics.LabelStatusCode] == statusCode &&
			labels[metrics.LabelErrorType] == errorType {
			value += metric.GetCounter().GetValue()
		}
	}
	return value
}

func TestRequestFinishReason(t *testing.T) {
	tests := []struct {
		name           string
		status         int
		explicitReason string
		expectedReason string
	}{
		{
			name:           "successful response",
			status:         http.StatusOK,
			expectedReason: successfulRequestFinishReason,
		},
		{
			name:           "unclassified error response",
			status:         http.StatusServiceUnavailable,
			expectedReason: failedRequestFinishReason,
		},
		{
			name:           "explicit reason takes precedence",
			status:         http.StatusServiceUnavailable,
			explicitReason: "pod_discovery",
			expectedReason: "pod_discovery",
		},
		{
			name:           "client cancellation",
			status:         clientCancelledStatusCode,
			explicitReason: clientCancelledFinishReason,
			expectedReason: clientCancelledFinishReason,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Status(tt.status)
			if tt.explicitReason != "" {
				c.Set("finishReason", tt.explicitReason)
			}

			assert.Equal(t, tt.expectedReason, requestFinishReason(c))
		})
	}
}

func TestRouter_HandlerFunc_UnknownModelMetricsUseBoundedLabel(t *testing.T) {
	router, _, backend := setupTestRouter(t, nil)
	defer backend.Close()

	prefix := "cardinality-proof-test-"
	requestsBefore := requestCounterValue(t, router, metrics.UnknownModel, "/v1/chat/completions", "404", "route_not_found")

	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		reqBody := fmt.Sprintf(`{"model":"%s%d","prompt":"hello"}`, prefix, i)
		c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
		c.Request.Header.Set("Content-Type", "application/json")

		router.HandlerFunc()(c)

		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "route not found")
	}

	assert.Equal(t, 0, countMetricsWithModelPrefix(t, prefix))
	assert.Equal(t, float64(3), requestCounterValue(t, router, metrics.UnknownModel, "/v1/chat/completions", "404", "route_not_found")-requestsBefore)
}

func TestRouter_HandlerFunc_BackendUnavailable(t *testing.T) {
	tests := []struct {
		name             string
		addModelServer   bool
		addPod           bool
		expectedStatus   int
		expectedResponse string
		expectedReason   string
	}{
		{
			name:             "missing model server remains not found",
			expectedStatus:   http.StatusNotFound,
			expectedResponse: "can't find model server",
			expectedReason:   "pod_discovery",
		},
		{
			name:             "model server without pods is unavailable",
			addModelServer:   true,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedResponse: "no available pods for model server",
			expectedReason:   "pod_discovery",
		},
		{
			name:             "all backend requests fail",
			addModelServer:   true,
			addPod:           true,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedResponse: "upstream unavailable",
			expectedReason:   "proxy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backendHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, "upstream unavailable")
			})
			router, store, backend := setupTestRouter(t, backendHandler)
			defer backend.Close()

			backendURL, err := url.Parse(backend.URL)
			assert.NoError(t, err)
			backendPort, err := strconv.Atoi(backendURL.Port())
			assert.NoError(t, err)

			modelServer := &aiv1alpha1.ModelServer{
				ObjectMeta: v1.ObjectMeta{Name: "ms-unavailable", Namespace: "default"},
				Spec: aiv1alpha1.ModelServerSpec{
					Model:        func(s string) *string { return &s }("base-model"),
					WorkloadPort: aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
				},
			}
			modelRoute := &aiv1alpha1.ModelRoute{
				ObjectMeta: v1.ObjectMeta{Name: "mr-unavailable", Namespace: "default"},
				Spec: aiv1alpha1.ModelRouteSpec{
					ModelName: "unavailable-model",
					Rules: []*aiv1alpha1.Rule{
						{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: modelServer.Name}}},
					},
				},
			}

			if tt.addModelServer {
				podNames := sets.New[types.NamespacedName]()
				var pod *corev1.Pod
				if tt.addPod {
					podName := types.NamespacedName{Name: "pod-unavailable", Namespace: "default"}
					podNames.Insert(podName)
					pod = &corev1.Pod{
						ObjectMeta: v1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace},
						Status:     corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
					}
				}
				store.AddOrUpdateModelServer(modelServer, podNames)
				if pod != nil {
					store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{modelServer})
				}
			}
			store.AddOrUpdateModelRoute(modelRoute)

			requestsBefore := requestCounterValue(
				t, router, "unavailable-model", "/v1/chat/completions",
				strconv.Itoa(tt.expectedStatus), tt.expectedReason,
			)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			requestBody := `{"model":"unavailable-model","prompt":"hello"}`
			c.Request, err = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(requestBody))
			assert.NoError(t, err)
			c.Request.Header.Set("Content-Type", "application/json")

			router.HandlerFunc()(c)

			assert.Equal(t, tt.expectedStatus, w.Code)
			assert.Contains(t, w.Body.String(), tt.expectedResponse)
			assert.Equal(t, float64(1), requestCounterValue(
				t, router, "unavailable-model", "/v1/chat/completions",
				strconv.Itoa(tt.expectedStatus), tt.expectedReason,
			)-requestsBefore)
		})
	}
}

func TestRouter_HandlerFunc_InferencePoolPodDiscovery(t *testing.T) {
	tests := []struct {
		name             string
		matchLabels      map[inferencev1.LabelKey]inferencev1.LabelValue
		deleteDuringRead bool
		expectedStatus   int
		expectedResponse string
		expectedReason   string
	}{
		{
			name: "no matching pods is unavailable",
			matchLabels: map[inferencev1.LabelKey]inferencev1.LabelValue{
				"app": "missing",
			},
			expectedStatus:   http.StatusServiceUnavailable,
			expectedResponse: "no available pods for inference pool",
			expectedReason:   "pod_discovery",
		},
		{
			name: "invalid selector is an internal error",
			matchLabels: map[inferencev1.LabelKey]inferencev1.LabelValue{
				"invalid key": "value",
			},
			expectedStatus:   http.StatusInternalServerError,
			expectedResponse: "failed to get pods for inference pool",
			expectedReason:   "pod_discovery",
		},
		{
			name:             "pool deleted during pod lookup is not found",
			deleteDuringRead: true,
			expectedStatus:   http.StatusNotFound,
			expectedResponse: "can't find inference pool",
			expectedReason:   "inference_pool_discovery",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router, store, backend := setupTestRouter(t, nil)
			defer backend.Close()

			pathType := gatewayv1.PathMatchPathPrefix
			pathValue := "/"
			gatewayKind := gatewayv1.Kind("Gateway")
			poolGroup := inferencePoolBackendGroup
			poolKind := inferencePoolBackendKind
			httpRoute := &gatewayv1.HTTPRoute{
				ObjectMeta: v1.ObjectMeta{Name: "route-unavailable", Namespace: "default"},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{{Name: "gw", Kind: &gatewayKind}},
					},
					Rules: []gatewayv1.HTTPRouteRule{{
						Matches: []gatewayv1.HTTPRouteMatch{{
							Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &pathValue},
						}},
						BackendRefs: []gatewayv1.HTTPBackendRef{{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: &poolGroup,
									Kind:  &poolKind,
									Name:  "pool-unavailable",
								},
							},
						}},
					}},
				},
			}
			inferencePool := &inferencev1.InferencePool{
				ObjectMeta: v1.ObjectMeta{Name: "pool-unavailable", Namespace: "default"},
				Spec: inferencev1.InferencePoolSpec{
					Selector: inferencev1.LabelSelector{MatchLabels: tt.matchLabels},
				},
			}
			assert.NoError(t, store.AddOrUpdateHTTPRoute(httpRoute))
			assert.NoError(t, store.AddOrUpdateInferencePool(inferencePool))
			if tt.deleteDuringRead {
				router.store = &inferencePoolDeletedStore{
					Store:         store,
					inferencePool: inferencePool,
				}
			}

			requestsBefore := requestCounterValue(
				t, router, metrics.UnknownModel, "/",
				strconv.Itoa(tt.expectedStatus), tt.expectedReason,
			)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set(GatewayKey, "default/gw")
			requestBody := `{"model":"inference-model","prompt":"hello"}`
			var err error
			c.Request, err = http.NewRequest(http.MethodPost, "/custom", bytes.NewBufferString(requestBody))
			assert.NoError(t, err)
			c.Request.Header.Set("Content-Type", "application/json")

			router.HandlerFunc()(c)

			assert.Equal(t, tt.expectedStatus, w.Code)
			assert.Contains(t, w.Body.String(), tt.expectedResponse)
			assert.Equal(t, float64(1), requestCounterValue(
				t, router, metrics.UnknownModel, "/",
				strconv.Itoa(tt.expectedStatus), tt.expectedReason,
			)-requestsBefore)
		})
	}
}

func TestRouter_HandlerFunc_AllZeroHTTPRouteBackendWeights(t *testing.T) {
	router, store, backend := setupTestRouter(t, nil)
	defer backend.Close()

	pathType := gatewayv1.PathMatchPathPrefix
	pathValue := "/"
	gatewayKind := gatewayv1.Kind("Gateway")
	poolGroup := inferencePoolBackendGroup
	poolKind := inferencePoolBackendKind
	zero := int32(0)
	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: v1.ObjectMeta{Name: "route-all-zero", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{Name: "gw", Kind: &gatewayKind}},
			},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches: []gatewayv1.HTTPRouteMatch{{
					Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &pathValue},
				}},
				BackendRefs: []gatewayv1.HTTPBackendRef{{
					BackendRef: gatewayv1.BackendRef{
						BackendObjectReference: gatewayv1.BackendObjectReference{
							Group: &poolGroup,
							Kind:  &poolKind,
							Name:  "pool-zero",
						},
						Weight: &zero,
					},
				}},
			}},
		},
	}
	assert.NoError(t, store.AddOrUpdateHTTPRoute(httpRoute))

	requestsBefore := requestCounterValue(
		t, router, metrics.UnknownModel, "/", "503", "inference_pool_selection",
	)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set(GatewayKey, "default/gw")
	var err error
	c.Request, err = http.NewRequest(http.MethodPost, "/custom", bytes.NewBufferString(`{"model":"inference-model","prompt":"hello"}`))
	assert.NoError(t, err)
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "matched HTTPRoute default/route-all-zero has no eligible InferencePool backend")
	assert.NotContains(t, w.Body.String(), "route not found")
	assert.Equal(t, float64(1), requestCounterValue(
		t, router, metrics.UnknownModel, "/", "503", "inference_pool_selection",
	)-requestsBefore)
}

func TestRouter_GetPodsAndServer_ModelServerDeletedDuringPodLookup(t *testing.T) {
	modelServerName := types.NamespacedName{Name: "deleted", Namespace: "default"}
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: modelServerName.Name, Namespace: modelServerName.Namespace},
	}
	router := &Router{store: &modelServerDeletedStore{
		Store:       datastore.New(),
		modelServer: modelServer,
	}}

	pods, foundModelServer, err := router.getPodsAndServer(modelServerName)

	assert.Error(t, err)
	assert.Nil(t, pods)
	assert.Nil(t, foundModelServer)
}

func TestRouter_HandlerFunc_ScheduleFailure(t *testing.T) {
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This should not be called
		t.Error("backend should not be called on schedule failure")
	})
	router, store, backend := setupTestRouter(t, backendHandler)
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	// 2. Populate store
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:        func(s string) *string { return &s }("test-model-base"),
			WorkloadPort: aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "test-model",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ModelServerName: "ms-1"},
					},
				},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(types.NamespacedName{Name: "pod-1", Namespace: "default"}))
	store.AddOrUpdatePod(pod1, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	podInfo := store.GetPodInfo(types.NamespacedName{Name: "pod-1", Namespace: "default"})
	assert.NotNil(t, podInfo)
	podInfo.RequestWaitingNum = 20 // default max is 10, so this should be filtered out

	// 3. Create request
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	reqBody := `{"model": "test-model", "prompt": "hello"}`
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	// 4. Execute handler
	router.HandlerFunc()(c)

	// 5. Assertions: every pod is saturated, which is a capacity problem on the
	// server side, so the client gets a retryable 503 rather than a 400.
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "can't schedule to target pod")
}

func TestParseModelRequestValidatesModelName(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name:    "valid model",
			body:    `{"model": "test-model", "prompt": "hello"}`,
			wantErr: false,
		},
		{
			name:    "missing model",
			body:    `{"prompt": "hello"}`,
			wantErr: true,
		},
		{
			name:    "non-string model",
			body:    `{"model": 123, "prompt": "hello"}`,
			wantErr: true,
		},
		{
			name:    "empty model",
			body:    `{"model": "", "prompt": "hello"}`,
			wantErr: true,
		},
		{
			name:    "whitespace model",
			body:    `{"model": "  ", "prompt": "hello"}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(tt.body))

			got, err := ParseModelRequest(c)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, got)
				assert.Equal(t, http.StatusNotFound, w.Code)
				assert.Contains(t, w.Body.String(), "model not found")
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, "test-model", got["model"])
		})
	}
}

func TestParseModelRequestReturnsReadableJSONError(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":`))

	modelRequest, err := ParseModelRequest(c)

	assert.Error(t, err)
	assert.Nil(t, modelRequest)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "unexpected EOF")
}

func TestParseModelRequestAllowsOnlyOneJSONValue(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantErr    bool
		wantStatus int
	}{
		{
			name: "trailing whitespace",
			body: "{\"model\":\"test-model\"} \n\t",
		},
		{
			name:       "second JSON value",
			body:       `{"model":"test-model"}{"extra":true}`,
			wantErr:    true,
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(tt.body))

			modelRequest, err := ParseModelRequest(c)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, modelRequest)
				assert.Equal(t, tt.wantStatus, w.Code)
				assert.Contains(t, w.Body.String(), "invalid request body")
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, "test-model", modelRequest["model"])
		})
	}
}

func TestAccessLogConfigurationFromEnv(t *testing.T) {
	// Save original environment variables
	originalEnabled := os.Getenv("ACCESS_LOG_ENABLED")
	originalFormat := os.Getenv("ACCESS_LOG_FORMAT")
	originalOutput := os.Getenv("ACCESS_LOG_OUTPUT")

	// Clean up after test
	defer func() {
		os.Setenv("ACCESS_LOG_ENABLED", originalEnabled)
		os.Setenv("ACCESS_LOG_FORMAT", originalFormat)
		os.Setenv("ACCESS_LOG_OUTPUT", originalOutput)
	}()

	tests := []struct {
		name            string
		envEnabled      string
		envFormat       string
		envOutput       string
		expectedEnabled bool
		expectedFormat  accesslog.LogFormat
		expectedOutput  string
	}{
		{
			name:            "default configuration",
			envEnabled:      "",
			envFormat:       "",
			envOutput:       "",
			expectedEnabled: true,
			expectedFormat:  accesslog.FormatText,
			expectedOutput:  "stdout",
		},
		{
			name:            "JSON format configuration",
			envEnabled:      "true",
			envFormat:       "json",
			envOutput:       "stdout",
			expectedEnabled: true,
			expectedFormat:  accesslog.FormatJSON,
			expectedOutput:  "stdout",
		},
		{
			name:            "text format with file output",
			envEnabled:      "true",
			envFormat:       "text",
			envOutput:       "/tmp/access.log",
			expectedEnabled: true,
			expectedFormat:  accesslog.FormatText,
			expectedOutput:  "/tmp/access.log",
		},
		{
			name:            "disabled access log",
			envEnabled:      "false",
			envFormat:       "json",
			envOutput:       "stdout",
			expectedEnabled: false,
			expectedFormat:  accesslog.FormatJSON,
			expectedOutput:  "stdout",
		},
		{
			name:            "stderr output",
			envEnabled:      "true",
			envFormat:       "text",
			envOutput:       "stderr",
			expectedEnabled: true,
			expectedFormat:  accesslog.FormatText,
			expectedOutput:  "stderr",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Handle file output case - create a temporary file
			envOutput := tt.envOutput
			var tempFile *os.File
			if tt.envOutput == "/tmp/access.log" {
				var err error
				tempFile, err = os.CreateTemp("", "access_log_test_*.log")
				assert.NoError(t, err)
				envOutput = tempFile.Name()
				defer func() {
					tempFile.Close()
					os.Remove(tempFile.Name())
				}()
			}

			// Set environment variables
			os.Setenv("ACCESS_LOG_ENABLED", tt.envEnabled)
			os.Setenv("ACCESS_LOG_FORMAT", tt.envFormat)
			os.Setenv("ACCESS_LOG_OUTPUT", envOutput)

			// Create access log configuration (simulating the logic in NewRouter)
			accessLogConfig := &accesslog.AccessLoggerConfig{
				Enabled: true,
				Format:  accesslog.FormatText,
				Output:  "stdout",
			}

			// Apply environment variable overrides
			if enabled := os.Getenv("ACCESS_LOG_ENABLED"); enabled != "" {
				if enabledBool, err := parseBool(enabled); err == nil {
					accessLogConfig.Enabled = enabledBool
				}
			}

			if format := os.Getenv("ACCESS_LOG_FORMAT"); format != "" {
				if format == "json" {
					accessLogConfig.Format = accesslog.FormatJSON
				} else if format == "text" {
					accessLogConfig.Format = accesslog.FormatText
				}
			}

			if output := os.Getenv("ACCESS_LOG_OUTPUT"); output != "" {
				accessLogConfig.Output = output
			}

			// Verify configuration
			assert.Equal(t, tt.expectedEnabled, accessLogConfig.Enabled)
			assert.Equal(t, tt.expectedFormat, accessLogConfig.Format)
			// For file output, we check that the config output matches the actual temp file path
			if tt.envOutput == "/tmp/access.log" {
				assert.Equal(t, envOutput, accessLogConfig.Output)
			} else {
				assert.Equal(t, tt.expectedOutput, accessLogConfig.Output)
			}

			// Test that logger can be created with this configuration
			logger, err := accesslog.NewAccessLogger(accessLogConfig)
			assert.NoError(t, err)
			assert.NotNil(t, logger)

			// Clean up
			logger.Close()
		})
	}
}

// TestProxy_RetryBodyNotDrained verifies that when the first pod returns a non-2xx
// response, the retry attempt to the next pod carries the full request body.
// Before the fix, transport.RoundTrip drained the body on the first attempt, so
// every subsequent pod received an empty POST body.
func TestProxy_RetryBodyNotDrained(t *testing.T) {
	var receivedBodies []string

	// Single backend: returns 503 on the first call, 200 on the second.
	// Both pods in the test point to this same server so we can observe both attempts.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "")
			return
		}
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		receivedBodies = append(receivedBodies, string(body))
		if len(receivedBodies) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"retry-ok"}`)
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-retry", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("base-model"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-retry-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-retry-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-retry", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "retry-model",
			Rules: []*aiv1alpha1.Rule{
				{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-retry"}}},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(
		types.NamespacedName{Name: "pod-retry-1", Namespace: "default"},
		types.NamespacedName{Name: "pod-retry-2", Namespace: "default"},
	))
	store.AddOrUpdatePod(pod1, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdatePod(pod2, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	// Give pod-2 an in-flight request so least-request scores pod-1 higher and
	// it is always BestPods[0]. This guarantees the 503 is hit on pod-1 first,
	// forcing a retry to pod-2.
	store.IncrPodOnFlightRequests(datastore.OnFlightPodOf(pod2))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	reqBody := `{"model": "retry-model", "prompt": "test prompt for retry path"}`
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")
	accessCtx := accesslog.NewAccessLogContext("retry-request", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "retry-model")
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)
	if assert.Len(t, receivedBodies, 2, "expected exactly 2 backend attempts (first 503, then retry)") {
		// The router rewrites model name to the ModelServer's base model before dispatch,
		// so check for the prompt which passes through unchanged.
		assert.Contains(t, receivedBodies[0], "test prompt for retry path", "first attempt body was missing")
		// Regression assertion: before the fix, transport.RoundTrip drained the body on the
		// first attempt, so this would be an empty string.
		assert.Contains(t, receivedBodies[1], "test prompt for retry path", "retry attempt sent empty body (body reuse regression)")
	}
	assert.Equal(t, metrics.BackendTypeModelServer, accessCtx.BackendType)
	assert.Equal(t, "default/ms-retry", accessCtx.BackendName)
	assert.Equal(t, "base-model", accessCtx.UpstreamModel)
	assert.Equal(t, 2, accessCtx.UpstreamAttempts)
	assert.Equal(t, http.StatusOK, accessCtx.UpstreamStatusCode)
	assert.Equal(t, "pod-retry-2", accessCtx.SelectedPod, "selected_pod must name the pod that served the retry")
	assert.Empty(t, accessCtx.SelectedPrefillPod)
}

type cancellationRetryRoundTripper func(*http.Request) (*http.Response, error)

func (f cancellationRetryRoundTripper) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	return f(req)
}

type countingPodFlightAccountingStore struct {
	datastore.Store
	incrCalls atomic.Int32
	decrCalls atomic.Int32
}

func (s *countingPodFlightAccountingStore) IncrPodOnFlightRequests(datastore.OnFlightPod) {
	s.incrCalls.Add(1)
}

func (s *countingPodFlightAccountingStore) DecrPodOnFlightRequests(datastore.OnFlightPod) {
	s.decrCalls.Add(1)
}

type noOpPodFlightAccountingStore struct {
	datastore.Store
}

func newCancellationTestPods() (*datastore.PodInfo, *datastore.PodInfo) {
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.2"},
	}

	return &datastore.PodInfo{Pod: pod1}, &datastore.PodInfo{Pod: pod2}
}

func newCancellationTestRequest(
	t *testing.T,
	requestCtx context.Context,
	target string,
) (*gin.Context, *httptest.ResponseRecorder, *http.Request) {
	t.Helper()

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		target,
		bytes.NewBufferString(`{"model":"test-model"}`),
	)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	return c, w, req
}

// TestProxy_AccessLogReportsLastAttempt verifies that the access log reports
// the pod and upstream status of the last attempt only, so the status of a
// failed attempt is never attributed to the pod tried after it.
func TestProxy_AccessLogReportsLastAttempt(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstreamResponse := func(status int) func(*http.Request) (*http.Response, error) {
		return func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"status":%d}`, status))),
				Request:    req,
			}, nil
		}
	}
	connectionRefused := func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("connection refused")
	}

	tests := []struct {
		name string
		// attempts holds the upstream behavior of pod-1 and pod-2, in order.
		attempts         []func(*http.Request) (*http.Response, error)
		wantClientStatus int
		wantUpstream     int
	}{
		{
			name:             "status then connection error",
			attempts:         []func(*http.Request) (*http.Response, error){upstreamResponse(http.StatusServiceUnavailable), connectionRefused},
			wantClientStatus: http.StatusServiceUnavailable,
			wantUpstream:     0,
		},
		{
			name:             "connection error then success",
			attempts:         []func(*http.Request) (*http.Response, error){connectionRefused, upstreamResponse(http.StatusOK)},
			wantClientStatus: http.StatusOK,
			wantUpstream:     http.StatusOK,
		},
		{
			name:             "status then another status",
			attempts:         []func(*http.Request) (*http.Response, error){upstreamResponse(http.StatusServiceUnavailable), upstreamResponse(http.StatusInternalServerError)},
			wantClientStatus: http.StatusInternalServerError,
			wantUpstream:     http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := NewRouter(datastore.New(), "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
			ctx := &framework.Context{
				BestPods: []*datastore.PodInfo{
					{Pod: &corev1.Pod{ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"}, Status: corev1.PodStatus{PodIP: "10.0.0.1"}}},
					{Pod: &corev1.Pod{ObjectMeta: v1.ObjectMeta{Name: "pod-2", Namespace: "default"}, Status: corev1.PodStatus{PodIP: "10.0.0.2"}}},
				},
			}

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"test-model"}`))
			accessCtx := accesslog.NewAccessLogContext("last-attempt", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "test-model")
			c.Set(accesslog.AccessLogContextKey, accessCtx)

			var calls atomic.Int32
			rt := cancellationRetryRoundTripper(func(req *http.Request) (*http.Response, error) {
				return tt.attempts[calls.Add(1)-1](req)
			})

			_ = router.proxy(c, c.Request, ctx, false, 8000, 2*time.Second, rt, nil)
			c.Writer.WriteHeaderNow()

			assert.Equal(t, int32(2), calls.Load())
			assert.Equal(t, tt.wantClientStatus, w.Code)
			assert.Equal(t, "pod-2", accessCtx.SelectedPod)
			assert.Equal(t, 2, accessCtx.UpstreamAttempts)
			assert.Equal(t, tt.wantUpstream, accessCtx.UpstreamStatusCode)
		})
	}
}

func TestRouter_Proxy_DoesNotRetryAfterClientCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	flightStore := &countingPodFlightAccountingStore{
		Store: store,
	}
	router.store = flightStore

	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}

	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.2"},
	}

	ctx := &framework.Context{
		BestPods: []*datastore.PodInfo{
			{Pod: pod1},
			{Pod: pod2},
		},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		"http://router/v1/chat/completions",
		bytes.NewBufferString(`{"model":"test-model"}`),
	)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	var attempts atomic.Int32
	var activeContextRequests atomic.Int32

	rt := cancellationRetryRoundTripper(
		func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			if err := req.Context().Err(); err != nil {
				return nil, err
			}

			activeContextRequests.Add(1)
			cancelRequest()
			return nil, req.Context().Err()
		},
	)

	err = router.proxy(
		c,
		req,
		ctx,
		false,
		8000,
		2*time.Second,
		rt,
		nil,
	)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), attempts.Load())
	assert.Equal(t, int32(1), activeContextRequests.Load())
	assert.Equal(t, int32(1), flightStore.incrCalls.Load())
	assert.Equal(t, int32(1), flightStore.decrCalls.Load())
	assert.Empty(t, w.Body.String())
}

func TestRouter_Proxy_RetriesWhenUpstreamReturnsContextCanceled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	flightStore := &countingPodFlightAccountingStore{
		Store: store,
	}
	router.store = flightStore

	info1, info2 := newCancellationTestPods()

	ctx := &framework.Context{
		BestPods: []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"http://router/v1/chat/completions",
	)

	var attempts atomic.Int32
	var activeContextRequests atomic.Int32

	rt := cancellationRetryRoundTripper(
		func(req *http.Request) (*http.Response, error) {
			attempt := attempts.Add(1)

			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			activeContextRequests.Add(1)

			if attempt == 1 {
				return nil, context.Canceled
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewBufferString(`{"id":"retry-ok"}`)),
				Request:    req,
			}, nil
		},
	)

	err := router.proxy(
		c,
		req,
		ctx,
		false,
		8000,
		2*time.Second,
		rt,
		nil,
	)

	require.NoError(t, err)
	assert.Equal(t, int32(2), attempts.Load())
	assert.Equal(t, int32(2), activeContextRequests.Load())
	assert.Equal(t, int32(2), flightStore.incrCalls.Load())
	assert.Equal(t, int32(2), flightStore.decrCalls.Load())
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "retry-ok")
	assert.NoError(t, requestCtx.Err())
}

func TestRouter_Proxy_RetriesAfterUpstreamTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	flightStore := &countingPodFlightAccountingStore{Store: store}
	router.store = flightStore

	info1, info2 := newCancellationTestPods()

	ctx := &framework.Context{
		BestPods: []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"http://router/v1/chat/completions",
	)

	var attempts atomic.Int32
	var activeContextRequests atomic.Int32

	rt := cancellationRetryRoundTripper(
		func(req *http.Request) (*http.Response, error) {
			attempt := attempts.Add(1)

			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			activeContextRequests.Add(1)

			if attempt == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewBufferString(`{"id":"retry-ok"}`)),
				Request:    req,
			}, nil
		},
	)

	err := router.proxy(
		c,
		req,
		ctx,
		false,
		8000,
		100*time.Millisecond,
		rt,
		nil,
	)

	require.NoError(t, err)
	assert.Equal(t, int32(2), attempts.Load())
	assert.Equal(t, int32(2), activeContextRequests.Load())
	assert.Equal(t, int32(2), flightStore.incrCalls.Load())
	assert.Equal(t, int32(2), flightStore.decrCalls.Load())
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "retry-ok")
	assert.NoError(t, requestCtx.Err())
}

func TestRouter_Proxy_DoesNotAttemptWhenClientAlreadyCancelled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	flightStore := &countingPodFlightAccountingStore{Store: store}
	router.store = flightStore

	info1, info2 := newCancellationTestPods()

	ctx := &framework.Context{
		BestPods: []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()

	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"http://router/v1/chat/completions",
	)

	var attempts atomic.Int32
	rt := cancellationRetryRoundTripper(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return nil, fmt.Errorf("RoundTrip should not be called")
	})

	err := router.proxy(c, req, ctx, false, 8000, 2*time.Second, rt, nil)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(0), attempts.Load())
	assert.Equal(t, int32(0), flightStore.incrCalls.Load())
	assert.Equal(t, int32(0), flightStore.decrCalls.Load())
	assert.Empty(t, w.Body.String())
}

func TestRouter_Proxy_ReturnsCancellationWhenLastPodFails(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	flightStore := &countingPodFlightAccountingStore{Store: store}
	router.store = flightStore

	info1, info2 := newCancellationTestPods()

	ctx := &framework.Context{
		BestPods: []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"http://router/v1/chat/completions",
	)

	var attempts atomic.Int32
	var activeContextRequests atomic.Int32

	rt := cancellationRetryRoundTripper(func(req *http.Request) (*http.Response, error) {
		attempt := attempts.Add(1)

		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		activeContextRequests.Add(1)

		if attempt == 2 {
			cancelRequest()
			return nil, fmt.Errorf("upstream transport failure")
		}

		return nil, fmt.Errorf("upstream temporary failure")
	})

	err := router.proxy(
		c,
		req,
		ctx,
		false,
		8000,
		2*time.Second,
		rt,
		nil,
	)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(2), attempts.Load())
	assert.Equal(t, int32(2), activeContextRequests.Load())
	assert.Equal(t, int32(2), flightStore.incrCalls.Load())
	assert.Equal(t, int32(2), flightStore.decrCalls.Load())
	assert.Empty(t, w.Body.String())
}

func TestRouter_HandlerFunc_ListModels(t *testing.T) {
	router, store, backend := setupTestRouter(t, nil)
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:        func(s string) *string { return &s }("base-model"),
			WorkloadPort: aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute1 := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-1", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "model-alpha",
			Rules: []*aiv1alpha1.Rule{
				{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-1"}}},
			},
		},
	}
	modelRoute2 := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-2", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName:    "model-beta",
			LoraAdapters: []string{"model-alpha", "model-gamma"},
			Rules: []*aiv1alpha1.Rule{
				{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-1"}}},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(types.NamespacedName{Name: "pod-1", Namespace: "default"}))
	store.AddOrUpdatePod(pod1, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute1)
	store.AddOrUpdateModelRoute(modelRoute2)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest("GET", "/v1/models", nil)

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, "list", resp.Object)
	ids := make([]string, 0, len(resp.Data))
	for _, model := range resp.Data {
		ids = append(ids, model.ID)
	}
	assert.Equal(t, []string{"model-alpha", "model-beta", "model-gamma"}, ids)
	require.NotEmpty(t, resp.Data)
	assert.Equal(t, "model", resp.Data[0].Object)
	assert.Equal(t, "kthena", resp.Data[0].OwnedBy)
}

func TestRouter_HandlerFunc_ListModels_Empty(t *testing.T) {
	router, _, backend := setupTestRouter(t, nil)
	defer backend.Close()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest("GET", "/v1/models", nil)

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Object string        `json:"object"`
		Data   []interface{} `json:"data"`
	}
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	assert.NoError(t, err)
	assert.Equal(t, "list", resp.Object)
	assert.Empty(t, resp.Data)
}

// Helper function to parse boolean (same logic as strconv.ParseBool but simpler for test)
func parseBool(str string) (bool, error) {
	switch str {
	case "1", "t", "T", "true", "TRUE", "True":
		return true, nil
	case "0", "f", "F", "false", "FALSE", "False":
		return false, nil
	}
	return false, &strconv.NumError{Func: "ParseBool", Num: str, Err: strconv.ErrSyntax}
}

type cancelOnStatusWriter struct {
	gin.ResponseWriter
	statusCode int
	cancel     context.CancelFunc
}

func (w *cancelOnStatusWriter) WriteHeader(code int) {
	w.ResponseWriter.WriteHeader(code)
	if code == w.statusCode {
		w.cancel()
	}
}

// setupFairnessTestRouter creates a Router wired to a real datastore and a mock
// HTTP backend.  It populates the store with a ModelServer, Pod, and ModelRoute
// so that doLoadbalance can find a target pod whose IP/port matches the mock
// backend.
func setupFairnessTestRouter(t *testing.T, backendHandler http.Handler) (*Router, datastore.Store, *httptest.Server) {
	t.Helper()
	router, store, backend := setupTestRouter(t, backendHandler)

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-fair", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("fair-model-base"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-fair", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-fair", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "fair-model",
			Rules: []*aiv1alpha1.Rule{
				{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-fair"}}},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(types.NamespacedName{Name: "pod-fair", Namespace: "default"}))
	store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	return router, store, backend
}

func TestRouter_HandlerFunc_DoesNotReclassifyUpstreamFailureAfterClientCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
	backend.Close()

	previousFairness := EnableFairnessScheduling
	previousSessionBoost := EnableSessionBoost
	EnableFairnessScheduling = false
	EnableSessionBoost = false
	defer func() {
		EnableFairnessScheduling = previousFairness
		EnableSessionBoost = previousSessionBoost
	}()

	metricModel := metrics.UnknownModel
	if store.HasModel("fair-model") {
		metricModel = "fair-model"
	}

	statusCode := strconv.Itoa(http.StatusServiceUnavailable)
	requestsBefore := requestCounterValue(
		t,
		router,
		metricModel,
		"/v1/chat/completions",
		statusCode,
		"proxy",
	)

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		"http://router/v1/chat/completions",
		bytes.NewBufferString(`{"model":"fair-model","prompt":"trigger upstream failure"}`),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Writer = &cancelOnStatusWriter{
		ResponseWriter: c.Writer,
		statusCode:     http.StatusServiceUnavailable,
		cancel:         cancelRequest,
	}

	accessCtx := accesslog.NewAccessLogContext(
		"req-upstream-failure-after-disconnect",
		http.MethodPost,
		"/v1/chat/completions",
		"HTTP/1.1",
		"fair-model",
	)
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	router.HandlerFunc()(c)

	require.ErrorIs(t, requestCtx.Err(), context.Canceled)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "request to all pods failed")

	reason, exists := c.Get("finishReason")
	require.True(t, exists)
	assert.Equal(t, "proxy", reason)

	require.NotNil(t, accessCtx.Error)
	assert.Equal(t, "proxy", accessCtx.Error.Type)

	requestsAfter := requestCounterValue(
		t,
		router,
		metricModel,
		"/v1/chat/completions",
		statusCode,
		"proxy",
	)
	assert.Equal(t, requestsBefore+1, requestsAfter)
}

func TestRouter_HandlerFunc_ClientCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	backendStarted := make(chan struct{}, 1)
	releaseBackend := make(chan struct{})

	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case backendStarted <- struct{}{}:
		default:
		}

		<-releaseBackend
	})

	router, store, backend := setupFairnessTestRouter(t, backendHandler)
	defer backend.Close()
	defer close(releaseBackend)

	previousFairness := EnableFairnessScheduling
	previousSessionBoost := EnableSessionBoost

	EnableFairnessScheduling = false
	EnableSessionBoost = false

	defer func() {
		EnableFairnessScheduling = previousFairness
		EnableSessionBoost = previousSessionBoost
	}()

	metricModel := metrics.UnknownModel
	if store.HasModel("fair-model") {
		metricModel = "fair-model"
	}

	statusCode := strconv.Itoa(clientCancelledStatusCode)
	requestsBefore := requestCounterValue(
		t,
		router,
		metricModel,
		"/v1/chat/completions",
		statusCode,
		clientCancelledFinishReason,
	)

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		"http://router/v1/chat/completions",
		bytes.NewBufferString(`{"model":"fair-model","prompt":"hello cancellation"}`),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	accessCtx := accesslog.NewAccessLogContext(
		"req-client-cancellation",
		http.MethodPost,
		"/v1/chat/completions",
		"HTTP/1.1",
		"fair-model",
	)
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	handlerDone := make(chan struct{})

	go func() {
		router.HandlerFunc()(c)
		close(handlerDone)
	}()
	select {
	case <-backendStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream backend request")
	}

	cancelRequest()

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after client cancellation")
	}

	require.Equal(t, clientCancelledStatusCode, c.Writer.Status())
	c.Writer.WriteHeaderNow()

	assert.Equal(t, clientCancelledStatusCode, w.Code)
	assert.Empty(t, w.Body.String())

	reason, exists := c.Get("finishReason")
	require.True(t, exists)
	assert.Equal(t, clientCancelledFinishReason, reason)

	require.NotNil(t, accessCtx.Error)
	assert.Equal(t, clientCancelledFinishReason, accessCtx.Error.Type)
	assert.Equal(t, "client", accessCtx.ErrorOrigin)

	requestsAfter := requestCounterValue(
		t,
		router,
		metricModel,
		"/v1/chat/completions",
		statusCode,
		clientCancelledFinishReason,
	)

	assert.Equal(t, requestsBefore+1, requestsAfter)
}

func TestRouter_HandlerFunc_FairnessQueueClientCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
	defer backend.Close()

	previousFairness := EnableFairnessScheduling
	previousSessionBoost := EnableSessionBoost
	EnableFairnessScheduling = true
	EnableSessionBoost = false
	defer func() {
		EnableFairnessScheduling = previousFairness
		EnableSessionBoost = previousSessionBoost
	}()

	enqueued := make(chan struct{}, 1)
	router.store = &signalingBlockingEnqueueStore{
		Store:    store,
		enqueued: enqueued,
	}
	router.queueTimeout = 10 * time.Second

	before := requestCounterValue(
		t,
		router,
		"fair-model",
		"/v1/chat/completions",
		strconv.Itoa(clientCancelledStatusCode),
		clientCancelledFinishReason,
	)

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		"http://router/v1/chat/completions",
		bytes.NewBufferString(`{"model":"fair-model","prompt":"hi"}`),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	accessCtx := accesslog.NewAccessLogContext(
		"req-fairness-client-cancellation",
		http.MethodPost,
		"/v1/chat/completions",
		"HTTP/1.1",
		"fair-model",
	)
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	handlerDone := make(chan struct{})
	go func() {
		router.HandlerFunc()(c)
		close(handlerDone)
	}()

	select {
	case <-enqueued:
	case <-time.After(5 * time.Second):
		t.Fatal("request was not enqueued")
	}

	cancelRequest()

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after client cancellation")
	}

	c.Writer.WriteHeaderNow()

	assert.Equal(t, clientCancelledStatusCode, w.Code)

	reason, exists := c.Get("finishReason")
	require.True(t, exists)
	assert.Equal(t, clientCancelledFinishReason, reason)

	require.NotNil(t, accessCtx.Error)
	assert.Equal(t, clientCancelledFinishReason, accessCtx.Error.Type)
	assert.Equal(t, "client", accessCtx.ErrorOrigin)

	after := requestCounterValue(
		t,
		router,
		"fair-model",
		"/v1/chat/completions",
		strconv.Itoa(clientCancelledStatusCode),
		clientCancelledFinishReason,
	)
	assert.Equal(t, before+1, after)
}

func TestRouter_HandlerFunc_ForcedDrain(t *testing.T) {
	gin.SetMode(gin.TestMode)

	backendStarted := make(chan struct{}, 1)
	releaseBackend := make(chan struct{})

	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case backendStarted <- struct{}{}:
		default:
		}

		<-releaseBackend
	})

	router, store, backend := setupFairnessTestRouter(t, backendHandler)
	defer backend.Close()
	defer close(releaseBackend)

	previousFairness := EnableFairnessScheduling
	previousSessionBoost := EnableSessionBoost

	EnableFairnessScheduling = false
	EnableSessionBoost = false

	defer func() {
		EnableFairnessScheduling = previousFairness
		EnableSessionBoost = previousSessionBoost
	}()

	metricModel := metrics.UnknownModel
	if store.HasModel("fair-model") {
		metricModel = "fair-model"
	}

	statusCode := strconv.Itoa(http.StatusServiceUnavailable)
	requestsBefore := requestCounterValue(
		t,
		router,
		metricModel,
		"/v1/chat/completions",
		statusCode,
		serverShutdownFinishReason,
	)

	requestCtx, cancelRequest := context.WithCancelCause(context.Background())
	defer cancelRequest(context.Canceled)

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		"http://router/v1/chat/completions",
		bytes.NewBufferString(`{"model":"fair-model","prompt":"hello cancellation"}`),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	accessCtx := accesslog.NewAccessLogContext(
		"req-forced-drain",
		http.MethodPost,
		"/v1/chat/completions",
		"HTTP/1.1",
		"fair-model",
	)
	c.Set(accesslog.AccessLogContextKey, accessCtx)

	handlerDone := make(chan struct{})

	go func() {
		router.HandlerFunc()(c)
		close(handlerDone)
	}()

	select {
	case <-backendStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream backend request")
	}

	cancelRequest(ErrForcedDrain)

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after forced drain")
	}

	require.ErrorIs(t, requestCtx.Err(), context.Canceled)
	assert.ErrorIs(t, context.Cause(requestCtx), ErrForcedDrain)

	require.Equal(t, http.StatusServiceUnavailable, c.Writer.Status())
	c.Writer.WriteHeaderNow()

	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Empty(t, w.Body.String())

	reason, exists := c.Get("finishReason")
	require.True(t, exists)
	assert.Equal(t, serverShutdownFinishReason, reason)

	require.NotNil(t, accessCtx.Error)
	assert.Equal(t, serverShutdownFinishReason, accessCtx.Error.Type)
	assert.Equal(t, "router", accessCtx.ErrorOrigin)

	requestsAfter := requestCounterValue(
		t,
		router,
		metricModel,
		"/v1/chat/completions",
		statusCode,
		serverShutdownFinishReason,
	)

	assert.Equal(t, requestsBefore+1, requestsAfter)
}

func TestHandleFairnessScheduling(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"fair-ok"}`)
	})

	tests := []struct {
		name            string
		backendHandler  http.Handler
		fairnessTimeout time.Duration
		setUserID       bool
		// storeWrapper replaces the router's store before calling handleFairnessScheduling.
		// nil means use the real store (request will be dispatched by the QPS ticker).
		storeWrapper func(real datastore.Store) datastore.Store
		// cancelAfter, when >0, cancels the request context after this duration
		// to simulate a client disconnect.
		cancelAfter      time.Duration
		wantErr          bool
		wantErrMsg       string
		wantHTTPStatus   int
		wantBodyContains string
		// Session-boost queue-wait timeout configuration for the test case.
		enableSessionBoost  bool
		sessionBoostTimeout time.Duration
	}{
		{
			name:             "happy path with userId",
			backendHandler:   okHandler,
			fairnessTimeout:  5 * time.Second,
			setUserID:        true,
			wantErr:          false,
			wantHTTPStatus:   http.StatusOK,
			wantBodyContains: `"id":"fair-ok"`,
		},
		{
			name:             "happy path without userId",
			backendHandler:   okHandler,
			fairnessTimeout:  5 * time.Second,
			setUserID:        false,
			wantErr:          false,
			wantHTTPStatus:   http.StatusOK,
			wantBodyContains: `"id":"fair-ok"`,
		},
		{
			name:            "timeout when queue never dispatches",
			fairnessTimeout: 50 * time.Millisecond,
			setUserID:       true,
			storeWrapper:    func(real datastore.Store) datastore.Store { return &blockingEnqueueStore{Store: real} },
			wantErr:         true,
			wantErrMsg:      "timed out",
			wantHTTPStatus:  http.StatusGatewayTimeout,
		},
		{
			name:            "client disconnect before dispatch",
			fairnessTimeout: 10 * time.Second,
			setUserID:       true,
			storeWrapper:    func(real datastore.Store) datastore.Store { return &blockingEnqueueStore{Store: real} },
			cancelAfter:     50 * time.Millisecond,
			wantErr:         true,
			wantErrMsg:      "request cancelled",
			wantHTTPStatus:  clientCancelledStatusCode,
		},
		{
			name:            "queue closed while waiting returns 503 distinct from client disconnect",
			fairnessTimeout: 10 * time.Second,
			setUserID:       true,
			storeWrapper:    func(real datastore.Store) datastore.Store { return &queueClosingStore{Store: real} },
			wantErr:         true,
			wantErrMsg:      "queue closed",
			wantHTTPStatus:  http.StatusServiceUnavailable,
		},
		{
			name:            "enqueue failure",
			fairnessTimeout: 5 * time.Second,
			setUserID:       true,
			storeWrapper:    func(real datastore.Store) datastore.Store { return &failingEnqueueStore{Store: real} },
			wantErr:         true,
			wantErrMsg:      "failed to enqueue request",
			wantHTTPStatus:  http.StatusInternalServerError,
		},
		{
			name:                "session boost queue-wait timeout returns 504",
			fairnessTimeout:     10 * time.Second,
			setUserID:           true,
			storeWrapper:        func(real datastore.Store) datastore.Store { return &blockingEnqueueStore{Store: real} },
			enableSessionBoost:  true,
			sessionBoostTimeout: 50 * time.Millisecond,
			wantErr:             true,
			wantErrMsg:          "timed out",
			wantHTTPStatus:      http.StatusGatewayTimeout,
		},
		{
			name:                "session boost client disconnect before dispatch",
			fairnessTimeout:     10 * time.Second,
			setUserID:           true,
			storeWrapper:        func(real datastore.Store) datastore.Store { return &blockingEnqueueStore{Store: real} },
			cancelAfter:         50 * time.Millisecond,
			enableSessionBoost:  true,
			sessionBoostTimeout: 10 * time.Second,
			wantErr:             true,
			wantErrMsg:          "request cancelled",
			wantHTTPStatus:      clientCancelledStatusCode,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router, store, backend := setupFairnessTestRouter(t, tt.backendHandler)
			defer backend.Close()

			router.queueTimeout = tt.fairnessTimeout
			router.sessionBoostTimeout = tt.sessionBoostTimeout
			// Set the package-level flag explicitly for every case (and restore it)
			// so subtests stay isolated regardless of execution order.
			prevEnableSessionBoost := EnableSessionBoost
			EnableSessionBoost = tt.enableSessionBoost
			defer func() { EnableSessionBoost = prevEnableSessionBoost }()
			if tt.storeWrapper != nil {
				router.store = tt.storeWrapper(store)
			}

			ctx, cancel := context.WithCancel(context.Background())
			router.store.Run(ctx)
			defer cancel()

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			reqBody := `{"model":"fair-model","prompt":"hello fairness"}`

			var clientCancel context.CancelFunc
			if tt.cancelAfter > 0 {
				var ctx context.Context
				ctx, clientCancel = context.WithCancel(context.Background())
				c.Request, _ = http.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
			} else {
				c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
			}
			c.Request.Header.Set("Content-Type", "application/json")

			modelRequest, err := ParseModelRequest(c)
			assert.NoError(t, err)
			prompt, perr := utils.ParsePrompt(modelRequest)
			assert.NoError(t, perr)
			c.Set(PromptKey, prompt)
			if tt.setUserID {
				c.Set(common.UserIdKey, "user-test")
			}
			c.Set("metricsRecorder", metrics.NewRequestMetricsRecorder(router.metrics, "fair-model", "/v1/chat/completions"))

			// Run handleFairnessScheduling asynchronously so we can trigger
			// client cancellation mid-flight when needed.
			done := make(chan error, 1)
			go func() {
				done <- router.handleFairnessScheduling(c, modelRequest, "req-test", "fair-model", 0)
			}()

			if clientCancel != nil {
				time.Sleep(tt.cancelAfter)
				clientCancel()
			}

			err = <-done

			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrMsg)
			} else {
				assert.NoError(t, err)
			}
			c.Writer.WriteHeaderNow()
			assert.Equal(t, tt.wantHTTPStatus, w.Code)
			if tt.wantBodyContains != "" {
				assert.Contains(t, w.Body.String(), tt.wantBodyContains)
			}
		})
	}
}

func TestHandleFairnessScheduling_CancelAfterAdmissionDoesNotDispatch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var backendCalls atomic.Int32
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	router, store, backend := setupFairnessTestRouter(t, backendHandler)
	defer backend.Close()

	previousSessionBoost := EnableSessionBoost
	EnableSessionBoost = false
	defer func() { EnableSessionBoost = previousSessionBoost }()

	router.queueTimeout = 5 * time.Second

	clientCtx, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()

	router.store = &cancelAfterAdmissionStore{
		Store:  store,
		cancel: cancelClient,
	}

	storeCtx, stopStore := context.WithCancel(context.Background())
	defer stopStore()
	router.store.Run(storeCtx)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	reqBody := `{"model":"fair-model","prompt":"hello fairness"}`
	var err error
	c.Request, err = http.NewRequestWithContext(
		clientCtx,
		http.MethodPost,
		"/v1/chat/completions",
		bytes.NewBufferString(reqBody),
	)
	require.NoError(t, err)

	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(accesslog.AccessLogContextKey, accesslog.NewAccessLogContext(
		"req-test",
		c.Request.Method,
		c.Request.URL.Path,
		c.Request.Proto,
		"",
	))

	modelRequest, err := ParseModelRequest(c)
	require.NoError(t, err)

	prompt, err := utils.ParsePrompt(modelRequest)
	require.NoError(t, err)

	c.Set(PromptKey, prompt)
	c.Set(common.UserIdKey, "user-test")
	c.Set("metricsRecorder", metrics.NewRequestMetricsRecorder(
		router.metrics,
		"fair-model",
		"/v1/chat/completions",
	))

	err = router.handleFairnessScheduling(c, modelRequest, "req-test", "fair-model", 0)

	require.ErrorIs(t, err, context.Canceled)

	c.Writer.WriteHeaderNow()
	assert.Equal(t, clientCancelledStatusCode, w.Code)
	assert.Zero(t, backendCalls.Load())

	finishReason, exists := c.Get("finishReason")
	require.True(t, exists)
	assert.Equal(t, clientCancelledFinishReason, finishReason)

	accessCtx := accesslog.GetAccessLogContext(c)
	require.NotNil(t, accessCtx)
	require.NotNil(t, accessCtx.Error)
	assert.Equal(t, clientCancelledFinishReason, accessCtx.Error.Type)
	assert.Equal(t, "client", accessCtx.ErrorOrigin)
}

func TestHandleFairnessScheduling_ForcedDrainTakesPrecedenceOverQueueClosure(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router, store, backend := setupFairnessTestRouter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	previousSessionBoost := EnableSessionBoost
	EnableSessionBoost = false
	defer func() { EnableSessionBoost = previousSessionBoost }()

	router.queueTimeout = 5 * time.Second

	clientCtx, cancelClient := context.WithCancelCause(context.Background())
	defer cancelClient(context.Canceled)

	router.store = &forcedDrainAndQueueClosingStore{
		Store:  store,
		cancel: cancelClient,
	}

	storeCtx, stopStore := context.WithCancel(context.Background())
	defer stopStore()
	router.store.Run(storeCtx)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	var err error
	c.Request, err = http.NewRequestWithContext(
		clientCtx,
		http.MethodPost,
		"/v1/chat/completions",
		bytes.NewBufferString(`{"model":"fair-model","prompt":"hello fairness"}`),
	)
	require.NoError(t, err)

	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(accesslog.AccessLogContextKey, accesslog.NewAccessLogContext(
		"req-forced-drain",
		c.Request.Method,
		c.Request.URL.Path,
		c.Request.Proto,
		"",
	))

	modelRequest, err := ParseModelRequest(c)
	require.NoError(t, err)

	prompt, err := utils.ParsePrompt(modelRequest)
	require.NoError(t, err)

	c.Set(PromptKey, prompt)
	c.Set(common.UserIdKey, "user-test")
	c.Set("metricsRecorder", metrics.NewRequestMetricsRecorder(
		router.metrics,
		"fair-model",
		"/v1/chat/completions",
	))

	err = router.handleFairnessScheduling(c, modelRequest, "req-forced-drain", "fair-model", 0)

	require.ErrorIs(t, err, context.Canceled)

	c.Writer.WriteHeaderNow()
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	finishReason, exists := c.Get("finishReason")
	require.True(t, exists)
	assert.Equal(t, serverShutdownFinishReason, finishReason)

	accessCtx := accesslog.GetAccessLogContext(c)
	require.NotNil(t, accessCtx)
	require.NotNil(t, accessCtx.Error)
	assert.Equal(t, serverShutdownFinishReason, accessCtx.Error.Type)
	assert.Equal(t, "router", accessCtx.ErrorOrigin)
}

// --- Test helper: store wrapper that accepts Enqueue but never notifies ---

// blockingEnqueueStore wraps a real Store but overrides Enqueue so the
// request is accepted (no error) but never dispatched (NotifyChan is never closed).
type blockingEnqueueStore struct {
	datastore.Store
}

func (s *blockingEnqueueStore) Enqueue(req *datastore.Request) error {
	// Accept the request but never signal NotifyChan — simulates a full queue.
	return nil
}

type signalingBlockingEnqueueStore struct {
	datastore.Store
	enqueued chan struct{}
}

func (s *signalingBlockingEnqueueStore) Enqueue(*datastore.Request) error {
	select {
	case s.enqueued <- struct{}{}:
	default:
	}
	return nil
}

type cancelAfterAdmissionStore struct {
	datastore.Store
	cancel context.CancelFunc
}

func (s *cancelAfterAdmissionStore) Enqueue(req *datastore.Request) error {
	if err := s.Store.Enqueue(req); err != nil {
		return err
	}
	select {
	case <-req.NotifyChan:
		// The real queue has dequeued and notified the request.
		// Cancel before returning so both select channels are ready.
		s.cancel()
		return nil
	case <-time.After(5 * time.Second):
		return fmt.Errorf("timed out waiting for request admission")
	}
}

type forcedDrainAndQueueClosingStore struct {
	datastore.Store
	cancel context.CancelCauseFunc
}

func (s *forcedDrainAndQueueClosingStore) Enqueue(req *datastore.Request) error {
	s.cancel(ErrForcedDrain)
	req.Cancel()
	return nil
}

type queueClosingStore struct {
	datastore.Store
}

func (s *queueClosingStore) Enqueue(req *datastore.Request) error {
	if req.Cancel != nil {
		req.Cancel()
	}
	return nil
}

// failingEnqueueStore wraps a real Store and always returns an error on Enqueue.
type failingEnqueueStore struct {
	datastore.Store
}

func (s *failingEnqueueStore) Enqueue(req *datastore.Request) error {
	return fmt.Errorf("injected enqueue failure")
}

func TestUpstreamTimeoutFor(t *testing.T) {
	tests := []struct {
		name   string
		server *aiv1alpha1.ModelServer
		want   time.Duration
	}{
		{
			name:   "nil model server",
			server: nil,
			want:   0,
		},
		{
			name:   "no traffic policy",
			server: &aiv1alpha1.ModelServer{},
			want:   0,
		},
		{
			name: "traffic policy without timeout",
			server: &aiv1alpha1.ModelServer{
				Spec: aiv1alpha1.ModelServerSpec{TrafficPolicy: &aiv1alpha1.TrafficPolicy{}},
			},
			want: 0,
		},
		{
			name: "timeout configured",
			server: &aiv1alpha1.ModelServer{
				Spec: aiv1alpha1.ModelServerSpec{
					TrafficPolicy: &aiv1alpha1.TrafficPolicy{
						Timeout: &v1.Duration{Duration: 2 * time.Second},
					},
				},
			},
			want: 2 * time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, upstreamTimeoutFor(tt.server))
		})
	}
}

// enqueueSpyStore wraps a real Store and records whether Enqueue was invoked.
// Enqueue is the sole place that creates a model-specific waiting queue and its
// dequeue goroutine (on first use for a given model name), so asserting it was
// never called is proof that no queue/goroutine was created for that request.
type enqueueSpyStore struct {
	datastore.Store
	enqueued atomic.Bool
}

func (s *enqueueSpyStore) Enqueue(req *datastore.Request) error {
	s.enqueued.Store(true)
	return s.Store.Enqueue(req)
}

// A backend that accepts the connection but never completes it must fail at the
// configured timeout, which ResponseHeaderTimeout alone would not have bounded.
func TestDoRequestBoundsConnectionSetup(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()

	host, portStr, err := net.SplitHostPort(listener.Addr().String())
	assert.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	assert.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, "https://placeholder/v1/chat/completions", strings.NewReader("{}"))
	assert.NoError(t, err)

	start := time.Now()
	_, err = doRequest(req, host, int32(port), 200*time.Millisecond, proxyTransport)
	elapsed := time.Since(start)

	assert.Error(t, err)
	assert.Less(t, elapsed, 2*time.Second, "TLS handshake to a silent listener must be bounded by the policy")
}

// A backend that never sends response headers must fail at the configured timeout
func TestDoRequestHonorsTimeout(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		backend.Close()
	}()

	host, port := splitHostPort(t, backend.URL)

	req, err := http.NewRequest(http.MethodPost, backend.URL+"/v1/chat/completions", strings.NewReader("{}"))
	assert.NoError(t, err)

	start := time.Now()
	_, err = doRequest(req, host, port, 300*time.Millisecond, proxyTransport)
	elapsed := time.Since(start)

	assert.Error(t, err, "a stalled backend should fail once the timeout elapses")
	assert.Less(t, elapsed, 3*time.Second, "should fail near the timeout, not hang")
	assert.GreaterOrEqual(t, elapsed, 250*time.Millisecond, "should not fail before the timeout")
}

// TestDoRequest_Non2xxReturnsDecodeUpstreamError verifies a non-2xx decode
// response is returned as *connectors.DecodeUpstreamError carrying the body, so
// the retry loop can forward the real status/body instead of masking it as 503.
func TestDoRequest_Non2xxReturnsDecodeUpstreamError(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"maximum context length exceeded"}`)
	}))
	defer backend.Close()

	host, port := splitHostPort(t, backend.URL)
	req, err := http.NewRequest(http.MethodPost, backend.URL+"/v1/chat/completions", strings.NewReader("{}"))
	require.NoError(t, err)

	resp, err := doRequest(req, host, port, 0, proxyTransport)
	require.NotNil(t, resp)

	var decodeErr *connectors.DecodeUpstreamError
	require.ErrorAs(t, err, &decodeErr, "non-2xx must be a *DecodeUpstreamError so it can be forwarded")
	assert.Equal(t, http.StatusBadRequest, decodeErr.StatusCode)
	assert.Contains(t, string(decodeErr.Body), "maximum context length exceeded")
}

// TestProxy_ForwardsUpstream4xx verifies a deterministic 4xx from the decode
// upstream is forwarded to the client (status + body) without retrying other
// pods, instead of being retried into a 503.
func TestProxy_ForwardsUpstream4xx(t *testing.T) {
	var receivedBodies []string

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			return
		case "/v1/models":
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		receivedBodies = append(receivedBodies, string(body))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"maximum context length exceeded"}`)
	}))
	defer backend.Close()

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-4xx", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("base-model"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-4xx-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-4xx-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-4xx", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "4xx-model",
			Rules: []*aiv1alpha1.Rule{
				{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-4xx"}}},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(
		types.NamespacedName{Name: "pod-4xx-1", Namespace: "default"},
		types.NamespacedName{Name: "pod-4xx-2", Namespace: "default"},
	))
	store.AddOrUpdatePod(pod1, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdatePod(pod2, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(`{"model":"4xx-model","prompt":"hi"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusBadRequest, w.Code, "must forward the last upstream 400, not retry into 503")
	assert.Contains(t, w.Body.String(), "maximum context length exceeded")
	assert.Len(t, receivedBodies, 2, "all candidate pods must be attempted before forwarding")
}

// With no timeout configured the request is bounded only by its context
func TestDoRequestWithoutTimeoutStillWaits(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	host, port := splitHostPort(t, backend.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, backend.URL+"/v1/chat/completions", strings.NewReader("{}"))
	assert.NoError(t, err)

	_, err = doRequest(req, host, port, 0, proxyTransport)
	assert.Error(t, err, "without a policy timeout only the request context bounds the call")
	close(release)
}

// newUpstream4xxRouter builds a router whose two pods both point at one
// httptest backend serving handler, mirroring TestProxy_ForwardsUpstream4xx.
func newUpstream4xxRouter(t *testing.T, handler http.HandlerFunc) *Router {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)

	backendURL, _ := url.Parse(backend.URL)
	backendIP := backendURL.Hostname()
	backendPort, _ := strconv.Atoi(backendURL.Port())

	store := datastore.New()
	router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: v1.ObjectMeta{Name: "ms-4xx", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			Model:           func(s string) *string { return &s }("base-model"),
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
			InferenceEngine: "vLLM",
		},
	}
	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-4xx-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-4xx-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: backendIP, Phase: corev1.PodRunning},
	}
	modelRoute := &aiv1alpha1.ModelRoute{
		ObjectMeta: v1.ObjectMeta{Name: "mr-4xx", Namespace: "default"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "4xx-model",
			Rules: []*aiv1alpha1.Rule{
				{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-4xx"}}},
			},
		},
	}

	store.AddOrUpdateModelServer(modelServer, sets.New(
		types.NamespacedName{Name: "pod-4xx-1", Namespace: "default"},
		types.NamespacedName{Name: "pod-4xx-2", Namespace: "default"},
	))
	store.AddOrUpdatePod(pod1, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdatePod(pod2, []*aiv1alpha1.ModelServer{modelServer})
	store.AddOrUpdateModelRoute(modelRoute)
	return router
}

// TestProxy_RetriesPodState4xx verifies a pod-state 4xx (e.g. 429 rate limit)
// is retried on the next pod instead of being short-circuited.
func TestProxy_RetriesPodState4xx(t *testing.T) {
	var calls int32
	router := newUpstream4xxRouter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics", "/v1/models":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "")
			return
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":"rate limited"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":"retry-429-ok"}`)
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(`{"model":"4xx-model","prompt":"hi"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusOK, w.Code, "pod-state 429 must be retried on the next pod")
	assert.Contains(t, w.Body.String(), "retry-429-ok")
	assert.EqualValues(t, 2, atomic.LoadInt32(&calls))
}

// TestProxy_ForwardsLastUpstreamError verifies the non-PD loop forwards the
// last upstream 5xx (status + body) once retries are exhausted, instead of the
// generic 503 "request to all pods failed".
func TestProxy_ForwardsLastUpstreamError(t *testing.T) {
	var calls int32
	router := newUpstream4xxRouter(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics", "/v1/models":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "")
			return
		}
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":"backend %d failed"}`, n)
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(`{"model":"4xx-model","prompt":"hi"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	router.HandlerFunc()(c)

	assert.Equal(t, http.StatusInternalServerError, w.Code, "last upstream 5xx must be forwarded, not masked as 503")
	assert.Contains(t, w.Body.String(), "backend 2 failed")
	assert.EqualValues(t, 2, atomic.LoadInt32(&calls))
}

func splitHostPort(t *testing.T, rawURL string) (string, int32) {
	t.Helper()
	u, err := url.Parse(rawURL)
	assert.NoError(t, err)
	host, portStr, err := net.SplitHostPort(u.Host)
	assert.NoError(t, err)
	p, err := strconv.Atoi(portStr)
	assert.NoError(t, err)
	return host, int32(p)
}

// A stream slower than the timeout must not be cut off, only headers are bounded
func TestDoRequestTimeoutDoesNotTruncateSlowStream(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		assert.True(t, ok)
		flusher.Flush()
		for i := 0; i < 6; i++ {
			time.Sleep(100 * time.Millisecond)
			fmt.Fprintf(w, "data: chunk-%d\n\n", i)
			flusher.Flush()
		}
	}))
	defer backend.Close()

	host, port := splitHostPort(t, backend.URL)
	req, err := http.NewRequest(http.MethodPost, backend.URL+"/v1/chat/completions", strings.NewReader("{}"))
	assert.NoError(t, err)

	// Body takes ~600ms, well past the 200ms header timeout
	resp, err := doRequest(req, host, port, 200*time.Millisecond, proxyTransport)
	assert.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err, "a slow stream must not be cut off by the header timeout")
	assert.Contains(t, string(body), "chunk-5", "the whole stream should arrive")
}

// TestRouter_HandlerFunc_UnknownModel_RejectsBeforeQueueing is an
// integration-style check that a request for a model with no registered
// ModelRoute is rejected by the shared validation in HandlerFunc, before the
// router chooses between the queued (fairness/session-boost) and direct
// load-balancing paths. It covers all three configurations (fairness
// scheduling, session boost, and neither) and asserts observability
// end-to-end: unknown-model requests must be labeled "route_not_found", not
// "scheduling", regardless of which path they would have taken. For the
// queued paths it also proves store.Enqueue is never reached, since Enqueue
// unconditionally creates a per-model queue and goroutine keyed by the
// (client-supplied) model name, and that queue is never cleaned up because
// cleanup is tied to the ModelRoute lifecycle.
func TestRouter_HandlerFunc_UnknownModel_RejectsBeforeQueueing(t *testing.T) {
	tests := []struct {
		name                     string
		enableFairnessScheduling bool
		enableSessionBoost       bool
	}{
		{name: "fairness scheduling enabled", enableFairnessScheduling: true},
		{name: "session boost enabled", enableSessionBoost: true},
		{name: "neither scheduling mode enabled"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router, store, backend := setupTestRouter(t, nil)
			defer backend.Close()

			prevEnableFairnessScheduling := EnableFairnessScheduling
			prevEnableSessionBoost := EnableSessionBoost
			EnableFairnessScheduling = tt.enableFairnessScheduling
			EnableSessionBoost = tt.enableSessionBoost
			defer func() {
				EnableFairnessScheduling = prevEnableFairnessScheduling
				EnableSessionBoost = prevEnableSessionBoost
			}()

			spy := &enqueueSpyStore{Store: store}
			router.store = spy

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			reqBody := `{"model":"never-registered-model","prompt":"hello"}`
			c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(reqBody))
			c.Request.Header.Set("Content-Type", "application/json")

			router.HandlerFunc()(c)

			assert.Equal(t, http.StatusNotFound, w.Code)
			assert.Contains(t, w.Body.String(), "route not found")

			reason, ok := c.Get("finishReason")
			assert.True(t, ok)
			assert.Equal(t, "route_not_found", reason, "unknown model must be labeled route_not_found, not scheduling")

			assert.False(t, spy.enqueued.Load(), "unknown model must be rejected before reaching Enqueue")
			for _, stat := range store.GetRequestWaitingQueueStats() {
				assert.NotEqual(t, "never-registered-model", stat.Model, "no queue should be created for an unregistered model")
			}
		})
	}
}

type mockKVConnector struct {
	calls        atomic.Int32
	timeout      time.Duration
	proxyHandler func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error)
}

func (m *mockKVConnector) Name() string {
	return "mock"
}

func (m *mockKVConnector) Proxy(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, timeout time.Duration, hooks *connectors.OnFlightHooks) (int, error) {
	m.calls.Add(1)
	m.timeout = timeout
	if m.proxyHandler != nil {
		return m.proxyHandler(c, reqBody, prefillAddr, decodeAddr, hooks)
	}
	return 0, nil
}

func TestRouter_ProxyToPDDisaggregated_RetryBehavior(t *testing.T) {
	gin.SetMode(gin.TestMode)

	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.2"},
	}
	prefill1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "prefill-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.3"},
	}
	prefill2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "prefill-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.4"},
	}
	info1 := &datastore.PodInfo{Pod: pod1}
	info2 := &datastore.PodInfo{Pod: pod2}
	prefillInfo1 := &datastore.PodInfo{Pod: prefill1}
	prefillInfo2 := &datastore.PodInfo{Pod: prefill2}

	tests := []struct {
		name            string
		proxyHandler    func(connector *mockKVConnector) func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error)
		wantErr         bool
		wantErrContains string
		wantCalls       int32
		wantStatus      int
		callsMsg        string
		// Pods the access log reports for the last attempted pair.
		wantSelectedPod        string
		wantSelectedPrefillPod string
	}{
		{
			name: "does not retry when response written",
			proxyHandler: func(*mockKVConnector) func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
				return func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
					// Simulate response headers / chunks being written before error occurs
					c.Writer.WriteHeader(http.StatusOK)
					_, _ = c.Writer.Write([]byte("data: partial response\n\n"))
					return 5, fmt.Errorf("decode connection reset mid-stream")
				}
			},
			wantErr:                true,
			wantErrContains:        "decode connection reset mid-stream",
			wantCalls:              1,
			wantStatus:             http.StatusOK,
			callsMsg:               "must not retry to second pod pair when response was already written to client",
			wantSelectedPod:        "pod-1",
			wantSelectedPrefillPod: "prefill-1",
		},
		{
			name: "retries when response not written",
			proxyHandler: func(connector *mockKVConnector) func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
				return func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
					if connector.calls.Load() == 1 {
						// First attempt fails without writing any headers/body
						return 0, fmt.Errorf("prefill connection refused")
					}
					// Second attempt succeeds
					c.Writer.WriteHeader(http.StatusOK)
					_, _ = c.Writer.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
					return 10, nil
				}
			},
			wantErr:                false,
			wantCalls:              2,
			wantStatus:             http.StatusOK,
			callsMsg:               "must retry to second pod pair when response was not written",
			wantSelectedPod:        "pod-2",
			wantSelectedPrefillPod: "prefill-2",
		},
		{
			name: "all attempts fail without write",
			proxyHandler: func(*mockKVConnector) func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
				return func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
					return 0, fmt.Errorf("connection refused")
				}
			},
			wantErr:                true,
			wantErrContains:        "all prefill/decode attempts failed",
			wantCalls:              2,
			wantStatus:             http.StatusInternalServerError,
			wantSelectedPod:        "pod-2",
			wantSelectedPrefillPod: "prefill-2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := datastore.New()
			router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

			ctx := &framework.Context{
				Model:       "test-model",
				PrefillPods: []*datastore.PodInfo{prefillInfo1, prefillInfo2},
				DecodePods:  []*datastore.PodInfo{info1, info2},
			}

			mockConnector := &mockKVConnector{}
			mockConnector.proxyHandler = tt.proxyHandler(mockConnector)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(`{"model":"test-model"}`))
			accessCtx := accesslog.NewAccessLogContext("pd-retry", http.MethodPost, c.Request.URL.Path, c.Request.Proto, "test-model")
			c.Set(accesslog.AccessLogContextKey, accessCtx)

			err := router.proxyToPDDisaggregated(c, c.Request, ctx, mockConnector, ModelRequest{"model": "test-model"}, 8000, 2*time.Second)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrContains)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantCalls, mockConnector.calls.Load(), tt.callsMsg)
			assert.Equal(t, 2*time.Second, mockConnector.timeout)
			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Equal(t, tt.wantSelectedPod, accessCtx.SelectedPod)
			assert.Equal(t, tt.wantSelectedPrefillPod, accessCtx.SelectedPrefillPod)
		})
	}
}

// TestRouter_ProxyToPDDisaggregated_DecodeUpstreamError covers the review concern that a
// non-2xx Responses upstream response, if written to c.Writer immediately, would make
// c.Writer.Written() true and stop the retry loop above from trying another prefill/decode
// pair on the very first failed attempt. connectors.DecodeUpstreamError lets decoderProxy
// report such a response without writing it, so this verifies the retry loop actually uses
// that: it keeps retrying while the error is only a captured-but-unwritten
// DecodeUpstreamError, and forwards the real upstream response once retries are exhausted.
func TestRouter_ProxyToPDDisaggregated_DecodeUpstreamError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.2"},
	}
	info1 := &datastore.PodInfo{Pod: pod1}
	info2 := &datastore.PodInfo{Pod: pod2}

	t.Run("retries the second pod pair instead of stopping on the first non-2xx", func(t *testing.T) {
		store := datastore.New()
		router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
		ctx := &framework.Context{
			Model:       "responses-model",
			PrefillPods: []*datastore.PodInfo{info1, info2},
			DecodePods:  []*datastore.PodInfo{info1, info2},
		}

		mockConnector := &mockKVConnector{}
		mockConnector.proxyHandler = func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
			if mockConnector.calls.Load() == 1 {
				// First pod pair: a genuine non-2xx Responses response, captured but not
				// written yet. c.Writer.Written() must stay false so the loop retries.
				return 0, &connectors.DecodeUpstreamError{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{},
					Body:       []byte(`{"error":"pod 1 overloaded"}`),
				}
			}
			// Second pod pair succeeds.
			c.Writer.WriteHeader(http.StatusOK)
			_, _ = c.Writer.Write([]byte(`{"id":"resp_1"}`))
			return 7, nil
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest("POST", "/v1/responses", bytes.NewBufferString(`{"model":"responses-model"}`))

		err := router.proxyToPDDisaggregated(c, c.Request, ctx, mockConnector, ModelRequest{"model": "responses-model"}, 8000, 2*time.Second)

		assert.NoError(t, err)
		assert.Equal(t, int32(2), mockConnector.calls.Load(),
			"must retry the second pod pair after the first returns a captured, unwritten Responses error")
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, `{"id":"resp_1"}`, w.Body.String())
	})

	t.Run("forwards the last attempt's real status, body, and headers once retries are exhausted", func(t *testing.T) {
		store := datastore.New()
		router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
		ctx := &framework.Context{
			Model:       "responses-model",
			PrefillPods: []*datastore.PodInfo{info1, info2},
			DecodePods:  []*datastore.PodInfo{info1, info2},
		}

		mockConnector := &mockKVConnector{}
		mockConnector.proxyHandler = func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
			// Every attempt fails with a genuine (not connection-level) upstream error.
			n := mockConnector.calls.Load()
			return 0, &connectors.DecodeUpstreamError{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"X-Upstream-Pod": []string{fmt.Sprintf("pod-%d", n)}},
				Body:       []byte(fmt.Sprintf(`{"error":"pod %d overloaded"}`, n)),
			}
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest("POST", "/v1/responses", bytes.NewBufferString(`{"model":"responses-model"}`))

		err := router.proxyToPDDisaggregated(c, c.Request, ctx, mockConnector, ModelRequest{"model": "responses-model"}, 8000, 2*time.Second)

		var respErr *connectors.DecodeUpstreamError
		assert.ErrorAs(t, err, &respErr)
		assert.Equal(t, int32(2), mockConnector.calls.Load())
		// The client must see the LAST attempt's real upstream response, not a generic 500.
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Equal(t, `{"error":"pod 2 overloaded"}`, w.Body.String())
		assert.Equal(t, "pod-2", w.Header().Get("X-Upstream-Pod"))
	})

	t.Run("retries a pod-state 4xx such as 429", func(t *testing.T) {
		store := datastore.New()
		router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
		ctx := &framework.Context{
			Model:       "responses-model",
			PrefillPods: []*datastore.PodInfo{info1, info2},
			DecodePods:  []*datastore.PodInfo{info1, info2},
		}

		mockConnector := &mockKVConnector{}
		mockConnector.proxyHandler = func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
			if mockConnector.calls.Load() == 1 {
				return 0, &connectors.DecodeUpstreamError{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{},
					Body:       []byte(`{"error":"rate limited"}`),
				}
			}
			c.Writer.WriteHeader(http.StatusOK)
			_, _ = c.Writer.Write([]byte(`{"id":"resp_429_retry"}`))
			return 7, nil
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest("POST", "/v1/responses", bytes.NewBufferString(`{"model":"responses-model"}`))

		err := router.proxyToPDDisaggregated(c, c.Request, ctx, mockConnector, ModelRequest{"model": "responses-model"}, 8000, 2*time.Second)

		assert.NoError(t, err)
		assert.Equal(t, int32(2), mockConnector.calls.Load(), "a pod-state 429 must be retried on the next pair")
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, `{"id":"resp_429_retry"}`, w.Body.String())
	})

	t.Run("retries a 400 and succeeds on the second pair (mixed-limit recovery)", func(t *testing.T) {
		store := datastore.New()
		router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
		ctx := &framework.Context{
			Model:       "responses-model",
			PrefillPods: []*datastore.PodInfo{info1, info2},
			DecodePods:  []*datastore.PodInfo{info1, info2},
		}

		mockConnector := &mockKVConnector{}
		mockConnector.proxyHandler = func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
			// First pair rejects with 400 (older/smaller context limit), second pair succeeds.
			if mockConnector.calls.Load() == 1 {
				return 0, &connectors.DecodeUpstreamError{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{},
					Body:       []byte(`{"error":"maximum context length exceeded"}`),
				}
			}
			c.Writer.WriteHeader(http.StatusOK)
			_, _ = c.Writer.Write([]byte(`{"id":"resp_429_retry"}`))
			return 7, nil
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest("POST", "/v1/responses", bytes.NewBufferString(`{"model":"responses-model"}`))

		err := router.proxyToPDDisaggregated(c, c.Request, ctx, mockConnector, ModelRequest{"model": "responses-model"}, 8000, 2*time.Second)

		assert.NoError(t, err)
		assert.Equal(t, int32(2), mockConnector.calls.Load(), "a 400 from one pair must be retried on the next pair")
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, `{"id":"resp_429_retry"}`, w.Body.String())
	})
}

func TestRouter_ProxyToPDDisaggregated_NonRetryableError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-1", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "pod-2", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.2"},
	}
	info1 := &datastore.PodInfo{Pod: pod1}
	info2 := &datastore.PodInfo{Pod: pod2}

	t.Run("non-retryable error is returned immediately without retrying", func(t *testing.T) {
		store := datastore.New()
		router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
		ctx := &framework.Context{
			Model:       "test-model",
			PrefillPods: []*datastore.PodInfo{info1, info2},
			DecodePods:  []*datastore.PodInfo{info1, info2},
		}

		mockConnector := &mockKVConnector{}
		buildErr := &connectors.NonRetryableError{Err: fmt.Errorf("failed to marshal request body: json: unsupported type")}
		mockConnector.proxyHandler = func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
			return 0, buildErr
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(`{"model":"test-model"}`))

		err := router.proxyToPDDisaggregated(c, c.Request, ctx, mockConnector, ModelRequest{"model": "test-model"}, 8000, 2*time.Second)

		assert.Error(t, err)
		var nonRetryable *connectors.NonRetryableError
		assert.ErrorAs(t, err, &nonRetryable, "error must be a NonRetryableError")
		assert.Equal(t, int32(1), mockConnector.calls.Load(), "must not retry a non-retryable error")
	})

	t.Run("transient upstream error is still retried", func(t *testing.T) {
		store := datastore.New()
		router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())
		ctx := &framework.Context{
			Model:       "test-model",
			PrefillPods: []*datastore.PodInfo{info1, info2},
			DecodePods:  []*datastore.PodInfo{info1, info2},
		}

		mockConnector := &mockKVConnector{}
		mockConnector.proxyHandler = func(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, hooks *connectors.OnFlightHooks) (int, error) {
			return 0, fmt.Errorf("connection refused")
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request, _ = http.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(`{"model":"test-model"}`))

		err := router.proxyToPDDisaggregated(c, c.Request, ctx, mockConnector, ModelRequest{"model": "test-model"}, 8000, 2*time.Second)

		assert.Error(t, err)
		assert.Equal(t, int32(2), mockConnector.calls.Load(), "transient errors must still be retried across all pod pairs")
	})
}

func TestRouter_ProxyToPDDisaggregated_DoesNotRetryAfterClientCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	pod1 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name: "pod-1", Namespace: "default",
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.1"},
	}

	pod2 := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name: "pod-2", Namespace: "default",
		},
		Status: corev1.PodStatus{PodIP: "10.0.0.2"},
	}

	info1 := &datastore.PodInfo{Pod: pod1}
	info2 := &datastore.PodInfo{Pod: pod2}

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	router.store = &noOpPodFlightAccountingStore{
		Store: store,
	}

	routeCtx := &framework.Context{
		Model:       "test-model",
		PrefillPods: []*datastore.PodInfo{info1, info2},
		DecodePods:  []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodPost,
		"/v1/chat/completions",
		bytes.NewBufferString(`{"model":"test-model"}`),
	)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	mockConnector := &mockKVConnector{}
	var activeContextCalls atomic.Int32

	mockConnector.proxyHandler = func(
		c *gin.Context,
		reqBody map[string]interface{},
		prefillAddr, decodeAddr string,
		hooks *connectors.OnFlightHooks,
	) (int, error) {
		if err := c.Request.Context().Err(); err != nil {
			return 0, err
		}

		activeContextCalls.Add(1)
		cancelRequest()
		return 0, c.Request.Context().Err()
	}

	err = router.proxyToPDDisaggregated(
		c,
		c.Request,
		routeCtx,
		mockConnector,
		ModelRequest{"model": "test-model"},
		8000,
		2*time.Second,
	)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), mockConnector.calls.Load())
	assert.Equal(t, int32(1), activeContextCalls.Load())
	assert.Empty(t, w.Body.String())
}

func TestRouter_ProxyToPDDisaggregated_RetriesWhenUpstreamReturnsContextCanceled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	info1, info2 := newCancellationTestPods()

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	routeCtx := &framework.Context{
		Model:       "test-model",
		PrefillPods: []*datastore.PodInfo{info1, info2},
		DecodePods:  []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"/v1/chat/completions",
	)

	mockConnector := &mockKVConnector{}
	var activeContextCalls atomic.Int32

	mockConnector.proxyHandler = func(
		c *gin.Context,
		reqBody map[string]interface{},
		prefillAddr, decodeAddr string,
		hooks *connectors.OnFlightHooks,
	) (int, error) {
		if err := c.Request.Context().Err(); err != nil {
			return 0, err
		}

		activeContextCalls.Add(1)

		if mockConnector.calls.Load() == 1 {
			return 0, context.Canceled
		}

		c.Writer.WriteHeader(http.StatusOK)
		_, _ = c.Writer.Write([]byte(`{"id":"retry-ok"}`))
		return 7, nil
	}

	err := router.proxyToPDDisaggregated(
		c,
		req,
		routeCtx,
		mockConnector,
		ModelRequest{"model": "test-model"},
		8000,
		2*time.Second,
	)

	require.NoError(t, err)
	assert.Equal(t, int32(2), mockConnector.calls.Load())
	assert.Equal(t, int32(2), activeContextCalls.Load())
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, `{"id":"retry-ok"}`, w.Body.String())
	assert.NoError(t, requestCtx.Err())
}

func TestRouter_ProxyToPDDisaggregated_RetriesAfterUpstreamTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)

	info1, info2 := newCancellationTestPods()

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	routeCtx := &framework.Context{
		Model:       "test-model",
		PrefillPods: []*datastore.PodInfo{info1, info2},
		DecodePods:  []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"/v1/chat/completions",
	)

	const upstreamTimeout = 100 * time.Millisecond

	mockConnector := &mockKVConnector{}
	var activeContextCalls atomic.Int32

	mockConnector.proxyHandler = func(
		c *gin.Context,
		reqBody map[string]interface{},
		prefillAddr, decodeAddr string,
		hooks *connectors.OnFlightHooks,
	) (int, error) {
		if err := c.Request.Context().Err(); err != nil {
			return 0, err
		}
		activeContextCalls.Add(1)

		if mockConnector.calls.Load() == 1 {
			attemptCtx, cancelAttempt := context.WithCancel(c.Request.Context())
			timer := time.AfterFunc(mockConnector.timeout, cancelAttempt)
			defer func() {
				timer.Stop()
				cancelAttempt()
			}()

			<-attemptCtx.Done()
			return 0, attemptCtx.Err()
		}

		c.Writer.WriteHeader(http.StatusOK)
		_, _ = c.Writer.Write([]byte(`{"id":"retry-ok"}`))
		return 7, nil
	}

	err := router.proxyToPDDisaggregated(
		c,
		req,
		routeCtx,
		mockConnector,
		ModelRequest{"model": "test-model"},
		8000,
		upstreamTimeout,
	)

	require.NoError(t, err)
	assert.Equal(t, int32(2), mockConnector.calls.Load())
	assert.Equal(t, int32(2), activeContextCalls.Load())
	assert.Equal(t, upstreamTimeout, mockConnector.timeout)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, `{"id":"retry-ok"}`, w.Body.String())
	assert.NoError(t, requestCtx.Err())
}

func TestRouter_ProxyToPDDisaggregated_DoesNotAttemptWhenClientAlreadyCancelled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	info1, info2 := newCancellationTestPods()

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	routeCtx := &framework.Context{
		Model:       "test-model",
		PrefillPods: []*datastore.PodInfo{info1, info2},
		DecodePods:  []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()

	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"/v1/chat/completions",
	)

	mockConnector := &mockKVConnector{}

	err := router.proxyToPDDisaggregated(
		c,
		req,
		routeCtx,
		mockConnector,
		ModelRequest{"model": "test-model"},
		8000,
		2*time.Second,
	)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(0), mockConnector.calls.Load())
	assert.Empty(t, w.Body.String())
}

func TestRouter_ProxyToPDDisaggregated_ReturnsCancellationWhenLastPairFails(t *testing.T) {
	gin.SetMode(gin.TestMode)

	info1, info2 := newCancellationTestPods()

	store := datastore.New()
	router := NewRouter(
		store,
		"../scheduler/testdata/configmap.yaml",
		common.NewTransportRegistry(),
	)

	router.store = &noOpPodFlightAccountingStore{Store: store}

	routeCtx := &framework.Context{
		Model:       "test-model",
		PrefillPods: []*datastore.PodInfo{info1, info2},
		DecodePods:  []*datastore.PodInfo{info1, info2},
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()

	c, w, req := newCancellationTestRequest(
		t,
		requestCtx,
		"/v1/chat/completions",
	)

	mockConnector := &mockKVConnector{}
	var activeContextCalls atomic.Int32

	mockConnector.proxyHandler = func(
		c *gin.Context,
		reqBody map[string]interface{},
		prefillAddr, decodeAddr string,
		hooks *connectors.OnFlightHooks,
	) (int, error) {
		if err := c.Request.Context().Err(); err != nil {
			return 0, err
		}

		activeContextCalls.Add(1)

		if mockConnector.calls.Load() == 2 {
			cancelRequest()
			return 0, fmt.Errorf("upstream transport failure")
		}

		return 0, fmt.Errorf("upstream temporary failure")
	}

	err := router.proxyToPDDisaggregated(
		c,
		req,
		routeCtx,
		mockConnector,
		ModelRequest{"model": "test-model"},
		8000,
		2*time.Second,
	)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(2), mockConnector.calls.Load())
	assert.Equal(t, int32(2), activeContextCalls.Load())
	assert.Empty(t, w.Body.String())
}

func TestResolveRequestedOutputTokens(t *testing.T) {
	tests := []struct {
		name        string
		req         ModelRequest
		isResponses bool
		want        float64
	}{
		{
			name: "nil request returns zero",
			req:  nil,
			want: 0,
		},
		{
			name: "missing both fields returns zero",
			req:  ModelRequest{"model": "fair-model"},
			want: 0,
		},
		{
			name: "uses max_tokens when max_completion_tokens is absent",
			req:  ModelRequest{"max_tokens": float64(128)},
			want: 128,
		},
		{
			name: "uses max_completion_tokens over max_tokens when both are present",
			req:  ModelRequest{"max_completion_tokens": float64(64), "max_tokens": float64(256)},
			want: 64,
		},
		{
			name: "nil max_completion_tokens falls back to max_tokens",
			req:  ModelRequest{"max_completion_tokens": nil, "max_tokens": float64(256)},
			want: 256,
		},
		{
			name: "explicit zero max_completion_tokens overrides max_tokens",
			req:  ModelRequest{"max_completion_tokens": float64(0), "max_tokens": float64(256)},
			want: 0,
		},
		{
			name: "negative max_completion_tokens yields zero without falling back to max_tokens",
			req:  ModelRequest{"max_completion_tokens": -10, "max_tokens": 256},
			want: 0,
		},
		{
			name: "non-numeric string max_completion_tokens yields zero",
			req:  ModelRequest{"max_completion_tokens": "100", "max_tokens": 256},
			want: 0,
		},
		{
			name: "bool max_completion_tokens yields zero",
			req:  ModelRequest{"max_completion_tokens": true, "max_tokens": 256},
			want: 0,
		},
		{
			name: "NaN and Inf values yield zero",
			req:  ModelRequest{"max_completion_tokens": math.NaN(), "max_tokens": math.Inf(1)},
			want: 0,
		},
		{
			name: "negative max_tokens yields zero",
			req:  ModelRequest{"max_tokens": -1},
			want: 0,
		},
		{
			name: "Inf max_tokens yields zero",
			req:  ModelRequest{"max_tokens": math.Inf(-1)},
			want: 0,
		},
		{
			name: "integer and json.Number counts are supported",
			req:  ModelRequest{"max_completion_tokens": json.Number("512")},
			want: 512,
		},
		{
			name: "invalid json.Number yields zero",
			req:  ModelRequest{"max_completion_tokens": json.Number("not-a-num")},
			want: 0,
		},
		{
			name: "float32 and uint counts are supported",
			req:  ModelRequest{"max_tokens": uint32(90)},
			want: 90,
		},
		{
			name:        "non-responses ignores max_output_tokens",
			req:         ModelRequest{"max_output_tokens": float64(200)},
			isResponses: false,
			want:        0,
		},
		{
			name:        "responses resolves max_output_tokens",
			req:         ModelRequest{"max_output_tokens": float64(180)},
			isResponses: true,
			want:        180,
		},
		{
			name:        "responses prefers max_output_tokens over max_completion_tokens and max_tokens",
			req:         ModelRequest{"max_output_tokens": float64(80), "max_completion_tokens": float64(160), "max_tokens": float64(320)},
			isResponses: true,
			want:        80,
		},
		{
			name:        "responses falls back from nil max_output_tokens",
			req:         ModelRequest{"max_output_tokens": nil, "max_tokens": float64(320)},
			isResponses: true,
			want:        320,
		},
		{
			name:        "responses invalid max_output_tokens yields zero without falling back",
			req:         ModelRequest{"max_output_tokens": -25, "max_tokens": float64(320)},
			isResponses: true,
			want:        0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolveRequestedOutputTokens(tt.req, tt.isResponses))
		})
	}

	t.Run("parsed from JSON request payload", func(t *testing.T) {
		var req ModelRequest
		err := json.Unmarshal([]byte(`{"model":"fair-model","max_completion_tokens":320,"max_tokens":640}`), &req)
		require.NoError(t, err)
		assert.Equal(t, float64(320), resolveRequestedOutputTokens(req, false))

		var nullFallback ModelRequest
		err = json.Unmarshal([]byte(`{"model":"fair-model","max_completion_tokens":null,"max_tokens":640}`), &nullFallback)
		require.NoError(t, err)
		assert.Equal(t, float64(640), resolveRequestedOutputTokens(nullFallback, false))
	})
}

type failingTokenCountStore struct {
	datastore.Store
	err error
}

func (s *failingTokenCountStore) GetTokenCount(user, model string) (float64, error) {
	return 0, s.err
}

func TestCalculateRequestPriority_WeightsAndHistory(t *testing.T) {
	t.Run("default weights combine historical usage and estimated request cost", func(t *testing.T) {
		t.Setenv("FAIRNESS_INPUT_TOKEN_WEIGHT", "")
		t.Setenv("FAIRNESS_OUTPUT_TOKEN_WEIGHT", "")
		router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
		defer backend.Close()

		// Record 100 input + 50 output = 100*1 + 50*2 = 200 historical weighted tokens.
		require.NoError(t, store.UpdateTokenCount("user-a", "fair-model", 100, 50))

		got := router.calculateRequestPriority("user-a", "fair-model", 40, ModelRequest{"max_completion_tokens": 30}, false)
		assert.Equal(t, 200.0, got.historicalUsage)
		assert.Equal(t, 40.0, got.inputTokens)
		assert.Equal(t, 30.0, got.requestedOutputTokens)
		assert.Equal(t, 100.0, got.estimatedRequestCost) // 1.0*40 + 2.0*30
		assert.Equal(t, 300.0, got.finalPriority)
	})

	t.Run("custom input output and request-count weights apply cleanly", func(t *testing.T) {
		t.Setenv("FAIRNESS_INPUT_TOKEN_WEIGHT", "0.5")
		t.Setenv("FAIRNESS_OUTPUT_TOKEN_WEIGHT", "4.0")
		t.Setenv("FAIRNESS_PRIORITY_TOKEN_WEIGHT", "1.0")
		t.Setenv("FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT", "10.0")
		router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
		defer backend.Close()

		// 20 input + 5 output -> weighted historical tokens = 20*0.5 + 5*4.0 = 30.0, requests = 1.
		require.NoError(t, store.UpdateTokenCount("user-a", "fair-model", 20, 5))

		got := router.calculateRequestPriority("user-a", "fair-model", 12, ModelRequest{"max_tokens": 10}, false)
		// historicalUsage = 30.0*1.0 + 1*10.0 = 40.0; estimatedRequestCost = 0.5*12 + 4.0*10 = 46.0.
		assert.Equal(t, 40.0, got.historicalUsage)
		assert.Equal(t, 46.0, got.estimatedRequestCost)
		assert.Equal(t, 86.0, got.finalPriority)
	})

	t.Run("invalid weight env vars fall back to defaults", func(t *testing.T) {
		t.Setenv("FAIRNESS_INPUT_TOKEN_WEIGHT", "-3")
		t.Setenv("FAIRNESS_OUTPUT_TOKEN_WEIGHT", "bad-float")
		router, _, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
		defer backend.Close()

		got := router.calculateRequestPriority("user-a", "fair-model", 10, ModelRequest{"max_tokens": 20}, false)
		// Defaults 1.0*10 + 2.0*20 = 50.0.
		assert.Equal(t, 50.0, got.estimatedRequestCost)
		assert.Equal(t, 50.0, got.finalPriority)
	})

	t.Run("missing or zero output budget falls back to input-only cost", func(t *testing.T) {
		router, _, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
		defer backend.Close()

		missingOut := router.calculateRequestPriority("user-a", "fair-model", 25, ModelRequest{}, false)
		assert.Equal(t, 25.0, missingOut.estimatedRequestCost)
		assert.Equal(t, 25.0, missingOut.finalPriority)

		zeroOut := router.calculateRequestPriority("user-a", "fair-model", 25, ModelRequest{"max_tokens": 0}, false)
		assert.Equal(t, 25.0, zeroOut.estimatedRequestCost)
		assert.Equal(t, 25.0, zeroOut.finalPriority)
	})

	t.Run("tracker error falls back to zero historical usage while keeping request cost", func(t *testing.T) {
		router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
		defer backend.Close()

		router.store = &failingTokenCountStore{Store: store, err: fmt.Errorf("tracker unavailable")}
		got := router.calculateRequestPriority("user-a", "fair-model", 15, ModelRequest{"max_completion_tokens": 5}, false)
		assert.Equal(t, 0.0, got.historicalUsage)
		assert.Equal(t, 25.0, got.estimatedRequestCost) // 1.0*15 + 2.0*5
		assert.Equal(t, 25.0, got.finalPriority)
	})

	t.Run("overflowing max_tokens saturates finitely below math.MaxFloat64", func(t *testing.T) {
		router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
		defer backend.Close()

		require.NoError(t, store.UpdateTokenCount("user-overflow", "fair-model", 100, 0))
		got := router.calculateRequestPriority("user-overflow", "fair-model", 10, ModelRequest{"max_tokens": 1e308}, false)
		assert.False(t, math.IsInf(got.estimatedRequestCost, 0))
		assert.False(t, math.IsInf(got.finalPriority, 0))
		assert.Greater(t, got.estimatedRequestCost, 0.0)
		assert.Equal(t, datastore.MaxAuthenticatedFairnessPriority, got.estimatedRequestCost)
		assert.Equal(t, datastore.MaxAuthenticatedFairnessPriority, got.finalPriority)
		assert.Less(t, got.finalPriority, math.MaxFloat64)
	})
}

type capturingEnqueueStore struct {
	datastore.Store
	captured []*datastore.Request
	err      error
}

func (s *capturingEnqueueStore) Enqueue(req *datastore.Request) error {
	s.captured = append(s.captured, req)
	if s.err != nil {
		return s.err
	}
	return s.Store.Enqueue(req)
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func runFairnessHandlerRequestWithPath(t *testing.T, router *Router, rawURL string, body string, userID string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req, err := http.NewRequest(http.MethodPost, rawURL, bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "req-fairness-cost-test")
	c.Request = req
	if userID != "" {
		c.Set(common.UserIdKey, userID)
	}
	router.HandlerFunc()(c)
	return w
}

func runFairnessHandlerRequest(t *testing.T, router *Router, body string, userID string) *httptest.ResponseRecorder {
	t.Helper()
	return runFairnessHandlerRequestWithPath(t, router, "http://router/v1/chat/completions", body, userID)
}

func TestRouter_HandlerFunc_FairnessRequestCostAndDebugLog(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prevFairness := EnableFairnessScheduling
	prevSessionBoost := EnableSessionBoost
	EnableFairnessScheduling = true
	EnableSessionBoost = false
	defer func() {
		EnableFairnessScheduling = prevFairness
		EnableSessionBoost = prevSessionBoost
	}()

	router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
	defer backend.Close()

	spy := &capturingEnqueueStore{
		Store: store,
		err:   fmt.Errorf("stop after capture"),
	}
	router.store = spy

	// Equal historical usage (0) for user-small and user-large:
	// user-small has small prompt and max_tokens=10, user-large has longer prompt and max_completion_tokens=200.
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hello world prompt","max_tokens":10}`, "user-small")
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"this is a much longer prompt to increase input token cost across the tokenizer","max_completion_tokens":200,"max_tokens":10}`, "user-large")
	// user-input-only omits output token budget.
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hello world prompt"}`, "user-input-only")
	// user-history has accumulated historical usage on top of request cost.
	require.NoError(t, store.UpdateTokenCount("user-history", "fair-model", 500, 0))
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hello world prompt","max_tokens":10}`, "user-history")
	// Unauthenticated user must retain math.MaxFloat64 and zero PriorityOffset.
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hello world prompt","max_tokens":50}`, "")

	require.Len(t, spy.captured, 5)
	smallReq := spy.captured[0]
	largeReq := spy.captured[1]
	inputOnlyReq := spy.captured[2]
	historyReq := spy.captured[3]
	unauthReq := spy.captured[4]

	assert.Less(t, smallReq.Priority, largeReq.Priority, "smaller request should get lower priority value (higher priority) at equal historical usage")
	assert.Less(t, smallReq.PriorityOffset, largeReq.PriorityOffset)
	assert.Equal(t, smallReq.Priority, smallReq.PriorityOffset, "with zero history, Priority should equal estimated request cost")
	assert.Equal(t, 20.0, smallReq.PriorityOffset-inputOnlyReq.PriorityOffset, "max_tokens=10 at default output weight 2.0 should add 20.0")
	assert.Greater(t, inputOnlyReq.Priority, 0.0, "missing output budget should still include positive input token cost")
	assert.Equal(t, 500.0+smallReq.PriorityOffset, historyReq.Priority)
	assert.Equal(t, smallReq.PriorityOffset, historyReq.PriorityOffset)
	assert.Equal(t, math.MaxFloat64, unauthReq.Priority)
	assert.Equal(t, 0.0, unauthReq.PriorityOffset)

	// Session-boost mode must bypass request-cost calculation and enqueue with priority 0.
	EnableSessionBoost = true
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hi","max_tokens":10}`, "user-small")
	EnableSessionBoost = false
	require.Len(t, spy.captured, 6)
	assert.Equal(t, 0.0, spy.captured[5].Priority)
	assert.Equal(t, 0.0, spy.captured[5].PriorityOffset)

	t.Run("klog V(4) gating emits priority breakdown only when V(4) is enabled", func(t *testing.T) {
		state := klog.CaptureState()
		defer state.Restore()

		origV := flag.Lookup("v").Value.String()
		defer func() { _ = flag.Set("v", origV) }()

		klog.LogToStderr(false)
		var buf syncLogBuffer
		klog.SetOutput(&buf)

		require.NoError(t, flag.Set("v", "4"))
		runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hi","max_completion_tokens":25}`, "user-log")
		klog.Flush()

		logOut := buf.String()
		for _, field := range []string{
			"calculated request priority:",
			"requestID=req-fairness-cost-test",
			"userID=user-log",
			"model=fair-model",
			"historicalUsage=",
			"inputTokens=",
			"requestedOutputTokens=25",
			"estimatedRequestCost=",
			"finalPriority=",
		} {
			assert.Contains(t, logOut, field)
		}

		buf.Reset()
		require.NoError(t, flag.Set("v", "3"))
		runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hi","max_completion_tokens":25}`, "user-log")
		klog.Flush()
		assert.NotContains(t, buf.String(), "calculated request priority:")
	})
}

func TestRouter_HandlerFunc_FairnessResponsesAndOverflow(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prevFairness := EnableFairnessScheduling
	prevSessionBoost := EnableSessionBoost
	EnableFairnessScheduling = true
	EnableSessionBoost = false
	defer func() {
		EnableFairnessScheduling = prevFairness
		EnableSessionBoost = prevSessionBoost
	}()

	router, store, backend := setupFairnessTestRouter(t, http.NotFoundHandler())
	defer backend.Close()

	spy := &capturingEnqueueStore{
		Store: store,
		err:   fmt.Errorf("stop after capture"),
	}
	router.store = spy

	// /v1/responses requests should incorporate max_output_tokens into request-cost priority.
	runFairnessHandlerRequestWithPath(t, router, "http://router/v1/responses", `{"model":"fair-model","input":"hello world prompt","max_output_tokens":10}`, "resp-small")
	runFairnessHandlerRequestWithPath(t, router, "http://router/v1/responses", `{"model":"fair-model","input":"hello world prompt","max_output_tokens":200}`, "resp-large")
	runFairnessHandlerRequestWithPath(t, router, "http://router/v1/responses", `{"model":"fair-model","input":"hello world prompt","max_output_tokens":-5}`, "resp-invalid")
	// Overflowing max_tokens must saturate below math.MaxFloat64 instead of producing +Inf.
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hello world prompt","max_tokens":1e308}`, "user-overflow")
	// Unauthenticated request stays strictly worse at math.MaxFloat64.
	runFairnessHandlerRequest(t, router, `{"model":"fair-model","prompt":"hello world prompt","max_tokens":10}`, "")

	require.Len(t, spy.captured, 5)
	smallResp := spy.captured[0]
	largeResp := spy.captured[1]
	invalidResp := spy.captured[2]
	overflowReq := spy.captured[3]
	unauthReq := spy.captured[4]

	assert.Less(t, smallResp.Priority, largeResp.Priority)
	assert.Equal(t, 380.0, largeResp.PriorityOffset-smallResp.PriorityOffset, "200 vs 10 max_output_tokens at default weight 2.0 should add 380.0")
	assert.Equal(t, 20.0, smallResp.PriorityOffset-invalidResp.PriorityOffset, "invalid max_output_tokens should fall back to input-only cost")
	assert.Equal(t, datastore.MaxAuthenticatedFairnessPriority, overflowReq.Priority)
	assert.Equal(t, datastore.MaxAuthenticatedFairnessPriority, overflowReq.PriorityOffset)
	assert.Less(t, overflowReq.Priority, unauthReq.Priority)
	assert.Equal(t, math.MaxFloat64, unauthReq.Priority)
}
