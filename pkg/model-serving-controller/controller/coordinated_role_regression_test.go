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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestProtectedTargetDoesNotRetainPhantomOldDependency(t *testing.T) {
	role := api.Role{Name: "a", Replicas: ptr.To[int32](2)}
	ms := &api.ModelServing{Spec: api.ModelServingSpec{Template: api.ServingGroup{Roles: []api.Role{role}}}}
	hash := utils.CalRoleTemplateHash(role)
	instances := []datastore.Role{{Name: "a-0", RoleTemplateHash: hash, Status: datastore.RoleRunning}, {Name: "a-1", RoleTemplateHash: hash, Status: datastore.RoleRunning}}
	ms.Name, ms.Namespace, ms.UID = "model", "default", "model-owner"
	c := &ModelServingController{kubeClientSet: kubefake.NewSimpleClientset()}
	recordTestRevision(t, c.kubeClientSet, ms, "target")
	for i := range instances {
		instances[i].Revision = "target"
	}
	state := c.resolveRoleRolloutState(c.withRevisionHistory(context.Background(), ms), ms, datastore.ServingGroup{Name: "model-0"}, role, 2, instances, 1, true, nil, nil)
	require.False(t, state.hasOldVersion)
	require.Equal(t, 2, state.versionReady)
}

func TestMissingFormalCapacityDoesNotBypassDependencyStartup(t *testing.T) {
	role := api.Role{Name: "a", Replicas: ptr.To[int32](2)}
	ms := &api.ModelServing{Spec: api.ModelServingSpec{Template: api.ServingGroup{Roles: []api.Role{role}}}}
	state := (&ModelServingController{}).resolveRoleRolloutState(context.Background(), ms, datastore.ServingGroup{Name: "model-0"}, role, 2, nil, 0, true, nil, nil)
	require.Equal(t, targetNotStarted, state.targetState)
	coordination := coordinationForTest("100%")
	coordination.Dependencies = []api.RoleRolloutDependency{{Role: "a", DependsOn: []string{"b"}}}
	decision, err := calculateRoleRolloutLimits([]coordinatedRoleState{state, newCoordinatedRoleStateForTest("b", 2, 0, 0)}, coordination)
	require.NoError(t, err)
	require.False(t, decision.roles["a"].allowTargetStart)
}

func TestCoordinatedSurgeCleanupWaitsForFormalReady(t *testing.T) {
	ms := createStandardModelServing("cleanup", 1, 1)
	ms.UID = "cleanup-owner"
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
	role := ms.Spec.Template.Roles[0]
	role.WorkerReplicas = 0
	role.MaxUnavailable = ptr.To(intstr.FromInt(0))
	role.MaxSurge = ptr.To(intstr.FromInt(1))
	ms.Spec.Template.Roles[0] = role
	c := newRevisionTestController(t, ms)
	key := utils.GetNamespaceName(ms)
	c.store.AddServingGroup(key, 0, utils.ModelServingRevision(ms))
	for i := 0; i < 2; i++ {
		id := utils.GenerateRoleID(role.Name, i)
		pod := utils.GenerateEntryPod(*role.DeepCopy(), ms, "cleanup-0", id, utils.ModelServingRevision(ms), utils.CalRoleTemplateHash(role))
		pod.UID = ms.UID
		if i == 1 {
			setSurgeScope(pod, surgeRole)
		}
		_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
		c.store.AddRole(key, "cleanup-0", role.Name, id, utils.ModelServingRevision(ms), utils.CalRoleTemplateHash(role))
		if i == 1 {
			require.NoError(t, c.store.UpdateRoleStatus(key, "cleanup-0", role.Name, id, datastore.RoleRunning))
		}
	}
	instances, err := c.store.GetRoleList(key, "cleanup-0", role.Name)
	require.NoError(t, err)
	handled, err := c.retireCoordinatedSurge(context.Background(), ms, "cleanup-0", role, instances, 1)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, datastore.RoleCreating, c.store.GetRoleStatus(key, "cleanup-0", role.Name, utils.GenerateRoleID(role.Name, 0)))
	require.Equal(t, datastore.RoleRunning, c.store.GetRoleStatus(key, "cleanup-0", role.Name, utils.GenerateRoleID(role.Name, 1)))
	require.NoError(t, c.store.UpdateRoleStatus(key, "cleanup-0", role.Name, utils.GenerateRoleID(role.Name, 0), datastore.RoleRunning))
	instances, err = c.store.GetRoleList(key, "cleanup-0", role.Name)
	require.NoError(t, err)
	client := c.kubeClientSet.(*kubefake.Clientset)
	denied := true
	client.PrependReactor("delete", "pods", func(action kt.Action) (bool, runtime.Object, error) {
		deletion := action.(kt.DeleteAction)
		require.Equal(t, "cleanup-0-prefill-1-0", deletion.GetName(), "a marked surge cannot authorize deleting formal capacity")
		require.Equal(t, ms.UID, *deletion.GetDeleteOptions().Preconditions.UID)
		if denied {
			return true, nil, fmt.Errorf("injected surge DELETE failure")
		}
		return false, nil, nil
	})
	handled, err = c.retireCoordinatedSurge(context.Background(), ms, "cleanup-0", role, instances, 1)
	require.ErrorContains(t, err, "injected surge DELETE failure")
	require.True(t, handled)
	require.Equal(t, datastore.RoleRunning, c.store.GetRoleStatus(key, "cleanup-0", role.Name, utils.GenerateRoleID(role.Name, 0)))
	require.Equal(t, datastore.RoleDeleting, c.store.GetRoleStatus(key, "cleanup-0", role.Name, utils.GenerateRoleID(role.Name, 1)))
	denied = false
	require.NoError(t, c.finishPendingDeletions(context.Background(), ms))
	_, err = client.CoreV1().Pods(ms.Namespace).Get(context.Background(), "cleanup-0-prefill-0-0", metav1.GetOptions{})
	require.NoError(t, err, "retry preserves formal capacity")
}

func TestCoordinatedSurgeAdoptionRemovesOriginWithoutReplacingUID(t *testing.T) {
	ms := createStandardModelServing("adoption", 1, 2)
	ms.UID = "adoption-owner"
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
	c := newRevisionTestController(t, ms)
	role := ms.Spec.Template.Roles[0]
	pod := utils.GenerateEntryPod(*role.DeepCopy(), ms, "adoption-0", utils.GenerateRoleID(role.Name, 1), utils.ModelServingRevision(ms), utils.CalRoleTemplateHash(role))
	pod.UID = "surviving-uid"
	setSurgeScope(pod, surgeRole)
	_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
	require.NoError(t, c.adoptCoordinatedSurge(context.Background(), ms, "adoption-0", role))
	actual, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, pod.UID, actual.UID)
	require.NotContains(t, actual.Annotations, surgeAnnotation)
	require.Contains(t, pod.Annotations, surgeAnnotation, "informer-owned Pod must not be mutated")
}

func TestCoordinatedReplicaBaselineRejectsForeignRevisionOwner(t *testing.T) {
	ms := createStandardModelServing("foreign", 1, 2)
	ms.UID = "current-owner"
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("20%")}
	c := newRevisionTestController(t, ms)
	revision := utils.ModelServingRevision(ms)
	cr, err := utils.GetControllerRevision(context.Background(), c.kubeClientSet, ms, revision)
	require.NoError(t, err)
	cr.OwnerReferences[0].UID = "retired-owner"
	_, err = c.kubeClientSet.AppsV1().ControllerRevisions(ms.Namespace).Update(context.Background(), cr, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Error(t, c.persistCoordinatedRoleRevision(context.Background(), ms, revision))
	cr, err = utils.GetControllerRevision(context.Background(), c.kubeClientSet, ms, revision)
	require.NoError(t, err)
	require.NotContains(t, cr.Annotations, coordinatedRoleReplicaBaselineAnnotation)
}

func TestSparseStableRepairDoesNotBecomeTemporarySurge(t *testing.T) {
	ms := createStandardModelServing("sparse", 1, 1)
	ms.UID = "sparse-owner"
	ms.Spec.Template.Roles[0].WorkerReplicas = 0
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
	c := newRevisionTestController(t, ms)
	role := ms.Spec.Template.Roles[0]
	require.NoError(t, c.CreatePodsByRole(context.Background(), role, ms, 5, 0, utils.ModelServingRevision(ms), utils.CalRoleTemplateHash(role)))
	pods, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, pods.Items, 1)
	require.NotContains(t, pods.Items[0].Annotations, surgeAnnotation)
}

func TestTerminatingCapacityPreventsExtraCreationIntoSparseHole(t *testing.T) {
	ms := createStandardModelServing("occupied", 1, 1)
	ms.UID = "occupied-owner"
	ms.Spec.Template.Roles[0].WorkerReplicas = 0
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
	c := newRevisionTestController(t, ms)
	role := ms.Spec.Template.Roles[0]
	key := utils.GetNamespaceName(ms)
	revision := utils.ModelServingRevision(ms)
	c.store.AddServingGroup(key, 0, revision)
	c.store.AddRole(key, "occupied-0", role.Name, utils.GenerateRoleID(role.Name, 5), revision, utils.CalRoleTemplateHash(role))
	for _, i := range []int{1, 5} {
		pod := utils.GenerateEntryPod(*role.DeepCopy(), ms, "occupied-0", utils.GenerateRoleID(role.Name, i), revision, utils.CalRoleTemplateHash(role))
		if i == 1 {
			pod.DeletionTimestamp = ptr.To(metav1.Now())
			setSurgeScope(pod, surgeRole)
		}
		_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
	}
	instances, err := c.store.GetRoleList(key, "occupied-0", role.Name)
	require.NoError(t, err)
	c.scaleUpRoles(context.Background(), ms, "occupied-0", role, instances, 2, 0, revision, true)
	pods, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, pods.Items, 2)
	for _, pod := range pods.Items {
		require.NotEqual(t, utils.GenerateRoleID(role.Name, 0), utils.GetRoleID(&pod))
	}
}

func TestCoordinatedOrdinalSelectionPreservesSparseFormalIdentities(t *testing.T) {
	var selected []int
	forEachCoordinatedOrdinal(2, 0, []int{0, 5}, 1, func(i int) bool { selected = append(selected, i); return true })
	require.Equal(t, []int{2}, selected)
	selected = nil
	forEachCoordinatedOrdinal(3, 1, []int{0, 2}, 1, func(i int) bool { selected = append(selected, i); return true })
	require.Equal(t, []int{1}, selected)
}

func TestCoordinatedSurgeCompletionRefillsFormalHoleAtDesiredCount(t *testing.T) {
	for _, surge := range []int{0, 1} {
		t.Run(string(rune('0'+surge)), func(t *testing.T) {
			ms := createStandardModelServing("final-slot", 1, 1)
			ms.UID = "final-slot-owner"
			role := &ms.Spec.Template.Roles[0]
			role.WorkerReplicas = 0
			role.MaxSurge = ptr.To(intstr.FromInt(surge))
			role.MaxUnavailable = ptr.To(intstr.FromInt(1 - surge))
			ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
			c := newRevisionTestController(t, ms)
			revision := utils.ModelServingRevision(ms)
			key := utils.GetNamespaceName(ms)
			c.store.AddServingGroup(key, 0, revision)
			id := utils.GenerateRoleID(role.Name, 1)
			pod := utils.GenerateEntryPod(*role.DeepCopy(), ms, "final-slot-0", id, revision, utils.CalRoleTemplateHash(*role))
			pod.UID = "temporary-target"
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			setSurgeScope(pod, surgeRole)
			_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
			c.store.AddRole(key, "final-slot-0", role.Name, id, revision, utils.CalRoleTemplateHash(*role))
			require.NoError(t, c.store.UpdateRoleStatus(key, "final-slot-0", role.Name, id, datastore.RoleRunning))
			c.manageRoleReplicasPerGroup(context.Background(), ms, "final-slot-0", *role, 0, revision, true, nil)
			if surge == 1 {
				pods, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
				require.NoError(t, err)
				require.Len(t, pods.Items, 2)
				require.Equal(t, datastore.RoleCreating, c.store.GetRoleStatus(key, "final-slot-0", role.Name, utils.GenerateRoleID(role.Name, 0)))
				require.Equal(t, datastore.RoleRunning, c.store.GetRoleStatus(key, "final-slot-0", role.Name, id))
			} else {
				require.Equal(t, datastore.RoleDeleting, c.store.GetRoleStatus(key, "final-slot-0", role.Name, id))
			}
		})
	}
}

func TestCoordinatedAvailabilityUsesLivePodDespiteStaleDatastoreAndInformer(t *testing.T) {
	ms := createStandardModelServing("live", 1, 1)
	ms.UID = "live-owner"
	ms.ResourceVersion = "live-rv"
	ms.Spec.Template.Roles[0].WorkerReplicas = 0
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
	c := newRevisionTestController(t, ms)
	role := ms.Spec.Template.Roles[0]
	key := utils.GetNamespaceName(ms)
	id := utils.GenerateRoleID(role.Name, 0)
	c.store.AddServingGroup(key, 0, "missing-retired-revision")
	c.store.AddRole(key, "live-0", role.Name, id, "missing-retired-revision", "stale-hash")
	require.NoError(t, c.store.UpdateRoleStatus(key, "live-0", role.Name, id, datastore.RoleRunning))
	actual := utils.GenerateEntryPod(*role.DeepCopy(), ms, "live-0", id, utils.ModelServingRevision(ms), utils.CalRoleTemplateHash(role))
	actual.Status.Phase = corev1.PodRunning
	actual.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), actual, metav1.CreateOptions{})
	require.NoError(t, err)
	stale := actual.DeepCopy()
	stale.Labels[api.RevisionLabelKey] = "missing-retired-revision"
	stale.Labels[api.RoleTemplateHashLabelKey] = "stale-hash"
	require.NoError(t, c.podsInformer.GetIndexer().Add(stale))
	instances, err := c.store.GetRoleList(key, "live-0", role.Name)
	require.NoError(t, err)
	require.Equal(t, templateEquivalent, c.compareRoleTemplate(context.Background(), ms, datastore.ServingGroup{Name: "live-0"}, role.Name, instances[0]))
	projected, err := c.coordinatedPodGroupLayout(ms, "live-0")
	require.NoError(t, err)
	require.Equal(t, role.WorkerReplicas, projected.Spec.Template.Roles[0].WorkerReplicas)
	actual.Status.Conditions[0].Status = corev1.ConditionFalse
	_, err = c.kubeClientSet.CoreV1().Pods(ms.Namespace).UpdateStatus(context.Background(), actual, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.refreshCoordinatedAvailability(ms))
	require.Equal(t, datastore.RoleCreating, c.store.GetRoleStatus(key, "live-0", role.Name, id), "cached Ready from the retired incarnation must not grant deletion credit")
	ready, err := c.checkRoleReady(ms, "live-0", role.Name, id)
	require.NoError(t, err)
	require.False(t, ready)
}

func roleStatus(name string, status datastore.RoleStatus) datastore.Role {
	return datastore.Role{Name: name, Status: status}
}

func roleNames(roles []datastore.Role) []string {
	out := make([]string, len(roles))
	for i, r := range roles {
		out[i] = r.Name
	}
	return out
}

func TestProtectedRoleNames(t *testing.T) {
	tests := []struct {
		name      string
		roleList  []datastore.Role
		partition int
		want      []string
	}{
		{
			name:      "partition zero protects nothing",
			roleList:  []datastore.Role{roleStatus("r-0", ""), roleStatus("r-1", "")},
			partition: 0,
			want:      nil,
		},
		{
			name:      "partition protects ordinals below the bound",
			roleList:  []datastore.Role{roleStatus("r-0", ""), roleStatus("r-1", ""), roleStatus("r-2", "")},
			partition: 2,
			want:      []string{"r-0", "r-1"},
		},
		{
			name:      "partition above every ordinal protects all",
			roleList:  []datastore.Role{roleStatus("r-0", ""), roleStatus("r-1", "")},
			partition: 5,
			want:      []string{"r-0", "r-1"},
		},
		{
			name:      "empty list",
			roleList:  nil,
			partition: 3,
			want:      nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := protectedRoleNames(tt.roleList, tt.partition)
			if want := sets.New(tt.want...); !got.Equal(want) {
				t.Fatalf("protectedRoleNames() = %v, want %v", sets.List(got), sets.List(want))
			}
		})
	}
}

func TestWithoutProtectedRoles(t *testing.T) {
	roles := []datastore.Role{roleStatus("r-0", ""), roleStatus("r-1", ""), roleStatus("r-2", "")}
	tests := []struct {
		name      string
		outdated  []datastore.Role
		protected sets.Set[string]
		want      []string
	}{
		{
			name:      "no protected roles returns input untouched",
			outdated:  roles,
			protected: sets.New[string](),
			want:      []string{"r-0", "r-1", "r-2"},
		},
		{
			name:      "protected roles are dropped",
			outdated:  roles,
			protected: sets.New[string]("r-0", "r-2"),
			want:      []string{"r-1"},
		},
		{
			name:      "all protected yields empty",
			outdated:  roles,
			protected: sets.New[string]("r-0", "r-1", "r-2"),
			want:      nil,
		},
		{
			name:      "empty outdated",
			outdated:  nil,
			protected: sets.New[string]("r-0"),
			want:      nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withoutProtectedRoles(tt.outdated, tt.protected)
			if len(got) != len(tt.want) {
				t.Fatalf("withoutProtectedRoles() = %v, want %v", roleNames(got), tt.want)
			}
			for i, r := range got {
				if r.Name != tt.want[i] {
					t.Fatalf("withoutProtectedRoles() = %v, want %v", roleNames(got), tt.want)
				}
			}
		})
	}
}

func TestRolesWithoutSpec(t *testing.T) {
	roleSpecByName := map[string]api.Role{
		"keep": {Name: "keep"},
	}
	allRoles := map[string]map[string]*datastore.Role{
		"keep": {
			"keep-0": {Name: "keep-0"},
		},
		"removed": {
			"removed-0": {Name: "removed-0"},
			"removed-1": {Name: "removed-1", Status: datastore.RoleDeleting},
		},
	}
	got := rolesWithoutSpec(roleSpecByName, allRoles)
	if len(got) != 1 {
		t.Fatalf("rolesWithoutSpec() = %v, want exactly one removed role", got)
	}
	if got[0].roleName != "removed" || got[0].roleID != "removed-0" {
		t.Fatalf("rolesWithoutSpec() = %+v, want removed/removed-0", got[0])
	}
}

func TestCoordinatedSurgeAdoptionOmitsResourceVersionAndDoesNotBlockSync(t *testing.T) {
	ctx := context.Background()

	t.Run("patch omits resourceVersion and succeeds after Pod status update", func(t *testing.T) {
		ms := createStandardModelServing("adopt-rv", 1, 2)
		ms.UID = "adopt-rv-owner"
		ms.ResourceVersion = "1"
		ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
		c := newRevisionTestController(t, ms)
		role := ms.Spec.Template.Roles[0]
		rev := utils.ModelServingRevision(ms)
		hash := utils.CalRoleTemplateHash(role)
		pod := utils.GenerateEntryPod(*role.DeepCopy(), ms, "adopt-rv-0", utils.GenerateRoleID(role.Name, 1), rev, hash)
		pod.UID = "surge-uid"
		pod.ResourceVersion = "10"
		setSurgeScope(pod, surgeRole)
		livePod := pod.DeepCopy()
		livePod.ResourceVersion = "11" // simulates concurrent kubelet Pod.status update after round snapshot
		_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(ctx, livePod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(pod.DeepCopy()))

		client := c.kubeClientSet.(*kubefake.Clientset)
		client.PrependReactor("patch", "pods", func(action kt.Action) (bool, runtime.Object, error) {
			pa := action.(kt.PatchAction)
			if pa.GetName() != pod.Name {
				return false, nil, nil
			}
			var body map[string]any
			if err := json.Unmarshal(pa.GetPatch(), &body); err != nil {
				return true, nil, err
			}
			if metaMap, ok := body["metadata"].(map[string]any); ok {
				if rv, hasRV := metaMap["resourceVersion"]; hasRV && rv != livePod.ResourceVersion {
					return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, pod.Name, fmt.Errorf("resourceVersion mismatch"))
				}
			}
			return false, nil, nil
		})
		client.ClearActions()

		require.NoError(t, c.adoptCoordinatedSurge(withCoordinatedRound(ctx, ms), ms, "adopt-rv-0", role))

		var sawPatch bool
		for _, action := range client.Actions() {
			patchAction, ok := action.(kt.PatchAction)
			if !ok || patchAction.GetResource().Resource != "pods" || patchAction.GetName() != pod.Name {
				continue
			}
			sawPatch = true
			var body map[string]any
			require.NoError(t, json.Unmarshal(patchAction.GetPatch(), &body))
			metaMap, ok := body["metadata"].(map[string]any)
			require.True(t, ok, "patch body must include metadata")
			require.Equal(t, string(pod.UID), metaMap["uid"])
			require.NotContains(t, metaMap, "resourceVersion", "merge patch must not pin cached resourceVersion")
			annMap, ok := metaMap["annotations"].(map[string]any)
			require.True(t, ok, "patch body must include annotations")
			_, hasSurgeKey := annMap[surgeAnnotation]
			require.True(t, hasSurgeKey)
			require.Nil(t, annMap[surgeAnnotation])
		}
		require.True(t, sawPatch, "expected MergePatch on adopted surge Pod")

		updated, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotContains(t, updated.Annotations, surgeAnnotation)
	})

	for _, tc := range []struct {
		name      string
		errForPod func(name string) error
		wantRetry bool
	}{
		{
			name: "409 conflict continues sync and schedules retry",
			errForPod: func(name string) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, name, fmt.Errorf("object has been modified"))
			},
			wantRetry: true,
		},
		{
			name: "404 not found is ignored without blocking sync",
			errForPod: func(name string) error {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, name)
			},
			wantRetry: false,
		},
		{
			name: "422 invalid UID precondition is ignored without blocking sync",
			errForPod: func(name string) error {
				return apierrors.NewInvalid(
					corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(),
					name,
					field.ErrorList{field.Invalid(field.NewPath("metadata", "uid"), "surge-uid", "UID mismatch")},
				)
			},
			wantRetry: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := createStandardModelServing("adopt-sync", 1, 2)
			ms.UID = "adopt-sync-owner"
			ms.Generation = 2
			ms.ResourceVersion = "1"
			decode := *ms.Spec.Template.Roles[0].DeepCopy()
			decode.Name = "decode"
			decode.Replicas = ptr.To[int32](1)
			ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, decode)
			ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}

			c := newRevisionTestController(t, ms)
			rev := utils.ModelServingRevision(ms)
			prefill := ms.Spec.Template.Roles[0]
			prefillHash := utils.CalRoleTemplateHash(prefill)
			key := utils.GetNamespaceName(ms)
			groupName := utils.GenerateServingGroupName(ms.Name, 0)
			c.store.AddServingGroup(key, 0, rev)
			for ordinal := 0; ordinal < 2; ordinal++ {
				roleID := utils.GenerateRoleID(prefill.Name, ordinal)
				c.store.AddRole(key, groupName, prefill.Name, roleID, rev, prefillHash)
				pod := utils.GenerateEntryPod(*prefill.DeepCopy(), ms, groupName, roleID, rev, prefillHash)
				pod.UID = types.UID(pod.Name)
				if ordinal == 1 {
					setSurgeScope(pod, surgeRole)
				}
				_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(ctx, pod, metav1.CreateOptions{})
				require.NoError(t, err)
				require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
			}

			client := c.kubeClientSet.(*kubefake.Clientset)
			surgePodName := utils.GeneratePodName(groupName, utils.GenerateRoleID(prefill.Name, 1), 0)
			client.PrependReactor("patch", "pods", func(action kt.Action) (bool, runtime.Object, error) {
				pa := action.(kt.PatchAction)
				if pa.GetName() == surgePodName {
					return true, nil, tc.errForPod(surgePodName)
				}
				return false, nil, nil
			})

			err := c.syncModelServing(ctx, namespacedKey(ms.Namespace, ms.Name))
			require.NoError(t, err, "surge adoption error must not abort syncModelServing")

			// Subsequent Role ("decode") and ModelServing status update must both run.
			decodePodName := utils.GeneratePodName(groupName, utils.GenerateRoleID(decode.Name, 0), 0)
			_, err = c.kubeClientSet.CoreV1().Pods(ms.Namespace).Get(ctx, decodePodName, metav1.GetOptions{})
			require.NoError(t, err, "remaining Role 'decode' must still be reconciled")

			gotMS, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(ctx, ms.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, ms.Generation, gotMS.Status.ObservedGeneration, "ModelServing status must still be updated")

			// Verify workqueue retry semantics in isolation (without syncModelServing's own AddAfter timers).
			retryCtrl := newRevisionTestController(t, ms.DeepCopy())
			surgePod := utils.GenerateEntryPod(*prefill.DeepCopy(), ms, groupName, utils.GenerateRoleID(prefill.Name, 1), rev, prefillHash)
			surgePod.UID = types.UID(surgePod.Name)
			setSurgeScope(surgePod, surgeRole)
			_, err = retryCtrl.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(ctx, surgePod, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, retryCtrl.podsInformer.GetIndexer().Add(surgePod))
			retryClient := retryCtrl.kubeClientSet.(*kubefake.Clientset)
			retryClient.PrependReactor("patch", "pods", func(action kt.Action) (bool, runtime.Object, error) {
				pa := action.(kt.PatchAction)
				if pa.GetName() == surgePod.Name {
					return true, nil, tc.errForPod(surgePod.Name)
				}
				return false, nil, nil
			})
			require.Equal(t, 0, retryCtrl.workqueue.Len())
			require.NoError(t, retryCtrl.adoptCoordinatedSurge(ctx, ms, groupName, prefill))
			if tc.wantRetry {
				require.Eventually(t, func() bool {
					return retryCtrl.workqueue.Len() > 0
				}, 3*time.Second, 20*time.Millisecond, "transient surge adoption error must enqueue delayed retry")
			} else {
				require.Never(t, func() bool {
					return retryCtrl.workqueue.Len() > 0
				}, enqueueAfter+200*time.Millisecond, 50*time.Millisecond, "NotFound/Invalid must not enqueue spurious retry")
			}
		})
	}
}
