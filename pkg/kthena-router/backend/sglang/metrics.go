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

package sglang

import (
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"

	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/vllm"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

var (
	KVCacheUsage      = "sglang:token_usage"
	RequestWaitingNum = "sglang:num_queue_reqs"
	RequestRunningNum = "sglang:num_running_reqs"
	TPOT              = "sglang:inter_token_latency_seconds"
	TTFT              = "sglang:time_to_first_token_seconds"
)

var (
	CounterAndGaugeMetrics = []string{
		KVCacheUsage,
		RequestWaitingNum,
		RequestRunningNum,
	}

	HistogramMetrics = []string{
		TPOT,
		TTFT,
	}

	mapOfMetricsName = map[string]string{
		KVCacheUsage:      utils.KVCacheUsage,
		RequestWaitingNum: utils.RequestWaitingNum,
		RequestRunningNum: utils.RequestRunningNum,
		TPOT:              utils.TPOT,
		TTFT:              utils.TTFT,
	}
)

type sglangEngine struct {
	// The address of sglang's query metrics is http://{model server}:port/metrics
	// Default is 30000 if not specified

}

func NewSglangEngine() *sglangEngine {
	return &sglangEngine{}
}

func (engine *sglangEngine) GetPodMetrics(pod *corev1.Pod, port uint32) (map[string]*dto.MetricFamily, error) {
	if port == 0 {
		port = 30000
	}
	url := metrics.PodEndpointURL(pod.Status.PodIP, port, "/metrics")
	allMetrics, err := metrics.ParseMetricsURL(url)
	if err != nil {
		return nil, err
	}

	return allMetrics, nil
}

const (
	// priorityLabel is empty on a scheduler's total and carries the priority on
	// the breakdown SGLang reports beside it under priority scheduling, which
	// repeats requests the total already counts.
	priorityLabel = "priority"
	// dpRankLabel marks the only rank that holds requests of its own. Schedulers
	// differing by pipeline or tensor rank all report the same batch.
	dpRankLabel = "dp_rank"
)

func labelValue(metric *dto.Metric, name string) string {
	for _, label := range metric.GetLabel() {
		if label.GetName() == name {
			return label.GetValue()
		}
	}
	return ""
}

// schedulerTotals drops the per-priority breakdown, leaving each scheduler's total.
func schedulerTotals(series []*dto.Metric) []*dto.Metric {
	totals := make([]*dto.Metric, 0, len(series))
	for _, metric := range series {
		if labelValue(metric, priorityLabel) == "" {
			totals = append(totals, metric)
		}
	}
	return totals
}

// dataParallelTotals keeps one series per data parallel rank, so counts that
// every pipeline and tensor rank repeats are added up once. Which series stands
// for a rank does not matter as they report the same batch, only that the same
// one is picked every scrape. A pod without the label is a single rank.
func dataParallelTotals(series []*dto.Metric) []*dto.Metric {
	byRank := make(map[string]*dto.Metric, len(series))
	for _, metric := range series {
		rank := labelValue(metric, dpRankLabel)
		if seen, ok := byRank[rank]; !ok || metrics.SeriesKey("", metric) < metrics.SeriesKey("", seen) {
			byRank[rank] = metric
		}
	}
	totals := make([]*dto.Metric, 0, len(byRank))
	for _, metric := range byRank {
		totals = append(totals, metric)
	}
	return totals
}

func (engine *sglangEngine) GetCountMetricsInfo(allMetrics map[string]*dto.MetricFamily) map[string]float64 {
	wantMetrics := make(map[string]float64)
	for _, metricName := range CounterAndGaugeMetrics {
		metricInfo, exist := allMetrics[metricName]
		if !exist {
			continue
		}
		series := schedulerTotals(metricInfo.Metric)
		if len(series) == 0 {
			continue
		}
		if metricName == KVCacheUsage {
			// A ratio of each scheduler's own pool, so every one of them counts.
			var sum float64
			for _, metric := range series {
				sum += metric.GetGauge().GetValue()
			}
			wantMetrics[mapOfMetricsName[metricName]] = sum / float64(len(series))
			continue
		}
		var total float64
		for _, metric := range dataParallelTotals(series) {
			total += metric.GetGauge().GetValue()
		}
		wantMetrics[mapOfMetricsName[metricName]] = total
	}

	return wantMetrics
}

func (engine *sglangEngine) GetHistogramPodMetrics(allMetrics map[string]*dto.MetricFamily, previousHistogram map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
	wantMetrics := make(map[string]float64)
	histogramMetrics := make(map[string]*dto.Histogram)
	for _, metricName := range HistogramMetrics {
		metricInfo, exist := allMetrics[metricName]
		if !exist || len(metricInfo.Metric) == 0 {
			continue
		}
		name := mapOfMetricsName[metricName]
		histogramMetrics[name] = metrics.MergeHistograms(metricInfo.Metric)
		for _, metric := range metricInfo.Metric {
			histogramMetrics[metrics.SeriesKey(name, metric)] = metric.GetHistogram()
		}
		if previousHistogram[name] == nil {
			// Ignore the effects of history and give each pod a fair chance at the initial.
			wantMetrics[name] = float64(0.0)
		} else {
			wantMetrics[name] = metrics.SeriesPeriodAvg(name, metricInfo.Metric, previousHistogram)
		}
	}

	return wantMetrics, histogramMetrics
}

// GetPodModels retrieves the list of models from a pod running the sglang engine.
func (engine *sglangEngine) GetPodModels(pod *corev1.Pod, port uint32) ([]string, error) {
	if port == 0 {
		port = 30000
	}
	return vllm.FetchPodModels(pod.Status.PodIP, port)
}
