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
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func TestParseMaxSkewPercent(t *testing.T) {
	tests := []struct {
		name  string
		value *intstr.IntOrString
		want  int
	}{
		{name: "minimum", value: ptr.To(intstr.FromString("1%")), want: 1},
		{name: "maximum", value: ptr.To(intstr.FromString("100%")), want: 100},
		{name: "leading zero", value: ptr.To(intstr.FromString("05%")), want: 5},
		{name: "missing"},
		{name: "integer", value: ptr.To(intstr.FromInt(10))},
		{name: "missing suffix", value: ptr.To(intstr.FromString("10"))},
		{name: "zero", value: ptr.To(intstr.FromString("0%"))},
		{name: "above maximum", value: ptr.To(intstr.FromString("101%"))},
		{name: "fraction", value: ptr.To(intstr.FromString("2.5%"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMaxSkewPercent(tt.value)
			if got != tt.want || (err != nil) != (tt.want == 0) {
				t.Fatalf("ParseMaxSkewPercent(%v) = %d, %v; want %d (invalid: %t)", tt.value, got, err, tt.want, tt.want == 0)
			}
		})
	}
}
