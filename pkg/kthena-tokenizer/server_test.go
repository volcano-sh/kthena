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
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type staticReady bool

func (r staticReady) HasSynced() bool { return bool(r) }

// newTestServer returns a frontend whose manager routes "served" to the given
// fake renderer backend.
func newTestServer(t *testing.T, backend *httptest.Server) *Server {
	t.Helper()
	u, err := url.Parse(backend.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)

	cfg := Config{ProxyTimeout: 5 * time.Second}
	m := NewRendererManager(cfg)
	m.renderers["served"] = &renderer{model: "served", port: port, status: StatusReady}
	return NewServer(cfg, m, staticReady(true))
}

func TestServerProxiesTokenize(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/tokenize", r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		assert.Contains(t, string(body), `"served"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count": 3, "tokens": [1, 2, 3], "max_model_len": 4096}`))
	}))
	defer backend.Close()

	frontend := httptest.NewServer(newTestServer(t, backend).Handler())
	defer frontend.Close()

	resp, err := http.Post(frontend.URL+"/tokenize", "application/json",
		strings.NewReader(`{"model": "served", "prompt": "hello"}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var parsed struct {
		Count  int   `json:"count"`
		Tokens []int `json:"tokens"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&parsed))
	assert.Equal(t, 3, parsed.Count)
	assert.Equal(t, []int{1, 2, 3}, parsed.Tokens)
}

func TestServerProxiesRender(t *testing.T) {
	const rendered = `{"token_ids": [1, 9, 9, 2], "features": {"mm_hashes": {"image": ["h"]}, "mm_placeholders": {"image": [{"offset": 1, "length": 2}]}}}`
	for _, path := range []string{"/v1/chat/completions/render", "/v1/responses/render", "/v1/messages/render"} {
		t.Run(path, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, path, r.URL.Path)
				body, _ := io.ReadAll(r.Body)
				assert.Contains(t, string(body), `"mm_payload": "none"`)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(rendered))
			}))
			defer backend.Close()

			frontend := httptest.NewServer(newTestServer(t, backend).Handler())
			defer frontend.Close()

			resp, err := http.Post(frontend.URL+path, "application/json",
				strings.NewReader(`{"model": "served", "mm_payload": "none"}`))
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.JSONEq(t, rendered, string(body))
		})
	}
}

func TestServerRejectsBadRequests(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	defer backend.Close()
	frontend := httptest.NewServer(newTestServer(t, backend).Handler())
	defer frontend.Close()

	tests := []struct {
		name string
		body string
		want int
	}{
		{"invalid JSON", "not-json", http.StatusBadRequest},
		{"missing model", `{"prompt": "hello"}`, http.StatusBadRequest},
		{"unknown model", `{"model": "other", "prompt": "hi"}`, http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := http.Post(frontend.URL+"/tokenize", "application/json", strings.NewReader(tt.body))
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tt.want, resp.StatusCode)
		})
	}

	t.Run("method not allowed", func(t *testing.T) {
		resp, err := http.Get(frontend.URL + "/tokenize")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	})
}

func TestServerLimitsRequestBody(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()

	body := `{"model": "served", "prompt": "` + strings.Repeat("a", 64) + `"}`
	tests := []struct {
		name  string
		limit int64
		want  int
	}{
		{"default limit", 0, http.StatusOK},
		{"body within limit", int64(len(body)), http.StatusOK},
		{"body over limit", int64(len(body)) - 1, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, backend)
			s.config.MaxRequestBodyBytes = tt.limit
			frontend := httptest.NewServer(s.Handler())
			defer frontend.Close()

			resp, err := http.Post(frontend.URL+"/tokenize", "application/json", strings.NewReader(body))
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tt.want, resp.StatusCode)
		})
	}
}

func TestServerReportsBackendFailure(t *testing.T) {
	backend := httptest.NewServer(nil)
	frontend := httptest.NewServer(newTestServer(t, backend).Handler())
	defer frontend.Close()
	backend.Close() // renderer marked ready but unreachable

	resp, err := http.Post(frontend.URL+"/tokenize", "application/json",
		strings.NewReader(`{"model": "served", "prompt": "hello"}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
}

func TestServerModelsAndHealth(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	defer backend.Close()
	frontend := httptest.NewServer(newTestServer(t, backend).Handler())
	defer frontend.Close()

	resp, err := http.Get(frontend.URL + "/models")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var parsed struct {
		Models []RendererInfo `json:"models"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&parsed))
	require.Len(t, parsed.Models, 1)
	assert.Equal(t, "served", parsed.Models[0].Model)
	assert.Equal(t, string(StatusReady), parsed.Models[0].Status)

	for path, want := range map[string]int{"/healthz": http.StatusOK, "/readyz": http.StatusOK} {
		resp, err := http.Get(frontend.URL + path)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, want, resp.StatusCode, path)
	}
}

// The process exits once Run returns, so Run must not return while a request is
// still being served.
func TestServerRunWaitsForRequestsInFlight(t *testing.T) {
	for _, tt := range []struct {
		name     string
		inFlight bool
	}{
		{name: "idle server", inFlight: false},
		{name: "request in flight", inFlight: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			received, release := make(chan struct{}), make(chan struct{})
			backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				close(received)
				<-release
			}))
			defer backend.Close()

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			addr := listener.Addr().(*net.TCPAddr)
			require.NoError(t, listener.Close())

			s := newTestServer(t, backend)
			s.config.Host, s.config.Port = "127.0.0.1", addr.Port
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- s.Run(ctx) }()
			require.Eventually(t, func() bool {
				resp, err := http.Get("http://" + addr.String() + "/healthz")
				return err == nil && resp.Body.Close() == nil
			}, 5*time.Second, 10*time.Millisecond)

			if !tt.inFlight {
				cancel()
				require.NoError(t, <-stopped)
				return
			}
			status := make(chan int, 1)
			go func() {
				resp, err := http.Post("http://"+addr.String()+"/tokenize", "application/json",
					strings.NewReader(`{"model": "served", "prompt": "hello"}`))
				if assert.NoError(t, err) {
					_ = resp.Body.Close()
					status <- resp.StatusCode
				}
				close(status)
			}()
			<-received
			cancel()
			select {
			case <-stopped:
				t.Error("Run returned while a request was in flight")
				stopped <- nil
			case <-time.After(300 * time.Millisecond):
			}
			close(release)
			assert.Equal(t, http.StatusOK, <-status)
			require.NoError(t, <-stopped)
		})
	}
}

func TestServerReadyzWaitsForSync(t *testing.T) {
	cfg := Config{ProxyTimeout: time.Second}
	server := NewServer(cfg, NewRendererManager(cfg), staticReady(false))
	frontend := httptest.NewServer(server.Handler())
	defer frontend.Close()

	resp, err := http.Get(frontend.URL + "/readyz")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}
