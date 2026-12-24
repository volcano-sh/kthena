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
	"fmt"
	"math"
	"strings"
	"time"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

const (
	scheduleClockLayout = "15:04"
	scheduleLookahead   = 7
)

var scheduleWeekdays = map[string]struct{}{
	"Mon": {}, "Tue": {}, "Wed": {}, "Thu": {}, "Fri": {}, "Sat": {}, "Sun": {},
}

// ResolveSchedule returns the schedule active at now, or nil when no window
// matches. Overlapping windows are a configuration error.
func ResolveSchedule(schedules []workload.AutoscalingSchedule, now time.Time) (*workload.AutoscalingSchedule, error) {
	var active *workload.AutoscalingSchedule
	for i := range schedules {
		s := &schedules[i]
		loc, err := scheduleLocation(s.Timezone)
		if err != nil {
			return nil, err
		}
		local := now.In(loc)
		if !scheduleDayMatches(local.Weekday(), s.DaysOfWeek) {
			continue
		}
		start, err := parseScheduleClock(s.StartTime)
		if err != nil {
			return nil, fmt.Errorf("schedule %q: %w", s.Name, err)
		}
		end, err := parseScheduleClock(s.EndTime)
		if err != nil {
			return nil, fmt.Errorf("schedule %q: %w", s.Name, err)
		}
		if start >= end {
			return nil, fmt.Errorf("schedule %q: startTime must be before endTime", s.Name)
		}
		minute := local.Hour()*60 + local.Minute()
		if minute < start || minute >= end {
			continue
		}
		if active != nil {
			return nil, fmt.Errorf("schedules %q and %q overlap at the current time", active.Name, s.Name)
		}
		active = s
	}
	return active, nil
}

// NextTransition returns the duration until the next window boundary, or 0 when
// there are no schedules.
func NextTransition(schedules []workload.AutoscalingSchedule, now time.Time) time.Duration {
	best := time.Duration(math.MaxInt64)
	for i := range schedules {
		s := &schedules[i]
		loc, err := scheduleLocation(s.Timezone)
		if err != nil {
			continue
		}
		start, err := parseScheduleClock(s.StartTime)
		if err != nil {
			continue
		}
		end, err := parseScheduleClock(s.EndTime)
		if err != nil {
			continue
		}
		for day := 0; day <= scheduleLookahead; day++ {
			localDay := now.In(loc).AddDate(0, 0, day)
			if !scheduleDayMatches(localDay.Weekday(), s.DaysOfWeek) {
				continue
			}
			for _, minute := range []int{start, end} {
				boundary := time.Date(localDay.Year(), localDay.Month(), localDay.Day(),
					minute/60, minute%60, 0, 0, loc)
				if !boundary.After(now) {
					continue
				}
				if delta := boundary.Sub(now); delta < best {
					best = delta
				}
			}
		}
	}
	if best == time.Duration(math.MaxInt64) {
		return 0
	}
	return best
}

// ValidateSchedules validates schedule windows. roleNames is non-nil for a
// DisaggregatedTarget, where per-role bounds must reference an existing role.
func ValidateSchedules(schedules []workload.AutoscalingSchedule, roleNames map[string]struct{}) []error {
	var errs []error
	seen := make(map[string]struct{}, len(schedules))
	timezone := ""
	for i := range schedules {
		s := &schedules[i]
		if s.Name == "" {
			errs = append(errs, fmt.Errorf("schedules[%d].name is required", i))
		} else if _, ok := seen[s.Name]; ok {
			errs = append(errs, fmt.Errorf("schedules[%d].name %q is duplicated", i, s.Name))
		}
		seen[s.Name] = struct{}{}

		loc, err := scheduleLocation(s.Timezone)
		if err != nil {
			errs = append(errs, fmt.Errorf("schedule %q: %w", s.Name, err))
			continue
		}
		if timezone == "" {
			timezone = loc.String()
		} else if timezone != loc.String() {
			errs = append(errs, fmt.Errorf("schedule %q: all schedules must use the same timezone", s.Name))
		}

		for _, day := range s.DaysOfWeek {
			if _, ok := scheduleWeekdays[day]; !ok {
				errs = append(errs, fmt.Errorf("schedule %q: invalid daysOfWeek value %q", s.Name, day))
			}
		}
		start, startErr := parseScheduleClock(s.StartTime)
		end, endErr := parseScheduleClock(s.EndTime)
		if startErr != nil {
			errs = append(errs, fmt.Errorf("schedule %q: %w", s.Name, startErr))
		}
		if endErr != nil {
			errs = append(errs, fmt.Errorf("schedule %q: %w", s.Name, endErr))
		}
		if startErr == nil && endErr == nil && start >= end {
			errs = append(errs, fmt.Errorf("schedule %q: startTime must be before endTime", s.Name))
		}
		if s.MinReplicas != nil && *s.MinReplicas < 0 {
			errs = append(errs, fmt.Errorf("schedule %q: minReplicas must be >= 0", s.Name))
		}
		if s.MaxReplicas != nil && *s.MaxReplicas < 1 {
			errs = append(errs, fmt.Errorf("schedule %q: maxReplicas must be >= 1", s.Name))
		}
		if s.MinReplicas != nil && s.MaxReplicas != nil && *s.MinReplicas > *s.MaxReplicas {
			errs = append(errs, fmt.Errorf("schedule %q: minReplicas must be <= maxReplicas", s.Name))
		}
		if s.MinReplicas == nil && s.MaxReplicas == nil && len(s.Roles) == 0 {
			errs = append(errs, fmt.Errorf("schedule %q: minReplicas, maxReplicas or roles is required", s.Name))
		}
		for role, bounds := range s.Roles {
			if roleNames != nil {
				if _, ok := roleNames[role]; !ok {
					errs = append(errs, fmt.Errorf("schedule %q: unknown role %q", s.Name, role))
				}
			}
			if bounds.MinReplicas != nil && bounds.MaxReplicas != nil && *bounds.MinReplicas > *bounds.MaxReplicas {
				errs = append(errs, fmt.Errorf("schedule %q: role %q minReplicas must be <= maxReplicas", s.Name, role))
			}
		}
	}

	for i := 0; i < len(schedules); i++ {
		for j := i + 1; j < len(schedules); j++ {
			if schedulesOverlap(&schedules[i], &schedules[j]) {
				errs = append(errs, fmt.Errorf("schedules %q and %q overlap", schedules[i].Name, schedules[j].Name))
			}
		}
	}
	return errs
}

func schedulesOverlap(a, b *workload.AutoscalingSchedule) bool {
	startA, errA := parseScheduleClock(a.StartTime)
	endA, errEndA := parseScheduleClock(a.EndTime)
	startB, errB := parseScheduleClock(b.StartTime)
	endB, errEndB := parseScheduleClock(b.EndTime)
	if errA != nil || errEndA != nil || errB != nil || errEndB != nil || startA >= endA || startB >= endB {
		return false
	}
	if !scheduleDaysIntersect(a.DaysOfWeek, b.DaysOfWeek) {
		return false
	}
	return startA < endB && startB < endA
}

func scheduleDaysIntersect(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(a))
	for _, day := range a {
		set[day] = struct{}{}
	}
	for _, day := range b {
		if _, ok := set[day]; ok {
			return true
		}
	}
	return false
}

func scheduleDayMatches(weekday time.Weekday, days []string) bool {
	if len(days) == 0 {
		return true
	}
	short := weekday.String()[:3]
	for _, day := range days {
		if strings.EqualFold(day, short) {
			return true
		}
	}
	return false
}

func scheduleLocation(timezone string) (*time.Location, error) {
	if timezone == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", timezone, err)
	}
	return loc, nil
}

func parseScheduleClock(value string) (int, error) {
	parsed, err := time.Parse(scheduleClockLayout, value)
	if err != nil {
		return 0, fmt.Errorf("invalid time %q, want HH:MM", value)
	}
	return parsed.Hour()*60 + parsed.Minute(), nil
}
