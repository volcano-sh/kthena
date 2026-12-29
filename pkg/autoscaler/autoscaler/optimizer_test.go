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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corelister "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

// ---------------------------------------------------------------------------
// isRatioMetric
// ---------------------------------------------------------------------------

func TestIsRatioMetric(t *testing.T) {
	ratio := []string{
		"gpu_utilization",
		"cpu_utilization",
		"memory_utilization",
		"cache_usage",
		"disk_usage",
		"fill_ratio",
		"load_percent",
		"queue_saturation",
		// Mixed-case and uppercase Prometheus metric names must also be detected.
		"GPU_utilization",
		"CPU_UTILIZATION",
		"Cache_Usage",
	}
	for _, name := range ratio {
		assert.True(t, isRatioMetric(name), "expected %q to be a ratio metric", name)
	}

	additive := []string{
		"queue_length",
		"request_count",
		"token_rate",
		"request_rate",
		"throughput_rate",
		"pending_requests",
		"gpu_utilization_rate", // "rate" suffix wins over inner "_utilization"
	}
	for _, name := range additive {
		assert.False(t, isRatioMetric(name), "expected %q to be an additive metric", name)
	}
}

// ---------------------------------------------------------------------------
// aggregateExternalSamples
// ---------------------------------------------------------------------------

func TestAggregateExternalSamples_Additive(t *testing.T) {
	samples := []backendExternalSample{
		{value: 100, replicas: 3},
		{value: 200, replicas: 1},
	}
	got := aggregateExternalSamples("queue_length", samples)
	assert.Equal(t, 300.0, got, "additive metrics must be summed")
}

func TestAggregateExternalSamples_AdditiveRateNotAverage(t *testing.T) {
	// request_rate ends with "_rate" and must be summed, not averaged.
	samples := []backendExternalSample{
		{value: 50, replicas: 2},
		{value: 70, replicas: 2},
	}
	got := aggregateExternalSamples("request_rate", samples)
	assert.Equal(t, 120.0, got)
}

func TestAggregateExternalSamples_RatioWeightedAverage(t *testing.T) {
	// Backend A: gpu_utilization=60%, 3 replicas
	// Backend B: gpu_utilization=70%, 1 replica
	// Expected: (60*3 + 70*1) / (3+1) = (180+70)/4 = 250/4 = 62.5
	samples := []backendExternalSample{
		{value: 60, replicas: 3},
		{value: 70, replicas: 1},
	}
	got := aggregateExternalSamples("gpu_utilization", samples)
	assert.InDelta(t, 62.5, got, 1e-9)
}

func TestAggregateExternalSamples_RatioEqualReplicas(t *testing.T) {
	// Equal replica counts reduce to a simple average.
	// Backend A: 60%, 2 replicas; Backend B: 70%, 2 replicas → (60+70)/2 = 65
	samples := []backendExternalSample{
		{value: 60, replicas: 2},
		{value: 70, replicas: 2},
	}
	got := aggregateExternalSamples("memory_utilization", samples)
	assert.InDelta(t, 65.0, got, 1e-9)
}

func TestAggregateExternalSamples_RatioHeterogeneousWeights(t *testing.T) {
	// Reproduces the issue example: 60%+70% must NOT equal 130%.
	// Backend A: 60%, 4 replicas; Backend B: 70%, 6 replicas
	// Expected: (60*4 + 70*6) / (4+6) = (240+420)/10 = 66
	samples := []backendExternalSample{
		{value: 60, replicas: 4},
		{value: 70, replicas: 6},
	}
	got := aggregateExternalSamples("gpu_utilization", samples)
	assert.InDelta(t, 66.0, got, 1e-9)
	assert.Less(t, got, 100.0, "ratio metric must never exceed 100%%")
}

func TestAggregateExternalSamples_RatioZeroReplicasFallback(t *testing.T) {
	// When all backends report zero replicas the function falls back to the
	// unweighted average so that the metric is not silently dropped.
	samples := []backendExternalSample{
		{value: 60, replicas: 0},
		{value: 80, replicas: 0},
	}
	got := aggregateExternalSamples("cache_usage", samples)
	assert.InDelta(t, 70.0, got, 1e-9)
}

func TestAggregateExternalSamples_RatioOneBackendZeroReplicas(t *testing.T) {
	// One backend has replicas, one has zero.
	// Only the backend with replicas contributes weight.
	// (60*0 + 80*5) / (0+5) = 80
	samples := []backendExternalSample{
		{value: 60, replicas: 0},
		{value: 80, replicas: 5},
	}
	got := aggregateExternalSamples("gpu_utilization", samples)
	assert.InDelta(t, 80.0, got, 1e-9)
}

func TestAggregateExternalSamples_SingleBackendAdditive(t *testing.T) {
	samples := []backendExternalSample{{value: 42, replicas: 3}}
	got := aggregateExternalSamples("pending_requests", samples)
	assert.Equal(t, 42.0, got)
}

func TestAggregateExternalSamples_SingleBackendRatio(t *testing.T) {
	samples := []backendExternalSample{{value: 75, replicas: 2}}
	got := aggregateExternalSamples("gpu_utilization", samples)
	assert.InDelta(t, 75.0, got, 1e-9)
}

func TestAggregateExternalSamples_BackwardCompatAdditive(t *testing.T) {
	// Existing additive metrics must continue to be summed regardless of
	// replica counts, preserving pre-fix behaviour for queue-length style
	// metrics.
	samples := []backendExternalSample{
		{value: 10, replicas: 1},
		{value: 20, replicas: 4},
		{value: 30, replicas: 2},
	}
	got := aggregateExternalSamples("queue_length", samples)
	assert.Equal(t, 60.0, got)
}

func makePolicy(uid string, namespace string, costExpansionRate int32, params []workload.HeterogeneousTargetParam) *workload.AutoscalingPolicy {
	return &workload.AutoscalingPolicy{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uid),
			Namespace: namespace,
		},
		Spec: workload.AutoscalingPolicySpec{
			HeterogeneousTarget: &workload.HeterogeneousTarget{
				CostExpansionRatePercent: costExpansionRate,
				Params:                   params,
			},
		},
	}
}

func makeParam(name string, cost, minReplicas, maxReplicas int32) workload.HeterogeneousTargetParam {
	return workload.HeterogeneousTargetParam{
		Target: workload.Target{
			TargetRef: corev1.ObjectReference{Name: name},
		},
		Cost:        cost,
		MinReplicas: minReplicas,
		MaxReplicas: maxReplicas,
	}
}

func TestHeterogeneousTargetKey(t *testing.T) {
	tests := []struct {
		name            string
		targetRef       corev1.ObjectReference
		policyNamespace string
		want            string
	}{
		{
			name:            "uses explicit target namespace",
			targetRef:       corev1.ObjectReference{Namespace: "team-a", Name: "llama"},
			policyNamespace: "policy-ns",
			want:            "team-a/llama",
		},
		{
			name:            "uses policy namespace when target namespace is empty",
			targetRef:       corev1.ObjectReference{Name: "llama"},
			policyNamespace: "policy-ns",
			want:            "policy-ns/llama",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, HeterogeneousTargetKey(tt.targetRef, tt.policyNamespace))
		})
	}
}

func TestHeterogeneousTargetsWithSameNameAcrossNamespaces(t *testing.T) {
	policy := makePolicy("uid-same-name", "policy-ns", 100, []workload.HeterogeneousTargetParam{
		{
			Target: workload.Target{
				TargetRef: corev1.ObjectReference{Namespace: "team-a", Name: "llama"},
			},
			Cost:        100,
			MinReplicas: 1,
			MaxReplicas: 3,
		},
		{
			Target: workload.Target{
				TargetRef: corev1.ObjectReference{Namespace: "team-b", Name: "llama"},
			},
			Cost:        60,
			MinReplicas: 2,
			MaxReplicas: 5,
		},
	})

	optimizer := NewOptimizer(policy)

	// Names are unique only within a namespace. The optimizer must preserve
	// one metric collector for each separately addressable ModelServing target.
	require.Len(t, optimizer.Collectors, 2)
	assert.Contains(t, optimizer.Collectors, "team-a/llama")
	assert.Contains(t, optimizer.Collectors, "team-b/llama")
}

func TestNewOptimizerMeta(t *testing.T) {
	t.Run("nil when HeterogeneousTarget unset", func(t *testing.T) {
		policy := &workload.AutoscalingPolicy{
			Spec: workload.AutoscalingPolicySpec{},
		}
		got := NewOptimizerMeta(policy)
		assert.Nil(t, got)
	})

	t.Run("min/max replica aggregation across backends", func(t *testing.T) {
		policy := makePolicy("uid-1", "ns-1", 100, []workload.HeterogeneousTargetParam{
			makeParam("h100", 10, 2, 6),
			makeParam("a100", 5, 1, 4),
		})
		meta := NewOptimizerMeta(policy)
		require.NotNil(t, meta)
		assert.Equal(t, int32(3), meta.MinReplicas)
		assert.Equal(t, int32(10), meta.MaxReplicas)
	})

	t.Run("scope (namespace + UID) inherited from policy", func(t *testing.T) {
		policy := makePolicy("test-uid", "test-ns", 100, []workload.HeterogeneousTargetParam{
			makeParam("h100", 10, 1, 3),
		})
		meta := NewOptimizerMeta(policy)
		require.NotNil(t, meta)
		assert.Equal(t, "test-ns", meta.Scope.Namespace)
		assert.Equal(t, types.UID("test-uid"), meta.Scope.OwnedPolicyId)
	})

	t.Run("zero-delta backends produce no blocks", func(t *testing.T) {
		policy := makePolicy("uid-2", "ns-1", 100, []workload.HeterogeneousTargetParam{
			makeParam("h100", 10, 5, 5),
		})
		meta := NewOptimizerMeta(policy)
		require.NotNil(t, meta)
		assert.Len(t, meta.ScalingOrder, 0)
	})

	t.Run("CostExpansionRatePercent == 100 — single block per backend", func(t *testing.T) {
		policy := makePolicy("uid-3", "ns-1", 100, []workload.HeterogeneousTargetParam{
			makeParam("h100", 10, 1, 4),
			makeParam("a100", 5, 1, 3),
		})
		meta := NewOptimizerMeta(policy)
		require.NotNil(t, meta)
		assert.Len(t, meta.ScalingOrder, 2)
	})

	t.Run("scaling order sorted cheapest-first", func(t *testing.T) {
		policy := makePolicy("uid-4", "ns-1", 100, []workload.HeterogeneousTargetParam{
			makeParam("h100", 10, 1, 4),
			makeParam("a100", 5, 1, 3),
		})
		meta := NewOptimizerMeta(policy)
		require.NotNil(t, meta)
		require.GreaterOrEqual(t, len(meta.ScalingOrder), 2)
		assert.LessOrEqual(t, meta.ScalingOrder[0].cost, meta.ScalingOrder[1].cost)
	})

	t.Run("CostExpansionRatePercent != 100 — geometric multi-block splitting", func(t *testing.T) {
		policy := makePolicy("uid-5", "ns-1", 50, []workload.HeterogeneousTargetParam{
			makeParam("h100", 10, 1, 5),
		})
		meta := NewOptimizerMeta(policy)
		require.NotNil(t, meta)
		assert.Greater(t, len(meta.ScalingOrder), 1)
	})
}

func TestRestoreReplicasOfEachBackend(t *testing.T) {
	tests := []struct {
		name     string
		params   []workload.HeterogeneousTargetParam
		rate     int32
		replicas int32
		want     map[string]int32
	}{
		{
			name: "cheaper backend fills first, spills to next",
			params: []workload.HeterogeneousTargetParam{
				makeParam("h100", 10, 1, 4),
				makeParam("a100", 5, 1, 3),
			},
			rate:     100,
			replicas: 5,
			want: map[string]int32{
				"ns/a100": 3,
				"ns/h100": 2,
			},
		},
		{
			name: "clamping below min",
			params: []workload.HeterogeneousTargetParam{
				makeParam("h100", 10, 2, 5),
			},
			rate:     100,
			replicas: 0,
			want: map[string]int32{
				"ns/h100": 2,
			},
		},
		{
			name: "clamping above max",
			params: []workload.HeterogeneousTargetParam{
				makeParam("h100", 10, 1, 3),
			},
			rate:     100,
			replicas: 999,
			want: map[string]int32{
				"ns/h100": 3,
			},
		},
		{
			name: "single-backend full range sweep",
			params: []workload.HeterogeneousTargetParam{
				makeParam("h100", 10, 1, 4),
			},
			rate:     100,
			replicas: 4,
			want: map[string]int32{
				"ns/h100": 4,
			},
		},
		{
			name: "same target name in different namespaces remains distinct",
			params: []workload.HeterogeneousTargetParam{
				{
					Target:      workload.Target{TargetRef: corev1.ObjectReference{Namespace: "team-a", Name: "llama"}},
					Cost:        100,
					MinReplicas: 1,
					MaxReplicas: 3,
				},
				{
					Target:      workload.Target{TargetRef: corev1.ObjectReference{Namespace: "team-b", Name: "llama"}},
					Cost:        60,
					MinReplicas: 2,
					MaxReplicas: 5,
				},
			},
			rate:     100,
			replicas: 8,
			want: map[string]int32{
				"team-a/llama": 3,
				"team-b/llama": 5,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := makePolicy("uid", "ns", tt.rate, tt.params)
			meta := NewOptimizerMeta(policy)
			require.NotNil(t, meta)
			got := meta.RestoreReplicasOfEachBackend(tt.replicas)
			assert.Equal(t, tt.want, got)
		})
	}
}

// newStabilizationTestPolicy returns a heterogeneous policy with one backend,
// a one-hour stabilization window in both directions and a Prometheus metric
// served from serverURL.
func newStabilizationTestPolicy(serverURL string, targetRef corev1.ObjectReference) *workload.AutoscalingPolicy {
	return &workload.AutoscalingPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "hetero-policy", Namespace: "default"},
		Spec: workload.AutoscalingPolicySpec{
			TolerancePercent: 10,
			Metrics: []workload.AutoscalingPolicyMetric{
				{Name: "http_rps", TargetValue: resource.MustParse("10")},
			},
			Behavior: workload.AutoscalingPolicyBehavior{
				ScaleUp: workload.AutoscalingPolicyScaleUpPolicy{
					StablePolicy: workload.AutoscalingPolicyStablePolicy{
						Instances:           ptr(int32(1000)),
						Percent:             ptr(int32(1000)),
						Period:              &metav1.Duration{Duration: 15 * time.Second},
						SelectPolicy:        workload.SelectPolicyOr,
						StabilizationWindow: &metav1.Duration{Duration: time.Hour},
					},
					PanicPolicy: workload.AutoscalingPolicyPanicPolicy{
						Percent:               ptr(int32(1000)),
						Period:                metav1.Duration{Duration: 15 * time.Second},
						PanicThresholdPercent: ptr(int32(1000)),
					},
				},
				ScaleDown: workload.AutoscalingPolicyStablePolicy{
					Instances:           ptr(int32(1000)),
					Percent:             ptr(int32(100)),
					Period:              &metav1.Duration{Duration: 15 * time.Second},
					SelectPolicy:        workload.SelectPolicyOr,
					StabilizationWindow: &metav1.Duration{Duration: time.Hour},
				},
			},
			HeterogeneousTarget: &workload.HeterogeneousTarget{
				CostExpansionRatePercent: 100,
				Params: []workload.HeterogeneousTargetParam{
					{
						Target: workload.Target{
							TargetRef: targetRef,
							MetricSources: map[string]workload.MetricSource{
								"http_rps": {Prometheus: &workload.PrometheusMetricSource{
									ServerURL: serverURL,
									Query:     "sum(rate(http_requests_total[2m]))",
								}},
							},
						},
						Cost:        100,
						MinReplicas: 0,
						MaxReplicas: 100,
					},
				},
			},
		},
	}
}

// Optimize must record the raw recommendation, not the corrected value, into
// the recommendation windows; otherwise the scale-down stabilization window
// refills itself every cycle and never drains (#1644).
func TestOptimizeRecordsRawRecommendationInStabilizationWindows(t *testing.T) {
	var metricValue atomic.Value
	metricValue.Store("100")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api/v1/query") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"%s"]}}`, metricValue.Load())
	}))
	t.Cleanup(srv.Close)

	targetRef := corev1.ObjectReference{Kind: "ModelServing", Name: "backend-a"}
	policy := newStabilizationTestPolicy(srv.URL, targetRef)

	optimizer := NewOptimizer(policy)
	podLister := corelister.NewPodLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	targetKey := HeterogeneousTargetKey(targetRef, policy.Namespace)
	current := map[string]int32{targetKey: 10}

	// High-demand cycle: recommendation matches the current 10 replicas.
	replicas, err := optimizer.Optimize(context.Background(), podLister, policy, current)
	require.NoError(t, err)
	require.NotNil(t, replicas)
	assert.Equal(t, int32(10), replicas[targetKey])

	// Low-demand cycle: the stabilization window holds replicas at 10 while
	// the recommendation windows must record the raw value 2.
	metricValue.Store("20")
	replicas, err = optimizer.Optimize(context.Background(), podLister, policy, current)
	require.NoError(t, err)
	require.NotNil(t, replicas)
	assert.Equal(t, int32(10), replicas[targetKey],
		"scale down should be held up by the stabilization window")

	rawMin, ok := optimizer.Status.History.MinRecommendation.GetBest()
	require.True(t, ok)
	assert.Equal(t, int32(2), rawMin,
		"recommendation windows must record the raw recommendation, not the corrected value")

	heldMax, ok := optimizer.Status.History.MaxCorrected.GetBest(current[targetKey])
	require.True(t, ok)
	assert.Equal(t, int32(10), heldMax,
		"corrected windows must record the corrected value")
}

// A new Optimizer has an empty history. This happens after a controller
// restart, a policy edit and a new policy. The scale-down stabilization window
// must still hold the current replicas, as Kubernetes HPA does.
func TestOptimizeHoldsScaleDownWithEmptyHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"20"]}}`)
	}))
	t.Cleanup(srv.Close)

	targetRef := corev1.ObjectReference{Kind: "ModelServing", Name: "backend-a"}
	policy := newStabilizationTestPolicy(srv.URL, targetRef)
	optimizer := NewOptimizer(policy)
	podLister := corelister.NewPodLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	targetKey := HeterogeneousTargetKey(targetRef, policy.Namespace)

	replicas, err := optimizer.Optimize(context.Background(), podLister, policy, map[string]int32{targetKey: 10})
	require.NoError(t, err)
	require.NotNil(t, replicas)
	assert.Equal(t, int32(10), replicas[targetKey],
		"the first scale down after an empty history should be held by the stabilization window")
}

// The total load is unknown while a backend with replicas does not report an
// external metric. The partial total must not scale the backends down (#2593).
func TestOptimizeWithPartialExternalMetric(t *testing.T) {
	const noData = `[]`
	sample := func(value string) string {
		return fmt.Sprintf(`[{"metric":{},"value":[1700000000,"%s"]}]`, value)
	}

	refA := corev1.ObjectReference{Kind: "ModelServing", Name: "backend-a"}
	refB := corev1.ObjectReference{Kind: "ModelServing", Name: "backend-b"}

	tests := []struct {
		name       string
		metricName string
		// results maps a backend to the vector its query returns. The query of a
		// backend without an entry fails with HTTP 503.
		results map[string]string
		// omitSourceB removes the metric source of backend-b.
		omitSourceB        bool
		currentA, currentB int32
		wantA, wantB       int32
	}{
		{
			name:       "all backends report the load",
			metricName: "requests_waiting",
			results:    map[string]string{"backend-a": sample("30"), "backend-b": sample("60")},
			currentA:   5, currentB: 4,
			wantA: 5, wantB: 4,
		},
		{
			name:       "hold when a query returns no data",
			metricName: "requests_waiting",
			results:    map[string]string{"backend-a": sample("30"), "backend-b": noData},
			currentA:   5, currentB: 4,
			wantA: 5, wantB: 4,
		},
		{
			name:       "hold when a query fails",
			metricName: "requests_waiting",
			results:    map[string]string{"backend-a": sample("30")},
			currentA:   5, currentB: 4,
			wantA: 5, wantB: 4,
		},
		{
			name:        "hold when a backend has no source for the metric",
			metricName:  "requests_waiting",
			results:     map[string]string{"backend-a": sample("30")},
			omitSourceB: true,
			currentA:    5, currentB: 4,
			wantA: 5, wantB: 4,
		},
		{
			name:       "hold when a ratio metric is partial",
			metricName: "kv_cache_usage",
			results:    map[string]string{"backend-a": sample("30"), "backend-b": noData},
			currentA:   5, currentB: 4,
			wantA: 5, wantB: 4,
		},
		{
			name:       "scale down when a backend reports zero load",
			metricName: "requests_waiting",
			results:    map[string]string{"backend-a": sample("30"), "backend-b": sample("0")},
			currentA:   5, currentB: 4,
			wantA: 2, wantB: 1,
		},
		{
			name:       "scale down when the silent backend has no replicas",
			metricName: "requests_waiting",
			results:    map[string]string{"backend-a": sample("30"), "backend-b": noData},
			currentA:   5, currentB: 0,
			wantA: 2, wantB: 1,
		},
		{
			name:       "scale up when the partial total already needs it",
			metricName: "requests_waiting",
			results:    map[string]string{"backend-a": sample("110"), "backend-b": noData},
			currentA:   5, currentB: 4,
			wantA: 7, wantB: 4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Each backend uses its own name as the query.
				result, ok := tt.results[r.FormValue("query")]
				if !ok {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, result)
			}))
			t.Cleanup(srv.Close)

			param := func(ref corev1.ObjectReference, cost, minReplicas, maxReplicas int32) workload.HeterogeneousTargetParam {
				return workload.HeterogeneousTargetParam{
					Target: workload.Target{
						TargetRef: ref,
						MetricSources: map[string]workload.MetricSource{
							tt.metricName: {Prometheus: &workload.PrometheusMetricSource{ServerURL: srv.URL, Query: ref.Name}},
						},
					},
					Cost:        cost,
					MinReplicas: minReplicas,
					MaxReplicas: maxReplicas,
				}
			}
			policy := newStabilizationTestPolicy(srv.URL, refA)
			policy.Spec.Metrics[0].Name = tt.metricName
			policy.Spec.Behavior.ScaleUp.StablePolicy.StabilizationWindow = &metav1.Duration{}
			policy.Spec.Behavior.ScaleDown.StabilizationWindow = &metav1.Duration{}
			policy.Spec.HeterogeneousTarget.Params = []workload.HeterogeneousTargetParam{
				param(refA, 100, 2, 8),
				param(refB, 30, 0, 4),
			}
			if tt.omitSourceB {
				policy.Spec.HeterogeneousTarget.Params[1].Target.MetricSources = nil
			}

			keyA := HeterogeneousTargetKey(refA, policy.Namespace)
			keyB := HeterogeneousTargetKey(refB, policy.Namespace)
			podLister := corelister.NewPodLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
			replicas, err := NewOptimizer(policy).Optimize(context.Background(), podLister, policy,
				map[string]int32{keyA: tt.currentA, keyB: tt.currentB})
			require.NoError(t, err)
			assert.Equal(t, map[string]int32{keyA: tt.wantA, keyB: tt.wantB}, replicas)
		})
	}
}
