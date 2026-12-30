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

package datastore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/convert"
)

// ptr is a helper function to get pointer to a value
func ptr[T any](v T) *T {
	return &v
}

func TestParseMetricsScrapeInterval(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		expected time.Duration
	}{
		{
			name:     "default when env empty",
			envValue: "",
			expected: defaultMetricsScrapeInterval,
		},
		{
			name:     "valid duration 200ms",
			envValue: "200ms",
			expected: 200 * time.Millisecond,
		},
		{
			name:     "valid duration 500ms",
			envValue: "500ms",
			expected: 500 * time.Millisecond,
		},
		{
			name:     "valid duration 5s",
			envValue: "5s",
			expected: 5 * time.Second,
		},
		{
			name:     "invalid duration falls back to default",
			envValue: "notaduration",
			expected: defaultMetricsScrapeInterval,
		},
		{
			name:     "zero duration falls back to default",
			envValue: "0s",
			expected: defaultMetricsScrapeInterval,
		},
		{
			name:     "negative duration falls back to default",
			envValue: "-1s",
			expected: defaultMetricsScrapeInterval,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("METRICS_SCRAPE_INTERVAL", tc.envValue)
			got := parseMetricsScrapeInterval()
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestNewStoreUsesMetricsScrapeInterval(t *testing.T) {
	t.Setenv("METRICS_SCRAPE_INTERVAL", "2s")
	s := New().(*store)
	assert.Equal(t, 2*time.Second, s.metricsScrapeInterval)
}

func TestNewStoreUsesDefaultMetricsScrapeInterval(t *testing.T) {
	t.Setenv("METRICS_SCRAPE_INTERVAL", "")
	s := New().(*store)
	assert.Equal(t, defaultMetricsScrapeInterval, s.metricsScrapeInterval)
}

func TestCreateFairnessQueueConfig_RejectsInvalidWeights(t *testing.T) {
	t.Setenv("FAIRNESS_PRIORITY_TOKEN_WEIGHT", "NaN")
	t.Setenv("FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT", strconv.FormatFloat(math.Inf(1), 'f', -1, 64))

	cfg := createFairnessQueueConfig()
	defaultCfg := DefaultFairnessQueueConfig()

	if cfg.TokenWeight != defaultCfg.TokenWeight {
		t.Fatalf("Expected default token weight %v, got %v", defaultCfg.TokenWeight, cfg.TokenWeight)
	}
	if cfg.RequestNumWeight != defaultCfg.RequestNumWeight {
		t.Fatalf("Expected default request weight %v, got %v", defaultCfg.RequestNumWeight, cfg.RequestNumWeight)
	}

	t.Setenv("FAIRNESS_PRIORITY_TOKEN_WEIGHT", "-1")
	t.Setenv("FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT", "-2")
	cfg = createFairnessQueueConfig()
	if cfg.TokenWeight != defaultCfg.TokenWeight {
		t.Fatalf("Expected default token weight for negative alpha, got %v", cfg.TokenWeight)
	}
	if cfg.RequestNumWeight != defaultCfg.RequestNumWeight {
		t.Fatalf("Expected default request weight for negative beta, got %v", cfg.RequestNumWeight)
	}
}

func TestCreateTokenTrackerRejectsInvalidWeights(t *testing.T) {
	t.Setenv("FAIRNESS_INPUT_TOKEN_WEIGHT", "NaN")
	t.Setenv("FAIRNESS_OUTPUT_TOKEN_WEIGHT", strconv.FormatFloat(math.Inf(1), 'f', -1, 64))

	tracker := createTokenTracker().(*InMemorySlidingWindowTokenTracker)
	if tracker.inputTokenWeight != defaultInputTokenWeight {
		t.Fatalf("Expected default input token weight %v, got %v", defaultInputTokenWeight, tracker.inputTokenWeight)
	}
	if tracker.outputTokenWeight != defaultOutputTokenWeight {
		t.Fatalf("Expected default output token weight %v, got %v", defaultOutputTokenWeight, tracker.outputTokenWeight)
	}

	t.Setenv("FAIRNESS_INPUT_TOKEN_WEIGHT", "1.5")
	t.Setenv("FAIRNESS_OUTPUT_TOKEN_WEIGHT", "-2")

	tracker = createTokenTracker().(*InMemorySlidingWindowTokenTracker)
	if tracker.inputTokenWeight != 1.5 {
		t.Fatalf("Expected configured input token weight 1.5, got %v", tracker.inputTokenWeight)
	}
	if tracker.outputTokenWeight != defaultOutputTokenWeight {
		t.Fatalf("Expected default output token weight for negative value, got %v", tracker.outputTokenWeight)
	}
}

func Test_updateHistogramMetrics(t *testing.T) {
	sum1 := float64(2)
	count1 := uint64(2)
	sum2 := float64(1)
	count2 := uint64(1)
	type args struct {
		podinfo          *PodInfo
		histogramMetrics map[string]*dto.Histogram
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "update histogram metrics",
			args: args{
				podinfo: &PodInfo{
					TimePerOutputToken: &dto.Histogram{
						SampleSum:   &sum1,
						SampleCount: &count1,
					},
					TimeToFirstToken: &dto.Histogram{
						SampleSum:   &sum1,
						SampleCount: &count1,
					},
				},
				histogramMetrics: map[string]*dto.Histogram{
					utils.TPOT: {
						SampleSum:   &sum2,
						SampleCount: &count2,
					},
					utils.TTFT: {
						SampleSum:   &sum2,
						SampleCount: &count2,
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updateHistogramMetrics(tt.args.podinfo, tt.args.histogramMetrics)
			assert.Equal(t, tt.args.podinfo.TimePerOutputToken.SampleSum, &sum2)
			assert.Equal(t, tt.args.podinfo.TimePerOutputToken.SampleCount, &count2)
			assert.Equal(t, tt.args.podinfo.TimeToFirstToken.SampleSum, &sum2)
			assert.Equal(t, tt.args.podinfo.TimeToFirstToken.SampleCount, &count2)
		})
	}
}

func TestGetPreviousHistogram(t *testing.T) {
	sum1 := float64(2)
	count1 := uint64(2)

	type args struct {
		podinfo *PodInfo
	}
	tests := []struct {
		name string
		args args
		want map[string]*dto.Histogram
	}{
		{
			name: "get previous histogram",
			args: args{
				podinfo: &PodInfo{
					TimePerOutputToken: &dto.Histogram{
						SampleSum:   &sum1,
						SampleCount: &count1,
					},
					TimeToFirstToken: &dto.Histogram{
						SampleSum:   &sum1,
						SampleCount: &count1,
					},
				},
			},
			want: map[string]*dto.Histogram{
				utils.TPOT: {
					SampleSum:   &sum1,
					SampleCount: &count1,
				},
				utils.TTFT: {
					SampleSum:   &sum1,
					SampleCount: &count1,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getPreviousHistogram(tt.args.podinfo)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestHistogramSeriesKeptBetweenScrapes(t *testing.T) {
	sum := float64(4)
	count := uint64(2)
	histogram := &dto.Histogram{SampleSum: &sum, SampleCount: &count}
	seriesKey := utils.TPOT + `{engine="0"}`
	podinfo := &PodInfo{}

	updateHistogramMetrics(podinfo, map[string]*dto.Histogram{utils.TPOT: histogram, seriesKey: histogram})
	previous := getPreviousHistogram(podinfo)
	assert.Equal(t, histogram, previous[utils.TPOT])
	assert.Equal(t, histogram, previous[seriesKey])

	updateHistogramMetrics(podinfo, map[string]*dto.Histogram{utils.TPOT: histogram})
	assert.NotContains(t, getPreviousHistogram(podinfo), seriesKey)
}

func Test_updateGaugeMetricsInfo(t *testing.T) {
	// Non-zero values are written; TPOT/TTFT zero values are skipped (guard preserved).
	podinfo := &PodInfo{
		GPUCacheUsage:     0.5,
		RequestWaitingNum: 3,
		RequestRunningNum: 2,
		TPOT:              0.1,
		TTFT:              0.2,
	}
	metrics := map[string]float64{
		utils.KVCacheUsage:      0.9,
		utils.RequestWaitingNum: 10,
		utils.RequestRunningNum: 7,
		utils.TPOT:              0.0, // zero → skipped, TPOT unchanged
		utils.TTFT:              0.4,
	}
	updateGaugeMetricsInfo(podinfo, metrics)

	assert.Equal(t, 0.9, podinfo.GPUCacheUsage)
	assert.Equal(t, float64(10), podinfo.RequestWaitingNum)
	assert.Equal(t, float64(7), podinfo.RequestRunningNum)
	assert.Equal(t, 0.1, podinfo.TPOT) // unchanged, zero skipped
	assert.Equal(t, 0.4, podinfo.TTFT)
}

func BenchmarkUpdateGaugeMetricsInfo(b *testing.B) {
	podinfo := &PodInfo{}
	metrics := map[string]float64{
		utils.KVCacheUsage:      0.9,
		utils.RequestWaitingNum: 10,
		utils.RequestRunningNum: 7,
		utils.TPOT:              0.1,
		utils.TTFT:              0.2,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		updateGaugeMetricsInfo(podinfo, metrics)
	}
}

func TestStoreUpdatePodMetrics(t *testing.T) {
	sum1 := float64(1)
	count1 := uint64(1)
	sum2 := float64(2)
	count2 := uint64(2)
	podinfo := PodInfo{
		Pod: &corev1.Pod{
			Status: corev1.PodStatus{
				PodIP: "10.0.0.1",
			},
		},
		engine: "vLLM",
		TimePerOutputToken: &dto.Histogram{
			SampleSum:   &sum1,
			SampleCount: &count1,
		},
		TimeToFirstToken: &dto.Histogram{
			SampleSum:   &sum1,
			SampleCount: &count1,
		},
		GPUCacheUsage:     0.5,
		RequestWaitingNum: 10,
		RequestRunningNum: 5,
		TPOT:              100,
		TTFT:              200,
		modelServer: sets.New[types.NamespacedName](types.NamespacedName{
			Namespace: "default",
			Name:      "model1",
		}),
	}
	s := &store{
		pods:        sync.Map{},
		modelServer: sync.Map{},
		podRuntimeInspector: &fakePodRuntimeInspector{
			metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
				return map[string]float64{
						utils.KVCacheUsage:      0.8,
						utils.RequestWaitingNum: 15,
						utils.RequestRunningNum: 10,
						utils.TPOT:              120,
						utils.TTFT:              210,
					}, map[string]*dto.Histogram{
						utils.TPOT: {
							SampleSum:   &sum2,
							SampleCount: &count2,
						},
						utils.TTFT: {
							SampleSum:   &sum2,
							SampleCount: &count2,
						},
					}
			},
		},
	}

	podName := types.NamespacedName{
		Namespace: "default",
		Name:      "pod1",
	}
	modelServerName := types.NamespacedName{
		Namespace: "default",
		Name:      "model1",
	}

	s.pods.Store(podName, &podinfo)
	s.modelServer.Store(modelServerName, &modelServer{
		pods: sets.New[types.NamespacedName](podName),
	})

	s.updatePodMetrics(&podinfo)

	name := types.NamespacedName{
		Namespace: "default",
		Name:      "pod1",
	}

	// Get pod info from sync.Map
	if value, ok := s.pods.Load(name); ok {
		podInfo := value.(*PodInfo)
		assert.Equal(t, podInfo.GPUCacheUsage, 0.8)
		assert.Equal(t, podInfo.RequestWaitingNum, float64(15))
		assert.Equal(t, podInfo.RequestRunningNum, float64(10))
		assert.Equal(t, podInfo.TPOT, float64(120))
		assert.Equal(t, podInfo.TTFT, float64(210))
		assert.Equal(t, podInfo.TimePerOutputToken.SampleSum, &sum2)
		assert.Equal(t, podInfo.TimePerOutputToken.SampleCount, &count2)
		assert.Equal(t, podInfo.TimeToFirstToken.SampleSum, &sum2)
		assert.Equal(t, podInfo.TimeToFirstToken.SampleCount, &count2)
	} else {
		t.Errorf("Pod not found in store")
	}
}

func TestStoreAddOrUpdatePod(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod1",
		},
	}
	ms1 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "model1",
		},
	}
	ms2 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "model2",
		},
	}

	// Add model server first
	s.AddOrUpdateModelServer(ms1, nil)
	s.AddOrUpdateModelServer(ms2, nil)

	modelServers := []*aiv1alpha1.ModelServer{ms1, ms2}
	err := s.AddOrUpdatePod(pod, modelServers)
	assert.NoError(t, err)

	podName := utils.GetNamespaceName(pod)
	// Check pod is stored and references model servers
	if value, ok := s.pods.Load(podName); ok {
		podInfo := value.(*PodInfo)
		for _, ms := range modelServers {
			msName := utils.GetNamespaceName(ms)
			assert.True(t, podInfo.modelServer.Has(msName))
		}
		assert.Equal(t, podInfo.Pod.Name, pod.Name, "pod should be stored correctly")
		assert.Equal(t, podInfo.modelServer.Len(), 2, "pod should reference both model servers")
	} else {
		t.Errorf("Pod not found in store")
	}

	// Update pod with only one model server
	err = s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms1})
	assert.NoError(t, err)

	if value, ok := s.pods.Load(podName); ok {
		podInfo := value.(*PodInfo)
		assert.True(t, podInfo.modelServer.Has(utils.GetNamespaceName(ms1)))
		assert.False(t, podInfo.modelServer.Has(utils.GetNamespaceName(ms2)))
	}

	// Check model server references
	if value, ok := s.modelServer.Load(utils.GetNamespaceName(ms1)); ok {
		ms1Info := value.(*modelServer)
		assert.Equal(t, ms1Info.pods.Len(), 1, "model server 1 should still reference the pod")
	}
	if value, ok := s.modelServer.Load(utils.GetNamespaceName(ms2)); ok {
		ms2Info := value.(*modelServer)
		assert.Equal(t, ms2Info.pods.Len(), 0, "model server 2 should not reference the pod")
	}
}

func TestStoreRegisterCallbackUnregister(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}

	events := make(chan EventData, 1)
	unregister := s.RegisterCallback("Pod", func(data EventData) { events <- data })

	s.triggerCallbacks("Pod", EventData{EventType: EventAdd})
	select {
	case <-events:
	case <-time.After(time.Second):
		t.Fatal("registered callback did not fire")
	}

	// Unregistering twice is safe; the callback must not fire afterwards.
	unregister()
	unregister()
	s.triggerCallbacks("Pod", EventData{EventType: EventAdd})
	select {
	case <-events:
		t.Fatal("unregistered callback still fired")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestStoreUnregisterLeavesOtherCallbacks(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}

	events := make(chan string, 2)
	unregisterFirst := s.RegisterCallback("Pod", func(data EventData) { events <- "first" })
	s.RegisterCallback("Pod", func(data EventData) { events <- "second" })

	unregisterFirst()
	s.triggerCallbacks("Pod", EventData{EventType: EventAdd})

	select {
	case got := <-events:
		assert.Equal(t, "second", got)
	case <-time.After(time.Second):
		t.Fatal("remaining callback did not fire")
	}
	select {
	case got := <-events:
		t.Fatalf("unregistered callback still fired: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestStoreUnregisterStopsRealPodEvents(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}
	ms := &aiv1alpha1.ModelServer{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "model1"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod1"}}

	events := make(chan EventData, 1)
	unregister := s.RegisterCallback("Pod", func(data EventData) { events <- data })
	unregister()

	assert.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
	select {
	case <-events:
		t.Fatal("unregistered callback received a real pod event")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestStoreAddOrUpdatePodFiresPodEvents(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}
	ms := &aiv1alpha1.ModelServer{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "model1"}}
	assert.NoError(t, s.AddOrUpdateModelServer(ms, nil))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod1"}}

	events := make(chan EventData, 1)
	s.RegisterCallback("Pod", func(data EventData) { events <- data })

	for _, want := range []EventType{EventAdd, EventUpdate} {
		assert.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
		select {
		case got := <-events:
			assert.Equal(t, EventData{EventType: want, Pod: utils.GetNamespaceName(pod)}, got)
		case <-time.After(time.Second):
			t.Fatalf("no Pod %s event fired", want)
		}
	}
}

func TestStoreModelServerFiresModelServerEvents(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}
	events := make(chan EventData, 4)
	s.RegisterCallback("ModelServer", func(data EventData) { events <- data })

	ms := &aiv1alpha1.ModelServer{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "model1"}}
	msKey := utils.GetNamespaceName(ms)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod1"}}
	podKey := utils.GetNamespaceName(pod)

	expect := func(want EventType) {
		t.Helper()
		select {
		case got := <-events:
			assert.Equal(t, EventData{EventType: want, ModelServer: msKey}, got)
		case <-time.After(time.Second):
			t.Fatalf("no ModelServer %s event fired", want)
		}
	}

	// Add, then every update, then delete.
	assert.NoError(t, s.AddOrUpdateModelServer(ms, sets.New(podKey)))
	expect(EventAdd)
	assert.NoError(t, s.AddOrUpdateModelServer(ms, nil))
	expect(EventUpdate)

	// Binding an already stored pod changes membership without a Pod event.
	assert.NoError(t, s.AddOrUpdatePod(pod, nil))
	assert.NoError(t, s.AppendModelServerToPod(pod, []*aiv1alpha1.ModelServer{ms}))
	expect(EventUpdate)

	assert.NoError(t, s.DeleteModelServer(msKey))
	expect(EventDelete)
}

func TestStoreDeletePod(t *testing.T) {
	podName := types.NamespacedName{Namespace: "default", Name: "pod1"}
	modelServerName := types.NamespacedName{Namespace: "default", Name: "model1"}

	pod := &corev1.Pod{}
	podInfo := &PodInfo{
		Pod:         pod,
		modelServer: sets.New[types.NamespacedName](modelServerName),
		models:      sets.New[string](),
	}

	ms := newModelServer(&aiv1alpha1.ModelServer{})
	ms.addPod(podName)

	s := &store{
		pods:        sync.Map{},
		modelServer: sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}

	s.pods.Store(podName, podInfo)
	s.modelServer.Store(modelServerName, ms)

	// Normal delete
	err := s.DeletePod(podName)
	assert.NoError(t, err)
	_, exists := s.pods.Load(podName)
	assert.False(t, exists, "pod should be deleted from store")
	assert.False(t, ms.pods.Has(podName), "pod should be removed from modelServer set")

	// Delete non-existent pod
	err = s.DeletePod(types.NamespacedName{Namespace: "default", Name: "notfound"})
	assert.NoError(t, err)
}

func TestStoreDeletePod_MultiModelServers(t *testing.T) {
	podName := types.NamespacedName{Namespace: "default", Name: "pod1"}
	ms1Name := types.NamespacedName{Namespace: "default", Name: "model1"}
	ms2Name := types.NamespacedName{Namespace: "default", Name: "model2"}

	pod := &corev1.Pod{}
	podInfo := &PodInfo{
		Pod:         pod,
		modelServer: sets.New[types.NamespacedName](ms1Name, ms2Name),
		models:      sets.New[string](),
	}

	ms1 := newModelServer(&aiv1alpha1.ModelServer{})
	ms2 := newModelServer(&aiv1alpha1.ModelServer{})
	ms1.addPod(podName)
	ms2.addPod(podName)

	s := &store{
		pods:        sync.Map{},
		modelServer: sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}

	s.pods.Store(podName, podInfo)
	s.modelServer.Store(ms1Name, ms1)
	s.modelServer.Store(ms2Name, ms2)

	err := s.DeletePod(podName)
	assert.NoError(t, err)
	assert.False(t, ms1.pods.Has(podName))
	assert.False(t, ms2.pods.Has(podName))
}

func TestStoreAddOrUpdateModelServer(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
	}
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "model1",
		},
	}
	pods := sets.New[types.NamespacedName](types.NamespacedName{Namespace: "default", Name: "pod1"})
	err := s.AddOrUpdateModelServer(ms, pods)
	assert.NoError(t, err)

	msName := utils.GetNamespaceName(ms)
	if value, ok := s.modelServer.Load(msName); ok {
		msInfo := value.(*modelServer)
		assert.NotNil(t, msInfo)
		assert.True(t, msInfo.pods.Has(types.NamespacedName{Namespace: "default", Name: "pod1"}))
	} else {
		t.Errorf("ModelServer not found in store")
	}

	// Update with new pods
	pods2 := sets.New[types.NamespacedName](types.NamespacedName{Namespace: "default", Name: "pod2"})
	err = s.AddOrUpdateModelServer(ms, pods2)
	assert.NoError(t, err)

	if value, ok := s.modelServer.Load(msName); ok {
		msInfo := value.(*modelServer)
		assert.True(t, msInfo.pods.Has(types.NamespacedName{Namespace: "default", Name: "pod2"}))
		assert.False(t, msInfo.pods.Has(types.NamespacedName{Namespace: "default", Name: "pod1"}))
	}
}

func TestStoreDeleteModelServer(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
	}
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "model1",
		},
	}
	msName := utils.GetNamespaceName(ms)
	podName := types.NamespacedName{Namespace: "default", Name: "pod1"}
	modelSrv := newModelServer(ms)
	modelSrv.addPod(podName)
	s.modelServer.Store(msName, modelSrv)
	podInfo := &PodInfo{
		Pod:         &corev1.Pod{},
		modelServer: sets.New[types.NamespacedName](msName),
		models:      sets.New[string](),
	}
	s.pods.Store(podName, podInfo)

	err := s.DeleteModelServer(msName)
	assert.NoError(t, err)
	_, exists := s.modelServer.Load(msName)
	assert.False(t, exists, "modelServer should be deleted")
	assert.False(t, podInfo.modelServer.Has(msName), "modelServer ref should be removed from podInfo")
	_, podExists := s.pods.Load(podName)
	assert.False(t, podExists, "pod should be deleted if no modelServer left")
}

func TestStoreDeleteModelServerRecalculatesPodEngine(t *testing.T) {
	deletedMS := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "deleted-ms",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
		},
	}

	remainingMS := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "remaining-ms",
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
		},
	}

	deletedName := utils.GetNamespaceName(deletedMS)
	remainingName := utils.GetNamespaceName(remainingMS)
	podName := types.NamespacedName{
		Namespace: "default",
		Name:      "pod1",
	}

	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
	}

	for _, ms := range []*aiv1alpha1.ModelServer{deletedMS, remainingMS} {
		modelServerObj := newModelServer(ms)
		modelServerObj.addPod(podName)
		s.modelServer.Store(utils.GetNamespaceName(ms), modelServerObj)
	}

	podInfo := &PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "pod1",
			},
		},
		engine:      "",
		modelServer: sets.New[types.NamespacedName](deletedName, remainingName),
		models:      sets.New[string](),
	}

	s.pods.Store(podName, podInfo)

	require.NoError(t, s.DeleteModelServer(deletedName))

	value, exists := s.pods.Load(podName)
	require.True(t, exists, "pod should remain while another model server owns it")

	updatedPodInfo := value.(*PodInfo)
	assert.Equal(t, string(aiv1alpha1.SGLang), updatedPodInfo.GetEngine())
	assert.True(t, updatedPodInfo.HasModelServer(remainingName))
	assert.False(t, updatedPodInfo.HasModelServer(deletedName))
}

func TestResolveInferenceEngineUsesOldestModelServer(t *testing.T) {
	now := time.Now()

	oldest := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "oldest",
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
		},
	}

	newer := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "newer",
			CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
		},
	}

	firstEngine, firstConflict := resolveInferenceEngine(
		[]*aiv1alpha1.ModelServer{newer, oldest},
	)
	secondEngine, secondConflict := resolveInferenceEngine(
		[]*aiv1alpha1.ModelServer{oldest, newer},
	)

	assert.Equal(t, string(aiv1alpha1.VLLM), firstEngine)
	assert.Equal(t, firstEngine, secondEngine)
	require.NotNil(t, firstConflict)
	require.NotNil(t, secondConflict)

	assert.Equal(t, utils.GetNamespaceName(oldest), firstConflict.winner)
	assert.Equal(t, firstConflict.signature, secondConflict.signature)

	// Once the oldest ModelServer is removed, the remaining declaration wins.
	recoveredEngine, recoveredConflict := resolveInferenceEngine(
		[]*aiv1alpha1.ModelServer{newer},
	)

	assert.Equal(t, string(aiv1alpha1.SGLang), recoveredEngine)
	assert.Nil(t, recoveredConflict)
}

func TestResolveInferenceEngineBreaksTimestampTiesByNamespaceAndName(t *testing.T) {
	timestamp := metav1.NewTime(time.Now())

	first := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "alpha",
			Name:              "a",
			CreationTimestamp: timestamp,
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
		},
	}

	second := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "alpha",
			Name:              "z",
			CreationTimestamp: timestamp,
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
		},
	}

	third := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "beta",
			Name:              "a",
			CreationTimestamp: timestamp,
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
		},
	}

	engine, conflict := resolveInferenceEngine(
		[]*aiv1alpha1.ModelServer{third, second, first},
	)

	assert.Equal(t, string(aiv1alpha1.VLLM), engine)
	require.NotNil(t, conflict)
	assert.Equal(t, utils.GetNamespaceName(first), conflict.winner)
}

func TestPodInfoEngineConflictSignatureChanges(t *testing.T) {
	podInfo := &PodInfo{}

	assert.True(t, podInfo.updateEngineConflictSignature("conflict-a"))
	assert.False(t, podInfo.updateEngineConflictSignature("conflict-a"))

	assert.True(t, podInfo.updateEngineConflictSignature("conflict-b"))

	// Clearing a conflict does not emit another warning.
	assert.False(t, podInfo.updateEngineConflictSignature(""))

	// A new occurrence of the same conflict should be reported.
	assert.True(t, podInfo.updateEngineConflictSignature("conflict-a"))
}

func TestStoreDeleteModelServerEmitsPodDeleteEvent(t *testing.T) {
	newMS := func(name string) *aiv1alpha1.ModelServer {
		return &aiv1alpha1.ModelServer{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		}
	}
	podName := types.NamespacedName{Namespace: "default", Name: "pod1"}

	t.Run("pod evicted with its last model server fires the delete event", func(t *testing.T) {
		s := &store{
			modelServer: sync.Map{},
			pods:        sync.Map{},
			callbacks:   make(map[string][]callbackEntry),
		}
		ms := newMS("model1")
		msName := utils.GetNamespaceName(ms)
		modelSrv := newModelServer(ms)
		modelSrv.addPod(podName)
		s.modelServer.Store(msName, modelSrv)
		s.pods.Store(podName, &PodInfo{
			Pod:         &corev1.Pod{},
			modelServer: sets.New[types.NamespacedName](msName),
			models:      sets.New[string](),
		})

		var mu sync.Mutex
		var deleted []types.NamespacedName
		var seenInStore atomic.Bool
		s.RegisterCallback("Pod", func(data EventData) {
			if data.EventType != EventDelete {
				return
			}
			if _, ok := s.pods.Load(data.Pod); ok {
				seenInStore.Store(true)
			}
			mu.Lock()
			defer mu.Unlock()
			deleted = append(deleted, data.Pod)
		})

		assert.NoError(t, s.DeleteModelServer(msName))

		_, podExists := s.pods.Load(podName)
		assert.False(t, podExists, "pod should be deleted if no modelServer left")
		assert.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(deleted) == 1 && deleted[0] == podName
		}, time.Second, 10*time.Millisecond, "Pod delete event should fire for the evicted pod")
		assert.False(t, seenInStore.Load(), "pod should already be out of the store when the event is dispatched")
	})

	t.Run("pod kept by another model server fires no event", func(t *testing.T) {
		s := &store{
			modelServer: sync.Map{},
			pods:        sync.Map{},
			callbacks:   make(map[string][]callbackEntry),
		}
		deletedMS, keptMS := newMS("model1"), newMS("model2")
		deletedName, keptName := utils.GetNamespaceName(deletedMS), utils.GetNamespaceName(keptMS)
		for ms, name := range map[*aiv1alpha1.ModelServer]types.NamespacedName{deletedMS: deletedName, keptMS: keptName} {
			modelSrv := newModelServer(ms)
			modelSrv.addPod(podName)
			s.modelServer.Store(name, modelSrv)
		}
		s.pods.Store(podName, &PodInfo{
			Pod:         &corev1.Pod{},
			modelServer: sets.New[types.NamespacedName](deletedName, keptName),
			models:      sets.New[string](),
		})

		var fired atomic.Bool
		s.RegisterCallback("Pod", func(data EventData) {
			if data.EventType == EventDelete {
				fired.Store(true)
			}
		})

		assert.NoError(t, s.DeleteModelServer(deletedName))

		_, podExists := s.pods.Load(podName)
		assert.True(t, podExists, "pod should stay while another modelServer still selects it")
		assert.Never(t, fired.Load, 100*time.Millisecond, 10*time.Millisecond,
			"no Pod delete event should fire while the pod is still in the store")
	})
}

func TestStoreGetPodsByModelServer(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
	}
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "model1",
		},
	}
	msName := utils.GetNamespaceName(ms)
	podName := types.NamespacedName{Namespace: "default", Name: "pod1"}
	modelSrv := newModelServer(ms)
	modelSrv.addPod(podName)
	s.modelServer.Store(msName, modelSrv)
	podInfo := &PodInfo{
		Pod:         &corev1.Pod{},
		modelServer: sets.New[types.NamespacedName](msName),
		models:      sets.New[string](),
	}
	s.pods.Store(podName, podInfo)

	pods, err := s.GetPodsByModelServer(msName)
	assert.NoError(t, err)
	assert.Len(t, pods, 1)
	assert.Equal(t, podInfo, pods[0])

	_, err = s.GetPodsByModelServer(types.NamespacedName{Namespace: "default", Name: "notfound"})
	assert.Error(t, err)
}

func TestStoreGetSchedulablePodsByModelServer(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
	}
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "model1"},
	}
	msName := utils.GetNamespaceName(ms)
	modelSrv := newModelServer(ms)
	running := types.NamespacedName{Namespace: "default", Name: "pod-running"}
	draining := types.NamespacedName{Namespace: "default", Name: "pod-draining"}
	modelSrv.addPod(running)
	modelSrv.addPod(draining)
	s.modelServer.Store(msName, modelSrv)

	now := metav1.Now()
	runningInfo := &PodInfo{Pod: &corev1.Pod{}, modelServer: sets.New[types.NamespacedName](msName), models: sets.New[string]()}
	drainingInfo := &PodInfo{
		Pod:         &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now}},
		modelServer: sets.New[types.NamespacedName](msName),
		models:      sets.New[string](),
	}
	s.pods.Store(running, runningInfo)
	s.pods.Store(draining, drainingInfo)

	all, err := s.GetPodsByModelServer(msName)
	assert.NoError(t, err)
	assert.ElementsMatch(t, []*PodInfo{runningInfo, drainingInfo}, all, "GetPodsByModelServer must include draining pods")

	schedulable, err := s.GetSchedulablePodsByModelServer(msName)
	assert.NoError(t, err)
	assert.Equal(t, []*PodInfo{runningInfo}, schedulable, "GetSchedulablePodsByModelServer must exclude draining pods")
}

// TestStoreDeleteModelRoute tests various scenarios for DeleteModelRoute method
func TestStoreDeleteModelRoute(t *testing.T) {
	t.Run("delete route with model name", func(t *testing.T) {
		s := &store{
			routeInfo:           make(map[string]*modelRouteInfo),
			routes:              make(map[string][]*aiv1alpha1.ModelRoute),
			loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
			callbacks:           make(map[string][]callbackEntry),
			requestWaitingQueue: sync.Map{},
		}

		// Create and add a model route
		mr := &aiv1alpha1.ModelRoute{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-route",
			},
			Spec: aiv1alpha1.ModelRouteSpec{
				ModelName:    "test-model",
				LoraAdapters: []string{"lora1", "lora2"},
			},
		}

		err := s.AddOrUpdateModelRoute(mr)
		assert.NoError(t, err)

		// Add a request queue
		s.requestWaitingQueue.Store("test-model", NewRequestPriorityQueue(nil))

		// Track delete callbacks
		var deleteCallbackCalled atomic.Bool
		s.RegisterCallback("ModelRoute", func(data EventData) {
			if data.EventType == EventDelete {
				deleteCallbackCalled.Store(true)
			}
		})

		// Delete the route
		err = s.DeleteModelRoute("default/test-route")
		assert.NoError(t, err)

		// Verify state
		s.routeMutex.RLock()
		assert.Nil(t, s.routeInfo["default/test-route"])
		assert.Empty(t, s.routes["test-model"])
		assert.Empty(t, s.loraRoutes["lora1"])
		assert.Empty(t, s.loraRoutes["lora2"])
		s.routeMutex.RUnlock()

		// Verify queue is deleted
		_, exists := s.requestWaitingQueue.Load("test-model")
		assert.False(t, exists)

		// Verify callback was called
		assert.Eventually(t, func() bool {
			return deleteCallbackCalled.Load()
		}, time.Second, 10*time.Millisecond)
	})

	t.Run("delete route with only lora adapters", func(t *testing.T) {
		s := &store{
			routeInfo:           make(map[string]*modelRouteInfo),
			routes:              make(map[string][]*aiv1alpha1.ModelRoute),
			loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
			callbacks:           make(map[string][]callbackEntry),
			requestWaitingQueue: sync.Map{},
		}

		// Create and add a route with only lora adapters
		mr := &aiv1alpha1.ModelRoute{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "test-ns",
				Name:      "lora-route",
			},
			Spec: aiv1alpha1.ModelRouteSpec{
				ModelName:    "", // No base model
				LoraAdapters: []string{"lora3", "lora4"},
			},
		}

		err := s.AddOrUpdateModelRoute(mr)
		assert.NoError(t, err)

		// Delete the route
		err = s.DeleteModelRoute("test-ns/lora-route")
		assert.NoError(t, err)

		// Verify state
		s.routeMutex.RLock()
		assert.Nil(t, s.routeInfo["test-ns/lora-route"])
		assert.Empty(t, s.loraRoutes["lora3"])
		assert.Empty(t, s.loraRoutes["lora4"])
		s.routeMutex.RUnlock()
	})

	t.Run("delete non-existent route", func(t *testing.T) {
		s := &store{
			routeInfo:           make(map[string]*modelRouteInfo),
			routes:              make(map[string][]*aiv1alpha1.ModelRoute),
			loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
			callbacks:           make(map[string][]callbackEntry),
			requestWaitingQueue: sync.Map{},
		}

		// Track callbacks
		var deleteCallbackCalled atomic.Bool
		s.RegisterCallback("ModelRoute", func(data EventData) {
			if data.EventType == EventDelete {
				deleteCallbackCalled.Store(true)
			}
		})

		// Delete non-existent route should not error
		err := s.DeleteModelRoute("default/non-existent")
		assert.NoError(t, err)

		// Callback should still be called
		assert.Eventually(t, func() bool {
			return deleteCallbackCalled.Load()
		}, time.Second, 10*time.Millisecond)
	})

	t.Run("delete route while preserving others", func(t *testing.T) {
		s := &store{
			routeInfo:           make(map[string]*modelRouteInfo),
			routes:              make(map[string][]*aiv1alpha1.ModelRoute),
			loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
			callbacks:           make(map[string][]callbackEntry),
			requestWaitingQueue: sync.Map{},
		}

		// Add multiple routes
		mr1 := &aiv1alpha1.ModelRoute{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "route1",
			},
			Spec: aiv1alpha1.ModelRouteSpec{
				ModelName:    "model1",
				LoraAdapters: []string{"lora1"},
			},
		}
		mr2 := &aiv1alpha1.ModelRoute{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "route2",
			},
			Spec: aiv1alpha1.ModelRouteSpec{
				ModelName:    "model2",
				LoraAdapters: []string{"lora2"},
			},
		}

		err := s.AddOrUpdateModelRoute(mr1)
		assert.NoError(t, err)
		err = s.AddOrUpdateModelRoute(mr2)
		assert.NoError(t, err)

		s.requestWaitingQueue.Store("model1", NewRequestPriorityQueue(nil))
		s.requestWaitingQueue.Store("model2", NewRequestPriorityQueue(nil))

		// Delete route1
		err = s.DeleteModelRoute("default/route1")
		assert.NoError(t, err)

		// Verify route1 is deleted but route2 remains
		s.routeMutex.RLock()
		assert.Nil(t, s.routeInfo["default/route1"])
		assert.NotNil(t, s.routeInfo["default/route2"])
		assert.Empty(t, s.routes["model1"])
		assert.NotEmpty(t, s.routes["model2"])
		assert.Empty(t, s.loraRoutes["lora1"])
		assert.NotEmpty(t, s.loraRoutes["lora2"])
		s.routeMutex.RUnlock()

		// Check queues
		_, exists1 := s.requestWaitingQueue.Load("model1")
		assert.False(t, exists1)
		_, exists2 := s.requestWaitingQueue.Load("model2")
		assert.True(t, exists2)
	})
}

func TestStoreRecheckSessionBoostQueues(t *testing.T) {
	tests := []struct {
		name         string
		sessionBoost bool
		wantHeld     int
		wantEmpty    int
	}{
		{name: "session boost wakes only queues holding requests", sessionBoost: true, wantHeld: 1, wantEmpty: 0},
		{name: "session boost disabled", sessionBoost: false, wantHeld: 0, wantEmpty: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultFairnessQueueConfig()
			cfg.SessionBoostEnabled = true
			busy := func() bool { return false }
			// Queues are keyed by the requested model name, which here differs from
			// any backend model name, so the recheck must not rely on that mapping.
			held := NewRequestPriorityQueueWithConfig(nil, cfg, nil, busy)
			empty := NewRequestPriorityQueueWithConfig(nil, cfg, nil, busy)
			defer held.Close()
			defer empty.Close()
			err := held.PushRequest(&Request{UserID: "u", ModelName: "route-alias", RequestTime: time.Now(), NotifyChan: make(chan struct{})})
			assert.NoError(t, err)

			storeCfg := DefaultFairnessQueueConfig()
			storeCfg.SessionBoostEnabled = tt.sessionBoost
			s := &store{fairnessQueueConfig: storeCfg}
			s.requestWaitingQueue.Store("route-alias", held)
			s.requestWaitingQueue.Store("idle-model", empty)

			s.recheckSessionBoostQueues()

			assert.Equal(t, tt.wantHeld, len(held.recheckCh))
			assert.Equal(t, tt.wantEmpty, len(empty.recheckCh))
		})
	}
}

// TestStoreDeleteModelRoute_RequestQueueCleanup specifically tests the cleanup of request queues
func TestStoreDeleteModelRoute_RequestQueueCleanup(t *testing.T) {
	s := &store{
		routeInfo:           make(map[string]*modelRouteInfo),
		routes:              make(map[string][]*aiv1alpha1.ModelRoute),
		loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
		callbacks:           make(map[string][]callbackEntry),
		requestWaitingQueue: sync.Map{},
	}

	// Create a model route
	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "cleanup-test",
		},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "cleanup-model",
		},
	}

	// Add the route
	err := s.AddOrUpdateModelRoute(mr)
	assert.NoError(t, err)

	// Create and setup a request queue
	queue := NewRequestPriorityQueue(nil)
	s.requestWaitingQueue.Store("cleanup-model", queue)

	// Verify queue exists
	val, exists := s.requestWaitingQueue.Load("cleanup-model")
	assert.True(t, exists)
	assert.NotNil(t, val)

	// Delete the model route
	err = s.DeleteModelRoute("default/cleanup-test")
	assert.NoError(t, err)

	// Verify queue is deleted
	_, exists = s.requestWaitingQueue.Load("cleanup-model")
	assert.False(t, exists)
}

// TestStoreDeleteModelRoute_LoraQueueCleanup verifies that when a ModelRoute with lora adapters is deleted,
// waiting queues for both the base model and all lora names are cleaned up (ratelimit/fairness per-model resources).
func TestStoreDeleteModelRoute_LoraQueueCleanup(t *testing.T) {
	s := &store{
		routeInfo:           make(map[string]*modelRouteInfo),
		routes:              make(map[string][]*aiv1alpha1.ModelRoute),
		loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
		callbacks:           make(map[string][]callbackEntry),
		requestWaitingQueue: sync.Map{},
	}

	// Create a model route with base model and lora adapters
	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "lora-cleanup-test",
		},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName:    "base-model",
			LoraAdapters: []string{"lora-a", "lora-b"},
		},
	}

	err := s.AddOrUpdateModelRoute(mr)
	assert.NoError(t, err)

	// Create waiting queues for base model and loras (as used by fairness/ratelimit per-model)
	s.requestWaitingQueue.Store("base-model", NewRequestPriorityQueue(nil))
	s.requestWaitingQueue.Store("lora-a", NewRequestPriorityQueue(nil))
	s.requestWaitingQueue.Store("lora-b", NewRequestPriorityQueue(nil))

	// Delete the model route
	err = s.DeleteModelRoute("default/lora-cleanup-test")
	assert.NoError(t, err)

	// Verify all related queues are deleted (base model + lora adapters)
	_, existsBase := s.requestWaitingQueue.Load("base-model")
	_, existsLoraA := s.requestWaitingQueue.Load("lora-a")
	_, existsLoraB := s.requestWaitingQueue.Load("lora-b")
	assert.False(t, existsBase, "waiting queue for base model should be cleaned up")
	assert.False(t, existsLoraA, "waiting queue for lora-a should be cleaned up")
	assert.False(t, existsLoraB, "waiting queue for lora-b should be cleaned up")
}

// TestStoreDeleteModelRoute_ConcurrentAccess tests thread safety of DeleteModelRoute
func TestStoreDeleteModelRoute_ConcurrentAccess(t *testing.T) {
	s := &store{
		routeInfo:           make(map[string]*modelRouteInfo),
		routes:              make(map[string][]*aiv1alpha1.ModelRoute),
		loraRoutes:          make(map[string][]*aiv1alpha1.ModelRoute),
		callbacks:           make(map[string][]callbackEntry),
		requestWaitingQueue: sync.Map{},
	}

	// Add multiple routes
	for i := 0; i < 10; i++ {
		mr := &aiv1alpha1.ModelRoute{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      fmt.Sprintf("route%d", i),
			},
			Spec: aiv1alpha1.ModelRouteSpec{
				ModelName: fmt.Sprintf("model%d", i),
			},
		}
		err := s.AddOrUpdateModelRoute(mr)
		assert.NoError(t, err)

		s.requestWaitingQueue.Store(fmt.Sprintf("model%d", i), NewRequestPriorityQueue(nil))
	}

	// Concurrently delete routes
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			err := s.DeleteModelRoute(fmt.Sprintf("default/route%d", index))
			assert.NoError(t, err)
		}(i)
	}

	wg.Wait()

	// Verify all routes and queues are deleted
	s.routeMutex.RLock()
	assert.Empty(t, s.routeInfo)
	assert.Empty(t, s.routes)
	assert.Empty(t, s.loraRoutes)
	s.routeMutex.RUnlock()

	// Verify all queues are deleted
	s.requestWaitingQueue.Range(func(key, value interface{}) bool {
		t.Errorf("Queue should not exist for key: %v", key)
		return true
	})
}

// createComplexModelRoute creates a ModelRoute with multiple rules for different models
func createComplexModelRoute() *aiv1alpha1.ModelRoute {
	return &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "complex-route",
		},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName:    "llama2-7b",
			LoraAdapters: []string{"math-lora", "code-lora", "science-lora"},
			Rules: []*aiv1alpha1.Rule{
				{
					Name: "base-model-rule",
					ModelMatch: &aiv1alpha1.ModelMatch{
						Body: &aiv1alpha1.BodyMatch{
							Model: ptr("llama2-7b"),
						},
					},
					TargetModels: []*aiv1alpha1.TargetModel{
						{
							ModelServerName: "base-model-server",
						},
					},
				},
				{
					Name: "math-lora-rule",
					ModelMatch: &aiv1alpha1.ModelMatch{
						Body: &aiv1alpha1.BodyMatch{
							Model: ptr("math-lora"),
						},
					},
					TargetModels: []*aiv1alpha1.TargetModel{
						{
							ModelServerName: "math-specialized-server",
						},
					},
				},
				{
					Name: "code-lora-rule",
					ModelMatch: &aiv1alpha1.ModelMatch{
						Body: &aiv1alpha1.BodyMatch{
							Model: ptr("code-lora"),
						},
					},
					TargetModels: []*aiv1alpha1.TargetModel{
						{
							ModelServerName: "code-specialized-server",
						},
					},
				},
				{
					Name: "science-lora-rule",
					ModelMatch: &aiv1alpha1.ModelMatch{
						Body: &aiv1alpha1.BodyMatch{
							Model: ptr("science-lora"),
						},
					},
					TargetModels: []*aiv1alpha1.TargetModel{
						{
							ModelServerName: "science-specialized-server",
						},
					},
				},
				{
					Name: "fallback-rule",
					TargetModels: []*aiv1alpha1.TargetModel{
						{
							ModelServerName: "fallback-server",
						},
					},
				},
			},
		},
	}
}

func TestStoreMatchModelTargetForModelServer(t *testing.T) {
	tests := []struct {
		name             string
		setupStore       func() *store
		modelName        string
		request          *http.Request
		expectedServer   types.NamespacedName
		expectedRuleName string
		expectedIsLora   bool
		expectedError    bool
	}{
		{
			name: "match base model route",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}

				// Create a ModelRoute with base model and LoRA adapters
				mr := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test-route",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:    "llama2-7b",
						LoraAdapters: []string{"math-lora", "code-lora"},
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "default-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "llama2-server",
										Weight:          ptr(uint32(100)),
									},
								},
							},
						},
					},
				}
				s.AddOrUpdateModelRoute(mr)
				return s
			},
			modelName:      "llama2-7b",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "llama2-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "match LoRA adapter route",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}

				mr := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test-route",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:    "llama2-7b",
						LoraAdapters: []string{"math-lora", "code-lora"},
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "lora-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "lora-server",
										Weight:          ptr(uint32(100)),
									},
								},
							},
						},
					},
				}
				s.AddOrUpdateModelRoute(mr)
				return s
			},
			modelName:      "math-lora",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "lora-server"},
			expectedIsLora: true,
			expectedError:  false,
		},
		{
			name: "match with header conditions",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}

				mr := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "test-route",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:    "llama2-7b",
						LoraAdapters: []string{"math-lora"},
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "header-rule",
								ModelMatch: &aiv1alpha1.ModelMatch{
									Headers: map[string]*aiv1alpha1.StringMatch{
										"X-Model-Type": {
											Exact: ptr("production"),
										},
									},
								},
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "prod-server",
										Weight:          ptr(uint32(100)),
									},
								},
							},
							{
								Name: "fallback-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "dev-server",
										Weight:          ptr(uint32(100)),
									},
								},
							},
						},
					},
				}
				s.AddOrUpdateModelRoute(mr)
				return s
			},
			modelName: "llama2-7b",
			request: &http.Request{
				URL: &url.URL{Path: "/v1/chat/completions"},
				Header: map[string][]string{
					"X-Model-Type": {"production"},
				},
			},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "prod-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "route math-lora to specialized server",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
				s.AddOrUpdateModelRoute(createComplexModelRoute())
				return s
			},
			modelName:      "math-lora",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "math-specialized-server"},
			expectedIsLora: true,
			expectedError:  false,
		},
		{
			name: "route base model to base server",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
				s.AddOrUpdateModelRoute(createComplexModelRoute())
				return s
			},
			modelName:      "llama2-7b",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "base-model-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "route code-lora to specialized server",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
				s.AddOrUpdateModelRoute(createComplexModelRoute())
				return s
			},
			modelName:      "code-lora",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "code-specialized-server"},
			expectedIsLora: true,
			expectedError:  false,
		},
		{
			name: "route science-lora to specialized server",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
				s.AddOrUpdateModelRoute(createComplexModelRoute())
				return s
			},
			modelName:      "science-lora",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "science-specialized-server"},
			expectedIsLora: true,
			expectedError:  false,
		},
		{
			name: "route with URI prefix match",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}

				mr := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "uri-prefix-route",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "uri-test-model",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "v1-prefix-rule",
								ModelMatch: &aiv1alpha1.ModelMatch{
									Uri: &aiv1alpha1.StringMatch{
										Prefix: ptr("/v1/"),
									},
								},
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "v1-server",
									},
								},
							},
							{
								Name: "fallback-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "default-server",
									},
								},
							},
						},
					},
				}
				s.AddOrUpdateModelRoute(mr)
				return s
			},
			modelName:        "uri-test-model",
			request:          &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer:   types.NamespacedName{Namespace: "default", Name: "v1-server"},
			expectedRuleName: "v1-prefix-rule",
			expectedIsLora:   false,
			expectedError:    false,
		},
		{
			name: "route with URI exact match",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}

				mr := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "uri-exact-route",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "exact-uri-model",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "exact-chat-rule",
								ModelMatch: &aiv1alpha1.ModelMatch{
									Uri: &aiv1alpha1.StringMatch{
										Exact: ptr("/v1/chat/completions"),
									},
								},
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "chat-server",
									},
								},
							},
							{
								Name: "fallback-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "fallback-server",
									},
								},
							},
						},
					},
				}
				s.AddOrUpdateModelRoute(mr)
				return s
			},
			modelName:        "exact-uri-model",
			request:          &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer:   types.NamespacedName{Namespace: "default", Name: "chat-server"},
			expectedRuleName: "exact-chat-rule",
			expectedIsLora:   false,
			expectedError:    false,
		},
		{
			name: "route falls back when URI doesn't match",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}

				mr := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "uri-fallback-route",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "fallback-uri-model",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "specific-v1-rule",
								ModelMatch: &aiv1alpha1.ModelMatch{
									Uri: &aiv1alpha1.StringMatch{
										Prefix: ptr("/v1/"),
									},
								},
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "v1-server",
									},
								},
							},
							{
								Name: "fallback-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "fallback-server",
									},
								},
							},
						},
					},
				}
				s.AddOrUpdateModelRoute(mr)
				return s
			},
			modelName:      "fallback-uri-model",
			request:        &http.Request{URL: &url.URL{Path: "/v2/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "fallback-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "duplicate model route - prefer prebuilt (oldest) ModelRoute",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
				// Prebuilt route (older CreationTimestamp)
				prebuilt := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:         "default",
						Name:              "prebuilt-route",
						CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Hour)),
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama2-7b",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "default-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "prebuilt-server",
										Weight:          ptr(uint32(100)),
									},
								},
							},
						},
					},
				}
				// Newer duplicate route (newer CreationTimestamp) - should be ignored in favor of prebuilt
				newer := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:         "default",
						Name:              "newer-route",
						CreationTimestamp: metav1.NewTime(time.Now()),
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama2-7b",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "default-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{
										ModelServerName: "newer-server",
										Weight:          ptr(uint32(100)),
									},
								},
							},
						},
					},
				}
				// Add newer first then prebuilt to verify sort order (CreationTimestamp) wins over add order
				s.AddOrUpdateModelRoute(newer)
				s.AddOrUpdateModelRoute(prebuilt)
				return s
			},
			modelName:      "llama2-7b",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "prebuilt-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "duplicate model route - same CreationTimestamp, resourceVersion tie-break prefers older",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
				baseTime := time.Now()
				// Older route (smaller resourceVersion = earlier in etcd)
				older := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:         "default",
						Name:              "z-older-route",
						CreationTimestamp: metav1.NewTime(baseTime),
						ResourceVersion:   "10",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama2-7b",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "default-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{ModelServerName: "older-server", Weight: ptr(uint32(100))},
								},
							},
						},
					},
				}
				// Newer route (larger resourceVersion, created in same second)
				newer := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:         "default",
						Name:              "a-newer-route",
						CreationTimestamp: metav1.NewTime(baseTime),
						ResourceVersion:   "11",
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama2-7b",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "default-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{ModelServerName: "newer-server", Weight: ptr(uint32(100))},
								},
							},
						},
					},
				}
				// Add newer first - lexicographic name would wrongly prefer a-newer-route; resourceVersion ensures z-older-route wins
				s.AddOrUpdateModelRoute(newer)
				s.AddOrUpdateModelRoute(older)
				return s
			},
			modelName:      "llama2-7b",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "older-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "duplicate model route - newer takes over after prebuilt deleted",
			setupStore: func() *store {
				s := &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
				prebuilt := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:         "default",
						Name:              "prebuilt-route",
						CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Hour)),
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama2-7b",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "default-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{ModelServerName: "prebuilt-server", Weight: ptr(uint32(100))},
								},
							},
						},
					},
				}
				newer := &aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:         "default",
						Name:              "newer-route",
						CreationTimestamp: metav1.NewTime(time.Now()),
					},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama2-7b",
						Rules: []*aiv1alpha1.Rule{
							{
								Name: "default-rule",
								TargetModels: []*aiv1alpha1.TargetModel{
									{ModelServerName: "newer-server", Weight: ptr(uint32(100))},
								},
							},
						},
					},
				}
				s.AddOrUpdateModelRoute(prebuilt)
				s.AddOrUpdateModelRoute(newer)
				// Delete prebuilt - newer should take over
				s.DeleteModelRoute("default/prebuilt-route")
				return s
			},
			modelName:      "llama2-7b",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "newer-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "no matching route",
			setupStore: func() *store {
				return &store{
					routeInfo:  make(map[string]*modelRouteInfo),
					routes:     make(map[string][]*aiv1alpha1.ModelRoute),
					loraRoutes: make(map[string][]*aiv1alpha1.ModelRoute),
				}
			},
			modelName:      "non-existent-model",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{},
			expectedIsLora: false,
			expectedError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.setupStore()
			target, isLora, _, matchedRule, err := s.MatchModelTarget(tt.modelName, tt.request, "")

			if tt.expectedError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedIsLora, isLora)
			assert.Equal(t, ModelTargetKindModelServer, target.Kind)
			assert.Equal(t, tt.expectedServer, target.Name)
			assert.NotNil(t, matchedRule, "a successful match must return the matched rule")
			if tt.expectedRuleName != "" {
				assert.Equal(t, tt.expectedRuleName, matchedRule.Name)
			}
		})
	}
}

func TestStoreExternalModelProvider(t *testing.T) {
	s := New()

	provider := &aiv1alpha1.ExternalModelProvider{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "openai-provider",
		},
		Spec: aiv1alpha1.ExternalModelProviderSpec{
			ProviderType: aiv1alpha1.OpenAI,
			BaseURL:      "https://api.openai.com",
		},
	}

	err := s.AddOrUpdateExternalModelProvider(provider)
	assert.NoError(t, err)

	got := s.GetExternalModelProvider(types.NamespacedName{Namespace: "default", Name: "openai-provider"})
	assert.Equal(t, provider, got)

	all := s.GetAllExternalModelProviders()
	assert.Equal(t, provider, all[types.NamespacedName{Namespace: "default", Name: "openai-provider"}])

	err = s.DeleteExternalModelProvider(types.NamespacedName{Namespace: "default", Name: "openai-provider"})
	assert.NoError(t, err)
	assert.Nil(t, s.GetExternalModelProvider(types.NamespacedName{Namespace: "default", Name: "openai-provider"}))
}

func TestStoreSecret(t *testing.T) {
	s := New()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "provider-secret",
		},
		Data: map[string][]byte{
			"api-key": []byte("test-key"),
		},
	}

	err := s.AddOrUpdateSecret(secret)
	assert.NoError(t, err)

	got := s.GetSecret(types.NamespacedName{Namespace: "default", Name: "provider-secret"})
	assert.Equal(t, secret, got)

	err = s.DeleteSecret(types.NamespacedName{Namespace: "default", Name: "provider-secret"})
	assert.NoError(t, err)
	assert.Nil(t, s.GetSecret(types.NamespacedName{Namespace: "default", Name: "provider-secret"}))
}

func TestStoreMatchModelTargetExternalProvider(t *testing.T) {
	s := New()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "external-route",
		},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "gpt-router",
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{
						{ExternalModelProviderName: "openai-provider"},
					},
				},
			},
		},
	}
	assert.NoError(t, s.AddOrUpdateModelRoute(mr))

	target, isLora, route, _, err := s.MatchModelTarget("gpt-router", req, "")
	assert.NoError(t, err)
	assert.False(t, isLora)
	assert.Equal(t, mr, route)
	assert.Equal(t, ModelTargetKindExternalModelProvider, target.Kind)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "openai-provider"}, target.Name)
}

func TestStoreMatchesModelBoosterSpecName(t *testing.T) {
	model := &workloadv1alpha1.ModelBooster{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen25", Namespace: "default"},
		Spec: workloadv1alpha1.ModelBoosterSpec{
			Name: "qwen25-coder-32b",
			Backend: workloadv1alpha1.ModelBackend{
				Name: "backend",
			},
		},
	}

	route := convert.BuildModelRoute(model)
	store := New()
	assert.NoError(t, store.AddOrUpdateModelRoute(route))

	target, isLora, matchedRoute, _, err := store.MatchModelTarget(
		model.Spec.Name,
		&http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
		"",
	)
	assert.NoError(t, err)
	assert.False(t, isLora)
	assert.Equal(t, ModelTargetKindModelServer, target.Kind)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "qwen25-backend"}, target.Name)
	assert.Equal(t, route, matchedRoute)
}

type fakePodRuntimeInspector struct {
	metricsFn    func(string, *corev1.Pod, uint32, map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram)
	modelsFn     func(string, *corev1.Pod, uint32) ([]string, error)
	metricsCalls atomic.Int64
	modelsCalls  atomic.Int64
}

func (f *fakePodRuntimeInspector) GetPodMetrics(engine string, pod *corev1.Pod, port uint32, previousHistogram map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
	f.metricsCalls.Add(1)
	if f.metricsFn == nil {
		return nil, nil
	}
	return f.metricsFn(engine, pod, port, previousHistogram)
}

func (f *fakePodRuntimeInspector) GetPodModels(engine string, pod *corev1.Pod, port uint32) ([]string, error) {
	f.modelsCalls.Add(1)
	if f.modelsFn == nil {
		return nil, nil
	}
	return f.modelsFn(engine, pod, port)
}

func newStore(inspector ...PodRuntimeInspector) *store {
	if len(inspector) == 0 || inspector[0] == nil {
		return New().(*store)
	}
	return New(WithPodRuntimeInspector(inspector[0])).(*store)
}

func TestAddOrUpdateModelRoute_UpdatesLoraRoutes(t *testing.T) {
	s := newStore()

	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName:    "llama",
			LoraAdapters: []string{"math-lora"},
			Rules: []*aiv1alpha1.Rule{
				{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "math-server", Weight: ptr(uint32(100))}}},
			},
		},
	}
	assert.NoError(t, s.AddOrUpdateModelRoute(mr))
	s.requestWaitingQueue.Store("llama", NewRequestPriorityQueue(nil))
	s.requestWaitingQueue.Store("math-lora", NewRequestPriorityQueue(nil))

	mr = mr.DeepCopy()
	mr.Spec.LoraAdapters = []string{"code-lora"}
	mr.Spec.Rules[0].TargetModels[0].ModelServerName = "code-server"
	assert.NoError(t, s.AddOrUpdateModelRoute(mr))

	req := &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}}
	_, _, _, _, err := s.MatchModelTarget("math-lora", req, "")
	assert.Error(t, err)

	target, isLora, _, _, err := s.MatchModelTarget("code-lora", req, "")
	assert.NoError(t, err)
	assert.True(t, isLora)
	assert.Equal(t, ModelTargetKindModelServer, target.Kind)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "code-server"}, target.Name)

	_, exists := s.requestWaitingQueue.Load("llama")
	assert.True(t, exists)
	_, exists = s.requestWaitingQueue.Load("math-lora")
	assert.False(t, exists)
}

func TestAddOrUpdateModelRoute_UpdatesGatewayRoutes(t *testing.T) {
	s := newStore()
	kindGateway := gatewayv1.Kind("Gateway")

	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route"},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName:  "llama",
			ParentRefs: []gatewayv1.ParentReference{{Name: "gateway-a", Kind: &kindGateway}},
			Rules: []*aiv1alpha1.Rule{
				{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "server-a", Weight: ptr(uint32(100))}}},
			},
		},
	}
	assert.NoError(t, s.AddOrUpdateModelRoute(mr))

	mr = mr.DeepCopy()
	mr.Spec.ParentRefs = []gatewayv1.ParentReference{{Name: "gateway-b", Kind: &kindGateway}}
	assert.NoError(t, s.AddOrUpdateModelRoute(mr))

	s.routeMutex.RLock()
	_, exists := s.gatewayModelRoutes["default/gateway-a"]
	assert.False(t, exists)
	assert.True(t, s.gatewayModelRoutes["default/gateway-b"].Has("default/route"))
	s.routeMutex.RUnlock()
}

func TestAddOrUpdateHTTPRoute_UpdatesGatewayRoutes(t *testing.T) {
	s := newStore()

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{Name: "gateway-a"}},
			},
		},
	}
	assert.NoError(t, s.AddOrUpdateHTTPRoute(route))

	route = route.DeepCopy()
	route.Spec.ParentRefs = []gatewayv1.ParentReference{{Name: "gateway-b"}}
	assert.NoError(t, s.AddOrUpdateHTTPRoute(route))

	assert.Empty(t, s.GetHTTPRoutesByGateway("default/gateway-a"))
	assert.Len(t, s.GetHTTPRoutesByGateway("default/gateway-b"), 1)
}

func TestAddOrUpdatePod_MetricsPreservedOnUpdate(t *testing.T) {
	sampleCount := uint64(100)
	sampleSum := 0.42
	stubHistogram := &dto.Histogram{
		SampleCount: &sampleCount,
		SampleSum:   &sampleSum,
	}

	tests := []struct {
		name            string
		initialMetrics  map[string]float64
		initialHist     map[string]*dto.Histogram
		initialModels   []string
		updatedLabels   map[string]string
		wantGPUCache    float64
		wantWaiting     float64
		wantRunning     float64
		wantTPOT        float64
		wantTTFT        float64
		wantModels      []string
		wantHistPresent bool
	}{
		{
			name: "pod label update preserves all gauge metrics",
			initialMetrics: map[string]float64{
				utils.KVCacheUsage:      0.75,
				utils.RequestWaitingNum: 8,
				utils.RequestRunningNum: 12,
				utils.TPOT:              0.03,
				utils.TTFT:              0.15,
			},
			initialHist:     map[string]*dto.Histogram{},
			initialModels:   []string{"llama-3"},
			updatedLabels:   map[string]string{"version": "v2"},
			wantGPUCache:    0.75,
			wantWaiting:     8,
			wantRunning:     12,
			wantTPOT:        0.03,
			wantTTFT:        0.15,
			wantModels:      []string{"llama-3"},
			wantHistPresent: false,
		},
		{
			name: "pod update preserves histogram metrics",
			initialMetrics: map[string]float64{
				utils.KVCacheUsage:      0.5,
				utils.RequestWaitingNum: 3,
				utils.RequestRunningNum: 7,
				utils.TPOT:              0.02,
				utils.TTFT:              0.1,
			},
			initialHist: map[string]*dto.Histogram{
				utils.TPOT: stubHistogram,
				utils.TTFT: stubHistogram,
			},
			initialModels:   []string{"mistral-7b", "lora-adapter-1"},
			updatedLabels:   map[string]string{},
			wantGPUCache:    0.5,
			wantWaiting:     3,
			wantRunning:     7,
			wantTPOT:        0.02,
			wantTTFT:        0.1,
			wantModels:      []string{"mistral-7b", "lora-adapter-1"},
			wantHistPresent: true,
		},
		{
			name: "pod update with zero initial metrics preserves zeros",
			initialMetrics: map[string]float64{
				utils.KVCacheUsage:      0,
				utils.RequestWaitingNum: 0,
				utils.RequestRunningNum: 0,
			},
			initialHist:     map[string]*dto.Histogram{},
			initialModels:   []string{},
			updatedLabels:   map[string]string{"canary": "true"},
			wantGPUCache:    0,
			wantWaiting:     0,
			wantRunning:     0,
			wantTPOT:        0,
			wantTTFT:        0,
			wantModels:      []string{},
			wantHistPresent: false,
		},
		{
			name: "pod update with high load preserves high metrics",
			initialMetrics: map[string]float64{
				utils.KVCacheUsage:      0.99,
				utils.RequestWaitingNum: 50,
				utils.RequestRunningNum: 100,
				utils.TPOT:              0.08,
				utils.TTFT:              0.5,
			},
			initialHist:     map[string]*dto.Histogram{},
			initialModels:   []string{"gpt-j"},
			updatedLabels:   map[string]string{"zone": "us-east-1"},
			wantGPUCache:    0.99,
			wantWaiting:     50,
			wantRunning:     100,
			wantTPOT:        0.08,
			wantTTFT:        0.5,
			wantModels:      []string{"gpt-j"},
			wantHistPresent: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inspector := &fakePodRuntimeInspector{
				metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
					return tc.initialMetrics, tc.initialHist
				},
				modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
					return tc.initialModels, nil
				},
			}
			s := newStore(inspector)

			ms := createTestModelServer("default", "ms1", aiv1alpha1.VLLM)
			ms.Spec.WorkloadPort.Port = 8000
			s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())

			pod := createTestPod("default", "pod1")
			pod.Status.PodIP = "10.0.0.1"
			if pod.Annotations == nil {
				pod.Annotations = make(map[string]string)
			}
			pod.Annotations["kthena.io/engine"] = "vLLM"
			err := s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms})
			assert.NoError(t, err)
			assert.Equal(t, int64(1), inspector.metricsCalls.Load(), "backend metrics should be fetched on initial pod add")
			assert.Equal(t, int64(1), inspector.modelsCalls.Load(), "backend models should be fetched on initial pod add")
			inspector.metricsCalls.Store(0)
			inspector.modelsCalls.Store(0)

			// Simulate a pod update (e.g. label change)
			updatedPod := pod.DeepCopy()
			if tc.updatedLabels != nil {
				updatedPod.Labels = tc.updatedLabels
			}

			err = s.AddOrUpdatePod(updatedPod, []*aiv1alpha1.ModelServer{ms})
			assert.NoError(t, err)
			assert.Equal(t, int64(0), inspector.metricsCalls.Load(), "backend.GetPodMetrics must not be called on pod update")
			assert.Equal(t, int64(0), inspector.modelsCalls.Load(), "backend.GetPodModels must not be called on pod update")

			podInfo := s.GetPodInfo(utils.GetNamespaceName(updatedPod))
			assert.NotNil(t, podInfo)

			assert.InDelta(t, tc.wantGPUCache, podInfo.GetGPUCacheUsage(), 1e-9,
				"GPUCacheUsage dropped after pod update")
			assert.InDelta(t, tc.wantWaiting, podInfo.GetRequestWaitingNum(), 1e-9,
				"RequestWaitingNum dropped after pod update")
			assert.InDelta(t, tc.wantRunning, podInfo.GetRequestRunningNum(), 1e-9,
				"RequestRunningNum dropped after pod update")
			assert.InDelta(t, tc.wantTPOT, podInfo.GetTPOT(), 1e-9,
				"TPOT dropped after pod update")
			assert.InDelta(t, tc.wantTTFT, podInfo.GetTTFT(), 1e-9,
				"TTFT dropped after pod update")

			models := podInfo.GetModels()
			for _, m := range tc.wantModels {
				assert.True(t, models.Has(m), "model %s lost after pod update", m)
			}
			assert.Equal(t, len(tc.wantModels), models.Len(),
				"model count changed after pod update")

			if tc.wantHistPresent {
				podInfo.mutex.RLock()
				assert.NotNil(t, podInfo.TimePerOutputToken, "TPOT histogram lost after pod update")
				assert.NotNil(t, podInfo.TimeToFirstToken, "TTFT histogram lost after pod update")
				podInfo.mutex.RUnlock()
			}
		})
	}
}

func TestAddOrUpdatePod_NewPodStillFetchesMetrics(t *testing.T) {
	inspector := &fakePodRuntimeInspector{
		metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
			return map[string]float64{
				utils.KVCacheUsage:      0.3,
				utils.RequestRunningNum: 2,
			}, map[string]*dto.Histogram{}
		},
		modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
			return []string{"base-model"}, nil
		},
	}
	s := newStore(inspector)

	ms := createTestModelServer("default", "ms1", aiv1alpha1.VLLM)
	ms.Spec.WorkloadPort.Port = 8000
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())

	pod := createTestPod("default", "fresh-pod")
	pod.Status.PodIP = "10.0.0.1"
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations["kthena.io/engine"] = "vLLM"
	err := s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms})
	assert.NoError(t, err)

	assert.Equal(t, int64(1), inspector.metricsCalls.Load(), "backend.GetPodMetrics must be called for new pods")
	assert.Equal(t, int64(1), inspector.modelsCalls.Load(), "backend.GetPodModels must be called for new pods")

	podInfo := s.GetPodInfo(utils.GetNamespaceName(pod))
	assert.InDelta(t, 0.3, podInfo.GetGPUCacheUsage(), 1e-9)
	assert.InDelta(t, 2.0, podInfo.GetRequestRunningNum(), 1e-9)
}

func TestAddOrUpdatePod_ModelServerChangePreservesMetrics(t *testing.T) {
	inspector := &fakePodRuntimeInspector{
		metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
			return map[string]float64{
				utils.KVCacheUsage:      0.6,
				utils.RequestWaitingNum: 5,
				utils.RequestRunningNum: 10,
				utils.TPOT:              0.04,
				utils.TTFT:              0.2,
			}, map[string]*dto.Histogram{}
		},
		modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
			return []string{"model-a"}, nil
		},
	}
	s := newStore(inspector)

	ms1 := createTestModelServer("default", "ms1", aiv1alpha1.VLLM)
	ms1.Spec.WorkloadPort.Port = 8000
	ms2 := createTestModelServer("default", "ms2", aiv1alpha1.VLLM)
	ms2.Spec.WorkloadPort.Port = 8000
	s.AddOrUpdateModelServer(ms1, sets.New[types.NamespacedName]())
	s.AddOrUpdateModelServer(ms2, sets.New[types.NamespacedName]())

	pod := createTestPod("default", "pod1")
	pod.Status.PodIP = "10.0.0.1"
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations["kthena.io/engine"] = "vLLM"
	err := s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms1})
	assert.NoError(t, err)
	assert.Equal(t, int64(1), inspector.metricsCalls.Load(), "backend metrics should be fetched on initial pod add")
	assert.Equal(t, int64(1), inspector.modelsCalls.Load(), "backend models should be fetched on initial pod add")
	inspector.metricsCalls.Store(0)
	inspector.modelsCalls.Store(0)

	// Move pod from ms1 to ms2
	err = s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms2})
	assert.NoError(t, err)
	assert.Equal(t, int64(0), inspector.metricsCalls.Load(), "backend.GetPodMetrics must not be called on pod update")
	assert.Equal(t, int64(0), inspector.modelsCalls.Load(), "backend.GetPodModels must not be called on pod update")

	podInfo := s.GetPodInfo(utils.GetNamespaceName(pod))
	assert.InDelta(t, 0.6, podInfo.GetGPUCacheUsage(), 1e-9,
		"GPUCacheUsage lost during model server reassignment")
	assert.InDelta(t, 5.0, podInfo.GetRequestWaitingNum(), 1e-9,
		"RequestWaitingNum lost during model server reassignment")
	assert.InDelta(t, 10.0, podInfo.GetRequestRunningNum(), 1e-9,
		"RequestRunningNum lost during model server reassignment")
	assert.InDelta(t, 0.04, podInfo.GetTPOT(), 1e-9,
		"TPOT lost during model server reassignment")
	assert.InDelta(t, 0.2, podInfo.GetTTFT(), 1e-9,
		"TTFT lost during model server reassignment")

	models := podInfo.GetModels()
	assert.True(t, models.Has("model-a"), "model lost during model server reassignment")
}

func TestSelectDestination_EmptyTargets(t *testing.T) {
	// This test verifies the fix for the panic when TargetModels is empty.
	// Before the fix, toWeightedSlice would panic with index out of range [0] with length 0.
	targets := []*aiv1alpha1.TargetModel{}
	s := &store{}
	_, err := s.selectDestination(targets)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no target models specified in rule")
}

func TestSelectDestination_NilTarget(t *testing.T) {
	s := &store{}
	_, err := s.selectDestination([]*aiv1alpha1.TargetModel{nil})
	assert.EqualError(t, err, "target model must not be nil")
}

func TestModelTargetFromDestination_NilTarget(t *testing.T) {
	_, err := modelTargetFromDestination("default", nil)
	assert.EqualError(t, err, "target backend must not be nil")
}

func TestToWeightedSlice_SingleTarget(t *testing.T) {
	weight := uint32(100)
	targets := []*aiv1alpha1.TargetModel{
		{ModelServerName: "server-a", Weight: &weight},
	}
	result, err := toWeightedSlice(targets)
	assert.NoError(t, err)
	assert.Equal(t, []uint32{100}, result)
}

func TestToWeightedSlice_MultipleTargets(t *testing.T) {
	w1 := uint32(70)
	w2 := uint32(30)
	targets := []*aiv1alpha1.TargetModel{
		{ModelServerName: "server-a", Weight: &w1},
		{ModelServerName: "server-b", Weight: &w2},
	}
	result, err := toWeightedSlice(targets)
	assert.NoError(t, err)
	assert.Equal(t, []uint32{70, 30}, result)
}

func TestToWeightedSlice_NoWeights(t *testing.T) {
	targets := []*aiv1alpha1.TargetModel{
		{ModelServerName: "server-a"},
		{ModelServerName: "server-b"},
	}
	result, err := toWeightedSlice(targets)
	assert.NoError(t, err)
	assert.Equal(t, []uint32{1, 1}, result)
}

func TestToWeightedSlice_MixedWeights(t *testing.T) {
	w1 := uint32(50)
	targets := []*aiv1alpha1.TargetModel{
		{ModelServerName: "server-a", Weight: &w1},
		{ModelServerName: "server-b"}, // no weight
	}
	_, err := toWeightedSlice(targets)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "weight field in targetModel must be either fully specified or not specified")
}

func TestSelectFromWeightedSlice_EmptyWeights(t *testing.T) {
	_, err := selectFromWeightedSlice([]uint32{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no weights provided")
}

func TestSelectFromWeightedSlice_ZeroTotalWeight(t *testing.T) {
	// This test verifies the fix for the panic when all weights are zero.
	// Before the fix, rng.Intn(0) would panic.
	_, err := selectFromWeightedSlice([]uint32{0, 0, 0})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "total weight is zero")
}

func TestSelectFromWeightedSlice_ValidWeights(t *testing.T) {
	// Run multiple times to verify no panics and results are within range
	for i := 0; i < 100; i++ {
		idx, err := selectFromWeightedSlice([]uint32{50, 30, 20})
		assert.NoError(t, err)
		assert.True(t, idx >= 0 && idx < 3, "index should be in range [0, 3)")
	}
}

func TestMatchModelTarget_EmptyTargetModels_NoPanic(t *testing.T) {
	// This is the end-to-end test for the bug: a ModelRoute with a rule
	// that has empty TargetModels should return an error, not panic.
	s := &store{
		routeInfo:          make(map[string]*modelRouteInfo),
		routes:             make(map[string][]*aiv1alpha1.ModelRoute),
		loraRoutes:         make(map[string][]*aiv1alpha1.ModelRoute),
		gatewayModelRoutes: make(map[string]sets.Set[string]),
	}

	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "broken-route",
		},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "my-model",
			Rules: []*aiv1alpha1.Rule{
				{
					Name:         "catch-all",
					TargetModels: []*aiv1alpha1.TargetModel{}, // empty — the bug trigger
				},
			},
		},
	}
	s.AddOrUpdateModelRoute(mr)

	req := &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}}

	// Before the fix this would panic. After the fix it returns an error.
	assert.NotPanics(t, func() {
		_, _, _, _, err := s.MatchModelTarget("my-model", req, "")
		assert.Error(t, err)
	})
}

func TestMatchModelTarget_EmptyTargetModels_FallsThrough(t *testing.T) {
	// When the first rule has empty TargetModels but a second rule is valid,
	// the request should fall through to the second rule.
	s := &store{
		routeInfo:          make(map[string]*modelRouteInfo),
		routes:             make(map[string][]*aiv1alpha1.ModelRoute),
		loraRoutes:         make(map[string][]*aiv1alpha1.ModelRoute),
		gatewayModelRoutes: make(map[string]sets.Set[string]),
	}

	w := uint32(100)
	mr := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "route-with-fallback",
		},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: "my-model",
			Rules: []*aiv1alpha1.Rule{
				{
					Name: "broken-rule",
					ModelMatch: &aiv1alpha1.ModelMatch{
						Uri: &aiv1alpha1.StringMatch{Exact: ptr("/v1/broken")},
					},
					TargetModels: []*aiv1alpha1.TargetModel{}, // empty
				},
				{
					Name: "valid-rule",
					TargetModels: []*aiv1alpha1.TargetModel{
						{ModelServerName: "good-server", Weight: &w},
					},
				},
			},
		},
	}
	s.AddOrUpdateModelRoute(mr)

	req := &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}}
	target, _, _, _, err := s.MatchModelTarget("my-model", req, "")
	assert.NoError(t, err)
	assert.Equal(t, ModelTargetKindModelServer, target.Kind)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "good-server"}, target.Name)
}

func TestMatchModelTarget_GatewayScoped(t *testing.T) {
	kindGateway := gatewayv1.Kind("Gateway")
	kindService := gatewayv1.Kind("Service")
	sectionHTTPS := gatewayv1.SectionName("https")
	sectionNonexistent := gatewayv1.SectionName("nonexistent-listener")

	tests := []struct {
		name           string
		setupStore     func() *store
		modelName      string
		gatewayKey     string
		request        *http.Request
		expectedServer types.NamespacedName
		expectedIsLora bool
		expectedError  bool
	}{
		{
			name: "route matches correct gateway",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "my-gateway"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "my-gateway", Kind: &kindGateway}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:      "llama3",
			gatewayKey:     "default/my-gateway",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "llama3-server"},
			expectedIsLora: false,
			expectedError:  false,
		},
		{
			name: "route skipped for non-gateway parentRef kind",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "my-gateway"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "my-gateway", Kind: &kindService}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:     "llama3",
			gatewayKey:    "default/my-gateway",
			request:       &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedError: true,
		},
		{
			name: "route skipped for different gateway",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gateway-a"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gateway-b"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "gateway-a", Kind: &kindGateway}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "server-a", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:     "llama3",
			gatewayKey:    "default/gateway-b",
			request:       &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedError: true,
		},
		{
			name: "route without parentRefs matches gateway in same namespace",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "my-gateway"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama3",
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:      "llama3",
			gatewayKey:     "default/my-gateway",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "llama3-server"},
			expectedError:  false,
		},
		{
			name: "route without parentRefs skips gateway in different namespace",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "my-gateway"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama3",
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:     "llama3",
			gatewayKey:    "other/my-gateway",
			request:       &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedError: true,
		},
		{
			name: "route without parentRefs matches when gatewayKey is empty",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName: "llama3",
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:      "llama3",
			gatewayKey:     "",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "llama3-server"},
			expectedError:  false,
		},
		{
			name: "gateway not in store returns error",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "my-gateway", Kind: &kindGateway}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:     "llama3",
			gatewayKey:    "default/my-gateway",
			request:       &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedError: true,
		},
		{
			name: "sectionName matches existing listener",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "my-gateway"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}, {Name: "https"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "my-gateway", Kind: &kindGateway, SectionName: &sectionHTTPS}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:      "llama3",
			gatewayKey:     "default/my-gateway",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "llama3-server"},
			expectedError:  false,
		},
		{
			name: "sectionName does not match any listener",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "my-gateway"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "my-gateway", Kind: &kindGateway, SectionName: &sectionNonexistent}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "llama3-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:     "llama3",
			gatewayKey:    "default/my-gateway",
			request:       &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedError: true,
		},
		{
			name: "lora-only route matched via gateway key",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "my-gateway"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "lora-route"},
					Spec: aiv1alpha1.ModelRouteSpec{
						LoraAdapters: []string{"math-lora"},
						ParentRefs:   []gatewayv1.ParentReference{{Name: "my-gateway", Kind: &kindGateway}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "lora-server", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:      "math-lora",
			gatewayKey:     "default/my-gateway",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "lora-server"},
			expectedIsLora: true,
			expectedError:  false,
		},
		{
			name: "multiple routes — only matching gateway selected",
			setupStore: func() *store {
				s := newStore()
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gateway-a"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				s.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gateway-b"},
					Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "http"}}},
				})
				kindA := gatewayv1.Kind("Gateway")
				kindB := gatewayv1.Kind("Gateway")
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-a"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "gateway-a", Kind: &kindA}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "server-a", Weight: ptr(uint32(100))}}},
						},
					},
				})
				s.AddOrUpdateModelRoute(&aiv1alpha1.ModelRoute{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-b"},
					Spec: aiv1alpha1.ModelRouteSpec{
						ModelName:  "llama3",
						ParentRefs: []gatewayv1.ParentReference{{Name: "gateway-b", Kind: &kindB}},
						Rules: []*aiv1alpha1.Rule{
							{Name: "r", TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "server-b", Weight: ptr(uint32(100))}}},
						},
					},
				})
				return s
			},
			modelName:      "llama3",
			gatewayKey:     "default/gateway-a",
			request:        &http.Request{URL: &url.URL{Path: "/v1/chat/completions"}},
			expectedServer: types.NamespacedName{Namespace: "default", Name: "server-a"},
			expectedError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.setupStore()
			target, isLora, _, _, err := s.MatchModelTarget(tt.modelName, tt.request, tt.gatewayKey)

			if tt.expectedError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedIsLora, isLora)
			assert.Equal(t, ModelTargetKindModelServer, target.Kind)
			assert.Equal(t, tt.expectedServer, target.Name)
		})
	}
}

func TestStoreRunBoundedConcurrency(t *testing.T) {
	const testPodCount = 150 // > maxConcurrentPodScrapes (100)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var metricsCalls, modelsCalls atomic.Int64

	s := &store{
		pods:                  sync.Map{},
		modelServer:           sync.Map{},
		initialSynced:         &atomic.Bool{},
		metricsScrapeInterval: 10 * time.Millisecond,
		podRuntimeInspector: &fakePodRuntimeInspector{
			metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
				current := inFlight.Add(1)
				defer inFlight.Add(-1)

				// Track max concurrent goroutines
				for {
					max := maxInFlight.Load()
					if current <= max {
						break
					}
					if maxInFlight.CompareAndSwap(max, current) {
						break
					}
				}

				// Small sleep to ensure goroutines pile up and hit the cap
				time.Sleep(2 * time.Millisecond)

				metricsCalls.Add(1)
				return nil, nil
			},
			modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
				modelsCalls.Add(1)
				return nil, nil
			},
		},
	}

	for i := 0; i < testPodCount; i++ {
		podName := types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("pod%d", i)}
		s.pods.Store(podName, &PodInfo{
			Pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace},
				Status:     corev1.PodStatus{PodIP: fmt.Sprintf("10.0.0.%d", i)},
			},
			engine:      "vLLM",
			modelServer: sets.New[types.NamespacedName](types.NamespacedName{Namespace: "default", Name: "model"}),
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the actual Run loop
	s.Run(ctx)

	// Wait for at least one full cycle of scrapes
	assert.Eventually(t, func() bool {
		return metricsCalls.Load() >= int64(testPodCount) && modelsCalls.Load() >= int64(testPodCount)
	}, 2*time.Second, 10*time.Millisecond)

	// Verify the bound was respected and parallelism actually occurred
	assert.Greater(t, maxInFlight.Load(), int32(1), "expected at least some parallelism in scrapes")
	assert.LessOrEqual(t, maxInFlight.Load(), int32(maxConcurrentPodScrapes), "in-flight requests should never exceed the semaphore cap")
}

func TestMatchString(t *testing.T) {
	tests := []struct {
		name  string
		match *aiv1alpha1.StringMatch
		value string
		want  bool
	}{
		{
			name:  "exact match",
			match: &aiv1alpha1.StringMatch{Exact: ptr("prod")},
			value: "prod",
			want:  true,
		},
		{
			name:  "exact mismatch",
			match: &aiv1alpha1.StringMatch{Exact: ptr("prod")},
			value: "staging",
			want:  false,
		},
		{
			name:  "prefix match",
			match: &aiv1alpha1.StringMatch{Prefix: ptr("/v1/")},
			value: "/v1/chat/completions",
			want:  true,
		},
		{
			name:  "prefix mismatch",
			match: &aiv1alpha1.StringMatch{Prefix: ptr("/v1/")},
			value: "/v2/chat",
			want:  false,
		},
		{
			name:  "regex match",
			match: &aiv1alpha1.StringMatch{Regex: ptr("^(acme|globex)-prod$")},
			value: "globex-prod",
			want:  true,
		},
		{
			name:  "regex mismatch",
			match: &aiv1alpha1.StringMatch{Regex: ptr("^(acme|globex)-prod$")},
			value: "initech-prod",
			want:  false,
		},
		{
			name:  "invalid regex never matches",
			match: &aiv1alpha1.StringMatch{Regex: ptr("^(unclosed")},
			value: "anything",
			want:  false,
		},
		{
			name:  "no matcher set matches everything",
			match: &aiv1alpha1.StringMatch{},
			value: "anything",
			want:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &store{}
			assert.Equal(t, tt.want, s.matchString(tt.match, tt.value))
		})
	}
}

func TestCompileRegexReusesCompiledPattern(t *testing.T) {
	s := &store{}

	first, err := s.compileRegex("^cache-me-[0-9]+$")
	assert.NoError(t, err)
	second, err := s.compileRegex("^cache-me-[0-9]+$")
	assert.NoError(t, err)
	assert.Same(t, first, second, "the same pattern should not be recompiled")

	re, err := s.compileRegex("^(still-unclosed")
	assert.Error(t, err)
	assert.Nil(t, re)
	// Failures are cached too, so a bad pattern is not recompiled per request.
	_, errAgain := s.compileRegex("^(still-unclosed")
	assert.Equal(t, err, errAgain)
}

func TestCompileRegexConcurrent(t *testing.T) {
	s := &store{}

	var wg sync.WaitGroup
	got := make([]*regexp.Regexp, 32)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			re, err := s.compileRegex("^concurrent-[a-z]+$")
			assert.NoError(t, err)
			got[i] = re
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(got); i++ {
		assert.Same(t, got[0], got[i], "all goroutines should share one compiled pattern")
	}
}

func newTestRouteStore() *store {
	return &store{
		routeInfo:          make(map[string]*modelRouteInfo),
		routes:             make(map[string][]*aiv1alpha1.ModelRoute),
		loraRoutes:         make(map[string][]*aiv1alpha1.ModelRoute),
		gatewayModelRoutes: make(map[string]sets.Set[string]),
	}
}

func regexModelRoute(namespace, name, model, pattern string) *aiv1alpha1.ModelRoute {
	return &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: aiv1alpha1.ModelRouteSpec{
			ModelName: model,
			Rules: []*aiv1alpha1.Rule{
				{
					TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "server"}},
					ModelMatch: &aiv1alpha1.ModelMatch{
						Uri: &aiv1alpha1.StringMatch{Regex: ptr(pattern)},
					},
				},
			},
		},
	}
}

func cachedPatterns(s *store) []string {
	var out []string
	s.regexCache.Range(func(key, _ any) bool {
		out = append(out, key.(string))
		return true
	})
	return out
}

func TestGCRegexCacheDropsUnreferencedPatterns(t *testing.T) {
	s := newTestRouteStore()
	const pattern = "^/v1/gc-me$"
	assert.NoError(t, s.AddOrUpdateModelRoute(regexModelRoute("default", "r1", "m1", pattern)))

	req := &http.Request{URL: &url.URL{Path: "/v1/gc-me"}, Header: http.Header{}}
	_, _, _, _, err := s.MatchModelTarget("m1", req, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{pattern}, cachedPatterns(s), "pattern should be cached after a matching request")

	assert.NoError(t, s.DeleteModelRoute("default/r1"))
	assert.Empty(t, cachedPatterns(s), "deleting the route should drop its compiled pattern")
}

func TestGCRegexCacheKeepsPatternsStillInUse(t *testing.T) {
	s := newTestRouteStore()
	const shared = "^/v1/shared$"
	assert.NoError(t, s.AddOrUpdateModelRoute(regexModelRoute("default", "r1", "m1", shared)))
	assert.NoError(t, s.AddOrUpdateModelRoute(regexModelRoute("default", "r2", "m2", shared)))

	req := &http.Request{URL: &url.URL{Path: "/v1/shared"}, Header: http.Header{}}
	_, _, _, _, err := s.MatchModelTarget("m1", req, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{shared}, cachedPatterns(s))

	// r2 still references the pattern, so it must survive r1 going away.
	assert.NoError(t, s.DeleteModelRoute("default/r1"))
	assert.Equal(t, []string{shared}, cachedPatterns(s))

	assert.NoError(t, s.DeleteModelRoute("default/r2"))
	assert.Empty(t, cachedPatterns(s))
}

// TestRegexCacheUnderRouteChurn drives gcRegexCache and the request path at once
func TestRegexCacheUnderRouteChurn(t *testing.T) {
	s := newTestRouteStore()
	assert.NoError(t, s.AddOrUpdateModelRoute(regexModelRoute("default", "stable", "stable-model", "^/v1/stable$")))

	stop := make(chan struct{})
	var readers, writers sync.WaitGroup

	// Readers keep matching against the stable route until told to stop.
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			req := &http.Request{URL: &url.URL{Path: "/v1/stable"}, Header: http.Header{}}
			for {
				select {
				case <-stop:
					return
				default:
					_, _, _, _, _ = s.MatchModelTarget("stable-model", req, "")
				}
			}
		}()
	}

	// Writers churn short-lived routes, each with its own pattern.
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func(w int) {
			defer writers.Done()
			for i := 0; i < 100; i++ {
				name := fmt.Sprintf("churn-%d-%d", w, i)
				pattern := fmt.Sprintf("^/v1/churn-%d-%d$", w, i)
				_ = s.AddOrUpdateModelRoute(regexModelRoute("default", name, name, pattern))
				_ = s.DeleteModelRoute("default/" + name)
			}
		}(w)
	}

	// Release the readers only once the writers are done.
	writers.Wait()
	close(stop)
	readers.Wait()

	// Every churned route is gone, so only the stable route's pattern may remain.
	remaining := cachedPatterns(s)
	assert.LessOrEqual(t, len(remaining), 1, "cache should not retain patterns from deleted routes, got %v", remaining)
}

func BenchmarkSelectRuleRegex(b *testing.B) {
	s := &store{}
	rules := []*aiv1alpha1.Rule{
		{
			ModelMatch: &aiv1alpha1.ModelMatch{
				Headers: map[string]*aiv1alpha1.StringMatch{
					"x-tenant": {Regex: ptr("^(acme|globex|initech)-(prod|staging)$")},
				},
				Uri: &aiv1alpha1.StringMatch{Regex: ptr("^/v1/(chat/completions|completions)$")},
			},
		},
	}
	req, _ := http.NewRequest(http.MethodPost, "http://x/v1/chat/completions", nil)
	req.Header.Set("x-tenant", "globex-prod")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.selectRule("m", req, rules); err != nil {
			b.Fatal(err)
		}
	}
}

func TestGetPodWorkloadPort(t *testing.T) {
	workloadPort := int32(8000)
	endpointPort := "9000"

	tests := []struct {
		name         string
		workloadPort int32
		annotations  map[string]string
		expected     uint32
	}{
		{
			name:         "workload port only",
			workloadPort: workloadPort,
			expected:     8000,
		},
		{
			name:         "endpoint port overrides workload port",
			workloadPort: workloadPort,
			annotations:  map[string]string{utils.EndpointPortAnnotation: endpointPort},
			expected:     9000,
		},
		{
			// Static endpoints may declare every port per endpoint, leaving
			// spec.workloadPort unset.
			name:        "endpoint port without workload port",
			annotations: map[string]string{utils.EndpointPortAnnotation: endpointPort},
			expected:    9000,
		},
		{
			name:     "no port configured",
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New().(*store)
			ms := &aiv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ms"},
				Spec: aiv1alpha1.ModelServerSpec{
					WorkloadPort: aiv1alpha1.WorkloadPort{Port: tt.workloadPort},
				},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "default",
					Name:        "pod1",
					Annotations: tt.annotations,
				},
			}
			assert.NoError(t, s.AddOrUpdateModelServer(ms, nil))
			assert.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))

			podInfo := s.GetPodInfo(utils.GetNamespaceName(pod))
			assert.NotNil(t, podInfo)
			assert.Equal(t, tt.expected, s.getPodWorkloadPort(podInfo))
		})
	}
}

func TestPodWorkloadPortFollowsEngineWinner(t *testing.T) {
	now := time.Now()

	oldest := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "z-older",
			CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: 8000},
		},
	}

	newer := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "a-newer",
			CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: 30000},
		},
	}

	tests := []struct {
		name         string
		modelServers []*aiv1alpha1.ModelServer
	}{
		{
			name:         "newer model server first",
			modelServers: []*aiv1alpha1.ModelServer{newer, oldest},
		},
		{
			name:         "oldest model server first",
			modelServers: []*aiv1alpha1.ModelServer{oldest, newer},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var metricsEngine string
			var metricsPort uint32
			var modelsEngine string
			var modelsPort uint32

			inspector := &fakePodRuntimeInspector{
				metricsFn: func(
					engine string,
					_ *corev1.Pod,
					port uint32,
					_ map[string]*dto.Histogram,
				) (map[string]float64, map[string]*dto.Histogram) {
					metricsEngine = engine
					metricsPort = port
					return nil, nil
				},
				modelsFn: func(
					engine string,
					_ *corev1.Pod,
					port uint32,
				) ([]string, error) {
					modelsEngine = engine
					modelsPort = port
					return nil, nil
				},
			}

			s := newStore(inspector)

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "pod1",
				},
				Status: corev1.PodStatus{
					PodIP: "10.0.0.1",
				},
			}

			for _, ms := range tt.modelServers {
				require.NoError(t, s.AddOrUpdateModelServer(ms, nil))
			}

			require.NoError(t, s.AddOrUpdatePod(pod, tt.modelServers))

			podInfo := s.GetPodInfo(utils.GetNamespaceName(pod))
			require.NotNil(t, podInfo)

			assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())
			assert.Equal(t, uint32(8000), s.getPodWorkloadPort(podInfo))

			assert.Equal(t, string(aiv1alpha1.VLLM), metricsEngine)
			assert.Equal(t, uint32(8000), metricsPort)

			assert.Equal(t, string(aiv1alpha1.VLLM), modelsEngine)
			assert.Equal(t, uint32(8000), modelsPort)
		})
	}
}

func TestPodWorkloadPortUsesWinningModelServerWhenPortIsZero(t *testing.T) {
	now := time.Now()

	oldest := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "oldest",
			CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: 0},
		},
	}

	newer := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "newer",
			CreationTimestamp: metav1.NewTime(now),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
			WorkloadPort:    aiv1alpha1.WorkloadPort{Port: 30000},
		},
	}

	s := newStore(&fakePodRuntimeInspector{})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod1",
		},
	}

	require.NoError(t, s.AddOrUpdateModelServer(oldest, nil))
	require.NoError(t, s.AddOrUpdateModelServer(newer, nil))
	require.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{newer, oldest}))

	podInfo := s.GetPodInfo(utils.GetNamespaceName(pod))
	require.NotNil(t, podInfo)

	assert.Equal(t, string(aiv1alpha1.VLLM), podInfo.GetEngine())
	assert.Zero(t, s.getPodWorkloadPort(podInfo))
}

func newUpdateTestPodInfo(engine, podIP string, withPod bool) *PodInfo {
	podInfo := &PodInfo{
		engine: engine,
		models: sets.New[string](),
	}
	if withPod {
		podInfo.Pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod1"},
			Status:     corev1.PodStatus{PodIP: podIP},
		}
	}
	return podInfo
}

func TestUpdatePodMetricsReturnValue(t *testing.T) {
	tests := []struct {
		name           string
		engine         string
		podIP          string
		withPod        bool
		metricsFn      func(string, *corev1.Pod, uint32, map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram)
		want           bool
		wantCalls      int64
		wantWaitingNum float64
	}{
		{
			name:    "gauge metrics fetched",
			engine:  "vLLM",
			podIP:   "10.0.0.1",
			withPod: true,
			metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
				return map[string]float64{utils.RequestWaitingNum: 3}, nil
			},
			want:           true,
			wantCalls:      1,
			wantWaitingNum: 3,
		},
		{
			// backend.GetPodMetrics returns nil, nil on HTTP errors and timeouts.
			name:    "metrics fetch failed",
			engine:  "vLLM",
			podIP:   "10.0.0.1",
			withPod: true,
			metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
				return nil, nil
			},
			want:      false,
			wantCalls: 1,
		},
		{name: "engine not set", engine: "", podIP: "10.0.0.1", withPod: true, want: false, wantCalls: 0},
		{name: "pod not set", engine: "vLLM", withPod: false, want: false, wantCalls: 0},
		{name: "pod IP not assigned", engine: "vLLM", podIP: "", withPod: true, want: false, wantCalls: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inspector := &fakePodRuntimeInspector{metricsFn: tt.metricsFn}
			s := &store{podRuntimeInspector: inspector}
			podInfo := newUpdateTestPodInfo(tt.engine, tt.podIP, tt.withPod)

			got := s.updatePodMetrics(podInfo)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantCalls, inspector.metricsCalls.Load())
			assert.Equal(t, tt.wantWaitingNum, podInfo.GetRequestWaitingNum())
		})
	}
}

func TestUpdatePodModelsReturnValue(t *testing.T) {
	tests := []struct {
		name       string
		engine     string
		podIP      string
		withPod    bool
		modelsFn   func(string, *corev1.Pod, uint32) ([]string, error)
		want       bool
		wantCalls  int64
		wantModels []string
	}{
		{
			name:    "models fetched",
			engine:  "vLLM",
			podIP:   "10.0.0.1",
			withPod: true,
			modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
				return []string{"llama"}, nil
			},
			want:       true,
			wantCalls:  1,
			wantModels: []string{"llama"},
		},
		{
			name:    "models fetch failed",
			engine:  "vLLM",
			podIP:   "10.0.0.1",
			withPod: true,
			modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
				return nil, errors.New("connection refused")
			},
			want:      false,
			wantCalls: 1,
		},
		{
			name:      "engine not set",
			engine:    "",
			podIP:     "10.0.0.1",
			withPod:   true,
			want:      false,
			wantCalls: 0,
		},
		{
			name:      "pod not set",
			engine:    "vLLM",
			withPod:   false,
			want:      false,
			wantCalls: 0,
		},
		{
			name:      "pod IP not assigned",
			engine:    "vLLM",
			podIP:     "",
			withPod:   true,
			want:      false,
			wantCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inspector := &fakePodRuntimeInspector{modelsFn: tt.modelsFn}
			s := &store{podRuntimeInspector: inspector}
			podInfo := newUpdateTestPodInfo(tt.engine, tt.podIP, tt.withPod)

			got := s.updatePodModels(podInfo)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantCalls, inspector.modelsCalls.Load())
			assert.ElementsMatch(t, tt.wantModels, sets.List(podInfo.models))
		})
	}
}

func TestUpdatePodMetricsDiscardsResultsAfterEngineChange(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	sum := float64(10)
	count := uint64(5)
	newHistogram := &dto.Histogram{
		SampleSum:   &sum,
		SampleCount: &count,
	}

	inspector := &fakePodRuntimeInspector{
		metricsFn: func(engine string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
			assert.Equal(t, "vLLM", engine)
			close(entered)
			<-release

			return map[string]float64{
					utils.KVCacheUsage:      0.8,
					utils.RequestWaitingNum: 9,
					utils.RequestRunningNum: 6,
					utils.TPOT:              0.5,
					utils.TTFT:              1.5,
				},
				map[string]*dto.Histogram{
					utils.TPOT: newHistogram,
					utils.TTFT: newHistogram,
				}
		},
	}

	s := &store{podRuntimeInspector: inspector}

	oldHistogram := &dto.Histogram{}
	podInfo := &PodInfo{
		Pod: &corev1.Pod{
			Status: corev1.PodStatus{PodIP: "10.0.0.1"},
		},
		engine:             "vLLM",
		GPUCacheUsage:      0.4,
		RequestWaitingNum:  3,
		RequestRunningNum:  2,
		TPOT:               0.1,
		TTFT:               0.2,
		TimePerOutputToken: oldHistogram,
		TimeToFirstToken:   oldHistogram,
		histogramSeries:    map[string]*dto.Histogram{"old-series": oldHistogram},
		models:             sets.New[string]("old-model"),
	}

	done := make(chan bool, 1)
	go func() {
		done <- s.updatePodMetrics(podInfo)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("metrics scrape did not start")
	}

	// Change the engine while the old vLLM scrape is in flight.
	podInfo.SetEngine("SGLang")
	close(release)

	assert.False(t, <-done, "stale metrics must be rejected")

	assert.Equal(t, "SGLang", podInfo.GetEngine())
	assert.Zero(t, podInfo.GetGPUCacheUsage())
	assert.Zero(t, podInfo.GetRequestWaitingNum())
	assert.Zero(t, podInfo.GetRequestRunningNum())
	assert.Zero(t, podInfo.GetTPOT())
	assert.Zero(t, podInfo.GetTTFT())

	assert.Nil(t, podInfo.TimePerOutputToken)
	assert.Nil(t, podInfo.TimeToFirstToken)
	assert.Empty(t, podInfo.histogramSeries)
	assert.Empty(t, podInfo.GetModels())
}

func TestUpdatePodModelsDiscardsResultsAfterEngineChange(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	inspector := &fakePodRuntimeInspector{
		modelsFn: func(engine string, _ *corev1.Pod, _ uint32) ([]string, error) {
			assert.Equal(t, "vLLM", engine)
			close(entered)
			<-release

			return []string{"old-engine-model"}, nil
		},
	}

	s := &store{podRuntimeInspector: inspector}

	podInfo := &PodInfo{
		Pod: &corev1.Pod{
			Status: corev1.PodStatus{PodIP: "10.0.0.1"},
		},
		engine: "vLLM",
		models: sets.New[string]("previous-model"),
	}

	done := make(chan bool, 1)
	go func() {
		done <- s.updatePodModels(podInfo)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("model scrape did not start")
	}

	// Change the engine while the old vLLM model query is in flight.
	podInfo.SetEngine("SGLang")
	close(release)

	assert.False(t, <-done, "stale model results must be rejected")

	assert.Equal(t, "SGLang", podInfo.GetEngine())
	assert.Empty(t, podInfo.GetModels())
}

// newHeldSessionBoostQueue returns a session-boost queue holding one request.
// The queue's dequeue loop is not started, so a recheck signal stays buffered
// in recheckCh where the test can observe it.
func newHeldSessionBoostQueue(t *testing.T) *RequestPriorityQueue {
	t.Helper()
	cfg := DefaultFairnessQueueConfig()
	cfg.SessionBoostEnabled = true
	busy := func() bool { return false }
	q := NewRequestPriorityQueueWithConfig(nil, cfg, nil, busy)
	t.Cleanup(q.Close)
	err := q.PushRequest(&Request{UserID: "u", ModelName: "llama", RequestTime: time.Now(), NotifyChan: make(chan struct{})})
	assert.NoError(t, err)
	return q
}

func newSessionBoostStoreConfig() FairnessQueueConfig {
	cfg := DefaultFairnessQueueConfig()
	cfg.SessionBoostEnabled = true
	return cfg
}

func TestStoreRunRecheckNotBlockedBySlowPod(t *testing.T) {
	gauge := map[string]float64{utils.RequestWaitingNum: 0}

	tests := []struct {
		name        string
		fastMetrics map[string]float64
		fastModels  error
		wantRecheck int
	}{
		{name: "metrics and models fetched", fastMetrics: gauge, fastModels: nil, wantRecheck: 1},
		{name: "only metrics fetched", fastMetrics: gauge, fastModels: errors.New("connection refused"), wantRecheck: 1},
		{name: "only models fetched", fastMetrics: nil, fastModels: nil, wantRecheck: 1},
		{name: "both fetches failed", fastMetrics: nil, fastModels: errors.New("connection refused"), wantRecheck: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The slow pod blocks in its metrics fetch until released, standing in
			// for a Ready pod whose metrics endpoint hangs. Both of its fetches
			// fail, so it never sends a recheck signal of its own.
			releaseSlow := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseSlow) })
			defer release()

			inspector := &fakePodRuntimeInspector{
				metricsFn: func(_ string, pod *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
					if pod.Name == "slow" {
						<-releaseSlow
						return nil, nil
					}
					return tt.fastMetrics, nil
				},
				modelsFn: func(_ string, pod *corev1.Pod, _ uint32) ([]string, error) {
					if pod.Name == "slow" {
						return nil, errors.New("connection refused")
					}
					if tt.fastModels != nil {
						return nil, tt.fastModels
					}
					return []string{"llama"}, nil
				},
			}

			s := &store{
				fairnessQueueConfig:   newSessionBoostStoreConfig(),
				initialSynced:         &atomic.Bool{},
				metricsScrapeInterval: time.Hour, // a single round is enough
				podRuntimeInspector:   inspector,
			}
			for _, name := range []string{"slow", "fast"} {
				s.pods.Store(types.NamespacedName{Namespace: "default", Name: name}, &PodInfo{
					Pod: &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
						Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
					},
					engine: "vLLM",
					models: sets.New[string](),
				})
			}
			held := newHeldSessionBoostQueue(t)
			s.requestWaitingQueue.Store("llama", held)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			s.Run(ctx)

			// Phase 1: while the slow pod is still blocked, the fast pod's
			// refresh must already have signalled the held queue.
			if tt.wantRecheck > 0 {
				assert.Eventually(t, func() bool {
					return len(held.recheckCh) == tt.wantRecheck
				}, 5*time.Second, 10*time.Millisecond)
				assert.False(t, s.HasSynced(), "scrape round should still be waiting on the slow pod")
			}

			// Phase 2: once the round completes, every pod goroutine has
			// returned, so the signal count is final.
			release()
			assert.Eventually(t, s.HasSynced, 5*time.Second, 10*time.Millisecond)
			assert.Equal(t, tt.wantRecheck, len(held.recheckCh))
		})
	}
}

func TestStoreAddOrUpdatePodRecheck(t *testing.T) {
	gauge := map[string]float64{utils.RequestWaitingNum: 0}

	tests := []struct {
		name        string
		metrics     map[string]float64
		modelsErr   error
		wantRecheck int
	}{
		{name: "metrics and models fetched", metrics: gauge, modelsErr: nil, wantRecheck: 1},
		{name: "only metrics fetched", metrics: gauge, modelsErr: errors.New("connection refused"), wantRecheck: 1},
		{name: "only models fetched", metrics: nil, modelsErr: nil, wantRecheck: 1},
		{name: "both fetches failed", metrics: nil, modelsErr: errors.New("connection refused"), wantRecheck: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inspector := &fakePodRuntimeInspector{
				metricsFn: func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
					return tt.metrics, nil
				},
				modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
					if tt.modelsErr != nil {
						return nil, tt.modelsErr
					}
					return []string{"llama"}, nil
				},
			}
			s := &store{
				fairnessQueueConfig: newSessionBoostStoreConfig(),
				podRuntimeInspector: inspector,
			}
			held := newHeldSessionBoostQueue(t)
			s.requestWaitingQueue.Store("llama", held)

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod1"},
				Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
			}
			ms := &aiv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ms1"},
				Spec:       aiv1alpha1.ModelServerSpec{InferenceEngine: aiv1alpha1.VLLM},
			}

			err := s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms})

			assert.NoError(t, err)
			assert.Equal(t, tt.wantRecheck, len(held.recheckCh))
		})
	}
}

func TestStorePodRemovalRechecksHeldRequests(t *testing.T) {
	ms1 := types.NamespacedName{Namespace: "default", Name: "ms1"}
	ms2 := types.NamespacedName{Namespace: "default", Name: "ms2"}
	podName := func(name string) types.NamespacedName {
		return types.NamespacedName{Namespace: "default", Name: name}
	}

	tests := []struct {
		name         string
		pods         map[string][]types.NamespacedName // pod name -> model servers it belongs to
		remove       func(s *store) error
		wantAdmitted bool
	}{
		{
			name:         "DeletePod removes the last serving pod",
			pods:         map[string][]types.NamespacedName{"busy": {ms1}},
			remove:       func(s *store) error { return s.DeletePod(podName("busy")) },
			wantAdmitted: true,
		},
		{
			name:         "DeletePod leaves a busy pod serving",
			pods:         map[string][]types.NamespacedName{"busy-1": {ms1}, "busy-2": {ms1}},
			remove:       func(s *store) error { return s.DeletePod(podName("busy-1")) },
			wantAdmitted: false,
		},
		{
			name:         "DeleteModelServer removes the last serving pod",
			pods:         map[string][]types.NamespacedName{"busy": {ms1}},
			remove:       func(s *store) error { return s.DeleteModelServer(ms1) },
			wantAdmitted: true,
		},
		{
			name:         "DeleteModelServer keeps a pod still owned by another model server",
			pods:         map[string][]types.NamespacedName{"busy-1": {ms1}, "busy-2": {ms1, ms2}},
			remove:       func(s *store) error { return s.DeleteModelServer(ms1) },
			wantAdmitted: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &store{
				fairnessQueueConfig: newSessionBoostStoreConfig(),
				routes: map[string][]*aiv1alpha1.ModelRoute{
					"llama": {sessionBoostTestRoute("llama", nil, sessionBoostTestRule(nil, "ms1", "ms2"))},
				},
			}
			msPods := map[types.NamespacedName]sets.Set[types.NamespacedName]{}
			for name, servers := range tt.pods {
				s.pods.Store(podName(name), &PodInfo{
					Pod: &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
						Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
					},
					engine:            "vLLM",
					modelServer:       sets.New(servers...),
					models:            sets.New[string]("llama"),
					RequestWaitingNum: 5, // every pod is busy, so the request is held
				})
				for _, ms := range servers {
					if msPods[ms] == nil {
						msPods[ms] = sets.New[types.NamespacedName]()
					}
					msPods[ms].Insert(podName(name))
				}
			}
			for ms, pods := range msPods {
				modelServerObj := newModelServer(&aiv1alpha1.ModelServer{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ms.Namespace,
						Name:      ms.Name,
					},
					Spec: aiv1alpha1.ModelServerSpec{
						InferenceEngine: aiv1alpha1.VLLM,
					},
				})

				for podName := range pods {
					modelServerObj.addPod(podName)
				}

				s.modelServer.Store(ms, modelServerObj)
			}

			// Wrap the store's real checker to count completed evaluations, which
			// tells the test when the queue has acted on a signal.
			var checks atomic.Int64
			checker := s.makeBackendWaitingChecker("llama")
			q := NewRequestPriorityQueueWithConfig(nil, s.fairnessQueueConfig, nil, func() bool {
				defer checks.Add(1)
				return checker()
			})
			q.podCounter = s.makeBackendPodCounter("llama")
			t.Cleanup(q.Close)
			s.requestWaitingQueue.Store("llama", q)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go q.Run(ctx, 0)

			req := &Request{UserID: "u", ModelName: "llama", RequestTime: time.Now(), NotifyChan: make(chan struct{})}
			assert.NoError(t, q.PushRequest(req))

			// The arrival is evaluated against busy pods and held.
			assert.Eventually(t, func() bool { return checks.Load() >= 1 }, 5*time.Second, 10*time.Millisecond)
			assert.False(t, isClosed(req.NotifyChan), "request should be held while all pods are busy")

			assert.NoError(t, tt.remove(s))

			// The removal must make the queue re-evaluate admission.
			assert.Eventually(t, func() bool { return checks.Load() >= 2 }, 5*time.Second, 10*time.Millisecond)
			if tt.wantAdmitted {
				assert.Eventually(t, func() bool { return isClosed(req.NotifyChan) }, 5*time.Second, 10*time.Millisecond)
			} else {
				assert.False(t, isClosed(req.NotifyChan), "request should stay held while a busy pod remains")
			}
		})
	}
}

func TestStoreEngineChangeRechecksHeldSessionBoostRequests(t *testing.T) {
	now := time.Now()

	ms1 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "ms1",
			CreationTimestamp: metav1.NewTime(now),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.VLLM,
		},
	}

	ms2 := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "ms2",
			CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)),
		},
		Spec: aiv1alpha1.ModelServerSpec{
			InferenceEngine: aiv1alpha1.SGLang,
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "busy",
		},
	}

	podName := utils.GetNamespaceName(pod)
	ms1Name := utils.GetNamespaceName(ms1)
	ms2Name := utils.GetNamespaceName(ms2)

	tests := []struct {
		name       string
		update     func(*store) error
		wantEngine string
	}{
		{
			name: "appending an older conflicting ModelServer",
			update: func(s *store) error {
				return s.AppendModelServerToPod(
					pod,
					[]*aiv1alpha1.ModelServer{ms2},
				)
			},
			wantEngine: string(aiv1alpha1.SGLang),
		},
		{
			name: "updating an existing Pod to another ModelServer",
			update: func(s *store) error {
				return s.AddOrUpdatePod(
					pod,
					[]*aiv1alpha1.ModelServer{ms2},
				)
			},
			wantEngine: string(aiv1alpha1.SGLang),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &store{
				fairnessQueueConfig: newSessionBoostStoreConfig(),
				routes: map[string][]*aiv1alpha1.ModelRoute{
					"llama": {
						sessionBoostTestRoute(
							"llama",
							nil,
							sessionBoostTestRule(nil, "ms1", "ms2"),
						),
					},
				},
			}

			ms1Obj := newModelServer(ms1)
			ms1Obj.addPod(podName)

			s.modelServer.Store(ms1Name, ms1Obj)
			s.modelServer.Store(ms2Name, newModelServer(ms2))

			podInfo := &PodInfo{
				Pod:               pod,
				engine:            string(aiv1alpha1.VLLM),
				modelServer:       sets.New(ms1Name),
				models:            sets.New[string]("llama"),
				RequestWaitingNum: 5,
			}
			s.pods.Store(podName, podInfo)

			var checks atomic.Int64
			checker := s.makeBackendWaitingChecker("llama")

			queue := NewRequestPriorityQueueWithConfig(
				nil,
				s.fairnessQueueConfig,
				nil,
				func() bool {
					checks.Add(1)
					return checker()
				},
			)
			queue.podCounter = s.makeBackendPodCounter("llama")
			t.Cleanup(queue.Close)

			s.requestWaitingQueue.Store("llama", queue)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			go queue.Run(ctx, 0)

			req := &Request{
				UserID:      "u",
				ModelName:   "llama",
				RequestTime: time.Now(),
				NotifyChan:  make(chan struct{}),
			}
			require.NoError(t, queue.PushRequest(req))

			// The request must initially remain held while the Pod is busy.
			assert.Eventually(
				t,
				func() bool { return checks.Load() >= 1 },
				5*time.Second,
				10*time.Millisecond,
			)
			assert.False(t, isClosed(req.NotifyChan))

			require.NoError(t, tt.update(s))

			assert.Equal(t, tt.wantEngine, podInfo.GetEngine())
			assert.Eventually(
				t,
				func() bool { return checks.Load() >= 2 },
				5*time.Second,
				10*time.Millisecond,
			)
			assert.Eventually(
				t,
				func() bool { return isClosed(req.NotifyChan) },
				5*time.Second,
				10*time.Millisecond,
			)
		})
	}
}

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// sessionBoostTestRoute returns a ModelRoute in the default namespace with the given rules.
func sessionBoostTestRoute(model string, loras []string, rules ...*aiv1alpha1.Rule) *aiv1alpha1.ModelRoute {
	return &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "route-" + model},
		Spec:       aiv1alpha1.ModelRouteSpec{ModelName: model, LoraAdapters: loras, Rules: rules},
	}
}

// sessionBoostTestRule returns a rule routing to the listed ModelServers. A
// non-nil weights slice sets the weight of each target in order.
func sessionBoostTestRule(weights []uint32, servers ...string) *aiv1alpha1.Rule {
	rule := &aiv1alpha1.Rule{}
	for i, server := range servers {
		target := &aiv1alpha1.TargetModel{ModelServerName: server}
		if weights != nil {
			target.Weight = &weights[i]
		}
		rule.TargetModels = append(rule.TargetModels, target)
	}
	return rule
}

func TestSessionBoostBackendPods(t *testing.T) {
	externalRoute := sessionBoostTestRoute("external", nil, &aiv1alpha1.Rule{
		TargetModels: []*aiv1alpha1.TargetModel{{ExternalModelProviderName: "provider"}},
	})
	// Routes the base model to ms1 and the LoRA adapter to ms2.
	splitRoute := func() *aiv1alpha1.ModelRoute {
		loraRule := sessionBoostTestRule(nil, "ms2")
		loraRule.ModelMatch = &aiv1alpha1.ModelMatch{Body: &aiv1alpha1.BodyMatch{Model: ptr("lora-a")}}
		return sessionBoostTestRoute("alias", []string{"lora-a"}, loraRule, sessionBoostTestRule(nil, "ms1"))
	}

	tests := []struct {
		name         string
		route        *aiv1alpha1.ModelRoute
		queue        string
		busyPods     []string // pods with requests waiting in the engine
		wantPods     []string
		wantCapacity bool
	}{
		{
			name:         "route model name differs from the model served by the pods",
			route:        sessionBoostTestRoute("alias", nil, sessionBoostTestRule(nil, "ms1")),
			queue:        "alias",
			busyPods:     []string{"pod-1"},
			wantPods:     []string{"pod-1", "pod-2"},
			wantCapacity: true,
		},
		{
			name:         "all routed pods are busy",
			route:        sessionBoostTestRoute("alias", nil, sessionBoostTestRule(nil, "ms1")),
			queue:        "alias",
			busyPods:     []string{"pod-1", "pod-2"},
			wantPods:     []string{"pod-1", "pod-2"},
			wantCapacity: false,
		},
		{
			name:         "pods of model servers the route does not target are ignored",
			route:        sessionBoostTestRoute("served", nil, sessionBoostTestRule(nil, "ms1")),
			queue:        "served",
			busyPods:     []string{"pod-1", "pod-2"},
			wantPods:     []string{"pod-1", "pod-2"},
			wantCapacity: false,
		},
		{
			name:         "LoRA adapter counts only routed pods that loaded the adapter",
			route:        sessionBoostTestRoute("base", []string{"lora-a"}, sessionBoostTestRule(nil, "ms2")),
			queue:        "lora-a",
			busyPods:     []string{"pod-3"},
			wantPods:     []string{"pod-3"},
			wantCapacity: false,
		},
		{
			name:         "rule whose body model match names another model is skipped",
			route:        splitRoute(),
			queue:        "alias",
			busyPods:     []string{"pod-1", "pod-2"},
			wantPods:     []string{"pod-1", "pod-2"},
			wantCapacity: false,
		},
		{
			name:         "rule whose body model match names the LoRA adapter is used",
			route:        splitRoute(),
			queue:        "lora-a",
			wantPods:     []string{"pod-3"},
			wantCapacity: true,
		},
		{
			name:         "zero-weight targets are ignored",
			route:        sessionBoostTestRoute("alias", nil, sessionBoostTestRule([]uint32{1, 0}, "ms1", "ms3")),
			queue:        "alias",
			busyPods:     []string{"pod-1", "pod-2"},
			wantPods:     []string{"pod-1", "pod-2"},
			wantCapacity: false,
		},
		{
			name:         "pods shared by targets of several rules are counted once",
			route:        sessionBoostTestRoute("alias", nil, sessionBoostTestRule(nil, "ms1"), sessionBoostTestRule(nil, "ms2", "ms-missing")),
			queue:        "alias",
			wantPods:     []string{"pod-1", "pod-2", "pod-3"},
			wantCapacity: true,
		},
		{
			name:         "external model provider targets have no backend pods",
			route:        externalRoute,
			queue:        "external",
			wantCapacity: true,
		},
		{
			name:         "model without a route has no backend pods",
			route:        sessionBoostTestRoute("alias", nil, sessionBoostTestRule(nil, "ms1")),
			queue:        "unknown",
			wantCapacity: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestRouteStore()
			assert.NoError(t, s.AddOrUpdateModelRoute(tt.route))

			// ms1 = {pod-1, pod-2}, ms2 = {pod-2, pod-3}, ms3 = {pod-4}. Every pod serves
			// model "served" and only pod-3 has loaded the LoRA adapter "lora-a".
			servers := map[string][]string{
				"ms1": {"pod-1", "pod-2"},
				"ms2": {"pod-2", "pod-3"},
				"ms3": {"pod-4"},
			}
			busy := sets.New(tt.busyPods...)
			for ms, pods := range servers {
				names := sets.New[types.NamespacedName]()
				for _, pod := range pods {
					name := types.NamespacedName{Namespace: "default", Name: pod}
					names.Insert(name)
					waiting := 0.0
					if busy.Has(pod) {
						waiting = 3
					}
					models := sets.New("served")
					if pod == "pod-3" {
						models.Insert("lora-a")
					}
					s.pods.Store(name, &PodInfo{
						Pod:               &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: pod}},
						models:            models,
						RequestWaitingNum: waiting,
					})
				}
				s.modelServer.Store(types.NamespacedName{Namespace: "default", Name: ms}, &modelServer{pods: names})
			}

			var gotPods []string
			for _, pod := range s.sessionBoostBackendPods(tt.queue) {
				gotPods = append(gotPods, pod.Pod.Name)
			}
			assert.ElementsMatch(t, tt.wantPods, gotPods)
			assert.Equal(t, len(tt.wantPods), s.makeBackendPodCounter(tt.queue)())
			assert.Equal(t, tt.wantCapacity, s.makeBackendWaitingChecker(tt.queue)())
		})
	}
}

func TestStoreUnregisterClearsBackingArraySlot(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}

	unregister := s.RegisterCallback("Pod", func(EventData) {})
	unregister()

	entries := s.callbacks["Pod"]
	assert.Empty(t, entries)
	for _, e := range entries[:cap(entries)] {
		assert.Nil(t, e.fn, "the vacated slot must not retain the callback")
	}
}

func TestStoreUnregisterTailKeepsRemainingCallbacks(t *testing.T) {
	s := &store{
		modelServer: sync.Map{},
		pods:        sync.Map{},
		callbacks:   make(map[string][]callbackEntry),
	}

	events := make(chan string, 2)
	s.RegisterCallback("Pod", func(EventData) { events <- "first" })
	unregisterSecond := s.RegisterCallback("Pod", func(EventData) { events <- "second" })

	unregisterSecond()
	s.triggerCallbacks("Pod", EventData{EventType: EventAdd})

	select {
	case got := <-events:
		assert.Equal(t, "first", got)
	case <-time.After(time.Second):
		t.Fatal("remaining callback did not fire")
	}
	entries := s.callbacks["Pod"]
	assert.Len(t, entries, 1)
	for _, e := range entries[:cap(entries)][1:] {
		assert.Nil(t, e.fn, "the vacated slot must not retain the callback")
	}
}

// TestSchedulerProfileUpdateEventGatedOnSpecChange verifies a spec-identical
// update (status/label churn, duplicate apply) does not fire the
// "SchedulerProfile" callback: rebuilding a serving plugin chain must follow
// the spec content, not the event count.
func TestSchedulerProfileUpdateEventGatedOnSpecChange(t *testing.T) {
	s := New()
	events := make(chan EventData, 4)
	s.RegisterCallback("SchedulerProfile", func(data EventData) {
		events <- data
	})

	profile := &aiv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p1", ResourceVersion: "1"},
		Spec: aiv1alpha1.SchedulerProfileSpec{
			Plugins: aiv1alpha1.Plugins{
				Score: []aiv1alpha1.PluginWithWeight{{Name: "random", Weight: 1}},
			},
		},
	}
	s.AddOrUpdateSchedulerProfile(profile)
	select {
	case data := <-events:
		assert.Equal(t, EventAdd, data.EventType)
	case <-time.After(time.Second):
		t.Fatal("the first add must fire the callback")
	}

	// Identical spec, different metadata: no event.
	bumped := profile.DeepCopy()
	bumped.ResourceVersion = "2"
	bumped.Labels = map[string]string{"team": "llm"}
	s.AddOrUpdateSchedulerProfile(bumped)
	select {
	case data := <-events:
		t.Fatalf("a spec-identical update must not fire the callback, got %v", data.EventType)
	case <-time.After(100 * time.Millisecond):
	}

	// Real spec change: event fires.
	changed := profile.DeepCopy()
	changed.ResourceVersion = "3"
	changed.Spec.Plugins.Score[0].Weight = 2
	s.AddOrUpdateSchedulerProfile(changed)
	select {
	case data := <-events:
		assert.Equal(t, EventUpdate, data.EventType)
	case <-time.After(time.Second):
		t.Fatal("a spec change must fire the update callback")
	}

	// Delete: event fires with the last-known object.
	s.DeleteSchedulerProfile(types.NamespacedName{Namespace: "default", Name: "p1"})
	select {
	case data := <-events:
		assert.Equal(t, EventDelete, data.EventType)
	case <-time.After(time.Second):
		t.Fatal("the delete must fire the callback")
	}
}

func newModelServerWithProfileRef(namespace, name, profile string) *aiv1alpha1.ModelServer {
	ms := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}
	if profile != "" {
		ms.Spec.TrafficPolicy = &aiv1alpha1.TrafficPolicy{
			LoadBalancer: &aiv1alpha1.LoadBalancer{SchedulerProfile: &profile},
		}
	}
	return ms
}

// TestSchedulerProfileReferenceIndex verifies the reverse Profile-to-MS
// index tracks the reference relation through add, switch and delete.
func TestSchedulerProfileReferenceIndex(t *testing.T) {
	s := New().(*store)
	p1 := types.NamespacedName{Namespace: "default", Name: "p1"}
	p2 := types.NamespacedName{Namespace: "default", Name: "p2"}
	count := func(key types.NamespacedName) int {
		return s.GetModelServerCountForSchedulerProfile(key)
	}

	// A ModelServer referencing an absent profile still registers: the
	// entry must exist so a later profile add can find its referrers.
	s.AddOrUpdateModelServer(newModelServerWithProfileRef("default", "ms1", "p1"), nil)
	assert.Equal(t, 1, count(p1))
	assert.Nil(t, s.GetSchedulerProfile(p1), "the profile itself is absent")

	// A second ModelServer on the same profile accumulates.
	s.AddOrUpdateModelServer(newModelServerWithProfileRef("default", "ms2", "p1"), nil)
	assert.Equal(t, 2, count(p1))

	// Switching ms1 to p2 moves the reference between the two keys.
	s.AddOrUpdateModelServer(newModelServerWithProfileRef("default", "ms1", "p2"), nil)
	assert.Equal(t, 1, count(p1))
	assert.Equal(t, 1, count(p2))

	// Deleting ms2 releases its reference.
	s.DeleteModelServer(types.NamespacedName{Namespace: "default", Name: "ms2"})
	assert.Equal(t, 0, count(p1))
	assert.Equal(t, 1, count(p2))

	// A ModelServer without a reference touches no index entry.
	s.AddOrUpdateModelServer(newModelServerWithProfileRef("default", "ms3", ""), nil)
	assert.Equal(t, 1, count(p2))
	assert.Equal(t, 0, count(types.NamespacedName{Namespace: "default", Name: "p3"}))
}

// TestSchedulerProfileReferenceIndexDanglingRetention verifies a reference
// outlives its profile: deleting a SchedulerProfile keeps the referrers so
// a same-name recreate can build for them, and the entry is only dropped
// when the last referrer goes away.
func TestSchedulerProfileReferenceIndexDanglingRetention(t *testing.T) {
	s := New().(*store)
	key := types.NamespacedName{Namespace: "default", Name: "p1"}
	msName := types.NamespacedName{Namespace: "default", Name: "ms1"}
	profile := &aiv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p1"},
	}

	// The reference can even register while the profile is absent, so a
	// later profile add finds its referrers.
	s.AddOrUpdateModelServer(newModelServerWithProfileRef("default", "ms1", "p1"), nil)
	assert.Equal(t, 1, s.GetModelServerCountForSchedulerProfile(key))
	assert.Nil(t, s.GetSchedulerProfile(key))

	// The profile lands: the existing entry gains the object.
	s.AddOrUpdateSchedulerProfile(profile)
	assert.NotNil(t, s.GetSchedulerProfile(key))
	assert.Equal(t, 1, s.GetModelServerCountForSchedulerProfile(key))

	// Deleting a profile that EXISTS and is referenced: the referrer must
	// survive the delete, so a same-name recreate can build for it.
	s.DeleteSchedulerProfile(key)
	assert.Nil(t, s.GetSchedulerProfile(key))
	assert.Equal(t, 1, s.GetModelServerCountForSchedulerProfile(key),
		"the dangling reference must be retained for a later recreate")

	// Recreate with the same name: the referrer is already registered.
	s.AddOrUpdateSchedulerProfile(profile)
	assert.NotNil(t, s.GetSchedulerProfile(key))
	assert.Equal(t, 1, s.GetModelServerCountForSchedulerProfile(key))

	// The last referrer going away keeps the entry: the profile itself
	// exists and must stay queryable.
	s.DeleteModelServer(msName)
	assert.Equal(t, 0, s.GetModelServerCountForSchedulerProfile(key))
	s.schedulerProfilesMu.RLock()
	_, entryExists := s.schedulerProfiles[key]
	s.schedulerProfilesMu.RUnlock()
	assert.True(t, entryExists, "an existing profile must stay queryable without referrers")

	// An absent profile whose last referrer leaves is dropped entirely.
	s.DeleteSchedulerProfile(key)
	s.schedulerProfilesMu.RLock()
	_, entryExists = s.schedulerProfiles[key]
	s.schedulerProfilesMu.RUnlock()
	assert.False(t, entryExists, "an absent profile with no referrers must be dropped")

	// A standalone unreferenced profile stays queryable.
	s.AddOrUpdateSchedulerProfile(&aiv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "solo"},
	})
	s.schedulerProfilesMu.RLock()
	_, soloExists := s.schedulerProfiles[types.NamespacedName{Namespace: "default", Name: "solo"}]
	s.schedulerProfilesMu.RUnlock()
	assert.True(t, soloExists, "an unreferenced profile must stay queryable")
}

// TestSchedulerProfileReferenceEventsFireOnChangeOnly verifies the
// SchedulerProfileReference callback fires exactly when a ModelServer's
// reference changes — not on unrelated updates of the same ModelServer.
func TestSchedulerProfileReferenceEventsFireOnChangeOnly(t *testing.T) {
	s := New().(*store)
	events := make(chan types.NamespacedName, 8)
	s.RegisterCallback("SchedulerProfileReference", func(data EventData) {
		events <- data.SchedulerProfileKey
	})
	drain := func() int {
		n := 0
		for {
			select {
			case <-events:
				n++
			case <-time.After(50 * time.Millisecond):
				return n
			}
		}
	}

	msName := types.NamespacedName{Namespace: "default", Name: "ms1"}
	s.AddOrUpdateModelServer(newModelServerWithProfileRef("default", "ms1", "p1"), nil)
	assert.Equal(t, 1, drain(), "the first reference must fire one event")

	// Same reference, unrelated spec churn: no event.
	updated := newModelServerWithProfileRef("default", "ms1", "p1")
	updated.Labels = map[string]string{"team": "llm"}
	s.AddOrUpdateModelServer(updated, nil)
	assert.Equal(t, 0, drain(), "an unchanged reference must not fire")

	// Switching fires once for the lost profile and once for the new one.
	s.AddOrUpdateModelServer(newModelServerWithProfileRef("default", "ms1", "p2"), nil)
	assert.Equal(t, 2, drain(), "a switch must notify both affected profiles")

	// Deleting the ModelServer fires for the profile it referenced.
	s.DeleteModelServer(msName)
	assert.Equal(t, 1, drain(), "the delete must notify the lost reference")
}
