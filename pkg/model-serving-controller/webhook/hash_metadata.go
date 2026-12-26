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
	"maps"
	"net/http"
	"reflect"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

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

// managedObject is a minimal projection of Kubernetes objects (Pod, Service, ControllerRevision,
// ConfigMap, or ModelServing) containing only the fields protected by HashMetadataValidator.
type managedObject struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		// ReplicaIdentity is populated when validating ModelServing status subresource updates.
		ReplicaIdentity workload.ReplicaIdentity `json:"replicaIdentity"`
		// Selector maps label key -> label value on Service specs to guard against selector tampering.
		Selector map[string]string `json:"selector"`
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
	review, obj, err := utils.ParseAdmissionRequest[managedObject](r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	err = v.validate(r.Context(), review.Request, obj)
	review.Response = &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: err == nil}
	if err != nil {
		review.Response.Result = &metav1.Status{Reason: metav1.StatusReasonForbidden, Message: err.Error()}
	}
	if err := utils.SendAdmissionResponse(w, review); err != nil {
		klog.Errorf("failed to send Hash metadata admission response: %v", err)
	}
}

// validate rejects unauthorized creates or updates that touch protected Hash labels, annotations,
// ownerReferences, selectors, ControllerRevision data, or Hash ModelServing status. Returns nil if allowed.
func (v *HashMetadataValidator) validate(ctx context.Context, req *admissionv1.AdmissionRequest, obj *managedObject) error {
	if req.UserInfo.Username == v.writer {
		return nil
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
	if req.Operation == admissionv1.Update && !managedFieldsChanged(old, obj) {
		return nil
	}

	// Check both sides to cover removal of labels or the controller owner.
	// An unowned Pod must not be able to forge a /scale representative.
	for _, candidate := range []*managedObject{old, obj} {
		for _, key := range []string{workload.RankLabelKey, workload.ScaleRepresentativeLabelKey} {
			if _, exists := candidate.Labels[key]; exists {
				return fmt.Errorf("only the controller manager may write protected Hash metadata")
			}
		}
		if _, exists := candidate.Annotations[workload.HashDeletionAnnotationKey]; exists {
			return fmt.Errorf("only the controller manager may write protected Hash metadata")
		}
	}

	// Revisions do not carry an instance ID. Also reject attempts to attach
	// an object without the required identity labels to a Hash owner.
	for _, candidate := range []*managedObject{old, obj} {
		ref := metav1.GetControllerOfNoCopy(candidate)
		if ref == nil || ref.Kind != workload.ModelServingKind.Kind || ref.APIVersion != workload.GroupVersion.String() {
			continue
		}
		ms, err := v.client.WorkloadV1alpha1().ModelServings(req.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("cannot verify ModelServing owner: %w", err)
		}
		if ms.UID == ref.UID && ms.Spec.ReplicaIdentity == workload.ReplicaIdentityHash {
			return fmt.Errorf("only the controller manager may write protected metadata for Hash ModelServing %s", ms.Name)
		}
	}
	return nil
}

// managedFieldsChanged reports whether any controller-protected field differs between old and obj.
func managedFieldsChanged(old, obj *managedObject) bool {
	a, b := metav1.GetControllerOfNoCopy(old), metav1.GetControllerOfNoCopy(obj)
	if (a == nil) != (b == nil) || a != nil && (a.Name != b.Name || a.UID != b.UID || a.Kind != b.Kind || a.APIVersion != b.APIVersion) {
		return true
	}
	return managedKeysChanged(old.Labels, obj.Labels, hashManagedLabels) ||
		managedKeysChanged(old.Annotations, obj.Annotations, hashManagedAnnotations) ||
		!maps.Equal(old.Spec.Selector, obj.Spec.Selector) ||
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
