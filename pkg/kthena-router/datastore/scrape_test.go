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
	inspector := slowPodInspector(sets.New("slow"), release)
	fast := &fakePodRuntimeInspector{}
	s := newStore(&routingInspector{slow: inspector, fast: fast})
	s.metricsScrapeInterval = 10 * time.Millisecond
	ms := createTestModelServer("default", "ms", aiv1alpha1.VLLM)
	s.AddOrUpdateModelServer(ms, sets.New[types.NamespacedName]())
	for _, name := range []string{"slow", "fast"} {
		require.NoError(t, s.AddOrUpdatePod(readyTestPod(name), []*aiv1alpha1.ModelServer{ms}))
	}
	waitForPodScrape(t, s, readyTestPod("fast"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Run(ctx)

	// The fast pod keeps being scraped while the slow pod's first scrape is stuck.
	require.Eventually(t, func() bool { return fast.metricsCalls.Load() >= 5 }, 5*time.Second, time.Millisecond)
	// The slow pod is skipped rather than scraped again while its scrape runs.
	assert.Equal(t, int64(1), inspector.metricsCalls.Load())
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
