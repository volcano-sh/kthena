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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/testutil"
)

// TestTopNPodInfos tests the TopNPodInfos function
func TestTopNPodInfos(t *testing.T) {
	tests := []struct {
		name     string
		scores   map[*datastore.PodInfo]int
		n        int
		expected int
	}{
		{
			name:     "empty scores map returns empty slice",
			scores:   map[*datastore.PodInfo]int{},
			n:        1,
			expected: 0,
		},
		{
			name:     "nil scores map returns empty slice",
			scores:   nil,
			n:        1,
			expected: 0,
		},
		{
			name: "single pod with n=1",
			scores: map[*datastore.PodInfo]int{
				createTestPodInfo("pod1"): 100,
			},
			n:        1,
			expected: 1,
		},
		{
			name: "multiple pods with n greater than available",
			scores: map[*datastore.PodInfo]int{
				createTestPodInfo("pod1"): 100,
				createTestPodInfo("pod2"): 50,
			},
			n:        5,
			expected: 2,
		},
		{
			name: "multiple pods returns top n by score",
			scores: map[*datastore.PodInfo]int{
				createTestPodInfo("pod1"): 100,
				createTestPodInfo("pod2"): 50,
				createTestPodInfo("pod3"): 75,
			},
			n:        2,
			expected: 2,
		},
		{
			name: "n=0 returns empty slice",
			scores: map[*datastore.PodInfo]int{
				createTestPodInfo("pod1"): 100,
			},
			n:        0,
			expected: 0,
		},
		{
			name: "negative n returns empty slice",
			scores: map[*datastore.PodInfo]int{
				createTestPodInfo("pod1"): 100,
			},
			n:        -1,
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := TopNPodInfos(tt.scores, tt.n)
			// Callers branch on BestPods != nil, so an empty result must not be nil
			assert.NotNil(t, result)
			assert.Equal(t, tt.expected, len(result))
		})
	}
}

// TestTopNPodInfosOrdering verifies that TopNPodInfos returns pods in descending score order
func TestTopNPodInfosOrdering(t *testing.T) {
	pod1 := createTestPodInfo("pod1")
	pod2 := createTestPodInfo("pod2")
	pod3 := createTestPodInfo("pod3")

	scores := map[*datastore.PodInfo]int{
		pod1: 50,
		pod2: 100,
		pod3: 75,
	}

	result := TopNPodInfos(scores, 3)

	require.Equal(t, 3, len(result))
	// Verify ordering: highest score first
	assert.Equal(t, "pod2", result[0].Pod.Name)
	assert.Equal(t, "pod3", result[1].Pod.Name)
	assert.Equal(t, "pod1", result[2].Pod.Name)
}

// TestSchedulePDGroup uses table-driven tests to validate PD scheduling behavior.
// It covers both graceful degradation (no prefill pods) and the happy path (valid prefill pod).
func TestSchedulePDGroup(t *testing.T) {
	tests := []struct {
		name                   string
		includePrefillPod      bool
		wantErr                bool
		expectedDecodePodCount int
		expectedPrefillCount   int
		expectPrefillNil       bool
		expectedPrefillPodName string
	}{
		{
			name:              "empty prefill scores returns error",
			includePrefillPod: false,
			wantErr:           true,
		},
		{
			name:                   "valid prefill pod selected - happy path",
			includePrefillPod:      true,
			expectedDecodePodCount: 1,
			expectedPrefillCount:   1,
			expectPrefillNil:       false,
			expectedPrefillPodName: "prefill-pod-0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a mock store
			store := datastore.New()

			// Create model server with PDGroup configuration
			modelServer := &aiv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-model-server",
					Namespace: "default",
				},
				Spec: aiv1alpha1.ModelServerSpec{
					WorkloadSelector: &aiv1alpha1.WorkloadSelector{
						PDGroup: &aiv1alpha1.PDGroup{
							GroupKey:      "pd-group",
							DecodeLabels:  map[string]string{"role": "decode"},
							PrefillLabels: map[string]string{"role": "prefill"},
						},
					},
				},
			}

			// Add model server to store
			modelServerName := types.NamespacedName{Namespace: "default", Name: "test-model-server"}
			err := store.AddOrUpdateModelServer(modelServer, nil)
			require.NoError(t, err)

			// Add decode pod
			decodePod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "decode-pod-0",
					Namespace: "default",
					Labels: map[string]string{
						"pd-group": "group-1",
						"role":     "decode",
					},
				},
				Status: corev1.PodStatus{
					PodIP: "10.0.0.1",
				},
			}
			err = store.AddOrUpdatePod(decodePod, []*aiv1alpha1.ModelServer{modelServer})
			require.NoError(t, err)

			// Conditionally add prefill pod
			if tt.includePrefillPod {
				prefillPod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "prefill-pod-0",
						Namespace: "default",
						Labels: map[string]string{
							"pd-group": "group-1",
							"role":     "prefill",
						},
					},
					Status: corev1.PodStatus{
						PodIP: "10.0.0.2",
					},
				}
				err = store.AddOrUpdatePod(prefillPod, []*aiv1alpha1.ModelServer{modelServer})
				require.NoError(t, err)
			}

			// Create scheduler with minimal configuration
			sched := NewScheduler(store)
			scheduler := sched.(*SchedulerImpl)

			// Create scheduling context with PDGroup enabled
			ctx := &framework.Context{
				Prompt:          &common.ChatMessage{},
				ModelServerName: modelServerName,
				ScheduleChain:   newDefaultTestChain(t, store),
				PDGroup: &aiv1alpha1.PDGroup{
					GroupKey:      "pd-group",
					DecodeLabels:  map[string]string{"role": "decode"},
					PrefillLabels: map[string]string{"role": "prefill"},
				},
			}

			// Get pods for scheduling
			pods, err := store.GetPodsByModelServer(modelServerName)
			require.NoError(t, err)

			err = scheduler.Schedule(ctx, pods)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			// Verify decode pod count
			require.Len(t, ctx.DecodePods, tt.expectedDecodePodCount, "unexpected decode pod count")

			// Verify prefill pod count
			require.Len(t, ctx.PrefillPods, tt.expectedPrefillCount, "unexpected prefill pod count")

			// Verify prefill pod nil/non-nil status
			if tt.expectPrefillNil {
				assert.Nil(t, ctx.PrefillPods[0], "expected nil prefill pod for graceful degradation")
			} else {
				require.NotNil(t, ctx.PrefillPods[0], "expected non-nil prefill pod")
				assert.Equal(t, tt.expectedPrefillPodName, ctx.PrefillPods[0].Pod.Name, "unexpected prefill pod name")
			}
		})
	}
}

func TestSchedulePDGroupStickyPair(t *testing.T) {
	type stickyCase struct {
		name                string
		stickyDecode        string
		stickyPrefill       string
		overloadDecode      string // RequestWaitingNum above filter threshold
		overloadPrefill     string
		deletePrefill       string // remove from store before Schedule
		updatePods          bool   // update the sticky pair from another goroutine during Schedule
		wantDecode          string
		wantPrefill         string
		wantStickyCleared   bool
		wantSingleCandidate bool
	}

	tests := []stickyCase{
		{
			name:                "complete sticky pair pins and skips score",
			stickyDecode:        "decode-b",
			stickyPrefill:       "prefill-b",
			wantDecode:          "decode-b",
			wantPrefill:         "prefill-b",
			wantSingleCandidate: true,
		},
		{
			name:                "complete sticky pair pins while the pods are updated",
			stickyDecode:        "decode-b",
			stickyPrefill:       "prefill-b",
			updatePods:          true,
			wantDecode:          "decode-b",
			wantPrefill:         "prefill-b",
			wantSingleCandidate: true,
		},
		{
			name:              "sticky decode only still selectable does not prefer half pair",
			stickyDecode:      "decode-b",
			stickyPrefill:     "prefill-b",
			overloadPrefill:   "prefill-b",
			wantDecode:        "decode-a",
			wantPrefill:       "prefill-a",
			wantStickyCleared: true,
		},
		{
			name:              "sticky prefill only still selectable does not prefer half pair",
			stickyDecode:      "decode-b",
			stickyPrefill:     "prefill-b",
			overloadDecode:    "decode-b",
			wantDecode:        "decode-a",
			wantPrefill:       "prefill-a",
			wantStickyCleared: true,
		},
		{
			name:              "sticky prefill deleted clears pin and scores remaining pair",
			stickyDecode:      "decode-b",
			stickyPrefill:     "prefill-b",
			deletePrefill:     "prefill-b",
			wantDecode:        "decode-a",
			wantPrefill:       "prefill-a",
			wantStickyCleared: true,
		},
		{
			name:              "only sticky decode name is ignored for PD pin",
			stickyDecode:      "decode-b",
			wantDecode:        "",
			wantPrefill:       "",
			wantStickyCleared: false, // PD sticky block not entered
		},
		{
			name:              "only sticky prefill name is ignored for PD pin",
			stickyPrefill:     "prefill-b",
			wantDecode:        "",
			wantPrefill:       "",
			wantStickyCleared: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := datastore.New()
			modelServerName := types.NamespacedName{Namespace: "default", Name: "test-model-server"}
			modelServer := &aiv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: modelServerName.Name, Namespace: modelServerName.Namespace},
				Spec: aiv1alpha1.ModelServerSpec{
					WorkloadSelector: &aiv1alpha1.WorkloadSelector{
						PDGroup: &aiv1alpha1.PDGroup{
							GroupKey:      "pd-group",
							DecodeLabels:  map[string]string{"role": "decode"},
							PrefillLabels: map[string]string{"role": "prefill"},
						},
					},
				},
			}
			require.NoError(t, store.AddOrUpdateModelServer(modelServer, nil))

			for _, pod := range []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "decode-a", Namespace: "default",
						Labels: map[string]string{"pd-group": "group-a", "role": "decode"}},
					Status: corev1.PodStatus{PodIP: "10.0.0.1"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "prefill-a", Namespace: "default",
						Labels: map[string]string{"pd-group": "group-a", "role": "prefill"}},
					Status: corev1.PodStatus{PodIP: "10.0.0.2"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "decode-b", Namespace: "default",
						Labels: map[string]string{"pd-group": "group-b", "role": "decode"}},
					Status: corev1.PodStatus{PodIP: "10.0.0.3"},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "prefill-b", Namespace: "default",
						Labels: map[string]string{"pd-group": "group-b", "role": "prefill"}},
					Status: corev1.PodStatus{PodIP: "10.0.0.4"},
				},
			} {
				require.NoError(t, store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{modelServer}))
			}

			if tt.deletePrefill != "" {
				require.NoError(t, store.DeletePod(types.NamespacedName{
					Namespace: "default", Name: tt.deletePrefill,
				}))
			}

			pods, err := store.GetPodsByModelServer(modelServerName)
			require.NoError(t, err)
			for _, pod := range pods {
				if pod.Pod == nil {
					continue
				}
				if pod.Pod.Name == tt.overloadDecode || pod.Pod.Name == tt.overloadPrefill {
					pod.RequestWaitingNum = 20
				}
			}

			sched := NewScheduler(store)
			scheduler := sched.(*SchedulerImpl)
			if tt.updatePods {
				scheduler = schedulerWithoutFilters(store)
			}
			ctx := &framework.Context{
				Prompt:               &common.ChatMessage{},
				ModelServerName:      modelServerName,
				ScheduleChain:        newDefaultTestChain(t, store),
				PDGroup:              modelServer.Spec.WorkloadSelector.PDGroup,
				StickyPodName:        tt.stickyDecode,
				StickyPrefillPodName: tt.stickyPrefill,
			}
			if tt.updatePods {
				// Empty chain: no filters, so the concurrent update lands
				// before the sticky read instead of being ordered by one.
				ctx.ScheduleChain = &PluginChain{}
			}
			if tt.updatePods {
				wait := updatePodsConcurrently(podsByName(pods, tt.stickyDecode, tt.stickyPrefill)...)
				err = scheduler.Schedule(ctx, pods)
				wait()
			} else {
				err = scheduler.Schedule(ctx, pods)
			}
			require.NoError(t, err)
			require.NotEmpty(t, ctx.DecodePods)
			require.NotEmpty(t, ctx.PrefillPods)
			require.NotNil(t, ctx.DecodePods[0].Pod)
			require.NotNil(t, ctx.PrefillPods[0].Pod)

			if tt.wantSingleCandidate {
				require.Len(t, ctx.DecodePods, 1)
				require.Len(t, ctx.PrefillPods, 1)
			}
			if tt.wantDecode != "" {
				require.Equal(t, tt.wantDecode, ctx.DecodePods[0].Pod.Name)
				require.Equal(t, tt.wantPrefill, ctx.PrefillPods[0].Pod.Name)
			} else {
				// Incomplete sticky hint must not early-return a single pinned pair.
				// Both groups remain valid, so normal scoring should keep both candidates.
				require.GreaterOrEqual(t, len(ctx.DecodePods), 2,
					"incomplete sticky hint must not pin; expect normal topN candidates")
				require.Equal(t, tt.stickyDecode, ctx.StickyPodName)
				require.Equal(t, tt.stickyPrefill, ctx.StickyPrefillPodName)
			}
			if tt.wantStickyCleared {
				require.Empty(t, ctx.StickyPodName)
				require.Empty(t, ctx.StickyPrefillPodName)
			}
		})
	}
}

// TestScheduleStickyPod tests that non-PD scheduling pins the sticky pod. With
// updatePods, another goroutine updates the sticky pod during Schedule, so that
// -race fails if the sticky check reads PodInfo.Pod without the PodInfo lock.
func TestScheduleStickyPod(t *testing.T) {
	tests := []struct {
		name       string
		updatePods bool
	}{
		{name: "sticky pod pins and skips score"},
		{name: "sticky pod pins while the pods are updated", updatePods: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pods := []*datastore.PodInfo{
				testutil.PodInfoWithEngine("pod-a", "default", "10.0.0.1", ""),
				testutil.PodInfoWithEngine("pod-b", "default", "10.0.0.2", ""),
			}
			store := datastore.New()
			sched := NewScheduler(store)
			scheduler := sched.(*SchedulerImpl)
			chain := newDefaultTestChain(t, store)
			if tt.updatePods {
				scheduler = schedulerWithoutFilters(store)
				// Empty chain: no filters, so the concurrent update lands
				// before the sticky read instead of being ordered by one.
				chain = &PluginChain{}
			}
			ctx := &framework.Context{
				Prompt:          &common.ChatMessage{},
				ModelServerName: types.NamespacedName{Namespace: "default", Name: "test"},
				ScheduleChain:   chain,
				StickyPodName:   "pod-b",
			}

			var err error
			if tt.updatePods {
				wait := updatePodsConcurrently(pods[1])
				err = scheduler.Schedule(ctx, pods)
				wait()
			} else {
				err = scheduler.Schedule(ctx, pods)
			}
			require.NoError(t, err)
			require.Len(t, ctx.BestPods, 1)
			require.Equal(t, "pod-b", ctx.BestPods[0].GetPod().Name)
		})
	}
}

// newDefaultTestChain builds the default global plugin chain, the same one
// the router builds when no scheduler section is configured.
func newDefaultTestChain(t testing.TB, store datastore.Store) *PluginChain {
	t.Helper()
	m, err := NewPluginChainManager(store, nil)
	require.NoError(t, err)
	return m.globalChain
}

// testScheduleChain is a minimal ScheduleChain backed by explicit plugin lists.
type testScheduleChain struct {
	filters []framework.FilterPlugin
	scores  []framework.WeightedScorePlugin
}

func (c *testScheduleChain) Filters() []framework.FilterPlugin { return c.filters }

func (c *testScheduleChain) Scores() []framework.WeightedScorePlugin { return c.scores }

func (c *testScheduleChain) PreScheduleHooks() []framework.PreScheduleHook { return nil }

func (c *testScheduleChain) PostScheduleHooks() []framework.PostScheduleHook { return nil }

// schedulerWithoutFilters returns a scheduler with no filter plugins. The
// filter plugins take the PodInfo lock just before the sticky check, which
// orders a concurrent update before the read and hides a missing lock from
// -race. Pair it with an empty ScheduleChain on the context.
func schedulerWithoutFilters(store datastore.Store) *SchedulerImpl {
	return &SchedulerImpl{store: store}
}

// updatePodsConcurrently updates each pod's Pod object from another goroutine,
// as the ModelServer controller does when a pod changes. Call the returned
// function after Schedule to wait for the update.
func updatePodsConcurrently(pods ...*datastore.PodInfo) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, pod := range pods {
			pod.UpdatePod(pod.GetPod().DeepCopy(), pod.GetEngine(), pod.GetModelServers())
		}
	}()
	return func() { <-done }
}

// podsByName returns the pods with the given names, in that order.
func podsByName(pods []*datastore.PodInfo, names ...string) []*datastore.PodInfo {
	var found []*datastore.PodInfo
	for _, name := range names {
		for _, pod := range pods {
			if pod.GetPodNamespacedName().Name == name {
				found = append(found, pod)
			}
		}
	}
	return found
}

// TestScheduleNonPDGroupWithEmptyScores tests non-PD scheduling with empty scores
func TestScheduleNonPDGroupWithEmptyScores(t *testing.T) {
	store := datastore.New()
	sched := NewScheduler(store)
	scheduler := sched.(*SchedulerImpl)

	ctx := &framework.Context{
		Prompt:          &common.ChatMessage{},
		ModelServerName: types.NamespacedName{Namespace: "default", Name: "test"},
		ScheduleChain:   newDefaultTestChain(t, store),
		PDGroup:         nil, // Non-PD scheduling
	}

	// Empty pods slice
	pods := []*datastore.PodInfo{}

	// This will return an error from filter plugins (all filtered out)
	// but should not panic
	assert.NotPanics(t, func() {
		_ = scheduler.Schedule(ctx, pods)
	})
}

// TestRunScorePluginsEdgeCases uses table-driven tests to validate RunScorePlugins
// handles empty and nil pods gracefully without panicking.
func TestRunScorePluginsEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		pods []*datastore.PodInfo
	}{
		{
			name: "empty pods slice",
			pods: []*datastore.PodInfo{},
		},
		{
			name: "nil pods slice",
			pods: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheduler := &SchedulerImpl{store: datastore.New()}

			ctx := &framework.Context{
				Prompt:          &common.ChatMessage{},
				ModelServerName: types.NamespacedName{Namespace: "default", Name: "test"},
			}

			// Should return empty map without panic
			result := scheduler.RunScorePlugins(nil, tt.pods, ctx)
			assert.NotNil(t, result)
			assert.Equal(t, 0, len(result))
		})
	}
}

// partialScorer returns only the scores it holds, like kvcache-aware does:
// nil on a cold cache, and only the pods with cache hits otherwise.
type partialScorer struct {
	scores map[*datastore.PodInfo]int
}

func (p *partialScorer) Name() string { return "partial-scorer" }

func (p *partialScorer) Score(_ *framework.Context, _ []*datastore.PodInfo) map[*datastore.PodInfo]int {
	return p.scores
}

// TestRunScorePluginsKeepsUnscoredPods checks that a pod unscored by every plugin remains a candidate with score 0.
func TestRunScorePluginsKeepsUnscoredPods(t *testing.T) {
	podA := createTestPodInfo("pod-a")
	podB := createTestPodInfo("pod-b")
	filteredOut := createTestPodInfo("pod-filtered-out")
	pods := []*datastore.PodInfo{podA, podB}

	tests := []struct {
		name     string
		plugins  []framework.WeightedScorePlugin
		expected map[*datastore.PodInfo]int
	}{
		{
			name:     "no score plugins",
			plugins:  nil,
			expected: map[*datastore.PodInfo]int{podA: 0, podB: 0},
		},
		{
			name:     "plugin returns nil",
			plugins:  []framework.WeightedScorePlugin{{Plugin: &partialScorer{}, Weight: 1}},
			expected: map[*datastore.PodInfo]int{podA: 0, podB: 0},
		},
		{
			name: "plugin scores one pod",
			plugins: []framework.WeightedScorePlugin{{
				Plugin: &partialScorer{scores: map[*datastore.PodInfo]int{podA: 100}},
				Weight: 2,
			}},
			expected: map[*datastore.PodInfo]int{podA: 200, podB: 0},
		},
		{
			name: "plugin scores a pod that is not a candidate",
			plugins: []framework.WeightedScorePlugin{{
				Plugin: &partialScorer{scores: map[*datastore.PodInfo]int{podA: 100, filteredOut: 100}},
				Weight: 1,
			}},
			expected: map[*datastore.PodInfo]int{podA: 100, podB: 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheduler := &SchedulerImpl{store: datastore.New()}
			ctx := &framework.Context{
				Prompt:          &common.ChatMessage{},
				ModelServerName: types.NamespacedName{Namespace: "default", Name: "test"},
			}

			assert.Equal(t, tt.expected, scheduler.RunScorePlugins(tt.plugins, pods, ctx))
		})
	}
}

// TestScheduleWhenScorePluginReturnsNoScores checks that Schedule still picks
// the filtered pods when the only score plugin returns nothing.
func TestScheduleWhenScorePluginReturnsNoScores(t *testing.T) {
	podA := createTestPodInfo("pod-a")
	podB := createTestPodInfo("pod-b")

	scheduler := &SchedulerImpl{store: datastore.New()}
	chain := &PluginChain{scores: []framework.WeightedScorePlugin{{Plugin: &partialScorer{}, Weight: 1}}}
	ctx := &framework.Context{
		Prompt:          &common.ChatMessage{Text: "hello"},
		Model:           "test-model",
		ModelServerName: types.NamespacedName{Namespace: "default", Name: "test"},
		ScheduleChain:   chain,
	}

	require.NoError(t, scheduler.Schedule(ctx, []*datastore.PodInfo{podA, podB}))
	assert.ElementsMatch(t, []*datastore.PodInfo{podA, podB}, ctx.BestPods)
}

// Helper function to create test PodInfo
func createTestPodInfo(name string) *datastore.PodInfo {
	return &datastore.PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Status: corev1.PodStatus{
				PodIP: "10.0.0.1",
			},
		},
	}
}

func TestPDSchedulerFiltersOverloadedDecodePod(t *testing.T) {
	store := datastore.New()
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Name: "test-model-server", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				PDGroup: &aiv1alpha1.PDGroup{
					GroupKey:      "pd-group",
					DecodeLabels:  map[string]string{"role": "decode"},
					PrefillLabels: map[string]string{"role": "prefill"},
				},
			},
		},
	}
	modelServerName := types.NamespacedName{Namespace: "default", Name: "test-model-server"}
	require.NoError(t, store.AddOrUpdateModelServer(modelServer, nil))

	decodePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "decode-pod-0", Namespace: "default", Labels: map[string]string{
			"pd-group": "group-1", "role": "decode",
		}},
		Status: corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	prefillPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "prefill-pod-0", Namespace: "default", Labels: map[string]string{
			"pd-group": "group-1", "role": "prefill",
		}},
		Status: corev1.PodStatus{PodIP: "10.0.0.2"},
	}
	require.NoError(t, store.AddOrUpdatePod(decodePod, []*aiv1alpha1.ModelServer{modelServer}))
	require.NoError(t, store.AddOrUpdatePod(prefillPod, []*aiv1alpha1.ModelServer{modelServer}))

	pods, err := store.GetPodsByModelServer(modelServerName)
	require.NoError(t, err)
	for _, pod := range pods {
		if pod.Pod.Name == "decode-pod-0" {
			pod.RequestWaitingNum = 20
		}
	}

	ctx := &framework.Context{
		Prompt:          &common.ChatMessage{},
		ModelServerName: modelServerName,
		ScheduleChain:   newDefaultTestChain(t, store),
		PDGroup:         modelServer.Spec.WorkloadSelector.PDGroup,
	}

	// Expected behavior: the only decode pod exceeds the default threshold of
	// 10 and must be filtered out before PD pairing.
	sched := NewScheduler(store)
	err = sched.Schedule(ctx, pods)
	require.Error(t, err)
}

// BenchmarkRunScorePlugins measures the scoring loop at default verbosity
func BenchmarkRunScorePlugins(b *testing.B) {
	store := datastore.New()
	m, err := NewPluginChainManager(store, nil)
	if err != nil {
		b.Fatal(err)
	}
	scheduler := &SchedulerImpl{store: store}
	for _, podCount := range []int{8, 32} {
		b.Run(fmt.Sprintf("pods=%d", podCount), func(b *testing.B) {
			pods := make([]*datastore.PodInfo, podCount)
			for i := range pods {
				pods[i] = createTestPodInfo(fmt.Sprintf("pod-%d", i))
				pods[i].TTFT = float64(10 + i)
				pods[i].TPOT = float64(20 + i)
			}
			ctx := &framework.Context{
				Model:  "model",
				Prompt: &common.ChatMessage{Text: strings.Repeat("token ", 128)},
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = scheduler.RunScorePlugins(m.globalChain.scores, pods, ctx)
			}
		})
	}
}

// Helper function to build a scored pod map
func benchScores(n int) map[*datastore.PodInfo]int {
	m := make(map[*datastore.PodInfo]int, n)
	for i := 0; i < n; i++ {
		p := &datastore.PodInfo{Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), Namespace: "default"},
		}}
		m[p] = (i * 7) % 101
	}
	return m
}

// BenchmarkTopNPodInfos measures top-N selection at the pod counts and topN values the scheduler uses.
func BenchmarkTopNPodInfos(b *testing.B) {
	for _, pods := range []int{8, 32, 128} {
		for _, n := range []int{1, 5} {
			b.Run(fmt.Sprintf("pods=%d/topN=%d", pods, n), func(b *testing.B) {
				m := benchScores(pods)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_ = TopNPodInfos(m, n)
				}
			})
		}
	}
}

// countingPlugin counts Filter/Score invocations to verify how often the PD
// scheduling loop re-scores the same prefill set.
type countingPlugin struct {
	filterCalls atomic.Int64
	scoreCalls  atomic.Int64
}

func (c *countingPlugin) Name() string { return "counting" }

func (c *countingPlugin) Filter(ctx *framework.Context, pods []*datastore.PodInfo) []*datastore.PodInfo {
	c.filterCalls.Add(1)
	return pods
}

func (c *countingPlugin) Score(ctx *framework.Context, pods []*datastore.PodInfo) map[*datastore.PodInfo]int {
	c.scoreCalls.Add(1)
	res := make(map[*datastore.PodInfo]int, len(pods))
	for _, p := range pods {
		res[p] = 0
	}
	return res
}

// setupPDStore builds a 1P x 5D deployment where every decode shares one PD
// group, so the PD scheduling loop sees repeated prefill sets.
func setupPDStore(tb testing.TB) (datastore.Store, types.NamespacedName) {
	return setupPDStoreWithPrefills(tb, 1)
}

// setupPDStoreWithPrefills builds an nP x 5D deployment in one PD group.
func setupPDStoreWithPrefills(tb testing.TB, prefillCount int) (datastore.Store, types.NamespacedName) {
	store := datastore.New()
	modelServer := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Name: "pd-model", Namespace: "default"},
		Spec: aiv1alpha1.ModelServerSpec{
			WorkloadSelector: &aiv1alpha1.WorkloadSelector{
				PDGroup: &aiv1alpha1.PDGroup{
					GroupKey:      "pd-group",
					DecodeLabels:  map[string]string{"role": "decode"},
					PrefillLabels: map[string]string{"role": "prefill"},
				},
			},
		},
	}
	modelServerName := types.NamespacedName{Namespace: "default", Name: "pd-model"}
	if err := store.AddOrUpdateModelServer(modelServer, nil); err != nil {
		tb.Fatal(err)
	}

	addPod := func(name, role string) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels:    map[string]string{"pd-group": "group-1", "role": role},
			},
			Status: corev1.PodStatus{PodIP: fmt.Sprintf("10.0.0.%d", len(name)%250+1)},
		}
		if err := store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{modelServer}); err != nil {
			tb.Fatal(err)
		}
	}
	for i := 0; i < prefillCount; i++ {
		addPod(fmt.Sprintf("prefill-pod-%d", i), "prefill")
	}
	for i := 0; i < 5; i++ {
		addPod(fmt.Sprintf("decode-pod-%d", i), "decode")
	}
	return store, modelServerName
}

// TestPDScheduleRepeatedGroupCallsFilterScoreOnce verifies that decodes in the
// same PD group share one prefill filter/score pass instead of re-scoring the
// identical prefill set per decode candidate.
func TestPDScheduleRepeatedGroupCallsFilterScoreOnce(t *testing.T) {
	store, modelServerName := setupPDStore(t)
	scheduler := NewScheduler(store)
	counter := &countingPlugin{}

	ctx := &framework.Context{
		Prompt:          &common.ChatMessage{},
		ModelServerName: modelServerName,
		PDGroup: &aiv1alpha1.PDGroup{
			GroupKey:      "pd-group",
			DecodeLabels:  map[string]string{"role": "decode"},
			PrefillLabels: map[string]string{"role": "prefill"},
		},
		ScheduleChain: &testScheduleChain{
			filters: []framework.FilterPlugin{counter},
			scores:  []framework.WeightedScorePlugin{{Plugin: counter, Weight: 1}},
		},
	}
	if err := scheduler.Schedule(ctx, nil); err != nil {
		t.Fatalf("Schedule failed: %v", err)
	}

	// 4 decode candidates, all in one group: prefill must be filtered/scored once.
	if got := counter.filterCalls.Load(); got != 2 {
		t.Fatalf("filter calls = %d, want 2 (decode once + shared prefill once)", got)
	}
	if got := counter.scoreCalls.Load(); got != 2 {
		t.Fatalf("score calls = %d, want 2 (decode once + shared prefill once)", got)
	}
	if len(ctx.DecodePods) != 5 || len(ctx.PrefillPods) != 5 {
		t.Fatalf("pairs = %d/%d, want 5/5", len(ctx.DecodePods), len(ctx.PrefillPods))
	}
	for i, prefill := range ctx.PrefillPods {
		if prefill.GetPodNamespacedName().Name != "prefill-pod-0" {
			t.Fatalf("pair %d prefill = %v, want prefill-pod-0", i, prefill.GetPodNamespacedName())
		}
	}
}

// BenchmarkSchedulePDSameGroup measures one PD group shared by all topN decodes.
// prefills=3 also exercises the per-decode rotation.
func BenchmarkSchedulePDSameGroup(b *testing.B) {
	for _, prefills := range []int{1, 3} {
		b.Run(fmt.Sprintf("prefills=%d", prefills), func(b *testing.B) {
			store, modelServerName := setupPDStoreWithPrefills(b, prefills)
			scheduler := NewScheduler(store)
			ctx := &framework.Context{
				Prompt:          &common.ChatMessage{},
				ModelServerName: modelServerName,
				PDGroup: &aiv1alpha1.PDGroup{
					GroupKey:      "pd-group",
					DecodeLabels:  map[string]string{"role": "decode"},
					PrefillLabels: map[string]string{"role": "prefill"},
				},
				ScheduleChain: newDefaultTestChain(b, store),
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := scheduler.Schedule(ctx, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// fixedScorePlugin returns deterministic scores and counts plugin calls.
type fixedScorePlugin struct {
	filterCalls atomic.Int64
	scoreCalls  atomic.Int64
	scores      map[string]int
}

func (p *fixedScorePlugin) Name() string { return "fixed-score" }

func (p *fixedScorePlugin) Filter(ctx *framework.Context, pods []*datastore.PodInfo) []*datastore.PodInfo {
	p.filterCalls.Add(1)
	return pods
}

func (p *fixedScorePlugin) Score(ctx *framework.Context, pods []*datastore.PodInfo) map[*datastore.PodInfo]int {
	p.scoreCalls.Add(1)
	res := make(map[*datastore.PodInfo]int, len(pods))
	for _, pod := range pods {
		res[pod] = p.scores[pod.GetPodNamespacedName().Name]
	}
	return res
}

// TestPDScheduleRepeatedGroupRotatesPrefills verifies same-group decodes take
// successive ranked prefills, starting with the best one.
func TestPDScheduleRepeatedGroupRotatesPrefills(t *testing.T) {
	store, modelServerName := setupPDStoreWithPrefills(t, 3)
	scheduler := NewScheduler(store)
	plugin := &fixedScorePlugin{scores: map[string]int{
		"prefill-pod-0": 100,
		"prefill-pod-1": 50,
		"prefill-pod-2": 10,
	}}

	ctx := &framework.Context{
		Prompt:          &common.ChatMessage{},
		ModelServerName: modelServerName,
		PDGroup: &aiv1alpha1.PDGroup{
			GroupKey:      "pd-group",
			DecodeLabels:  map[string]string{"role": "decode"},
			PrefillLabels: map[string]string{"role": "prefill"},
		},
		ScheduleChain: &testScheduleChain{
			filters: []framework.FilterPlugin{plugin},
			scores:  []framework.WeightedScorePlugin{{Plugin: plugin, Weight: 1}},
		},
	}
	require.NoError(t, scheduler.Schedule(ctx, nil))
	require.Len(t, ctx.DecodePods, 5)
	require.Len(t, ctx.PrefillPods, 5)

	// One decode pass + one shared prefill pass.
	require.Equal(t, int64(2), plugin.filterCalls.Load())
	require.Equal(t, int64(2), plugin.scoreCalls.Load())

	// Ranked order is fixed by the scores; decodes rotate through it.
	want := []string{"prefill-pod-0", "prefill-pod-1", "prefill-pod-2", "prefill-pod-0", "prefill-pod-1"}
	for i, pod := range ctx.PrefillPods {
		require.Equal(t, want[i], pod.GetPodNamespacedName().Name, "pair %d prefill", i)
	}
}

// TestPDScheduleRepeatedGroupPrefillDiversity runs 3P5D with default plugins
// many times: no schedule may pin every retry pair to one prefill.
func TestPDScheduleRepeatedGroupPrefillDiversity(t *testing.T) {
	store, modelServerName := setupPDStoreWithPrefills(t, 3)
	scheduler := NewScheduler(store)
	ctx := &framework.Context{
		Prompt:          &common.ChatMessage{},
		ModelServerName: modelServerName,
		PDGroup: &aiv1alpha1.PDGroup{
			GroupKey:      "pd-group",
			DecodeLabels:  map[string]string{"role": "decode"},
			PrefillLabels: map[string]string{"role": "prefill"},
		},
		ScheduleChain: newDefaultTestChain(t, store),
	}
	for i := 0; i < 1000; i++ {
		require.NoError(t, scheduler.Schedule(ctx, nil))
		seen := map[string]struct{}{}
		for _, pod := range ctx.PrefillPods {
			seen[pod.GetPodNamespacedName().Name] = struct{}{}
		}
		require.Greater(t, len(seen), 1, "run %d: every retry pair pinned one prefill", i)
	}
}
