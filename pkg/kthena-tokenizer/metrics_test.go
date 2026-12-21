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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scrape returns the value of one series from the frontend's /metrics output,
// or 0 when the series is not there yet. series is the metric name followed by
// its labels in exposition order (sorted by label name).
func scrape(t *testing.T, frontendURL, series string) float64 {
	t.Helper()
	resp, err := http.Get(frontendURL + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	match := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`).FindSubmatch(body)
	if match == nil {
		return 0
	}
	value, err := strconv.ParseFloat(string(match[1]), 64)
	require.NoError(t, err)
	return value
}

func TestServerRecordsRequestMetrics(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer backend.Close()
	unreachable := httptest.NewServer(nil)
	unreachable.Close()

	newFrontend := func(backend *httptest.Server) *httptest.Server {
		s := newTestServer(t, backend)
		s.config.MaxRequestBodyBytes = 1024
		return httptest.NewServer(s.Handler())
	}
	up := newFrontend(backend)
	defer up.Close()
	down := newFrontend(unreachable)
	defer down.Close()

	const served = `{"model": "served", "prompt": "hi"}`
	tests := []struct {
		name     string
		frontend *httptest.Server
		method   string
		path     string
		body     string
		code     int
		model    string
	}{
		{"tokenize", up, http.MethodPost, "/tokenize", served, http.StatusOK, "served"},
		{"detokenize", up, http.MethodPost, "/detokenize", `{"model": "served", "tokens": [1]}`, http.StatusOK, "served"},
		{"chat completions render", up, http.MethodPost, "/v1/chat/completions/render", served, http.StatusOK, "served"},
		{"responses render", up, http.MethodPost, "/v1/responses/render", served, http.StatusOK, "served"},
		{"messages render", up, http.MethodPost, "/v1/messages/render", served, http.StatusOK, "served"},
		{"invalid JSON", up, http.MethodPost, "/tokenize", "not json", http.StatusBadRequest, otherModel},
		{"method not allowed", up, http.MethodGet, "/detokenize", "", http.StatusMethodNotAllowed, otherModel},
		{"body too large", up, http.MethodPost, "/v1/responses/render", strings.Repeat("a", 2048), http.StatusRequestEntityTooLarge, otherModel},
		// Unconfigured model names share the "other" label instead of adding series.
		{"unconfigured model", up, http.MethodPost, "/v1/messages/render", `{"model": "random-name", "prompt": "hi"}`, http.StatusServiceUnavailable, otherModel},
		{"renderer unreachable", down, http.MethodPost, "/v1/chat/completions/render", served, http.StatusBadGateway, "served"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labels := fmt.Sprintf(`{code="%d",model="%s",path="%s"}`, tt.code, tt.model, tt.path)
			count := "kthena_tokenizer_requests_total" + labels
			latency := "kthena_tokenizer_request_duration_seconds_count" + labels
			countBefore := scrape(t, tt.frontend.URL, count)
			latencyBefore := scrape(t, tt.frontend.URL, latency)

			req, err := http.NewRequest(tt.method, tt.frontend.URL+tt.path, strings.NewReader(tt.body))
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			require.Equal(t, tt.code, resp.StatusCode)

			assert.Equal(t, countBefore+1, scrape(t, tt.frontend.URL, count))
			assert.Equal(t, latencyBefore+1, scrape(t, tt.frontend.URL, latency))
		})
	}
	assert.Zero(t, scrape(t, up.URL, `kthena_tokenizer_requests_total{code="503",model="random-name",path="/v1/messages/render"}`))
}

func TestMetricsRecorderSupportsResponseController(t *testing.T) {
	errs := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &metricsRecorder{ResponseWriter: w}
		errs <- http.NewResponseController(rec).SetWriteDeadline(time.Now().Add(time.Second))
	}))
	defer server.Close()

	resp, err := http.Get(server.URL)
	require.NoError(t, err)
	resp.Body.Close()
	assert.NoError(t, <-errs)
}
