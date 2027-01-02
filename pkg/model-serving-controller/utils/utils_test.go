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
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func TestGenerateEntryPod_WithAnnotations(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
		},
	}
	annotations := map[string]string{
		"test-annotation": "test-value",
	}
	role := workloadv1alpha1.Role{
		Name: "test-role",
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Metadata: &workloadv1alpha1.Metadata{
				Annotations: annotations,
			},
		},
	}

	roleID := "test-role-0"
	var pod *corev1.Pod
	assert.NotPanics(t, func() {
		pod = GenerateEntryPod(role, ms, "test-group", roleID, "test-revision", "role-revision")
	})
	assert.NotNil(t, pod)
	assert.Equal(t, "test-group-test-role-0-0", pod.Name)
	assert.Equal(t, roleID, pod.Labels[workloadv1alpha1.RoleIDKey])
	assert.Equal(t, annotations, pod.Annotations)
}

func TestGenerateWorkerPod_WithAnnotations(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
		},
	}
	annotations := map[string]string{
		"test-annotation": "test-value",
	}
	role := workloadv1alpha1.Role{
		Name: "test-role",
		WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{
			Metadata: &workloadv1alpha1.Metadata{
				Annotations: annotations,
			},
		},
	}

	roleID := "test-role-0"
	var pod *corev1.Pod
	assert.NotPanics(t, func() {
		pod = GenerateWorkerPod(role, ms, "test-group", roleID, 1, "test-revision", "role-revision")
	})
	assert.NotNil(t, pod)
	assert.Equal(t, "test-group-test-role-0-1", pod.Name)
	assert.Equal(t, roleID, pod.Labels[workloadv1alpha1.RoleIDKey])
	assert.Equal(t, annotations, pod.Annotations)
}

func TestGeneratePodsDoNotInjectHeadlessServiceSettings(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ms", Namespace: "default"},
	}
	role := workloadv1alpha1.Role{
		Name:           "test-role",
		WorkerReplicas: 1,
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "entry"}},
		}},
		WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker"}},
		}},
	}

	entryPod := GenerateEntryPod(role, ms, "test-ms-0", "test-role-0", "revision", "role-revision")
	workerPod := GenerateWorkerPod(role, ms, "test-ms-0", "test-role-0", 1, "revision", "role-revision")

	for _, pod := range []*corev1.Pod{entryPod, workerPod} {
		assert.NotContains(t, envMap(pod.Spec.Containers[0].Env), workloadv1alpha1.EntryAddressEnv)
		assert.Equal(t, "2", envMap(pod.Spec.Containers[0].Env)[workloadv1alpha1.GroupSizeEnv])
		assert.Empty(t, pod.Spec.Hostname)
		assert.Empty(t, pod.Spec.Subdomain)
	}
	assert.Equal(t, "0", envMap(entryPod.Spec.Containers[0].Env)[workloadv1alpha1.WorkerIndexEnv])
	assert.Equal(t, "1", envMap(workerPod.Spec.Containers[0].Env)[workloadv1alpha1.WorkerIndexEnv])
}

func envMap(envVars []corev1.EnvVar) map[string]string {
	env := make(map[string]string, len(envVars))
	for _, item := range envVars {
		env[item.Name] = item.Value
	}
	return env
}

func TestSetCondition(t *testing.T) {
	t.Run("All groups ready", func(t *testing.T) {
		ms := &workloadv1alpha1.ModelServing{
			Spec: workloadv1alpha1.ModelServingSpec{},
			Status: workloadv1alpha1.ModelServingStatus{
				Conditions: []metav1.Condition{},
			},
		}

		progressingGroups := []int{}
		updatedGroups := []int{2, 3}
		currentGroups := []int{0, 1}

		shouldUpdate := SetCondition(ms, progressingGroups, updatedGroups, currentGroups)
		assert.True(t, shouldUpdate)
		assert.Len(t, ms.Status.Conditions, 1)
		cond := ms.Status.Conditions[0]
		assert.Equal(t, string(workloadv1alpha1.ModelServingAvailable), cond.Type)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, "AllGroupsReady", cond.Reason)
	})

	t.Run("set updating in progress", func(t *testing.T) {
		ms := &workloadv1alpha1.ModelServing{
			Spec: workloadv1alpha1.ModelServingSpec{},
			Status: workloadv1alpha1.ModelServingStatus{
				Conditions: []metav1.Condition{},
			},
		}

		progressingGroups := []int{3}
		updatedGroups := []int{2, 3}
		currentGroups := []int{0, 1}

		shouldUpdate := SetCondition(ms, progressingGroups, updatedGroups, currentGroups)
		assert.True(t, shouldUpdate)
		assert.Len(t, ms.Status.Conditions, 1)
		cond := ms.Status.Conditions[0]
		assert.Equal(t, string(workloadv1alpha1.ModelServingUpdateInProgress), cond.Type)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Contains(t, cond.Message, SomeGroupsAreProgressing)
		assert.Contains(t, cond.Message, SomeGroupsAreUpdated)
	})

	t.Run("set partition, is updating", func(t *testing.T) {
		partition := intstr.FromInt32(2)
		ms := &workloadv1alpha1.ModelServing{
			Spec: workloadv1alpha1.ModelServingSpec{
				Replicas: ptr.To[int32](5),
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
					RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
						Partition: &partition,
					},
				},
			},
			Status: workloadv1alpha1.ModelServingStatus{
				Conditions: []metav1.Condition{},
			},
		}

		progressingGroups := []int{2}
		updatedGroups := []int{2}
		currentGroups := []int{0, 1}

		shouldUpdate := SetCondition(ms, progressingGroups, updatedGroups, currentGroups)
		assert.True(t, shouldUpdate)
		assert.Len(t, ms.Status.Conditions, 1)
		cond := ms.Status.Conditions[0]
		assert.Equal(t, string(workloadv1alpha1.ModelServingProgressing), cond.Type)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Contains(t, cond.Message, SomeGroupsAreProgressing)
	})

	t.Run("superseded condition reports the state that replaced it", func(t *testing.T) {
		wentTrue := metav1.NewTime(time.Now().Add(-time.Hour))
		ms := &workloadv1alpha1.ModelServing{
			Spec: workloadv1alpha1.ModelServingSpec{},
			Status: workloadv1alpha1.ModelServingStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(workloadv1alpha1.ModelServingAvailable),
						Status:             metav1.ConditionTrue,
						Reason:             "AllGroupsReady",
						Message:            AllGroupsIsReady,
						LastTransitionTime: wentTrue,
					},
				},
			},
		}

		// A rollout starts, so UpdateInProgress goes True and Available has to go False.
		shouldUpdate := SetCondition(ms, []int{3}, []int{2, 3}, []int{0, 1})
		assert.True(t, shouldUpdate)
		assert.Len(t, ms.Status.Conditions, 2)

		available := meta.FindStatusCondition(ms.Status.Conditions, string(workloadv1alpha1.ModelServingAvailable))
		if assert.NotNil(t, available) {
			assert.Equal(t, metav1.ConditionFalse, available.Status)
			// The reason and message have to explain the False state, not the True one it left.
			assert.Equal(t, "GroupsUpdating", available.Reason)
			assert.Contains(t, available.Message, SomeGroupsAreProgressing)
			assert.NotEqual(t, AllGroupsIsReady, available.Message)
			// metav1.Condition requires LastTransitionTime to move when Status does.
			assert.True(t, available.LastTransitionTime.After(wentTrue.Time))
		}
	})

	t.Run("superseded UpdateInProgress reports completion", func(t *testing.T) {
		wentTrue := metav1.NewTime(time.Now().Add(-time.Hour))
		ms := &workloadv1alpha1.ModelServing{
			Spec: workloadv1alpha1.ModelServingSpec{},
			Status: workloadv1alpha1.ModelServingStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(workloadv1alpha1.ModelServingUpdateInProgress),
						Status:             metav1.ConditionTrue,
						Reason:             "GroupsUpdating",
						Message:            SomeGroupsAreProgressing + ": [0 4], " + SomeGroupsAreUpdated + ": [0]",
						LastTransitionTime: wentTrue,
					},
				},
			},
		}

		// The rollout finishes: nothing is progressing, so Available goes True.
		shouldUpdate := SetCondition(ms, []int{}, []int{0, 1, 2, 3}, []int{})
		assert.True(t, shouldUpdate)

		updating := meta.FindStatusCondition(ms.Status.Conditions, string(workloadv1alpha1.ModelServingUpdateInProgress))
		if assert.NotNil(t, updating) {
			assert.Equal(t, metav1.ConditionFalse, updating.Status)
			assert.Equal(t, "AllGroupsReady", updating.Reason)
			assert.Equal(t, AllGroupsIsReady, updating.Message)
			assert.True(t, updating.LastTransitionTime.After(wentTrue.Time))
		}
	})
}

func TestGetMaxUnavailable(t *testing.T) {
	tests := []struct {
		name           string
		modelServing   *workloadv1alpha1.ModelServing
		expectedResult int
		expectError    bool
	}{
		{
			name: "Default case - no rollout strategy",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](5),
				},
			},
			expectedResult: 1, // Default value
			expectError:    false,
		},
		{
			name: "Default case - rollout strategy but no rolling update config",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](10),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: "ServingGroupRollingUpdate",
					},
				},
			},
			expectedResult: 1, // Default value
			expectError:    false,
		},
		{
			name: "MaxUnavailable as integer - value 2",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](10),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: "ServingGroupRollingUpdate",
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							MaxUnavailable: ptr.To(intstr.FromInt(2)),
						},
					},
				},
			},
			expectedResult: 2,
			expectError:    false,
		},
		{
			name: "MaxUnavailable as integer - value 0",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](5),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: "ServingGroupRollingUpdate",
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							MaxUnavailable: ptr.To(intstr.FromInt(0)),
						},
					},
				},
			},
			expectedResult: 0,
			expectError:    false,
		},
		{
			name: "MaxUnavailable as percentage - 20%",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](10),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: "ServingGroupRollingUpdate",
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							MaxUnavailable: ptr.To(intstr.FromString("20%")),
						},
					},
				},
			},
			expectedResult: 2, // 20% of 10 is 2
			expectError:    false,
		},
		{
			name: "MaxUnavailable as percentage - 50%",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](9),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: "ServingGroupRollingUpdate",
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							MaxUnavailable: ptr.To(intstr.FromString("50%")),
						},
					},
				},
			},
			expectedResult: 4, // 50% of 9 is 4.5, rounded down to 4
			expectError:    false,
		},
		{
			name: "MaxUnavailable as percentage - 100%",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](3),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: "ServingGroupRollingUpdate",
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							MaxUnavailable: ptr.To(intstr.FromString("100%")),
						},
					},
				},
			},
			expectedResult: 3, // 100% of 3 is 3
			expectError:    false,
		},
		{
			name: "MaxUnavailable as percentage - 0%",
			modelServing: &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](10),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: "ServingGroupRollingUpdate",
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							MaxUnavailable: ptr.To(intstr.FromString("0%")),
						},
					},
				},
			},
			expectedResult: 0, // 0% of 10 is 0
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := GetMaxUnavailable(tt.modelServing)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}
}

func TestGetMaxSurge(t *testing.T) {
	tests := []struct {
		name     string
		replicas int32
		maxSurge *intstr.IntOrString
		want     int
		wantErr  bool
	}{
		{name: "defaults to zero", replicas: 5, want: 0},
		{name: "absolute value", replicas: 5, maxSurge: ptr.To(intstr.FromInt(2)), want: 2},
		{name: "percentage rounds up", replicas: 5, maxSurge: ptr.To(intstr.FromString("25%")), want: 2},
		{name: "zero percent", replicas: 5, maxSurge: ptr.To(intstr.FromString("0%")), want: 0},
		{name: "invalid percentage", replicas: 5, maxSurge: ptr.To(intstr.FromString("invalid")), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms := &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: &tt.replicas,
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type:                       workloadv1alpha1.ServingGroupRollingUpdate,
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: tt.maxSurge},
					},
				},
			}
			got, err := GetMaxSurge(ms)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetMaxUnavailableForRole(t *testing.T) {
	tests := []struct {
		name           string
		role           workloadv1alpha1.Role
		wantValue      int
		wantConfigured bool
		wantErr        bool
	}{
		{
			name:           "unset",
			role:           workloadv1alpha1.Role{Name: "decode", Replicas: ptr.To[int32](4)},
			wantConfigured: false,
		},
		{
			name: "absolute value",
			role: workloadv1alpha1.Role{
				Name:     "decode",
				Replicas: ptr.To[int32](4),
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxUnavailable: ptr.To(intstr.FromInt(2)),
				},
			},
			wantValue:      2,
			wantConfigured: true,
		},
		{
			name: "percentage rounds down",
			role: workloadv1alpha1.Role{
				Name:     "decode",
				Replicas: ptr.To[int32](5),
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxUnavailable: ptr.To(intstr.FromString("50%")),
				},
			},
			wantValue:      2,
			wantConfigured: true,
		},
		{
			name: "nil replicas defaults to one",
			role: workloadv1alpha1.Role{
				Name: "decode",
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxUnavailable: ptr.To(intstr.FromInt(1)),
				},
			},
			wantValue:      1,
			wantConfigured: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotValue, gotConfigured, err := GetMaxUnavailableForRole(tt.role)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantValue, gotValue)
			assert.Equal(t, tt.wantConfigured, gotConfigured)
		})
	}
}

func TestGetMaxSurgeForRole(t *testing.T) {
	tests := []struct {
		name    string
		role    workloadv1alpha1.Role
		want    int
		wantErr bool
	}{
		{
			name: "unset defaults to zero",
			role: workloadv1alpha1.Role{Name: "decode", Replicas: ptr.To[int32](4)},
		},
		{
			name: "absolute value",
			role: workloadv1alpha1.Role{
				Name:     "decode",
				Replicas: ptr.To[int32](4),
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxSurge: ptr.To(intstr.FromInt(2)),
				},
			},
			want: 2,
		},
		{
			name: "percentage rounds up",
			role: workloadv1alpha1.Role{
				Name:     "decode",
				Replicas: ptr.To[int32](5),
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxSurge: ptr.To(intstr.FromString("25%")),
				},
			},
			want: 2,
		},
		{
			name: "nil replicas defaults to one",
			role: workloadv1alpha1.Role{
				Name: "decode",
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxSurge: ptr.To(intstr.FromString("50%")),
				},
			},
			want: 1,
		},
		{
			name: "invalid percentage",
			role: workloadv1alpha1.Role{
				Name:     "decode",
				Replicas: ptr.To[int32](4),
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxSurge: ptr.To(intstr.FromString("invalid")),
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetMaxSurgeForRole(tt.role)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPodUnschedulableSince(t *testing.T) {
	since := metav1.NewTime(time.Date(2026, 11, 20, 6, 40, 0, 0, time.UTC))
	createdAt := metav1.NewTime(time.Date(2026, 11, 20, 6, 39, 0, 0, time.UTC))
	podScheduled := func(status corev1.ConditionStatus, reason string) corev1.PodCondition {
		return corev1.PodCondition{Type: corev1.PodScheduled, Status: status, Reason: reason, LastTransitionTime: since}
	}
	tests := []struct {
		name              string
		pod               *corev1.Pod
		conditions        []corev1.PodCondition
		want              *metav1.Time
		wantUnschedulable bool
	}{
		{name: "no pod"},
		{name: "pod the scheduler has not seen yet", pod: &corev1.Pod{}},
		{
			name:              "unschedulable pod",
			pod:               &corev1.Pod{},
			conditions:        []corev1.PodCondition{podScheduled(corev1.ConditionFalse, corev1.PodReasonUnschedulable)},
			want:              &since,
			wantUnschedulable: true,
		},
		{
			name: "unschedulable pod with other conditions",
			pod:  &corev1.Pod{},
			conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable},
				podScheduled(corev1.ConditionFalse, corev1.PodReasonUnschedulable),
			},
			want:              &since,
			wantUnschedulable: true,
		},
		{
			name: "unschedulable pod with zero LastTransitionTime falls back to CreationTimestamp",
			pod:  &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: createdAt}},
			conditions: []corev1.PodCondition{{
				Type:   corev1.PodScheduled,
				Status: corev1.ConditionFalse,
				Reason: corev1.PodReasonUnschedulable,
			}},
			want:              &createdAt,
			wantUnschedulable: true,
		},
		{
			name: "unschedulable pod with zero LastTransitionTime and zero CreationTimestamp returns nil time",
			pod:  &corev1.Pod{},
			conditions: []corev1.PodCondition{{
				Type:   corev1.PodScheduled,
				Status: corev1.ConditionFalse,
				Reason: corev1.PodReasonUnschedulable,
			}},
			want:              nil,
			wantUnschedulable: true,
		},
		{
			name:       "gang member that fits and waits for the others",
			pod:        &corev1.Pod{},
			conditions: []corev1.PodCondition{podScheduled(corev1.ConditionFalse, "Schedulable")},
		},
		{
			name:       "pod held by a scheduling gate",
			pod:        &corev1.Pod{},
			conditions: []corev1.PodCondition{podScheduled(corev1.ConditionFalse, corev1.PodReasonSchedulingGated)},
		},
		{
			name:       "scheduler error",
			pod:        &corev1.Pod{},
			conditions: []corev1.PodCondition{podScheduled(corev1.ConditionFalse, corev1.PodReasonSchedulerError)},
		},
		{
			name:       "scheduled pod",
			pod:        &corev1.Pod{},
			conditions: []corev1.PodCondition{podScheduled(corev1.ConditionTrue, "")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.pod != nil {
				tt.pod.Status.Conditions = tt.conditions
			}
			got, ok := PodUnschedulableSince(tt.pod)
			assert.Equal(t, tt.wantUnschedulable, ok)
			assert.True(t, tt.want.Equal(got), "want %v, got %v", tt.want, got)
		})
	}
}

func TestGenerateEntryPod_RoleReadyReadinessGate(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ms", Namespace: "default"},
	}

	tests := []struct {
		name           string
		workerReplicas int32
		templateGates  []corev1.PodReadinessGate
		wantEntryGates []corev1.PodReadinessGate
	}{
		{
			name:           "single-pod role does not inject role-ready gate",
			workerReplicas: 0,
			wantEntryGates: nil,
		},
		{
			name:           "multi-pod role injects role-ready gate on entry pod",
			workerReplicas: 2,
			wantEntryGates: []corev1.PodReadinessGate{
				{ConditionType: workloadv1alpha1.RoleReadyConditionType},
			},
		},
		{
			name:           "multi-pod role preserves user-defined readiness gates",
			workerReplicas: 1,
			templateGates: []corev1.PodReadinessGate{
				{ConditionType: "custom.example.io/ready"},
			},
			wantEntryGates: []corev1.PodReadinessGate{
				{ConditionType: "custom.example.io/ready"},
				{ConditionType: workloadv1alpha1.RoleReadyConditionType},
			},
		},
		{
			name:           "does not duplicate role-ready gate when already configured",
			workerReplicas: 1,
			templateGates: []corev1.PodReadinessGate{
				{ConditionType: workloadv1alpha1.RoleReadyConditionType},
			},
			wantEntryGates: []corev1.PodReadinessGate{
				{ConditionType: workloadv1alpha1.RoleReadyConditionType},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workerTemplate := &workloadv1alpha1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					ReadinessGates: append([]corev1.PodReadinessGate(nil), tt.templateGates...),
				},
			}
			role := workloadv1alpha1.Role{
				Name:           "prefill",
				WorkerReplicas: tt.workerReplicas,
				EntryTemplate: workloadv1alpha1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						ReadinessGates: append([]corev1.PodReadinessGate(nil), tt.templateGates...),
					},
				},
				WorkerTemplate: workerTemplate,
			}

			entry := GenerateEntryPod(role, ms, "test-ms-0", "prefill-0", "rev-1", "hash-1")
			assert.True(t, IsEntryPod(entry))
			assert.Equal(t, tt.wantEntryGates, entry.Spec.ReadinessGates)
			assert.Equal(t, tt.workerReplicas > 0, HasReadinessGate(entry, workloadv1alpha1.RoleReadyConditionType))

			if tt.workerReplicas > 0 {
				worker := GenerateWorkerPod(role, ms, "test-ms-0", "prefill-0", 1, "rev-1", "hash-1")
				assert.False(t, IsEntryPod(worker))
				assert.Equal(t, tt.templateGates, worker.Spec.ReadinessGates)
			}
		})
	}
}

func TestGeneratePods_InjectedEnvVarsPrecedeTemplateEnvVars(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ms", Namespace: "default"},
	}
	templateEnvs := []corev1.EnvVar{
		{Name: "WORLD_SIZE", Value: "$(" + workloadv1alpha1.GroupSizeEnv + ")"},
		{Name: "NODE_RANK", Value: "$(" + workloadv1alpha1.WorkerIndexEnv + ")"},
	}
	podSpec := corev1.PodSpec{
		Containers: []corev1.Container{
			{Name: "main", Env: append([]corev1.EnvVar(nil), templateEnvs...)},
		},
		InitContainers: []corev1.Container{
			{Name: "init", Env: append([]corev1.EnvVar(nil), templateEnvs...)},
		},
	}
	role := workloadv1alpha1.Role{
		Name:           "prefill",
		WorkerReplicas: 1,
		EntryTemplate:  workloadv1alpha1.PodTemplateSpec{Spec: *podSpec.DeepCopy()},
		WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{Spec: *podSpec.DeepCopy()},
	}

	assertOrder := func(t *testing.T, envs []corev1.EnvVar) {
		t.Helper()
		pos := make(map[string]int, len(envs))
		for i, env := range envs {
			pos[env.Name] = i
		}
		assert.Less(t, pos[workloadv1alpha1.GroupSizeEnv], pos["WORLD_SIZE"])
		assert.Less(t, pos[workloadv1alpha1.WorkerIndexEnv], pos["NODE_RANK"])
	}

	entry := GenerateEntryPod(role, ms, "test-ms-0", "prefill-0", "rev-1", "hash-1")
	assertOrder(t, entry.Spec.Containers[0].Env)
	assertOrder(t, entry.Spec.InitContainers[0].Env)

	worker := GenerateWorkerPod(role, ms, "test-ms-0", "prefill-0", 1, "rev-1", "hash-1")
	assertOrder(t, worker.Spec.Containers[0].Env)
	assertOrder(t, worker.Spec.InitContainers[0].Env)
}
