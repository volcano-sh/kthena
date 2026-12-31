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
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
)

func TestValidPodNameLength(t *testing.T) {
	replicas := int32(3)
	type args struct {
		ms *workloadv1alpha1.ModelServing
	}
	tests := []struct {
		name string
		args args
		want field.ErrorList
	}{
		{
			name: "normal name length",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "valid-name",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role1",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "name length exceeds limit",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "this-is-a-very-long-name-that-exceeds-the-allowed-length-for-generated-name",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role1",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("metadata").Child("name"),
					"this-is-a-very-long-name-that-exceeds-the-allowed-length-for-generated-name",
					"invalid name: must be no more than 63 characters"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validGeneratedNameLength(tt.args.ms)
			if got != nil {
				assert.EqualValues(t, tt.want[0], got[0])
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestValidateModelServingMissingReplicasDoesNotPanic(t *testing.T) {
	validator := NewModelServingValidator(nil)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: v1.ObjectMeta{
			Name: "valid-name",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name: "role1",
					},
				},
			},
		},
	}

	var allowed bool
	var reason string
	assert.NotPanics(t, func() {
		allowed, reason = validator.validateModelServing(ms)
	})
	assert.False(t, allowed)
	assert.Contains(t, reason, "spec.replicas")
	assert.Contains(t, reason, "spec.template.roles[0].replicas")
}

func TestValidGeneratedNameLengthUsesReplicaDefaultsForMissingValues(t *testing.T) {
	replicas := int32(1)
	longName := "this-is-a-very-long-name-that-exceeds-the-allowed-length-for-generated-name"
	tests := []struct {
		name    string
		ms      *workloadv1alpha1.ModelServing
		wantErr bool
	}{
		{
			name: "missing top-level replicas",
			ms: &workloadv1alpha1.ModelServing{
				ObjectMeta: v1.ObjectMeta{Name: "valid-name"},
				Spec: workloadv1alpha1.ModelServingSpec{
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{Name: "role1", Replicas: &replicas},
						},
					},
				},
			},
		},
		{
			name: "missing role replicas",
			ms: &workloadv1alpha1.ModelServing{
				ObjectMeta: v1.ObjectMeta{Name: "valid-name"},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: &replicas,
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{Name: "role1"},
						},
					},
				},
			},
		},
		{
			name: "missing top-level replicas still validates generated name length",
			ms: &workloadv1alpha1.ModelServing{
				ObjectMeta: v1.ObjectMeta{Name: longName},
				Spec: workloadv1alpha1.ModelServingSpec{
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{Name: "role1", Replicas: &replicas},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "missing role replicas still validates generated name length",
			ms: &workloadv1alpha1.ModelServing{
				ObjectMeta: v1.ObjectMeta{Name: longName},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: &replicas,
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{Name: "role1"},
						},
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got field.ErrorList
			assert.NotPanics(t, func() {
				got = validGeneratedNameLength(tt.ms)
			})
			if tt.wantErr {
				assert.NotEmpty(t, got)
				return
			}
			assert.Empty(t, got)
		})
	}
}

func TestValidateRollingUpdateConfiguration(t *testing.T) {
	replicas := int32(3)
	type args struct {
		ms *workloadv1alpha1.ModelServing
	}
	tests := []struct {
		name string
		args args
		want field.ErrorList
	}{
		{
			name: "normal rolling update configuration",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							Type: workloadv1alpha1.ServingGroupRollingUpdate,
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "allows inactive configuration for role rolling update",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							Type: workloadv1alpha1.RoleRollingUpdate,
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
							},
						},
					},
				},
			},
			want: nil,
		},
		{
			name: "invalid maxUnavailable format",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.String,
									StrVal: "invalid",
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("rolloutStrategy").Child("rollingUpdateConfiguration").Child("maxUnavailable"),
					&intstr.IntOrString{
						Type:   intstr.String,
						StrVal: "invalid",
					},
					"a valid percent string must be a numeric string followed by an ending '%' (e.g. '1%',  or '93%', regex used for validation is '[0-9]+%')",
				),
			},
		},
		{
			name: "both maxUnavailable and maxSurge are zero",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 0,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("rolloutStrategy").Child("rollingUpdateConfiguration"),
					"",
					"maxUnavailable and maxSurge cannot both resolve to 0",
				),
			},
		},
		{
			name: "allows zero maxUnavailable with positive maxSurge",
			args: args{ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				Replicas: &replicas,
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
					Type: workloadv1alpha1.ServingGroupRollingUpdate,
					RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(0)),
						MaxSurge:       ptr.To(intstr.FromString("25%")),
					},
				},
			}}},
			want: nil,
		},
		{
			name: "maxUnavailable greater than replicas is rejected after scale down",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 4,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{field.Invalid(field.NewPath("spec", "rolloutStrategy", "rollingUpdateConfiguration", "maxUnavailable"),
				ptr.To(intstr.FromInt(4)), "maxUnavailable cannot be greater than replicas (3)")},
		},
		{
			name: "valid partition - within range",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
								Partition: &intstr.IntOrString{Type: intstr.Int, IntVal: 1},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "invalid partition - negative value",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
								Partition: &intstr.IntOrString{Type: intstr.Int, IntVal: -1},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("rolloutStrategy").Child("rollingUpdateConfiguration").Child("partition"),
					int64(-1),
					"must be a non-negative integer",
				),
			},
		},
		{
			name: "valid partition - equal to replicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
								Partition: &intstr.IntOrString{Type: intstr.Int, IntVal: 3},
							},
						},
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:     "predictor",
									Replicas: ptr.To[int32](1),
									EntryTemplate: workloadv1alpha1.PodTemplateSpec{
										Metadata: &workloadv1alpha1.Metadata{},
									},
									WorkerReplicas: 0,
								},
							},
						},
					},
				},
			},
			want: nil,
		},
		{
			name: "invalid partition - greater than replicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
								Partition: &intstr.IntOrString{Type: intstr.Int, IntVal: 5},
							},
						},
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:     "predictor",
									Replicas: ptr.To[int32](1),
									EntryTemplate: workloadv1alpha1.PodTemplateSpec{
										Metadata: &workloadv1alpha1.Metadata{},
									},
									WorkerReplicas: 0,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{field.Invalid(field.NewPath("spec", "rolloutStrategy", "rollingUpdateConfiguration", "partition"),
				ptr.To(intstr.FromInt(5)), "partition cannot be greater than replicas (3)")},
		},
		{
			name: "valid partition - zero value",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
								Partition: &intstr.IntOrString{Type: intstr.Int, IntVal: 0},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "valid partition - percentage value",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
								Partition: &intstr.IntOrString{Type: intstr.String, StrVal: "50%"},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "invalid partition - percentage over 100",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
								MaxUnavailable: &intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 1,
								},
								Partition: &intstr.IntOrString{Type: intstr.String, StrVal: "110%"},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("rolloutStrategy").Child("rollingUpdateConfiguration").Child("partition"),
					&intstr.IntOrString{Type: intstr.String, StrVal: "110%"},
					"must be a valid percent value (0-100)",
				),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateRollingUpdateConfiguration(tt.args.ms)
			if got != nil {
				assert.EqualValues(t, tt.want, got)
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestRolloutBudgetAdmission(t *testing.T) {
	integer := func(value int) *intstr.IntOrString { return ptr.To(intstr.FromInt(value)) }
	percent := func(value string) *intstr.IntOrString { return ptr.To(intstr.FromString(value)) }
	for _, strategy := range []workloadv1alpha1.RolloutStrategyType{workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRollingUpdate} {
		for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
			for _, tc := range []struct {
				name     string
				replicas int32
				config   workloadv1alpha1.RollingUpdateConfiguration
				inactive bool
				allowed  bool
			}{
				{name: "defaults", replicas: 3, allowed: true},
				{name: "zero defaults", allowed: true},
				{name: "zero replicas skip double zero", config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: integer(0)}, allowed: true},
				{name: "zero replicas skip percentage double zero", config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: percent("100%")}, allowed: true},
				{name: "zero replicas skip replica limits", config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: integer(2), Partition: integer(1)}, allowed: true},
				{name: "zero replicas check syntax", config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: percent("101%")}},
				{name: "full partition double zero", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: integer(0), Partition: integer(3)}},
				{name: "floor percentage double zero after shrink", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: percent("25%")}},
				{name: "floor percentage positive surge", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: percent("25%"), MaxSurge: integer(1)}, allowed: true},
				{name: "floor percentage nonzero", replicas: 4, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: percent("25%")}, allowed: true},
				{name: "partition ceiling", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{Partition: percent("34%")}, allowed: true},
				{name: "partition above replicas", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{Partition: integer(4)}},
				{name: "unavailable above replicas", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: integer(4)}},
				{name: "surge over 100 percent", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("200%")}, allowed: true},
				{name: "surge int32 boundary", replicas: 2147483646, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: integer(1)}, allowed: true},
				{name: "surge int32 overflow", replicas: 2147483647, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: integer(1)}},
				{name: "surge percent exact boundary", replicas: 1, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("214748364600%")}, allowed: true},
				{name: "surge percent exceeds boundary", replicas: 1, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("214748364601%")}},
				{name: "surge percent ceiling fits", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("71582788133%")}, allowed: true},
				{name: "surge percent ceiling overflows", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("71582788134%")}},
				{name: "surge percent multiplication overflow", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("9223372036854775807%")}},
				{name: "surge percent parse overflow", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("9223372036854775808%")}},
				{name: "negative surge", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: integer(-1)}},
				{name: "decimal percent", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: percent("2.5%")}},
				{name: "numeric string", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{Partition: percent("1")}},
				{name: "inactive counts and double zero ignored", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: integer(0), Partition: integer(4)}, inactive: true, allowed: true},
				{name: "inactive unavailable format checked", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: percent("101%")}, inactive: true},
				{name: "inactive surge over 100 allowed", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: percent("200%")}, inactive: true, allowed: true},
				{name: "inactive partition format checked", replicas: 3, config: workloadv1alpha1.RollingUpdateConfiguration{Partition: integer(-1)}, inactive: true},
			} {
				t.Run(string(strategy)+"/"+string(operation)+"/"+tc.name, func(t *testing.T) {
					old := immutableAdmissionModelServing(strategy)
					old.Spec.Template.Roles = old.Spec.Template.Roles[:1]
					old.Spec.Replicas = ptr.To[int32](4)
					old.Spec.Template.Roles[0].Replicas = ptr.To[int32](4)
					current := old.DeepCopy()
					current.Spec.Replicas = ptr.To(tc.replicas)
					current.Spec.Template.Roles[0].Replicas = ptr.To(tc.replicas)
					configureGroup := strategy == workloadv1alpha1.ServingGroupRollingUpdate
					if tc.inactive {
						configureGroup = !configureGroup
					}
					if configureGroup {
						current.Spec.RolloutStrategy.RollingUpdateConfiguration = &tc.config
					} else {
						current.Spec.Template.Roles[0].RollingUpdateConfiguration = tc.config
					}
					oldRaw, err := json.Marshal(old)
					assert.NoError(t, err)
					if operation == admissionv1.Create {
						oldRaw = nil
					}
					response := immutableAdmissionResponse(t, oldRaw, current, operation)
					assert.Equal(t, tc.allowed, response.Allowed, "%v", response.Result)
				})
			}
		}
	}
}

func TestValidateMaxUnavailableForRoles(t *testing.T) {
	tests := []struct {
		name    string
		ms      *workloadv1alpha1.ModelServing
		wantErr bool
	}{
		{
			name: "valid with role rolling update",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](4),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(2)),
					},
				}}},
			}},
		},
		{
			name: "rejects zero maxUnavailable without maxSurge",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](4),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromString("0%")),
					},
				}}},
			}},
			wantErr: true,
		},
		{
			name: "allows CRD default maxUnavailable with serving group rolling update",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.ServingGroupRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](4),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(1)),
					},
				}}},
			}},
		},
		{
			name: "allows CRD default maxUnavailable when the role has zero replicas",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "prefill",
					Replicas: ptr.To[int32](0),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(1)),
					},
				}}},
			}},
		},
		{
			name: "allows inactive role partition",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.ServingGroupRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](4),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						Partition: ptr.To(intstr.FromInt(1)),
					},
				}}},
			}},
		},
		{
			name: "allows role maxSurge",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](4),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(1)),
						MaxSurge:       ptr.To(intstr.FromInt(1)),
					},
				}}},
			}},
		},
		{
			name: "allows zero maxUnavailable with positive maxSurge",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](4),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(0)),
						MaxSurge:       ptr.To(intstr.FromString("25%")),
					},
				}}},
			}},
		},
		{
			name: "allows inactive role maxSurge",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.ServingGroupRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](4),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxSurge: ptr.To(intstr.FromInt(1)),
					},
				}}},
			}},
		},
		{
			name: "rejects maxUnavailable greater than role replicas",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](3),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(4)),
					},
				}}},
			}},
			wantErr: true,
		},
		{
			name: "allows maxUnavailable equal to role replicas",
			ms: &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name:     "decode",
					Replicas: ptr.To[int32](3),
					RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt(3)),
					},
				}}},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateMaxUnavailableForRoles(tt.ms)
			if tt.wantErr {
				assert.NotEmpty(t, got)
			} else {
				assert.Empty(t, got)
			}
		})
	}
}

func TestValidatorReplicas(t *testing.T) {
	type args struct {
		ms *workloadv1alpha1.ModelServing
	}
	tests := []struct {
		name string
		args args
		want field.ErrorList
	}{
		{
			name: "normal replicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: int32Ptr(3),
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role1",
									Replicas:       int32Ptr(2),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "role2",
									Replicas:       int32Ptr(1),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "replicas is nil",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: int32PtrNil(),
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role1",
									Replicas:       int32Ptr(2),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "role2",
									Replicas:       int32Ptr(1),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("replicas"),
					int32PtrNil(),
					"replicas must be a non-negative integer",
				),
			},
		},
		{
			name: "replicas is less than 0",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: int32Ptr(-1),
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role1",
									Replicas:       int32Ptr(2),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "role2",
									Replicas:       int32Ptr(1),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("replicas"),
					int32Ptr(-1),
					"replicas must be a non-negative integer",
				),
			},
		},
		{
			name: "role replicas is less than 0",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: int32Ptr(3),
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role1",
									Replicas:       int32Ptr(-1),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "role2",
									Replicas:       int32Ptr(1),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(0).Child("replicas"),
					int32Ptr(-1),
					"role replicas must be a non-negative integer",
				),
			},
		},
		{
			name: "role replicas is nil",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: int32Ptr(3),
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role1",
									Replicas:       int32PtrNil(),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "role2",
									Replicas:       int32Ptr(1),
									WorkerReplicas: 1,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(0).Child("replicas"),
					int32PtrNil(),
					"role replicas must be a non-negative integer",
				),
			},
		},
		{
			name: "no role",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: int32Ptr(3),
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles"),
					[]workloadv1alpha1.Role{},
					"roles must be specified",
				),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validatorReplicas(tt.args.ms)
			if got != nil {
				assert.EqualValues(t, tt.want, got)
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestValidateGangPolicy(t *testing.T) {
	replicas := int32(3)
	roleReplicas := int32(2)
	type args struct {
		ms *workloadv1alpha1.ModelServing
	}
	tests := []struct {
		name string
		args args
		want field.ErrorList
	}{
		{
			name: "valid minRoleReplicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 3,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
							GangPolicy: &workloadv1alpha1.GangPolicy{
								MinRoleReplicas: map[string]int32{
									"worker": 2,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "invalid minRoleReplicas - role not exist",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 3,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
							GangPolicy: &workloadv1alpha1.GangPolicy{
								MinRoleReplicas: map[string]int32{
									"nonexistent": 1,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("gangPolicy").Child("minRoleReplicas").Key("nonexistent"),
					"nonexistent",
					"role nonexistent does not exist in template.roles",
				),
			},
		},
		{
			name: "invalid minRoleReplicas - exceeds role replicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 3,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
							GangPolicy: &workloadv1alpha1.GangPolicy{
								MinRoleReplicas: map[string]int32{
									"worker": 10, // exceeds replicas 2
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("gangPolicy").Child("minRoleReplicas").Key("worker"),
					int32(10),
					"minRoleReplicas (10) for role worker cannot exceed replicas (2)",
				),
			},
		},
		{
			name: "invalid minRoleReplicas - negative value",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 3,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
							GangPolicy: &workloadv1alpha1.GangPolicy{
								MinRoleReplicas: map[string]int32{
									"worker": -1,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("gangPolicy").Child("minRoleReplicas").Key("worker"),
					int32(-1),
					"minRoleReplicas for role worker must be non-negative",
				),
			},
		},
		{
			name: "nil gang Policy",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 3,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
							GangPolicy: nil,
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "nil minRoleReplicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 3,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
							GangPolicy: &workloadv1alpha1.GangPolicy{
								MinRoleReplicas: nil,
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateGangPolicy(tt.args.ms)
			if got != nil {
				assert.EqualValues(t, tt.want, got)
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestValidateWorkerReplicas(t *testing.T) {
	replicas := int32(3)
	roleReplicas := int32(2)
	type args struct {
		ms *workloadv1alpha1.ModelServing
	}
	tests := []struct {
		name string
		args args
		want field.ErrorList
	}{
		{
			name: "WorkerReplicas > 0 but WorkerTemplate is nil",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas, // It Uses the variable defined at top of test
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 1,   // > 0 to trigger the check
									WorkerTemplate: nil, // Missing template!
								},
							},
						},
					},
				},
			},

			want: field.ErrorList{
				field.Required(
					field.NewPath("spec").Child("template").Child("roles").Index(0).Child("workerTemplate"),
					"workerTemplate is required when workerReplicas is greater than 0",
				),
			},
		},

		{
			name: "valid zero worker replicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: 0,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "invalid negative worker replicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker",
									Replicas:       &roleReplicas,
									WorkerReplicas: -1,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(0).Child("workerReplicas"),
					int32(-1),
					"workerReplicas must be a non-negative integer",
				),
			},
		},
		{
			name: "multiple roles with one invalid worker replicas",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "worker1",
									Replicas:       &roleReplicas,
									WorkerReplicas: 3,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "worker2",
									Replicas:       &roleReplicas,
									WorkerReplicas: -1,
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(1).Child("workerReplicas"),
					int32(-1),
					"workerReplicas must be a non-negative integer",
				),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateWorkerReplicas(tt.args.ms)
			if got != nil {
				assert.EqualValues(t, tt.want, got)
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestValidateRoleNames(t *testing.T) {
	replicas := int32(3)
	type args struct {
		ms *workloadv1alpha1.ModelServing
	}
	tests := []struct {
		name string
		args args
		want field.ErrorList
	}{
		{
			name: "valid lowercase role name",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "prefill",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "decode",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "invalid uppercase role name",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "Prefill",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(0).Child("name"),
					"Prefill",
					"role name must be a valid DNS-1035 label (lowercase alphanumeric characters or '-', must start with a letter): a DNS-1035 label must consist of lower case alphanumeric characters or '-', start with an alphabetic character, and end with an alphanumeric character",
				),
			},
		},
		{
			name: "invalid role name starting with number",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "1role",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(0).Child("name"),
					"1role",
					"role name must be a valid DNS-1035 label (lowercase alphanumeric characters or '-', must start with a letter): a DNS-1035 label must consist of lower case alphanumeric characters or '-', start with an alphabetic character, and end with an alphanumeric character",
				),
			},
		},
		{
			name: "invalid role name ending with hyphen",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "role-",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(0).Child("name"),
					"role-",
					"role name must be a valid DNS-1035 label (lowercase alphanumeric characters or '-', must start with a letter): a DNS-1035 label must consist of lower case alphanumeric characters or '-', start with an alphabetic character, and end with an alphanumeric character",
				),
			},
		},
		{
			name: "multiple roles with one invalid",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{
									Name:           "prefill",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
								{
									Name:           "Decode",
									Replicas:       &replicas,
									WorkerReplicas: 2,
									WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{}, // <--- FIXED TYPE
								},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("template").Child("roles").Index(1).Child("name"),
					"Decode",
					"role name must be a valid DNS-1035 label (lowercase alphanumeric characters or '-', must start with a letter): a DNS-1035 label must consist of lower case alphanumeric characters or '-', start with an alphabetic character, and end with an alphanumeric character",
				),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateRoleNames(tt.args.ms)
			if len(got) > 0 {
				// Check that we got an error for the expected field
				assert.Equal(t, len(tt.want), len(got), "error count mismatch")
				if len(tt.want) > 0 && len(got) > 0 {
					assert.Equal(t, tt.want[0].Field, got[0].Field, "field path mismatch")
					assert.Equal(t, tt.want[0].BadValue, got[0].BadValue, "bad value mismatch")
					// Check that error message contains the expected text
					assert.Contains(t, got[0].Detail, "role name must be a valid DNS-1035 label", "error message should mention DNS-1035")
				}
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestValidateRecoveryPolicyAndRolloutStrategy(t *testing.T) {
	replicas := int32(3)

	type args struct {
		ms *workloadv1alpha1.ModelServing
	}
	tests := []struct {
		name string
		args args
		want field.ErrorList
	}{
		{
			name: "no recovery policy and no rollout strategy - valid",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-model-serving",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas: &replicas,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{Name: "role1", Replicas: &replicas, WorkerReplicas: 2},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "serving group recovery policy with role rollout strategy - invalid",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-model-serving",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas:       &replicas,
						RecoveryPolicy: workloadv1alpha1.ServingGroupRecreate,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							Type: workloadv1alpha1.RoleRollingUpdate,
						},
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{Name: "role1", Replicas: &replicas, WorkerReplicas: 2},
							},
						},
					},
				},
			},
			want: field.ErrorList{
				field.Invalid(
					field.NewPath("spec").Child("rolloutStrategy").Child("type"),
					workloadv1alpha1.RoleRollingUpdate,
					"incompatible recoveryPolicy and rolloutStrategy.type after applying defaults: recoveryPolicy=ServingGroupRecreate, rolloutStrategy.type=RoleRollingUpdate; valid pairs: (ServingGroupRecreate,ServingGroupRollingUpdate) or (RoleRecreate,RoleRollingUpdate)",
				),
			},
		},
		{
			name: "recovery policy ServingGroupRecreate with compatible rollout strategy ServingGroup - valid",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-model-serving",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas:       &replicas,
						RecoveryPolicy: workloadv1alpha1.ServingGroupRecreate,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							Type: workloadv1alpha1.ServingGroupRollingUpdate,
						},
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{Name: "role1", Replicas: &replicas, WorkerReplicas: 2},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "recovery policy RoleRecreate with compatible rollout strategy Role - valid",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-model-serving",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas:       &replicas,
						RecoveryPolicy: workloadv1alpha1.RoleRecreate,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							Type: workloadv1alpha1.RoleRollingUpdate,
						},
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{Name: "role1", Replicas: &replicas, WorkerReplicas: 2},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "recovery policy RoleRecreate with rollout strategy ServingGroup - valid",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-model-serving",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas:       &replicas,
						RecoveryPolicy: workloadv1alpha1.RoleRecreate,
						RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
							Type: workloadv1alpha1.ServingGroupRollingUpdate,
						},
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{Name: "role1", Replicas: &replicas, WorkerReplicas: 2},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
		{
			name: "serving group recovery policy without rollout strategy - valid (default rollout is ServingGroupRollingUpdate)",
			args: args{
				ms: &workloadv1alpha1.ModelServing{
					ObjectMeta: v1.ObjectMeta{
						Name: "test-model-serving",
					},
					Spec: workloadv1alpha1.ModelServingSpec{
						Replicas:       &replicas,
						RecoveryPolicy: workloadv1alpha1.ServingGroupRecreate,
						Template: workloadv1alpha1.ServingGroup{
							Roles: []workloadv1alpha1.Role{
								{Name: "role1", Replicas: &replicas, WorkerReplicas: 2},
							},
						},
					},
				},
			},
			want: field.ErrorList(nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := validateRecoveryPolicyAndRolloutStrategy(tt.args.ms)

			// Compare the error lists
			if len(got) != len(tt.want) {
				t.Errorf("validateRecoveryPolicyAndRolloutStrategy() = %v, want %v", got, tt.want)
				return
			}

			for i := range got {
				assert.Equalf(t, tt.want[i].Error(), got[i].Error(), "Error mismatch at index %d", i)
			}
		})
	}
}

func TestValidateEvictionStrategyBudget(t *testing.T) {
	replicas := int32(3)
	roleReplicas := int32(2)
	tests := []struct {
		name              string
		protection        workloadv1alpha1.ProtectionLevelType
		replicas          *int32
		roleReplicas      *int32
		minAvailable      *intstr.IntOrString
		maxUnavailable    *intstr.IntOrString
		roleMinAvail      map[string]intstr.IntOrString
		roleMaxUnavail    map[string]intstr.IntOrString
		wantAllowed       bool
		wantMessage       string
		useEmptyRoleMap   bool
		omitProtectionVal bool
	}{
		{name: "reject ServingGroup roleMinAvail", protection: workloadv1alpha1.ProtectionLevelServingGroup, wantAllowed: false, minAvailable: intstrPtr(intstr.FromInt(1)), roleMinAvail: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)}, wantMessage: "roleMinAvailable requires protectionLevel Role"},
		{name: "reject ServingGroup roleMinAvail zero", protection: workloadv1alpha1.ProtectionLevelServingGroup, wantAllowed: false, minAvailable: intstrPtr(intstr.FromInt(1)), roleMinAvail: map[string]intstr.IntOrString{"decode": intstr.FromInt(0)}, wantMessage: "roleMinAvailable requires protectionLevel Role"},
		{name: "reject ServingGroup roleMaxUnavail", protection: workloadv1alpha1.ProtectionLevelServingGroup, wantAllowed: false, minAvailable: intstrPtr(intstr.FromInt(1)), roleMaxUnavail: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)}, wantMessage: "roleMaxUnavailable requires protectionLevel Role"},
		{name: "reject Role maxUnavailable", protection: workloadv1alpha1.ProtectionLevelRole, wantAllowed: false, roleMinAvail: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)}, maxUnavailable: intstrPtr(intstr.FromInt(1)), wantMessage: "maxUnavailable requires protectionLevel ServingGroup"},
		{name: "reject Role minAvailable", protection: workloadv1alpha1.ProtectionLevelRole, wantAllowed: false, roleMinAvail: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)}, minAvailable: intstrPtr(intstr.FromInt(1)), wantMessage: "minAvailable requires protectionLevel ServingGroup"},
		{name: "reject Role minAvailable zero", protection: workloadv1alpha1.ProtectionLevelRole, wantAllowed: false, roleMinAvail: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)}, minAvailable: intstrPtr(intstr.FromInt(0)), wantMessage: "minAvailable requires protectionLevel ServingGroup"},
		{
			name:        "reject servingGroup without minAvailable",
			protection:  workloadv1alpha1.ProtectionLevelServingGroup,
			wantAllowed: false,
			wantMessage: "one of minAvailable or maxUnavailable is required when evictionStrategy.protectionLevel is ServingGroup",
		},
		{
			name:         "valid servingGroup integer minAvailable",
			protection:   workloadv1alpha1.ProtectionLevelServingGroup,
			minAvailable: intstrPtr(intstr.FromInt(2)),
			wantAllowed:  true,
		},
		{
			name:         "valid servingGroup percent minAvailable",
			protection:   workloadv1alpha1.ProtectionLevelServingGroup,
			minAvailable: intstrPtr(intstr.FromString("67%")),
			wantAllowed:  true,
		},
		{
			name:           "valid servingGroup integer maxUnavailable",
			protection:     workloadv1alpha1.ProtectionLevelServingGroup,
			maxUnavailable: intstrPtr(intstr.FromInt(1)),
			wantAllowed:    true,
		},
		{
			name:           "valid servingGroup percent maxUnavailable",
			protection:     workloadv1alpha1.ProtectionLevelServingGroup,
			maxUnavailable: intstrPtr(intstr.FromString("34%")),
			wantAllowed:    true,
		},
		{
			name:           "reject servingGroup minAvailable with maxUnavailable",
			protection:     workloadv1alpha1.ProtectionLevelServingGroup,
			minAvailable:   intstrPtr(intstr.FromInt(2)),
			maxUnavailable: intstrPtr(intstr.FromInt(1)),
			wantAllowed:    false,
			wantMessage:    "minAvailable and maxUnavailable are mutually exclusive",
		},
		{
			name:           "allow servingGroup maxUnavailable above replicas",
			protection:     workloadv1alpha1.ProtectionLevelServingGroup,
			maxUnavailable: intstrPtr(intstr.FromInt(4)),
			wantAllowed:    true,
		},
		{
			name:           "allow servingGroup maxUnavailable when scaled to zero",
			protection:     workloadv1alpha1.ProtectionLevelServingGroup,
			replicas:       ptr.To(int32(0)),
			maxUnavailable: intstrPtr(intstr.FromInt(1)),
			wantAllowed:    true,
		},
		{
			name:         "reject servingGroup minAvailable above replicas",
			protection:   workloadv1alpha1.ProtectionLevelServingGroup,
			minAvailable: intstrPtr(intstr.FromInt(4)),
			wantAllowed:  false,
			wantMessage:  "minAvailable (4) cannot exceed replicas (3)",
		},
		{
			name:         "reject servingGroup negative minAvailable",
			protection:   workloadv1alpha1.ProtectionLevelServingGroup,
			minAvailable: intstrPtr(intstr.FromInt(-1)),
			wantAllowed:  false,
			wantMessage:  "must be a non-negative integer",
		},
		{
			name:       "valid role minAvailable without global minAvailable",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMinAvail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(1),
			},
			wantAllowed: true,
		},
		{
			name:        "reject role without roleMinAvailable",
			protection:  workloadv1alpha1.ProtectionLevelRole,
			wantAllowed: false,
			wantMessage: "one of roleMinAvailable or roleMaxUnavailable is required when evictionStrategy.protectionLevel is Role",
		},
		{
			name:            "reject role with empty roleMinAvailable",
			protection:      workloadv1alpha1.ProtectionLevelRole,
			roleMinAvail:    map[string]intstr.IntOrString{},
			useEmptyRoleMap: true,
			wantAllowed:     false,
			wantMessage:     "one of roleMinAvailable or roleMaxUnavailable is required when evictionStrategy.protectionLevel is Role",
		},
		{
			name:       "reject unknown role key",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMinAvail: map[string]intstr.IntOrString{
				"unknown": intstr.FromInt(1),
			},
			wantAllowed: false,
			wantMessage: "role unknown does not exist in template.roles",
		},
		{
			name:       "reject invalid role percent",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMinAvail: map[string]intstr.IntOrString{
				"decode": intstr.FromString("101%"),
			},
			wantAllowed: false,
			wantMessage: "must be a valid percent value",
		},
		{
			name:       "reject role minAvailable above role replicas",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMinAvail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(3),
			},
			wantAllowed: false,
			wantMessage: "roleMinAvailable (3) for role decode cannot exceed replicas (2)",
		},
		{
			name:       "valid role percent minAvailable",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMinAvail: map[string]intstr.IntOrString{
				"decode": intstr.FromString("50%"),
			},
			wantAllowed: true,
		},
		{
			name:       "valid role integer maxUnavailable",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMaxUnavail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(1),
			},
			wantAllowed: true,
		},
		{
			name:       "valid role percent maxUnavailable",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMaxUnavail: map[string]intstr.IntOrString{
				"decode": intstr.FromString("50%"),
			},
			wantAllowed: true,
		},
		{
			name:       "reject role minAvailable with maxUnavailable",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMinAvail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(1),
			},
			roleMaxUnavail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(1),
			},
			wantAllowed: false,
			wantMessage: "roleMinAvailable and roleMaxUnavailable are mutually exclusive",
		},
		{
			name:       "allow role maxUnavailable above role replicas",
			protection: workloadv1alpha1.ProtectionLevelRole,
			roleMaxUnavail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(3),
			},
			wantAllowed: true,
		},
		{
			name:         "allow role maxUnavailable when scaled to zero",
			protection:   workloadv1alpha1.ProtectionLevelRole,
			roleReplicas: ptr.To(int32(0)),
			roleMaxUnavail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(1),
			},
			wantAllowed: true,
		},
		{
			name:         "reject role with servingGroup minAvailable",
			protection:   workloadv1alpha1.ProtectionLevelRole,
			minAvailable: intstrPtr(intstr.FromInt(4)),
			roleMinAvail: map[string]intstr.IntOrString{
				"decode": intstr.FromInt(1),
			},
			wantAllowed: false,
			wantMessage: "minAvailable requires protectionLevel ServingGroup",
		},
		{
			name:              "empty protectionLevel defaults to servingGroup and requires minAvailable",
			omitProtectionVal: true,
			wantAllowed:       false,
			wantMessage:       "one of minAvailable or maxUnavailable is required when evictionStrategy.protectionLevel is ServingGroup",
		},
		{
			name:         "reject invalid servingGroup percent",
			protection:   workloadv1alpha1.ProtectionLevelServingGroup,
			minAvailable: intstrPtr(intstr.FromString("101%")),
			wantAllowed:  false,
			wantMessage:  "must be a valid percent value",
		},
		{
			name:         "reject unsupported protectionLevel",
			protection:   workloadv1alpha1.ProtectionLevelType("Invalid"),
			minAvailable: intstrPtr(intstr.FromInt(1)),
			wantAllowed:  false,
			wantMessage:  "Unsupported value: \"Invalid\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			currentReplicas := replicas
			if tt.replicas != nil {
				currentReplicas = *tt.replicas
			}
			currentRoleReplicas := roleReplicas
			if tt.roleReplicas != nil {
				currentRoleReplicas = *tt.roleReplicas
			}

			strategy := &workloadv1alpha1.EvictionStrategySpec{
				MinAvailable:       tt.minAvailable,
				MaxUnavailable:     tt.maxUnavailable,
				RoleMinAvailable:   tt.roleMinAvail,
				RoleMaxUnavailable: tt.roleMaxUnavail,
			}
			if !tt.omitProtectionVal {
				strategy.ProtectionLevel = tt.protection
			}
			if tt.useEmptyRoleMap {
				strategy.RoleMinAvailable = tt.roleMinAvail
			}

			ms := &workloadv1alpha1.ModelServing{
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: &currentReplicas,
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						EvictionStrategy: strategy,
					},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{Name: "decode", Replicas: &currentRoleReplicas},
						},
					},
				},
			}

			errs := validateEvictionStrategy(nil, ms)
			if tt.wantAllowed {
				assert.Empty(t, errs)
				return
			}
			assert.NotEmpty(t, errs)
			assert.Contains(t, errs.ToAggregate().Error(), tt.wantMessage)
		})
	}
}

func int32Ptr(i int32) *int32 {
	return &i
}

func int32PtrNil() *int32 {
	return nil
}

func TestValidGeneratedNameLengthCountsSurgeOrdinals(t *testing.T) {
	name := "a234567890123456789012345678901234567890123456789"
	newMS := func() *workloadv1alpha1.ModelServing {
		return &workloadv1alpha1.ModelServing{
			ObjectMeta: v1.ObjectMeta{Name: name},
			Spec: workloadv1alpha1.ModelServingSpec{
				Replicas: ptr.To[int32](9),
				Template: workloadv1alpha1.ServingGroup{
					Roles: []workloadv1alpha1.Role{{Name: "prefill", Replicas: ptr.To[int32](9)}},
				},
			},
		}
	}

	assert.Empty(t, validGeneratedNameLength(newMS()), "%s-9-prefill-9-0 fits in 63 characters", name)

	groupSurge := newMS()
	groupSurge.Spec.Template.Roles[0].Replicas = ptr.To[int32](1)
	groupSurge.Spec.RolloutStrategy = &workloadv1alpha1.RolloutStrategy{
		RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: ptr.To(intstr.FromInt32(2))},
	}
	assert.NotEmpty(t, validGeneratedNameLength(groupSurge), "the surge ServingGroup %s-10 makes a 64 character Pod name", name)

	groupSurgeFits := newMS()
	groupSurgeFits.Spec.Replicas = ptr.To[int32](8)
	groupSurgeFits.Spec.RolloutStrategy = groupSurge.Spec.RolloutStrategy
	assert.Empty(t, validGeneratedNameLength(groupSurgeFits), "the last surge ServingGroup is %s-9", name)

	roleSurge := newMS()
	roleSurge.Spec.Replicas = ptr.To[int32](1)
	roleSurge.Spec.RolloutStrategy = &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate}
	roleSurge.Spec.Template.Roles[0].MaxSurge = ptr.To(intstr.FromInt32(2))
	assert.NotEmpty(t, validGeneratedNameLength(roleSurge), "the surge Role prefill-10 makes a 64 character Pod name")

	roleSurgeFits := roleSurge.DeepCopy()
	roleSurgeFits.Spec.Template.Roles[0].Replicas = ptr.To[int32](8)
	assert.Empty(t, validGeneratedNameLength(roleSurgeFits), "the last surge Role is prefill-9")
}

func TestValidateEvictionStrategyMixedLevelErrors(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		Spec: workloadv1alpha1.ModelServingSpec{
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				EvictionStrategy: &workloadv1alpha1.EvictionStrategySpec{
					RoleMinAvailable: map[string]intstr.IntOrString{"decode": intstr.FromInt(0)},
				},
			},
		},
	}
	errs := validateEvictionStrategy(nil, ms)
	assert.Len(t, errs, 2)
	assert.Contains(t, errs.ToAggregate().Error(), "roleMinAvailable requires protectionLevel Role")
	assert.Contains(t, errs.ToAggregate().Error(), "one of minAvailable or maxUnavailable is required")
	ms.Spec.RolloutStrategy.EvictionStrategy.MinAvailable = intstrPtr(intstr.FromInt(0))
	ms.Spec.RolloutStrategy.EvictionStrategy.RoleMinAvailable = map[string]intstr.IntOrString{}
	assert.Empty(t, validateEvictionStrategy(nil, ms))
}

func TestValidateEvictionStrategyUpdateRejectsMixedLevels(t *testing.T) {
	old := &workloadv1alpha1.ModelServing{
		ObjectMeta: v1.ObjectMeta{Name: "eviction-test"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](2),
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{Name: "decode", Replicas: ptr.To[int32](2)}}},
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{EvictionStrategy: &workloadv1alpha1.EvictionStrategySpec{
				ProtectionLevel:  workloadv1alpha1.ProtectionLevelRole,
				RoleMinAvailable: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)},
			}},
		},
	}
	old.Spec.Template.Roles[0].EntryTemplate.Spec.Containers = []corev1.Container{{Name: "engine", Image: "test:latest"}}
	validator := NewModelServingValidator(nil)
	current := old.DeepCopy()
	allowed, reason := validator.validateModelServingUpdate(old, current)
	assert.True(t, allowed, reason)
	current.Spec.RolloutStrategy.EvictionStrategy.MinAvailable = intstrPtr(intstr.FromInt(0))
	allowed, reason = validator.validateModelServingUpdate(old, current)
	assert.False(t, allowed)
	assert.Contains(t, reason, "minAvailable requires protectionLevel ServingGroup")
	for _, withoutRollout := range []bool{false, true} {
		unconfigured := old.DeepCopy()
		if withoutRollout {
			unconfigured.Spec.RolloutStrategy = nil
		} else {
			unconfigured.Spec.RolloutStrategy.EvictionStrategy = nil
		}
		allowed, reason = validator.validateModelServingUpdate(unconfigured, current)
		assert.False(t, allowed)
		assert.Contains(t, reason, "minAvailable requires protectionLevel ServingGroup")
		valid := old.DeepCopy()
		allowed, reason = validator.validateModelServingUpdate(unconfigured, valid)
		assert.True(t, allowed, reason)
	}
	// Simulate an object admitted before cross-level validation was introduced.
	old = current.DeepCopy()
	for _, tc := range []struct {
		name    string
		change  func(*workloadv1alpha1.ModelServing)
		allowed bool
	}{
		{"scale", func(ms *workloadv1alpha1.ModelServing) { ms.Spec.Replicas = ptr.To[int32](3) }, true},
		{"image", func(ms *workloadv1alpha1.ModelServing) {
			ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "test:next"
		}, true},
		{"budget changed", func(ms *workloadv1alpha1.ModelServing) {
			ms.Spec.RolloutStrategy.EvictionStrategy.RoleMinAvailable["decode"] = intstr.FromInt(0)
		}, false},
		{"correct mixed budget", func(ms *workloadv1alpha1.ModelServing) { ms.Spec.RolloutStrategy.EvictionStrategy.MinAvailable = nil }, true},
		{"original validation retained", func(ms *workloadv1alpha1.ModelServing) { ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](0) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := old.DeepCopy()
			tc.change(updated)
			allowed, reason := validator.validateModelServingUpdate(old, updated)
			assert.Equal(t, tc.allowed, allowed, reason)
		})
	}
}

func TestValidateEvictionStrategyDefaultLevelOnUpdate(t *testing.T) {
	group := workloadv1alpha1.ProtectionLevelServingGroup
	for _, tc := range []struct {
		name               string
		oldLevel, newLevel workloadv1alpha1.ProtectionLevelType
	}{
		{"both omitted", "", ""},
		{"default made explicit", "", group},
		{"explicit default omitted", group, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := immutableAdmissionModelServing(workloadv1alpha1.ServingGroupRollingUpdate)
			old.Spec.RolloutStrategy.EvictionStrategy = &workloadv1alpha1.EvictionStrategySpec{
				ProtectionLevel:  tc.oldLevel,
				MinAvailable:     intstrPtr(intstr.FromInt(1)),
				RoleMinAvailable: map[string]intstr.IntOrString{"decode": intstr.FromInt(0)},
			}
			current := old.DeepCopy()
			current.Spec.Replicas = ptr.To[int32](3)
			current.Spec.RolloutStrategy.EvictionStrategy.ProtectionLevel = tc.newLevel
			assert.Empty(t, validateEvictionStrategy(old, current))
			assert.Equal(t, tc.oldLevel, old.Spec.RolloutStrategy.EvictionStrategy.ProtectionLevel)
			assert.Equal(t, tc.newLevel, current.Spec.RolloutStrategy.EvictionStrategy.ProtectionLevel)
		})
	}
}

func TestLegacyEvictionBudgetAdmissionWarnings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		strategy workloadv1alpha1.EvictionStrategySpec
		want     []string
	}{
		{"default ServingGroup", workloadv1alpha1.EvictionStrategySpec{
			MinAvailable:       intstrPtr(intstr.FromInt(1)),
			RoleMinAvailable:   map[string]intstr.IntOrString{"decode": intstr.FromInt(0)},
			RoleMaxUnavailable: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)},
		}, []string{"roleMinAvailable", "roleMaxUnavailable"}},
		{"Role", workloadv1alpha1.EvictionStrategySpec{
			ProtectionLevel:  workloadv1alpha1.ProtectionLevelRole,
			RoleMinAvailable: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)},
			MinAvailable:     intstrPtr(intstr.FromInt(0)),
			MaxUnavailable:   intstrPtr(intstr.FromInt(1)),
		}, []string{"minAvailable", "maxUnavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := immutableAdmissionModelServing(workloadv1alpha1.ServingGroupRollingUpdate)
			old.Namespace = "legacy"
			old.Spec.RolloutStrategy.EvictionStrategy = &tc.strategy
			raw, err := json.Marshal(old)
			if !assert.NoError(t, err) {
				return
			}
			current := old.DeepCopy()
			current.Spec.Replicas = ptr.To[int32](2)
			response := immutableAdmissionResponse(t, raw, current, admissionv1.Update)
			assert.True(t, response.Allowed, response.Result)
			level := tc.strategy.ProtectionLevel
			if level == "" {
				level = workloadv1alpha1.ProtectionLevelServingGroup
			}
			var expected []string
			for _, name := range tc.want {
				expected = append(expected, "ModelServing legacy/immutable-test: protectionLevel "+string(level)+" ignores spec.rolloutStrategy.evictionStrategy."+name+". Remove this field before changing evictionStrategy.")
			}
			assert.ElementsMatch(t, expected, response.Warnings)

			rejected := immutableAdmissionResponse(t, nil, current, admissionv1.Create)
			assert.False(t, rejected.Allowed)
			assert.Empty(t, rejected.Warnings)
			current.Spec.RolloutStrategy.EvictionStrategy.ProtectionLevel = level
			if level == workloadv1alpha1.ProtectionLevelRole {
				current.Spec.RolloutStrategy.EvictionStrategy.MinAvailable = nil
				current.Spec.RolloutStrategy.EvictionStrategy.MaxUnavailable = nil
			} else {
				current.Spec.RolloutStrategy.EvictionStrategy.RoleMinAvailable = nil
				current.Spec.RolloutStrategy.EvictionStrategy.RoleMaxUnavailable = nil
			}
			corrected := immutableAdmissionResponse(t, raw, current, admissionv1.Update)
			assert.True(t, corrected.Allowed, corrected.Result)
			assert.Empty(t, corrected.Warnings)
		})
	}
}

func TestPriorityClassAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, scheduler, old, current string
		operation                     admissionv1.Operation
		allow                         bool
		gets                          int
	}{
		{"default scheduler", "default-scheduler", "", "missing", admissionv1.Create, true, 0},
		{"custom scheduler", "custom", "low", "missing", admissionv1.Update, true, 0},
		{"omitted", "volcano", "", "", admissionv1.Create, true, 0},
		{"existing", "volcano", "", "high", admissionv1.Create, true, 1},
		{"missing", "volcano", "", "missing", admissionv1.Create, false, 1},
		{"API error", "volcano", "", "unavailable", admissionv1.Create, false, 1},
		{"set", "volcano", "", "high", admissionv1.Update, true, 1},
		{"change", "volcano", "low", "high", admissionv1.Update, true, 1},
		{"change to missing", "volcano", "high", "missing", admissionv1.Update, false, 1},
		{"unchanged deleted class", "volcano", "missing", "missing", admissionv1.Update, true, 0},
		{"clear", "volcano", "high", "", admissionv1.Update, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(&schedulingv1.PriorityClass{ObjectMeta: v1.ObjectMeta{Name: "high"}})
			if tc.current == "unavailable" {
				client.PrependReactor("get", "priorityclasses", func(action kubetesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("API unavailable")
				})
			}
			old := &workloadv1alpha1.ModelServing{
				ObjectMeta: v1.ObjectMeta{Name: "priority-test"},
				Spec: workloadv1alpha1.ModelServingSpec{
					PriorityClassName: tc.old, SchedulerName: tc.scheduler, Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
						Name: "decode", Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: "image"}},
						}},
					}}},
				},
			}
			current := old.DeepCopy()
			current.Spec.PriorityClassName = tc.current
			oldRaw, err := json.Marshal(old)
			require.NoError(t, err)
			currentRaw, err := json.Marshal(current)
			require.NoError(t, err)
			review := admissionv1.AdmissionReview{
				TypeMeta: v1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
				Request: &admissionv1.AdmissionRequest{
					UID: "priority", Operation: tc.operation,
					Object: runtime.RawExtension{Raw: currentRaw}, OldObject: runtime.RawExtension{Raw: oldRaw},
				},
			}
			body, err := json.Marshal(review)
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/validate", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			NewModelServingValidator(client).Handle(response, request)
			require.Equal(t, http.StatusOK, response.Code)
			var result admissionv1.AdmissionReview
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.NotNil(t, result.Response)
			require.Equal(t, tc.allow, result.Response.Allowed, "%+v", result.Response.Result)
			require.Len(t, client.Actions(), tc.gets)
			if !tc.allow {
				require.Contains(t, result.Response.Result.Message, "spec.priorityClassName")
				if tc.current == "unavailable" {
					require.Contains(t, result.Response.Result.Message, "API unavailable")
				} else {
					require.Contains(t, result.Response.Result.Message, "Not found")
				}
			}
		})
	}
}

func TestPriorityClassAdmissionWithoutClient(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{}
	ms.Spec.SchedulerName = "volcano"
	ms.Spec.PriorityClassName = "high"
	errs := NewModelServingValidator(nil).validatePriorityClassExists(t.Context(), nil, ms)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0].Error(), "without a Kubernetes client")
}
