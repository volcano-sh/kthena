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
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/backend/vllm"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

func makePodWithOnFlight(name string, onFlight int64) *datastore.PodInfo {
	p := &datastore.PodInfo{Pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}}}
	p.SetOnFlightRequestNum(onFlight)
	return p
}

// makePodWithRunning creates a PodInfo with both an on-flight count and an
// engine-reported running count. The scorer uses max(onFlight-running, 0) as
// an estimate of requests that are in-flight at the router but not yet
// executing at the engine (i.e. waiting in the engine queue).
func makePodWithRunning(name string, onFlight int64, running float64) *datastore.PodInfo {
	p := &datastore.PodInfo{
		Pod:               &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}},
		RequestRunningNum: running,
	}
	p.SetOnFlightRequestNum(onFlight)
	return p
}

func TestLeastRequestScore(t *testing.T) {
	tests := []struct {
		name           string
		pods           []*datastore.PodInfo
		expectedScores map[string]int
	}{
		{
			name: "all pods idle",
			pods: []*datastore.PodInfo{
				makePodWithOnFlight("pod-1", 0),
				makePodWithOnFlight("pod-2", 0),
				makePodWithOnFlight("pod-3", 0),
			},
			expectedScores: map[string]int{"pod-1": 100, "pod-2": 100, "pod-3": 100},
		},
		{
			name: "single pod idle",
			pods: []*datastore.PodInfo{
				makePodWithOnFlight("pod-1", 0),
			},
			expectedScores: map[string]int{"pod-1": 100},
		},
		{
			name: "mixed on-flight load",
			pods: []*datastore.PodInfo{
				makePodWithOnFlight("pod-1", 0),
				makePodWithOnFlight("pod-2", 10),
				makePodWithOnFlight("pod-3", 5),
			},
			expectedScores: map[string]int{"pod-1": 100, "pod-2": 0, "pod-3": 50},
		},
		{
			name: "normal non-zero case",
			pods: []*datastore.PodInfo{
				makePodWithOnFlight("pod-1", 1),
				makePodWithOnFlight("pod-2", 2),
				makePodWithOnFlight("pod-3", 3),
			},
			expectedScores: map[string]int{"pod-1": 66, "pod-2": 33, "pod-3": 0},
		},
		{
			// Demonstrates that the estimated engine-queue depth (onFlight - running)
			// dominates scoring. pod-2 has 5 in-flight but none running yet, so all
			// 5 are estimated as waiting → base = 5 + 100*5 = 505.
			// pod-1 has the same on-flight count but all are already running → base = 5.
			// pod-3 is idle → base = 0.
			// Scores: pod-3=100, pod-1=int(500/505*100)=99, pod-2=0.
			name: "estimated waiting dominates score",
			pods: []*datastore.PodInfo{
				makePodWithRunning("pod-1", 5, 5), // onFlight=running → estimated waiting=0 → base=5
				makePodWithRunning("pod-2", 5, 0), // onFlight=5, running=0 → estimated waiting=5 → base=505
				makePodWithRunning("pod-3", 0, 0), // idle → base=0
			},
			expectedScores: map[string]int{"pod-1": 99, "pod-2": 0, "pod-3": 100},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := NewLeastRequest(BuildContext{Args: runtime.RawExtension{Raw: []byte(`{}`)}})
			scores := plugin.Score(nil, tt.pods)

			for _, pod := range tt.pods {
				podName := pod.Pod.Name
				expected := tt.expectedScores[podName]
				actual := scores[pod]
				if actual != expected {
					t.Errorf("pod %s: expected score %d, got %d", podName, expected, actual)
				}
			}
		})
	}
}

func TestLeastRequestScoreWeights(t *testing.T) {
	// pod-a has just received a request that its last metrics sample does not
	// count as running yet. pod-b has the most requests, but its last sample
	// already shows all of them as running.
	newPods := func() []*datastore.PodInfo {
		return []*datastore.PodInfo{
			makePodWithRunning("pod-a", 1, 0),   // waiting 1
			makePodWithRunning("pod-b", 10, 10), // waiting 0
			makePodWithRunning("pod-c", 8, 5),   // waiting 3
		}
	}
	defaultScores := map[string]int{"pod-a": 67, "pod-b": 96, "pod-c": 0}

	tests := []struct {
		name           string
		args           string
		expectedScores map[string]int
	}{
		{
			// base: pod-a 1+100*1=101, pod-b 10, pod-c 8+100*3=308.
			name:           "omitted keeps the weights 1 and 100",
			args:           `{}`,
			expectedScores: defaultScores,
		},
		{
			name:           "explicit defaults",
			args:           "inflightRequestWeight: 1\nwaitingRequestWeight: 100",
			expectedScores: defaultScores,
		},
		{
			// base: pod-a 2+200=202, pod-b 20, pod-c 16+600=616.
			name:           "only the ratio between the weights matters",
			args:           "inflightRequestWeight: 2\nwaitingRequestWeight: 200",
			expectedScores: defaultScores,
		},
		{
			// base: pod-a 1+1=2, pod-b 10, pod-c 8+3=11.
			name:           "waiting weight 1 prefers the pod with the fewest requests",
			args:           "waitingRequestWeight: 1",
			expectedScores: map[string]int{"pod-a": 81, "pod-b": 9, "pod-c": 0},
		},
		{
			// base: pod-a 10+1=11, pod-b 100, pod-c 80+3=83.
			name:           "a ratio below 1",
			args:           "inflightRequestWeight: 10\nwaitingRequestWeight: 1",
			expectedScores: map[string]int{"pod-a": 89, "pod-b": 0, "pod-c": 17},
		},
		{
			// base: pod-a 1, pod-b 10, pod-c 8.
			name:           "waiting weight 0 scores on onFlight alone",
			args:           "waitingRequestWeight: 0",
			expectedScores: map[string]int{"pod-a": 90, "pod-b": 0, "pod-c": 20},
		},
		{
			name:           "inflight weight 0 uses the default",
			args:           "inflightRequestWeight: 0",
			expectedScores: defaultScores,
		},
		{
			name:           "negative inflight weight falls back to the default",
			args:           "inflightRequestWeight: -1",
			expectedScores: defaultScores,
		},
		{
			name:           "negative waiting weight falls back to the default",
			args:           "waitingRequestWeight: -1",
			expectedScores: defaultScores,
		},
		{
			name:           "unparsable arguments fall back to the default",
			args:           "waitingRequestWeight: abc",
			expectedScores: defaultScores,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pods := newPods()
			plugin := NewLeastRequest(BuildContext{Args: runtime.RawExtension{Raw: []byte(tt.args)}})
			scores := plugin.Score(nil, pods)

			for _, pod := range pods {
				podName := pod.Pod.Name
				if got, want := scores[pod], tt.expectedScores[podName]; got != want {
					t.Errorf("pod %s: expected score %d, got %d", podName, want, got)
				}
			}
		})
	}
}

func TestLeastRequestScoreZeroWeightIgnoresRunning(t *testing.T) {
	// With waitingRequestWeight 0 the running sample is not used at all, so
	// even an unusable sample does not change the scores.
	pods := []*datastore.PodInfo{
		makePodWithRunning("pod-1", 1, math.NaN()),
		makePodWithRunning("pod-2", 2, 0),
	}
	plugin := NewLeastRequest(BuildContext{Args: runtime.RawExtension{Raw: []byte("waitingRequestWeight: 0")}})
	scores := plugin.Score(nil, pods)

	expected := map[string]int{"pod-1": 50, "pod-2": 0}
	for _, pod := range pods {
		if got, want := scores[pod], expected[pod.Pod.Name]; got != want {
			t.Errorf("pod %s: expected score %d, got %d", pod.Pod.Name, want, got)
		}
	}
}

func makePodWithWaiting(name string, waiting float64) *datastore.PodInfo {
	return &datastore.PodInfo{
		Pod:               &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}},
		RequestWaitingNum: waiting,
	}
}

func TestLeastRequestFilterMaxWaitingRequests(t *testing.T) {
	tests := []struct {
		name      string
		args      string
		wantNames []string
	}{
		{
			name:      "negative value falls back to the default",
			args:      "maxWaitingRequests: -1",
			wantNames: []string{"idle", "light"},
		},
		{
			name:      "positive value is honoured",
			args:      "maxWaitingRequests: 1",
			wantNames: []string{"idle"},
		},
		{
			name:      "score weights alone keep the default",
			args:      "inflightRequestWeight: 2\nwaitingRequestWeight: 1",
			wantNames: []string{"idle", "light"},
		},
		{
			name:      "honoured next to the score weights",
			args:      "maxWaitingRequests: 1\ninflightRequestWeight: 2\nwaitingRequestWeight: 1",
			wantNames: []string{"idle"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pods := []*datastore.PodInfo{
				makePodWithWaiting("idle", 0),
				makePodWithWaiting("light", 1),
				makePodWithWaiting("busy", 50),
			}

			plugin := NewLeastRequest(BuildContext{Args: runtime.RawExtension{Raw: []byte(tt.args)}})
			got := plugin.Filter(nil, pods)

			gotNames := make([]string, 0, len(got))
			for _, pod := range got {
				gotNames = append(gotNames, pod.Pod.Name)
			}
			if !slices.Equal(gotNames, tt.wantNames) {
				t.Errorf("expected %v to survive, got %v", tt.wantNames, gotNames)
			}
		})
	}
}

func TestValidateLeastRequestArgsRejectsUnknownFields(t *testing.T) {
	err := ValidateLeastRequestArgs(runtime.RawExtension{Raw: []byte(`{maxWaitingRequest: 4}`)}, true)
	if err == nil {
		t.Fatal("expected unknown field maxWaitingRequest to be rejected")
	}
	if err := ValidateLeastRequestArgs(runtime.RawExtension{Raw: []byte(`{maxWaitingRequests: 4}`)}, true); err != nil {
		t.Fatalf("expected valid args to pass, got %v", err)
	}
}

func TestLeastRequestScoreWithInvalidRunningMetrics(t *testing.T) {
	for _, sample := range []string{"NaN", "+Inf", "-Inf", "-1"} {
		t.Run(sample, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, "# TYPE %s gauge\n%s %s\n", vllm.RequestRunningNum, vllm.RequestRunningNum, sample)
			}))
			defer server.Close()

			families, err := metrics.ParseMetricsURL(server.URL)
			require.NoError(t, err)
			running, ok := vllm.NewVllmEngine().GetCountMetricsInfo(families)[utils.RequestRunningNum]
			require.True(t, ok)

			healthy := makePodWithRunning("healthy", 1, 1)
			invalid := makePodWithRunning("invalid", 1, running)
			scorer := NewLeastRequest(BuildContext{})
			scores := scorer.Score(nil, []*datastore.PodInfo{healthy, invalid})
			require.Equal(t, 99, scores[healthy])
			require.Zero(t, scores[invalid])
		})
	}
}
