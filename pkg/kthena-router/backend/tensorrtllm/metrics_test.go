/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

    10|Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tensorrtllm

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

func TestParseIterStatsJSON(t *testing.T) {
	body := []byte(`[
		{
			"numActiveRequests": 1,
			"numQueuedRequests": 2,
			"kvCacheStats": {
				"freeNumBlocks": 97,
				"maxNumBlocks": 100,
				"usedNumBlocks": 3
			}
		},
		{
			"numActiveRequests": 4,
			"numQueuedRequests": 0,
			"kvCacheStats": {
				"freeNumBlocks": 50,
				"maxNumBlocks": 100,
				"usedNumBlocks": 50
			}
		}
	]`)

	got, err := parseIterStatsJSON(body)
	require.NoError(t, err)
	require.Len(t, got, 3)

	engine := NewTensorRTLLMEngine()
	info := engine.GetCountMetricsInfo(got)
	assert.InDelta(t, 4.0, info[utils.RequestRunningNum], 1e-9)
	assert.InDelta(t, 0.0, info[utils.RequestWaitingNum], 1e-9)
	assert.InDelta(t, 0.5, info[utils.KVCacheUsage], 1e-9)
}

func TestParseIterStatsJSON_Empty(t *testing.T) {
	got, err := parseIterStatsJSON([]byte(`[]`))
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestParseIterStatsJSON_UsedFromFree(t *testing.T) {
	body := []byte(`[{
		"numActiveRequests": 1,
		"kvCacheStats": {"freeNumBlocks": 25, "maxNumBlocks": 100}
	}]`)
	got, err := parseIterStatsJSON(body)
	require.NoError(t, err)
	engine := NewTensorRTLLMEngine()
	info := engine.GetCountMetricsInfo(got)
	assert.InDelta(t, 0.75, info[utils.KVCacheUsage], 1e-9)
}

func TestGetCountMetricsInfo(t *testing.T) {
	engine := NewTensorRTLLMEngine()
	allMetrics := map[string]*dto.MetricFamily{
		KVCacheUsage:      gaugeFamily(0.25),
		RequestWaitingNum: gaugeFamily(3),
		RequestRunningNum: gaugeFamily(7),
	}
	got := engine.GetCountMetricsInfo(allMetrics)
	assert.InDelta(t, 0.25, got[utils.KVCacheUsage], 1e-9)
	assert.InDelta(t, 3.0, got[utils.RequestWaitingNum], 1e-9)
	assert.InDelta(t, 7.0, got[utils.RequestRunningNum], 1e-9)
}

func TestGetHistogramPodMetrics_Empty(t *testing.T) {
	engine := NewTensorRTLLMEngine()
	m, h := engine.GetHistogramPodMetrics(nil, nil)
	assert.Empty(t, m)
	assert.Empty(t, h)
}

func newTestPodServer(t *testing.T, expectedPath string, status int, body string, closeImmediately bool) (*corev1.Pod, uint32) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != expectedPath {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	if closeImmediately {
		server.Close()
	} else {
		t.Cleanup(server.Close)
	}

	host, portStr, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.ParseUint(portStr, 10, 32)
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "trtllm-0"},
		Status:     corev1.PodStatus{PodIP: host},
	}
	return pod, uint32(port)
}

func TestGetPodMetrics(t *testing.T) {
	engine := NewTensorRTLLMEngine()

	tests := []struct {
		name             string
		status           int
		body             string
		closeImmediately bool
		wantErr          bool
		wantValues       map[string]float64
	}{
		{
			name:   "parses valid iter stats",
			status: http.StatusOK,
			body: `[
				{
					"numActiveRequests": 1,
					"numQueuedRequests": 3,
					"kvCacheStats": {"usedNumBlocks": 10, "maxNumBlocks": 100}
				},
				{
					"numActiveRequests": 2,
					"numQueuedRequests": 5,
					"kvCacheStats": {"usedNumBlocks": 20, "maxNumBlocks": 100}
				}
			]`,
			wantValues: map[string]float64{
				utils.RequestRunningNum: 2,
				utils.RequestWaitingNum: 5,
				utils.KVCacheUsage:      0.2,
			},
		},
		{
			name:       "returns empty map on empty array",
			status:     http.StatusOK,
			body:       `[]`,
			wantValues: map[string]float64{},
		},
		{
			name:    "returns error on non-200 status",
			status:  http.StatusServiceUnavailable,
			body:    `[]`,
			wantErr: true,
		},
		{
			name:    "returns error on invalid JSON",
			status:  http.StatusOK,
			body:    `not-json`,
			wantErr: true,
		},
		{
			name:             "returns error when pod is unreachable",
			closeImmediately: true,
			wantErr:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod, port := newTestPodServer(t, "/metrics", tc.status, tc.body, tc.closeImmediately)
			families, err := engine.GetPodMetrics(pod, port)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			got := engine.GetCountMetricsInfo(families)
			assert.Len(t, got, len(tc.wantValues))
			for k, want := range tc.wantValues {
				assert.InDelta(t, want, got[k], 1e-9, k)
			}
		})
	}
}

func TestGetPodModels(t *testing.T) {
	engine := NewTensorRTLLMEngine()

	tests := []struct {
		name             string
		status           int
		body             string
		closeImmediately bool
		wantErr          bool
		wantModels       []string
	}{
		{
			name:       "returns models from /v1/models",
			status:     http.StatusOK,
			body:       `{"data":[{"id":"llama-3-8b"},{"id":"qwen-7b"}]}`,
			wantModels: []string{"llama-3-8b", "qwen-7b"},
		},
		{
			name:    "returns error on non-200 status",
			status:  http.StatusInternalServerError,
			body:    `{"data":[]}`,
			wantErr: true,
		},
		{
			name:             "returns error when pod is unreachable",
			closeImmediately: true,
			wantErr:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod, port := newTestPodServer(t, "/v1/models", tc.status, tc.body, tc.closeImmediately)
			got, err := engine.GetPodModels(pod, port)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantModels, got)
		})
	}
}

func floatPtr(v float64) *float64 { return &v }

func TestKVUsageFraction(t *testing.T) {
	tests := []struct {
		name   string
		stats  *kvCacheStats
		want   float64
		wantOK bool
	}{
		{
			name:   "nil stats",
			stats:  nil,
			wantOK: false,
		},
		{
			name:   "zero max blocks",
			stats:  &kvCacheStats{MaxNumBlocks: floatPtr(0), UsedNumBlocks: floatPtr(1)},
			wantOK: false,
		},
		{
			name:   "missing used and free blocks",
			stats:  &kvCacheStats{MaxNumBlocks: floatPtr(100)},
			wantOK: false,
		},
		{
			name:   "uses usedNumBlocks when present",
			stats:  &kvCacheStats{MaxNumBlocks: floatPtr(100), UsedNumBlocks: floatPtr(30), FreeNumBlocks: floatPtr(50)},
			want:   0.3,
			wantOK: true,
		},
		{
			name:   "falls back to max minus free",
			stats:  &kvCacheStats{MaxNumBlocks: floatPtr(100), FreeNumBlocks: floatPtr(25)},
			want:   0.75,
			wantOK: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := kvUsageFraction(tc.stats)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.InDelta(t, tc.want, got, 1e-9)
			}
		})
	}
}
