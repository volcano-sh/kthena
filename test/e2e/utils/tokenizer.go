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

package utils

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	backendmetrics "github.com/volcano-sh/kthena/pkg/kthena-router/backend/metrics"
	routermetrics "github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
)

const (
	// TokenizerName is the tokenizer Deployment and Service name in standalone mode.
	TokenizerName = "kthena-tokenizer"
	TokenizerPort = "8100"
)

var tokenizerHTTPClient = &http.Client{Timeout: 10 * time.Second}

// TokenizerModelStatus returns the status the tokenizer service at baseURL reports
// for model on /models, or "" if the model is not listed.
func TokenizerModelStatus(baseURL, model string) (string, error) {
	resp, err := tokenizerHTTPClient.Get(baseURL + "/models")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET /models returned %d", resp.StatusCode)
	}
	var out struct {
		Models []struct {
			Model  string `json:"model"`
			Status string `json:"status"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	for _, m := range out.Models {
		if m.Model == model {
			return m.Status, nil
		}
	}
	return "", nil
}

// WaitForTokenizerModelReady waits until the tokenizer service at baseURL reports model as ready.
func WaitForTokenizerModelReady(t *testing.T, baseURL, model string) {
	t.Helper()
	require.Eventually(t, func() bool {
		status, err := TokenizerModelStatus(baseURL, model)
		return err == nil && status == "ready"
	}, 2*time.Minute, defaultPollingInterval, "tokenizer for model %q did not become ready at %s", model, baseURL)
}

// KVCacheTokenizerSchedulerConfig returns a router configuration that scores only with
// kvcache-aware and tokenizes through the tokenizer service at endpoint.
func KVCacheTokenizerSchedulerConfig(endpoint string, fallbackToEngine bool) string {
	return fmt.Sprintf(`scheduler:
  pluginConfig:
  - name: kvcache-aware
    args:
      blockSizeToHash: 8
      maxBlocksToMatch: 128
      tokenizerService:
        enabled: true
        endpoint: %q
        fallbackToEngine: %t
  plugins:
    Filter:
      enabled: []
    Score:
      enabled:
        - name: kvcache-aware
          weight: 1`, endpoint, fallbackToEngine)
}

// KVCacheTokenizeErrors returns the router's kvcache-aware tokenize error count.
func KVCacheTokenizeErrors(t *testing.T, metricsURL string) float64 {
	t.Helper()
	metrics, err := backendmetrics.ParseMetricsURL(metricsURL)
	require.NoError(t, err, "scrape router metrics")
	return GetCounterValue(metrics, "kthena_router_kvcache_aware_errors_total",
		map[string]string{"stage": routermetrics.StageTokenize})
}
