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

package autoscaler

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func scheduleInt32(v int32) *int32 { return &v }

func scheduledPolicy(schedules []workload.AutoscalingSchedule) *workload.AutoscalingPolicy {
	return &workload.AutoscalingPolicy{Spec: workload.AutoscalingPolicySpec{
		Metrics: []workload.AutoscalingPolicyMetric{{Name: "load", TargetValue: resource.MustParse("1")}},
		DisaggregatedTarget: &workload.DisaggregatedTarget{
			Roles: map[string]workload.RoleScalingParam{
				"decode": {MinReplicas: 2, MaxReplicas: 2},
			},
			Schedules: schedules,
		},
	}}
}

func TestGetDisaggregatedMetricTargetsWithSchedules(t *testing.T) {
	// Without schedules, a statically fixed role keeps no metric targets.
	if targets := GetDisaggregatedMetricTargets(scheduledPolicy(nil)); len(targets["decode"]) != 0 {
		t.Fatalf("fixed role must not collect metrics without schedules, got %v", targets["decode"])
	}

	// A schedule may change the role bounds inside a window, so its metric
	// targets must be kept.
	schedules := []workload.AutoscalingSchedule{{
		Name:      "peak",
		StartTime: "09:00",
		EndTime:   "18:00",
		Roles:     map[string]workload.ReplicaBounds{"decode": {MinReplicas: scheduleInt32(2), MaxReplicas: scheduleInt32(4)}},
	}}
	if targets := GetDisaggregatedMetricTargets(scheduledPolicy(schedules)); len(targets["decode"]) == 0 {
		t.Fatal("scheduled role must keep metric targets")
	}
}
