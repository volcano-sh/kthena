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
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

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
		latency = `kthena_tokenizer_request_duration_seconds_count{code="200",model="served",path="/tokenize"}`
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
