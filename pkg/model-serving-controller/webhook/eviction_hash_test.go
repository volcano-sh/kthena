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
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// Both layouts have two protected units, each with one entry and one worker.
// The desired template has already dropped the worker.
func hashEvictionFixture(t *testing.T, level workload.ProtectionLevelType) (*workload.ModelServing, []*corev1.Pod, *appsv1.ControllerRevision) {
	t.Helper()
	strategy := &workload.EvictionStrategySpec{ProtectionLevel: level, MinAvailable: intstrPtr(intstr.FromInt32(1))}
	role := workload.Role{Name: "decode", Replicas: int32Ptr(1), WorkerReplicas: 1, WorkerTemplate: &workload.PodTemplateSpec{}}
	groups := int32(2)
	if level == workload.ProtectionLevelRole {
		groups = 1
		role.Replicas = int32Ptr(2)
		strategy.MinAvailable = nil
		strategy.RoleMinAvailable = map[string]intstr.IntOrString{role.Name: intstr.FromInt32(1)}
	}
	ms := &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ms", Namespace: "default", UID: "ms-uid"},
		Spec: workload.ModelServingSpec{
			ReplicaIdentity: workload.ReplicaIdentityHash, Replicas: &groups,
			Template:        workload.ServingGroup{Roles: []workload.Role{role}},
			RolloutStrategy: &workload.RolloutStrategy{EvictionStrategy: strategy},
		},
	}
	data, err := utils.BuildRevisionData(ms)
	require.NoError(t, err)
	cr, _, err := utils.RecordModelServingRevision(t.Context(), fake.NewSimpleClientset(), ms, data)
	require.NoError(t, err)
	rev := utils.ObjectRevision(cr)
	var pods []*corev1.Pod
	for i := range 2 {
		gid := strings.Repeat("a", 8)
		if i == 1 && groups == 2 {
			gid = "b" + gid[1:]
		}
		rid := []string{"c", "d"}[i] + strings.Repeat("a", 7)
		group, id := utils.HashGroupName(ms.Name, gid), utils.HashRoleID(rid)
		entry := utils.GenerateEntryPod(role, ms, group, id, rev, "")
		worker := utils.GenerateWorkerPod(role, ms, group, id, 1, rev, "")
		for rank, pod := range []*corev1.Pod{entry, worker} {
			pod.UID = types.UID("uid-" + pod.Name)
			pod.Labels[workload.RankLabelKey] = strconv.Itoa(rank)
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			pods = append(pods, pod)
		}
	}
	ms.Spec.Template.Roles[0].WorkerReplicas = 0
	ms.Spec.Template.Roles[0].WorkerTemplate = nil
	return ms, pods, cr
}

func TestHashEvictionUsesLiveBudget(t *testing.T) {
	ms, pods, cr := hashEvictionFixture(t, workload.ProtectionLevelServingGroup)
	h, _ := newTestEvictionHandlerWithLivePods(ms, pods, pods, cr)
	changed := ms.DeepCopy()
	minimum := intstr.FromInt32(2)
	changed.Spec.RolloutStrategy.EvictionStrategy.MinAvailable = &minimum
	changed.Generation++
	_, err := h.kthenaClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Update(t.Context(), changed, metav1.UpdateOptions{})
	require.NoError(t, err)
	response := handleEvictionRequest(h, pods[0].Name)
	require.False(t, response.Allowed)
	require.Contains(t, response.Result.Message, "minAvailable")
}

func TestHashEvictionRequiresAppliedRanks(t *testing.T) {
	for _, level := range []workload.ProtectionLevelType{workload.ProtectionLevelServingGroup, workload.ProtectionLevelRole} {
		t.Run(string(level), func(t *testing.T) {
			ms, pods, cr := hashEvictionFixture(t, level)
			group, role := hashPodUnits(ms, pods[0])
			unit := group
			if level == workload.ProtectionLevelRole {
				unit = role
			}
			entries := disruptionEntries{unit.key(): {triggerPodUID: string(pods[1].UID), expiresAt: time.Now().Add(time.Hour)}}
			cm := trackerConfigMap(ms, entries)
			cm.OwnerReferences = []metav1.OwnerReference{modelServingOwnerReference(ms)}
			missing := []*corev1.Pod{pods[0], pods[2], pods[3]}
			h, client := newTestEvictionHandlerWithLivePods(ms, pods, missing, cr, cm)
			ready, err := h.hashAvailability(t.Context(), ms, missing, entries)
			require.NoError(t, err)
			require.False(t, ready[unit])
			require.Contains(t, entries, unit.key(), "a missing worker does not complete recovery")
			resp := handleEvictionRequest(h, pods[2].Name)
			require.False(t, resp.Allowed)
			require.EqualValues(t, http.StatusTooManyRequests, resp.Result.Code)
			require.Contains(t, resp.Result.Message, "minAvailable")
			replacement := pods[1].DeepCopy()
			replacement.UID = "replacement"
			_, err = client.CoreV1().Pods(ms.Namespace).Create(t.Context(), replacement, metav1.CreateOptions{})
			require.NoError(t, err)
			resp = handleEvictionRequest(h, pods[2].Name)
			require.True(t, resp.Allowed, "%+v", resp.Result)

			reserved, err := HashReservations(t.Context(), client, ms)
			require.NoError(t, err)
			require.False(t, reserved(pods[0]))
			require.False(t, reserved(replacement))
			require.True(t, reserved(pods[2]))
			require.True(t, reserved(pods[3]), "the reservation covers the sibling")
			require.False(t, handleEvictionRequest(h, pods[0].Name).Allowed)
		})
	}
}

func TestHashEvictionAllowsPodInUnreadyUnitAtMinimum(t *testing.T) {
	for _, level := range []workload.ProtectionLevelType{workload.ProtectionLevelServingGroup, workload.ProtectionLevelRole} {
		t.Run(string(level), func(t *testing.T) {
			ms, pods, cr := hashEvictionFixture(t, level)
			// Mark worker of unit 0 NotReady so unit 0 is unready while its entry pod (pods[0]) is Ready.
			// Unit 1 remains Ready, so available == minimum == 1.
			pods[1].Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
			h, _ := newTestEvictionHandlerWithLivePods(ms, pods, pods, cr)

			// Evicting a Ready pod in an already-unready unit does not reduce available units.
			resp := handleEvictionRequest(h, pods[0].Name)
			require.True(t, resp.Allowed, "%+v", resp.Result)
			// Evicting a pod in the only Ready unit is still denied.
			resp = handleEvictionRequest(h, pods[2].Name)
			require.False(t, resp.Allowed)
			require.Contains(t, resp.Result.Message, "minAvailable")
		})
	}
}

// An eviction admitted for an unready unit must still be reserved. The unit can
// become Ready before the deletion is visible, and a second eviction would then
// count it as healthy and take the last available unit.
func TestHashEvictionReservesUnreadyUnit(t *testing.T) {
	for _, level := range []workload.ProtectionLevelType{workload.ProtectionLevelServingGroup, workload.ProtectionLevelRole} {
		for _, tc := range []struct {
			name string
			// evicted is the index of the Pod evicted from the unready unit; pods[1] is its unready worker.
			evicted int
		}{
			{name: "ready Pod of an unready unit", evicted: 0},
			{name: "unready Pod", evicted: 1},
		} {
			t.Run(string(level)+"/"+tc.name, func(t *testing.T) {
				ms, pods, cr := hashEvictionFixture(t, level)
				pods[1].Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
				h, client := newTestEvictionHandlerWithLivePods(ms, pods, pods, cr)

				resp := handleEvictionRequest(h, pods[tc.evicted].Name)
				require.True(t, resp.Allowed, "%+v", resp.Result)
				reserved, err := HashReservations(t.Context(), client, ms)
				require.NoError(t, err)
				assert.True(t, reserved(pods[0]), "the unready unit is reserved")
				assert.False(t, reserved(pods[2]))

				// The worker recovers while the evicted Pod is still listed without a deletion timestamp.
				recovered := pods[1].DeepCopy()
				recovered.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				_, err = client.CoreV1().Pods(ms.Namespace).UpdateStatus(t.Context(), recovered, metav1.UpdateOptions{})
				require.NoError(t, err)

				resp = handleEvictionRequest(h, pods[2].Name)
				require.False(t, resp.Allowed, "the reserved unit must not count as available")
				assert.Contains(t, resp.Result.Message, "minAvailable")
			})
		}
	}
}

// The first group-scoped deletion marker commits the whole group. A surplus
// Ready copy of a Role must not keep that group counted as available.
func TestHashEvictionExcludesRetiringGroup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		marker  func(*workload.ModelServing, *corev1.Pod) string
		allowed bool
	}{
		{name: "group marker", marker: func(ms *workload.ModelServing, p *corev1.Pod) string {
			return utils.HashDeletionMarker(ms, p, utils.HashGroupMarkerScope)
		}},
		{name: "role marker leaves the surplus copy serving", allowed: true, marker: func(ms *workload.ModelServing, p *corev1.Pod) string {
			return utils.HashDeletionMarker(ms, p, "role")
		}},
		{name: "marker of another Pod is not verified", allowed: true, marker: func(ms *workload.ModelServing, _ *corev1.Pod) string {
			return string(ms.UID) + "/other/" + utils.HashGroupMarkerScope
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms, pods, cr := hashEvictionFixture(t, workload.ProtectionLevelServingGroup)
			// Give the first group a second, fully Ready copy of its only Role.
			group := pods[0].Labels[workload.GroupNameLabelKey]
			surplus := utils.HashRoleID("e" + strings.Repeat("a", 7))
			for rank, source := range pods[:2] {
				p := source.DeepCopy()
				p.Labels[workload.RoleIDKey] = surplus
				p.Name = utils.HashPodName(group, surplus, rank)
				p.UID = types.UID("uid-" + p.Name)
				pods = append(pods, p)
			}
			pods[0].Annotations = map[string]string{workload.HashDeletionAnnotationKey: tc.marker(ms, pods[0])}
			h, _ := newTestEvictionHandlerWithLivePods(ms, pods, pods, cr)

			resp := handleEvictionRequest(h, pods[2].Name)
			require.Equal(t, tc.allowed, resp.Allowed, "%+v", resp.Result)
			if !tc.allowed {
				assert.Contains(t, resp.Result.Message, "minAvailable")
			}
		})
	}
}

func TestHashEvictionRejectsUnverifiedCapacity(t *testing.T) {
	ms, pods, cr := hashEvictionFixture(t, workload.ProtectionLevelServingGroup)
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
	}{
		{"duplicate rank", func(p *corev1.Pod) { p.Labels[workload.RankLabelKey] = "0" }},
		{"different instance", func(p *corev1.Pod) { p.Labels[workload.RoleIDKey] = strings.Repeat("a", 8) }},
		{"marked for deletion", func(p *corev1.Pod) { p.Annotations = map[string]string{workload.HashDeletionAnnotationKey: "pending"} }},
		{"terminating", func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := pods[1].DeepCopy()
			tc.change(worker)
			h, _ := newTestEvictionHandlerWithLivePods(ms, pods, []*corev1.Pod{pods[0], worker, pods[2], pods[3]}, cr)
			resp := handleEvictionRequest(h, pods[2].Name)
			require.False(t, resp.Allowed)
			require.Contains(t, resp.Result.Message, "minAvailable")
		})
	}
}

func TestHashReservationsIsolation(t *testing.T) {
	ms, pods, cr := hashEvictionFixture(t, workload.ProtectionLevelServingGroup)
	noTracker := fake.NewSimpleClientset()
	reserved, err := HashReservations(t.Context(), noTracker, ms)
	require.NoError(t, err)
	require.False(t, reserved(pods[0]))
	require.Len(t, noTracker.Actions(), 1)
	require.Equal(t, "get", noTracker.Actions()[0].GetVerb())

	group, _ := hashPodUnits(ms, pods[0])
	cm := trackerConfigMap(ms, disruptionEntries{group.key(): {expiresAt: time.Now().Add(-time.Hour)}})
	cm.OwnerReferences = []metav1.OwnerReference{modelServingOwnerReference(ms)}
	reserved, err = HashReservations(t.Context(), fake.NewSimpleClientset(cm), ms)
	require.NoError(t, err)
	require.False(t, reserved(pods[0]), "expired tracker entry")

	cm.OwnerReferences[0].UID = "previous"
	h, client := newTestEvictionHandlerWithLivePods(ms, pods, pods, cr, cm)
	_, err = HashReservations(t.Context(), client, ms)
	require.ErrorContains(t, err, "conflicting owner")
	resp := handleEvictionRequest(h, pods[0].Name)
	require.False(t, resp.Allowed)
	require.Contains(t, resp.Result.Message, "conflicting owner")
	got, err := client.CoreV1().ConfigMaps(ms.Namespace).Get(t.Context(), cm.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, cm.OwnerReferences, got.OwnerReferences)
	require.Equal(t, cm.Data, got.Data)
}

func TestHashEvictionChecksOwnerUnderLock(t *testing.T) {
	for _, field := range []string{"budget", "UID", "identity", "deleting"} {
		t.Run(field, func(t *testing.T) {
			ms, pods, cr := hashEvictionFixture(t, workload.ProtectionLevelServingGroup)
			h, kube := newTestEvictionHandlerWithLivePods(ms, pods, pods, cr)
			// The handler read ms before another admission took its lock.
			changed := ms.DeepCopy()
			switch field {
			case "budget":
				changed.Spec.RolloutStrategy.EvictionStrategy.MinAvailable = intstrPtr(intstr.FromInt32(2))
				changed.Generation++
			case "UID":
				changed.UID = "new"
			case "identity":
				changed.Spec.ReplicaIdentity = workload.ReplicaIdentityIndex
			case "deleting":
				now := metav1.Now()
				changed.DeletionTimestamp = &now
			}
			_, err := h.kthenaClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Update(t.Context(), changed, metav1.UpdateOptions{})
			require.NoError(t, err)
			kube.ClearActions()
			allowed, reason := h.checkEvictionWithTracker(t.Context(), ms, pods[0], false)
			require.False(t, allowed)
			require.Contains(t, reason, "changed during eviction")
			for _, a := range kube.Actions() {
				require.False(t, a.Matches("update", "configmaps") || a.Matches("create", "configmaps"))
			}
		})
	}
}
