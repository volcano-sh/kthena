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
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	volcanoclient "volcano.sh/apis/pkg/client/clientset/versioned"

	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	metrics "github.com/volcano-sh/kthena/pkg/autoscaler/util"
	"github.com/volcano-sh/kthena/test/e2e/utils"
)

func TestModelServingHashIdentityAdmission(t *testing.T) {
	ctx, client, _ := setupControllerManagerE2ETest(t)
	servings := client.WorkloadV1alpha1().ModelServings(testNamespace)
	for _, tc := range []struct {
		name           string
		identity, want workload.ReplicaIdentity
		rejected       []string
	}{
		{"legacy", "", workload.ReplicaIdentityIndex, []string{`"Hash"`}},
		{"hash", workload.ReplicaIdentityHash, workload.ReplicaIdentityHash, []string{`"Index"`, "null", `""`, `"hash"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := createBasicModelServing("test-hash-identity-"+tc.name, 0, 1)
			ms.Spec.ReplicaIdentity = tc.identity
			created, err := servings.Create(ctx, ms, metav1.CreateOptions{})
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, servings.Delete(ctx, ms.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &created.UID}}))
			})
			require.Equal(t, tc.want, created.Spec.ReplicaIdentity)
			for _, value := range tc.rejected {
				patch := []byte(`{"spec":{"replicas":1,"replicaIdentity":` + value + `}}`)
				_, err := servings.Patch(ctx, ms.Name, types.MergePatchType, patch, metav1.PatchOptions{})
				require.ErrorContains(t, err, "replicaIdentity", "invalid transition to %s", value)
			}
			_, err = servings.Patch(ctx, ms.Name, types.MergePatchType, []byte(`{"spec":null}`), metav1.PatchOptions{})
			require.ErrorContains(t, err, "spec")
			current, err := servings.Get(ctx, ms.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, created.Generation, current.Generation)
			require.Equal(t, tc.want, current.Spec.ReplicaIdentity)
			require.Equal(t, int32(0), *current.Spec.Replicas)
		})
	}
}

// The two layouts have one entry Pod per rollout unit. A Pod UID therefore
// identifies one physical unit, including while it is terminating.
func newHashPool(name string, byRole bool, size int32) *workload.ModelServing {
	ms := createBasicModelServing(name, size, 1)
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	ms.Spec.SchedulerName = corev1.DefaultSchedulerName
	budget := workload.RollingUpdateConfiguration{
		MaxUnavailable: ptr.To(intstr.FromInt32(0)),
		MaxSurge:       ptr.To(intstr.FromInt32(1)),
	}
	if byRole {
		ms.Spec.Replicas = ptr.To(int32(1))
		ms.Spec.Template.Roles[0].Replicas = &size
		ms.Spec.Template.Roles[0].RollingUpdateConfiguration = budget
		ms.Spec.RolloutStrategy = &workload.RolloutStrategy{Type: workload.RoleRollingUpdate}
	} else {
		ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &budget
	}
	return ms
}

func waitHashAvailable(t *testing.T, ctx context.Context, client *clientset.Clientset, name string) *workload.ModelServing {
	t.Helper()
	var ms *workload.ModelServing
	err := wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		var err error
		ms, err = client.WorkloadV1alpha1().ModelServings(testNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return ms.Status.ObservedGeneration == ms.Generation &&
			ms.Status.Replicas == *ms.Spec.Replicas && ms.Status.AvailableReplicas == *ms.Spec.Replicas &&
			meta.IsStatusConditionTrue(ms.Status.Conditions, string(workload.ModelServingAvailable)), nil
	})
	require.NoError(t, err, "waiting for %s to converge, last object %+v", name, ms)
	require.Equal(t, workload.ReplicaIdentityHash, ms.Spec.ReplicaIdentity)
	return ms
}

// Watch before writing the spec so even short-lived extra starts are counted.
// At each change we enforce S=1 on all UIDs and U=0 on non-terminating Ready Pods.
func checkHashReplacements(t *testing.T, ctx context.Context, client *clientset.Clientset, kube *kubernetes.Clientset,
	ms *workload.ModelServing, image string, replacements int, mutate func(*workload.ModelServing),
) *workload.ModelServing {
	t.Helper()
	pods := kube.CoreV1().Pods(testNamespace)
	opts := metav1.ListOptions{LabelSelector: modelServingLabelSelector(ms.Name)}
	before, err := pods.List(ctx, opts)
	require.NoError(t, err)
	require.NotEmpty(t, before.ResourceVersion)
	size := int(*ms.Spec.Replicas * *ms.Spec.Template.Roles[0].Replicas)
	require.Len(t, before.Items, size)
	live := make(map[types.UID]*corev1.Pod)
	for i := range before.Items {
		pod := &before.Items[i]
		require.True(t, metav1.IsControlledBy(pod, ms))
		require.True(t, utils.IsPodReady(*pod))
		live[pod.UID] = pod
	}
	opts.ResourceVersion = before.ResourceVersion
	stream, err := pods.Watch(ctx, opts)
	require.NoError(t, err)
	defer stream.Stop()
	updateModelServingWithRetry(t, ctx, client, ms.Name, mutate)
	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	started := sets.New[types.UID]()
	var first types.UID
	retired := 0
	for retired < replacements {
		select {
		case <-deadline.C:
			t.Fatalf("%s started %d and retired %d, expected %d replacements", ms.Name, len(started), retired, replacements)
		case event, ok := <-stream.ResultChan():
			require.True(t, ok, "Pod watch ended during rollout")
			require.NotEqual(t, watch.Error, event.Type, "Pod watch error %v", event.Object)
			if event.Type == watch.Bookmark {
				continue
			}
			pod := event.Object.(*corev1.Pod)
			require.True(t, metav1.IsControlledBy(pod, ms))
			switch event.Type {
			case watch.Added:
				require.NotContains(t, live, pod.UID)
				require.Equal(t, image, pod.Spec.Containers[0].Image)
				if len(started) == 0 {
					first = pod.UID
				}
				started.Insert(pod.UID)
				require.LessOrEqual(t, len(started), replacements)
				live[pod.UID] = pod
			case watch.Modified:
				require.Contains(t, live, pod.UID)
				live[pod.UID] = pod
			case watch.Deleted:
				require.Contains(t, live, pod.UID)
				require.False(t, started.Has(pod.UID), "a newly started unit was retired")
				require.NotEqual(t, image, pod.Spec.Containers[0].Image, "wrong version retired")
				delete(live, pod.UID)
				retired++
			}
			ready := 0
			for _, p := range live {
				if utils.IsPodReady(*p) {
					ready++
				}
			}
			t.Logf("%s %s rv=%s uid=%s ready=%d physical=%d", ms.Name, event.Type, pod.ResourceVersion, pod.UID, ready, len(live))
			require.LessOrEqual(t, len(live), size+1)
			require.GreaterOrEqual(t, ready, size)
		}
	}
	require.Len(t, started, replacements)
	current := waitHashAvailable(t, ctx, client, ms.Name)
	require.Equal(t, ms.UID, current.UID)
	after, err := pods.List(ctx, metav1.ListOptions{LabelSelector: opts.LabelSelector})
	require.NoError(t, err)
	require.Len(t, after.Items, size)
	groups, instances := sets.New[string](), sets.New[string]()
	for _, pod := range after.Items {
		require.Contains(t, live, pod.UID)
		require.True(t, utils.IsPodReady(pod))
		require.Equal(t, live[pod.UID].Spec.Containers[0].Image, pod.Spec.Containers[0].Image)
		if started.Has(pod.UID) {
			require.Equal(t, image, pod.Spec.Containers[0].Image)
		}
		require.Empty(t, pod.Annotations[scheduling.KubeGroupNameAnnotationKey])
		require.Empty(t, pod.Annotations[surgeAnnotationKey])
		require.Equal(t, "0", pod.Labels[workload.RankLabelKey])
		group, instance := pod.Labels[workload.GroupInstanceIDLabelKey], pod.Labels[workload.RoleInstanceIDLabelKey]
		require.NotEmpty(t, group)
		require.NotEmpty(t, instance)
		groups.Insert(group)
		instances.Insert(instance)
		if ms.Spec.RolloutStrategy.Type == workload.RoleRollingUpdate {
			require.Equal(t, before.Items[0].Labels[workload.GroupInstanceIDLabelKey], group)
		}
	}
	require.Len(t, groups, int(*ms.Spec.Replicas))
	require.Len(t, instances, size)
	require.Contains(t, live, first)
	t.Logf("%s retained first replacement %s and all %d new UIDs", ms.Name, first, replacements)
	return current
}

func TestModelServingHashRollout(t *testing.T) {
	for _, layout := range []string{"group", "role"} {
		t.Run(layout, func(t *testing.T) {
			ctx, client, kube := setupControllerManagerE2ETest(t)
			ms := newHashPool("test-hash-surge-"+layout, layout == "role", 3)
			createAndWaitForModelServing(t, ctx, client, ms)
			initial := waitHashAvailable(t, ctx, client, ms.Name)
			require.NotEmpty(t, initial.Status.CurrentRevision)
			final := checkHashReplacements(t, ctx, client, kube, initial, nginxAlpineImage, 3, func(m *workload.ModelServing) {
				m.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = nginxAlpineImage
			})
			require.NotEqual(t, initial.Status.CurrentRevision, final.Status.CurrentRevision)
			require.Equal(t, final.Status.CurrentRevision, final.Status.UpdateRevision)
			require.Equal(t, *ms.Spec.Replicas, final.Status.UpdatedReplicas)

			raw, err := client.WorkloadV1alpha1().RESTClient().Get().Namespace(testNamespace).Resource("modelservings").Name(ms.Name).SubResource("scale").DoRaw(ctx)
			require.NoError(t, err)
			var scale autoscalingv1.Scale
			require.NoError(t, json.Unmarshal(raw, &scale))
			require.Equal(t, *ms.Spec.Replicas, scale.Status.Replicas)
			require.Contains(t, scale.Status.Selector, workload.ScaleRepresentativeLabelKey+"="+string(final.UID))
			selected, err := kube.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{LabelSelector: scale.Status.Selector})
			require.NoError(t, err)
			require.Len(t, selected.Items, int(scale.Status.Replicas))
			groups := sets.New[string]()
			for _, pod := range selected.Items {
				require.True(t, metav1.IsControlledBy(&pod, final))
				require.Equal(t, "0", pod.Labels[workload.RankLabelKey])
				groups.Insert(pod.Labels[workload.GroupInstanceIDLabelKey])
			}
			require.Len(t, groups, int(scale.Status.Replicas))
		})
	}
}

func TestModelServingHashPartitionRollback(t *testing.T) {
	for _, layout := range []string{"group", "role"} {
		t.Run(layout, func(t *testing.T) {
			ctx, client, kube := setupControllerManagerE2ETest(t)
			ms := newHashPool("test-hash-partition-"+layout, layout == "role", 5)
			createAndWaitForModelServing(t, ctx, client, ms)
			initial := waitHashAvailable(t, ctx, client, ms.Name)
			setPartition := func(m *workload.ModelServing, p int32) {
				partition := ptr.To(intstr.FromInt32(p))
				if layout == "role" {
					m.Spec.Template.Roles[0].Partition = partition
				} else {
					m.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = partition
				}
			}
			// Five A -> two A and three B -> three A and two B.
			forward := checkHashReplacements(t, ctx, client, kube, initial, nginxAlpineImage, 3, func(m *workload.ModelServing) {
				m.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = nginxAlpineImage
				setPartition(m, 2)
			})
			back := checkHashReplacements(t, ctx, client, kube, forward, nginxImage, 1, func(m *workload.ModelServing) {
				setPartition(m, 3)
			})
			require.NotEmpty(t, initial.Status.CurrentRevision)
			require.NotEqual(t, initial.Status.CurrentRevision, forward.Status.UpdateRevision)
			require.Equal(t, forward.Status.UpdateRevision, back.Status.UpdateRevision)
			for _, current := range []*workload.ModelServing{forward, back} {
				require.Equal(t, initial.Status.CurrentRevision, current.Status.CurrentRevision)
				condition := meta.FindStatusCondition(current.Status.Conditions, string(workload.ModelServingUpdateInProgress))
				require.NotNil(t, condition)
				require.Equal(t, metav1.ConditionFalse, condition.Status)
				require.Equal(t, "PartitionReached", condition.Reason)
				require.Equal(t, "PartitionReached", meta.FindStatusCondition(current.Status.Conditions, string(workload.ModelServingAvailable)).Reason)
			}
			if layout == "role" {
				require.Zero(t, back.Status.CurrentReplicas)
				require.Zero(t, back.Status.UpdatedReplicas)
			} else {
				require.Equal(t, int32(3), back.Status.CurrentReplicas)
				require.Equal(t, int32(2), back.Status.UpdatedReplicas)
			}
		})
	}
}

func TestModelServingHashLastPodLoss(t *testing.T) {
	for _, policy := range []workload.RecoveryPolicy{workload.NoneRestartPolicy, workload.RoleRecreate, workload.ServingGroupRecreate} {
		t.Run(string(policy), func(t *testing.T) {
			ctx, client, kube := setupControllerManagerE2ETest(t)
			ms := newHashPool("test-loss-"+strings.ToLower(string(policy)), false, 1)
			ms.Spec.RecoveryPolicy = policy
			createAndWaitForModelServing(t, ctx, client, ms)
			initial := waitHashAvailable(t, ctx, client, ms.Name)
			pods := kube.CoreV1().Pods(testNamespace)
			selector := metav1.ListOptions{LabelSelector: modelServingLabelSelector(ms.Name)}
			list, err := pods.List(ctx, selector)
			require.NoError(t, err)
			require.Len(t, list.Items, 1)
			old := list.Items[0]
			require.NoError(t, pods.Delete(ctx, old.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &old.UID}}))
			var next corev1.Pod
			require.Eventually(t, func() bool {
				live, err := pods.List(ctx, selector)
				if err != nil || len(live.Items) != 1 {
					return false
				}
				next = live.Items[0]
				return next.UID != old.UID && utils.IsPodReady(next) && next.Labels[workload.ScaleRepresentativeLabelKey] == string(initial.UID)
			}, 2*time.Minute, time.Second)
			require.True(t, metav1.IsControlledBy(&next, initial))
			for key, keep := range map[string]bool{
				workload.GroupInstanceIDLabelKey: policy != workload.ServingGroupRecreate,
				workload.RoleInstanceIDLabelKey:  policy == workload.NoneRestartPolicy,
			} {
				require.NotEmpty(t, next.Labels[key])
				require.Equal(t, keep, old.Labels[key] == next.Labels[key], "identity %s with policy %s", key, policy)
			}
			require.Equal(t, initial.Status.CurrentRevision, waitHashAvailable(t, ctx, client, ms.Name).Status.CurrentRevision)
		})
	}
}

func TestModelServingHashGangRecovery(t *testing.T) {
	for _, scheduler := range []string{"volcano", corev1.DefaultSchedulerName} {
		t.Run(scheduler, func(t *testing.T) {
			ctx, client, kube := setupControllerManagerE2ETest(t)
			cfg, err := utils.GetKubeConfig()
			require.NoError(t, err)
			vc, err := volcanoclient.NewForConfig(cfg)
			require.NoError(t, err)
			groups := vc.SchedulingV1beta1().PodGroups(testNamespace)
			pods := kube.CoreV1().Pods(testNamespace)
			ms := createBasicModelServing("test-hash-gang-"+scheduler, 1, 1, createRole("decode", 1, 1))
			ms.Spec.SchedulerName = scheduler
			ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
			ms.Spec.RecoveryPolicy = workload.NoneRestartPolicy
			if scheduler == "volcano" {
				ms.Spec.Template.GangPolicy = &workload.GangPolicy{MinRoleReplicas: map[string]int32{"decode": 1}}
			}
			createAndWaitForModelServing(t, ctx, client, ms)
			initial := waitHashAvailable(t, ctx, client, ms.Name)
			selector := metav1.ListOptions{LabelSelector: modelServingLabelSelector(ms.Name)}
			list, err := pods.List(ctx, selector)
			require.NoError(t, err)
			require.Len(t, list.Items, 2)
			entry, worker := list.Items[0], list.Items[1]
			if entry.Labels[workload.RankLabelKey] == "1" {
				entry, worker = worker, entry
			}
			require.Equal(t, "0", entry.Labels[workload.RankLabelKey])
			require.Equal(t, "1", worker.Labels[workload.RankLabelKey])
			groupName := entry.Labels[workload.GroupNameLabelKey]
			require.NotEmpty(t, groupName)
			require.NotEmpty(t, entry.Labels[workload.GroupInstanceIDLabelKey])
			require.NotEmpty(t, entry.Labels[workload.RoleInstanceIDLabelKey])
			for _, pod := range list.Items {
				require.True(t, metav1.IsControlledBy(&pod, initial))
				require.Equal(t, scheduler, pod.Spec.SchedulerName)
				require.Equal(t, groupName, pod.Labels[workload.GroupNameLabelKey])
				if scheduler == "volcano" {
					require.Equal(t, groupName, pod.Annotations[scheduling.KubeGroupNameAnnotationKey])
					require.Equal(t, pod.Labels[workload.RoleIDKey], pod.Annotations[batch.TaskSpecKey])
				}
			}

			checkPodGroup := func() types.UID {
				t.Helper()
				pgs, err := groups.List(ctx, selector)
				require.NoError(t, err)
				if scheduler == corev1.DefaultSchedulerName {
					require.Empty(t, pgs.Items)
					return ""
				}
				require.Len(t, pgs.Items, 1)
				pg := pgs.Items[0]
				require.True(t, metav1.IsControlledBy(&pg, initial))
				require.Equal(t, groupName, pg.Name)
				require.Equal(t, int32(2), pg.Spec.MinMember)
				return pg.UID
			}
			pgUID := checkPodGroup()
			require.NoError(t, pods.Delete(ctx, worker.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &worker.UID}}))
			require.Eventually(t, func() bool {
				repaired, err := pods.Get(ctx, worker.Name, metav1.GetOptions{})
				return err == nil && repaired.UID != worker.UID && utils.IsPodReady(*repaired) && metav1.IsControlledBy(repaired, initial) &&
					repaired.Labels[workload.RankLabelKey] == "1" && repaired.Labels[workload.GroupInstanceIDLabelKey] == entry.Labels[workload.GroupInstanceIDLabelKey] &&
					repaired.Labels[workload.RoleInstanceIDLabelKey] == entry.Labels[workload.RoleInstanceIDLabelKey]
			}, 2*time.Minute, time.Second, "missing rank should be refilled under its existing identity")
			survivor, err := pods.Get(ctx, entry.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, entry.UID, survivor.UID)
			require.True(t, utils.IsPodReady(*survivor))
			require.Equal(t, pgUID, checkPodGroup())

			updateModelServingWithRetry(t, ctx, client, ms.Name, func(m *workload.ModelServing) {
				m.Spec.Replicas = ptr.To(int32(0))
			})
			empty := waitHashAvailable(t, ctx, client, ms.Name)
			require.Equal(t, initial.Status.CurrentRevision, empty.Status.CurrentRevision)
			require.Equal(t, "ScaledToZero", meta.FindStatusCondition(empty.Status.Conditions, string(workload.ModelServingAvailable)).Reason)
			waitForPodsGone(t, ctx, kube, selector.LabelSelector, time.Minute)
			require.Eventually(t, func() bool {
				pgs, err := groups.List(ctx, selector)
				return err == nil && len(pgs.Items) == 0
			}, time.Minute, time.Second, "scaling to zero must remove the PodGroup")
		})
	}
}

// A fully updated decode Role should keep B as its baseline while prefill
// is still split between A and B. Expand while publishing C to make that
// distinction visible both in the existing group and in a newly created one.
func TestModelServingHashIndependentRolePromotion(t *testing.T) {
	ctx, client, kube := setupControllerManagerE2ETest(t)
	ms := newHashPool("test-hash-role-promotion", true, 2)
	decode := ms.Spec.Template.Roles[0].DeepCopy()
	decode.Name = "decode"
	decode.Replicas = ptr.To(int32(1))
	ms.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt32(1))
	ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, *decode)
	createAndWaitForModelServing(t, ctx, client, ms)
	initial := waitHashAvailable(t, ctx, client, ms.Name)
	require.NotEmpty(t, initial.Status.CurrentRevision)

	updateModelServingWithRetry(t, ctx, client, ms.Name, func(m *workload.ModelServing) {
		for i := range m.Spec.Template.Roles {
			m.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = nginxAlpineImage
		}
	})
	partial := waitHashAvailable(t, ctx, client, ms.Name)
	require.Equal(t, initial.Status.CurrentRevision, partial.Status.CurrentRevision)
	require.NotEmpty(t, partial.Status.UpdateRevision)
	require.NotEqual(t, partial.Status.CurrentRevision, partial.Status.UpdateRevision)
	require.Equal(t, partial.Status.UpdateRevision, partial.Status.RoleCurrentRevisions["decode"])
	opts := metav1.ListOptions{LabelSelector: modelServingLabelSelector(ms.Name)}
	before, err := kube.CoreV1().Pods(testNamespace).List(ctx, opts)
	require.NoError(t, err)
	require.Len(t, before.Items, 3)

	updateModelServingWithRetry(t, ctx, client, ms.Name, func(m *workload.ModelServing) {
		m.Spec.Replicas = ptr.To(int32(2))
		for i := range m.Spec.Template.Roles {
			role := &m.Spec.Template.Roles[i]
			if role.Name == "decode" {
				role.Partition = ptr.To(intstr.FromInt32(1))
				role.EntryTemplate.Spec.Containers[0].Image = nginxImage
				role.EntryTemplate.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODEL_VERSION", Value: "C"}}
			}
		}
	})
	expanded := waitHashAvailable(t, ctx, client, ms.Name)
	require.NotEqual(t, partial.Status.UpdateRevision, expanded.Status.UpdateRevision)
	require.Equal(t, initial.Status.CurrentRevision, expanded.Status.CurrentRevision)
	require.Equal(t, partial.Status.UpdateRevision, expanded.Status.RoleCurrentRevisions["decode"])
	after, err := kube.CoreV1().Pods(testNamespace).List(ctx, opts)
	require.NoError(t, err)
	require.Len(t, after.Items, 6)
	ids := sets.New[types.UID]()
	images := map[string][]string{}
	for _, pod := range after.Items {
		require.True(t, metav1.IsControlledBy(&pod, expanded))
		require.True(t, utils.IsPodReady(pod))
		ids.Insert(pod.UID)
		group := pod.Labels[workload.GroupInstanceIDLabelKey]
		require.NotEmpty(t, group)
		images[group] = append(images[group], pod.Labels[workload.RoleLabelKey]+"/"+pod.Spec.Containers[0].Image)
	}
	for _, pod := range before.Items {
		require.Contains(t, ids, pod.UID, "the existing group already matched both Role quotas")
	}
	require.Len(t, images, 2)
	for group, actual := range images {
		require.ElementsMatch(t, []string{"prefill/" + nginxImage, "prefill/" + nginxAlpineImage, "decode/" + nginxAlpineImage}, actual, "group %s", group)
	}
}

// A percentage that rounds to zero after a scale-subresource update only
// blocks rollout. ModelBooster must never see a transient loss of Available.
func TestModelServingHashScaleWithZeroRolloutBudget(t *testing.T) {
	ctx, client, kube := setupControllerManagerE2ETest(t)
	ms := newHashPool("test-hash-scale-budget", false, 4)
	ms.Spec.RolloutStrategy.RollingUpdateConfiguration = &workload.RollingUpdateConfiguration{
		MaxUnavailable: ptr.To(intstr.FromString("25%")), MaxSurge: ptr.To(intstr.FromInt32(0)),
	}
	createAndWaitForModelServing(t, ctx, client, ms)
	original := waitHashAvailable(t, ctx, client, ms.Name)
	servings := client.WorkloadV1alpha1().ModelServings(testNamespace)
	invalid := original.DeepCopy()
	invalid.Spec.Replicas = ptr.To(int32(3))
	_, err := servings.Update(ctx, invalid, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
	require.ErrorContains(t, err, "cannot both resolve to 0")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	events, err := servings.Watch(ctx, metav1.ListOptions{
		FieldSelector:   fields.OneTermEqualSelector("metadata.name", ms.Name).String(),
		ResourceVersion: original.ResourceVersion,
	})
	require.NoError(t, err)
	defer events.Stop()
	payload, err := json.Marshal(map[string]any{"spec": autoscalingv1.ScaleSpec{Replicas: 3}})
	require.NoError(t, err)
	_, err = client.WorkloadV1alpha1().RESTClient().Patch(types.MergePatchType).Namespace(testNamespace).
		Resource("modelservings").Name(ms.Name).SubResource("scale").Body(payload).DoRaw(ctx)
	require.NoError(t, err)
	for {
		select {
		case <-ctx.Done():
			t.Fatal("scale did not converge")
		case event, open := <-events.ResultChan():
			require.True(t, open, "watch closed before convergence")
			if event.Type == watch.Bookmark {
				continue
			}
			require.Equal(t, watch.Modified, event.Type)
			current := event.Object.(*workload.ModelServing)
			require.Equal(t, original.UID, current.UID)
			require.True(t, meta.IsStatusConditionTrue(current.Status.Conditions, string(workload.ModelServingAvailable)), "%+v", current.Status)
			require.NotContains(t, current.Annotations, "modelserving.volcano.sh/settled-quotas")
			if current.Generation <= original.Generation || current.Status.ObservedGeneration != current.Generation || current.Status.Replicas != 3 {
				continue
			}
			require.Equal(t, int32(3), current.Status.AvailableReplicas)
			require.Equal(t, original.Status.CurrentRevision, current.Status.CurrentRevision)
			pods, err := kube.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{LabelSelector: modelServingLabelSelector(ms.Name)})
			require.NoError(t, err)
			require.Len(t, pods.Items, 3)
			return
		}
	}
}

func TestModelServingHashDormantRoleWakeup(t *testing.T) {
	for _, byRole := range []bool{false, true} {
		name := "test-hash-wake-sg"
		if byRole {
			name = "test-hash-wake-role"
		}
		t.Run(name, func(t *testing.T) {
			ctx, client, kube := setupControllerManagerE2ETest(t)
			ms := newHashPool(name, byRole, 1)
			dormant := ms.Spec.Template.Roles[0].DeepCopy()
			dormant.Name, dormant.Replicas = "decode", ptr.To(int32(0))
			ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, *dormant)
			createAndWaitForModelServing(t, ctx, client, ms)
			initial := waitHashAvailable(t, ctx, client, name)
			require.NotEmpty(t, initial.Status.CurrentRevision)
			pods := kube.CoreV1().Pods(testNamespace)
			selector := metav1.ListOptions{LabelSelector: modelServingLabelSelector(name)}
			list, err := pods.List(ctx, selector)
			require.NoError(t, err)
			require.Len(t, list.Items, 1)
			updateModelServingWithRetry(t, ctx, client, name, func(ms *workload.ModelServing) {
				ms.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = nginxAlpineImage
			})
			promoted := waitHashAvailable(t, ctx, client, name)
			require.NotEqual(t, initial.Status.CurrentRevision, promoted.Status.CurrentRevision)
			require.Equal(t, promoted.Status.UpdateRevision, promoted.Status.CurrentRevision)
			updateModelServingWithRetry(t, ctx, client, name, func(ms *workload.ModelServing) {
				ms.Spec.Template.Roles[1].Replicas = ptr.To(int32(1))
				if byRole {
					ms.Spec.Template.Roles[1].Partition = ptr.To(intstr.FromInt32(1))
				} else {
					ms.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt32(1))
				}
			})
			awake := waitHashAvailable(t, ctx, client, name)
			require.Equal(t, promoted.Status.CurrentRevision, awake.Status.CurrentRevision)
			after, err := pods.List(ctx, selector)
			require.NoError(t, err)
			require.Len(t, after.Items, 2)
			for _, pod := range after.Items {
				require.True(t, utils.IsPodReady(pod))
				if pod.Labels[workload.RoleLabelKey] == "decode" {
					require.Equal(t, nginxAlpineImage, pod.Spec.Containers[0].Image)
				} else {
					require.Equal(t, list.Items[0].UID, pod.UID)
				}
			}
		})
	}
}

// Use the real Pod objects through the built-in collector's lister API.
// External /scale users should see one representative per group. The
// built-in collector needs all entries that match the user's selector.
func TestModelServingHashMetricSelectors(t *testing.T) {
	ctx, client, kube := setupControllerManagerE2ETest(t)
	ms := newHashPool("test-hash-samples", false, 2)
	ms.Spec.Template.Roles[0].Replicas = ptr.To(int32(2))
	decode := ms.Spec.Template.Roles[0].DeepCopy()
	decode.Name = "decode"
	decode.Replicas = ptr.To(int32(1))
	ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, *decode)
	createAndWaitForModelServing(t, ctx, client, ms)
	ready := waitHashAvailable(t, ctx, client, ms.Name)
	raw, err := client.WorkloadV1alpha1().RESTClient().Get().Namespace(testNamespace).Resource("modelservings").Name(ms.Name).SubResource("scale").DoRaw(ctx)
	require.NoError(t, err)
	var scale autoscalingv1.Scale
	require.NoError(t, json.Unmarshal(raw, &scale))
	require.Contains(t, scale.Status.Selector, workload.ScaleRepresentativeLabelKey+"="+string(ready.UID))
	pods := kube.CoreV1().Pods(testNamespace)
	samples, err := pods.List(ctx, metav1.ListOptions{LabelSelector: scale.Status.Selector})
	require.NoError(t, err)
	require.Len(t, samples.Items, 2)
	require.NotEqual(t, samples.Items[0].Labels[workload.GroupInstanceIDLabelKey], samples.Items[1].Labels[workload.GroupInstanceIDLabelKey])
	live, err := pods.List(ctx, metav1.ListOptions{LabelSelector: modelServingLabelSelector(ms.Name)})
	require.NoError(t, err)
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for i := range live.Items {
		require.NoError(t, index.Add(&live.Items[i]))
	}
	target := &workload.Target{TargetRef: corev1.ObjectReference{Name: ms.Name, Kind: workload.ModelServingKind.Kind}}
	lister := corelisters.NewPodLister(index)
	all, err := metrics.GetMetricPods(lister, testNamespace, target, nil)
	require.NoError(t, err)
	require.Len(t, all, 6)
	source := &workload.PodMetricSource{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{workload.RoleLabelKey: "prefill"}}}
	filtered, err := metrics.GetMetricPods(lister, testNamespace, target, source)
	require.NoError(t, err)
	require.Len(t, filtered, 4)
	for _, pod := range filtered {
		require.Equal(t, "prefill", pod.Labels[workload.RoleLabelKey])
		require.Equal(t, "true", pod.Labels[workload.EntryLabelKey])
	}
}
