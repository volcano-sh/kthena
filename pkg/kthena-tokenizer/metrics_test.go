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
		_, _ = w.Write([]byte(`{"count": 1, "tokens": [1]}`))
	}))
	defer backend.Close()
	frontend := httptest.NewServer(newTestServer(t, backend).Handler())
	defer frontend.Close()

	post := func(body string) int {
		resp, err := http.Post(frontend.URL+"/tokenize", "application/json", strings.NewReader(body))
		require.NoError(t, err)
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	const (
		ok      = `kthena_tokenizer_requests_total{code="200",model="served",path="/tokenize"}`
		unknown = `kthena_tokenizer_requests_total{code="503",model="other",path="/tokenize"}`
		invalid = `kthena_tokenizer_requests_total{code="400",model="other",path="/tokenize"}`
		latency = `kthena_tokenizer_request_duration_seconds_count{model="served",path="/tokenize"}`
	)
	before := map[string]float64{}
	for _, series := range []string{ok, unknown, invalid, latency} {
		before[series] = scrape(t, frontend.URL, series)
	}

	require.Equal(t, http.StatusOK, post(`{"model": "served", "prompt": "hi"}`))
	require.Equal(t, http.StatusServiceUnavailable, post(`{"model": "random-name-1", "prompt": "hi"}`))
	require.Equal(t, http.StatusServiceUnavailable, post(`{"model": "random-name-2", "prompt": "hi"}`))
	require.Equal(t, http.StatusBadRequest, post(`not json`))

	assert.Equal(t, before[ok]+1, scrape(t, frontend.URL, ok))
	assert.Equal(t, before[latency]+1, scrape(t, frontend.URL, latency))
	// Unconfigured model names share the "other" label instead of adding series.
	assert.Equal(t, before[unknown]+2, scrape(t, frontend.URL, unknown))
	assert.Equal(t, before[invalid]+1, scrape(t, frontend.URL, invalid))
	assert.Zero(t, scrape(t, frontend.URL, `kthena_tokenizer_requests_total{code="503",model="random-name-1",path="/tokenize"}`))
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
	cfg := testConfig(t, 18390, map[string]string{model: "some/source"})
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

	m.SetModels(map[string]struct{}{model: {}})
	waitForStatus(t, m, model, StatusFailed)
	assert.True(t, statusIs(StatusFailed), "the status gauge reports the failed start")

	require.Eventually(t, func() bool {
		m.restartCrashed()
		_, ok := m.EndpointFor(model)
		return ok
	}, 20*time.Second, 100*time.Millisecond, "renderer did not recover after startup failure")
	assert.True(t, statusIs(StatusReady), "the status gauge follows the renderer to ready")

	restarts, found := scrapeSeries(t, fmt.Sprintf(`kthena_tokenizer_renderer_restarts_total{model=%q}`, model))
	require.True(t, found)
	infos := m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, float64(infos[0].Restarts), restarts, "the restart counter matches /models")
	starts, found := scrapeSeries(t, fmt.Sprintf(`kthena_tokenizer_renderer_startup_duration_seconds_count{model=%q}`, model))
	require.True(t, found)
	assert.Equal(t, 1.0, starts, "only the start that became healthy is timed")

	// Removing the model drops its series, so no stale gauge stays behind.
	m.SetModels(map[string]struct{}{})
	for _, s := range []RendererStatus{StatusLoading, StatusReady, StatusFailed} {
		_, found := scrapeSeries(t, statusSeries(model, s))
		assert.False(t, found, "status %s of a removed model is still exported", s)
	}
	_, found = scrapeSeries(t, fmt.Sprintf(`kthena_tokenizer_renderer_restarts_total{model=%q}`, model))
	assert.False(t, found)
}
