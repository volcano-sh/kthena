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
	"fmt"
	"math"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/yaml"

	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
)

var _ framework.ScorePlugin = &LeastLatency{}

const (
	LeastLatencyPluginName      = "least-latency"
	defaultTTFTTPOTWeightFactor = 0.5
	minTTFTTPOTWeightFactor     = 0.0
	maxTTFTTPOTWeightFactor     = 1.0
)

// MaxScore is the highest possible score a pod can receive
const MaxScore = 100.0

type LeastLatency struct {
	name                 string
	TTFTTPOTWeightFactor float64
}

type LeastLatencyArgs struct {
	// TTFTTPOTWeightFactor must be between 0 and 1. A value of 0 prioritizes
	// TPOT, 1 prioritizes TTFT, and values in between blend both metrics.
	TTFTTPOTWeightFactor float64 `yaml:"TTFTTPOTWeightFactor,omitempty"`
}

// ValidateLeastLatencyArgs validates least-latency plugin arguments.
func ValidateLeastLatencyArgs(pluginArg runtime.RawExtension, strict bool) error {
	if len(pluginArg.Raw) == 0 {
		return nil
	}

	leastLatencyArgs := LeastLatencyArgs{
		TTFTTPOTWeightFactor: defaultTTFTTPOTWeightFactor,
	}
	decoder := yaml.Unmarshal
	if strict {
		decoder = yaml.UnmarshalStrict
	}
	if err := decoder(pluginArg.Raw, &leastLatencyArgs); err != nil {
		return fmt.Errorf("unmarshal least-latency arguments: %w", err)
	}

	weight := leastLatencyArgs.TTFTTPOTWeightFactor
	if math.IsNaN(weight) || math.IsInf(weight, 0) ||
		weight < minTTFTTPOTWeightFactor || weight > maxTTFTTPOTWeightFactor {
		return fmt.Errorf("TTFTTPOTWeightFactor must be a finite value between %v and %v, got %v",
			minTTFTTPOTWeightFactor, maxTTFTTPOTWeightFactor, weight)
	}
	return nil
}

func NewLeastLatency(buildCtx BuildContext) *LeastLatency {
	leastLatencyArgs := LeastLatencyArgs{
		TTFTTPOTWeightFactor: defaultTTFTTPOTWeightFactor,
	}
	if len(buildCtx.Args.Raw) > 0 {
		if err := yaml.Unmarshal(buildCtx.Args.Raw, &leastLatencyArgs); err != nil {
			klog.Errorf("Unmarshal LeastLatencyArgs error, setting default value: %v", err)
		}
	}

	if math.IsNaN(leastLatencyArgs.TTFTTPOTWeightFactor) ||
		math.IsInf(leastLatencyArgs.TTFTTPOTWeightFactor, 0) ||
		leastLatencyArgs.TTFTTPOTWeightFactor < minTTFTTPOTWeightFactor ||
		leastLatencyArgs.TTFTTPOTWeightFactor > maxTTFTTPOTWeightFactor {
		klog.Warningf("Invalid TTFTTPOTWeightFactor %v, using default value %v",
			leastLatencyArgs.TTFTTPOTWeightFactor, defaultTTFTTPOTWeightFactor)
		leastLatencyArgs.TTFTTPOTWeightFactor = defaultTTFTTPOTWeightFactor
	}

	return &LeastLatency{
		name:                 LeastLatencyPluginName,
		TTFTTPOTWeightFactor: leastLatencyArgs.TTFTTPOTWeightFactor,
	}
}

func (l *LeastLatency) Name() string {
	return l.name
}

// Score calculates a score for each pod based on their inference latency:
func (l *LeastLatency) Score(ctx *framework.Context, pods []*datastore.PodInfo) map[*datastore.PodInfo]int {
	// A PD prefill request asks for one token, so only TTFT matters for a
	// prefill pod. A TPOT it reports comes from other requests.
	if ctx != nil && ctx.PDRole == framework.PDRolePrefill {
		return scoreByTTFT(pods)
	}
	// Stores the computed score for each pod
	scoreResults := make(map[*datastore.PodInfo]int, len(pods))
	// Handle edge case: empty pod list
	if len(pods) == 0 {
		return scoreResults
	}
	// Read each latency once. Metrics updates change PodInfo in place, so a
	// second read could fall outside the min/max range and push a score out of
	// [0, MaxScore].
	ttfts := make([]float64, len(pods))
	tpots := make([]float64, len(pods))
	for i, info := range pods {
		ttfts[i] = info.GetTTFT()
		tpots[i] = info.GetTPOT()
	}
	// 1. First pass: Determine the minimum and maximum latency values
	// Initialize with extreme values to ensure any valid latency updates them
	// ctx.MaxToken is the max token that the model is allowed to generate in its response.
	// Calculate min/max values for TTFT and TPOT in calculateMinMaxMetrics
	minTTFT, maxTTFT, minTPOT, maxTPOT := calculateMinMaxMetrics(ttfts, tpots)
	// 2. Second pass: Compute scores using linear normalization
	// Note: If all pods have identical latency (max == min), all pods get MaxScore
	for i, info := range pods {
		ttft := ttfts[i]
		tpot := tpots[i]
		// Pods without usable latency measurements receive MaxScore so they
		// share the top rank with the best-performing warm pods.
		// This ensures they receive a fair share of traffic via tie-breaking plugins
		// (e.g., LeastRequest) instead of being starved by existing warm pods.
		if !usableLatency(ttft) || !usableLatency(tpot) {
			scoreResults[info] = int(MaxScore)
			continue
		}
		scoreTTFT := MaxScore
		scoreTPOT := MaxScore
		// Only compute normalized score if there's variance in latency values
		if maxTTFT > minTTFT {
			scoreTTFT = MaxScore * (maxTTFT - ttft) / (maxTTFT - minTTFT)
		}
		if maxTPOT > minTPOT {
			scoreTPOT = MaxScore * (maxTPOT - tpot) / (maxTPOT - minTPOT)
		}
		scoreResults[info] = int(scoreTTFT*l.TTFTTPOTWeightFactor + scoreTPOT*(1-l.TTFTTPOTWeightFactor))
	}

	return scoreResults
}

// scoreByTTFT scores pods by TTFT alone. A pod without a usable TTFT gets
// MaxScore, like a pod without usable measurements in Score. Each TTFT is read
// once, so a metrics update during scoring cannot push a score out of
// [0, MaxScore]. The score is rounded, so the fastest pod gets exactly MaxScore
// and does not lose to a pod without a TTFT.
func scoreByTTFT(pods []*datastore.PodInfo) map[*datastore.PodInfo]int {
	ttfts := make([]float64, len(pods))
	minTTFT, maxTTFT := math.MaxFloat64, 0.0
	for i, info := range pods {
		ttfts[i] = info.GetTTFT()
		if usableLatency(ttfts[i]) {
			minTTFT = min(minTTFT, ttfts[i])
			maxTTFT = max(maxTTFT, ttfts[i])
		}
	}
	scores := make(map[*datastore.PodInfo]int, len(pods))
	for i, info := range pods {
		score := MaxScore
		if usableLatency(ttfts[i]) && maxTTFT > minTTFT {
			score = MaxScore * ((maxTTFT - ttfts[i]) / (maxTTFT - minTTFT))
		}
		scores[info] = int(math.Round(score))
	}
	return scores
}

func usableLatency(value float64) bool {
	return value > 0 && !math.IsInf(value, 1)
}

func calculateMinMaxMetrics(ttfts, tpots []float64) (minTTFT, maxTTFT, minTPOT, maxTPOT float64) {
	minTTFT = math.MaxFloat64
	maxTTFT = 0.0
	minTPOT = math.MaxFloat64
	maxTPOT = 0.0

	for i := range ttfts {
		ttft := ttfts[i]
		tpot := tpots[i]
		// Only pods with two usable measurements participate in normalization.
		if !usableLatency(ttft) || !usableLatency(tpot) {
			continue
		}

		// Update TTFT min/max
		if ttft < minTTFT {
			minTTFT = ttft
		}
		if ttft > maxTTFT {
			maxTTFT = ttft
		}

		// Update TPOT min/max
		if tpot < minTPOT {
			minTPOT = tpot
		}
		if tpot > maxTPOT {
			maxTPOT = tpot
		}
	}

	return minTTFT, maxTTFT, minTPOT, maxTPOT
}
