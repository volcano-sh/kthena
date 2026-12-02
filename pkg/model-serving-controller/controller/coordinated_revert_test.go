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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// Revisions of a prefill/decode ModelServing where prefill depends on decode.
// v3 reverts prefill to v1 and moves decode on to v3.
var revertTestVersions = map[string][2]string{
	"v1": {"v1", "v1"},
	"v2": {"v2", "v2"},
	"v3": {"v1", "v3"},
}

type revertFixture struct {
	t          *testing.T
	c          *ModelServingController
	ms         *workloadv1alpha1.ModelServing
	nsn        types.NamespacedName
	group      string
	byRevision map[string]*workloadv1alpha1.ModelServing
}

func revertTestModelServing(revision string) *workloadv1alpha1.ModelServing {
	role := func(name, version string) workloadv1alpha1.Role {
		return workloadv1alpha1.Role{
			Name:     name,
			Replicas: ptr.To[int32](4),
			EntryTemplate: workloadv1alpha1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: name + ":" + version}}},
			},
		}
	}
	versions := revertTestVersions[revision]
	maxSkew := intstr.FromString("25%")
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "revert", UID: "revert-uid"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type: workloadv1alpha1.RoleRollingUpdate,
				RoleCoordination: &workloadv1alpha1.RoleCoordination{
					MaxSkew:      &maxSkew,
					Dependencies: []workloadv1alpha1.RoleRolloutDependency{{Role: "prefill", DependsOn: []string{"decode"}}},
				},
			},
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{
				role("prefill", versions[0]), role("decode", versions[1]),
			}},
		},
	}
}

// newRevertFixture records every revision and makes target the current spec.
// A resourceVersion makes template comparisons read live Pods, as in a
// running controller.
func newRevertFixture(t *testing.T, target, current string, live bool) *revertFixture {
	t.Helper()
	kubeClient := kubefake.NewSimpleClientset()
	f := &revertFixture{
		t:          t,
		c:          &ModelServingController{kubeClientSet: kubeClient, store: datastore.New()},
		byRevision: map[string]*workloadv1alpha1.ModelServing{},
	}
	for revision := range revertTestVersions {
		f.byRevision[revision] = revertTestModelServing(revision)
		recordTestRevision(t, kubeClient, f.byRevision[revision], revision)
	}
	f.ms = revertTestModelServing(target)
	f.ms.Status.CurrentRevision = current
	if live {
		f.ms.ResourceVersion = "1"
	}
	f.nsn = utils.GetNamespaceName(f.ms)
	f.group = utils.GenerateServingGroupName(f.ms.Name, 0)
	f.c.store.AddServingGroup(f.nsn, 0, current)
	return f
}

// add records one Role instance and its entry Pod at a revision.
func (f *revertFixture) add(roleName string, ordinal int, revision string, status datastore.RoleStatus) {
	f.t.Helper()
	roleID := utils.GenerateRoleID(roleName, ordinal)
	hash, err := utils.RoleRevisionHash(f.byRevision[revision], roleName)
	require.NoError(f.t, err)
	f.c.store.AddRole(f.nsn, f.group, roleName, roleID, revision, hash)
	require.NoError(f.t, f.c.store.UpdateRoleStatus(f.nsn, f.group, roleName, roleID, status))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: f.ms.Namespace,
			Name:      utils.GeneratePodName(f.group, roleID, 0),
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: f.ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        f.group,
				workloadv1alpha1.RoleLabelKey:             roleName,
				workloadv1alpha1.RoleIDKey:                roleID,
				workloadv1alpha1.RevisionLabelKey:         revision,
				workloadv1alpha1.RoleTemplateHashLabelKey: hash,
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(f.ms, workloadv1alpha1.SchemeGroupVersion.WithKind("ModelServing"))},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if status == datastore.RoleDeleting {
		pod.DeletionTimestamp = ptr.To(metav1.Now())
	}
	_, err = f.c.kubeClientSet.CoreV1().Pods(f.ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(f.t, err)
}

func (f *revertFixture) remove(roleName string, ordinal int) {
	f.t.Helper()
	roleID := utils.GenerateRoleID(roleName, ordinal)
	f.c.store.DeleteRole(f.nsn, f.group, roleName, roleID)
	require.NoError(f.t, f.c.kubeClientSet.CoreV1().Pods(f.ms.Namespace).Delete(context.Background(), utils.GeneratePodName(f.group, roleID, 0), metav1.DeleteOptions{}))
}

func (f *revertFixture) policy(target string) (*roleRolloutPolicy, string) {
	f.t.Helper()
	policy, err := f.c.resolveRoleRolloutPolicy(context.Background(), f.ms, target)
	require.NoError(f.t, err)
	_, condition := policy.setCondition(f.ms.DeepCopy())
	require.NotNil(f.t, condition)
	return policy, condition.Reason
}

func TestResolveRoleRolloutPolicyCoordinatesFullRevert(t *testing.T) {
	// v1 -> v2 stopped halfway and the spec went back to v1, which is still the
	// completed revision. Each Role runs two v1 and two v2 instances.
	f := newRevertFixture(t, "v1", "v1", false)
	for _, roleName := range []string{"prefill", "decode"} {
		f.add(roleName, 0, "v1", datastore.RoleRunning)
		f.add(roleName, 1, "v1", datastore.RoleRunning)
		f.add(roleName, 2, "v2", datastore.RoleCreating)
		f.add(roleName, 3, "v2", datastore.RoleRunning)
	}

	policy, reason := f.policy("v1")
	plan := policy.group(f.group)
	require.NotNil(t, plan, "the v2 instances must stay under RoleCoordination")
	assert.Equal(t, "ProgressAvailable", reason)

	// maxSkew 25% allows one more start per Role, not maxUnavailable (4).
	outdated := []datastore.Role{{Name: "decode-3"}, {Name: "decode-2"}}
	_, maxScaleDown := plan.constrainRoleDeletion("decode", outdated, 4)
	assert.Equal(t, 1, maxScaleDown)
	assert.True(t, plan.roles["decode"].retainOldReplica, "decode keeps a v2 instance while v2 prefill remains")
	_, maxScaleDown = plan.constrainRoleDeletion("prefill", []datastore.Role{{Name: "prefill-3"}, {Name: "prefill-2"}}, 4)
	assert.Equal(t, 1, maxScaleDown)
}

func TestResolveRoleRolloutPolicyCompletesFullRevertAfterOldPodsAreGone(t *testing.T) {
	f := newRevertFixture(t, "v1", "v1", true)
	for ordinal := range 4 {
		f.add("prefill", ordinal, "v1", datastore.RoleRunning)
		if ordinal != 2 {
			f.add("decode", ordinal, "v1", datastore.RoleRunning)
		}
	}
	// The last v2 instance is terminating.
	f.add("decode", 2, "v2", datastore.RoleDeleting)

	policy, reason := f.policy("v1")
	require.NotNil(t, policy.group(f.group), "a terminating v2 Pod keeps the revert in progress")
	assert.Equal(t, "ProgressAvailable", reason)

	f.remove("decode", 2)
	f.add("decode", 2, "v1", datastore.RoleCreating)
	policy, reason = f.policy("v1")
	assert.Nil(t, policy.group(f.group))
	assert.Equal(t, "RolloutComplete", reason)
}

func TestResolveRoleRolloutPolicyIgnoresRecoveryAtCompletedRevision(t *testing.T) {
	f := newRevertFixture(t, "v1", "v1", true)
	for ordinal := range 4 {
		f.add("prefill", ordinal, "v1", datastore.RoleRunning)
		if ordinal != 1 {
			f.add("decode", ordinal, "v1", datastore.RoleRunning)
		}
	}
	// A failed v1 instance is being recreated; there is no rollout.
	f.add("decode", 1, "v1", datastore.RoleDeleting)

	policy, reason := f.policy("v1")
	assert.Nil(t, policy.group(f.group))
	assert.Equal(t, "RolloutComplete", reason)
}

func TestResolveRoleRolloutPolicyWaitsForUnknownRevertedRevision(t *testing.T) {
	// The full revert above, but the v2 ControllerRevision cannot be read, so
	// the v2 instances cannot be compared with the target.
	f := newRevertFixture(t, "v1", "v1", false)
	for _, roleName := range []string{"prefill", "decode"} {
		f.add(roleName, 0, "v1", datastore.RoleRunning)
		f.add(roleName, 1, "v1", datastore.RoleRunning)
		f.add(roleName, 2, "v2", datastore.RoleRunning)
		f.add(roleName, 3, "v2", datastore.RoleRunning)
	}
	revisions := f.c.kubeClientSet.AppsV1().ControllerRevisions(f.ms.Namespace)
	require.NoError(t, revisions.Delete(context.Background(), utils.GenerateControllerRevisionName(f.ms.Name, "v2"), metav1.DeleteOptions{}))

	ctx := f.c.withRevisionHistory(context.Background(), f.ms)
	policy, err := f.c.resolveRoleRolloutPolicy(ctx, f.ms, "v1")
	require.NoError(t, err)
	assert.Nil(t, policy.group(f.group), "unknown history is not known to be outdated")

	// No Role is deleted on unknown history, the group is not reported as
	// updated, and the reconcile returns the history error to retry.
	groups, err := f.c.store.GetServingGroupByModelServing(f.nsn)
	require.NoError(t, err)
	toDelete, hasOutdatedRoles, err := f.c.rolesToDeleteForRoleRollingUpdateInRound(ctx, f.ms, groups[0], policy.group(f.group))
	require.NoError(t, err)
	assert.Empty(t, toDelete)
	assert.True(t, hasOutdatedRoles)
	assert.ErrorContains(t, f.c.revisionHistory(ctx, f.ms).errors(), `revision "v2"`)

	// After the history is readable again, the retry coordinates the revert.
	recordTestRevision(t, f.c.kubeClientSet, f.byRevision["v2"], "v2")
	policy, _ = f.policy("v1")
	assert.NotNil(t, policy.group(f.group))
}

func TestResolveRoleRolloutPolicyCoordinatesPartialRevert(t *testing.T) {
	// v1 -> v2 stopped halfway, then prefill went back to v1 and decode moved
	// on to v3. Decode keeps one old instance for the v2 prefill instances.
	f := newRevertFixture(t, "v3", "v1", false)
	f.add("prefill", 0, "v1", datastore.RoleRunning)
	f.add("prefill", 1, "v1", datastore.RoleRunning)
	f.add("prefill", 2, "v2", datastore.RoleRunning)
	f.add("prefill", 3, "v2", datastore.RoleRunning)
	f.add("decode", 0, "v1", datastore.RoleRunning)
	f.add("decode", 1, "v3", datastore.RoleRunning)
	f.add("decode", 2, "v3", datastore.RoleRunning)
	f.add("decode", 3, "v3", datastore.RoleRunning)

	policy, _ := f.policy("v3")
	plan := policy.group(f.group)
	require.NotNil(t, plan)
	eligible, maxScaleDown := plan.constrainRoleDeletion("prefill", []datastore.Role{{Name: "prefill-3"}, {Name: "prefill-2"}}, 4)
	assert.Equal(t, 1, maxScaleDown, "prefill v2 instances must be replaced")
	if assert.NotEmpty(t, eligible) {
		assert.Equal(t, "prefill-3", eligible[0].Name)
	}
	assert.True(t, plan.roles["decode"].retainOldReplica)
}
