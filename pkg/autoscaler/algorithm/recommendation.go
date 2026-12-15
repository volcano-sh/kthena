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

package algorithm

import (
	"math"

	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

type Metrics = map[string]float64

type RecommendedInstancesAlgorithm struct {
	MinInstances          int32
	MaxInstances          int32
	CurrentInstancesCount int32
	Tolerance             float64
	MetricTargets         Metrics
	MetricValueTypes      map[string]v1alpha1.AutoscalingPolicyMetricValueType
	// ReadyInstancesCount is the number of ready replicas. Average metrics use
	// it to turn a per-replica value into a total before comparing with the
	// target, the same way HPA does for a Value target.
	ReadyInstancesCount int32
	// UnreadyInstancesCountByMetric and ReadyInstancesMetrics are keyed by metric
	// name and cover only the pods selected for that metric.
	UnreadyInstancesCountByMetric map[string]int32
	ReadyInstancesMetrics         map[string][]Metrics
	ExternalMetrics               Metrics
}

func (alg *RecommendedInstancesAlgorithm) GetRecommendedInstances() (recommendedInstances int32, skip bool) {
	klog.V(4).InfoS("start to getRecommendedInstances", "args", alg)
	if alg.CurrentInstancesCount < alg.MinInstances {
		return alg.MinInstances, false
	}
	if alg.CurrentInstancesCount > alg.MaxInstances {
		return alg.MaxInstances, false
	}
	recommendedInstances = 0
	skip = true
	for name, target := range alg.MetricTargets {
		externalMetric, ok := alg.ExternalMetrics[name]
		if ok {
			updateRecommendation(&recommendedInstances, &skip,
				getDesiredInstancesForSingleExternalMetric(
					alg.CurrentInstancesCount,
					alg.ReadyInstancesCount,
					alg.Tolerance,
					target,
					externalMetric,
					alg.MetricValueTypes[name],
				))
		} else {
			if desired, ok := getDesiredInstancesForSingleInstanceMetric(
				alg.CurrentInstancesCount,
				alg.Tolerance,
				name,
				target,
				alg.UnreadyInstancesCountByMetric[name],
				alg.ReadyInstancesMetrics[name],
			); ok {
				updateRecommendation(&recommendedInstances, &skip, desired)
			}
		}
	}
	if !skip {
		recommendedInstances = min(max(recommendedInstances, alg.MinInstances), alg.MaxInstances)
	}
	return recommendedInstances, skip
}

func updateRecommendation(recommendedInstances *int32, skip *bool, desired int32) {
	if *skip {
		*recommendedInstances = desired
		*skip = false
	} else {
		*recommendedInstances = max(*recommendedInstances, desired)
	}
}

func getDesiredInstancesForSingleExternalMetric(
	currentCount int32,
	readyCount int32,
	tolerance float64,
	target float64,
	metric float64,
	valueType v1alpha1.AutoscalingPolicyMetricValueType,
) int32 {
	desired := metric / target
	if valueType == v1alpha1.AutoscalingPolicyMetricValueTypeAverage {
		// The query already returns an average per ready replica. Comparing the
		// average with the target keeps the tolerance stable while the total is
		// what actually decides the replica count.
		ratio := desired
		if math.Abs(ratio-1.0) <= tolerance {
			return currentCount
		}
		return getCeilDesiredInstances(desired * float64(readyCount))
	}
	ratio := desired / float64(currentCount)
	if math.Abs(ratio-1.0) <= tolerance {
		return currentCount
	}
	return getCeilDesiredInstances(desired)
}

func getDesiredInstancesForSingleInstanceMetric(
	currentCount int32,
	tolerance float64,
	name string,
	target float64,
	unreadyCount int32,
	readyMetrics []Metrics,
) (desired int32, ok bool) {
	currentMetricSum := 0.0
	missingCount := int32(0)
	metricsCount := int32(0)
	for _, readyInstance := range readyMetrics {
		metric, ok := readyInstance[name]
		if ok {
			metricsCount++
			currentMetricSum += metric
		} else {
			missingCount++
		}
	}
	if metricsCount == 0 {
		return 0, false
	}
	ratio := currentMetricSum / float64(metricsCount) / target
	shouldAddUnready := unreadyCount > 0 && getDirection(ratio) > 0
	klog.InfoS("recommendation", "metricsCount", metricsCount, "currentMetricSum", currentMetricSum, "ratio", ratio,
		"unreadyCount", unreadyCount, "shouldAddUnready", shouldAddUnready, "missingCount", missingCount, "tolerance", tolerance)
	if !shouldAddUnready && missingCount == 0 {
		if math.Abs(ratio-1.0) <= tolerance {
			return currentCount, true
		}
		return getCeilDesiredInstances(ratio * float64(metricsCount)), true
	}
	metricsCount += missingCount
	if getDirection(ratio) < 0 {
		currentMetricSum += float64(missingCount) * target
	}
	if shouldAddUnready {
		metricsCount += unreadyCount
	}
	newRatio := currentMetricSum / float64(metricsCount) / target
	if math.Abs(newRatio-1.0) <= tolerance || getDirection(ratio) != getDirection(newRatio) {
		return currentCount, true
	}
	desired = getCeilDesiredInstances(newRatio * float64(metricsCount))
	if (getDirection(newRatio) < 0 && desired > currentCount) ||
		(getDirection(newRatio) > 0 && desired < currentCount) {
		return currentCount, true
	}
	return desired, true
}

func getDirection(ratio float64) int32 {
	if ratio >= 1.0 {
		return 1
	} else {
		return -1
	}
}

func getCeilDesiredInstances(value float64) int32 {
	if math.IsNaN(value) {
		return 0
	}
	value = math.Ceil(value)
	const bound = int32(1000000000)
	if value < float64(bound) {
		return max(0, int32(value))
	}
	return bound
}
