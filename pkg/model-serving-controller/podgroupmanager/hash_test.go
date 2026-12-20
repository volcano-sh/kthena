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

package podgroupmanager

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	volcanofake "volcano.sh/apis/pkg/client/clientset/versioned/fake"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func newHashManager() (*Manager, *workload.ModelServing, *volcanofake.Clientset) {
	v := volcanofake.NewSimpleClientset()
	m := &Manager{kubeClient: fake.NewSimpleClientset(), volcanoClient: v}
	m.hasPodGroupCRD.Store(true)
	m.hasSubGroupPolicy.Store(true)
	ms := &workload.ModelServing{}
	ms.Name, ms.Namespace, ms.UID = "serve", "ns", "ms-uid"
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	ms.Spec.SchedulerName = "volcano"
	ms.Spec.Template.Roles = []workload.Role{{Name: "decode", Replicas: ptr.To[int32](2), WorkerReplicas: 1, WorkerTemplate: &workload.PodTemplateSpec{}}}
	return m, ms, v
}

func TestIndexCleanupSkipsNewHashOwner(t *testing.T) {
	m, ms, v := newHashManager()
	group := utils.NewInstanceID()
	require.NoError(t, m.EnsureHashPodGroup(t.Context(), ms, group))
	groups := v.SchedulingV1beta1().PodGroups(ms.Namespace)
	name := utils.HashGroupName(ms.Name, group)
	pg, err := groups.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	pg.UID = "other-group"
	_, err = groups.Update(t.Context(), pg, metav1.UpdateOptions{})
	require.NoError(t, err)
	legacy := ms.DeepCopy()
	legacy.UID = "old"
	legacy.Spec.ReplicaIdentity = workload.ReplicaIdentityIndex
	require.NoError(t, m.CleanupPodGroups(t.Context(), legacy))
	_, err = groups.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
}

func TestHashPodGroupIdentityAndTask(t *testing.T) {
	m, ms, v := newHashManager()
	ctx := t.Context()
	groups := v.SchedulingV1beta1().PodGroups(ms.Namespace)
	gid := utils.NewInstanceID()
	name := utils.HashGroupName(ms.Name, gid)
	require.NoError(t, m.EnsureHashPodGroup(ctx, ms, gid))
	pg, err := groups.Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, matchesHashPodGroup(pg, ms, gid))
	require.Equal(t, int32(4), pg.Spec.MinMember)
	require.Len(t, pg.Spec.SubGroupPolicy, 1)
	require.Equal(t, []string{workload.RoleIDKey}, pg.Spec.SubGroupPolicy[0].MatchLabelKeys)
	pg.UID = "original"
	pg.Spec.Queue = "server-default"
	_, err = groups.Update(ctx, pg, metav1.UpdateOptions{})
	require.NoError(t, err)
	ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](1)
	require.NoError(t, m.EnsureHashPodGroup(ctx, ms, gid))
	pg, err = groups.Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, types.UID("original"), pg.UID)
	require.Equal(t, int32(2), pg.Spec.MinMember)
	require.Equal(t, "server-default", pg.Spec.Queue)
	id := utils.HashRoleID("decode", utils.NewInstanceID())
	pod := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, name, id, "rev", "hash")
	m.AnnotatePodWithPodGroup(pod, ms, name, "decode-0")
	require.Equal(t, name, pod.Annotations[scheduling.KubeGroupNameAnnotationKey])
	require.Equal(t, id, pod.Annotations[batch.TaskSpecKey])
}

func TestHashPodGroupRejectsCreateRace(t *testing.T) {
	m, ms, v := newHashManager()
	ctx := t.Context()
	gid := utils.NewInstanceID()
	name := utils.HashGroupName(ms.Name, gid)
	foreign := m.newPodGroup(ms, name)
	foreign.OwnerReferences[0].UID = "foreign"
	foreign.Labels[workload.GroupInstanceIDLabelKey] = gid
	require.NoError(t, v.Tracker().Add(foreign))
	// Miss the concurrent PG once. After AlreadyExists a live read must
	// reject that PG rather than allow any Pod to join the wrong gang.
	miss := true
	v.PrependReactor("get", "podgroups", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if !miss {
			return false, nil, nil
		}
		miss = false
		return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), name)
	})
	require.ErrorContains(t, m.EnsureHashPodGroup(ctx, ms, gid), "conflicting identity")
	pending, err := m.CleanupHashPodGroups(ctx, ms, nil)
	require.NoError(t, err)
	require.False(t, pending)
	for _, a := range v.Actions() {
		require.NotEqual(t, "update", a.GetVerb())
		require.NotEqual(t, "delete", a.GetVerb())
	}
}

func TestHashPodGroupRepairChecksMemberTask(t *testing.T) {
	m, ms, v := newHashManager()
	ctx := t.Context()
	gid, rid := utils.NewInstanceID(), utils.NewInstanceID()
	name := utils.HashGroupName(ms.Name, gid)
	id := utils.HashRoleID("decode", rid)
	pod := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, name, id, "rev", "hash")
	pod.Labels[workload.GroupInstanceIDLabelKey] = gid
	pod.Labels[workload.RoleInstanceIDLabelKey] = rid
	m.AnnotatePodWithPodGroup(pod, ms, name, id)
	pod.Annotations[batch.TaskSpecKey] = "decode-0"
	pods := m.kubeClient.CoreV1().Pods(ms.Namespace)
	_, err := pods.Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, m.EnsureHashPodGroup(ctx, ms, gid), "conflicting reference")
	pod.Annotations[batch.TaskSpecKey] = id
	_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, m.EnsureHashPodGroup(ctx, ms, gid))
	pg, err := v.SchedulingV1beta1().PodGroups(ms.Namespace).Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, matchesHashPodGroup(pg, ms, gid))
}

func TestHashPodGroupCleanupSkipsBlockedCandidates(t *testing.T) {
	m, ms, v := newHashManager()
	ctx := t.Context()
	var last string
	// The first 16 PGs have pending finalizers. They must not consume the
	// deletion budget before the 17th, unreferenced PG can be considered.
	for i := 0; i < 17; i++ {
		gid := string(rune('a'+i)) + strings.Repeat("a", 25)
		last = utils.HashGroupName(ms.Name, gid)
		pg := m.newPodGroup(ms, last)
		pg.Labels[workload.GroupInstanceIDLabelKey] = gid
		pg.UID = types.UID(fmt.Sprintf("pg-%d", i))
		if i < 16 {
			pg.Finalizers = []string{"example.org/retain"}
			pg.DeletionTimestamp = ptr.To(metav1.Now())
		}
		require.NoError(t, v.Tracker().Add(pg))
	}
	pending, err := m.CleanupHashPodGroups(ctx, ms, nil)
	require.NoError(t, err)
	require.True(t, pending)
	_, err = v.SchedulingV1beta1().PodGroups(ms.Namespace).Get(ctx, last, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestHashPodGroupCleanupFences(t *testing.T) {
	m, ms, v := newHashManager()
	ctx := t.Context()
	gid := utils.NewInstanceID()
	name := utils.HashGroupName(ms.Name, gid)
	pg := m.newPodGroup(ms, name)
	pg.Labels[workload.GroupInstanceIDLabelKey] = gid
	pg.UID, pg.ResourceVersion = "pg-uid", "11"
	require.NoError(t, v.Tracker().Add(pg))
	pending, err := m.CleanupHashPodGroups(ctx, ms, map[string]bool{gid: true})
	require.NoError(t, err)
	require.False(t, pending)

	pods := m.kubeClient.CoreV1().Pods(ms.Namespace)
	services := m.kubeClient.CoreV1().Services(ms.Namespace)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: ms.Namespace, Annotations: map[string]string{scheduling.KubeGroupNameAnnotationKey: name}}}
	_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	pending, err = m.CleanupHashPodGroups(ctx, ms, nil)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}))
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "discovery", Namespace: ms.Namespace}, Spec: corev1.ServiceSpec{Selector: map[string]string{workload.GroupInstanceIDLabelKey: gid}}}
	_, err = services.Create(ctx, service, metav1.CreateOptions{})
	require.NoError(t, err)
	pending, err = m.CleanupHashPodGroups(ctx, ms, nil)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, services.Delete(ctx, service.Name, metav1.DeleteOptions{}))
	_, err = v.SchedulingV1beta1().PodGroups(ms.Namespace).Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	v.ClearActions()
	pending, err = m.CleanupHashPodGroups(ctx, ms, nil)
	require.NoError(t, err)
	require.True(t, pending)
	actions := v.Actions()
	action := actions[len(actions)-1].(k8stesting.DeleteAction)
	require.Equal(t, name, action.GetName())
	check := action.GetDeleteOptions().Preconditions
	require.NotNil(t, check)
	require.Equal(t, pg.UID, *check.UID)
	require.Equal(t, pg.ResourceVersion, *check.ResourceVersion)
	pending, err = m.CleanupHashPodGroups(ctx, ms, nil)
	require.NoError(t, err)
	require.False(t, pending)
}

func TestHashPodGroupOptional(t *testing.T) {
	for _, scheduler := range []string{"default-scheduler", "volcano"} {
		m, ms, v := newHashManager()
		ms.Spec.SchedulerName = scheduler
		m.hasPodGroupCRD.Store(scheduler != "volcano")
		require.NoError(t, m.EnsureHashPodGroup(t.Context(), ms, utils.NewInstanceID()))
		pending, err := m.CleanupHashPodGroups(t.Context(), ms, nil)
		require.NoError(t, err)
		require.False(t, pending)
		require.Empty(t, v.Actions())
	}
}

func TestHashPodGroupBatchChecksReferencesOnce(t *testing.T) {
	m, ms, v := newHashManager()
	ctx := WithHashMemberSnapshot(t.Context())
	foreign := utils.NewInstanceID()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ms.Namespace, Annotations: map[string]string{scheduling.KubeGroupNameAnnotationKey: utils.HashGroupName(ms.Name, foreign)}}}
	kube := m.kubeClient.(*fake.Clientset)
	require.NoError(t, kube.Tracker().Add(p))
	for range 16 {
		require.NoError(t, m.EnsureHashPodGroup(ctx, ms, utils.NewInstanceID()))
	}
	require.ErrorContains(t, m.EnsureHashPodGroup(ctx, ms, foreign), "conflicting reference")
	require.Len(t, kube.Actions(), 1)
	require.True(t, kube.Actions()[0].Matches("list", "pods"))
	groups, err := m.ListHashPodGroups(ctx, ms)
	require.NoError(t, err)
	require.Len(t, groups, 16)
	require.NotEmpty(t, v.Actions())
	require.NoError(t, m.EnsureHashPodGroup(WithHashMemberSnapshot(t.Context()), ms, utils.NewInstanceID()))
	require.Len(t, kube.Actions(), 2)
}
