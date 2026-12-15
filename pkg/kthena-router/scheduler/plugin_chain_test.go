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
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins"
)

func newTestProfile(name string, spec aiv1alpha1.SchedulerProfileSpec) *aiv1alpha1.SchedulerProfile {
	return &aiv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec:       spec,
	}
}

func newModelServerWithProfileRef(namespace, name, profile string) *aiv1alpha1.ModelServer {
	return &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: aiv1alpha1.ModelServerSpec{
			TrafficPolicy: &aiv1alpha1.TrafficPolicy{
				LoadBalancer: &aiv1alpha1.LoadBalancer{SchedulerProfile: &profile},
			},
		},
	}
}

func validProfile(name string) *aiv1alpha1.SchedulerProfile {
	return newTestProfile(name, aiv1alpha1.SchedulerProfileSpec{
		Plugins: aiv1alpha1.Plugins{
			Filter: []string{plugins.LeastRequestPluginName},
			Score:  []aiv1alpha1.PluginWithWeight{{Name: plugins.PrefixCachePluginName, Weight: 1}},
		},
	})
}

func failedProfile(name string) *aiv1alpha1.SchedulerProfile {
	return newTestProfile(name, aiv1alpha1.SchedulerProfileSpec{
		PluginConfig: []aiv1alpha1.PluginConfig{{Name: "no-such-plugin"}},
	})
}

// waitUntil polls cond until it holds or the deadline passes.
func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGetPreScheduleHooks(t *testing.T) {
	store := datastore.New()
	newScore := func(t *testing.T, name string) framework.WeightedScorePlugin {
		t.Helper()
		meta, ok := plugins.GetPlugin(name)
		require.True(t, ok)
		p, err := meta.NewScore(plugins.BuildContext{Store: store})
		require.NoError(t, err)
		return framework.WeightedScorePlugin{Plugin: p}
	}

	tests := []struct {
		name   string
		scores []framework.WeightedScorePlugin
		want   int
	}{
		{
			name:   "least-request score",
			scores: []framework.WeightedScorePlugin{newScore(t, plugins.LeastRequestPluginName)},
			want:   1,
		},
		{
			name:   "no least-request",
			scores: []framework.WeightedScorePlugin{newScore(t, plugins.GPUCacheUsagePluginName)},
			want:   0,
		},
		{name: "empty chain", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Only score plugins contribute pre-schedule hooks; filter-only
			// least-request (which reads the engine's waiting queue, not
			// on-flight) must not run one.
			assert.Len(t, getPreScheduleHooks(tt.scores), tt.want)
		})
	}
}

// testOwnedChain returns a chain built from a profile (not the global chain),
// so Release participates in the retire/drain lifecycle under test.
func testOwnedChain(scores []framework.WeightedScorePlugin, filters []framework.FilterPlugin) *PluginChain {
	return &PluginChain{
		filters:   filters,
		scores:    scores,
		builtFrom: newTestProfile("test", aiv1alpha1.SchedulerProfileSpec{}),
	}
}

// TestPluginChain_GlobalChainDrainsOnRetire verifies the global chain
// (builtFrom nil) participates in the retire/drain lifecycle too: a replaced
// global chain must stay open until its in-flight requests release it.
func TestPluginChain_GlobalChainDrainsOnRetire(t *testing.T) {
	spy := &closerSpy{}
	chain := &PluginChain{scores: []framework.WeightedScorePlugin{{Plugin: spy}}}

	chain.Acquire()
	chain.retire()
	assert.False(t, spy.closed.Load(), "must not close while requests are in flight")

	chain.Release()
	assert.True(t, spy.closed.Load(), "must close after the in-flight drain")
}

// TestPluginChain_CloseWaitsForInflightDrain verifies a replaced chain is
// closed only after every in-flight request released it.
func TestPluginChain_CloseWaitsForInflightDrain(t *testing.T) {
	spy := &closerSpy{}
	chain := testOwnedChain([]framework.WeightedScorePlugin{{Plugin: spy}}, nil)

	chain.Acquire()
	chain.retire()
	assert.False(t, spy.closed.Load(), "must not close while requests are in flight")

	chain.Release()
	assert.True(t, spy.closed.Load(), "must close after the in-flight drain")
	assert.EqualValues(t, 1, spy.closes.Load(), "close must run exactly once")
}

// TestPluginChain_CloseCoversFiltersAndReportsErrors verifies the close
// sweep visits filter plugins too and keeps going when a Close fails.
func TestPluginChain_CloseCoversFiltersAndReportsErrors(t *testing.T) {
	filterOK := &filterCloserSpy{}
	filterErr := &filterCloserSpy{err: errors.New("close failed")}
	scoreErr := &closerSpy{err: errors.New("close failed")}
	chain := testOwnedChain(
		[]framework.WeightedScorePlugin{{Plugin: scoreErr}},
		[]framework.FilterPlugin{filterOK, filterErr},
	)

	chain.Acquire()
	chain.retire()
	chain.Release()

	assert.EqualValues(t, 1, filterOK.closes.Load())
	assert.EqualValues(t, 1, filterErr.closes.Load())
	assert.EqualValues(t, 1, scoreErr.closes.Load())
}

// TestPluginChain_CloseExactlyOnce verifies the close ordering variants all
// converge to a single close, and double releases are harmless.
func TestPluginChain_CloseExactlyOnce(t *testing.T) {
	spy := &closerSpy{}
	chain := testOwnedChain([]framework.WeightedScorePlugin{{Plugin: spy}}, nil)

	// Drain-first ordering: released before retire.
	chain.Acquire()
	chain.Release()
	chain.retire()
	assert.True(t, spy.closed.Load())
	assert.EqualValues(t, 1, spy.closes.Load())

	// Extra releases must neither re-close nor underflow.
	chain.Release()
	chain.Release()
	assert.EqualValues(t, 1, spy.closes.Load())
}
