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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// coordinatedSurgeStatusFixture models the moment after the last outdated
// formal instance (ordinal 0) was deleted: ordinal 1 is formal and Running,
// and ordinal 2 is still the marked temporary surge instance. The Role count
// equals replicas, but the rollout has not finished.
func coordinatedSurgeStatusFixture(t *testing.T, markSurge bool) (*ModelServingController, *api.ModelServing) {
	t.Helper()
	ms := createStandardModelServing("coord-surge", 1, 2)
	ms.UID, ms.ResourceVersion = "coord-surge-owner", "1"
	role := &ms.Spec.Template.Roles[0]
	role.WorkerReplicas = 0
	role.MaxSurge = ptr.To(intstr.FromInt(1))
	role.MaxUnavailable = ptr.To(intstr.FromInt(0))
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("100%")}
	c := newRevisionTestController(t, ms)
	revision := utils.ModelServingRevision(ms)
	key, group := utils.GetNamespaceName(ms), utils.GenerateServingGroupName(ms.Name, 0)
	c.store.AddServingGroup(key, 0, revision)
	for _, ordinal := range []int{1, 2} {
		id := utils.GenerateRoleID(role.Name, ordinal)
		pod := utils.GenerateEntryPod(*role.DeepCopy(), ms, group, id, revision, utils.CalRoleTemplateHash(*role))
		pod.UID = types.UID(pod.Name + "-uid")
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
		if ordinal == 2 && markSurge {
			setSurgeScope(pod, surgeRole)
		}
		_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
		c.store.AddRole(key, group, role.Name, id, revision, utils.CalRoleTemplateHash(*role))
		require.NoError(t, c.store.UpdateRoleStatus(key, group, role.Name, id, datastore.RoleRunning))
	}
	require.NoError(t, c.store.UpdateServingGroupStatus(key, group, datastore.ServingGroupRunning))
	return c, ms
}

func TestHasPendingSurgeReportsCoordinatedRoleSurge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		marked  bool
		pending bool
	}{
		{name: "marked surge instance keeps rollout open", marked: true, pending: true},
		{name: "unmarked high ordinal is not surge", marked: false, pending: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ms := coordinatedSurgeStatusFixture(t, tc.marked)
			groups, err := c.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
			require.NoError(t, err)
			pending, err := c.hasPendingSurge(withCoordinatedRound(context.Background(), ms), ms, groups)
			require.NoError(t, err)
			require.Equal(t, tc.pending, pending)
		})
	}
}

func TestCoordinatedSurgeKeepsRolloutInProgressUntilRetired(t *testing.T) {
	c, ms := coordinatedSurgeStatusFixture(t, true)
	ms.Status.CurrentRevision, ms.Status.UpdateRevision = "old-revision", utils.ModelServingRevision(ms)
	_, err := utils.CreateControllerRevision(context.Background(), c.kubeClientSet, ms, "old-revision", ms.Spec.Template.Roles)
	require.NoError(t, err)
	require.NoError(t, c.modelServingsInformer.GetIndexer().Update(ms))
	_, err = c.modelServingClient.WorkloadV1alpha1().ModelServings(ms.Namespace).UpdateStatus(context.Background(), ms, metav1.UpdateOptions{})
	require.NoError(t, err)

	ctx := withCoordinatedRound(context.Background(), ms)
	policy, err := c.resolveRoleRolloutPolicy(ctx, ms, utils.ModelServingRevision(ms))
	require.NoError(t, err)
	require.NoError(t, c.updateModelServingStatusInRound(ctx, ms, utils.ModelServingRevision(ms), policy))

	got, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(context.Background(), ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "old-revision", got.Status.CurrentRevision,
		"CurrentRevision must not advance while ordinal 0 is vacant and surge ordinal 2 is unretired")
	require.Zero(t, got.Status.CurrentReplicas,
		"CurrentReplicas must stay 0 while CurrentRevision remains on old-revision during pending surge")
}

// The final in-place completion happens inside manageRollingUpdateWithPolicy.
// The condition written in the same sync must describe that post-action state,
// not the policy resolved before it, or the webhook keeps treating the
// finished rollout as active.
func TestCoordinatedRolloutConditionReflectsPostActionState(t *testing.T) {
	f := newCoordinatedInPlaceFixture(t)
	_, err := f.controller.modelServingClient.WorkloadV1alpha1().ModelServings(f.ms.Namespace).UpdateStatus(context.Background(), f.ms, metav1.UpdateOptions{})
	require.NoError(t, err)

	allStarted := func() bool {
		for _, role := range []string{"prefill", "decode"} {
			if len(f.startedOrdinals(t, role)) < 4 {
				return false
			}
		}
		return true
	}
	// Drive the rollout until every member has restarted on the target image,
	// leaving only the final completion to the next sync.
	for i := 0; i < 20 && !allStarted(); i++ {
		f.reconcileRollout(t)
		for _, role := range []string{"prefill", "decode"} {
			for ordinal := 0; ordinal < 4; ordinal++ {
				for member := 0; member < 2; member++ {
					if inplace.InProgress(f.pod(t, role, ordinal, member)) {
						f.restartMember(t, role, ordinal, member)
					}
				}
			}
		}
	}
	require.True(t, allStarted(), "fixture did not reach the final in-place step")

	require.NoError(t, f.controller.syncModelServing(context.Background(), f.ms.Namespace+"/"+f.ms.Name))

	got, err := f.controller.modelServingClient.WorkloadV1alpha1().ModelServings(f.ms.Namespace).Get(context.Background(), f.ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	condition := apiMeta.FindStatusCondition(got.Status.Conditions, string(api.ModelServingCoordinatedRoleRolloutBlocked))
	require.NotNil(t, condition)
	// This sync completed the last in-place update, so its status must say so.
	require.Equal(t, f.newRev, got.Status.CurrentRevision)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, "RolloutComplete", condition.Reason,
		"a stale pre-action policy would report an active rollout and block valid scale-downs in the webhook")
}
