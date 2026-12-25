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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// The recommendation algorithm averages over entries, so each ready pod must
	// keep its own value instead of being summed into a single entry.
	require.Equal(t, map[string][]algorithm.Metrics{"queue_depth": {{"queue_depth": 40}, {"queue_depth": 40}}}, readyMetrics)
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

// TestUpdateMetricsHungSourcesOnlyLoseTheirOwnValues checks that a pod, a pod
// group, or a Prometheus server that never answers does not use up the time of
// the sources that do.
func TestUpdateMetricsHungSourcesOnlyLoseTheirOwnValues(t *testing.T) {
	// All pods share one address, so the server cannot tell them apart. On
	// /metrics the first scrape hangs and the others answer.
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hung" || requests.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, "# TYPE queue_depth gauge\nqueue_depth 40\n")
	}))
	t.Cleanup(server.Close)
	hungPrometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server only notices the client going away once the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(hungPrometheus.Close)
	prometheus := promStub(t, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"7"]}}`, 0, http.StatusOK)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(serverURL.Port())
	require.NoError(t, err)

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, name := range []string{"pod-a", "pod-b", "pod-c"} {
		require.NoError(t, indexer.Add(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{
				workload.ModelServingNameLabelKey: "model",
				workload.EntryLabelKey:            "true",
			}},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				PodIP:      "127.0.0.1",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		}))
	}

	collector := NewMetricCollector(
		&workload.Target{TargetRef: corev1.ObjectReference{Namespace: "default", Name: "model"}},
		&workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}},
		algorithm.Metrics{"queue_depth": 10, "hung": 10, "prom": 10, "hung_prom": 10},
	)
	collector.CollectTimeout = 500 * time.Millisecond

	_, readyMetrics, externalMetrics, err := collector.UpdateMetrics(context.Background(), corelister.NewPodLister(indexer), map[string]workload.MetricSource{
		"queue_depth": {Pod: &workload.PodMetricSource{Port: int32(port)}},
		"hung":        {Pod: &workload.PodMetricSource{Uri: "/hung", Port: int32(port)}},
		"prom":        {Prometheus: &workload.PrometheusMetricSource{ServerURL: prometheus.URL, Query: "up"}},
		"hung_prom":   {Prometheus: &workload.PrometheusMetricSource{ServerURL: hungPrometheus.URL, Query: "up"}},
	})

	require.NoError(t, err)
	assert.ElementsMatch(t, []algorithm.Metrics{{"queue_depth": 40}, {"queue_depth": 40}, {}}, readyMetrics["queue_depth"])
	assert.Equal(t, []algorithm.Metrics{{}, {}, {}}, readyMetrics["hung"])
	assert.Equal(t, algorithm.Metrics{"prom": 7}, externalMetrics)
}
