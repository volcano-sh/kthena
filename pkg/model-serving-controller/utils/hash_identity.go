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
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

const hashInstanceIDLength = 8

var instanceEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewInstanceID allocates a random DNS-safe Hash identity independently of the template revision.
// The first character is always a lowercase letter so the ID is a valid DNS-1035 label on its own.
func NewInstanceID() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	encoded := instanceEncoding.EncodeToString(buf[:])
	first := 'a' + (buf[0] % 26)
	return string(first) + encoded[1:hashInstanceIDLength]
}

// ValidInstanceID checks that id is a valid single-ID Hash replica identifier.
func ValidInstanceID(id string) bool {
	if len(id) != hashInstanceIDLength || id[0] < 'a' || id[0] > 'z' {
		return false
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= '2' && c <= '7')) {
			return false
		}
	}
	return true
}

// HasHashGroupIdentity checks both the controller ownership and the group-name label.
// Never adopt an object based on its name or selector alone.
func HasHashGroupIdentity(obj metav1.Object, ms *workload.ModelServing, gid string) bool {
	if ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash || ms.UID == "" ||
		!controlledByModelServing(obj, ms) || !ValidInstanceID(gid) {
		return false
	}
	l := obj.GetLabels()
	return l[workload.ModelServingNameLabelKey] == ms.Name &&
		l[workload.GroupNameLabelKey] == HashGroupName(ms.Name, gid)
}

// HashGroupName formats msName-servinggroupHash and also names the group's PodGroup, when enabled.
func HashGroupName(msName, gid string) string {
	name := msName + "-" + gid
	if len(validation.IsDNS1035Label(name)) > 0 {
		return "g-" + gid
	}
	return name
}

// HashGroupID extracts and validates servinggroupHash from a group-name label value.
func HashGroupID(msName, groupName string) (string, bool) {
	if gid, ok := strings.CutPrefix(groupName, msName+"-"); ok && ValidInstanceID(gid) && HashGroupName(msName, gid) == groupName {
		return gid, true
	}
	if gid, ok := strings.CutPrefix(groupName, "g-"); ok && ValidInstanceID(gid) && HashGroupName(msName, gid) == groupName {
		return gid, true
	}
	return "", false
}

// HashRoleID returns roleHash directly; it is stored in role-id and shared by all members of the same Volcano task.
func HashRoleID(rid string) string {
	return rid
}

// HashPodName formats msName-servinggroupHash-roleHash-roleindex, and is also used for the entry Service and per-Pod hostname.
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

// HashGroupMarkerScope is the scope of a deletion marker that retires a whole ServingGroup.
const HashGroupMarkerScope = "group"

// HashDeletionMarker returns the deletion marker value that binds a pending
// deletion of the given scope to one Pod of ms. The controller writes it and
// the eviction webhook recognizes it, so both must derive it here.
func HashDeletionMarker(ms *workload.ModelServing, pod metav1.Object, scope string) string {
	return string(ms.UID) + "/" + string(pod.GetUID()) + "/" + scope
}
