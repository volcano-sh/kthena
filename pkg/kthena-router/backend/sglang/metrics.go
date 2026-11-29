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

// priorityLabel carries the empty value on a scheduler's total and the priority
// on the per-priority breakdown SGLang adds alongside it under priority
// scheduling, so both series report the same requests.
const priorityLabel = "priority"

// schedulerTotals keeps one series per scheduler and drops the breakdown, which
// would otherwise be counted a second time.
func schedulerTotals(series []*dto.Metric) []*dto.Metric {
	totals := make([]*dto.Metric, 0, len(series))
	for _, metric := range series {
		if !isBreakdown(metric) {
			totals = append(totals, metric)
		}
	}
	return totals
}

func isBreakdown(metric *dto.Metric) bool {
	for _, label := range metric.GetLabel() {
		if label.GetName() == priorityLabel && label.GetValue() != "" {
			return true
		}
	}
	return false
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
		var total float64
		for _, metric := range series {
			total += metric.GetGauge().GetValue()
		}
		if metricName == KVCacheUsage {
			total /= float64(len(series))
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
