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
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
)

const sessionAffinityScore = 100

// addSoftSessionAffinity adds 100*weight to the bound Pod when Soft affinity
// is active. Pods that failed filters are absent from scores and get no bonus.
func addSoftSessionAffinity(ctx *framework.Context, scores map[*datastore.PodInfo]int, podName string) {
	if ctx == nil || !ctx.StickySoft || podName == "" || ctx.StickyWeight <= 0 {
		return
	}
	bonus := sessionAffinityScore * ctx.StickyWeight
	for pod := range scores {
		if pod != nil && pod.GetPodNamespacedName().Name == podName {
			scores[pod] += bonus
		}
	}
}
