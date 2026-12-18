/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

    10|Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tensorrtllm

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

func TestParseIterStatsJSON(t *testing.T) {
	body := []byte(`[
		{
			"numActiveRequests": 1,
			"numQueuedRequests": 2,
			"kvCacheStats": {
				"freeNumBlocks": 97,
				"maxNumBlocks": 100,
				"usedNumBlocks": 3
			}
		},
		{
			"numActiveRequests": 4,
			"numQueuedRequests": 0,
			"kvCacheStats": {
				"freeNumBlocks": 50,
				"maxNumBlocks": 100,
				"usedNumBlocks": 50
			}
		}
	]`)

	got, err := parseIterStatsJSON(body)
	require.NoError(t, err)
	require.Len(t, got, 3)

	engine := NewTensorRTLLMEngine()
	info := engine.GetCountMetricsInfo(got)
	assert.InDelta(t, 4.0, info[utils.RequestRunningNum], 1e-9)
	assert.InDelta(t, 0.0, info[utils.RequestWaitingNum], 1e-9)
	assert.InDelta(t, 0.5, info[utils.KVCacheUsage], 1e-9)
}

func TestParseIterStatsJSON_Empty(t *testing.T) {
	got, err := parseIterStatsJSON([]byte(`[]`))
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestParseIterStatsJSON_UsedFromFree(t *testing.T) {
	body := []byte(`[{
		"numActiveRequests": 1,
		"kvCacheStats": {"freeNumBlocks": 25, "maxNumBlocks": 100}
	}]`)
	got, err := parseIterStatsJSON(body)
	require.NoError(t, err)
	engine := NewTensorRTLLMEngine()
	info := engine.GetCountMetricsInfo(got)
	assert.InDelta(t, 0.75, info[utils.KVCacheUsage], 1e-9)
}

func TestGetCountMetricsInfo(t *testing.T) {
	engine := NewTensorRTLLMEngine()
	allMetrics := map[string]*dto.MetricFamily{
		KVCacheUsage:      gaugeFamily(0.25),
		RequestWaitingNum: gaugeFamily(3),
		RequestRunningNum: gaugeFamily(7),
	}
	got := engine.GetCountMetricsInfo(allMetrics)
	assert.InDelta(t, 0.25, got[utils.KVCacheUsage], 1e-9)
	assert.InDelta(t, 3.0, got[utils.RequestWaitingNum], 1e-9)
	assert.InDelta(t, 7.0, got[utils.RequestRunningNum], 1e-9)
}

func TestGetHistogramPodMetrics_Empty(t *testing.T) {
	engine := NewTensorRTLLMEngine()
	m, h := engine.GetHistogramPodMetrics(nil, nil)
	assert.Empty(t, m)
	assert.Empty(t, h)
}

// promHistogram renders one histogram series in the Prometheus text format, as
// trtllm-serve's /prometheus/metrics does.
func promHistogram(name string, sum float64, count int) string {
	labels := `engine_type="trtllm",model_name="model"`
	return fmt.Sprintf("# TYPE %[1]s histogram\n"+
		"%[1]s_bucket{%[2]s,le=\"+Inf\"} %[4]d\n"+
		"%[1]s_sum{%[2]s} %[3]g\n"+
		"%[1]s_count{%[2]s} %[4]d\n", name, labels, sum, count)
}

// newTRTLLMServer serves trtllm-serve's /metrics JSON, and the text that prom
// holds on /prometheus/metrics. An empty text answers 404, as trtllm-serve
// does without return_perf_metrics.
func newTRTLLMServer(t *testing.T, prom *atomic.Value) (*corev1.Pod, uint32) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, `[{"numActiveRequests": 4, "numQueuedRequests": 1}]`)
		case "/prometheus/metrics":
			text, _ := prom.Load().(string)
			if text == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, text)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "trtllm"},
		Status:     corev1.PodStatus{PodIP: u.Hostname()},
	}
	return pod, uint32(port)
}

func TestGetPodMetricsReadsLatencyHistograms(t *testing.T) {
	tests := []struct {
		name       string
		ttft, tpot string
	}{
		{name: "v1.2.0 names", ttft: TTFT, tpot: TPOT},
		{name: "v1.1.0 names", ttft: LegacyTTFT, tpot: LegacyTPOT},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var prom atomic.Value
			prom.Store(promHistogram(tt.ttft, 0.3, 2) + promHistogram(tt.tpot, 0.04, 4))
			pod, port := newTRTLLMServer(t, &prom)
			engine := NewTensorRTLLMEngine()

			allMetrics, err := engine.GetPodMetrics(pod, port)
			require.NoError(t, err)
			assert.InDelta(t, 4.0, engine.GetCountMetricsInfo(allMetrics)[utils.RequestRunningNum], 1e-9)
			// The first scrape has no previous histogram, so the averages are zero.
			got, histograms := engine.GetHistogramPodMetrics(allMetrics, nil)
			assert.Equal(t, map[string]float64{utils.TTFT: 0, utils.TPOT: 0}, got)
			require.Contains(t, histograms, utils.TTFT)
			require.Contains(t, histograms, utils.TPOT)

			// The next scrape reports the average of the requests in between.
			prom.Store(promHistogram(tt.ttft, 1.3, 4) + promHistogram(tt.tpot, 0.14, 6))
			allMetrics, err = engine.GetPodMetrics(pod, port)
			require.NoError(t, err)
			got, _ = engine.GetHistogramPodMetrics(allMetrics, histograms)
			assert.InDelta(t, 0.5, got[utils.TTFT], 1e-9)
			assert.InDelta(t, 0.05, got[utils.TPOT], 1e-9)
		})
	}
}

func TestGetPodMetricsWithoutPrometheusEndpoint(t *testing.T) {
	var prom atomic.Value
	pod, port := newTRTLLMServer(t, &prom)
	engine := NewTensorRTLLMEngine()

	allMetrics, err := engine.GetPodMetrics(pod, port)
	require.NoError(t, err)
	assert.InDelta(t, 4.0, engine.GetCountMetricsInfo(allMetrics)[utils.RequestRunningNum], 1e-9)
	got, histograms := engine.GetHistogramPodMetrics(allMetrics, nil)
	assert.Empty(t, got)
	assert.Nil(t, histograms)
}

func TestGetHistogramPodMetricsPrefersPrefixedNames(t *testing.T) {
	var prom atomic.Value
	prom.Store(promHistogram(TTFT, 0.3, 2) + promHistogram(LegacyTTFT, 9, 2))
	pod, port := newTRTLLMServer(t, &prom)
	engine := NewTensorRTLLMEngine()

	allMetrics, err := engine.GetPodMetrics(pod, port)
	require.NoError(t, err)
	_, histograms := engine.GetHistogramPodMetrics(allMetrics, nil)
	require.Contains(t, histograms, utils.TTFT)
	assert.InDelta(t, 0.3, histograms[utils.TTFT].GetSampleSum(), 1e-9)
}

func TestGetPodMetricsKeepsBaselineWhenPrometheusScrapeFails(t *testing.T) {
	var prom atomic.Value
	prom.Store(promHistogram(TTFT, 0.3, 2) + promHistogram(TPOT, 0.04, 4))
	pod, port := newTRTLLMServer(t, &prom)
	engine := NewTensorRTLLMEngine()

	// The store keeps its last histograms when it gets nil, as updatePodMetrics does.
	scrape := func(previous map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
		allMetrics, err := engine.GetPodMetrics(pod, port)
		require.NoError(t, err)
		got, histograms := engine.GetHistogramPodMetrics(allMetrics, previous)
		if histograms == nil {
			return got, previous
		}
		return got, histograms
	}

	_, baseline := scrape(nil)
	require.Contains(t, baseline, utils.TTFT)

	// /prometheus/metrics fails, but /metrics still works.
	prom.Store("")
	got, kept := scrape(baseline)
	assert.NotContains(t, got, utils.TTFT)
	assert.NotContains(t, got, utils.TPOT)
	assert.Equal(t, baseline, kept)

	// The next good scrape averages the requests since the first scrape.
	prom.Store(promHistogram(TTFT, 1.3, 4) + promHistogram(TPOT, 0.14, 6))
	got, _ = scrape(kept)
	assert.InDelta(t, 0.5, got[utils.TTFT], 1e-9)
	assert.InDelta(t, 0.05, got[utils.TPOT], 1e-9)
}
