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

package plugins

import (
	"math"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
)

func schedulerTestPod(name string) *datastore.PodInfo {
	return &datastore.PodInfo{
		Pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}},
	}
}

func TestLeastLatencyName(t *testing.T) {
	plugin := NewLeastLatency(BuildContext{Args: runtime.RawExtension{Raw: []byte(`{}`)}})
	if plugin.Name() != LeastLatencyPluginName {
		t.Fatalf("expected plugin name %q, got %q", LeastLatencyPluginName, plugin.Name())
	}
}

func TestLeastLatencyScore(t *testing.T) {
	tests := []struct {
		name           string
		weightFactor   float64
		pdRole         framework.PDRole
		pods           []*datastore.PodInfo
		expectedScores map[string]int
	}{
		{
			name:         "empty pod list",
			weightFactor: 0.5,
			pods:         []*datastore.PodInfo{},
		},
		{
			name:         "single pod",
			weightFactor: 0.5,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("pod-1").Pod, TTFT: 10, TPOT: 20},
			},
			expectedScores: map[string]int{"pod-1": 100},
		},
		{
			name:         "identical latency",
			weightFactor: 0.5,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("pod-1").Pod, TTFT: 10, TPOT: 20},
				{Pod: schedulerTestPod("pod-2").Pod, TTFT: 10, TPOT: 20},
			},
			expectedScores: map[string]int{"pod-1": 100, "pod-2": 100},
		},
		{
			name:         "non-finite latency leaves valid pods ranked",
			weightFactor: 0.5,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("fast").Pod, TTFT: 10, TPOT: 20},
				{Pod: schedulerTestPod("slow").Pod, TTFT: 30, TPOT: 40},
				{Pod: schedulerTestPod("infinite-ttft").Pod, TTFT: math.Inf(1), TPOT: 50},
				{Pod: schedulerTestPod("nan-tpot").Pod, TTFT: 1, TPOT: math.NaN()},
			},
			expectedScores: map[string]int{"fast": 100, "slow": 0, "infinite-ttft": 100, "nan-tpot": 100},
		},
		{
			name:         "prefill pods are ranked by ttft",
			weightFactor: 0.5,
			pdRole:       framework.PDRolePrefill,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("prefill-fast").Pod, TTFT: 0.55},
				{Pod: schedulerTestPod("prefill-slow").Pod, TTFT: 2.2},
				{Pod: schedulerTestPod("prefill-new").Pod},
				{Pod: schedulerTestPod("prefill-infinite-ttft").Pod, TTFT: math.Inf(1)},
			},
			expectedScores: map[string]int{"prefill-fast": 100, "prefill-slow": 0, "prefill-new": 100, "prefill-infinite-ttft": 100},
		},
		{
			name:         "prefill pod with an old tpot is still ranked by ttft",
			weightFactor: 0.5,
			pdRole:       framework.PDRolePrefill,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("prefill-fast").Pod, TTFT: 0.05, TPOT: 0.02},
				{Pod: schedulerTestPod("prefill-slow").Pod, TTFT: 2},
			},
			expectedScores: map[string]int{"prefill-fast": 100, "prefill-slow": 0},
		},
		{
			name:         "single prefill pod",
			weightFactor: 0.5,
			pdRole:       framework.PDRolePrefill,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("prefill-0").Pod, TTFT: 0.05},
			},
			expectedScores: map[string]int{"prefill-0": 100},
		},
		{
			name:         "pods without tpot keep the tie outside the prefill pass",
			weightFactor: 0.0,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("pod-1").Pod, TTFT: 0.05},
				{Pod: schedulerTestPod("pod-2").Pod, TTFT: 2},
			},
			expectedScores: map[string]int{"pod-1": 100, "pod-2": 100},
		},
		{
			name:         "only tpot matters",
			weightFactor: 0.0,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("pod-1").Pod, TTFT: 100, TPOT: 10},
				{Pod: schedulerTestPod("pod-2").Pod, TTFT: 1, TPOT: 20},
			},
			expectedScores: map[string]int{"pod-1": 100, "pod-2": 0},
		},
		{
			name:         "only ttft matters",
			weightFactor: 1.0,
			pods: []*datastore.PodInfo{
				{Pod: schedulerTestPod("pod-1").Pod, TTFT: 100, TPOT: 10},
				{Pod: schedulerTestPod("pod-2").Pod, TTFT: 1, TPOT: 20},
			},
			expectedScores: map[string]int{"pod-1": 0, "pod-2": 100},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &LeastLatency{
				name:                 LeastLatencyPluginName,
				TTFTTPOTWeightFactor: tt.weightFactor,
			}

			var ctx *framework.Context
			if tt.pdRole != "" {
				ctx = &framework.Context{PDRole: tt.pdRole}
			}
			scores := plugin.Score(ctx, tt.pods)
			if len(scores) != len(tt.pods) {
				t.Fatalf("expected %d scores, got %d", len(tt.pods), len(scores))
			}

			for _, pod := range tt.pods {
				expected := tt.expectedScores[pod.Pod.Name]
				if scores[pod] != expected {
					t.Errorf("pod %s: expected score %d, got %d", pod.Pod.Name, expected, scores[pod])
				}
			}
		})
	}
}

func TestNewLeastLatencyNilRawUsesDefaultWeight(t *testing.T) {
	plugin := NewLeastLatency(BuildContext{Args: runtime.RawExtension{}})
	if plugin.TTFTTPOTWeightFactor != defaultTTFTTPOTWeightFactor {
		t.Fatalf("expected default weight factor %v, got %v", defaultTTFTTPOTWeightFactor, plugin.TTFTTPOTWeightFactor)
	}
}

func TestNewLeastLatencyRawWithoutWeightUsesDefault(t *testing.T) {
	plugin := NewLeastLatency(BuildContext{Args: runtime.RawExtension{Raw: []byte(`{}`)}})
	if plugin.TTFTTPOTWeightFactor != defaultTTFTTPOTWeightFactor {
		t.Fatalf("expected default weight factor %v, got %v", defaultTTFTTPOTWeightFactor, plugin.TTFTTPOTWeightFactor)
	}
}

func TestNewLeastLatencyInvalidArgsUsesDefaultWeight(t *testing.T) {
	plugin := NewLeastLatency(BuildContext{Args: runtime.RawExtension{Raw: []byte(`TTFTTPOTWeightFactor: [`)}})
	if plugin.TTFTTPOTWeightFactor != defaultTTFTTPOTWeightFactor {
		t.Fatalf("expected default weight factor %v, got %v", defaultTTFTTPOTWeightFactor, plugin.TTFTTPOTWeightFactor)
	}
}

func TestNewLeastLatencyInvalidWeightUsesDefault(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "below minimum", raw: "TTFTTPOTWeightFactor: -0.1"},
		{name: "above maximum", raw: "TTFTTPOTWeightFactor: 1.1"},
		{name: "positive infinity", raw: "TTFTTPOTWeightFactor: .inf"},
		{name: "negative infinity", raw: "TTFTTPOTWeightFactor: -.inf"},
		{name: "not a number", raw: "TTFTTPOTWeightFactor: .nan"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := NewLeastLatency(BuildContext{Args: runtime.RawExtension{Raw: []byte(tt.raw)}})
			if plugin.TTFTTPOTWeightFactor != defaultTTFTTPOTWeightFactor {
				t.Fatalf("expected default weight factor %v, got %v", defaultTTFTTPOTWeightFactor, plugin.TTFTTPOTWeightFactor)
			}
		})
	}
}

func TestNewLeastLatencyAcceptsWeightBounds(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		expect float64
	}{
		{name: "minimum", raw: "0.0", expect: 0.0},
		{name: "default", raw: "0.5", expect: 0.5},
		{name: "maximum", raw: "1.0", expect: 1.0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := NewLeastLatency(BuildContext{Args: runtime.RawExtension{Raw: []byte("TTFTTPOTWeightFactor: " + tt.raw)}})
			if plugin.TTFTTPOTWeightFactor != tt.expect {
				t.Fatalf("expected weight %v, got %v", tt.expect, plugin.TTFTTPOTWeightFactor)
			}
		})
	}
}

func TestCalculateMinMaxMetricsSkipsNegativeLatency(t *testing.T) {
	ttfts := []float64{10, -1, 30, 5}
	tpots := []float64{20, 5, 40, -1}

	minTTFT, maxTTFT, minTPOT, maxTPOT := calculateMinMaxMetrics(ttfts, tpots)
	if minTTFT != 10 || maxTTFT != 30 || minTPOT != 20 || maxTPOT != 40 {
		t.Fatalf("expected min/max TTFT=(10,30) TPOT=(20,40), got TTFT=(%v,%v) TPOT=(%v,%v)", minTTFT, maxTTFT, minTPOT, maxTPOT)
	}
}
