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

package datastore

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

// slowPodInspector blocks the metrics scrape of the pods named in slow until
// release is closed, as a TensorRT-LLM engine does for at least 2 s.
func slowPodInspector(slow sets.Set[string], release <-chan struct{}) *fakePodRuntimeInspector {
	return &fakePodRuntimeInspector{
		metricsFn: func(_ string, pod *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
			if slow.Has(pod.Name) {
				<-release
			}
			return map[string]float64{utils.RequestRunningNum: 1}, map[string]*dto.Histogram{}
		},
		modelsFn: func(_ string, _ *corev1.Pod, _ uint32) ([]string, error) {
			return []string{"base-model"}, nil
		},
	}
}

func readyTestPod(name string) *corev1.Pod {
	pod := createTestPod("default", name)
	pod.Status.PodIP = "10.0.0.1"
	return pod
}

func TestAddOrUpdatePodDoesNotWaitForFirstScrape(t *testing.T) {
	tests := []struct {
		name string
		pods int
	}{
		{name: "one pod", pods: 1},
		{name: "several pods of one ModelServer", pods: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			names := sets.New[string]()
			for i := range tt.pods {
				names.Insert(fmt.Sprintf("pod-%d", i))
			}
			release := make(chan struct{})
			s := newStore(slowPodInspector(names, release))
			ms := createTestModelServer("default", "ms", aiv1alpha1.TensorRTLLM)
			s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())

			// Every scrape is blocked, so this only finishes if no add waits for one.
			added := make(chan struct{})
			go func() {
				defer close(added)
				for _, name := range sets.List(names) {
					assert.NoError(t, s.AddOrUpdatePod(readyTestPod(name), []*aiv1alpha1.ModelServer{ms}))
				}
			}()
			select {
			case <-added:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("AddOrUpdatePod waited for the pod's first metrics scrape")
			}
			for name := range names {
				require.NotNil(t, s.GetPodInfo(types.NamespacedName{Namespace: "default", Name: name}))
			}

			close(release)
			for name := range names {
				pod := readyTestPod(name)
				waitForPodScrape(t, s, pod)
				info := s.GetPodInfo(utils.GetNamespaceName(pod))
				assert.InDelta(t, 1.0, info.GetRequestRunningNum(), 1e-9)
				assert.True(t, info.Contains("base-model"))
			}
		})
	}
}

func TestRunDoesNotWaitForSlowPod(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	// The slow pod's first two scrapes finish, so that the pod is in the store
	// and the first round ends. Every later scrape of it blocks.
	slow := &fakePodRuntimeInspector{}
	slow.metricsFn = func(_ string, _ *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
		if slow.metricsCalls.Load() > 2 {
			<-release
		}
		return map[string]float64{utils.RequestRunningNum: 1}, map[string]*dto.Histogram{}
	}
	fast := &fakePodRuntimeInspector{}
	s := newStore(&routingInspector{slow: slow, fast: fast})
	s.metricsScrapeInterval = 10 * time.Millisecond
	ms := createTestModelServer("default", "ms", aiv1alpha1.VLLM)
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())
	for _, name := range []string{"slow", "fast"} {
		pod := readyTestPod(name)
		require.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
		waitForPodScrape(t, s, pod)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Run(ctx)
	require.Eventually(t, s.HasSynced, 5*time.Second, time.Millisecond)
	// Wait until a scrape started by the loop is stuck on the slow pod.
	require.Eventually(t, func() bool { return slow.metricsCalls.Load() == 3 }, 5*time.Second, time.Millisecond)

	// The fast pod keeps being scraped while the slow pod's scrape is stuck.
	calls := fast.metricsCalls.Load()
	require.Eventually(t, func() bool { return fast.metricsCalls.Load() >= calls+5 }, 5*time.Second, time.Millisecond)
	// The slow pod is skipped rather than scraped again while its scrape runs.
	assert.Equal(t, int64(3), slow.metricsCalls.Load())
}

func TestRunInitialSyncWaitsForFirstScrapes(t *testing.T) {
	release := make(chan struct{})
	inspector := slowPodInspector(sets.New("slow"), release)
	s := newStore(inspector)
	s.metricsScrapeInterval = 10 * time.Millisecond
	ms := createTestModelServer("default", "ms", aiv1alpha1.TensorRTLLM)
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())
	// The pod is added before Run, so its first scrape is still running when
	// the loop's first round starts.
	require.NoError(t, s.AddOrUpdatePod(readyTestPod("slow"), []*aiv1alpha1.ModelServer{ms}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Run(ctx)
	require.Never(t, s.HasSynced, 200*time.Millisecond, time.Millisecond)

	close(release)
	require.Eventually(t, s.HasSynced, 5*time.Second, time.Millisecond)
	info := s.GetPodInfo(types.NamespacedName{Namespace: "default", Name: "slow"})
	assert.InDelta(t, 1.0, info.GetRequestRunningNum(), 1e-9)
	assert.True(t, info.Contains("base-model"))
}

func TestRunSkipsPodsWhenScrapeSlotsAreFull(t *testing.T) {
	inspector := &fakePodRuntimeInspector{}
	s := newStore(inspector)
	s.metricsScrapeInterval = 10 * time.Millisecond
	s.scrapeSlotsOnce.Do(func() { s.scrapeSlots = make(chan struct{}, 1) })
	ms := createTestModelServer("default", "ms", aiv1alpha1.VLLM)
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())
	pod := readyTestPod("pod")
	require.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
	waitForPodScrape(t, s, pod)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Run(ctx)
	require.Eventually(t, s.HasSynced, 5*time.Second, time.Millisecond)

	// Take the only slot, as 100 slow scrapes would, and let a few rounds pass.
	s.scrapeSlots <- struct{}{}
	time.Sleep(5 * s.metricsScrapeInterval)
	// A round that finds no free slot skips the pod rather than waiting with
	// the pod marked as being scraped.
	info := s.GetPodInfo(utils.GetNamespaceName(pod))
	require.Eventually(t, func() bool { return !info.scraping.Load() }, time.Second, time.Millisecond)

	calls := inspector.metricsCalls.Load()
	<-s.scrapeSlots
	require.Eventually(t, func() bool { return inspector.metricsCalls.Load() > calls }, 5*time.Second, time.Millisecond)
}

func TestRunRefreshesEveryPodWhenPodsOutnumberSlots(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	inspector := &fakePodRuntimeInspector{
		metricsFn: func(_ string, pod *corev1.Pod, _ uint32, _ map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
			mu.Lock()
			calls[pod.Name]++
			mu.Unlock()
			// Each scrape outlasts several rounds, so the only slot is nearly
			// always taken.
			time.Sleep(20 * time.Millisecond)
			return map[string]float64{utils.RequestRunningNum: 1}, map[string]*dto.Histogram{}
		},
	}
	s := newStore(inspector)
	s.metricsScrapeInterval = 5 * time.Millisecond
	s.scrapeSlotsOnce.Do(func() { s.scrapeSlots = make(chan struct{}, 1) })
	ms := createTestModelServer("default", "ms", aiv1alpha1.VLLM)
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())
	names := []string{"pod-0", "pod-1", "pod-2", "pod-3"}
	for _, name := range names {
		pod := readyTestPod(name)
		require.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
		waitForPodScrape(t, s, pod)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Run(ctx)
	require.Eventually(t, s.HasSynced, 5*time.Second, time.Millisecond)
	mu.Lock()
	clear(calls)
	mu.Unlock()

	// Every pod keeps being refreshed, not only the pods visited first.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, name := range names {
			if calls[name] < 3 {
				return false
			}
		}
		return true
	}, 5*time.Second, 5*time.Millisecond)
}

func TestAddOrUpdatePodFirstScrapeWaitsForSlot(t *testing.T) {
	inspector := &fakePodRuntimeInspector{}
	s := newStore(inspector)
	s.scrapeSlotsOnce.Do(func() { s.scrapeSlots = make(chan struct{}, 1) })
	ms := createTestModelServer("default", "ms", aiv1alpha1.VLLM)
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())

	// With the only slot taken, the first scrape of a new pod waits for it.
	s.scrapeSlots <- struct{}{}
	pod := readyTestPod("pod")
	require.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
	require.Never(t, func() bool { return inspector.metricsCalls.Load() > 0 }, 100*time.Millisecond, time.Millisecond)

	<-s.scrapeSlots
	waitForPodScrape(t, s, pod)
	assert.Equal(t, int64(1), inspector.metricsCalls.Load())
}

func TestAddOrUpdatePodSkipsFirstScrapeOfRemovedPod(t *testing.T) {
	inspector := &fakePodRuntimeInspector{}
	s := newStore(inspector)
	s.scrapeSlotsOnce.Do(func() { s.scrapeSlots = make(chan struct{}, 1) })
	ms := createTestModelServer("default", "ms", aiv1alpha1.VLLM)
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())

	s.scrapeSlots <- struct{}{}
	pod := readyTestPod("pod")
	require.NoError(t, s.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}))
	info := s.GetPodInfo(utils.GetNamespaceName(pod))
	require.NoError(t, s.DeletePod(utils.GetNamespaceName(pod)))

	// The pod left the store while its first scrape waited for a slot, so the
	// scrape is dropped.
	<-s.scrapeSlots
	select {
	case <-info.firstScrapeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the first scrape of the removed pod did not finish")
	}
	assert.Equal(t, int64(0), inspector.metricsCalls.Load())
}

// routingInspector sends the pod named "slow" to slow and every other pod to fast.
type routingInspector struct {
	slow, fast PodRuntimeInspector
}

func (r *routingInspector) pick(pod *corev1.Pod) PodRuntimeInspector {
	if pod.Name == "slow" {
		return r.slow
	}
	return r.fast
}

func (r *routingInspector) GetPodMetrics(engine string, pod *corev1.Pod, port uint32, previousHistogram map[string]*dto.Histogram) (map[string]float64, map[string]*dto.Histogram) {
	return r.pick(pod).GetPodMetrics(engine, pod, port, previousHistogram)
}

func (r *routingInspector) GetPodModels(engine string, pod *corev1.Pod, port uint32) ([]string, error) {
	return r.pick(pod).GetPodModels(engine, pod, port)
}
