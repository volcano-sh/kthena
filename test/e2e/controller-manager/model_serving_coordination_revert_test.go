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

package controller_manager

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	controllerutils "github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
	"github.com/volcano-sh/kthena/test/e2e/utils"
)

const revertReplicas = 4

// TestModelServingCoordinatedFullRevert reverts a half-finished rollout to the
// completed revision. The B instances must still be replaced within maxSkew.
func TestModelServingCoordinatedFullRevert(t *testing.T) {
	r := newCoordinatedRevertE2E(t, "test-coordinated-full-revert")
	completed := r.revision
	r.stopMidRollout()
	r.apply("A", "A")
	require.Equal(t, completed, r.revision, "the revert must target the completed revision")

	// maxSkew 25% admits one more A start per Role. Without coordination,
	// maxUnavailable 4 replaces every B instance at once.
	r.hold("revert replaces one B instance per Role at a time", func(s *revertSnapshot) bool {
		condition := apimeta.FindStatusCondition(s.ms.Status.Conditions, string(workload.ModelServingCoordinatedRoleRolloutBlocked))
		return r.has(s, "prefill", 3, 1, 2) && r.has(s, "decode", 3, 1, 2) &&
			condition != nil && condition.Reason != "RolloutComplete"
	})
	r.converge()
}

// TestModelServingCoordinatedPartialRevert reverts prefill to the completed
// template while decode moves on. The B prefill instances must still be
// replaced, so the rollout can complete.
func TestModelServingCoordinatedPartialRevert(t *testing.T) {
	r := newCoordinatedRevertE2E(t, "test-coordinated-partial-revert")
	r.stopMidRollout()
	r.apply("A", "C")
	r.converge()
}

// coordinatedRevertE2E runs entry-only prefill and decode Roles whose readiness
// the test releases, so each checkpoint is exact.
type coordinatedRevertE2E struct {
	*coordinatedE2E
	target map[string]string
}

type revertSnapshot struct {
	ms          *workload.ModelServing
	pods        map[string]map[string]int // Role -> version -> non-terminating Pods
	ready       map[string]map[string]int
	targets     []corev1.Pod
	terminating int
}

func newCoordinatedRevertE2E(t *testing.T, name string) *coordinatedRevertE2E {
	t.Helper()
	ctx, client, kube := setupControllerManagerE2ETest(t)
	ms := createBasicModelServing(name, 1, 0, createRole("prefill", revertReplicas, 0), createRole("decode", revertReplicas, 0))
	ms.Spec.SchedulerName = "volcano"
	ms.Spec.RecoveryPolicy = workload.NoneRestartPolicy
	ms.Spec.RolloutStrategy = &workload.RolloutStrategy{
		Type: workload.RoleRollingUpdate,
		RoleCoordination: &workload.RoleCoordination{
			MaxSkew:      ptr.To(intstr.FromString("25%")),
			Dependencies: []workload.RoleRolloutDependency{{Role: "prefill", DependsOn: []string{"decode"}}},
		},
	}
	for i := range ms.Spec.Template.Roles {
		role := &ms.Spec.Template.Roles[i]
		role.MaxUnavailable = ptr.To(intstr.FromInt32(revertReplicas))
		role.MaxSurge = ptr.To(intstr.FromInt(0))
		role.WorkerTemplate = nil
		spec := &role.EntryTemplate.Spec
		spec.TerminationGracePeriodSeconds = ptr.To(int64(1))
		spec.Containers[0].Env = []corev1.EnvVar{{Name: "ROLLOUT_VERSION", Value: "A"}}
		spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: coordinationReadyGate}}
	}
	created, err := client.WorkloadV1alpha1().ModelServings(testNamespace).Create(ctx, ms, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		err := client.WorkloadV1alpha1().ModelServings(testNamespace).Delete(context.Background(), name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Logf("Failed to delete ModelServing %s during cleanup: %v", name, err)
		}
	})
	r := &coordinatedRevertE2E{
		coordinatedE2E: &coordinatedE2E{t: t, ctx: ctx, client: client, kube: kube, ms: created,
			revision: controllerutils.ModelServingRevision(created)},
		target: map[string]string{"prefill": "A", "decode": "A"},
	}
	r.converge()
	return r
}

// stopMidRollout moves both Roles from A to B and stops with two B instances
// per Role, one Ready and one not.
func (r *coordinatedRevertE2E) stopMidRollout() {
	r.t.Helper()
	r.apply("B", "B")
	r.wait("decode starts B first", func(s *revertSnapshot) bool {
		return r.has(s, "prefill", 0, 4, 0) && r.has(s, "decode", 1, 3, 0)
	})
	r.release()
	r.wait("prefill starts B once a B decode is Ready", func(s *revertSnapshot) bool {
		return r.has(s, "prefill", 1, 3, 0) && r.has(s, "decode", 1, 3, 1)
	})
	r.release()
	r.wait("each Role starts a second B instance", func(s *revertSnapshot) bool {
		return r.has(s, "prefill", 2, 2, 1) && r.has(s, "decode", 2, 2, 1)
	})
}

func (r *coordinatedRevertE2E) apply(prefill, decode string) {
	r.t.Helper()
	r.target = map[string]string{"prefill": prefill, "decode": decode}
	updateModelServingWithRetry(r.t, r.ctx, r.client, r.ms.Name, func(ms *workload.ModelServing) {
		for i := range ms.Spec.Template.Roles {
			role := &ms.Spec.Template.Roles[i]
			role.EntryTemplate.Spec.Containers[0].Env[0].Value = r.target[role.Name]
		}
		r.revision = controllerutils.ModelServingRevision(ms)
	})
}

// The status is read before the Pods, so a completed status is never paired
// with an older Pod list.
func (r *coordinatedRevertE2E) snapshot() (*revertSnapshot, error) {
	ms, err := r.client.WorkloadV1alpha1().ModelServings(testNamespace).Get(r.ctx, r.ms.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	pods, err := r.pods()
	if err != nil {
		return nil, err
	}
	s := &revertSnapshot{ms: ms, pods: map[string]map[string]int{}, ready: map[string]map[string]int{}}
	for _, pod := range pods {
		if !controllerutils.IsOwnedByModelServingWithUID(&pod, r.ms.UID) {
			continue
		}
		if pod.DeletionTimestamp != nil {
			s.terminating++
			continue
		}
		role, version := pod.Labels[workload.RoleLabelKey], ""
		for _, env := range pod.Spec.Containers[0].Env {
			if env.Name == "ROLLOUT_VERSION" {
				version = env.Value
			}
		}
		if s.pods[role] == nil {
			s.pods[role], s.ready[role] = map[string]int{}, map[string]int{}
		}
		s.pods[role][version]++
		if utils.IsPodReady(pod) {
			s.ready[role][version]++
		}
		if version == r.target[role] {
			s.targets = append(s.targets, pod)
		}
	}
	return s, nil
}

// has reports whether a Role has the given number of target and old Pods and
// of Ready target Pods, with no Pod terminating.
func (r *coordinatedRevertE2E) has(s *revertSnapshot, role string, target, old, ready int) bool {
	version, others := r.target[role], 0
	for v, n := range s.pods[role] {
		if v != version {
			others += n
		}
	}
	return s.terminating == 0 && s.pods[role][version] == target && others == old && s.ready[role][version] == ready
}

// release makes every target Pod Ready.
func (r *coordinatedRevertE2E) release() {
	r.t.Helper()
	s, err := r.snapshot()
	require.NoError(r.t, err)
	for _, pod := range s.targets {
		require.NoError(r.t, r.releasePod(pod), "Release readiness for %s", pod.Name)
	}
}

func (r *coordinatedRevertE2E) wait(message string, check func(*revertSnapshot) bool) {
	r.t.Helper()
	require.Eventually(r.t, func() bool {
		s, err := r.snapshot()
		return err == nil && check(s)
	}, 3*time.Minute, time.Second, message)
	r.t.Logf("Reached: %s", message)
}

// hold waits for a state and checks that two later reconciles keep it.
func (r *coordinatedRevertE2E) hold(message string, check func(*revertSnapshot) bool) {
	r.t.Helper()
	r.wait(message, check)
	for range 2 {
		var generation int64
		updateModelServingWithRetry(r.t, r.ctx, r.client, r.ms.Name, func(ms *workload.ModelServing) {
			ms.Spec.RevisionHistoryLimit = ptr.To(ptr.Deref(ms.Spec.RevisionHistoryLimit, 10) + 1)
			generation = ms.Generation + 1
		})
		err := wait.PollUntilContextTimeout(r.ctx, time.Second, time.Minute, true, func(context.Context) (bool, error) {
			s, err := r.snapshot()
			if err != nil {
				return false, err
			}
			if !check(s) {
				return false, fmt.Errorf("%s: Pods %v, Ready %v, terminating %d", message, s.pods, s.ready, s.terminating)
			}
			return s.ms.Status.ObservedGeneration >= generation, nil
		})
		require.NoError(r.t, err, message)
	}
	require.Never(r.t, func() bool {
		s, err := r.snapshot()
		return err != nil || !check(s)
	}, 10*time.Second, time.Second, message)
}

// converge releases target Pods until every Role runs only its target version
// and the status reports the rollout as complete.
func (r *coordinatedRevertE2E) converge() {
	r.t.Helper()
	err := wait.PollUntilContextTimeout(r.ctx, time.Second, 3*time.Minute, true, func(context.Context) (bool, error) {
		s, err := r.snapshot()
		if err != nil {
			return false, nil
		}
		for _, pod := range s.targets {
			if err := r.releasePod(pod); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
		}
		condition := apimeta.FindStatusCondition(s.ms.Status.Conditions, string(workload.ModelServingCoordinatedRoleRolloutBlocked))
		return r.has(s, "prefill", revertReplicas, 0, revertReplicas) && r.has(s, "decode", revertReplicas, 0, revertReplicas) &&
			s.ms.Status.ObservedGeneration == s.ms.Generation && s.ms.Status.CurrentRevision == r.revision &&
			s.ms.Status.UpdateRevision == r.revision && condition != nil && condition.Reason == "RolloutComplete", nil
	})
	require.NoError(r.t, err, "Roles must converge on %v", r.target)
	r.t.Logf("Converged on %v", r.target)
}
