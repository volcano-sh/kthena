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

package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

// Fields left unset must not be sent, otherwise the API server validates or
// stores the zero value instead of applying the CRD default.
func TestUnsetFieldsAreNotSerialized(t *testing.T) {
	tests := []struct {
		name  string
		obj   any
		field string
		want  any // nil means the field must be absent
	}{
		{name: "unset plugin type", obj: PluginSpec{Name: "p"}, field: "type"},
		{name: "unset rolloutStrategy type", obj: RolloutStrategy{}, field: "type"},
		{name: "unset protectionLevel", obj: EvictionStrategySpec{}, field: "protectionLevel"},
		{name: "unset tolerancePercent", obj: AutoscalingPolicySpec{}, field: "tolerancePercent"},
		{name: "explicit zero tolerancePercent", obj: AutoscalingPolicySpec{TolerancePercent: ptr.To(int32(0))}, field: "tolerancePercent", want: float64(0)},
		{name: "set rolloutStrategy type", obj: RolloutStrategy{Type: RoleRollingUpdate}, field: "type", want: "RoleRollingUpdate"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(tt.obj)
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(raw, &got))
			if tt.want == nil {
				assert.NotContains(t, got, tt.field)
				return
			}
			assert.Equal(t, tt.want, got[tt.field])
		})
	}
}
