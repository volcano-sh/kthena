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

package scheduler

import (
	"strings"
	"sync"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins"
)

var _ framework.ScheduleChain = &PluginChain{}

// PluginChain bundles the plugin instances one scheduling round uses.
type PluginChain struct {
	filters           []framework.FilterPlugin
	scores            []framework.WeightedScorePlugin
	preScheduleHooks  []framework.PreScheduleHook
	postScheduleHooks []framework.PostScheduleHook

	// builtFrom is the exact profile object this chain was built from;
	// nil means the global chain.
	builtFrom *aiv1alpha1.SchedulerProfile

	// A retired chain stays open until every request still using it has
	// finished (after RunPostHooks), then closes.
	inflight  atomic.Int64
	retired   atomic.Bool
	closeOnce sync.Once
}

// Filters returns the chain's filter plugins.
func (c *PluginChain) Filters() []framework.FilterPlugin { return c.filters }

// Scores returns the chain's score plugins with their weights.
func (c *PluginChain) Scores() []framework.WeightedScorePlugin { return c.scores }

// PreScheduleHooks returns the chain's pre-schedule hooks.
func (c *PluginChain) PreScheduleHooks() []framework.PreScheduleHook { return c.preScheduleHooks }

// PostScheduleHooks returns the chain's post-schedule hooks.
func (c *PluginChain) PostScheduleHooks() []framework.PostScheduleHook { return c.postScheduleHooks }

// Acquire marks a request as using the chain; pair it with Release.
func (c *PluginChain) Acquire() { c.inflight.Add(1) }

// Release marks a request done; the last release on a retired chain
// triggers the close.
func (c *PluginChain) Release() {
	if c.inflight.Add(-1) < 0 {
		c.inflight.Store(0)
	}
	c.tryClose()
}

// ownerName identifies the chain in logs; "global" when built from no profile.
func (c *PluginChain) ownerName() string {
	var key types.NamespacedName
	if c.builtFrom != nil {
		key = types.NamespacedName{Namespace: c.builtFrom.Namespace, Name: c.builtFrom.Name}
	}
	return plugins.OwnerName(key)
}

// retire marks the chain as replaced or deleted; it closes when the
// in-flight count drains to zero. Called after the chain is removed from
// the map (or never published), so no new Acquire can reach it.
func (c *PluginChain) retire() {
	c.retired.Store(true)
	klog.V(2).Infof("SchedulerPluginChain %s: retired with %d in-flight requests; close deferred until drain",
		c.ownerName(), c.inflight.Load())
	c.tryClose()
}

// tryClose closes the chain once it is retired and its in-flight count has
// drained to zero.
func (c *PluginChain) tryClose() {
	if c.retired.Load() && c.inflight.Load() == 0 {
		c.closeOnce.Do(c.close)
	}
}

// close runs only after the chain is retired and drained. Plugins without
// framework.PluginCloser hold nothing and are skipped.
func (c *PluginChain) close() {
	closeBuiltPlugins(c.ownerName(), c.filters, c.scores)
	klog.V(4).Infof("SchedulerPluginChain %s: closed (filters: %s, scores: %s)",
		c.ownerName(), pluginNames(c.filters), scorePluginNames(c.scores))
}

// getPreScheduleHooks returns the score plugins that also implement
// PreScheduleHook.
func getPreScheduleHooks(scorePlugins []framework.WeightedScorePlugin) []framework.PreScheduleHook {
	var hooks []framework.PreScheduleHook
	for _, scorePlugin := range scorePlugins {
		if hook, ok := scorePlugin.Plugin.(framework.PreScheduleHook); ok {
			hooks = append(hooks, hook)
		}
	}
	return hooks
}

func getPostScheduleHooks(scorePlugins []framework.WeightedScorePlugin) []framework.PostScheduleHook {
	var hooks []framework.PostScheduleHook
	for _, scorePlugin := range scorePlugins {
		if hook, ok := scorePlugin.Plugin.(framework.PostScheduleHook); ok {
			hooks = append(hooks, hook)
		}
	}
	return hooks
}

// closeBuiltPlugins releases the resources of constructed plugin instances
// (a closed chain, or a failed/discarded build whose instances were never
// served). Plugins without framework.PluginCloser hold nothing and are
// skipped; Close must be idempotent.
func closeBuiltPlugins(owner string, filters []framework.FilterPlugin, scores []framework.WeightedScorePlugin) {
	for _, f := range filters {
		if closer, ok := f.(framework.PluginCloser); ok {
			if err := closer.Close(); err != nil {
				klog.Warningf("SchedulerPluginChain %s: failed to close filter plugin %s: %v",
					owner, f.Name(), err)
			}
		}
	}
	for _, sc := range scores {
		if closer, ok := sc.Plugin.(framework.PluginCloser); ok {
			if err := closer.Close(); err != nil {
				klog.Warningf("SchedulerPluginChain %s: failed to close score plugin %s: %v",
					owner, sc.Plugin.Name(), err)
			}
		}
	}
}

func pluginNames(filters []framework.FilterPlugin) string {
	names := make([]string, 0, len(filters))
	for _, f := range filters {
		names = append(names, f.Name())
	}
	return strings.Join(names, ", ")
}

func scorePluginNames(scores []framework.WeightedScorePlugin) string {
	names := make([]string, 0, len(scores))
	for _, sc := range scores {
		names = append(names, sc.Plugin.Name())
	}
	return strings.Join(names, ", ")
}
