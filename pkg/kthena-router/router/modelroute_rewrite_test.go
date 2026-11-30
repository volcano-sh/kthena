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
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
)

func uriRewrite(uri string) *aiv1alpha1.HTTPRewrite {
	return &aiv1alpha1.HTTPRewrite{URI: &uri}
}

func regexRewrite(match, rewrite string) *aiv1alpha1.HTTPRewrite {
	return &aiv1alpha1.HTTPRewrite{URIRegexRewrite: &aiv1alpha1.RegexRewrite{Match: match, Rewrite: rewrite}}
}

func TestRewriteModelRoutePath(t *testing.T) {
	prefix := func(p string) *aiv1alpha1.ModelMatch {
		return &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{Prefix: &p}}
	}
	tests := []struct {
		name string
		rule *aiv1alpha1.Rule
		path string
		want string
	}{
		{name: "nil rule", rule: nil, path: "/v1/chat/completions", want: "/v1/chat/completions"},
		{name: "no rewrite", rule: &aiv1alpha1.Rule{ModelMatch: prefix("/v1/a")}, path: "/v1/a/chat", want: "/v1/a/chat"},
		{name: "prefix replaced", rule: &aiv1alpha1.Rule{ModelMatch: prefix("/v1/tenant-a"), Rewrite: uriRewrite("/v1")},
			path: "/v1/tenant-a/chat/completions", want: "/v1/chat/completions"},
		{name: "prefix with trailing slash, replacement without", rule: &aiv1alpha1.Rule{ModelMatch: prefix("/v1/tenant-a/"), Rewrite: uriRewrite("/v1")},
			path: "/v1/tenant-a/chat/completions", want: "/v1/chat/completions"},
		{name: "replacement with trailing slash does not double it", rule: &aiv1alpha1.Rule{ModelMatch: prefix("/v1/tenant-a"), Rewrite: uriRewrite("/v1/")},
			path: "/v1/tenant-a/chat/completions", want: "/v1/chat/completions"},
		{name: "prefix and replacement with trailing slash", rule: &aiv1alpha1.Rule{ModelMatch: prefix("/v1/tenant-a/"), Rewrite: uriRewrite("/v1/")},
			path: "/v1/tenant-a/chat/completions", want: "/v1/chat/completions"},
		{name: "prefix stripped to root", rule: &aiv1alpha1.Rule{ModelMatch: prefix("/v1/tenant-a"), Rewrite: uriRewrite("/")},
			path: "/v1/tenant-a/v1/chat/completions", want: "/v1/chat/completions"},
		{name: "path equal to prefix", rule: &aiv1alpha1.Rule{ModelMatch: prefix("/v1/tenant-a"), Rewrite: uriRewrite("/v1/models")},
			path: "/v1/tenant-a", want: "/v1/models"},
		{name: "no uri match uses implicit root prefix", rule: &aiv1alpha1.Rule{Rewrite: uriRewrite("/engine")},
			path: "/v1/chat/completions", want: "/engine/v1/chat/completions"},
		{name: "empty uri match uses implicit root prefix",
			rule: &aiv1alpha1.Rule{ModelMatch: &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{}}, Rewrite: uriRewrite("/engine")},
			path: "/v1/chat/completions", want: "/engine/v1/chat/completions"},
		{name: "exact match replaces whole path",
			rule: &aiv1alpha1.Rule{ModelMatch: &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{Exact: stringPtr("/v1/custom/chat")}},
				Rewrite: uriRewrite("/v1/chat/completions")},
			path: "/v1/custom/chat", want: "/v1/chat/completions"},
		{name: "regex match with uri replaces whole path",
			rule: &aiv1alpha1.Rule{ModelMatch: &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{Regex: stringPtr("^/v1/[a-z]+/chat$")}},
				Rewrite: uriRewrite("/v1/chat/completions")},
			path: "/v1/abc/chat", want: "/v1/chat/completions"},
		{name: "regex rewrite with capture groups",
			rule: &aiv1alpha1.Rule{Rewrite: regexRewrite(`^/v1/tenants/([^/]+)/(.*)$`, `/v1/\2`)},
			path: "/v1/tenants/bigo/chat/completions", want: "/v1/chat/completions"},
		{name: "regex rewrite reorders groups",
			rule: &aiv1alpha1.Rule{Rewrite: regexRewrite(`^/v1/([^/]+)/([^/]+)$`, `/v1/\2/\1`)},
			path: "/v1/a/b", want: "/v1/b/a"},
		{name: "regex rewrite keeps literal dollar",
			rule: &aiv1alpha1.Rule{Rewrite: regexRewrite(`^/v1/x$`, `/v1/$1`)},
			path: "/v1/x", want: "/v1/$1"},
		{name: "regex rewrite without match keeps path",
			rule: &aiv1alpha1.Rule{Rewrite: regexRewrite(`^/v2/`, `/v1/`)},
			path: "/v1/chat/completions", want: "/v1/chat/completions"},
		{name: "regex rewrite result gets a leading slash",
			rule: &aiv1alpha1.Rule{Rewrite: regexRewrite(`^/v1/x/`, ``)},
			path: "/v1/x/chat", want: "/chat"},
		{name: "invalid regex keeps path",
			rule: &aiv1alpha1.Rule{Rewrite: regexRewrite(`[`, `/x`)},
			path: "/v1/chat", want: "/v1/chat"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, rewriteModelRoutePath(tt.rule, tt.path))
		})
	}
}

func TestIstioRewriteToGoTemplate(t *testing.T) {
	assert.Equal(t, "/v1/${2}/${1}", istioRewriteToGoTemplate(`/v1/\2/\1`))
	assert.Equal(t, "/a$$b", istioRewriteToGoTemplate(`/a$b`))
	assert.Equal(t, `/a\b`, istioRewriteToGoTemplate(`/a\\b`))
	assert.Equal(t, `/a\`, istioRewriteToGoTemplate(`/a\`))
}

// TestRouter_HandlerFunc_ModelRouteRewrite checks the path and query the model
// server receives when the matched ModelRoute rule has a rewrite.
func TestRouter_HandlerFunc_ModelRouteRewrite(t *testing.T) {
	tests := []struct {
		name        string
		modelMatch  *aiv1alpha1.ModelMatch
		rewrite     *aiv1alpha1.HTTPRewrite
		requestPath string
		wantPath    string
	}{
		{
			name:        "prefix rewrite",
			modelMatch:  &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{Prefix: stringPtr("/v1/tenant-a")}},
			rewrite:     uriRewrite("/v1"),
			requestPath: "/v1/tenant-a/chat/completions?trace=1",
			wantPath:    "/v1/chat/completions?trace=1",
		},
		{
			name:        "exact rewrite",
			modelMatch:  &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{Exact: stringPtr("/v1/custom/chat")}},
			rewrite:     uriRewrite("/v1/chat/completions"),
			requestPath: "/v1/custom/chat",
			wantPath:    "/v1/chat/completions",
		},
		{
			name:        "regex rewrite",
			modelMatch:  &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{Regex: stringPtr("^/v1/tenants/[^/]+/")}},
			rewrite:     regexRewrite(`^/v1/tenants/[^/]+/(.*)$`, `/v1/\1`),
			requestPath: "/v1/tenants/bigo/chat/completions",
			wantPath:    "/v1/chat/completions",
		},
		{
			name:        "no rewrite forwards the original path",
			modelMatch:  &aiv1alpha1.ModelMatch{Uri: &aiv1alpha1.StringMatch{Prefix: stringPtr("/v1/tenant-a")}},
			rewrite:     nil,
			requestPath: "/v1/tenant-a/chat/completions",
			wantPath:    "/v1/tenant-a/chat/completions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var gotPath string
			// withMetricsEndpoint only forwards a few paths, so record every
			// path the model server receives with a dedicated backend.
			gin.SetMode(gin.TestMode)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
					fmt.Fprint(w, "# TYPE up gauge\nup 1\n")
					return
				}
				mu.Lock()
				gotPath = r.URL.RequestURI()
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, `{"id":"ok"}`)
			}))
			defer backend.Close()
			store := datastore.New()
			router := NewRouter(store, "../scheduler/testdata/configmap.yaml", common.NewTransportRegistry())

			backendURL, _ := url.Parse(backend.URL)
			backendPort, _ := strconv.Atoi(backendURL.Port())

			modelServer := &aiv1alpha1.ModelServer{
				ObjectMeta: objMeta("ms-rewrite"),
				Spec: aiv1alpha1.ModelServerSpec{
					WorkloadPort:    aiv1alpha1.WorkloadPort{Port: int32(backendPort)},
					InferenceEngine: "vLLM",
				},
			}
			modelPod := &corev1.Pod{
				ObjectMeta: objMeta("ms-rewrite-pod"),
				Status:     corev1.PodStatus{PodIP: backendURL.Hostname(), Phase: corev1.PodRunning},
			}
			modelRoute := &aiv1alpha1.ModelRoute{
				ObjectMeta: objMeta("mr-rewrite"),
				Spec: aiv1alpha1.ModelRouteSpec{
					ModelName: "rewrite-model",
					Rules: []*aiv1alpha1.Rule{{
						ModelMatch:   tt.modelMatch,
						TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-rewrite"}},
						Rewrite:      tt.rewrite,
					}},
				},
			}
			store.AddOrUpdateModelServer(modelServer, sets.New(types.NamespacedName{Name: "ms-rewrite-pod", Namespace: "default"}))
			store.AddOrUpdatePod(modelPod, []*aiv1alpha1.ModelServer{modelServer})
			store.AddOrUpdateModelRoute(modelRoute)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest(http.MethodPost, tt.requestPath, bytes.NewBufferString(`{"model":"rewrite-model","prompt":"hello"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			router.HandlerFunc()(c)

			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.wantPath, gotPath)
		})
	}
}
