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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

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

// scrapeSeries returns the value of one series from the process metrics and
// whether it is present. series is written as in the exposition format.
func scrapeSeries(t *testing.T, series string) (float64, bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	promhttp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	match := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`).FindStringSubmatch(rec.Body.String())
	if match == nil {
		return 0, false
	}
	value, err := strconv.ParseFloat(match[1], 64)
	require.NoError(t, err)
	return value, true
}

func statusSeries(model string, status RendererStatus) string {
	return fmt.Sprintf(`kthena_tokenizer_renderer_status{model=%q,status=%q}`, model, status)
}

func TestRendererManagerRecordsLifecycleMetrics(t *testing.T) {
	const model = "metrics-model"
	// Take a free port: a fixed one can still be held by the renderer of a
	// previous run, since removing a model does not wait for its process to exit.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	cfg := testConfig(t, port, map[string]string{model: "some/source"})
	marker := filepath.Join(t.TempDir(), "started-once")
	// Fail the first start, then serve health (see TestRendererManagerRestartsStartupFailures).
	cfg.RendererCommand = []string{"sh", "-c", fmt.Sprintf(
		`if [ ! -f %q ]; then touch %q; exit 1; fi; exec %q -test.run=TestHelperRenderer -- "$@"`,
		marker, marker, os.Args[0]), "renderer"}
	m := NewRendererManager(cfg)
	defer m.shutdown()

	statusIs := func(want RendererStatus) bool {
		for _, s := range []RendererStatus{StatusLoading, StatusReady, StatusFailed} {
			value, found := scrapeSeries(t, statusSeries(model, s))
			if !found || (s == want) != (value == 1) {
				return false
			}
		}
		return true
	}

	restartsSeries := fmt.Sprintf(`kthena_tokenizer_renderer_restarts_total{model=%q}`, model)
	startsSeries := fmt.Sprintf(`kthena_tokenizer_renderer_startup_duration_seconds_count{model=%q}`, model)

	m.SetModels(map[string]struct{}{model: {}})
	waitForStatus(t, m, model, StatusFailed)
	assert.True(t, statusIs(StatusFailed), "the status gauge reports the failed start")
	// Zero series exist before the first restart and startup, so increase() counts them.
	for _, series := range []string{restartsSeries, startsSeries} {
		value, found := scrapeSeries(t, series)
		assert.True(t, found, "%s is not exported before it first changes", series)
		assert.Zero(t, value, series)
	}

	require.Eventually(t, func() bool {
		m.restartCrashed()
		_, ok := m.EndpointFor(model)
		return ok
	}, 20*time.Second, 100*time.Millisecond, "renderer did not recover after startup failure")
	assert.True(t, statusIs(StatusReady), "the status gauge follows the renderer to ready")

	restarts, found := scrapeSeries(t, restartsSeries)
	require.True(t, found)
	infos := m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, float64(infos[0].Restarts), restarts, "the restart counter matches /models")
	starts, found := scrapeSeries(t, startsSeries)
	require.True(t, found)
	assert.Equal(t, 1.0, starts, "only the start that became healthy is timed")

	// Removing the model drops its series, so no stale gauge stays behind.
	m.SetModels(map[string]struct{}{})
	for _, s := range []RendererStatus{StatusLoading, StatusReady, StatusFailed} {
		_, found := scrapeSeries(t, statusSeries(model, s))
		assert.False(t, found, "status %s of a removed model is still exported", s)
	}
	for _, series := range []string{restartsSeries, startsSeries} {
		_, found := scrapeSeries(t, series)
		assert.False(t, found, "%s of a removed model is still exported", series)
	}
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
