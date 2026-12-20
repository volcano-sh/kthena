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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

var instanceEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewInstanceID allocates a random identity independently of the template revision.
func NewInstanceID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return instanceEncoding.EncodeToString(id[:])
}

// ValidInstanceID requires a canonical encoding, including the unused low bits
// of the last character. A short name alone does not identify an instance.
func ValidInstanceID(id string) bool {
	if len(id) != instanceEncoding.EncodedLen(16) {
		return false
	}
	raw, err := instanceEncoding.DecodeString(id)
	return err == nil && instanceEncoding.EncodeToString(raw) == id
}

// HasHashGroupIdentity checks both the controller generation and the complete
// group identity. Never adopt an object based on its name or selector.
func HasHashGroupIdentity(obj metav1.Object, ms *workload.ModelServing, gid string) bool {
	if ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash || ms.UID == "" ||
		!controlledByModelServing(obj, ms) || !ValidInstanceID(gid) {
		return false
	}
	l := obj.GetLabels()
	return l[workload.ModelServingNameLabelKey] == ms.Name &&
		l[workload.GroupInstanceIDLabelKey] == gid &&
		l[workload.GroupNameLabelKey] == HashGroupName(ms.Name, gid)
}

func hashInstanceName(parent, prefix, id string) string {
	// Short names are only for discovery. Always compare the full ID label.
	name := parent + "-" + prefix + id[:min(12, len(id))]
	if len(validation.IsDNS1035Label(name)) > 0 {
		return prefix + "-" + id
	}
	return name
}

// HashGroupName also names the group's PodGroup, when enabled.
func HashGroupName(msName, gid string) string {
	return hashInstanceName(msName, "g", gid)
}

// HashRoleID is shared by all members of the same Volcano task.
func HashRoleID(roleName, rid string) string {
	return hashInstanceName(roleName, "r", rid)
}

// HashPodName is also used for the entry Service and per-Pod hostname.
func HashPodName(groupName, roleID string, rank int) string {
	name := GeneratePodName(groupName, roleID, rank)
	if len(name) <= validation.DNS1035LabelMaxLength {
		return name
	}
	digest := sha256.Sum256([]byte(name))
	return "m-" + instanceEncoding.EncodeToString(digest[:16]) + "-" + strconv.Itoa(rank)
}

// MemberName derives a name without inferring the identity mode from child names.
func MemberName(ms *workload.ModelServing, groupName, roleID string, rank int) string {
	if ms.Spec.ReplicaIdentity == workload.ReplicaIdentityHash {
		return HashPodName(groupName, roleID, rank)
	}
	return GeneratePodName(groupName, roleID, rank)
}

// HashTrackerName is shared by the eviction writer and the read-only cache.
func HashTrackerName(modelServingName string) string {
	return "kthena-eviction-tracker-" + modelServingName
}
