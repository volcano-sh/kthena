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
	"slices"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/yaml"

	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
)

const (
	LeastRequestPluginName       = "least-request"
	defaultInflightRequestWeight = 1
	defaultWaitingRequestWeight  = 100
)

var _ framework.ScorePlugin = &LeastRequest{}
var _ framework.FilterPlugin = &LeastRequest{}
var _ framework.PreScheduleHook = &LeastRequest{}

type LeastRequest struct {
	name                  string
	maxWaitingRequests    int
	inflightRequestWeight int
	waitingRequestWeight  int
	// store syncs cross-router on-flight counts before scoring (see PreSchedule).
	store datastore.Store
}

type LeastRequestArgs struct {
	// MaxWaitingRequests filters out pods whose engine-reported waiting-queue
	// depth exceeds this value. It captures backpressure that the router cannot
	// observe directly (e.g. requests queued inside the engine before execution).
	MaxWaitingRequests int `yaml:"maxWaitingRequests,omitempty"`
	// InflightRequestWeight multiplies onFlight in the score. Only its ratio to
	// WaitingRequestWeight matters. 0 or omitted uses 1.
	InflightRequestWeight int `yaml:"inflightRequestWeight,omitempty"`
	// WaitingRequestWeight multiplies max(onFlight - running, 0) in the score:
	// requests the router has sent to a pod that the pod's last metrics sample
	// does not count as running. 0 scores on onFlight alone. Omitted uses 100.
	// It is a pointer so that an explicit 0 differs from an omitted value.
	WaitingRequestWeight *int `yaml:"waitingRequestWeight,omitempty"`
}

// ValidateLeastRequestArgs validates least-request plugin arguments.
func ValidateLeastRequestArgs(pluginArg runtime.RawExtension, strict bool) error {
	if len(pluginArg.Raw) == 0 {
		return nil
	}

	var leastRequestArgs LeastRequestArgs
	decoder := yaml.Unmarshal
	if strict {
		decoder = yaml.UnmarshalStrict
	}
	if err := decoder(pluginArg.Raw, &leastRequestArgs); err != nil {
		return fmt.Errorf("unmarshal least-request arguments: %w", err)
	}

	if leastRequestArgs.MaxWaitingRequests < 0 {
		return fmt.Errorf("maxWaitingRequests must not be negative, got %d",
			leastRequestArgs.MaxWaitingRequests)
	}
	if leastRequestArgs.InflightRequestWeight < 0 {
		return fmt.Errorf("inflightRequestWeight must not be negative, got %d",
			leastRequestArgs.InflightRequestWeight)
	}
	if w := leastRequestArgs.WaitingRequestWeight; w != nil && *w < 0 {
		return fmt.Errorf("waitingRequestWeight must not be negative, got %d", *w)
	}
	return nil
}

func NewLeastRequest(buildCtx BuildContext) *LeastRequest {
	var leastRequestArgs LeastRequestArgs
	if buildCtx.Args.Raw == nil || yaml.Unmarshal(buildCtx.Args.Raw, &leastRequestArgs) != nil {
		klog.Errorf("Unmarshal LeastRequestArgs error, setting default value")
		leastRequestArgs = LeastRequestArgs{
			MaxWaitingRequests: 10,
		}
	}
	if leastRequestArgs.MaxWaitingRequests <= 0 {
		leastRequestArgs.MaxWaitingRequests = 10
	}
	if leastRequestArgs.InflightRequestWeight <= 0 {
		leastRequestArgs.InflightRequestWeight = defaultInflightRequestWeight
	}
	waitingRequestWeight := defaultWaitingRequestWeight
	if w := leastRequestArgs.WaitingRequestWeight; w != nil {
		if *w >= 0 {
			waitingRequestWeight = *w
		} else {
			klog.V(4).Infof("Invalid waitingRequestWeight %d, using default value %d",
				*w, defaultWaitingRequestWeight)
		}
	}

	return &LeastRequest{
		name:                  LeastRequestPluginName,
		maxWaitingRequests:    leastRequestArgs.MaxWaitingRequests,
		inflightRequestWeight: leastRequestArgs.InflightRequestWeight,
		waitingRequestWeight:  waitingRequestWeight,
		store:                 buildCtx.Store,
	}
}

func (l *LeastRequest) Name() string {
	return l.name
}

// PreSchedule syncs on-flight counts from Redis before scoring so scores reflect
// cross-router traffic.
func (l *LeastRequest) PreSchedule(_ *framework.Context) {
	if l.store != nil {
		l.store.SyncOnFlightCounts()
	}
}

func (l *LeastRequest) Filter(ctx *framework.Context, pods []*datastore.PodInfo) []*datastore.PodInfo {
	return slices.DeleteFunc(pods, func(info *datastore.PodInfo) bool {
		// Filter on engine-reported waiting queue: catches backlog the router
		// cannot observe (requests already inside the engine but not yet running).
		return info.GetRequestWaitingNum() >= float64(l.maxWaitingRequests)
	})
}

func (l *LeastRequest) Score(ctx *framework.Context, pods []*datastore.PodInfo) map[*datastore.PodInfo]int {
	scoreResults := make(map[*datastore.PodInfo]int, len(pods))
	if len(pods) == 0 {
		return scoreResults
	}

	// Score formula:
	//   base = inflightRequestWeight * onFlight + waitingRequestWeight * max(onFlight - running, 0)
	//
	//   - onFlight: router-tracked in-flight count, updated with zero delay.
	//     Acts as a proxy for current pod load and avoids the ~1 s engine-metrics
	//     poll lag. Weighted by inflightRequestWeight (1 by default).
	//   - max(onFlight - running, 0): estimates the number of requests that the
	//     router has dispatched but the engine has not yet started executing
	//     (i.e. likely queued inside the engine). Weighted by waitingRequestWeight
	//     (100 by default) to penalise pods whose queue is building up.
	//
	// The scores are normalised against the largest base, so only the ratio
	// between the two weights changes the result.
	baseScores := make([]float64, len(pods))
	maxScore := 0.0
	for i, info := range pods {
		// Estimate queued requests as max(onFlight - running, 0). running comes
		// from the last metrics scrape, so this over-counts on a pod that has
		// just received requests. A lower waitingRequestWeight lets that weigh less.
		onFlight := float64(info.GetOnFlightRequestNum())
		base := float64(l.inflightRequestWeight) * onFlight
		if l.waitingRequestWeight > 0 {
			running := info.GetRequestRunningNum()
			if running < 0 || math.IsNaN(running) || math.IsInf(running, 0) {
				// An unusable scrape must not affect normalization across Pods.
				running = 0
			}
			base += float64(l.waitingRequestWeight) * math.Max(onFlight-running, 0)
		}
		baseScores[i] = base
		if base > maxScore {
			maxScore = base
		}
	}

	// Normalise to [0, 100] against maxScore (truncate to int): when
	// maxScore > 0, the most-loaded pod gets 0 and a pod with base 0 gets 100;
	// when maxScore == 0, all pods get 100.
	for i, info := range pods {
		score := 100.0
		if maxScore > 0 {
			score = ((maxScore - baseScores[i]) / maxScore) * 100
		}
		scoreResults[info] = int(score)
	}

	return scoreResults
}
