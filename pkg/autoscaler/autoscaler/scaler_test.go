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
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/autoscaler/algorithm"
)

// A new Status has an empty history. This happens after a controller restart,
// a policy edit and a new policy. Both stabilization windows must still start
// from the current replicas, as Kubernetes HPA does.
func TestScaleOneTargetHoldsStabilizationWindowsWithEmptyHistory(t *testing.T) {
	tests := []struct {
		name            string
		current         int32
		loadPerPod      float64
		downWindow      time.Duration
		upWindow        time.Duration
		reconciles      int
		waitBeforeLast  time.Duration
		wantRecommended int32
		wantCorrected   int32
	}{
		{name: "scale-down window keeps the current replicas on the first reconcile", current: 4, loadPerPod: 0, downWindow: time.Hour, reconciles: 1, wantRecommended: 1, wantCorrected: 4},
		{name: "scale-down window keeps the current replicas on later reconciles", current: 4, loadPerPod: 0, downWindow: time.Hour, reconciles: 3, wantRecommended: 1, wantCorrected: 4},
		{name: "scales down once the scale-down window has passed", current: 4, loadPerPod: 0, downWindow: 50 * time.Millisecond, reconciles: 2, waitBeforeLast: 200 * time.Millisecond, wantRecommended: 1, wantCorrected: 1},
		{name: "no scale-down window scales down at once", current: 4, loadPerPod: 0, reconciles: 1, wantRecommended: 1, wantCorrected: 1},
		{name: "scale-up window keeps the current replicas on the first reconcile", current: 2, loadPerPod: 20, upWindow: time.Hour, reconciles: 1, wantRecommended: 4, wantCorrected: 2},
		{name: "scales up once the scale-up window has passed", current: 2, loadPerPod: 20, upWindow: 50 * time.Millisecond, reconciles: 2, waitBeforeLast: 200 * time.Millisecond, wantRecommended: 4, wantCorrected: 4},
		{name: "no scale-up window scales up at once", current: 2, loadPerPod: 20, reconciles: 1, wantRecommended: 4, wantCorrected: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			behavior := &workload.AutoscalingPolicyBehavior{
				ScaleUp: workload.AutoscalingPolicyScaleUpPolicy{
					StablePolicy: workload.AutoscalingPolicyStablePolicy{
						Instances:           ptr(int32(1000)),
						Percent:             ptr(int32(1000)),
						Period:              &metav1.Duration{Duration: 15 * time.Second},
						SelectPolicy:        workload.SelectPolicyOr,
						StabilizationWindow: &metav1.Duration{Duration: tt.upWindow},
					},
					PanicPolicy: workload.AutoscalingPolicyPanicPolicy{
						Percent: ptr(int32(1000)),
						Period:  metav1.Duration{Duration: 15 * time.Second},
					},
				},
				ScaleDown: workload.AutoscalingPolicyStablePolicy{
					Instances:           ptr(int32(1000)),
					Percent:             ptr(int32(100)),
					Period:              &metav1.Duration{Duration: 15 * time.Second},
					SelectPolicy:        workload.SelectPolicyOr,
					StabilizationWindow: &metav1.Duration{Duration: tt.downWindow},
				},
			}
			status := NewStatus(behavior)
			pods := make([]algorithm.Metrics, tt.current)
			for i := range pods {
				pods[i] = algorithm.Metrics{"load": tt.loadPerPod}
			}

			var result scaleOneTargetResult
			for i := range tt.reconciles {
				if i == tt.reconciles-1 {
					time.Sleep(tt.waitBeforeLast)
				}
				result = scaleOneTarget(scaleOneTargetInput{
					Status:                status,
					Behavior:              behavior,
					MinReplicas:           1,
					MaxReplicas:           4,
					CurrentReplicas:       tt.current,
					TolerancePercent:      10,
					MetricTargets:         algorithm.Metrics{"load": 10},
					ReadyInstancesMetrics: map[string][]algorithm.Metrics{"load": pods},
				})
				recordScaleOneTargetResult(status, result)
			}

			assert.False(t, result.Skip)
			assert.Equal(t, tt.wantRecommended, result.RecommendedReplicas)
			assert.Equal(t, tt.wantCorrected, result.CorrectedReplicas)
		})
	}
}

func TestNeedUpdateAfterPolicyEditOrRecreate(t *testing.T) {
	type scaler interface {
		NeedUpdate(*workload.AutoscalingPolicy) bool
	}
	tests := []struct {
		name      string
		spec      workload.AutoscalingPolicySpec
		newScaler func(*workload.AutoscalingPolicy) scaler
	}{
		{
			name:      "homogeneous",
			spec:      workload.AutoscalingPolicySpec{HomogeneousTarget: &workload.HomogeneousTarget{}},
			newScaler: func(p *workload.AutoscalingPolicy) scaler { return NewAutoscaler(p) },
		},
		{
			name:      "heterogeneous",
			spec:      workload.AutoscalingPolicySpec{HeterogeneousTarget: &workload.HeterogeneousTarget{}},
			newScaler: func(p *workload.AutoscalingPolicy) scaler { return NewOptimizer(p) },
		},
		{
			name:      "disaggregated",
			spec:      workload.AutoscalingPolicySpec{DisaggregatedTarget: &workload.DisaggregatedTarget{}},
			newScaler: func(p *workload.AutoscalingPolicy) scaler { return NewDisaggregatedAutoscaler(p) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "ap", Namespace: "ns", UID: "uid-1", Generation: 1}, Spec: tt.spec}
			s := tt.newScaler(policy)

			edited := policy.DeepCopy()
			edited.Generation = 2
			recreated := policy.DeepCopy()
			recreated.UID = "uid-2"

			assert.False(t, s.NeedUpdate(policy), "unchanged policy")
			assert.True(t, s.NeedUpdate(edited), "edited policy")
			assert.True(t, s.NeedUpdate(recreated), "recreated policy")
		})
	}
}

func TestScaleOneTargetWithLargeAbsoluteScaleUpLimit(t *testing.T) {
	for _, tt := range []struct {
		policy workload.SelectPolicyType
		want   int32
	}{
		{policy: workload.SelectPolicyOr, want: 4},
		{policy: workload.SelectPolicyAnd, want: 3},
	} {
		t.Run(string(tt.policy), func(t *testing.T) {
			period := &metav1.Duration{Duration: 15 * time.Second}
			behavior := &workload.AutoscalingPolicyBehavior{
				ScaleUp: workload.AutoscalingPolicyScaleUpPolicy{
					StablePolicy: workload.AutoscalingPolicyStablePolicy{
						Instances:    ptr(int32(math.MaxInt32)),
						Percent:      ptr(int32(50)),
						Period:       period,
						SelectPolicy: tt.policy,
					},
				},
				ScaleDown: workload.AutoscalingPolicyStablePolicy{Period: period},
			}
			result := scaleOneTarget(scaleOneTargetInput{
				Status:          NewStatus(behavior),
				Behavior:        behavior,
				MinReplicas:     1,
				MaxReplicas:     4,
				CurrentReplicas: 2,
				MetricTargets:   algorithm.Metrics{"queue": 10},
				ExternalMetrics: algorithm.Metrics{"queue": 40},
			})
			assert.False(t, result.Skip)
			assert.Equal(t, int32(4), result.RecommendedReplicas)
			assert.Equal(t, tt.want, result.CorrectedReplicas)
		})
	}
}

func TestTolerancePercent(t *testing.T) {
	policy := &workload.AutoscalingPolicy{}
	if got := tolerancePercent(policy); got != 10 {
		t.Errorf("unset tolerancePercent = %d, want the CRD default 10", got)
	}
	policy.Spec.TolerancePercent = ptr(int32(0))
	if got := tolerancePercent(policy); got != 0 {
		t.Errorf("explicit tolerancePercent = %d, want 0", got)
	}
}
