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

package autoscaler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/autoscaler/algorithm"
	"github.com/volcano-sh/kthena/pkg/autoscaler/histogram"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	corelister "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/volcano-sh/kthena/pkg/autoscaler/util"
)

// promStub starts an httptest.Server that mimics the Prometheus instant-query
// endpoint. It always responds to /api/v1/query with the provided payload after
// an optional delay, regardless of query string.
func promStub(t *testing.T, payload string, delay time.Duration, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api/v1/query") {
			http.NotFound(w, r)
			return
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestCollector() *MetricCollector {
	return &MetricCollector{
		Target: &workload.Target{
			TargetRef: corev1.ObjectReference{Name: "ut-target"},
		},
	}
}

func ptr[T any](value T) *T {
	return &value
}

func TestFetchPrometheusMetric(t *testing.T) {
	type want struct {
		err          bool
		errSubstring string
		value        float64
		// maxDuration bounds the total call duration; zero means unchecked.
		maxDuration time.Duration
	}

	cases := []struct {
		name string
		// serverURL overrides the stub URL; used to exercise unreachable hosts
		// without standing up a server.
		serverURL string
		payload   string
		status    int
		delay     time.Duration
		query     string
		want      want
	}{
		{
			name:    "scalar result",
			payload: `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"42.5"]}}`,
			query:   "up",
			want:    want{value: 42.5},
		},
		{
			name: "single sample vector",
			payload: `{
                "status":"success",
                "data":{
                    "resultType":"vector",
                    "result":[{"metric":{"job":"prom"},"value":[1700000000,"7"]}]
                }
            }`,
			query: `up{job="prom"}`,
			want:  want{value: 7.0},
		},
		{
			name:    "empty vector is rejected",
			payload: `{"status":"success","data":{"resultType":"vector","result":[]}}`,
			query:   "missing_metric",
			want:    want{err: true, errSubstring: "single sample vector"},
		},
		{
			name: "multi sample vector is rejected",
			payload: `{
                "status":"success",
                "data":{
                    "resultType":"vector",
                    "result":[
                        {"metric":{"i":"a"},"value":[1700000000,"1"]},
                        {"metric":{"i":"b"},"value":[1700000000,"2"]}
                    ]
                }
            }`,
			query: "noisy",
			want:  want{err: true, errSubstring: "single sample vector"},
		},
		{
			name: "unsupported matrix result",
			payload: `{
                "status":"success",
                "data":{
                    "resultType":"matrix",
                    "result":[{"metric":{},"values":[[1700000000,"1"]]}]
                }
            }`,
			query: "range_query",
			want:  want{err: true, errSubstring: "unsupported prometheus query result type"},
		},
		{
			name:    "server returns http error",
			payload: `{"status":"error","errorType":"bad_data","error":"parse error"}`,
			status:  http.StatusBadRequest,
			query:   "!!!",
			want:    want{err: true},
		},
		{
			name:    "hanging server is bounded by ctx timeout",
			payload: `{"status":"success","data":{"resultType":"scalar","result":[0,"0"]}}`,
			delay:   (util.AutoscaleCtxTimeoutSeconds + 2) * time.Second,
			query:   "slow",
			want: want{
				err:         true,
				maxDuration: time.Duration(util.AutoscaleCtxTimeoutSeconds+2) * time.Second,
			},
		},
		{
			name:      "invalid server url",
			serverURL: "http://127.0.0.1:1",
			query:     "up",
			want:      want{err: true},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			serverURL := tc.serverURL
			if serverURL == "" {
				srv := promStub(t, tc.payload, tc.delay, tc.status)
				serverURL = srv.URL
			}

			collector := newTestCollector()
			start := time.Now()
			got, err := collector.fetchPrometheusMetric(context.Background(), &workload.PrometheusMetricSource{
				ServerURL: serverURL,
				Query:     tc.query,
			})
			elapsed := time.Since(start)

			if tc.want.err {
				require.Error(t, err)
				if tc.want.errSubstring != "" {
					assert.Contains(t, err.Error(), tc.want.errSubstring)
				}
			} else {
				require.NoError(t, err)
				assert.InDelta(t, tc.want.value, got, 1e-9)
			}

			if tc.want.maxDuration > 0 {
				assert.Less(t, elapsed, tc.want.maxDuration, "fetch should be bounded by ctx timeout")
			}
		})
	}
}

func TestExtractMetricFromFamilyAggregatesLabeledCounterAndGaugeSamples(t *testing.T) {
	cases := []struct {
		name        string
		metricName  string
		metricsText string
		want        float64
	}{
		{
			name:       "counter",
			metricName: "requests_total",
			metricsText: `# HELP requests_total Total requests.
# TYPE requests_total counter
requests_total{model="llama",status="success"} 2
requests_total{model="llama",status="error"} 3
`,
			want: 5,
		},
		{
			name:       "gauge",
			metricName: "queue_depth",
			metricsText: `# HELP queue_depth Current queue depth.
# TYPE queue_depth gauge
queue_depth{model="llama",role="prefill"} 4
queue_depth{model="llama",role="decode"} 6
`,
			want: 10,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			families, err := parsePrometheusFamilies(tc.metricsText, map[string][]string{
				tc.metricName: {tc.metricName},
			})
			require.NoError(t, err)

			mf, ok := families[tc.metricName]
			require.True(t, ok)

			got, snapshot, found, err := extractMetricFromFamily(mf, nil)
			require.NoError(t, err)
			require.True(t, found)
			require.Nil(t, snapshot)
			assert.InDelta(t, tc.want, got, 1e-9)
		})
	}
}

func TestExtractMetricFromFamilySkipsNilCounterAndGaugeSamples(t *testing.T) {
	cases := []struct {
		name   string
		family *io_prometheus_client.MetricFamily
		want   float64
	}{
		{
			name: "counter",
			family: &io_prometheus_client.MetricFamily{
				Name: ptr("requests_total"),
				Type: ptr(io_prometheus_client.MetricType_COUNTER),
				Metric: []*io_prometheus_client.Metric{
					nil,
					{},
					{Counter: &io_prometheus_client.Counter{Value: ptr(2.5)}},
				},
			},
			want: 2.5,
		},
		{
			name: "gauge",
			family: &io_prometheus_client.MetricFamily{
				Name: ptr("queue_depth"),
				Type: ptr(io_prometheus_client.MetricType_GAUGE),
				Metric: []*io_prometheus_client.Metric{
					nil,
					{},
					{Gauge: &io_prometheus_client.Gauge{Value: ptr(4.5)}},
				},
			},
			want: 4.5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, snapshot, found, err := extractMetricFromFamily(tc.family, nil)
			require.NoError(t, err)
			require.True(t, found)
			require.Nil(t, snapshot)
			assert.InDelta(t, tc.want, got, 1e-9)
		})
	}
}

func TestExtractMetricFromFamilyProcessesHistogramSample(t *testing.T) {
	const metricName = "request_duration_seconds"

	families, err := parsePrometheusFamilies(`# HELP request_duration_seconds Request duration.
# TYPE request_duration_seconds histogram
request_duration_seconds_bucket{le="1"} 1
request_duration_seconds_bucket{le="+Inf"} 1
request_duration_seconds_sum 1
request_duration_seconds_count 1
`, map[string][]string{
		metricName: {metricName},
	})
	require.NoError(t, err)

	mf, ok := families[metricName]
	require.True(t, ok)

	got, snapshot, found, err := extractMetricFromFamily(mf, nil)
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, snapshot)

	// All observations are in the le="1" bucket, so the SLO percentile
	// extracted from the histogram diff resolves to that upper bound.
	assert.InDelta(t, 1.0, got, 1e-9)
}

func TestExtractMetricFromFamilyDropsHistogramBaselineOnlyAfterReset(t *testing.T) {
	const metricName = "time_to_first_token_seconds"
	// family builds a histogram from the cumulative counts of the le="0.5",
	// le="1" and le="2" buckets. Every request is at most 2s, so the +Inf
	// bucket and the count equal the le="2" bucket. The sum is 0 in every
	// histogram, so the sum check in ResetSince never decides these cases.
	family := func(cumulative [3]int) *io_prometheus_client.MetricFamily {
		text := fmt.Sprintf(`# TYPE time_to_first_token_seconds histogram
time_to_first_token_seconds_bucket{le="0.5"} %d
time_to_first_token_seconds_bucket{le="1"} %d
time_to_first_token_seconds_bucket{le="2"} %d
time_to_first_token_seconds_bucket{le="+Inf"} %d
time_to_first_token_seconds_sum 0
time_to_first_token_seconds_count %d
`, cumulative[0], cumulative[1], cumulative[2], cumulative[2], cumulative[2])
		families, err := parsePrometheusFamilies(text, map[string][]string{metricName: {metricName}})
		require.NoError(t, err)
		return families[metricName]
	}

	// Each case lists scrapes in time order: the baseline (before), optional
	// scrapes in the middle (between) and the current scrape (after). Without a
	// reset, the p95 covers the requests made since the baseline. If the engine
	// restarted anywhere in the list, its histogram started again from zero, so
	// the p95 covers the current scrape alone (an empty baseline).
	tests := []struct {
		name    string
		before  [3]int
		between [][3]int
		after   [3]int
		want    float64
	}{
		{
			// 5 new requests (3, 4, 5 cumulative), so the p95 is in the le="2"
			// bucket. Against an empty baseline it would be 1.6.
			name:   "no reset keeps the baseline",
			before: [3]int{57, 76, 85},
			after:  [3]int{60, 80, 90},
			want:   2,
		},
		{
			// 5 requests since the reset, fewer than the 85 in the baseline.
			name:   "count below the baseline",
			before: [3]int{57, 76, 85},
			after:  [3]int{3, 4, 5},
			want:   2,
		},
		{
			// 100 slow requests since the reset: the count is above the baseline,
			// but the le="0.5" and le="1" buckets dropped.
			name:   "bucket below the baseline",
			before: [3]int{57, 76, 85},
			after:  [3]int{0, 0, 100},
			want:   1.95,
		},
		{
			// 120 requests since the reset: no bucket dropped, but the difference
			// [50, 90, 35] decreases and is bigger than the count difference 35,
			// which no set of new requests can produce.
			name:   "difference not a valid histogram",
			before: [3]int{10, 20, 85},
			after:  [3]int{60, 110, 120},
			want:   1.4,
		},
		{
			// The engine restarted after the baseline, so the middle scrape shows
			// the counts dropped to [3, 4, 5]. By the current scrape they grew
			// back above the baseline. Comparing only the current scrape with the
			// baseline finds no reset; the baseline -> middle pair does.
			name:    "reset between two snapshots, counts grew back",
			before:  [3]int{57, 76, 85},
			between: [][3]int{{3, 4, 5}},
			after:   [3]int{60, 80, 90},
			want:    1.6,
		},
		{
			// No pair shows a reset, so the baseline is kept and the p95 covers
			// all 5 requests since it, as in the first case. Measuring from the
			// middle scrape instead would cover only the last 4 requests and
			// give 1.
			name:    "no reset between snapshots keeps the baseline",
			before:  [3]int{57, 76, 85},
			between: [][3]int{{57, 76, 86}},
			after:   [3]int{60, 80, 90},
			want:    2,
		},
	}
	snapshotOf := func(cumulative [3]int) *histogram.Snapshot {
		_, snapshot, _, err := extractMetricFromFamily(family(cumulative), nil)
		require.NoError(t, err)
		return snapshot
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			past := []*histogram.Snapshot{snapshotOf(tc.before)}
			for _, cumulative := range tc.between {
				past = append(past, snapshotOf(cumulative))
			}

			got, _, found, err := extractMetricFromFamily(family(tc.after), past)
			require.NoError(t, err)
			require.True(t, found)
			assert.InDelta(t, tc.want, got, 1e-9)
		})
	}
}

func TestPastHistogramChainsForPod(t *testing.T) {
	started := metav1.NewTime(time.Unix(1000, 0))
	earlierPod := metav1.NewTime(time.Unix(500, 0))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-a"},
		Status:     corev1.PodStatus{StartTime: &started},
	}
	// t0, t30 and t45 stand for the pod's histograms 0 s, 30 s and 45 s into the window.
	t0, t30, t45 := histogram.NewDefaultSnapshot(), histogram.NewDefaultSnapshot(), histogram.NewDefaultSnapshot()
	// entry builds one stored snapshot that contains pod-a.
	entry := func(startedAt *metav1.Time, snapshots map[string]*histogram.Snapshot) map[string]HistogramInfo {
		return map[string]HistogramInfo{"pod-a": {PodStartTime: startedAt, HistogramMap: snapshots}}
	}
	// missing is a stored snapshot without pod-a, for example after a failed scrape.
	missing := map[string]HistogramInfo{}

	tests := []struct {
		name           string
		pastHistograms []map[string]HistogramInfo
		want           map[string][]*histogram.Snapshot
	}{
		{
			name:           "no history",
			pastHistograms: nil,
			want:           map[string][]*histogram.Snapshot{},
		},
		{
			name: "baseline and newer snapshots, oldest first",
			pastHistograms: []map[string]HistogramInfo{
				entry(&started, map[string]*histogram.Snapshot{"ttft": t0}),
				entry(&started, map[string]*histogram.Snapshot{"ttft": t30}),
				entry(&started, map[string]*histogram.Snapshot{"ttft": t45}),
			},
			want: map[string][]*histogram.Snapshot{"ttft": {t0, t30, t45}},
		},
		{
			name: "newer snapshot missing the pod is skipped",
			pastHistograms: []map[string]HistogramInfo{
				entry(&started, map[string]*histogram.Snapshot{"ttft": t0}),
				missing,
				entry(&started, map[string]*histogram.Snapshot{"ttft": t45}),
			},
			want: map[string][]*histogram.Snapshot{"ttft": {t0, t45}},
		},
		{
			name: "newer snapshot missing the metric is skipped",
			pastHistograms: []map[string]HistogramInfo{
				entry(&started, map[string]*histogram.Snapshot{"ttft": t0}),
				entry(&started, map[string]*histogram.Snapshot{}),
				entry(&started, map[string]*histogram.Snapshot{"ttft": t45}),
			},
			want: map[string][]*histogram.Snapshot{"ttft": {t0, t45}},
		},
		{
			name: "pod missing from the baseline starts at the next snapshot",
			pastHistograms: []map[string]HistogramInfo{
				missing,
				entry(&started, map[string]*histogram.Snapshot{"ttft": t30}),
				entry(&started, map[string]*histogram.Snapshot{"ttft": t45}),
			},
			want: map[string][]*histogram.Snapshot{"ttft": {t30, t45}},
		},
		{
			name: "metric missing from the baseline starts at the next snapshot",
			pastHistograms: []map[string]HistogramInfo{
				entry(&started, map[string]*histogram.Snapshot{}),
				entry(&started, map[string]*histogram.Snapshot{"ttft": t30}),
			},
			want: map[string][]*histogram.Snapshot{"ttft": {t30}},
		},
		{
			name: "pod missing from every snapshot has no chain",
			pastHistograms: []map[string]HistogramInfo{
				missing,
				missing,
			},
			want: map[string][]*histogram.Snapshot{},
		},
		{
			name: "snapshots of an earlier pod with the same name are skipped",
			pastHistograms: []map[string]HistogramInfo{
				entry(&earlierPod, map[string]*histogram.Snapshot{"ttft": t0}),
				entry(&started, map[string]*histogram.Snapshot{"ttft": t30}),
				entry(&started, map[string]*histogram.Snapshot{"ttft": t45}),
			},
			want: map[string][]*histogram.Snapshot{"ttft": {t30, t45}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pastHistogramChainsForPod(pod, tt.pastHistograms)
			require.Len(t, got, len(tt.want))
			for metric, wantChain := range tt.want {
				require.Len(t, got[metric], len(wantChain))
				for i := range wantChain {
					assert.Same(t, wantChain[i], got[metric][i], "%s[%d]", metric, i)
				}
			}
		})
	}
}

func TestParsePrometheusFamiliesReturnsErrorOnMalformedPayload(t *testing.T) {
	_, err := parsePrometheusFamilies(`# HELP requests_total Total requests.
# TYPE requests_total counter
requests_total 2
not a valid prometheus metric line
`, map[string][]string{
		"requests_total": {"requests_total"},
	})

	require.Error(t, err)
}

func TestBuildPodMetricURL(t *testing.T) {
	tests := []struct {
		name      string
		podIP     string
		podSource *workload.PodMetricSource
		want      string
	}{
		{
			name:      "IPv4 with defaults",
			podIP:     "10.1.2.3",
			podSource: &workload.PodMetricSource{},
			want:      "http://10.1.2.3:8100/metrics",
		},
		{
			name:  "IPv6 with custom port and path",
			podIP: "fd00::1",
			podSource: &workload.PodMetricSource{
				Port: 8000,
				Uri:  "/custom-metrics",
			},
			want: "http://[fd00::1]:8000/custom-metrics",
		},
	}

	collector := &MetricCollector{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{PodIP: tt.podIP}}
			assert.Equal(t, tt.want, collector.buildPodMetricURL(pod, tt.podSource))
		})
	}
}

func TestUpdateMetricsKeepsReadyPodMetricsWhenAnotherPodIsUnready(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "# TYPE queue_depth gauge\nqueue_depth 40\n# TYPE queue_depth_alt gauge\nqueue_depth_alt 40\n")
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(serverURL.Port())
	require.NoError(t, err)

	labels := map[string]string{
		workload.ModelServingNameLabelKey: "model",
		workload.EntryLabelKey:            "true",
	}
	readyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: "default", Labels: labels},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIP:      "127.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	unreadyPod := readyPod.DeepCopy()
	unreadyPod.Name = "unready"
	unreadyPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(readyPod))
	require.NoError(t, indexer.Add(unreadyPod))
	podLister := corelister.NewPodLister(indexer)

	policy := &workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}}
	collector := NewMetricCollector(
		&workload.Target{TargetRef: corev1.ObjectReference{Namespace: "default", Name: "model"}},
		policy,
		algorithm.Metrics{"queue_depth": 10, "queue_depth_alt": 10},
	)

	unreadyCount, readyMetrics, _, err := collector.UpdateMetrics(context.Background(), podLister, map[string]workload.MetricSource{
		"queue_depth": {Pod: &workload.PodMetricSource{Name: "queue_depth", Port: int32(port)}},
		// This creates a second metric group selecting the same pods.
		"queue_depth_alt": {Pod: &workload.PodMetricSource{Name: "queue_depth_alt", Uri: "/metrics-alt", Port: int32(port)}},
	})
	require.NoError(t, err)
	// Both groups select the same pods, so each metric sees the unready pod.
	require.Equal(t, map[string]int32{"queue_depth": 1, "queue_depth_alt": 1}, unreadyCount)
	// Expected behavior: scrape the ready pod even though another matching pod is unready.
	require.Len(t, readyMetrics["queue_depth"], 1)
	require.Len(t, readyMetrics["queue_depth_alt"], 1)
	require.Equal(t, float64(40), readyMetrics["queue_depth"][0]["queue_depth"])
	require.Equal(t, float64(40), readyMetrics["queue_depth_alt"][0]["queue_depth_alt"])
}

func TestUpdateMetricsReturnsOneEntryPerReadyPod(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "# TYPE queue_depth gauge\nqueue_depth 40\n")
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(serverURL.Port())
	require.NoError(t, err)

	tests := []struct {
		name                  string
		podBContainerStatuses []corev1.ContainerStatus
	}{
		{name: "all pods ready"},
		{
			// A restarted pod must not cause the whole group to be returned empty:
			// both ready pods, including the restarted one, keep their entry.
			name:                  "a ready pod restarted",
			podBContainerStatuses: []corev1.ContainerStatus{{Name: "vllm", RestartCount: 1}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			labels := map[string]string{
				workload.ModelServingNameLabelKey: "model",
				workload.EntryLabelKey:            "true",
			}
			podA := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default", Labels: labels},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					PodIP:      "127.0.0.1",
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			podB := podA.DeepCopy()
			podB.Name = "pod-b"
			podB.Status.ContainerStatuses = tc.podBContainerStatuses

			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, indexer.Add(podA))
			require.NoError(t, indexer.Add(podB))
			podLister := corelister.NewPodLister(indexer)

			policy := &workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}}
			collector := NewMetricCollector(
				&workload.Target{TargetRef: corev1.ObjectReference{Namespace: "default", Name: "model"}},
				policy,
				algorithm.Metrics{"queue_depth": 10},
			)

			unreadyCount, readyMetrics, _, err := collector.UpdateMetrics(context.Background(), podLister, map[string]workload.MetricSource{
				"queue_depth": {Pod: &workload.PodMetricSource{Name: "queue_depth", Port: int32(port)}},
			})
			require.NoError(t, err)
			require.Equal(t, map[string]int32{"queue_depth": 0}, unreadyCount)
			// The recommendation algorithm averages over entries, so each ready pod must
			// keep its own value instead of being summed into a single entry.
			require.Equal(t, map[string][]algorithm.Metrics{"queue_depth": {{"queue_depth": 40}, {"queue_depth": 40}}}, readyMetrics)
		})
	}
}

func TestGroupPodsByReadiness(t *testing.T) {
	ready := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	deleting := metav1.Now()
	pods := []*corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: "default"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready}},
		{ObjectMeta: metav1.ObjectMeta{Name: "restarted", Namespace: "default"},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready,
				ContainerStatuses: []corev1.ContainerStatus{{Name: "vllm", RestartCount: 2}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "default"},
			Status: corev1.PodStatus{Phase: corev1.PodPending}},
		{ObjectMeta: metav1.ObjectMeta{Name: "failed", Namespace: "default"},
			Status: corev1.PodStatus{Phase: corev1.PodFailed}},
		{ObjectMeta: metav1.ObjectMeta{Name: "terminating", Namespace: "default", DeletionTimestamp: &deleting},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready}},
	}

	toScrape, unready := groupPodsByReadiness(pods)

	names := make([]string, 0, len(toScrape))
	for _, pod := range toScrape {
		names = append(names, pod.Name)
	}
	// A restarted pod that is ready again is scraped. Failed and terminating pods
	// are counted nowhere, not even as unready.
	assert.Equal(t, []string{"ready", "restarted"}, names)
	assert.Equal(t, sets.New("default/pending"), unready)
}

func TestUpdateMetricsKeepsReadyPodWithFailedScrapeAsMissing(t *testing.T) {
	// The first scrape succeeds and every later one returns HTTP 500, so exactly
	// one of the two ready pods fails regardless of scrape order.
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "# TYPE queue_depth gauge\nqueue_depth 40\n")
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(serverURL.Port())
	require.NoError(t, err)

	labels := map[string]string{
		workload.ModelServingNameLabelKey: "model",
		workload.EntryLabelKey:            "true",
	}
	podA := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default", Labels: labels},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIP:      "127.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	podB := podA.DeepCopy()
	podB.Name = "pod-b"

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(podA))
	require.NoError(t, indexer.Add(podB))
	podLister := corelister.NewPodLister(indexer)

	policy := &workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}}
	collector := NewMetricCollector(
		&workload.Target{TargetRef: corev1.ObjectReference{Namespace: "default", Name: "model"}},
		policy,
		algorithm.Metrics{"queue_depth": 10},
	)

	unreadyCount, readyMetrics, _, err := collector.UpdateMetrics(context.Background(), podLister, map[string]workload.MetricSource{
		"queue_depth": {Pod: &workload.PodMetricSource{Name: "queue_depth", Port: int32(port)}},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]int32{"queue_depth": 0}, unreadyCount)
	// The failed pod stays as an empty entry (missing), not dropped and not zero,
	// so the recommendation algorithm can apply its missing-pod handling.
	require.ElementsMatch(t, []algorithm.Metrics{{"queue_depth": 40}, {}}, readyMetrics["queue_depth"])
}

func TestUpdateMetricsTreatsNonFinitePodValuesAsMissing(t *testing.T) {
	for _, invalid := range []string{"NaN", "+Inf", "-Inf"} {
		t.Run(invalid, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) > 1 {
					_, _ = io.WriteString(w, "# TYPE queue_depth gauge\nqueue_depth "+invalid+"\n")
					return
				}
				_, _ = io.WriteString(w, "# TYPE queue_depth gauge\nqueue_depth 40\n")
			}))
			t.Cleanup(server.Close)

			serverURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(serverURL.Port())
			require.NoError(t, err)

			labels := map[string]string{
				workload.ModelServingNameLabelKey: "model",
				workload.EntryLabelKey:            "true",
			}
			podA := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default", Labels: labels},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					PodIP:      "127.0.0.1",
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			podB := podA.DeepCopy()
			podB.Name = "pod-b"

			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, indexer.Add(podA))
			require.NoError(t, indexer.Add(podB))
			podLister := corelister.NewPodLister(indexer)

			policy := &workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}}
			collector := NewMetricCollector(
				&workload.Target{TargetRef: corev1.ObjectReference{Namespace: "default", Name: "model"}},
				policy,
				algorithm.Metrics{"queue_depth": 10},
			)

			unreadyCount, readyMetrics, externalMetrics, err := collector.UpdateMetrics(context.Background(), podLister, map[string]workload.MetricSource{
				"queue_depth": {Pod: &workload.PodMetricSource{Name: "queue_depth", Port: int32(port)}},
			})
			require.NoError(t, err)
			require.Equal(t, map[string]int32{"queue_depth": 0}, unreadyCount)
			alg := algorithm.RecommendedInstancesAlgorithm{
				MinInstances:                  1,
				MaxInstances:                  10,
				CurrentInstancesCount:         2,
				Tolerance:                     0.1,
				MetricTargets:                 algorithm.Metrics{"queue_depth": 10},
				UnreadyInstancesCountByMetric: unreadyCount,
				ReadyInstancesMetrics:         readyMetrics,
				ExternalMetrics:               externalMetrics,
			}
			recommended, skip := alg.GetRecommendedInstances()
			require.False(t, skip)
			assert.Equal(t, int32(4), recommended)
			assert.ElementsMatch(t, []algorithm.Metrics{{"queue_depth": 40}, {}}, readyMetrics["queue_depth"])
		})
	}
}

func TestUpdateMetricsWithDisjointSelectors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "# TYPE waiting gauge\nwaiting 0\n# TYPE kv gauge\nkv 0\n")
	}))
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(serverURL.Port())
	require.NoError(t, err)

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, pod := range []struct{ name, role string }{
		{"prefill-0", "prefill"}, {"prefill-1", "prefill"},
		{"decode-0", "decode"}, {"decode-1", "decode"},
	} {
		require.NoError(t, indexer.Add(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: pod.name, Namespace: "default", Labels: map[string]string{
				workload.ModelServingNameLabelKey: "model",
				workload.EntryLabelKey:            "true",
				"role":                            pod.role,
			}},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				PodIP:      "127.0.0.1",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		}))
	}
	podLister := corelister.NewPodLister(indexer)

	targets := algorithm.Metrics{"waiting": 10, "kv": 0.8}
	policy := &workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}}
	collector := NewMetricCollector(
		&workload.Target{TargetRef: corev1.ObjectReference{Namespace: "default", Name: "model"}},
		policy,
		targets,
	)

	sources := map[string]workload.MetricSource{
		"waiting": {Pod: &workload.PodMetricSource{Name: "waiting", Port: int32(port),
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "prefill"}}}},
		"kv": {Pod: &workload.PodMetricSource{Name: "kv", Port: int32(port),
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "decode"}}}},
	}
	unreadyCount, readyMetrics, externalMetrics, err := collector.UpdateMetrics(context.Background(), podLister, sources)
	require.NoError(t, err)
	require.Equal(t, map[string][]algorithm.Metrics{
		"waiting": {{"waiting": 0}, {"waiting": 0}},
		"kv":      {{"kv": 0}, {"kv": 0}},
	}, readyMetrics)
	require.Equal(t, map[string]int32{"waiting": 0, "kv": 0}, unreadyCount)

	// Neither metric counts the other metric's pods as missing, so zero load reaches the minimum.
	alg := algorithm.RecommendedInstancesAlgorithm{
		MinInstances:                  1,
		MaxInstances:                  10,
		CurrentInstancesCount:         4,
		Tolerance:                     0.1,
		MetricTargets:                 targets,
		UnreadyInstancesCountByMetric: unreadyCount,
		ReadyInstancesMetrics:         readyMetrics,
		ExternalMetrics:               externalMetrics,
	}
	recommended, skip := alg.GetRecommendedInstances()
	require.False(t, skip)
	require.Equal(t, int32(1), recommended)

	// Lose the entire decode metric while prefill continues reporting zero load.
	sources["kv"].Pod.Uri = "/unavailable"
	alg.UnreadyInstancesCountByMetric, alg.ReadyInstancesMetrics, alg.ExternalMetrics, err =
		collector.UpdateMetrics(context.Background(), podLister, sources)
	require.NoError(t, err)
	require.Equal(t, []algorithm.Metrics{{"waiting": 0}, {"waiting": 0}}, alg.ReadyInstancesMetrics["waiting"])
	recommended, skip = alg.GetRecommendedInstances()
	require.False(t, skip)
	require.Equal(t, int32(4), recommended)
}
