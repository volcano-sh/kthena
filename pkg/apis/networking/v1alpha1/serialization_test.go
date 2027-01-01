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
)

// Fields left unset must not be sent, otherwise the API server validates the
// zero value instead of applying the CRD rules for an omitted field.
func TestUnsetFieldsAreNotSerialized(t *testing.T) {
	tests := []struct {
		name string
		obj  any
		want string
	}{
		{
			name: "ModelServer workloadPort",
			obj:  ModelServerSpec{InferenceEngine: VLLM},
			want: `{"inferenceEngine":"vLLM"}`,
		},
		{
			name: "ModelRoute rateLimit unit",
			obj:  RateLimit{},
			want: `{}`,
		},
		{
			name: "set workloadPort is kept",
			obj:  ModelServerSpec{InferenceEngine: VLLM, WorkloadPort: WorkloadPort{Port: 8000}},
			want: `{"inferenceEngine":"vLLM","workloadPort":{"port":8000}}`,
		},
		{
			name: "set rateLimit unit is kept",
			obj:  RateLimit{Unit: Minute},
			want: `{"unit":"minute"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.obj)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}
