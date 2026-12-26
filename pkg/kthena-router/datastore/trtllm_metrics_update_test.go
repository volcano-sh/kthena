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
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

func TestUpdateGaugeMetricsInfoKeepsGaugesMissingFromScrape(t *testing.T) {
	pi := &PodInfo{RequestRunningNum: 5, RequestWaitingNum: 3, GPUCacheUsage: 0.8}
	load := func() [3]float64 {
		return [3]float64{pi.GetRequestRunningNum(), pi.GetRequestWaitingNum(), pi.GetGPUCacheUsage()}
	}

	// An empty TensorRT-LLM drain reports no gauges.
	updateGaugeMetricsInfo(pi, map[string]float64{})
	assert.Equal(t, [3]float64{5, 3, 0.8}, load(), "a scrape without gauges must keep the last known load")

	updateGaugeMetricsInfo(pi, map[string]float64{utils.RequestRunningNum: 2, utils.RequestWaitingNum: 1, utils.KVCacheUsage: 0.5})
	assert.Equal(t, [3]float64{2, 1, 0.5}, load())

	updateGaugeMetricsInfo(pi, map[string]float64{utils.RequestRunningNum: 0, utils.RequestWaitingNum: 0, utils.KVCacheUsage: 0})
	assert.Equal(t, [3]float64{0, 0, 0}, load(), "reported zeros must still be applied")
}
