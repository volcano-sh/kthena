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
	"testing"
	"time"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func weekdaySchedule() workload.AutoscalingSchedule {
	return workload.AutoscalingSchedule{
		Name:        "weekday-peak",
		Timezone:    "Asia/Shanghai",
		DaysOfWeek:  []string{"Mon", "Tue", "Wed", "Thu", "Fri"},
		StartTime:   "09:00",
		EndTime:     "18:00",
		MinReplicas: int32Ptr(4),
		MaxReplicas: int32Ptr(12),
	}
}

func TestResolveSchedule(t *testing.T) {
	schedules := []workload.AutoscalingSchedule{weekdaySchedule()}
	// 2026-12-14 is a Monday. 02:00 UTC is 10:00 in Asia/Shanghai.
	monday := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)

	active, err := ResolveSchedule(schedules, monday)
	if err != nil {
		t.Fatalf("ResolveSchedule: %v", err)
	}
	if active == nil || active.Name != "weekday-peak" {
		t.Fatalf("want weekday-peak, got %+v", active)
	}

	// 15:00 UTC is 23:00 in Asia/Shanghai: outside the window.
	outside := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	if active, err = ResolveSchedule(schedules, outside); err != nil {
		t.Fatalf("ResolveSchedule: %v", err)
	}
	if active != nil {
		t.Fatalf("want no active schedule, got %+v", active)
	}

	// Saturday 10:00 Shanghai must not match a weekday schedule.
	saturday := time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	if active, err = ResolveSchedule(schedules, saturday); err != nil {
		t.Fatalf("ResolveSchedule: %v", err)
	}
	if active != nil {
		t.Fatalf("want no active schedule on Saturday, got %+v", active)
	}
}

func TestResolveScheduleBoundaries(t *testing.T) {
	schedules := []workload.AutoscalingSchedule{{
		Name:      "boundary",
		StartTime: "09:00",
		EndTime:   "18:00",
	}}

	cases := []struct {
		name     string
		now      time.Time
		wantName string
	}{
		{"start inclusive", time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC), "boundary"},
		{"before start", time.Date(2026, 12, 14, 8, 59, 0, 0, time.UTC), ""},
		{"inside", time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), "boundary"},
		{"end exclusive", time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			active, err := ResolveSchedule(schedules, tc.now)
			if err != nil {
				t.Fatalf("ResolveSchedule: %v", err)
			}
			got := ""
			if active != nil {
				got = active.Name
			}
			if got != tc.wantName {
				t.Fatalf("active = %q, want %q", got, tc.wantName)
			}
		})
	}
}

func TestNextTransition(t *testing.T) {
	schedules := []workload.AutoscalingSchedule{{
		Name:      "daily",
		StartTime: "09:00",
		EndTime:   "18:00",
	}}
	beforeStart := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	if got := NextTransition(schedules, beforeStart); got != time.Hour {
		t.Fatalf("NextTransition = %s, want 1h", got)
	}
	afterEnd := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	if got := NextTransition(schedules, afterEnd); got != 13*time.Hour {
		t.Fatalf("NextTransition = %s, want 13h", got)
	}
	if got := NextTransition(nil, beforeStart); got != 0 {
		t.Fatalf("NextTransition(nil) = %s, want 0", got)
	}
}

func TestValidateSchedules(t *testing.T) {
	roleNames := map[string]struct{}{"prefill": {}, "decode": {}}
	cases := []struct {
		name      string
		schedules []workload.AutoscalingSchedule
		wantErr   bool
	}{
		{name: "valid", schedules: []workload.AutoscalingSchedule{weekdaySchedule()}},
		{name: "duplicate name", schedules: []workload.AutoscalingSchedule{
			weekdaySchedule(), func() workload.AutoscalingSchedule {
				s := weekdaySchedule()
				s.StartTime = "19:00"
				s.EndTime = "20:00"
				return s
			}(),
		}, wantErr: true},
		{name: "invalid time", schedules: []workload.AutoscalingSchedule{{Name: "x", StartTime: "9am", EndTime: "18:00"}}, wantErr: true},
		{name: "start after end", schedules: []workload.AutoscalingSchedule{{Name: "x", StartTime: "18:00", EndTime: "09:00"}}, wantErr: true},
		{name: "invalid timezone", schedules: []workload.AutoscalingSchedule{{Name: "x", Timezone: "Mars/Base", StartTime: "09:00", EndTime: "18:00"}}, wantErr: true},
		{name: "min above max", schedules: []workload.AutoscalingSchedule{{Name: "x", StartTime: "09:00", EndTime: "18:00", MinReplicas: int32Ptr(5), MaxReplicas: int32Ptr(2)}}, wantErr: true},
		{name: "missing bounds", schedules: []workload.AutoscalingSchedule{{Name: "x", StartTime: "09:00", EndTime: "18:00"}}, wantErr: true},
		{name: "unknown role", schedules: []workload.AutoscalingSchedule{{Name: "x", StartTime: "09:00", EndTime: "18:00", Roles: map[string]workload.ReplicaBounds{"other": {MinReplicas: int32Ptr(1), MaxReplicas: int32Ptr(2)}}}}, wantErr: true},
		{name: "overlapping windows", schedules: []workload.AutoscalingSchedule{
			{Name: "a", StartTime: "09:00", EndTime: "18:00", MinReplicas: int32Ptr(1), MaxReplicas: int32Ptr(2)},
			{Name: "b", StartTime: "12:00", EndTime: "20:00", MinReplicas: int32Ptr(1), MaxReplicas: int32Ptr(2)},
		}, wantErr: true},
		{name: "disjoint windows", schedules: []workload.AutoscalingSchedule{
			{Name: "a", StartTime: "09:00", EndTime: "12:00", MinReplicas: int32Ptr(1), MaxReplicas: int32Ptr(2)},
			{Name: "b", StartTime: "12:00", EndTime: "18:00", MinReplicas: int32Ptr(2), MaxReplicas: int32Ptr(3)},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := ValidateSchedules(tc.schedules, roleNames)
			if tc.wantErr && len(errs) == 0 {
				t.Fatalf("want validation error, got none")
			}
			if !tc.wantErr && len(errs) > 0 {
				t.Fatalf("unexpected validation errors: %v", errs)
			}
		})
	}
}
