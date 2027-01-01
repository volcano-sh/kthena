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
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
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

func TestKubeConfigFlags(t *testing.T) {
	const (
		devServer  = "https://dev.example.invalid"
		prodServer = "https://prod.example.invalid"
	)
	config := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{
			"dev":  {Server: devServer},
			"prod": {Server: prodServer},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"dev":  {Cluster: "dev", Namespace: "dev-workloads"},
			"prod": {Cluster: "prod", Namespace: "prod-workloads"},
		},
		CurrentContext: "dev",
	}
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env-config")
	explicitPath := filepath.Join(dir, "explicit-config")
	missingPath := filepath.Join(dir, "missing")
	require.NoError(t, clientcmd.WriteToFile(config, envPath))
	config.CurrentContext = "prod"
	require.NoError(t, clientcmd.WriteToFile(config, explicitPath))
	t.Setenv("KUBECONFIG", envPath)

	tests := []struct {
		name      string
		args      []string
		server    string
		namespace string
		wantError string
	}{
		{name: "environment default", args: []string{"get", "model-servings"}, server: devServer, namespace: "dev-workloads"},
		{name: "context override", args: []string{"get", "model-servings", "--context", "prod"}, server: prodServer, namespace: "prod-workloads"},
		{name: "explicit file takes precedence", args: []string{"describe", "model-serving", "demo", "--kubeconfig", explicitPath}, server: prodServer, namespace: "prod-workloads"},
		{name: "file and context override", args: []string{"--kubeconfig", explicitPath, "create", "manifest", "--context", "dev"}, server: devServer, namespace: "dev-workloads"},
		{name: "missing context", args: []string{"get", "model-servings", "--context", "unknown"}, wantError: "context \"unknown\" does not exist"},
		{name: "missing explicit file", args: []string{"get", "model-servings", "--kubeconfig", missingPath}, wantError: missingPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := GetRootCmd()
			for _, name := range []string{"kubeconfig", "context"} {
				flag := root.PersistentFlags().Lookup(name)
				require.NotNil(t, flag)
				value, changed := flag.Value.String(), flag.Changed
				t.Cleanup(func() {
					assert.NoError(t, flag.Value.Set(value))
					flag.Changed = changed
				})
			}
			cmd, args, err := root.Find(tt.args)
			require.NoError(t, err)
			require.NoError(t, cmd.ParseFlags(args))

			kubeConfig := newKubeConfig()
			clientConfig, err := kubeConfig.ClientConfig()
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.server, clientConfig.Host)
			namespace, _, err := kubeConfig.Namespace()
			require.NoError(t, err)
			assert.Equal(t, tt.namespace, namespace)
		})
	}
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
