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

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	networking "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func TestGetModelServingStatus(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		expected   string
	}{
		{
			name:       "NoConditions",
			conditions: []metav1.Condition{},
			expected:   "Unknown",
		},
		{
			name: "Available",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelServingAvailable),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Available",
		},
		{
			name: "Progressing",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelServingProgressing),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Progressing",
		},
		{
			name: "Updating",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelServingUpdateInProgress),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Updating",
		},
		{
			name: "AvailableTakesPriorityOverProgressing",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelServingProgressing),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(workload.ModelServingAvailable),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Available",
		},
		{
			name: "UpdateInProgressTakesPriorityOverProgressing",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelServingUpdateInProgress),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(workload.ModelServingProgressing),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Updating",
		},
		{
			name: "ConditionFalseIgnored",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelServingAvailable),
					Status: metav1.ConditionFalse,
				},
			},
			expected: "Unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getModelServingStatus(tt.conditions)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetModelBoosterStatus(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		expected   string
	}{
		{
			name:       "NoConditions",
			conditions: []metav1.Condition{},
			expected:   "Unknown",
		},
		{
			name: "Active",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelStatusConditionTypeActive),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Active",
		},
		{
			name: "Failed",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelStatusConditionTypeFailed),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Failed",
		},
		{
			name: "Initialized",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelStatusConditionTypeInitialized),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Initialized",
		},
		{
			name: "FailedTakesPriorityOverActive",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelStatusConditionTypeActive),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(workload.ModelStatusConditionTypeFailed),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Failed",
		},
		{
			name: "ActiveTakesPriorityOverInitialized",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelStatusConditionTypeInitialized),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(workload.ModelStatusConditionTypeActive),
					Status: metav1.ConditionTrue,
				},
			},
			expected: "Active",
		},
		{
			name: "ConditionFalseIgnored",
			conditions: []metav1.Condition{
				{
					Type:   string(workload.ModelStatusConditionTypeActive),
					Status: metav1.ConditionFalse,
				},
			},
			expected: "Unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getModelBoosterStatus(tt.conditions)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestGetKthenaClient_HonorsKubeconfigEnv verifies the CLI resolves the
// kubeconfig the way kubectl does: a file named by KUBECONFIG wins over
// the home-directory default.
func TestGetKthenaClient_HonorsKubeconfigEnv(t *testing.T) {
	kubeconfig := `apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://127.0.0.1:6553
  name: env-cluster
contexts:
- context:
    cluster: env-cluster
    namespace: kubeconfig-env-namespace
    user: env-user
  name: env-context
current-context: env-context
users:
- name: env-user
  user: {}
`
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(kubeconfig), 0o600); err != nil {
		t.Fatalf("failed to write kubeconfig: %v", err)
	}
	t.Setenv("KUBECONFIG", path)

	_, contextNamespace, err := getKthenaClient()
	assert.NoError(t, err)
	assert.Equal(t, "kubeconfig-env-namespace", contextNamespace)
}

func TestGetListOnlyCommandsRejectPositionalArguments(t *testing.T) {
	for _, name := range []string{"templates", "model-servings", "autoscaling-policies", "model-routes", "model-servers"} {
		t.Run(name, func(t *testing.T) {
			cmd, args, err := GetRootCmd().Find([]string{"get", name, "my-resource"})
			require.NoError(t, err)
			require.Equal(t, name, cmd.Name())
			require.ErrorContains(t, cmd.ValidateArgs(args), "my-resource")
			require.NoError(t, cmd.ValidateArgs(nil))
		})
	}
}

func TestModelServerPorts(t *testing.T) {
	tests := []struct {
		name        string
		defaultPort int32
		endpoints   []networking.Endpoint
		want        string
	}{
		{name: "pod selector", defaultPort: 8000, want: "8000"},
		{name: "explicit endpoint ports", endpoints: []networking.Endpoint{{Port: ptr.To(int32(8002))}, {Port: ptr.To(int32(8001))}, {Port: ptr.To(int32(8002))}}, want: "8001,8002"},
		{name: "endpoint fallback and override", defaultPort: 8000, endpoints: []networking.Endpoint{{}, {Port: ptr.To(int32(8001))}}, want: "8000,8001"},
		{name: "default unused when endpoint overrides it", defaultPort: 8000, endpoints: []networking.Endpoint{{Port: ptr.To(int32(8001))}}, want: "8001"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := networking.ModelServerSpec{WorkloadPort: networking.WorkloadPort{Port: tt.defaultPort}, Endpoints: tt.endpoints}
			if got := modelServerPorts(spec); got != tt.want {
				t.Errorf("modelServerPorts() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestModelRouteNames(t *testing.T) {
	tests := []struct {
		name string
		spec networking.ModelRouteSpec
		want string
	}{
		{name: "base model", spec: networking.ModelRouteSpec{ModelName: "base"}, want: "base"},
		{name: "adapters only", spec: networking.ModelRouteSpec{LoraAdapters: []string{"code", "chat"}}, want: "code,chat"},
		{name: "base model and adapters", spec: networking.ModelRouteSpec{ModelName: "base", LoraAdapters: []string{"code", "chat"}}, want: "base,code,chat"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := modelRouteNames(tt.spec); got != tt.want {
				t.Errorf("modelRouteNames() = %q, want %q", got, tt.want)
			}
		})
	}
}
