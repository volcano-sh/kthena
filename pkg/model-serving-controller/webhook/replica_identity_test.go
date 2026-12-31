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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func TestReplicaIdentityAdmission(t *testing.T) {
	const index, hash = workload.ReplicaIdentityIndex, workload.ReplicaIdentityHash
	for _, tc := range []struct {
		name      string
		old, next workload.ReplicaIdentity
		allowed   bool
	}{
		{"omitted stays omitted", "", "", true},
		{"legacy default", "", index, true},
		{"old client omits default", index, "", true},
		{"explicit Index", index, index, true},
		{"Hash stays Hash", hash, hash, true},
		{"no opt in on legacy object", "", hash, false},
		{"no opt in after creation", index, hash, false},
		{"no opt out", hash, index, false},
		{"old client drops Hash", hash, "", false},
		{"unknown value", "", "hash", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
			old.Spec.ReplicaIdentity = tc.old
			old.Spec.Replicas = ptr.To[int32](0)
			next := old.DeepCopy()
			next.Spec.ReplicaIdentity = tc.next
			next.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "image:v2"
			response := admitPlugins(t, admissionv1.Update, old, next)
			require.Equal(t, tc.allowed, response.Allowed, "%+v", response.Result)
			if !tc.allowed {
				require.Contains(t, response.Result.Message, "spec.replicaIdentity")
			}
		})
	}
}

func TestHashCreationGateAndRevision(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.RoleRollingUpdate)
	legacyData, err := utils.BuildRevisionData(ms)
	require.NoError(t, err)
	validator := NewModelServingValidator()
	validator.PauseHashCreation = true
	for _, identity := range []workload.ReplicaIdentity{"", workload.ReplicaIdentityIndex, workload.ReplicaIdentityHash} {
		ms.Spec.ReplicaIdentity = identity
		resp := admitPlugins(t, admissionv1.Create, nil, ms)
		require.True(t, resp.Allowed, "%+v", resp.Result)
		allowed, reason := validator.validateModelServing(ms)
		require.Equal(t, identity != workload.ReplicaIdentityHash, allowed, reason)
		next := ms.DeepCopy()
		next.Spec.Replicas = ptr.To[int32](3)
		allowed, reason = validator.validateModelServingUpdate(ms, next)
		require.True(t, allowed, reason)
		data, err := utils.BuildRevisionData(ms)
		require.NoError(t, err)
		require.Equal(t, legacyData, data)
	}
}

func TestHashCreationConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		mutate      func(*workload.ModelServing)
	}{
		{"LWS owner", "spec.replicaIdentity", func(ms *workload.ModelServing) {
			ms.OwnerReferences = []metav1.OwnerReference{{APIVersion: "leaderworkerset.x-k8s.io/v1", Kind: "LeaderWorkerSet", Name: "lws", UID: "parent", Controller: ptr.To(true)}}
		}},
		{"booster owner", "spec.replicaIdentity", func(ms *workload.ModelServing) {
			ms.OwnerReferences = []metav1.OwnerReference{{APIVersion: workload.GroupVersion.String(), Kind: "ModelBooster", Name: "booster", UID: "parent", Controller: ptr.To(true)}}
		}},
		{"LWS plugin", "spec.plugins[0].name", func(ms *workload.ModelServing) {
			ms.Spec.Plugins[0].Name = plugins.LWSLabelsPluginName
		}},
		{"plugin forges marker", workload.HashDeletionAnnotationKey, func(ms *workload.ModelServing) {
			ms.Spec.Plugins[0].Config = &apiextensionsv1.JSON{Raw: []byte(`{"annotations":{"modelserving.volcano.sh/deletion-target":"forged"}}`)}
		}},
		{"reserved label", workload.ScaleRepresentativeLabelKey, func(ms *workload.ModelServing) {
			ms.Spec.Template.Roles[0].EntryTemplate.Metadata = &workload.Metadata{Labels: map[string]string{workload.ScaleRepresentativeLabelKey: ""}}
		}},
		{"routing label", "model-uid", func(ms *workload.ModelServing) {
			ms.Spec.Template.Roles[0].EntryTemplate.Metadata = &workload.Metadata{Labels: map[string]string{workload.GroupName + "/model-uid": "copied"}}
		}},
		{"worker marker", workload.InPlaceUpdateStateAnnotationKey, func(ms *workload.ModelServing) {
			role := &ms.Spec.Template.Roles[0]
			role.WorkerReplicas = 1
			role.WorkerTemplate = role.EntryTemplate.DeepCopy()
			role.WorkerTemplate.Metadata = &workload.Metadata{Annotations: map[string]string{workload.InPlaceUpdateStateAnnotationKey: "forged"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
			ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
			tc.mutate(ms)
			resp := admitPlugins(t, admissionv1.Create, nil, ms)
			require.False(t, resp.Allowed)
			require.Contains(t, resp.Result.Message, tc.field)
			require.ErrorContains(t, ValidateHashReconcile(ms).Fatal, tc.field)
		})
	}
}

func TestHashScaleRechecksActiveBudget(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	ms.Spec.Replicas = ptr.To[int32](4)
	ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &workload.RollingUpdateConfiguration{
		MaxUnavailable: ptr.To(intstr.FromString("25%")), Partition: ptr.To(intstr.FromInt32(1)),
	}
	require.NoError(t, ValidateHashReconcile(ms).Fatal)
	require.NoError(t, ValidateHashReconcile(ms).RollBudgetErr)
	ms.Spec.Replicas = ptr.To[int32](3)
	require.NoError(t, ValidateHashReconcile(ms).Fatal)
	require.ErrorContains(t, ValidateHashReconcile(ms).RollBudgetErr, "cannot both resolve to 0")
	ms.Spec.Replicas = ptr.To[int32](0)
	require.NoError(t, ValidateHashReconcile(ms).Fatal)
	require.NoError(t, ValidateHashReconcile(ms).RollBudgetErr)
	ms.Spec.Replicas = ptr.To[int32](3)
	ms.Spec.RolloutStrategy.Type = workload.RoleRollingUpdate
	require.NoError(t, ValidateHashReconcile(ms).Fatal)
	require.NoError(t, ValidateHashReconcile(ms).RollBudgetErr)
}

func TestHashMetadataAdmission(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	ms.UID, ms.Namespace = "parent", "default"
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	child := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name: "child", Namespace: ms.Namespace, UID: "child",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workload.ModelServingKind)},
		Labels:          map[string]string{workload.ModelServingNameLabelKey: ms.Name, workload.RankLabelKey: "0"},
		Annotations:     map[string]string{workload.HashDeletionAnnotationKey: "target"},
	}}
	validator := NewHashMetadataValidator(kthenafake.NewSimpleClientset(ms), "system")
	for _, tc := range []struct {
		name    string
		allowed bool
		mutate  func(*admissionv1.AdmissionRequest, *metav1.PartialObjectMetadata)
	}{
		{"untouched metadata", true, func(_ *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) { obj.Labels["user"] = "value" }},
		{"remove owner", false, func(_ *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) { obj.OwnerReferences = nil }},
		{"remove group", false, func(_ *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) { obj.Labels = nil }},
		{"remove marker", false, func(_ *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) { obj.Annotations = nil }},
		{"forge marker", false, func(_ *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) {
			obj.Annotations[workload.HashDeletionAnnotationKey] = "new"
		}},
		{"controller writes marker", true, func(req *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) {
			req.UserInfo.Username = "system:serviceaccount:system:kthena-controller-manager"
			obj.Annotations[workload.HashDeletionAnnotationKey] = "new"
		}},
		{"wrong manager namespace", false, func(req *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) {
			req.UserInfo.Username = "system:serviceaccount:other:kthena-controller-manager"
			obj.Annotations[workload.HashDeletionAnnotationKey] = "new"
		}},
		{"unowned scale label", false, func(req *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) {
			req.Operation = admissionv1.Create
			obj.OwnerReferences = nil
			delete(obj.Labels, workload.RankLabelKey)
			obj.Labels[workload.ScaleRepresentativeLabelKey] = string(ms.UID)
		}},
		{"forged history", false, func(req *admissionv1.AdmissionRequest, obj *metav1.PartialObjectMetadata) {
			req.Operation = admissionv1.Create
			req.Resource.Resource = "controllerrevisions"
			obj.Annotations = nil
			delete(obj.Labels, workload.RankLabelKey)
		}},
		{"missing old metadata", false, func(req *admissionv1.AdmissionRequest, _ *metav1.PartialObjectMetadata) { req.OldObject.Raw = nil }},
		{"forged status", false, func(req *admissionv1.AdmissionRequest, _ *metav1.PartialObjectMetadata) {
			req.Resource.Resource = "modelservings"
			req.SubResource = "status"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, err := json.Marshal(child)
			require.NoError(t, err)
			req := &admissionv1.AdmissionRequest{UID: "admission", Namespace: ms.Namespace, Operation: admissionv1.Update, OldObject: runtime.RawExtension{Raw: old}}
			req.UserInfo.Username = "user"
			req.Resource.Resource = "pods"
			obj := child.DeepCopy()
			tc.mutate(req, obj)
			if req.SubResource == "status" {
				req.Object.Raw, err = json.Marshal(ms)
			} else {
				req.Object.Raw, err = json.Marshal(obj)
			}
			require.NoError(t, err)
			data, err := json.Marshal(admissionv1.AdmissionReview{Request: req})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/validate-hash-metadata", bytes.NewReader(data))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			validator.Handle(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code)
			var response admissionv1.AdmissionReview
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			require.NotNil(t, response.Response)
			require.Equal(t, req.UID, response.Response.UID)
			require.Equal(t, tc.allowed, response.Response.Allowed, "%+v", response.Response.Result)
		})
	}
}

func TestHashServiceSelectorProtection(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	ms.UID, ms.Namespace = "parent", "default"
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	protector := NewHashMetadataValidator(kthenafake.NewSimpleClientset(ms), "system")
	old := &managedObject{ObjectMeta: metav1.ObjectMeta{
		Name: "entry", Namespace: ms.Namespace,
		Labels: map[string]string{workload.ModelServingNameLabelKey: ms.Name, workload.RankLabelKey: "0"},
	}}
	old.Spec.Selector = map[string]string{workload.RoleIDKey: "instance"}
	raw, err := json.Marshal(old)
	require.NoError(t, err)
	req := &admissionv1.AdmissionRequest{Operation: admissionv1.Update, Namespace: ms.Namespace, OldObject: runtime.RawExtension{Raw: raw}}
	req.Resource.Resource = "services"
	require.NoError(t, protector.validate(t.Context(), req, old))
	// An explicit null and a missing data field are equivalent on both sides.
	var withNull managedObject
	require.NoError(t, json.Unmarshal([]byte(`{"data":null}`), &withNull))
	require.False(t, managedFieldsChanged(&managedObject{}, &withNull))
	obj := *old
	obj.Spec.Selector = map[string]string{workload.RoleIDKey: "other"}
	require.ErrorContains(t, protector.validate(t.Context(), req, &obj), "protected metadata for Hash ModelServing")
}

func TestHashEvidenceProtection(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	ms.UID, ms.Namespace = "parent", "default"
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	index := ms.DeepCopy()
	index.Name, index.UID, index.Spec.ReplicaIdentity = "legacy", "index", ""
	validator := NewHashMetadataValidator(kthenafake.NewSimpleClientset(ms, index), "system")
	meta := metav1.ObjectMeta{
		Namespace: ms.Namespace, Name: trackerConfigMapName(ms.Name),
		OwnerReferences: []metav1.OwnerReference{modelServingOwnerReference(ms)},
		Labels:          map[string]string{workload.ModelServingNameLabelKey: ms.Name},
	}
	tracker := &corev1.ConfigMap{ObjectMeta: meta, Data: map[string]string{trackerEntriesKey: `{"reserved":{}}`}}
	empty := tracker.DeepCopy()
	empty.Data[trackerEntriesKey] = "{}"
	frozen := tracker.DeepCopy()
	frozen.Immutable = ptr.To(true)
	changedOwner := tracker.DeepCopy()
	changedOwner.OwnerReferences = nil
	changedOwner.Labels = nil
	annotated := tracker.DeepCopy()
	annotated.Annotations = map[string]string{"example.com/note": "allowed"}
	history := &appsv1.ControllerRevision{ObjectMeta: *meta.DeepCopy(), Revision: 1, Data: runtime.RawExtension{Raw: []byte(`{"version":"A"}`)}}
	history.Name = "test-revision"
	changedRevision := history.DeepCopy()
	changedRevision.Revision++
	changedData := history.DeepCopy()
	changedData.Data.Raw = []byte(`{"version":"B"}`)
	legacy := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: index.Namespace, Name: "legacy-0-decode-0-0",
		Labels:          map[string]string{workload.ModelServingNameLabelKey: index.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(index, workload.ModelServingKind)},
	}}
	changedLegacy := legacy.DeepCopy()
	changedLegacy.Annotations = map[string]string{"example.com/note": "allowed"}
	for _, tc := range []struct {
		name, resource      string
		old, current        runtime.Object
		controller, allowed bool
	}{
		{"forged tracker", "configmaps", nil, tracker, false, false},
		{"controller reserves eviction", "configmaps", empty, tracker, true, true},
		{"remove reservation", "configmaps", tracker, empty, false, false},
		{"make tracker immutable", "configmaps", tracker, frozen, false, false},
		{"strip ownership", "configmaps", tracker, changedOwner, false, false},
		{"attach owner", "configmaps", changedOwner, tracker, false, false},
		{"user annotation", "configmaps", tracker, annotated, false, true},
		{"renumber revision", "controllerrevisions", history, changedRevision, false, false},
		{"rewrite history", "controllerrevisions", history, changedData, false, false},
		{"legacy create", "pods", nil, legacy, false, true},
		{"legacy update", "pods", legacy, changedLegacy, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &admissionv1.AdmissionRequest{Namespace: ms.Namespace, Operation: admissionv1.Create}
			req.Resource.Resource = tc.resource
			req.UserInfo.Username = "user"
			if tc.controller {
				req.UserInfo.Username = validator.writer
			}
			if tc.old != nil {
				req.Operation = admissionv1.Update
				raw, err := json.Marshal(tc.old)
				require.NoError(t, err)
				req.OldObject.Raw = raw
			}
			raw, err := json.Marshal(tc.current)
			require.NoError(t, err)
			var obj managedObject
			require.NoError(t, json.Unmarshal(raw, &obj))
			err = validator.validate(t.Context(), req, &obj)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "only the controller manager")
			}
		})
	}
}

func TestHashRolloutGranularity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity workload.ReplicaIdentity
		from, to workload.RolloutStrategyType
		allowed  bool
	}{
		{"default to explicit", "Hash", "", workload.ServingGroupRollingUpdate, true},
		{"explicit to default", "Hash", workload.ServingGroupRollingUpdate, "", true},
		{"group to role", "Hash", workload.ServingGroupRollingUpdate, workload.RoleRollingUpdate, false},
		{"role to default", "Hash", workload.RoleRollingUpdate, "", false},
		{"legacy", "", workload.ServingGroupRollingUpdate, workload.RoleRollingUpdate, true},
		{"index", "Index", workload.RoleRollingUpdate, workload.ServingGroupRollingUpdate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := immutableAdmissionModelServing(tc.from)
			old.Spec.ReplicaIdentity = tc.identity
			if tc.from == "" {
				old.Spec.RolloutStrategy = nil
			}
			next := old.DeepCopy()
			next.Spec.RolloutStrategy = &workload.RolloutStrategy{Type: tc.to}
			resp := admitPlugins(t, admissionv1.Update, old, next)
			require.Equal(t, tc.allowed, resp.Allowed, "%+v", resp.Result)
			if !tc.allowed {
				require.Contains(t, resp.Result.Message, "spec.rolloutStrategy.type")
			}
		})
	}
}

func TestHashGangColdStart(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.RoleRollingUpdate)
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	extra := ms.Spec.Template.Roles[0].DeepCopy()
	extra.Name = "cache"
	ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, *extra)
	ms.Spec.RolloutStrategy.RoleCoordination = &workload.RoleCoordination{
		MaxSkew: ptr.To(intstr.FromString("10%")), Dependencies: []workload.RoleRolloutDependency{
			{Role: "prefill", DependsOn: []string{"decode"}}, {Role: "decode", DependsOn: []string{"cache"}},
		},
	}
	for _, tc := range []struct {
		name      string
		minima    map[string]int32
		scheduler string
		identity  workload.ReplicaIdentity
		allowed   bool
	}{
		{"explicit root", map[string]int32{"prefill": 1}, "volcano", "Hash", false},
		{"staged root", map[string]int32{"prefill": 0, "decode": 1}, "volcano", "Hash", true},
		{"interior", map[string]int32{"decode": 1, "cache": 1}, "volcano", "Hash", true},
		{"implicit", nil, "volcano", "Hash", true},
		{"index", map[string]int32{"prefill": 1}, "volcano", "Index", true},
		{"no PG", map[string]int32{"prefill": 1}, "default-scheduler", "Hash", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := ms.DeepCopy()
			obj.Spec.ReplicaIdentity, obj.Spec.SchedulerName = tc.identity, tc.scheduler
			obj.Spec.Template.GangPolicy = &workload.GangPolicy{MinRoleReplicas: tc.minima}
			resp := admitPlugins(t, admissionv1.Create, nil, obj)
			require.Equal(t, tc.allowed, resp.Allowed, "%+v", resp.Result)
			if !tc.allowed {
				require.Contains(t, resp.Result.Message, "deadlocks cold start")
				// Unrelated updates on an already-existing object with unchanged gangPolicy remain allowed.
				require.True(t, admitPlugins(t, admissionv1.Update, obj, obj.DeepCopy()).Allowed)
				// Introducing a deadlocking gangPolicy via UPDATE must be rejected.
				validOld := obj.DeepCopy()
				validOld.Spec.Template.GangPolicy = nil
				updateResp := admitPlugins(t, admissionv1.Update, validOld, obj)
				require.False(t, updateResp.Allowed)
				require.Contains(t, updateResp.Result.Message, "deadlocks cold start")
			}
		})
	}
}

func TestHashValidationScope(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &workload.RollingUpdateConfiguration{Partition: ptr.To(intstr.FromInt(4)), MaxUnavailable: ptr.To(intstr.FromInt(3))}
	require.False(t, admitPlugins(t, admissionv1.Create, nil, ms).Allowed)
	result := ValidateHashReconcile(ms)
	require.NoError(t, result.Fatal)
	require.Len(t, result.Warnings, 2)
	ms.Spec.RolloutStrategy.Type = workload.RoleRollingUpdate
	ms.Spec.Template.Roles[1].MaxUnavailable = ptr.To(intstr.FromString("25%"))
	result = ValidateHashReconcile(ms)
	require.NoError(t, result.Fatal)
	require.NoError(t, result.RollBudgetErr)
	require.Len(t, result.RoleRollErrs, 1)
	require.ErrorContains(t, result.RoleRollErrs["decode"], "cannot both resolve")
	ms.Spec.Template.Roles[1].MaxSurge = ptr.To(intstr.FromString("bad"))
	require.ErrorContains(t, ValidateHashReconcile(ms).Fatal, "maxSurge")
	ms.Spec.Template.Roles[1].MaxSurge = ptr.To(intstr.FromInt(2147483647))
	require.ErrorContains(t, ValidateHashReconcile(ms).Fatal, "cannot exceed")
	ms.Spec.Template.Roles[1].MaxSurge = nil
	ms.Spec.Replicas = ptr.To[int32](0)
	ms.Spec.RolloutStrategy.EvictionStrategy = &workload.EvictionStrategySpec{MinAvailable: ptr.To(intstr.FromInt(1))}
	require.NoError(t, ValidateHashReconcile(ms).Fatal)
	ms.Spec.RolloutStrategy.EvictionStrategy.MaxUnavailable = ptr.To(intstr.FromInt(1))
	require.ErrorContains(t, ValidateHashReconcile(ms).Fatal, "mutually exclusive")
}

func TestHashMetadataOrphanAndTrackerDelete(t *testing.T) {
	now := metav1.Now()
	liveMS := &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "hash-live", UID: "uid-live"},
		Spec:       workload.ModelServingSpec{ReplicaIdentity: workload.ReplicaIdentityHash},
	}
	orphaningMS := &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "hash-orphan",
			UID:               "uid-orphan",
			DeletionTimestamp: &now,
			Finalizers:        []string{metav1.FinalizerOrphanDependents},
		},
		Spec: workload.ModelServingSpec{ReplicaIdentity: workload.ReplicaIdentityHash},
	}
	deletingMS := &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              "hash-deleting",
			UID:               "uid-deleting",
			DeletionTimestamp: &now,
		},
		Spec: workload.ModelServingSpec{ReplicaIdentity: workload.ReplicaIdentityHash},
	}
	validator := NewHashMetadataValidator(kthenafake.NewSimpleClientset(liveMS, orphaningMS, deletingMS), "system")

	makePod := func(owner *workload.ModelServing) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: owner.Namespace,
				Name:      owner.Name + "-abcdefgh-12345678-0",
				Labels: map[string]string{
					workload.ModelServingNameLabelKey: owner.Name,
					workload.GroupNameLabelKey:        owner.Name + "-abcdefgh",
					workload.RoleIDKey:                "12345678",
					workload.RankLabelKey:             "0",
				},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, workload.ModelServingKind)},
			},
		}
	}

	orphanPodOld := makePod(orphaningMS)
	orphanPodNew := orphanPodOld.DeepCopy()
	orphanPodNew.OwnerReferences = nil

	orphanPodTampered := orphanPodNew.DeepCopy()
	orphanPodTampered.Labels[workload.RankLabelKey] = "1"

	livePodOld := makePod(liveMS)
	livePodNew := livePodOld.DeepCopy()
	livePodNew.OwnerReferences = nil

	deletingNoOrphanOld := makePod(deletingMS)
	deletingNoOrphanNew := deletingNoOrphanOld.DeepCopy()
	deletingNoOrphanNew.OwnerReferences = nil

	for _, tc := range []struct {
		name     string
		old, cur runtime.Object
		allowed  bool
	}{
		{"verified cascade orphan", orphanPodOld, orphanPodNew, true},
		{"orphan with label tamper", orphanPodOld, orphanPodTampered, false},
		{"strip owner on live ms", livePodOld, livePodNew, false},
		{"strip owner without orphan finalizer", deletingNoOrphanOld, deletingNoOrphanNew, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRaw, err := json.Marshal(tc.old)
			require.NoError(t, err)
			curRaw, err := json.Marshal(tc.cur)
			require.NoError(t, err)
			req := &admissionv1.AdmissionRequest{
				Namespace: "default",
				Operation: admissionv1.Update,
				Resource:  metav1.GroupVersionResource{Resource: "pods"},
				OldObject: runtime.RawExtension{Raw: oldRaw},
			}
			req.UserInfo.Username = "system:serviceaccount:kube-system:generic-garbage-collector"
			var obj managedObject
			require.NoError(t, json.Unmarshal(curRaw, &obj))
			err = validator.validate(t.Context(), req, &obj)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}

	makeTracker := func(owner *workload.ModelServing) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       owner.Namespace,
				Name:            utils.HashTrackerName(owner.Name),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, workload.ModelServingKind)},
			},
			Data: map[string]string{"entries": `{"g1":{}}`},
		}
	}
	goneMS := &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "hash-gone", UID: "uid-gone"},
		Spec:       workload.ModelServingSpec{ReplicaIdentity: workload.ReplicaIdentityHash},
	}

	for _, tc := range []struct {
		name       string
		resource   string
		obj        runtime.Object
		controller bool
		allowed    bool
	}{
		{"deny non-manager delete of active tracker", "configmaps", makeTracker(liveMS), false, false},
		{"allow controller delete of active tracker", "configmaps", makeTracker(liveMS), true, true},
		{"allow delete when owner is deleting", "configmaps", makeTracker(deletingMS), false, true},
		{"allow delete when owner is gone", "configmaps", makeTracker(goneMS), false, true},
		{"deny non-manager delete of active revision", "controllerrevisions", &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       liveMS.Namespace,
				Name:            liveMS.Name + "-rev1",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(liveMS, workload.ModelServingKind)},
			},
		}, false, false},
		{"allow controller delete of active revision", "controllerrevisions", &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       liveMS.Namespace,
				Name:            liveMS.Name + "-rev1",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(liveMS, workload.ModelServingKind)},
			},
		}, true, true},
		{"allow revision delete when owner is deleting", "controllerrevisions", &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       deletingMS.Namespace,
				Name:            deletingMS.Name + "-rev1",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deletingMS, workload.ModelServingKind)},
			},
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRaw, err := json.Marshal(tc.obj)
			require.NoError(t, err)
			review := admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       "req-del",
					Namespace: "default",
					Operation: admissionv1.Delete,
					Resource:  metav1.GroupVersionResource{Resource: tc.resource},
					OldObject: runtime.RawExtension{Raw: oldRaw},
				},
			}
			review.Request.UserInfo.Username = "user"
			if tc.controller {
				review.Request.UserInfo.Username = validator.writer
			}
			body, err := json.Marshal(review)
			require.NoError(t, err)
			httpReq := httptest.NewRequest(http.MethodPost, "/validate-hash-metadata", bytes.NewReader(body))
			httpReq.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			validator.Handle(rec, httpReq)
			require.Equal(t, http.StatusOK, rec.Code)
			var resp admissionv1.AdmissionReview
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, tc.allowed, resp.Response.Allowed, "%+v", resp.Response.Result)
		})
	}

	// External image-only updates on Hash Pods must be rejected so running images cannot drift from revision labels.
	imgPodOld := makePod(liveMS)
	imgPodOld.Spec.Containers = []corev1.Container{{Name: "main", Image: "v1"}}
	imgPodOld.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "init-v1"}}
	imgPodNew := imgPodOld.DeepCopy()
	imgPodNew.Spec.Containers[0].Image = "v2"
	initPodNew := imgPodOld.DeepCopy()
	initPodNew.Spec.InitContainers[0].Image = "init-v2"

	for _, tc := range []struct {
		name       string
		cur        *corev1.Pod
		controller bool
		allowed    bool
	}{
		{"deny external container image update", imgPodNew, false, false},
		{"deny external initContainer image update", initPodNew, false, false},
		{"allow controller container image update", imgPodNew, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRaw, err := json.Marshal(imgPodOld)
			require.NoError(t, err)
			curRaw, err := json.Marshal(tc.cur)
			require.NoError(t, err)
			req := &admissionv1.AdmissionRequest{
				Namespace: "default",
				Operation: admissionv1.Update,
				Resource:  metav1.GroupVersionResource{Resource: "pods"},
				OldObject: runtime.RawExtension{Raw: oldRaw},
			}
			req.UserInfo.Username = "user"
			if tc.controller {
				req.UserInfo.Username = validator.writer
			}
			var obj managedObject
			require.NoError(t, json.Unmarshal(curRaw, &obj))
			err = validator.validate(t.Context(), req, &obj)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestHashCoordinatedDependencySurgeCapacity(t *testing.T) {
	baseMS := func(identity workload.ReplicaIdentity, surge int) *workload.ModelServing {
		ms := immutableAdmissionModelServing(workload.RoleRollingUpdate)
		ms.Spec.ReplicaIdentity = identity
		ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](1)
		ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](1)
		ms.Spec.Template.Roles[1].MaxSurge = ptr.To(intstr.FromInt(surge))
		ms.Spec.RolloutStrategy.RoleCoordination = &workload.RoleCoordination{
			MaxSkew: ptr.To(intstr.FromString("50%")),
			Dependencies: []workload.RoleRolloutDependency{
				{Role: "prefill", DependsOn: []string{"decode"}},
			},
		}
		return ms
	}

	for _, tc := range []struct {
		name     string
		identity workload.ReplicaIdentity
		surge    int
		allowed  bool
	}{
		{"hash single-replica dependency with surge=1", workload.ReplicaIdentityHash, 1, true},
		{"hash single-replica dependency with surge=0", workload.ReplicaIdentityHash, 0, false},
		{"index single-replica dependency with surge=1", workload.ReplicaIdentityIndex, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldMS := baseMS(tc.identity, tc.surge)
			newMS := oldMS.DeepCopy()
			newMS.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "v2"
			newMS.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = "v2"
			resp := admitPlugins(t, admissionv1.Update, oldMS, newMS)
			require.Equal(t, tc.allowed, resp.Allowed, "%+v", resp.Result)
			if !tc.allowed {
				require.Contains(t, resp.Result.Message, "cannot create target-version capacity")
			}
		})
	}

	// Dropping maxSurge from 1 to 0 while a coordinated rollout is in progress must be rejected for Hash.
	inProgressOld := baseMS(workload.ReplicaIdentityHash, 1)
	inProgressOld.Generation = 2
	inProgressOld.Status.ObservedGeneration = 1
	inProgressNew := inProgressOld.DeepCopy()
	inProgressNew.Spec.Template.Roles[1].MaxSurge = ptr.To(intstr.FromInt(0))
	resp := admitPlugins(t, admissionv1.Update, inProgressOld, inProgressNew)
	require.False(t, resp.Allowed)
	require.Contains(t, resp.Result.Message, "must retain capacity")

	// MaxSurge-only edits on Index workloads must not trigger the Hash surge capacity check.
	indexOld := baseMS(workload.ReplicaIdentityIndex, 1)
	indexOld.Generation = 2
	indexOld.Status.ObservedGeneration = 1
	indexNew := indexOld.DeepCopy()
	indexNew.Spec.Template.Roles[1].MaxSurge = ptr.To(intstr.FromInt(0))
	require.True(t, admitPlugins(t, admissionv1.Update, indexOld, indexNew).Allowed)

	// Full Hash rollback (all selected Roles set partition == replicas) must be allowed even during an active coordinated rollout.
	rollbackNew := inProgressOld.DeepCopy()
	rollbackNew.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(1))
	rollbackNew.Spec.Template.Roles[1].Partition = ptr.To(intstr.FromInt(1))
	require.True(t, admitPlugins(t, admissionv1.Update, inProgressOld, rollbackNew).Allowed)

	// Without surge a single-replica dependency has no slot for the stable copy next to
	// the target copy that an unfinished caller still depends on, so the rollback would stall.
	noSlot := rollbackNew.DeepCopy()
	noSlot.Spec.Template.Roles[1].MaxSurge = ptr.To(intstr.FromInt(0))
	resp = admitPlugins(t, admissionv1.Update, inProgressOld, noSlot)
	require.False(t, resp.Allowed)
	require.Contains(t, resp.Result.Message, "one stable and one target replica")
}

// A Hash partition is a stable-version quota. A dependency needs no
// target-version capacity once it and every Role reaching it are stable-only.
func TestHashStableOnlyDependencyExemption(t *testing.T) {
	const caller, provider, other = 0, 1, 2
	base := func(identity workload.ReplicaIdentity) *workload.ModelServing {
		ms := immutableAdmissionModelServing(workload.RoleRollingUpdate)
		ms.Spec.ReplicaIdentity = identity
		extra := ms.Spec.Template.Roles[provider].DeepCopy()
		extra.Name = "cache"
		ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, *extra)
		for i := range ms.Spec.Template.Roles {
			ms.Spec.Template.Roles[i].Replicas = ptr.To[int32](2)
		}
		ms.Spec.RolloutStrategy.RoleCoordination = &workload.RoleCoordination{
			MaxSkew:      ptr.To(intstr.FromString("50%")),
			Dependencies: []workload.RoleRolloutDependency{{Role: "prefill", DependsOn: []string{"decode"}}},
		}
		return ms
	}
	setImage := func(ms *workload.ModelServing, roles ...int) {
		for _, i := range roles {
			ms.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = "v2"
		}
	}
	setPartition := func(ms *workload.ModelServing, value int, roles ...int) {
		for _, i := range roles {
			ms.Spec.Template.Roles[i].Partition = ptr.To(intstr.FromInt(value))
		}
	}
	setReplicas := func(ms *workload.ModelServing, value int32, roles ...int) {
		for _, i := range roles {
			ms.Spec.Template.Roles[i].Replicas = ptr.To(value)
		}
	}
	for _, tc := range []struct {
		name       string
		identity   workload.ReplicaIdentity
		inProgress bool
		mutate     func(*workload.ModelServing)
		allowed    bool
		message    string
	}{
		{
			name: "full rollback restoring templates", identity: workload.ReplicaIdentityHash, inProgress: true,
			mutate: func(ms *workload.ModelServing) {
				setImage(ms, caller, provider)
				setPartition(ms, 2, caller, provider, other)
			},
			allowed: true,
		},
		{
			name: "index keeps ordinal partition rule", identity: workload.ReplicaIdentityIndex, inProgress: true,
			mutate: func(ms *workload.ModelServing) {
				setImage(ms, caller, provider)
				setPartition(ms, 2, caller, provider, other)
			},
			message: "must leave target-version capacity outside partition",
		},
		{
			name: "caller still rolls forward", identity: workload.ReplicaIdentityHash,
			mutate: func(ms *workload.ModelServing) {
				setImage(ms, caller, provider)
				setPartition(ms, 2, provider)
			},
			message: "must leave target-version capacity outside partition",
		},
		{
			name: "dormant component beside an active Role", identity: workload.ReplicaIdentityHash, inProgress: true,
			mutate: func(ms *workload.ModelServing) {
				setImage(ms, other)
				setReplicas(ms, 0, caller, provider)
			},
			allowed: true,
		},
		{
			name: "new caller has no stable version to hold", identity: workload.ReplicaIdentityHash,
			mutate: func(ms *workload.ModelServing) {
				router := ms.Spec.Template.Roles[caller].DeepCopy()
				router.Name = "router"
				ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, *router)
				ms.Spec.RolloutStrategy.RoleCoordination.Dependencies = append(ms.Spec.RolloutStrategy.RoleCoordination.Dependencies,
					workload.RoleRolloutDependency{Role: "router", DependsOn: []string{"decode"}})
				setImage(ms, provider)
				setPartition(ms, 2, caller, provider, other, 3)
			},
			message: "must leave target-version capacity outside partition",
		},
		{
			name: "provider scaled to zero under a live caller", identity: workload.ReplicaIdentityHash, inProgress: true,
			mutate:  func(ms *workload.ModelServing) { setReplicas(ms, 0, provider) },
			message: "must retain capacity",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := base(tc.identity)
			if tc.inProgress {
				old.Generation, old.Status.ObservedGeneration = 2, 1
			}
			next := old.DeepCopy()
			tc.mutate(next)
			resp := admitPlugins(t, admissionv1.Update, old, next)
			require.Equal(t, tc.allowed, resp.Allowed, "%+v", resp.Result)
			if !tc.allowed {
				assert.Contains(t, resp.Result.Message, tc.message)
			}
		})
	}
}

// An added non-controller owner keeps a child alive after its ModelServing is
// deleted, and a PodGroup spec edit can weaken gang scheduling. Both leave the
// protected label and annotation keys untouched.
func TestHashOwnerReferencesAndPodGroupSpecProtection(t *testing.T) {
	hashMS := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	hashMS.Name, hashMS.UID, hashMS.Namespace = "hash-ms", "hash-uid", "default"
	hashMS.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	indexMS := hashMS.DeepCopy()
	indexMS.Name, indexMS.UID, indexMS.Spec.ReplicaIdentity = "index-ms", "index-uid", workload.ReplicaIdentityIndex
	validator := NewHashMetadataValidator(kthenafake.NewSimpleClientset(hashMS, indexMS), "system")

	podGroup := func(owner *workload.ModelServing, minMember int32, running int32) *scheduling.PodGroup {
		return &scheduling.PodGroup{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: owner.Namespace, Name: owner.Name + "-abcdefgh",
				Labels:          map[string]string{workload.ModelServingNameLabelKey: owner.Name, workload.GroupNameLabelKey: owner.Name + "-abcdefgh"},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, workload.ModelServingKind)},
			},
			Spec:   scheduling.PodGroupSpec{MinMember: minMember, MinTaskMember: map[string]int32{"decode": minMember}},
			Status: scheduling.PodGroupStatus{Running: running},
		}
	}
	extraOwner := func(owner *workload.ModelServing) *scheduling.PodGroup {
		pg := podGroup(owner, 4, 0)
		pg.OwnerReferences = append(pg.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "keeper", UID: "keeper"})
		return pg
	}
	unblocked := podGroup(hashMS, 4, 0)
	unblocked.OwnerReferences[0].BlockOwnerDeletion = ptr.To(false)

	for _, tc := range []struct {
		name     string
		old, obj *scheduling.PodGroup
		allowed  bool
	}{
		{"status only", podGroup(hashMS, 4, 0), podGroup(hashMS, 4, 3), true},
		{"hash minMember weakened", podGroup(hashMS, 4, 0), podGroup(hashMS, 1, 0), false},
		{"index spec remains editable", podGroup(indexMS, 4, 0), podGroup(indexMS, 1, 0), true},
		{"hash extra owner appended", podGroup(hashMS, 4, 0), extraOwner(hashMS), false},
		{"hash owner flag changed", podGroup(hashMS, 4, 0), unblocked, false},
		{"index extra owner appended", podGroup(indexMS, 4, 0), extraOwner(indexMS), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRaw, err := json.Marshal(tc.old)
			require.NoError(t, err)
			raw, err := json.Marshal(tc.obj)
			require.NoError(t, err)
			obj := &managedObject{}
			require.NoError(t, json.Unmarshal(raw, obj))
			req := &admissionv1.AdmissionRequest{
				Operation: admissionv1.Update, Namespace: hashMS.Namespace,
				Resource:  metav1.GroupVersionResource{Group: "scheduling.volcano.sh", Version: "v1beta1", Resource: "podgroups"},
				OldObject: runtime.RawExtension{Raw: oldRaw}, Object: runtime.RawExtension{Raw: raw},
			}
			req.UserInfo.Username = "user:alice"
			err = validator.validate(t.Context(), req, obj)
			if tc.allowed {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "only the controller manager")
			}
		})
	}
}

// The admission match condition lists the protected keys in CEL. A key missing
// there would let an edit bypass the validator without reaching this package.
func TestHashManagedKeysCoveredByMatchCondition(t *testing.T) {
	raw, err := os.ReadFile("../../../charts/kthena/charts/workload/templates/kthena-controller-manager/component/validating-webhook.yaml")
	require.NoError(t, err)
	_, condition, found := strings.Cut(string(raw), "- name: protected-change")
	require.True(t, found)
	condition, _, found = strings.Cut(condition, "    rules:")
	require.True(t, found)
	for _, key := range slices.Concat(hashManagedLabels, hashManagedAnnotations) {
		assert.Contains(t, condition, "'"+key+"'", "protected key missing from the protected-change match condition")
	}
}

// Budgets of the other protection level are rejected when a strategy is
// created or changed. They are ignored at runtime, so reconciliation of an
// admitted object must not treat them as an invalid spec.
func TestHashEvictionBudgetLevel(t *testing.T) {
	ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	ms.Spec.RolloutStrategy.EvictionStrategy = &workload.EvictionStrategySpec{
		MinAvailable:     ptr.To(intstr.FromInt(1)),
		RoleMinAvailable: map[string]intstr.IntOrString{"decode": intstr.FromInt(1)},
	}
	resp := admitPlugins(t, admissionv1.Create, nil, ms)
	require.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "roleMinAvailable requires protectionLevel Role")

	unrelated := ms.DeepCopy()
	unrelated.Spec.Replicas = ptr.To(*ms.Spec.Replicas + 1)
	assert.True(t, admitPlugins(t, admissionv1.Update, ms, unrelated).Allowed, "an unchanged legacy strategy stays admissible")
	assert.NoError(t, ValidateHashReconcile(ms).Fatal)
}

// Template metadata is applied on top of the controller's labels. An Index
// template must not carry the keys that authorize Hash work, or its Pods could
// pose as the /scale representative of a Hash workload in the same namespace.
func TestIndexTemplateRejectsHashAuthorizationKeys(t *testing.T) {
	for _, tc := range []struct {
		name        string
		labels      map[string]string
		annotations map[string]string
		allowed     bool
	}{
		{name: "scale representative label", labels: map[string]string{workload.ScaleRepresentativeLabelKey: "other-uid"}},
		{name: "deletion marker annotation", annotations: map[string]string{workload.HashDeletionAnnotationKey: "marker"}},
		{name: "user metadata", labels: map[string]string{"app": "demo"}, annotations: map[string]string{"note": "x"}, allowed: true},
		{name: "rank stays usable for Index", labels: map[string]string{workload.RankLabelKey: "0"}, allowed: true},
	} {
		for _, worker := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/worker=%t", tc.name, worker), func(t *testing.T) {
				ms := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
				ms.Spec.ReplicaIdentity = workload.ReplicaIdentityIndex
				old := ms.DeepCopy()
				metadata := &workload.Metadata{Labels: tc.labels, Annotations: tc.annotations}
				if worker {
					ms.Spec.Template.Roles[0].WorkerReplicas = 1
					ms.Spec.Template.Roles[0].WorkerTemplate = ms.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
					ms.Spec.Template.Roles[0].WorkerTemplate.Metadata = metadata
				} else {
					ms.Spec.Template.Roles[0].EntryTemplate.Metadata = metadata
				}
				for _, resp := range []*admissionv1.AdmissionResponse{
					admitPlugins(t, admissionv1.Create, nil, ms),
					admitPlugins(t, admissionv1.Update, old, ms),
				} {
					require.Equal(t, tc.allowed, resp.Allowed, "%+v", resp.Result)
					if !tc.allowed {
						assert.Contains(t, resp.Result.Message, "reserved for controller-managed workload metadata")
					}
				}
				// An object admitted before the keys were reserved still accepts unrelated updates.
				scaled := ms.DeepCopy()
				scaled.Spec.Replicas = ptr.To(*ms.Spec.Replicas + 1)
				resp := admitPlugins(t, admissionv1.Update, ms, scaled)
				assert.True(t, resp.Allowed, "%+v", resp.Result)
			})
		}
	}
}

func TestHashLongModelServingName(t *testing.T) {
	long60 := strings.Repeat("a", 60)
	long64 := strings.Repeat("a", 64)

	hashOK := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	hashOK.Name = long60
	hashOK.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	require.True(t, admitPlugins(t, admissionv1.Create, nil, hashOK).Allowed)

	indexTooLong := hashOK.DeepCopy()
	indexTooLong.Spec.ReplicaIdentity = workload.ReplicaIdentityIndex
	require.False(t, admitPlugins(t, admissionv1.Create, nil, indexTooLong).Allowed)

	hashTooLong := hashOK.DeepCopy()
	hashTooLong.Name = long64
	require.False(t, admitPlugins(t, admissionv1.Create, nil, hashTooLong).Allowed)
}

func TestHashMetadataRejectsUnownedPodLabelForgery(t *testing.T) {
	hashMS := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	hashMS.Name = "hash-ms"
	hashMS.UID = "hash-uid"
	hashMS.Spec.ReplicaIdentity = workload.ReplicaIdentityHash

	indexMS := immutableAdmissionModelServing(workload.ServingGroupRollingUpdate)
	indexMS.Name = "index-ms"
	indexMS.UID = "index-uid"
	indexMS.Spec.ReplicaIdentity = workload.ReplicaIdentityIndex

	validator := NewHashMetadataValidator(kthenafake.NewSimpleClientset(hashMS, indexMS), "system")

	for _, tc := range []struct {
		name    string
		msName  string
		user    string
		allowed bool
	}{
		{"external unowned pod targeting hash ms rejected", "hash-ms", "user:alice", false},
		{"manager unowned pod targeting hash ms allowed", "hash-ms", "system:serviceaccount:system:kthena-controller-manager", true},
		{"external unowned pod targeting index ms allowed", "index-ms", "user:alice", true},
		{"unrelated pod with rank label allowed", "", "user:alice", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			labels := map[string]string{
				workload.RoleLabelKey: "decode",
				workload.RankLabelKey: "0",
			}
			if tc.msName != "" {
				labels[workload.ModelServingNameLabelKey] = tc.msName
				labels[workload.GroupNameLabelKey] = tc.msName + "-aaaaaaaa"
				labels[workload.RoleIDKey] = "bbbbbbbb"
			}
			obj := &managedObject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "forged-pod",
					Namespace: hashMS.Namespace,
					Labels:    labels,
				},
			}
			req := &admissionv1.AdmissionRequest{
				Operation: admissionv1.Create,
				Namespace: hashMS.Namespace,
				Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "pods"},
			}
			req.UserInfo.Username = tc.user
			err := validator.validate(t.Context(), req, obj)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
