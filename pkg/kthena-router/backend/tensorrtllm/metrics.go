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
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/vllm"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

// Synthetic gauge names used after converting trtllm-serve JSON /metrics
// into MetricFamily values for the shared MetricsProvider interface.
var (
	KVCacheUsage      = "trtllm:kv_cache_usage_perc"
	RequestWaitingNum = "trtllm:num_requests_waiting"
	RequestRunningNum = "trtllm:num_requests_running"
)

// Latency histograms that trtllm-serve exposes on /prometheus/metrics when
// return_perf_metrics is enabled. v1.2.0 added the trtllm_ prefix, and v1.1.0
// serves the same histograms without it.
var (
	TTFT       = "trtllm_time_to_first_token_seconds"
	TPOT       = "trtllm_time_per_output_token_seconds"
	LegacyTTFT = "time_to_first_token_seconds"
	LegacyTPOT = "time_per_output_token_seconds"
)

var (
	// HistogramMetrics lists, for each router metric, the names it is read
	// from, in order of preference.
	HistogramMetrics = []struct {
		Name    string
		Sources []string
	}{
		{Name: utils.TTFT, Sources: []string{TTFT, LegacyTTFT}},
		{Name: utils.TPOT, Sources: []string{TPOT, LegacyTPOT}},
	}

	CounterAndGaugeMetrics = []string{
		KVCacheUsage,
		RequestWaitingNum,
		RequestRunningNum,
	}

	mapOfMetricsName = map[string]string{
		KVCacheUsage:      utils.KVCacheUsage,
		RequestWaitingNum: utils.RequestWaitingNum,
		RequestRunningNum: utils.RequestRunningNum,
	}
)

// iterStats mirrors the JSON objects returned by trtllm-serve GET /metrics.
// Fields are optional because the payload evolves across releases.
type iterStats struct {
	NumActiveRequests *float64      `json:"numActiveRequests"`
	NumQueuedRequests *float64      `json:"numQueuedRequests"`
	KVCacheStats      *kvCacheStats `json:"kvCacheStats"`
}

type kvCacheStats struct {
	FreeNumBlocks *float64 `json:"freeNumBlocks"`
	MaxNumBlocks  *float64 `json:"maxNumBlocks"`
	UsedNumBlocks *float64 `json:"usedNumBlocks"`
}

type tensorrtllmEngine struct{}

func NewTensorRTLLMEngine() *tensorrtllmEngine {
	return &tensorrtllmEngine{}
}

func (engine *tensorrtllmEngine) GetPodMetrics(pod *corev1.Pod, port uint32) (map[string]*dto.MetricFamily, error) {
	if port == 0 {
		port = 8000
	}
	url := metrics.PodEndpointURL(pod.Status.PodIP, port, "/metrics")
	allMetrics, err := fetchJSONMetrics(url)
	if err != nil {
		return nil, err
	}

	// The latency histograms are only served with return_perf_metrics enabled,
	// and not at all before v1.1.0. Without them the pod keeps the gauges.
	promURL := metrics.PodEndpointURL(pod.Status.PodIP, port, "/prometheus/metrics")
	promMetrics, err := metrics.ParseMetricsURL(promURL)
	if err != nil {
		klog.V(4).Infof("no TensorRT-LLM latency histograms for pod %s/%s: %v", pod.Namespace, pod.Name, err)
		return allMetrics, nil
	}
	for _, metric := range HistogramMetrics {
		for _, source := range metric.Sources {
			if family, ok := promMetrics[source]; ok {
				allMetrics[source] = family
			}
		}
	}
	return allMetrics, nil
}

func fetchJSONMetrics(url string) (map[string]*dto.MetricFamily, error) {
	resp, err := metrics.HTTPClient().Get(url)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch metrics from %s: %v", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch metrics from %s: HTTP %d", url, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	return parseIterStatsJSON(body)
}

// parseIterStatsJSON converts a trtllm-serve /metrics JSON array into gauge
// MetricFamilies. An empty array (no new iterations since last poll) yields
// an empty map so the router can keep prior scores.
func parseIterStatsJSON(body []byte) (map[string]*dto.MetricFamily, error) {
	var samples []iterStats
	if err := json.Unmarshal(body, &samples); err != nil {
		return nil, fmt.Errorf("error parsing tensorrt-llm metrics JSON: %v", err)
	}
	if len(samples) == 0 {
		return map[string]*dto.MetricFamily{}, nil
	}

	// /metrics drains a queue; use the newest sample for current load.
	latest := samples[len(samples)-1]
	out := make(map[string]*dto.MetricFamily)

	if latest.NumActiveRequests != nil {
		out[RequestRunningNum] = gaugeFamily(*latest.NumActiveRequests)
	}
	if latest.NumQueuedRequests != nil {
		out[RequestWaitingNum] = gaugeFamily(*latest.NumQueuedRequests)
	}
	if usage, ok := kvUsageFraction(latest.KVCacheStats); ok {
		out[KVCacheUsage] = gaugeFamily(usage)
	}

	return out, nil
}

func kvUsageFraction(stats *kvCacheStats) (float64, bool) {
	if stats == nil || stats.MaxNumBlocks == nil || *stats.MaxNumBlocks <= 0 {
		return 0, false
	}
	used := 0.0
	if stats.UsedNumBlocks != nil {
		used = *stats.UsedNumBlocks
	} else if stats.FreeNumBlocks != nil {
		used = *stats.MaxNumBlocks - *stats.FreeNumBlocks
	} else {
		return 0, false
	}
	return used / *stats.MaxNumBlocks, true
}

func gaugeFamily(value float64) *dto.MetricFamily {
	v := value
	return &dto.MetricFamily{
		Metric: []*dto.Metric{
			{Gauge: &dto.Gauge{Value: &v}},
		},
	}
}

func (engine *tensorrtllmEngine) GetCountMetricsInfo(allMetrics map[string]*dto.MetricFamily) map[string]float64 {
	wantMetrics := make(map[string]float64)
	for _, metricName := range CounterAndGaugeMetrics {
		metricInfo, exist := allMetrics[metricName]
		if !exist {
			continue
		}
		for _, metric := range metricInfo.Metric {
			wantMetrics[mapOfMetricsName[metricName]] = metric.GetGauge().GetValue()
		}
	}
	return wantMetrics
}

func (engine *tensorrtllmEngine) GetHistogramPodMetrics(
	allMetrics map[string]*dto.MetricFamily,
	previousHistogram map[string]*dto.Histogram,
) (map[string]float64, map[string]*dto.Histogram) {
	wantMetrics := make(map[string]float64)
	histogramMetrics := make(map[string]*dto.Histogram)
	for _, metric := range HistogramMetrics {
		var metricInfo *dto.MetricFamily
		for _, source := range metric.Sources {
			if family, ok := allMetrics[source]; ok && len(family.Metric) > 0 {
				metricInfo = family
				break
			}
		}
		if metricInfo == nil {
			continue
		}
		name := metric.Name
		histogramMetrics[name] = metrics.MergeHistograms(metricInfo.Metric)
		for _, m := range metricInfo.Metric {
			histogramMetrics[metrics.SeriesKey(name, m)] = m.GetHistogram()
		}
		if previousHistogram[name] == nil {
			// Ignore the effects of history and give each pod a fair chance at the initial.
			wantMetrics[name] = float64(0.0)
		} else {
			wantMetrics[name] = metrics.SeriesPeriodAvg(name, metricInfo.Metric, previousHistogram)
		}
	}
	if len(histogramMetrics) == 0 {
		// /prometheus/metrics failed or is off. Return nil so the store keeps
		// the last histograms as the baseline for the next good scrape.
		return wantMetrics, nil
	}
	return wantMetrics, histogramMetrics
}

func (engine *tensorrtllmEngine) GetPodModels(pod *corev1.Pod, port uint32) ([]string, error) {
	if port == 0 {
		port = 8000
	}
	return vllm.FetchPodModels(pod.Status.PodIP, port)
}
