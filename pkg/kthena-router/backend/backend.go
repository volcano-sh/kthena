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

package backend

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/sglang"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/tensorrtllm"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/vllm"
)

type MetricsProvider interface {
	GetPodMetrics(pod *corev1.Pod, port uint32) (map[string]*dto.MetricFamily, error)
	GetPodModels(pod *corev1.Pod, port uint32) ([]string, error)
	GetCountMetricsInfo(allMetrics map[string]*dto.MetricFamily) map[string]float64
	GetHistogramPodMetrics(allMetrics map[string]*dto.MetricFamily, previousHistogram map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram)
}

var engineRegistry = map[string]MetricsProvider{
	"SGLang":      sglang.NewSglangEngine(),
	"vLLM":        vllm.NewVllmEngine(),
	"TensorRTLLM": tensorrtllm.NewTensorRTLLMEngine(),
}

func GetPodMetrics(engine string, pod *corev1.Pod, port uint32, previousHistogram map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
	provider, err := GetMetricsProvider(engine)
	if err != nil {
		klog.Errorf("Failed to get inference engine %s for pod %s: %v", engine, podRef(pod), err)
		return nil, nil
	}

	allMetrics, err := provider.GetPodMetrics(pod, port)
	if err != nil {
		warnIfTooLarge("/metrics", pod, err)
		klog.V(4).Infof("failed to get metrics of pod: %s/%s: %v", pod.GetNamespace(), pod.GetName(), err)
		return nil, nil
	}

	countMetricsInfo := provider.GetCountMetricsInfo(allMetrics)
	histogramMetricsInfo, histogramMetrics := provider.GetHistogramPodMetrics(allMetrics, previousHistogram)

	for name, value := range histogramMetricsInfo {
		// Since the key in countMetricInfo must not be the same as the key in histogramMetricsInfo.
		// You don't have to worry about overriding the value
		countMetricsInfo[name] = value
	}

	return countMetricsInfo, histogramMetrics
}

func GetMetricsProvider(engine string) (MetricsProvider, error) {
	if provider, exists := engineRegistry[engine]; exists {
		return provider, nil
	}
	return nil, fmt.Errorf("unsupported engine: %s", engine)
}

func GetPodModels(engine string, pod *corev1.Pod, port uint32) ([]string, error) {
	provider, err := GetMetricsProvider(engine)
	if err != nil {
		klog.Errorf("Failed to get inference engine %s for pod %s: %v", engine, podRef(pod), err)
		return nil, err
	}

	models, err := provider.GetPodModels(pod, port)
	if err != nil {
		warnIfTooLarge("/v1/models", pod, err)
	}
	return models, err
}

// Pods are scraped every second by default, so one pod and endpoint is only
// reported again after this long.
const tooLargeWarningInterval = time.Minute

var tooLargeWarnings sync.Map // "namespace/name path" -> time.Time

// warnIfTooLarge makes a response over the limit visible: the pod is then
// scheduled on its last known state, which looks like a wrong routing decision.
func warnIfTooLarge(path string, pod *corev1.Pod, err error) {
	var tooLarge *http.MaxBytesError
	if !errors.As(err, &tooLarge) {
		return
	}
	key, now := podRef(pod)+" "+path, time.Now()
	if last, ok := tooLargeWarnings.Load(key); ok && now.Sub(last.(time.Time)) < tooLargeWarningInterval {
		return
	}
	tooLargeWarnings.Store(key, now)
	klog.Warningf("Response of pod %s from %s is over %d bytes, keeping its previous state. Set %s to raise the limit.",
		podRef(pod), path, tooLarge.Limit, metrics.MaxResponseBytesEnv)
}

// podRef returns a "namespace/name" identifier for logging, tolerating a nil pod.
func podRef(pod *corev1.Pod) string {
	if pod == nil {
		return "<nil>"
	}
	return pod.GetNamespace() + "/" + pod.GetName()
}
