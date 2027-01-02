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

package framework

import (
	"context"

	"k8s.io/apimachinery/pkg/types"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
)

// Context stores information which maybe useful in Filter or Score plugins.
type Context struct {
	// RequestContext is the context of the client request. It is canceled when
	// the client disconnects, so that plugins stop the work they do for it.
	// A nil value is treated as context.Background().
	RequestContext context.Context

	// Model is the name the client sent, which selects the ModelRoute.
	Model  string
	Prompt *common.ChatMessage

	// SessionID is the session identifier extracted from the HTTP header configured
	// via the SESSION_BOOST_HEADER environment variable.
	SessionID string

	Hashes []uint64

	// ModelServer information for efficient PDGroup scheduling
	ModelServerName types.NamespacedName
	// UpstreamModel is the name the engine serves. It can differ from Model when
	// ModelServer.spec.model is set.
	UpstreamModel string
	PDGroup       *aiv1alpha1.PDGroup
	// 1. In PD Disaggregated mode, both DecodePods and PrefillPods are set.
	DecodePods  []*datastore.PodInfo
	PrefillPods []*datastore.PodInfo

	// 2. PD aggregated mode, BestPods is selected for inference.
	BestPods []*datastore.PodInfo

	// ServedBestPodIndex records, after a successful aggregated proxy, the
	// BestPods index of the pod that actually served the request. Negative
	// until a proxy attempt succeeds; set by the proxy retry loops so the
	// session sticky finalizer commits the real serving candidate.
	ServedBestPodIndex int
	// ServedPairIndex records, after a successful PD-disaggregated proxy, the
	// index of the PrefillPods/DecodePods pair that served the request.
	ServedPairIndex int

	// StickyPodName pins aggregated scheduling or the PD Decode Pod if it survives filters.
	StickyPodName string
	// StickyPrefillPodName completes the PD pair identified by StickyPodName.
	StickyPrefillPodName string

	// MetricsRecorder for recording scheduler plugin metrics
	MetricsRecorder *metrics.RequestMetricsRecorder

	// KVCacheBlockHashes holds the KV block hashes kvcache-aware computed for
	// the prompt once KVCacheBlockHashesComputed is set. PD scheduling scores
	// pods several times for one request, and the prompt is tokenized, or
	// rendered with its media, on the first call only. It is empty when the
	// prompt could not be tokenized.
	KVCacheBlockHashes         []uint64
	KVCacheBlockHashesComputed bool

	// ScheduleChain is the plugin chain this scheduling round uses; the
	// router resolves it (profile chain or global chain) before Schedule
	// and RunPostHooks reads it back. Must not be nil when Schedule runs.
	ScheduleChain ScheduleChain
}

// WeightedScorePlugin pairs a score plugin with the weight its chain
// configuration assigns it for aggregation.
type WeightedScorePlugin struct {
	Plugin ScorePlugin
	Weight int
}

// ScheduleChain is the request-scoped handle to the plugin chain in use.
type ScheduleChain interface {
	// Filters returns the chain's filter plugins.
	Filters() []FilterPlugin
	// Scores returns the chain's score plugins with their weights.
	Scores() []WeightedScorePlugin
	// PreScheduleHooks returns the chain's pre-schedule hooks.
	PreScheduleHooks() []PreScheduleHook
	// PostScheduleHooks returns the chain's post-schedule hooks.
	PostScheduleHooks() []PostScheduleHook
}

type ScorePlugin interface {
	Name() string
	// Score is a method that is used to rank pods that have passed the filter plugins.
	// Note each plugin should generate score for a pod within [0, 100]
	Score(ctx *Context, pods []*datastore.PodInfo) map[*datastore.PodInfo]int
}

type FilterPlugin interface {
	Name() string
	// Filter is a method that is used to filter valid pods that can be sent request to.
	Filter(ctx *Context, pods []*datastore.PodInfo) []*datastore.PodInfo
}

// PreScheduleHook is executed before the scoring round, once per schedule.
type PreScheduleHook interface {
	Name() string
	PreSchedule(ctx *Context)
}

// PostHook is an interface that is executed after the scheduling is complete.
type PostScheduleHook interface {
	Name() string
	PostSchedule(ctx *Context, index int)
}

// PluginCloser is implemented by plugins that hold per-chain resources
// (background workers, store callbacks). The PluginChainManager closes the plugins
// of replaced or deleted chains. Close must be idempotent.
type PluginCloser interface {
	Close() error
}
