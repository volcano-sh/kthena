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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// HashMetadataValidator protects the evidence used to resume work after a
// restart. It is registered independently of the optional eviction webhook.
type HashMetadataValidator struct {
	// client is used to look up the owning ModelServing when validating child object mutations.
	client clientset.Interface
	// writer is the ServiceAccount username of kthena-controller-manager permitted to write protected fields.
	writer string
}

// NewHashMetadataValidator creates a HashMetadataValidator authorizing only the controller manager
// ServiceAccount in namespace to mutate protected Hash metadata.
func NewHashMetadataValidator(client clientset.Interface, namespace string) *HashMetadataValidator {
	return &HashMetadataValidator{
		client: client,
		writer: "system:serviceaccount:" + namespace + ":kthena-controller-manager",
	}
}

type managedContainer struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

// managedObject is a minimal projection of Kubernetes objects (Pod, Service, ControllerRevision,
// ConfigMap, or ModelServing) containing only the fields protected by HashMetadataValidator.
type managedObject struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		// ReplicaIdentity is populated when validating ModelServing status subresource updates.
		ReplicaIdentity workload.ReplicaIdentity `json:"replicaIdentity"`
		// Selector maps label key -> label value on Service specs to guard against selector tampering.
		Selector map[string]string `json:"selector"`
		// Containers and InitContainers guard against external image-only Pod updates that drift from revision labels.
		Containers     []managedContainer `json:"containers"`
		InitContainers []managedContainer `json:"initContainers"`
	} `json:"spec"`
	// Data holds ControllerRevision data or eviction tracker ConfigMap data.
	// A missing field and a JSON null both mean no data on a Service or Pod.
	Data *json.RawMessage `json:"data,omitempty"`
	// Revision holds the ControllerRevision sequence number.
	Revision int64 `json:"revision,omitempty"`
	// Immutable holds the ConfigMap immutability flag on eviction trackers.
	Immutable bool `json:"immutable,omitempty"`
}

// Handle serves HTTP AdmissionReview requests for protected Hash metadata validation.
func (v *HashMetadataValidator) Handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, fmt.Sprintf("invalid Content-Type, expected application/json, got %s", r.Header.Get("Content-Type")), http.StatusBadRequest)
		return
	}
	var body []byte
	if r.Body != nil {
		defer r.Body.Close()
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, fmt.Sprintf("failed to read request body: %v", err), http.StatusBadRequest)
			return
		}
	}
	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil || review.Request == nil {
		http.Error(w, "failed to decode AdmissionReview request", http.StatusBadRequest)
		return
	}
	var obj *managedObject
	if review.Request.Operation != admissionv1.Delete {
		obj = &managedObject{}
		if err := json.Unmarshal(review.Request.Object.Raw, obj); err != nil {
			http.Error(w, fmt.Sprintf("failed to decode object: %v", err), http.StatusBadRequest)
			return
		}
	}
	err := v.validate(r.Context(), review.Request, obj)
	review.Response = &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: err == nil}
	if err != nil {
		review.Response.Result = &metav1.Status{Reason: metav1.StatusReasonForbidden, Message: err.Error()}
	}
	if err := utils.SendAdmissionResponse(w, &review); err != nil {
		klog.Errorf("failed to send Hash metadata admission response: %v", err)
	}
}

// validate rejects unauthorized creates, updates, or tracker deletions that touch protected Hash labels,
// annotations, ownerReferences, selectors, ControllerRevision data, eviction tracker ConfigMaps, or Hash
// ModelServing status. Returns nil if allowed.
func (v *HashMetadataValidator) validate(ctx context.Context, req *admissionv1.AdmissionRequest, obj *managedObject) error {
	if req.UserInfo.Username == v.writer {
		return nil
	}
	if req.Operation == admissionv1.Delete {
		return v.validateDelete(ctx, req)
	}
	old := &managedObject{}
	if req.Operation == admissionv1.Update {
		if err := json.Unmarshal(req.OldObject.Raw, old); err != nil || old.Name == "" {
			return fmt.Errorf("missing or invalid old object for Hash metadata validation")
		}
	}
	if req.Resource.Resource == "modelservings" && req.SubResource == "status" {
		if obj.Spec.ReplicaIdentity == workload.ReplicaIdentityHash || old.Spec.ReplicaIdentity == workload.ReplicaIdentityHash {
			return fmt.Errorf("only the controller manager may update Hash ModelServing status")
		}
		return nil
	}
	if req.Operation == admissionv1.Update {
		specChanged := req.Resource.Resource == "podgroups" && podGroupSpecChanged(req)
		if !specChanged && !managedFieldsChanged(old, obj) {
			return nil
		}
		if !specChanged && v.isVerifiedOrphanUpdate(ctx, req, old, obj) {
			return nil
		}
	}

	// Check both sides to cover removal of labels or the controller owner.
	// An unowned Pod must not be able to forge a /scale representative or
	// Hash deletion marker; rank is checked below against Hash ownership.
	for _, candidate := range []*managedObject{old, obj} {
		if _, exists := candidate.Labels[workload.ScaleRepresentativeLabelKey]; exists {
			return fmt.Errorf("only the controller manager may write protected Hash metadata")
		}
		if _, exists := candidate.Annotations[workload.HashDeletionAnnotationKey]; exists {
			return fmt.Errorf("only the controller manager may write protected Hash metadata")
		}
	}

	// Revisions do not carry an instance ID. Also reject attempts to attach
	// an object without the required identity labels to a Hash owner, or to
	// forge an unowned object targeting a live Hash ModelServing's selector.
	for _, candidate := range []*managedObject{old, obj} {
		if ref := metav1.GetControllerOfNoCopy(candidate); ref != nil &&
			ref.Kind == workload.ModelServingKind.Kind && ref.APIVersion == workload.GroupVersion.String() {
			ms, err := v.client.WorkloadV1alpha1().ModelServings(req.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("cannot verify ModelServing owner: %w", err)
			}
			if ms.UID == ref.UID && ms.Spec.ReplicaIdentity == workload.ReplicaIdentityHash {
				return fmt.Errorf("only the controller manager may write protected metadata for Hash ModelServing %s", ms.Name)
			}
		}
		if name := candidate.Labels[workload.ModelServingNameLabelKey]; name != "" {
			ms, err := v.client.WorkloadV1alpha1().ModelServings(req.Namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("cannot verify ModelServing %s: %w", name, err)
			}
			if ms.Spec.ReplicaIdentity == workload.ReplicaIdentityHash {
				return fmt.Errorf("only the controller manager may write protected metadata for Hash ModelServing %s", ms.Name)
			}
		}
	}
	return nil
}

// validateDelete protects active Hash eviction tracker ConfigMaps and ControllerRevisions from
// unauthorized deletion while allowing garbage collection once the owning ModelServing is deleting or gone.
func (v *HashMetadataValidator) validateDelete(ctx context.Context, req *admissionv1.AdmissionRequest) error {
	if req.SubResource != "" || (req.Resource.Resource != "configmaps" && req.Resource.Resource != "controllerrevisions") {
		return nil
	}
	old := &managedObject{}
	if err := json.Unmarshal(req.OldObject.Raw, old); err != nil || old.Name == "" {
		return fmt.Errorf("missing or invalid old object for Hash deletion validation")
	}
	ref := metav1.GetControllerOfNoCopy(old)
	if ref == nil || ref.Kind != workload.ModelServingKind.Kind || ref.APIVersion != workload.GroupVersion.String() {
		return nil
	}
	if req.Resource.Resource == "configmaps" && old.Name != utils.HashTrackerName(ref.Name) {
		return nil
	}
	ms, err := v.client.WorkloadV1alpha1().ModelServings(req.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot verify ModelServing owner: %w", err)
	}
	if ms.UID == ref.UID && ms.Spec.ReplicaIdentity == workload.ReplicaIdentityHash && ms.DeletionTimestamp == nil {
		if req.Resource.Resource == "controllerrevisions" {
			return fmt.Errorf("only the controller manager may delete ControllerRevision for Hash ModelServing %s", ms.Name)
		}
		return fmt.Errorf("only the controller manager may delete eviction tracker ConfigMap for Hash ModelServing %s", ms.Name)
	}
	return nil
}

// isVerifiedOrphanUpdate allows the garbage collector to strip the controller OwnerReference
// from children of a ModelServing being deleted with --cascade=orphan, provided no other
// protected metadata fields are modified.
func (v *HashMetadataValidator) isVerifiedOrphanUpdate(ctx context.Context, req *admissionv1.AdmissionRequest, old, obj *managedObject) bool {
	if managedNonOwnerFieldsChanged(old, obj) {
		return false
	}
	oldRef := metav1.GetControllerOfNoCopy(old)
	if oldRef == nil || oldRef.Kind != workload.ModelServingKind.Kind || oldRef.APIVersion != workload.GroupVersion.String() {
		return false
	}
	// The garbage collector removes exactly the deleting owner. Any other
	// ownerReference edit in the same request is not part of orphaning.
	remaining := slices.DeleteFunc(slices.Clone(old.OwnerReferences), func(ref metav1.OwnerReference) bool { return ref.UID == oldRef.UID })
	if !apiequality.Semantic.DeepEqual(remaining, obj.OwnerReferences) {
		return false
	}
	if v.client == nil {
		return false
	}
	ms, err := v.client.WorkloadV1alpha1().ModelServings(req.Namespace).Get(ctx, oldRef.Name, metav1.GetOptions{})
	if err != nil {
		return false
	}
	return ms.UID == oldRef.UID &&
		ms.DeletionTimestamp != nil &&
		slices.Contains(ms.Finalizers, metav1.FinalizerOrphanDependents)
}

// managedFieldsChanged reports whether any controller-protected field differs between old and obj.
// The whole ownerReferences list is compared, including its flags: an added
// non-controller owner would keep a child alive after its ModelServing is deleted.
func managedFieldsChanged(old, obj *managedObject) bool {
	return !apiequality.Semantic.DeepEqual(old.OwnerReferences, obj.OwnerReferences) || managedNonOwnerFieldsChanged(old, obj)
}

// podGroupSpecChanged reports whether an UPDATE changes the scheduling
// requirements of a PodGroup. The controller derives them from the applied
// revision, so an external edit could weaken gang scheduling. An undecodable
// object counts as changed.
func podGroupSpecChanged(req *admissionv1.AdmissionRequest) bool {
	var old, current struct {
		Spec scheduling.PodGroupSpec `json:"spec"`
	}
	if json.Unmarshal(req.OldObject.Raw, &old) != nil || json.Unmarshal(req.Object.Raw, &current) != nil {
		return true
	}
	return !apiequality.Semantic.DeepEqual(old.Spec, current.Spec)
}

func managedNonOwnerFieldsChanged(old, obj *managedObject) bool {
	return managedKeysChanged(old.Labels, obj.Labels, hashManagedLabels) ||
		managedKeysChanged(old.Annotations, obj.Annotations, hashManagedAnnotations) ||
		!maps.Equal(old.Spec.Selector, obj.Spec.Selector) ||
		!slices.Equal(old.Spec.Containers, obj.Spec.Containers) ||
		!slices.Equal(old.Spec.InitContainers, obj.Spec.InitContainers) ||
		old.Revision != obj.Revision || old.Immutable != obj.Immutable || !reflect.DeepEqual(old.Data, obj.Data)
}

func managedKeysChanged(old, current map[string]string, keys []string) bool {
	for _, key := range keys {
		a, wasSet := old[key]
		b, isSet := current[key]
		if a != b || wasSet != isSet {
			return true
		}
	}
	return false
}
