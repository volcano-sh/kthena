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
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestCoordinatedVersionRatioIncludesPartitionAndCompletedRoles(t *testing.T) {
	for _, p := range []int{2, 4} {
		t.Run(string(rune('0'+p)), func(t *testing.T) {
			a := newCoordinatedRoleStateForTest("a", 4-p, 4-p, 0)
			a.userPartition, a.versionTotal, a.versionChanged = p, 4, true
			b := newCoordinatedRoleStateForTest("b", 4, 3, 0)
			policy, err := calculateRoleRolloutLimits([]coordinatedRoleState{a, b}, coordinationForTest("20%"))
			require.NoError(t, err)
			require.Zero(t, policy.roles["b"].remainingDeletions, "a remains a baseline even after its eligible work ends")
			require.Equal(t, p, policy.roles["a"].effectivePartition)
		})
	}
}

func TestCoordinatedVersionCountsProtectedTargetAndFormalExpansion(t *testing.T) {
	role := api.Role{Name: "a", Replicas: ptr.To[int32](4)}
	ms := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "ratios", Namespace: "default", UID: "ratios"}, Spec: api.ModelServingSpec{Template: api.ServingGroup{Roles: []api.Role{role}}}}
	c := &ModelServingController{kubeClientSet: kubefake.NewSimpleClientset()}
	recordDifferentRevision(t, c, ms, "old")
	recordTestRevision(t, c.kubeClientSet, ms, "target")
	hash := utils.CalRoleTemplateHash(role)
	state := c.resolveRoleRolloutState(context.Background(), ms, datastore.ServingGroup{Name: "ratios-0"}, role, 3,
		[]datastore.Role{
			{Name: "a-0", Revision: "target", RoleTemplateHash: hash, Status: datastore.RoleRunning}, // protected target
			{Name: "a-1", Revision: "old", Status: datastore.RoleRunning},
			{Name: "a-2", Revision: "target", RoleTemplateHash: hash, Status: datastore.RoleCreating},
			{Name: "a-3", Revision: "target", RoleTemplateHash: hash, Status: datastore.RoleRunning}, // formal expansion
			{Name: "a-4", Revision: "target", RoleTemplateHash: hash, Status: datastore.RoleRunning}, // surge
		}, 1, true, nil, nil)
	require.Equal(t, 4, state.versionTotal)
	require.Equal(t, 2, state.versionReady)
	require.Equal(t, 3, state.versionStarted)
	require.Equal(t, 2, state.totalToUpdate)
	require.Zero(t, state.readyCount, "neither protected nor expansion/surge satisfies eligible replacement readiness")
	require.False(t, state.tailReady)
}

func TestCoordinatedFullTailRounding(t *testing.T) {
	coord := coordinationForTest("10%")
	coord.Dependencies = []api.RoleRolloutDependency{{Role: "prefill", DependsOn: []string{"decode"}}, {Role: "decode", DependsOn: []string{"fff"}}}
	for _, tc := range []struct {
		name  string
		alter func([]coordinatedRoleState)
		allow bool
	}{
		{"ready full tail", func([]coordinatedRoleState) {}, true},
		{"target not ready", func(s []coordinatedRoleState) { s[1].versionReady--; s[1].tailReady = false }, false},
		{"in flight", func(s []coordinatedRoleState) { s[0].tailReady = false }, false},
		{"partitioned", func(s []coordinatedRoleState) { s[0].userPartition = 1 }, false},
		{"old temporary or unknown", func(s []coordinatedRoleState) { s[2].tailReady = false }, false},
		{"unchanged unavailable dependency", func(s []coordinatedRoleState) { s[2].versionChanged = false; s[2].tailReady = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states := []coordinatedRoleState{newCoordinatedRoleStateForTest("prefill", 8, 7, 0), newCoordinatedRoleStateForTest("decode", 4, 3, 0), newCoordinatedRoleStateForTest("fff", 10, 9, 0)}
			tc.alter(states)
			policy, err := calculateRoleRolloutLimits(states, coord)
			require.NoError(t, err)
			if tc.allow {
				require.Equal(t, 1, policy.roles["prefill"].remainingDeletions)
				require.Zero(t, policy.roles["prefill"].effectivePartition)
			} else {
				require.Zero(t, policy.roles["prefill"].remainingDeletions)
			}
			require.True(t, policy.roles["decode"].retainOldReplica)
			require.True(t, policy.roles["fff"].retainOldReplica)
			require.Equal(t, 1, policy.roles["decode"].effectivePartition)
			require.GreaterOrEqual(t, policy.roles["fff"].effectivePartition, 1)
		})
	}
}

func TestAllowedTargetStartsDoesNotOverflowInt32ReplicaDomain(t *testing.T) {
	state := coordinatedRoleState{versionTotal: 2147483647}
	baseline := coordinatedRoleState{versionTotal: 2147483647, versionReady: 1073741823}
	require.Equal(t, 1288490188, allowedStartedReplicas(state, baseline, 10))
	require.Equal(t, 2147483647, allowedStartedReplicas(state, baseline, 100))
}

func TestFullTailReleasesDependenciesOnlyAfterCallerDisappears(t *testing.T) {
	coord := coordinationForTest("10%")
	coord.Dependencies = []api.RoleRolloutDependency{{Role: "a", DependsOn: []string{"b"}}, {Role: "b", DependsOn: []string{"c"}}}
	states := []coordinatedRoleState{newCoordinatedRoleStateForTest("a", 8, 8, 0), newCoordinatedRoleStateForTest("b", 4, 3, 0), newCoordinatedRoleStateForTest("c", 10, 9, 0)}
	policy, err := calculateRoleRolloutLimits(states, coord)
	require.NoError(t, err)
	require.Zero(t, policy.roles["b"].effectivePartition)
	require.False(t, policy.roles["b"].retainOldReplica)
	require.True(t, policy.roles["c"].retainOldReplica)
	states[1] = newCoordinatedRoleStateForTest("b", 4, 4, 0)
	policy, err = calculateRoleRolloutLimits(states, coord)
	require.NoError(t, err)
	require.Zero(t, policy.roles["c"].effectivePartition)
	require.Equal(t, 1, policy.roles["c"].remainingDeletions)

	// Without a retained dependency path there is no terminal cycle to break.
	states[0] = newCoordinatedRoleStateForTest("a", 8, 7, 0)
	states[1] = newCoordinatedRoleStateForTest("b", 4, 3, 0)
	policy, err = calculateRoleRolloutLimits(states, coordinationForTest("10%"))
	require.NoError(t, err)
	require.Zero(t, policy.roles["a"].remainingDeletions)
}

func TestFullTailRequiresObservedReadyKnownCapacity(t *testing.T) {
	role := api.Role{Name: "a", Replicas: ptr.To[int32](2)}
	ms := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "tail", Namespace: "default", UID: "tail"}, Spec: api.ModelServingSpec{Template: api.ServingGroup{Roles: []api.Role{role}}}}
	c := &ModelServingController{kubeClientSet: kubefake.NewSimpleClientset()}
	recordDifferentRevision(t, c, ms, "old")
	recordTestRevision(t, c.kubeClientSet, ms, "target")
	for _, tc := range []struct {
		name  string
		alter func(*[]datastore.Role, map[int]templateComparison)
		ready bool
	}{
		{"ready", func(*[]datastore.Role, map[int]templateComparison) {}, true},
		{"missing", func(r *[]datastore.Role, _ map[int]templateComparison) { *r = (*r)[:1] }, false},
		{"unready target", func(r *[]datastore.Role, _ map[int]templateComparison) { (*r)[1].Status = datastore.RoleCreating }, false},
		{"unknown history", func(r *[]datastore.Role, _ map[int]templateComparison) { (*r)[0].Revision = "missing" }, false},
		{"terminating", func(_ *[]datastore.Role, m map[int]templateComparison) { m[0] = templateDifferent }, false},
		{"old surge", func(r *[]datastore.Role, _ map[int]templateComparison) {
			*r = append(*r, datastore.Role{Name: "a-2", Revision: "old", Status: datastore.RoleRunning})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roles := []datastore.Role{{Name: "a-0", Revision: "old", Status: datastore.RoleRunning}, {Name: "a-1", Revision: "target", RoleTemplateHash: utils.CalRoleTemplateHash(role), Status: datastore.RoleRunning}}
			terminating := map[int]templateComparison{}
			tc.alter(&roles, terminating)
			state := c.resolveRoleRolloutState(context.Background(), ms, datastore.ServingGroup{Name: "tail-0"}, role, 2, roles, 0, true, terminating, nil)
			require.Equal(t, tc.ready, state.tailReady)
		})
	}
}

func TestLegacyPartitionConflictStopsFurtherStableDeletions(t *testing.T) {
	ms := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "default", UID: "legacy"}, Spec: api.ModelServingSpec{RolloutStrategy: &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: coordinationForTest("20%")}, Template: api.ServingGroup{Roles: []api.Role{
		{Name: "a", Replicas: ptr.To[int32](4), RollingUpdateConfiguration: api.RollingUpdateConfiguration{Partition: ptr.To(intstr.FromInt(2))}},
		{Name: "b", Replicas: ptr.To[int32](4)},
	}}}}
	c := &ModelServingController{kubeClientSet: kubefake.NewSimpleClientset(), store: datastore.New()}
	recordDifferentRevision(t, c, ms, "old")
	nsn := utils.GetNamespaceName(ms)
	c.store.AddServingGroup(nsn, 0, "old")
	for _, role := range ms.Spec.Template.Roles {
		for ordinal := 0; ordinal < 4; ordinal++ {
			id := fmt.Sprintf("%s-%d", role.Name, ordinal)
			c.store.AddRole(nsn, "legacy-0", role.Name, id, "old", "old-hash")
			require.NoError(t, c.store.UpdateRoleStatus(nsn, "legacy-0", role.Name, id, datastore.RoleRunning))
		}
	}
	before := ms.DeepCopy()
	policy, err := c.resolveRoleRolloutPolicy(context.Background(), ms, "new")
	require.NoError(t, err)
	group := policy.group("legacy-0")
	require.Equal(t, "IncompatiblePartitions", group.blocker.reason)
	for _, limits := range group.roles {
		require.Zero(t, limits.remainingDeletions)
		require.Equal(t, limits.rolloutEnd, limits.effectivePartition)
		require.True(t, limits.allowTargetStart, "existing reservations can finish")
	}
	require.Equal(t, before, ms)
}

func TestCoordinatedDependencyRetentionDrainMultiOldReplicas(t *testing.T) {
	pdCoord := func(maxSkew string) *api.RoleCoordination {
		coord := coordinationForTest(maxSkew)
		coord.Dependencies = []api.RoleRolloutDependency{{Role: "prefill", DependsOn: []string{"decode"}}}
		return coord
	}
	chainCoord := func(maxSkew string) *api.RoleCoordination {
		coord := coordinationForTest(maxSkew)
		coord.Dependencies = []api.RoleRolloutDependency{
			{Role: "a", DependsOn: []string{"b"}},
			{Role: "b", DependsOn: []string{"c"}},
		}
		return coord
	}

	type roleWant struct {
		remainingDeletions int
		effectivePartition int
		retainOldReplica   bool
		allowTargetStart   bool
	}

	tests := []struct {
		name   string
		coord  *api.RoleCoordination
		states func() []coordinatedRoleState
		want   map[string]roleWant
	}{
		{
			name:  "prefill 5 decode 2 maxSkew 10% drains one caller replica from 3/5",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 3, 0),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "prefill 5 decode 2 maxSkew 10% drains final caller replica from 4/5",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 4, 0),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 1, effectivePartition: 0, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "prefill 6 decode 2 maxSkew 15% drains one caller replica from 4/6",
			coord: pdCoord("15%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 6, 4, 0),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "prefill 20 decode 4 maxSkew 10% drains one caller replica from 17/20",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 20, 17, 0),
					newCoordinatedRoleStateForTest("decode", 4, 3, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 1, effectivePartition: 2, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "in-flight replacement waits for Ready before next drain step",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 3, 1),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 0, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "dependency with 2+ old replicas makes normal progress without drain",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 2, 0),
					newCoordinatedRoleStateForTest("decode", 4, 1, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 0, effectivePartition: 3, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 2, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "independent role with normal progress blocks retention drain",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 3, 0),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
					newCoordinatedRoleStateForTest("independent", 4, 2, 0),
				}
			},
			want: map[string]roleWant{
				"prefill":     {remainingDeletions: 0, effectivePartition: 2, retainOldReplica: false, allowTargetStart: true},
				"decode":      {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
				"independent": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
			},
		},
		{
			name:  "unrelated skew-blocked role does not receive dependency-retention drain",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 3, 0),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
					newCoordinatedRoleStateForTest("independent", 5, 3, 0),
				}
			},
			want: map[string]roleWant{
				"prefill":     {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"decode":      {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
				"independent": {remainingDeletions: 0, effectivePartition: 2, retainOldReplica: false, allowTargetStart: true},
			},
		},
		{
			name:  "partitioned canary does not trigger retention drain",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				prefill := newCoordinatedRoleStateForTest("prefill", 4, 3, 0)
				prefill.userPartition = 1
				prefill.versionTotal = 5
				return []coordinatedRoleState{
					prefill,
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 0, effectivePartition: 2, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "unready or unknown tail capacity blocks retention drain",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				prefill := newCoordinatedRoleStateForTest("prefill", 5, 3, 0)
				unchanged := newCoordinatedRoleStateForTest("unchanged", 2, 2, 0)
				unchanged.versionChanged = false
				unchanged.inProgress = false
				unchanged.hasOldVersion = false
				unchanged.tailReady = false
				return []coordinatedRoleState{
					prefill,
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
					unchanged,
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 0, effectivePartition: 2, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "without dependencies retained path does not exist",
			coord: coordinationForTest("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 3, 0),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 0, effectivePartition: 2, retainOldReplica: false, allowTargetStart: true},
				"decode":  {remainingDeletions: 1, effectivePartition: 0, retainOldReplica: false, allowTargetStart: true},
			},
		},
		{
			name:  "startup dependency gate remains closed while dependency has no target Ready",
			coord: pdCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("prefill", 5, 0, 0),
					newCoordinatedRoleStateForTest("decode", 1, 0, 0),
				}
			},
			want: map[string]roleWant{
				"prefill": {remainingDeletions: 0, effectivePartition: 5, retainOldReplica: false, allowTargetStart: false},
				"decode":  {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "3-role chain a->b->c drains outer caller a first when c is retained",
			coord: chainCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("a", 5, 3, 0),
					newCoordinatedRoleStateForTest("b", 10, 6, 0),
					newCoordinatedRoleStateForTest("c", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"a": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"b": {remainingDeletions: 0, effectivePartition: 4, retainOldReplica: true, allowTargetStart: true},
				"c": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "3-role chain a->b->c drains middle caller b once a finishes",
			coord: chainCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("a", 5, 5, 0),
					newCoordinatedRoleStateForTest("b", 10, 6, 0),
					newCoordinatedRoleStateForTest("c", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"a": {remainingDeletions: 0, effectivePartition: 0, retainOldReplica: false, allowTargetStart: true},
				"b": {remainingDeletions: 1, effectivePartition: 3, retainOldReplica: false, allowTargetStart: true},
				"c": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name:  "3-role chain a->b->c with middle role b as retained baseline drains a",
			coord: chainCoord("10%"),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("a", 5, 3, 0),
					newCoordinatedRoleStateForTest("b", 2, 1, 0),
					newCoordinatedRoleStateForTest("c", 10, 6, 0),
				}
			},
			want: map[string]roleWant{
				"a": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"b": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
				"c": {remainingDeletions: 0, effectivePartition: 4, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name: "multiple callers sharing one retained dependency each drain one replica",
			coord: func() *api.RoleCoordination {
				coord := coordinationForTest("10%")
				coord.Dependencies = []api.RoleRolloutDependency{
					{Role: "p1", DependsOn: []string{"decode"}},
					{Role: "p2", DependsOn: []string{"decode"}},
				}
				return coord
			}(),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("p1", 5, 3, 0),
					newCoordinatedRoleStateForTest("p2", 5, 3, 0),
					newCoordinatedRoleStateForTest("decode", 2, 1, 0),
				}
			},
			want: map[string]roleWant{
				"p1":     {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"p2":     {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
				"decode": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
			},
		},
		{
			name: "completed middleman isolates upstream role from downstream retention drain",
			coord: func() *api.RoleCoordination {
				coord := coordinationForTest("10%")
				coord.Dependencies = []api.RoleRolloutDependency{
					{Role: "a", DependsOn: []string{"b"}},
					{Role: "b", DependsOn: []string{"c"}},
					{Role: "d", DependsOn: []string{"c"}},
				}
				return coord
			}(),
			states: func() []coordinatedRoleState {
				return []coordinatedRoleState{
					newCoordinatedRoleStateForTest("a", 5, 3, 0),
					newCoordinatedRoleStateForTest("b", 4, 4, 0),
					newCoordinatedRoleStateForTest("c", 2, 1, 0),
					newCoordinatedRoleStateForTest("d", 5, 3, 0),
				}
			},
			want: map[string]roleWant{
				"a": {remainingDeletions: 0, effectivePartition: 2, retainOldReplica: false, allowTargetStart: true},
				"b": {remainingDeletions: 0, effectivePartition: 0, retainOldReplica: false, allowTargetStart: true},
				"c": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: true, allowTargetStart: true},
				"d": {remainingDeletions: 1, effectivePartition: 1, retainOldReplica: false, allowTargetStart: true},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision, err := calculateRoleRolloutLimits(tt.states(), tt.coord)
			require.NoError(t, err)
			for roleName, want := range tt.want {
				got, exists := decision.roles[roleName]
				require.True(t, exists, "missing role %s in decision", roleName)
				require.Equal(t, want.remainingDeletions, got.remainingDeletions, "role %s remainingDeletions", roleName)
				require.Equal(t, want.effectivePartition, got.effectivePartition, "role %s effectivePartition", roleName)
				require.Equal(t, want.retainOldReplica, got.retainOldReplica, "role %s retainOldReplica", roleName)
				require.Equal(t, want.allowTargetStart, got.allowTargetStart, "role %s allowTargetStart", roleName)
			}
		})
	}
}

func TestCoordinatedRolloutCompletesWhenDependencyRetentionExceedsMaxSkew(t *testing.T) {
	for _, maxUnavailable := range []int32{1, 2} {
		t.Run(fmt.Sprintf("maxUnavailable=%d", maxUnavailable), func(t *testing.T) {
			ctx := context.Background()
			role := func(name, image string, replicas int32) api.Role {
				return api.Role{
					Name:           name,
					Replicas:       ptr.To(replicas),
					WorkerReplicas: 0,
					RollingUpdateConfiguration: api.RollingUpdateConfiguration{
						MaxUnavailable: ptr.To(intstr.FromInt32(maxUnavailable)),
					},
					EntryTemplate: api.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: image}},
						},
					},
				}
			}
			maxSkew := intstr.FromString("10%")
			oldMS := &api.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pd-skew", UID: "pd-skew-uid"},
				Spec: api.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					RolloutStrategy: &api.RolloutStrategy{
						Type: api.RoleRollingUpdate,
						RoleCoordination: &api.RoleCoordination{
							MaxSkew:      &maxSkew,
							Dependencies: []api.RoleRolloutDependency{{Role: "prefill", DependsOn: []string{"decode"}}},
						},
					},
					Template: api.ServingGroup{
						Roles: []api.Role{
							role("prefill", "example/prefill:v1", 5),
							role("decode", "example/decode:v1", 2),
						},
					},
				},
			}
			newMS := oldMS.DeepCopy()
			newMS.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "example/prefill:v2"
			newMS.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = "example/decode:v2"

			oldRev := utils.ModelServingRevision(oldMS)
			newRev := utils.ModelServingRevision(newMS)
			newMS.Status.CurrentRevision = oldRev
			newMS.Status.UpdateRevision = newRev

			c := newRevisionTestController(t, newMS)
			require.NoError(t, c.persistCoordinatedRoleRevision(ctx, oldMS, oldRev))
			require.NoError(t, c.persistCoordinatedRoleRevision(ctx, newMS, newRev))

			key := utils.GetNamespaceName(newMS)
			groupName := utils.GenerateServingGroupName(newMS.Name, 0)
			c.store.AddServingGroup(key, 0, oldRev)
			require.NoError(t, c.store.UpdateServingGroupStatus(key, groupName, datastore.ServingGroupRunning))

			for _, r := range oldMS.Spec.Template.Roles {
				oldHash := utils.CalRoleTemplateHash(r)
				for ordinal := 0; ordinal < int(*r.Replicas); ordinal++ {
					id := utils.GenerateRoleID(r.Name, ordinal)
					c.store.AddRole(key, groupName, r.Name, id, oldRev, oldHash)
					require.NoError(t, c.store.UpdateRoleStatus(key, groupName, r.Name, id, datastore.RoleRunning))
				}
			}

			// Simulate reconcile rounds until rollout converges.
			var sawRetentionDrain bool
			for round := 0; round < 20; round++ {
				policy, err := c.resolveRoleRolloutPolicy(ctx, newMS, newRev)
				require.NoError(t, err)
				groupPolicy := policy.group(groupName)

				if !policy.inProgress {
					require.Nil(t, policy.blocker)
					break
				}
				require.NotNil(t, groupPolicy)

				groups, err := c.store.GetServingGroupByModelServing(key)
				require.NoError(t, err)
				selected, hasOutdated, err := c.rolesToDeleteForRoleRollingUpdate(newMS, groups[0], groupPolicy)
				require.NoError(t, err)
				require.True(t, hasOutdated)
				require.NotEmpty(t, selected, "rollout deadlocked at round %d (blocker=%+v)", round, policy.blocker)

				// Count current Running target prefill replicas to detect when retention drain occurs.
				prefillList, err := c.store.GetRoleList(key, groupName, "prefill")
				require.NoError(t, err)
				prefillTargetHash := utils.CalRoleTemplateHash(newMS.Spec.Template.Roles[0])
				prefillTargetReady := 0
				prefillOldCount := 0
				for _, inst := range prefillList {
					if inst.RoleTemplateHash == prefillTargetHash && inst.Status == datastore.RoleRunning {
						prefillTargetReady++
					} else if inst.RoleTemplateHash != prefillTargetHash {
						prefillOldCount++
					}
				}

				for _, cand := range selected {
					if cand.roleName == "decode" && cand.roleID == "decode-0" {
						require.Zero(t, prefillOldCount, "decode-0 must not be deleted while old prefill replicas remain")
					}
					if cand.roleName == "prefill" && prefillTargetReady >= 3 {
						sawRetentionDrain = true
						require.Len(t, selected, 1, "retention drain must replace at most one caller replica per step even when maxUnavailable=%d", maxUnavailable)
					}
					// Simulate deletion + target replacement creation (Creating).
					c.store.DeleteRole(key, groupName, cand.roleName, cand.roleID)
					var targetRole api.Role
					for _, r := range newMS.Spec.Template.Roles {
						if r.Name == cand.roleName {
							targetRole = r
						}
					}
					c.store.AddRole(key, groupName, cand.roleName, cand.roleID, newRev, utils.CalRoleTemplateHash(targetRole))
				}

				// While replacement is Creating (unready), a re-reconcile must NOT select another replica while old prefill replicas remain.
				prefillAfterList, err := c.store.GetRoleList(key, groupName, "prefill")
				require.NoError(t, err)
				prefillOldAfter := 0
				for _, inst := range prefillAfterList {
					if inst.RoleTemplateHash != prefillTargetHash {
						prefillOldAfter++
					}
				}
				midPolicy, err := c.resolveRoleRolloutPolicy(ctx, newMS, newRev)
				require.NoError(t, err)
				midSelected, _, err := c.rolesToDeleteForRoleRollingUpdate(newMS, groups[0], midPolicy.group(groupName))
				require.NoError(t, err)
				if prefillTargetReady >= 3 && prefillOldAfter > 0 {
					require.Empty(t, midSelected, "must wait for Creating replacement to become Ready before draining another replica")
				}

				// Mark all Creating replacements Running for the next round.
				for _, cand := range selected {
					require.NoError(t, c.store.UpdateRoleStatus(key, groupName, cand.roleName, cand.roleID, datastore.RoleRunning))
				}
			}

			require.True(t, sawRetentionDrain, "expected rollout to exercise dependency-retention drain past maxSkew")
			finalPolicy, err := c.resolveRoleRolloutPolicy(ctx, newMS, newRev)
			require.NoError(t, err)
			require.False(t, finalPolicy.inProgress)
			require.Nil(t, finalPolicy.blocker)

			for _, r := range newMS.Spec.Template.Roles {
				roleList, err := c.store.GetRoleList(key, groupName, r.Name)
				require.NoError(t, err)
				require.Len(t, roleList, int(*r.Replicas))
				targetHash := utils.CalRoleTemplateHash(r)
				for _, inst := range roleList {
					require.Equal(t, targetHash, inst.RoleTemplateHash)
					require.Equal(t, datastore.RoleRunning, inst.Status)
				}
			}
		})
	}
}
