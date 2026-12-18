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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func TestHashInstanceNames(t *testing.T) {
	gid, rid := NewInstanceID(), NewInstanceID()
	for _, id := range []string{gid, rid} {
		require.Len(t, id, 26)
		require.True(t, ValidInstanceID(id))
	}
	require.NotEqual(t, gid, rid)
	for _, id := range []string{"", gid[:12], gid + "a", "A" + gid[1:], gid[:25] + "b", "0" + rid[1:]} {
		require.False(t, ValidInstanceID(id), id)
	}
	require.Equal(t, "model-g"+gid[:12], HashGroupName("model", gid))
	require.Equal(t, "decode-r"+rid[:12], HashRoleID("decode", rid))
	require.Equal(t, "g-"+gid, HashGroupName(strings.Repeat("m", 55), gid))
	require.Equal(t, "r-"+rid, HashRoleID(strings.Repeat("r", 55), rid))
	for _, length := range []int{1, 24, 25, 49, 50, 55} {
		group := HashGroupName(strings.Repeat("m", length), gid)
		role := HashRoleID("decode", rid)
		entry := HashPodName(group, role, 0)
		worker := HashPodName(group, role, 1)
		for _, name := range []string{group, role, entry, worker, HashPodName(group, role, 2147483647)} {
			require.Empty(t, validation.IsDNS1035Label(name), name)
		}
		require.NotEqual(t, entry, worker)
		require.Equal(t, entry, HashPodName(group, role, 0))
	}
}

func TestHashMemberLayout(t *testing.T) {
	ms := &workload.ModelServing{}
	ms.Name, ms.Namespace, ms.UID = strings.Repeat("m", 40), "ns", "uid"
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	template := workload.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}}}
	role := workload.Role{Name: "decode", EntryTemplate: template, WorkerReplicas: 2, WorkerTemplate: &template}
	gid := NewInstanceID()
	group, id := HashGroupName(ms.Name, gid), HashRoleID(role.Name, NewInstanceID())
	entry := GenerateEntryPod(role, ms, group, id, "rev", "hash")
	worker := GenerateWorkerPod(role, ms, group, id, 2, "rev", "hash")
	require.Equal(t, HashPodName(group, id, 0), entry.Name)
	require.Equal(t, HashPodName(group, id, 2), worker.Name)
	require.NotEqual(t, GeneratePodName(group, id, 0), entry.Name)
	require.Equal(t, Entry, entry.Labels[workload.EntryLabelKey])
	require.NotContains(t, worker.Labels, workload.EntryLabelKey)
	require.Contains(t, worker.Spec.Containers[0].Env, corev1.EnvVar{Name: workload.WorkerIndexEnv, Value: "2"})
	require.Contains(t, worker.Spec.Containers[0].Env, corev1.EnvVar{Name: workload.GroupSizeEnv, Value: "3"})
	require.False(t, HasHashGroupIdentity(entry, ms, gid))
	entry.Labels[workload.GroupInstanceIDLabelKey] = gid
	require.True(t, HasHashGroupIdentity(entry, ms, gid))
	ms.UID = "replacement"
	require.False(t, HasHashGroupIdentity(entry, ms, gid))
}
