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

// preferSoftBoundOnTie keeps the bound backend first when Soft totals are equal.
// A strictly higher peer score still wins.
func preferSoftBoundOnTie(ctx *framework.Context, selected []*datastore.PodInfo, scores map[*datastore.PodInfo]int, podName string) []*datastore.PodInfo {
	if ctx == nil || !ctx.StickySoft || podName == "" || len(selected) == 0 || selected[0] == nil {
		return selected
	}
	if selected[0].GetPodNamespacedName().Name == podName {
		return selected
	}
	var bound *datastore.PodInfo
	for pod := range scores {
		if pod != nil && pod.GetPodNamespacedName().Name == podName {
			bound = pod
			break
		}
	}
	if bound == nil || scores[bound] != scores[selected[0]] {
		return selected
	}
	out := make([]*datastore.PodInfo, 0, len(selected))
	out = append(out, bound)
	for _, pod := range selected {
		if pod != bound {
			out = append(out, pod)
		}
	}
	if len(out) > len(selected) {
		return out[:len(selected)]
	}
	return out
}
