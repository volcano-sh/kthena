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

package webhook

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

func ptrInt32(v int32) *int32 { return &v }

func TestValidateModelRoute(t *testing.T) {
	weight0 := uint32(0)
	weight20 := uint32(20)
	weight80 := uint32(80)
	invalidHeaderRegex := "["
	invalidURIRegex := "["

	tests := []struct {
		name           string
		modelRoute     *networkingv1alpha1.ModelRoute
		expectValid    bool
		expectedReason string
	}{
		{
			name: "valid model route with model name",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model route with lora adapters",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					LoraAdapters: []string{"adapter1", "adapter2"},
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model route with both model name and lora adapters",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName:    "test-model",
					LoraAdapters: []string{"adapter1"},
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model route with default and zero weights",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ModelServerName: "test-server-1"},
								{ModelServerName: "test-server-2", Weight: &weight0},
							},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model route with external provider target",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ExternalModelProviderName: "openai-provider"},
							},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model route with weighted internal and external targets",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ModelServerName: "test-server", Weight: &weight80},
								{ExternalModelProviderName: "openai-provider", Weight: &weight20},
							},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "invalid model route - missing both model name and lora adapters",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec: Required value: either modelName or loraAdapters must be specified",
		},
		{
			name: "invalid model route - empty string in lora adapters",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					LoraAdapters: []string{"adapter1", "", "adapter3"},
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.loraAdapters[1]: Invalid value: \"\": lora adapter name cannot be an empty string",
		},
		{
			name: "invalid model route - multiple empty strings in lora adapters",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					LoraAdapters: []string{"", "adapter2", ""},
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.loraAdapters[0]: Invalid value: \"\": lora adapter name cannot be an empty string\n  - spec.loraAdapters[2]: Invalid value: \"\": lora adapter name cannot be an empty string",
		},
		{
			name: "invalid model route - all lora adapters are empty",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					LoraAdapters: []string{"", ""},
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.loraAdapters[0]: Invalid value: \"\": lora adapter name cannot be an empty string\n  - spec.loraAdapters[1]: Invalid value: \"\": lora adapter name cannot be an empty string",
		},
		{
			name: "invalid model route - empty model name and empty lora adapters list",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName:    "",
					LoraAdapters: []string{},
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName: "test-server",
								},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec: Required value: either modelName or loraAdapters must be specified",
		},
		{
			name: "invalid model route - rule with empty targetModels",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name:         "empty-targets-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].targetModels: Required value: each rule must have at least one target model",
		},
		{
			name: "invalid model route - multiple rules with empty targetModels",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "valid-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ModelServerName: "test-server"},
							},
						},
						{
							Name:         "empty-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[1].targetModels: Required value: each rule must have at least one target model",
		},
		{
			name: "invalid model route - empty target reference",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ModelServerName: ""},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].targetModels[0]: Invalid value: \"/\": exactly one of modelServerName or externalModelProviderName must be set",
		},
		{
			name: "invalid model route - target has both model server and external provider",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{
									ModelServerName:           "test-server",
									ExternalModelProviderName: "openai-provider",
								},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].targetModels[0]: Invalid value: \"test-server/openai-provider\": exactly one of modelServerName or externalModelProviderName must be set",
		},
		{
			name: "invalid model route - target has neither model server nor external provider",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].targetModels[0]: Invalid value: \"/\": exactly one of modelServerName or externalModelProviderName must be set",
		},
		{
			name: "invalid model route - lora route uses external provider",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					LoraAdapters: []string{"adapter1"},
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ExternalModelProviderName: "openai-provider"},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].targetModels[0].externalModelProviderName: Invalid value: \"openai-provider\": lora routes must target modelServerName",
		},
		{
			name: "invalid model route - all target weights are zero",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ModelServerName: "test-server-1", Weight: &weight0},
								{ModelServerName: "test-server-2", Weight: &weight0},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].targetModels: Invalid value: 0: total weight must be greater than zero",
		},
		{
			name: "invalid model route - invalid header regex",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							ModelMatch: &networkingv1alpha1.ModelMatch{
								Headers: map[string]*networkingv1alpha1.StringMatch{
									"x-user": {Regex: &invalidHeaderRegex},
								},
							},
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ModelServerName: "test-server"},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].modelMatch.headers[x-user].regex: Invalid value: \"[\": error parsing regexp: missing closing ]: `[`",
		},
		{
			name: "invalid model route - invalid uri regex",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						{
							Name: "test-rule",
							ModelMatch: &networkingv1alpha1.ModelMatch{
								Uri: &networkingv1alpha1.StringMatch{
									Regex: &invalidURIRegex,
								},
							},
							TargetModels: []*networkingv1alpha1.TargetModel{
								{ModelServerName: "test-server"},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0].modelMatch.uri.regex: Invalid value: \"[\": error parsing regexp: missing closing ]: `[`",
		},
		{
			name: "invalid model route - nil rule",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					ModelName: "test-model",
					Rules: []*networkingv1alpha1.Rule{
						nil,
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.rules[0]: Invalid value: null: rule must not be nil",
		},
		{
			name: "invalid model route - combined errors: missing model name and empty targetModels",
			modelRoute: &networkingv1alpha1.ModelRoute{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelRoute",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelRouteSpec{
					Rules: []*networkingv1alpha1.Rule{
						{
							Name:         "empty-rule",
							TargetModels: []*networkingv1alpha1.TargetModel{},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec: Required value: either modelName or loraAdapters must be specified\n  - spec.rules[0].targetModels: Required value: each rule must have at least one target model",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, reason := ValidateModelRoute(tt.modelRoute)

			assert.Equal(t, tt.expectValid, allowed, "Expected validation result should match")

			if !tt.expectValid {
				assert.Equal(t, tt.expectedReason, reason, "Error message should match expected reason")
			} else {
				assert.Empty(t, reason, "Reason should be empty for valid model routes")
			}
		})
	}
}

func TestValidateModelRouteRejectsNilTargetModel(t *testing.T) {
	allowed, reason := ValidateModelRoute(&networkingv1alpha1.ModelRoute{
		Spec: networkingv1alpha1.ModelRouteSpec{
			ModelName: "test-model",
			Rules: []*networkingv1alpha1.Rule{{
				TargetModels: []*networkingv1alpha1.TargetModel{nil},
			}},
		},
	})

	assert.False(t, allowed)
	assert.Contains(t, reason, "spec.rules[0].targetModels[0]")
	assert.Contains(t, reason, "target model must not be nil")
}

func TestValidateModelServer(t *testing.T) {
	tests := []struct {
		name           string
		modelServer    *networkingv1alpha1.ModelServer
		expectValid    bool
		expectedReason string
	}{
		{
			name: "valid model server",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{
							"app": "test-server",
						},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model server with pd group",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{
							"app": "test-server",
						},
						PDGroup: &networkingv1alpha1.PDGroup{
							GroupKey: "pd-group",
							PrefillLabels: map[string]string{
								"role": "prefill",
							},
							DecodeLabels: map[string]string{
								"role": "decode",
							},
						},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
				},
			},
			expectValid: true,
		},
		{
			name: "invalid model server - workload selector without workload port",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{
							"app": "test-server",
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.workloadPort.port: Required value: workloadPort.port must be specified when endpoints are not used",
		},
		{
			name: "invalid model server - empty workload selector",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine:  networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{},
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.workloadSelector.matchLabels: Required value: labels must contain at least one label",
		},
		{
			name: "invalid model server - invalid match labels",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{
							"app@name": "test-server",
						},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.workloadSelector.matchLabels: Invalid value: {\"app@name\":\"test-server\"}: invalid selector: key: Invalid value: \"app@name\": name part must consist of alphanumeric characters, '-', '_' or '.', and must start and end with an alphanumeric character (e.g. 'MyName',  or 'my.name',  or '123-abc', regex used for validation is '([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]')",
		},
		{
			name: "invalid model server - empty pd group",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{
							"app": "test-server",
						},
						PDGroup: &networkingv1alpha1.PDGroup{
							GroupKey:      "",
							PrefillLabels: map[string]string{},
							DecodeLabels:  map[string]string{},
						},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.workloadSelector.pdGroup.groupKey: Required value: groupKey must be specified\n  - spec.workloadSelector.pdGroup.prefillLabels: Required value: labels must contain at least one label\n  - spec.workloadSelector.pdGroup.decodeLabels: Required value: labels must contain at least one label",
		},
		{
			name: "valid model server with static endpoints",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "10.0.0.1"},
						{Name: "vllm-1", Address: "vllm-1.example.com", Port: ptrInt32(8001)},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model server with static endpoints and pd group",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						PDGroup: &networkingv1alpha1.PDGroup{
							GroupKey:      "pd-group",
							PrefillLabels: map[string]string{"role": "prefill"},
							DecodeLabels:  map[string]string{"role": "decode"},
						},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "10.0.0.1", Labels: map[string]string{"role": "prefill", "pd-group": "a"}},
						{Name: "vllm-1", Address: "10.0.0.2", Labels: map[string]string{"role": "decode", "pd-group": "a"}},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "invalid model server - neither workload selector nor endpoints",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.workloadSelector: Required value: one of workloadSelector and endpoints must be specified",
		},
		{
			name: "invalid model server - endpoints combined with match labels",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "test-server"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "10.0.0.1"},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints: Forbidden: endpoints and workloadSelector.matchLabels are mutually exclusive",
		},
		{
			name: "invalid model server - duplicated endpoint name and missing address",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "10.0.0.1"},
						{Name: "vllm-0"},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[1].name: Duplicate value: \"vllm-0\"\n  - spec.endpoints[1].address: Required value: address must be specified",
		},
		{
			name: "valid model server - endpoint addresses as IPv6, FQDN and underscore host name",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "fd00::1"},
						{Name: "vllm-1", Address: "vllm.example.com."},
						{Name: "vllm-2", Address: "vllm_2"},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "invalid model server - endpoint address with a port",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "10.0.0.1:8000"},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[0].address: Invalid value: \"10.0.0.1:8000\": must be an IP address or DNS name without a port or URL scheme",
		},
		{
			name: "invalid model server - endpoint address as a URL",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "http://vllm.example.com"},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[0].address: Invalid value: \"http://vllm.example.com\": must be an IP address or DNS name without a port or URL scheme",
		},
		{
			name: "invalid model server - endpoint address as a bracketed IPv6",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort: networkingv1alpha1.WorkloadPort{
						Port: 8000,
					},
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "[fd00::1]"},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[0].address: Invalid value: \"[fd00::1]\": must be an IP address or DNS name without a port or URL scheme",
		},
		{
			name: "invalid model server - endpoint address with a trailing tab",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort:    networkingv1alpha1.WorkloadPort{Port: 8000},
					Endpoints:       []networkingv1alpha1.Endpoint{{Name: "vllm-0", Address: "vllm\t"}},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[0].address: Invalid value: \"vllm\\t\": must be an IP address or DNS name without a port or URL scheme",
		},
		{
			name: "invalid model server - endpoint address with a trailing carriage return",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort:    networkingv1alpha1.WorkloadPort{Port: 8000},
					Endpoints:       []networkingv1alpha1.Endpoint{{Name: "vllm-0", Address: "vllm\r"}},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[0].address: Invalid value: \"vllm\\r\": must be an IP address or DNS name without a port or URL scheme",
		},
		{
			name: "invalid model server - endpoint address with a trailing newline",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadPort:    networkingv1alpha1.WorkloadPort{Port: 8000},
					Endpoints:       []networkingv1alpha1.Endpoint{{Name: "vllm-0", Address: "vllm\n"}},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[0].address: Invalid value: \"vllm\\n\": must be an IP address or DNS name without a port or URL scheme",
		},
		{
			name: "invalid model server - endpoint without any port",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-server",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					Endpoints: []networkingv1alpha1.Endpoint{
						{Name: "vllm-0", Address: "10.0.0.1"},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.endpoints[0].port: Required value: port must be specified when spec.workloadPort.port is unset",
		},
		{
			name: "valid model server with connection pool",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "test-server"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						ConnectionPool: &networkingv1alpha1.ConnectionPool{
							MaxIdleConnections:        ptrInt32(100),
							MaxIdleConnectionsPerHost: ptrInt32(64),
							MaxConnectionsPerHost:     ptrInt32(0),
							IdleTimeout:               &metav1.Duration{Duration: 90 * time.Second},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "invalid connection pool - negative max idle per host",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "test-server"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						ConnectionPool: &networkingv1alpha1.ConnectionPool{
							MaxIdleConnectionsPerHost: ptrInt32(-1),
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.trafficPolicy.connectionPool.maxIdleConnectionsPerHost: Invalid value: -1: must be non-negative",
		},
		{
			name: "invalid connection pool - non-positive idle timeout",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "test-server"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						ConnectionPool: &networkingv1alpha1.ConnectionPool{
							IdleTimeout: &metav1.Duration{Duration: 0},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.trafficPolicy.connectionPool.idleTimeout: Invalid value: 0: must be a positive duration",
		},
		{
			// SGLang with no explicit kvConnector uses the SGLang connector (concurrent
			// prefill-decode); a capped maxConnectionsPerHost would deadlock.
			name: "SGLang with maxConnectionsPerHost cap rejected",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "sglang-capped", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.SGLang,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "sglang-capped"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						ConnectionPool: &networkingv1alpha1.ConnectionPool{
							MaxConnectionsPerHost: ptrInt32(1),
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.trafficPolicy.connectionPool.maxConnectionsPerHost: Invalid value: 1: not supported for SGLang: concurrent prefill-decode requires unlimited per-host connections to avoid deadlock",
		},
		{
			// SGLang with maxConnectionsPerHost unset (0/unlimited) is fine.
			name: "SGLang without maxConnectionsPerHost cap accepted",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "sglang-uncapped", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.SGLang,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "sglang-uncapped"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						ConnectionPool: &networkingv1alpha1.ConnectionPool{
							MaxIdleConnectionsPerHost: ptrInt32(64),
						},
					},
				},
			},
			expectValid: true,
		},
		{
			// SGLang engine with an explicit nixl connector uses serial prefill-decode,
			// so a capped maxConnectionsPerHost is allowed (no deadlock).
			name: "SGLang with explicit nixl connector and maxConnectionsPerHost cap accepted",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "sglang-nixl", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.SGLang,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "sglang-nixl"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					KVConnector:  &networkingv1alpha1.KVConnectorSpec{Type: networkingv1alpha1.ConnectorTypeNIXL},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						ConnectionPool: &networkingv1alpha1.ConnectionPool{
							MaxConnectionsPerHost: ptrInt32(1),
						},
					},
				},
			},
			expectValid: true,
		},
		{
			// vLLM with a capped maxConnectionsPerHost is fine (serial prefill-decode).
			name: "vLLM with maxConnectionsPerHost cap accepted",
			modelServer: &networkingv1alpha1.ModelServer{
				ObjectMeta: metav1.ObjectMeta{Name: "vllm-capped", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "vllm-capped"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						ConnectionPool: &networkingv1alpha1.ConnectionPool{
							MaxConnectionsPerHost: ptrInt32(1),
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid model server with session sticky",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "test-server"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						SessionSticky: &networkingv1alpha1.SessionSticky{
							Sources: []networkingv1alpha1.SessionKeySource{
								{Type: networkingv1alpha1.SessionKeySourceHeader, Name: "X-S"},
							},
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "invalid session sticky empty sources",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "test-server"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						SessionSticky: &networkingv1alpha1.SessionSticky{
							Sources: []networkingv1alpha1.SessionKeySource{},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.trafficPolicy.sessionSticky.sources: Required value: sources must be non-empty when sessionSticky is set",
		},
		{
			name: "invalid session affinity seconds",
			modelServer: &networkingv1alpha1.ModelServer{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "networking.serving.volcano.sh/v1alpha1",
					Kind:       "ModelServer",
				},
				ObjectMeta: metav1.ObjectMeta{Name: "test-server", Namespace: "default"},
				Spec: networkingv1alpha1.ModelServerSpec{
					InferenceEngine: networkingv1alpha1.VLLM,
					WorkloadSelector: &networkingv1alpha1.WorkloadSelector{
						MatchLabels: map[string]string{"app": "test-server"},
					},
					WorkloadPort: networkingv1alpha1.WorkloadPort{Port: 8000},
					TrafficPolicy: &networkingv1alpha1.TrafficPolicy{
						SessionSticky: &networkingv1alpha1.SessionSticky{
							SessionAffinitySeconds: func() *int32 { v := int32(0); return &v }(),
							Sources: []networkingv1alpha1.SessionKeySource{
								{Type: networkingv1alpha1.SessionKeySourceQuery, Name: "s"},
							},
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.trafficPolicy.sessionSticky.sessionAffinitySeconds: Invalid value: 0: must be >= 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, reason := ValidateModelServer(tt.modelServer)

			assert.Equal(t, tt.expectValid, allowed, "Expected validation result should match")

			if !tt.expectValid {
				assert.Equal(t, tt.expectedReason, reason, "Error message should match expected reason")
			} else {
				assert.Empty(t, reason, "Reason should be empty for valid model servers")
			}
		})
	}
}

func TestValidateExternalModelProvider(t *testing.T) {
	optionalTrue := true

	tests := []struct {
		name           string
		provider       *networkingv1alpha1.ExternalModelProvider
		expectValid    bool
		expectedReason string
	}{
		{
			name: "valid openai provider",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "openai-provider",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					Model:        ptrString("gpt-4o-mini"),
					BaseURL:      "https://api.openai.com/v1",
					Auth: &networkingv1alpha1.ProviderAuth{
						SecretRef: corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "openai-api-key"},
							Key:                  "apiKey",
						},
					},
				},
			},
			expectValid: true,
		},
		{
			name: "valid anthropic provider with version header",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "anthropic-provider",
					Namespace: "default",
				},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.Anthropic,
					Model:        ptrString("claude-sonnet"),
					BaseURL:      "https://api.anthropic.com",
					Auth: &networkingv1alpha1.ProviderAuth{
						Scheme: networkingv1alpha1.ProviderAuthSchemeBearer,
						SecretRef: corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "anthropic-api-key"},
							Key:                  "apiKey",
						},
					},
					Headers: map[string]string{
						"anthropic-version": "2023-06-01",
					},
				},
			},
			expectValid: true,
		},
		{
			name: "invalid provider - unsupported auth scheme",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.Anthropic,
					BaseURL:      "https://api.example.com",
					Auth: &networkingv1alpha1.ProviderAuth{
						Scheme: "Basic",
						SecretRef: corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "provider-secret"},
							Key:                  "apiKey",
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.auth.scheme: Unsupported value: \"Basic\": supported values: \"Bearer\", \"APIKey\"",
		},
		{
			name: "invalid provider - http baseURL",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					BaseURL:      "http://api.example.com",
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.baseURL: Invalid value: \"http://api.example.com\": baseURL must use https",
		},
		{
			name: "invalid provider - url contains userinfo query and fragment",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					BaseURL:      "https://user@example.com/v1?debug=true#frag",
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.baseURL: Invalid value: \"https://user@example.com/v1?debug=true#frag\": baseURL must not contain userinfo, query, or fragment",
		},
		{
			name: "invalid provider - reserved static authorization header",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					BaseURL:      "https://api.example.com/v1",
					Headers: map[string]string{
						"authorization": "Bearer unsafe",
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.headers[authorization]: Invalid value: \"authorization\": header is reserved and cannot be configured as a static header",
		},
		{
			name: "invalid provider - reserved static x-api-key header",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.Anthropic,
					BaseURL:      "https://api.anthropic.com",
					Headers: map[string]string{
						"X-API-Key": "unsafe",
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.headers[X-API-Key]: Invalid value: \"X-API-Key\": header is reserved and cannot be configured as a static header",
		},
		{
			name: "invalid provider - malformed static header name",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					BaseURL:      "https://api.example.com/v1",
					Headers: map[string]string{
						"Bad Header": "value",
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.headers[Bad Header]: Invalid value: \"Bad Header\": header name is invalid",
		},
		{
			name: "invalid provider - static header value contains newline",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					BaseURL:      "https://api.example.com/v1",
					Headers: map[string]string{
						"X-Tenant": "tenant-a\r\nX-Injected: true",
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.headers[X-Tenant]: Invalid value: \"tenant-a\\r\\nX-Injected: true\": header value must be a valid HTTP header field value",
		},
		{
			name: "invalid provider - static header value contains DEL",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					BaseURL:      "https://api.example.com/v1",
					Headers: map[string]string{
						"X-Tenant": "tenant-a\x7f",
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.headers[X-Tenant]: Invalid value: \"tenant-a\\x7f\": header value must be a valid HTTP header field value",
		},
		{
			name: "invalid provider - optional secret ref",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					ProviderType: networkingv1alpha1.OpenAI,
					BaseURL:      "https://api.example.com/v1",
					Auth: &networkingv1alpha1.ProviderAuth{
						SecretRef: corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "openai-api-key"},
							Key:                  "apiKey",
							Optional:             &optionalTrue,
						},
					},
				},
			},
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.auth.secretRef.optional: Invalid value: true: optional must be false or unset",
		},
		{
			name: "invalid provider - multiple validation errors use separate lines",
			provider: &networkingv1alpha1.ExternalModelProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-provider", Namespace: "default"},
				Spec: networkingv1alpha1.ExternalModelProviderSpec{
					BaseURL: "http://api.example.com",
					Auth: &networkingv1alpha1.ProviderAuth{
						SecretRef: corev1.SecretKeySelector{},
					},
				},
			},
			expectValid: false,
			expectedReason: "validation failed:\n" +
				"  - spec.baseURL: Invalid value: \"http://api.example.com\": baseURL must use https\n" +
				"  - spec.auth.secretRef.name: Required value: secret name is required\n" +
				"  - spec.auth.secretRef.key: Required value: secret key is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, reason := ValidateExternalModelProvider(tt.provider)

			assert.Equal(t, tt.expectValid, allowed, "Expected validation result should match")
			if !tt.expectValid {
				assert.Equal(t, tt.expectedReason, reason, "Error message should match expected reason")
			} else {
				assert.Empty(t, reason, "Reason should be empty for valid providers")
			}
		})
	}
}

func ptrString(value string) *string {
	return &value
}

func validSchedulerProfile(name string) *networkingv1alpha1.SchedulerProfile {
	return &networkingv1alpha1.SchedulerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: networkingv1alpha1.SchedulerProfileSpec{
			PluginConfig: []networkingv1alpha1.PluginConfig{
				{Name: "least-request", Args: runtime.RawExtension{Raw: []byte(`{"maxWaitingRequests": 10}`)}},
			},
			Plugins: networkingv1alpha1.Plugins{
				Filter: []string{"least-request"},
				Score:  []networkingv1alpha1.PluginWithWeight{{Name: "prefix-cache", Weight: 1}},
			},
		},
	}
}

func TestValidateSchedulerProfile(t *testing.T) {
	tests := []struct {
		name           string
		profile        *networkingv1alpha1.SchedulerProfile
		expectValid    bool
		expectedReason string
	}{
		{
			name:        "valid scheduler profile",
			profile:     validSchedulerProfile("valid"),
			expectValid: true,
		},
		{
			name: "valid profile with random as the only score plugin",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("random-only")
				p.Spec.PluginConfig = nil
				p.Spec.Plugins.Filter = nil
				p.Spec.Plugins.Score = []networkingv1alpha1.PluginWithWeight{{Name: "random", Weight: 1}}
				return p
			}(),
			expectValid: true,
		},
		{
			name: "unknown plugin in pluginConfig",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("unknown-config")
				p.Spec.PluginConfig[0].Name = "no-such-plugin"
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.pluginConfig[0].name: Invalid value: \"no-such-plugin\": unknown plugin name",
		},
		{
			name: "duplicate pluginConfig entries",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("duplicate-config")
				p.Spec.PluginConfig = append(p.Spec.PluginConfig,
					networkingv1alpha1.PluginConfig{Name: "least-request"})
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.pluginConfig[1].name: Duplicate value: \"least-request\"",
		},
		{
			name: "invalid plugin args",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("bad-args")
				p.Spec.PluginConfig[0] = networkingv1alpha1.PluginConfig{
					Name: "kvcache-aware", Args: runtime.RawExtension{Raw: []byte(`{"indexMode": "bogus"}`)},
				}
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.pluginConfig[0].args: Invalid value: \"{\\\"indexMode\\\": \\\"bogus\\\"}\": indexMode must be \"redis\" or \"memory\", got \"bogus\"",
		},
		{
			name: "unknown filter plugin",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("unknown-filter")
				p.Spec.Plugins.Filter = []string{"no-such-plugin"}
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.plugins.filter[0]: Invalid value: \"no-such-plugin\": unknown plugin name",
		},
		{
			name: "score plugin used as filter",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("filter-role")
				p.Spec.Plugins.Filter = []string{"prefix-cache"}
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.plugins.filter[0]: Invalid value: \"prefix-cache\": plugin \"prefix-cache\" cannot be used as a filter",
		},
		{
			name: "unknown score plugin",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("unknown-score")
				p.Spec.Plugins.Score = []networkingv1alpha1.PluginWithWeight{{Name: "no-such-plugin", Weight: 1}}
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.plugins.score[0].name: Invalid value: \"no-such-plugin\": unknown plugin name",
		},
		{
			name: "duplicate score plugin",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("duplicate-score")
				p.Spec.Plugins.Score = []networkingv1alpha1.PluginWithWeight{
					{Name: "prefix-cache", Weight: 1},
					{Name: "prefix-cache", Weight: 2},
				}
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.plugins.score[1].name: Duplicate value: \"prefix-cache\"",
		},
		{
			name: "non-positive score weight",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("zero-weight")
				p.Spec.Plugins.Score = []networkingv1alpha1.PluginWithWeight{{Name: "prefix-cache", Weight: 0}}
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.plugins.score[0].weight: Invalid value: 0: must be greater than 0",
		},
		{
			name: "random mixed with other score plugins",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("random-mixed")
				p.Spec.Plugins.Score = []networkingv1alpha1.PluginWithWeight{
					{Name: "random", Weight: 1},
					{Name: "prefix-cache", Weight: 1},
				}
				return p
			}(),
			expectValid:    false,
			expectedReason: "validation failed:\n  - spec.plugins.score: Invalid value: [\"random\",\"prefix-cache\"]: the random plugin must be the only score plugin",
		},
		{
			name: "multiple errors reported together",
			profile: func() *networkingv1alpha1.SchedulerProfile {
				p := validSchedulerProfile("multi-error")
				p.Spec.PluginConfig[0].Name = "no-such-plugin"
				p.Spec.Plugins.Score[0].Weight = 0
				return p
			}(),
			expectValid: false,
			expectedReason: "validation failed:\n" +
				"  - spec.pluginConfig[0].name: Invalid value: \"no-such-plugin\": unknown plugin name\n" +
				"  - spec.plugins.score[0].weight: Invalid value: 0: must be greater than 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, reason := ValidateSchedulerProfile(tt.profile)

			assert.Equal(t, tt.expectValid, allowed, "Expected validation result should match")
			if !tt.expectValid {
				assert.Equal(t, tt.expectedReason, reason, "Error message should match expected reason")
			} else {
				assert.Empty(t, reason, "Reason should be empty for valid profiles")
			}
		})
	}
}
