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

package controller_manager

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
)

const expectedModelBoosterDeprecationWarning = "ModelBooster is deprecated in v1.1; Use ModelServing, ModelServer, and ModelRoute. " +
	"Removal is no earlier than v1.5."

func createModelServingWithMaxUnavailable(name string, replicas int32, maxUnavailable int32) *workload.ModelServing {
	ms := createBasicModelServing(name, replicas, 1)
	ms.Spec.RolloutStrategy = &workload.RolloutStrategy{
		Type: workload.ServingGroupRollingUpdate,
		RollingUpdateConfiguration: &workload.RollingUpdateConfiguration{
			MaxUnavailable: ptr.To(intstr.FromInt32(maxUnavailable)),
		},
	}
	return ms
}

type recordingWarningHandler struct {
	mu       sync.Mutex
	warnings []string
}

func (h *recordingWarningHandler) HandleWarningHeader(_ int, _ string, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.warnings = append(h.warnings, message)
}

func (h *recordingWarningHandler) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.warnings = nil
}

func (h *recordingWarningHandler) contains(message string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, warning := range h.warnings {
		if warning == message {
			return true
		}
	}
	return false
}

// TestWebhook tests that the webhooks (validation and mutation) work as expected.
func TestWebhook(t *testing.T) {
	ctx, _, _ := setupControllerManagerE2ETest(t)
	warningHandler := &recordingWarningHandler{}
	config, err := utils.GetKubeConfig()
	require.NoError(t, err, "Failed to get kubeconfig")
	config.WarningHandler = warningHandler
	kthenaClient, err := clientset.NewForConfig(config)
	require.NoError(t, err, "Failed to create Kthena client")

	// waiting for webhook to be ready before running tests
	waitForWebhookReady(t, ctx, kthenaClient, testNamespace)

	testCases := []struct {
		name          string
		resource      metav1.Object
		expectError   bool
		errorMsg      string
		checkMutation func(t *testing.T, obj interface{})
		expectWarning bool
	}{
		{
			name:        "Invalid ModelBooster (replicas too large)",
			resource:    createInvalidModel(),
			expectError: true,
			errorMsg:    "replicas",
		},
		{
			name:          "Valid ModelBooster (DryRun)",
			resource:      createValidModelBoosterForWebhookTest(),
			expectError:   false,
			expectWarning: true,
		},
		{
			name:        "Invalid AutoscalingPolicy (duplicate metric names)",
			resource:    createInvalidAutoscalingPolicy(),
			expectError: true,
			errorMsg:    "duplicate metric name",
		},
		{
			name:        "Invalid AutoscalingPolicy (negative target value)",
			resource:    createAutoscalingPolicyWithNegativeTarget(),
			expectError: true,
			errorMsg:    "metric target value must be greater than 0",
		},
		{
			name:        "AutoscalingPolicy Mutation (defaulting behavior)",
			resource:    createAutoscalingPolicyWithEmptyBehavior(),
			expectError: false,
			checkMutation: func(t *testing.T, obj interface{}) {
				policy := obj.(*workload.AutoscalingPolicy)
				assert.NotNil(t, policy.Spec.Behavior.ScaleDown)
				assert.NotNil(t, policy.Spec.Behavior.ScaleUp)
				if policy.Spec.Behavior.ScaleDown.StabilizationWindow != nil {
					assert.Equal(t, 5*time.Minute, policy.Spec.Behavior.ScaleDown.StabilizationWindow.Duration)
				}
			},
		},
		{
			name:        "Invalid ModelServing (negative replicas)",
			resource:    createInvalidModelServing(),
			expectError: true,
			errorMsg:    "should be a non-negative integer",
		},
		{
			name:        "Invalid ModelServing (maxUnavailable above replicas)",
			resource:    createModelServingWithMaxUnavailable("webhook-max-unavailable", 2, 3),
			expectError: true,
			errorMsg:    "maxUnavailable cannot be greater than replicas",
		},
		{
			name:     "Valid ModelServing (zero replicas skip replica-bound budget checks)",
			resource: createModelServingWithMaxUnavailable("webhook-zero-replicas", 0, 3),
		},
		{
			name:        "Invalid ModelServing (bootstrapAccelerateStrategy unknown role)",
			resource:    createInvalidBootstrapModelServingUnknownRole(),
			expectError: true,
			errorMsg:    "does not exist in spec.template.roles",
		},
		{
			name:        "Invalid ModelServing (managed modelexpress plugin in spec.plugins)",
			resource:    createInvalidBootstrapModelServingManagedPlugin(),
			expectError: true,
			errorMsg:    "plugin modelexpress is managed by spec.bootstrapAccelerateStrategy",
		},
		{
			name:        "Invalid ModelServing (bootstrapAccelerateStrategy missing engine container)",
			resource:    createInvalidBootstrapModelServingMissingEngineContainer(),
			expectError: true,
			errorMsg:    "must contain one of the ModelExpress engine containers",
		},
		{
			name:        "Invalid ModelServing (bootstrapAccelerateStrategy zero initialSeedReplicas)",
			resource:    createInvalidBootstrapModelServingInvalidSeed(),
			expectError: true,
			errorMsg:    "must be a positive integer",
		},
		{
			name:        "Invalid ModelServing (bootstrapAccelerateStrategy invalid readyURL)",
			resource:    createInvalidBootstrapModelServingInvalidReadyURL(),
			expectError: true,
			errorMsg:    "must be an absolute http or https URL",
		},
		{
			name:        "Valid ModelServing with BootstrapAccelerateStrategy (DryRun)",
			resource:    createValidBootstrapModelServingForWebhookTest(),
			expectError: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			warningHandler.reset()
			var err error
			var created interface{}

			switch r := tc.resource.(type) {
			case *workload.ModelBooster:
				created, err = kthenaClient.WorkloadV1alpha1().ModelBoosters(testNamespace).Create(ctx, r, metav1.CreateOptions{DryRun: []string{"All"}})
			case *workload.AutoscalingPolicy:
				created, err = kthenaClient.WorkloadV1alpha1().AutoscalingPolicies(testNamespace).Create(ctx, r, metav1.CreateOptions{DryRun: []string{"All"}})
			case *workload.ModelServing:
				created, err = kthenaClient.WorkloadV1alpha1().ModelServings(testNamespace).Create(ctx, r, metav1.CreateOptions{DryRun: []string{"All"}})
			default:
				t.Fatalf("Unknown resource type: %T", tc.resource)
			}

			if tc.expectError {
				require.Error(t, err, "Expected validation error")
				assert.Contains(t, err.Error(), tc.errorMsg)
			} else {
				require.NoError(t, err, "Failed to create resource")
				if tc.checkMutation != nil {
					tc.checkMutation(t, created)
				}
			}
			if tc.expectWarning {
				assert.True(t, warningHandler.contains(expectedModelBoosterDeprecationWarning),
					"Expected ModelBooster deprecation warning")
			}
		})
	}
}

// TestEvictionBudgetProtectionLevel exercises admission through the API server
// for creation and updates with each incompatible budget field.
func TestEvictionBudgetProtectionLevel(t *testing.T) {
	ctx, client, _ := setupControllerManagerE2ETest(t)
	resources := client.WorkloadV1alpha1().ModelServings(testNamespace)
	for _, tc := range []struct {
		name  string
		level workload.ProtectionLevelType
		field string
	}{
		{"group-role-min", workload.ProtectionLevelServingGroup, "roleMinAvailable"},
		{"group-role-max", workload.ProtectionLevelServingGroup, "roleMaxUnavailable"},
		{"role-group-min", workload.ProtectionLevelRole, "minAvailable"},
		{"role-group-max", workload.ProtectionLevelRole, "maxUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := createBasicModelServing("eviction-"+tc.name, 1, 1)
			strategy := &workload.EvictionStrategySpec{ProtectionLevel: tc.level}
			if tc.level == workload.ProtectionLevelRole {
				strategy.RoleMinAvailable = map[string]intstr.IntOrString{"prefill": intstr.FromInt(0)}
			} else {
				strategy.MinAvailable = ptr.To(intstr.FromInt(0))
			}
			ms.Spec.RolloutStrategy.EvictionStrategy = strategy
			invalid := ms.DeepCopy()
			budget := invalid.Spec.RolloutStrategy.EvictionStrategy
			switch tc.field {
			case "roleMinAvailable":
				budget.RoleMinAvailable = map[string]intstr.IntOrString{"prefill": intstr.FromInt(0)}
			case "roleMaxUnavailable":
				budget.RoleMaxUnavailable = map[string]intstr.IntOrString{"prefill": intstr.FromInt(0)}
			case "minAvailable":
				budget.MinAvailable = ptr.To(intstr.FromInt(0))
			case "maxUnavailable":
				budget.MaxUnavailable = ptr.To(intstr.FromInt(0))
			}
			_, err := resources.Create(ctx, invalid, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.field+" requires protectionLevel")

			_, err = resources.Create(ctx, ms, metav1.CreateOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				assert.NoError(t, resources.Delete(context.Background(), ms.Name, metav1.DeleteOptions{}))
			})
			err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current, err := resources.Get(ctx, ms.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				current.Spec.RolloutStrategy.EvictionStrategy = budget
				_, err = resources.Update(ctx, current, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
				return err
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.field+" requires protectionLevel")

			err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current, err := resources.Get(ctx, ms.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				current.Spec.Replicas = ptr.To[int32](2)
				_, err = resources.Update(ctx, current, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
				return err
			})
			require.NoError(t, err, "Scaling a valid eviction configuration should remain allowed")
		})
	}
}
