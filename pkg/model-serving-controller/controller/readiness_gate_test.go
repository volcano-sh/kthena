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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func newReadinessGateTestModelServing(name string, roleReplicas, workerReplicas int32) *workloadv1alpha1.ModelServing {
	podSpec := corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyAlways,
		Containers: []corev1.Container{{
			Name:  "engine",
			Image: "img:v1",
		}},
	}
	role := workloadv1alpha1.Role{
		Name:           "prefill",
		Replicas:       ptr.To(roleReplicas),
		EntryTemplate:  workloadv1alpha1.PodTemplateSpec{Spec: *podSpec.DeepCopy()},
		WorkerReplicas: workerReplicas,
	}
	if workerReplicas > 0 {
		role.WorkerTemplate = &workloadv1alpha1.PodTemplateSpec{Spec: *podSpec.DeepCopy()}
	}
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      name,
			UID:       types.UID(name + "-uid"),
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:       ptr.To[int32](1),
			RecoveryPolicy: workloadv1alpha1.RoleRecreate,
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{role},
			},
		},
	}
}

func seedRolePodsForReadinessGate(
	t *testing.T,
	c *ModelServingController,
	ms *workloadv1alpha1.ModelServing,
	groupName string,
	roleOrdinal int,
	revision string,
) (*corev1.Pod, []*corev1.Pod) {
	t.Helper()
	role := ms.Spec.Template.Roles[0]
	roleID := utils.GenerateRoleID(role.Name, roleOrdinal)
	hash := utils.CalRoleTemplateHash(role)

	entry := utils.GenerateEntryPod(role, ms, groupName, roleID, revision, hash)
	entry.UID = types.UID(entry.Name + "-uid")
	entry.Status.Phase = corev1.PodPending
	createdEntry, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), entry, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(createdEntry))

	workers := make([]*corev1.Pod, 0, role.WorkerReplicas)
	for i := 1; i <= int(role.WorkerReplicas); i++ {
		worker := utils.GenerateWorkerPod(role, ms, groupName, roleID, i, revision, hash)
		worker.UID = types.UID(worker.Name + "-uid")
		worker.Status.Phase = corev1.PodPending
		createdWorker, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), worker, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(createdWorker))
		workers = append(workers, createdWorker)
	}
	return createdEntry, workers
}

func refreshPodInCache(t *testing.T, c *ModelServingController, namespace, name string) *corev1.Pod {
	t.Helper()
	pod, err := c.kubeClientSet.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Update(pod))
	return pod
}

func countPodStatusPatches(client *kubefake.Clientset, podName string) int {
	count := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "patch" && action.GetResource().Resource == "pods" && action.GetSubresource() == "status" {
			if patchAction, ok := action.(interface{ GetName() string }); ok && patchAction.GetName() == podName {
				count++
			}
		}
	}
	return count
}

func assertReadinessGateQueued(t *testing.T, c *ModelServingController, key string) {
	t.Helper()
	require.Equal(t, 1, c.readinessGateQueue.Len())
	item, _ := c.readinessGateQueue.Get()
	c.readinessGateQueue.Done(item)
	require.Equal(t, key, item)
}

func TestEntryReadinessGateLifecycleAndConditionPreservation(t *testing.T) {
	ms := newReadinessGateTestModelServing("gate-lifecycle", 1, 2)
	revision := utils.ModelServingRevision(ms)
	c := newRevisionTestController(t, ms)
	client := c.kubeClientSet.(*kubefake.Clientset)

	group := utils.GenerateServingGroupName(ms.Name, 0)
	entry, workers := seedRolePodsForReadinessGate(t, c, ms, group, 0, revision)
	entryKey := namespacedKey(ms.Namespace, entry.Name)
	require.True(t, utils.HasReadinessGate(entry, workloadv1alpha1.RoleReadyConditionType))
	for _, w := range workers {
		require.False(t, utils.HasReadinessGate(w, workloadv1alpha1.RoleReadyConditionType))
	}

	ctx := c.withRevisionHistory(context.Background(), ms)

	// 1. Entry Pending and workers Pending: no redundant status patch yet.
	client.ClearActions()
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	require.Zero(t, countPodStatusPatches(client, entry.Name))

	// 2. Entry enters Running with kubelet-owned conditions before workers are ready.
	entry = entry.DeepCopy()
	entry.Status.Phase = corev1.PodRunning
	entry.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
		{Type: corev1.PodInitialized, Status: corev1.ConditionTrue},
		{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
		{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ReadinessGatesNotReady"},
	}
	_, err := client.CoreV1().Pods(ms.Namespace).UpdateStatus(ctx, entry, metav1.UpdateOptions{})
	require.NoError(t, err)
	entry = refreshPodInCache(t, c, ms.Namespace, entry.Name)

	client.ClearActions()
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	require.Equal(t, 1, countPodStatusPatches(client, entry.Name))

	entry = refreshPodInCache(t, c, ms.Namespace, entry.Name)
	cond := utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType)
	require.NotNil(t, cond)
	require.Equal(t, corev1.ConditionFalse, cond.Status)
	require.Equal(t, roleReadyReasonWorkersNotReady, cond.Reason)
	require.Contains(t, cond.Message, "0/2")
	// StrategicMergePatch must preserve kubelet-owned conditions.
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry.Status, corev1.PodScheduled).Status)
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry.Status, corev1.PodInitialized).Status)
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry.Status, corev1.ContainersReady).Status)
	require.Equal(t, corev1.ConditionFalse, utils.GetPodCondition(&entry.Status, corev1.PodReady).Status)

	// 3. Only worker-1 becomes Ready: entry gate remains False with zero extra patches.
	w1 := workers[0].DeepCopy()
	w1.Status.Phase = corev1.PodRunning
	w1.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err = client.CoreV1().Pods(ms.Namespace).UpdateStatus(ctx, w1, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshPodInCache(t, c, ms.Namespace, w1.Name)

	client.ClearActions()
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	require.Zero(t, countPodStatusPatches(client, entry.Name))
	cond = utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType)
	require.Equal(t, corev1.ConditionFalse, cond.Status)

	// 4. Worker-2 becomes Ready: all workers ready -> entry gate flips to True.
	w2 := workers[1].DeepCopy()
	w2.Status.Phase = corev1.PodRunning
	w2.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err = client.CoreV1().Pods(ms.Namespace).UpdateStatus(ctx, w2, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshPodInCache(t, c, ms.Namespace, w2.Name)

	client.ClearActions()
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	require.Equal(t, 1, countPodStatusPatches(client, entry.Name))

	entry = refreshPodInCache(t, c, ms.Namespace, entry.Name)
	cond = utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType)
	require.NotNil(t, cond)
	require.Equal(t, corev1.ConditionTrue, cond.Status)
	require.Equal(t, roleReadyReasonWorkersReady, cond.Reason)
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry.Status, corev1.ContainersReady).Status)

	// 5. Repeated reconcile is idempotent (zero patches).
	client.ClearActions()
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	require.Zero(t, countPodStatusPatches(client, entry.Name))

	// 6. Worker-2 readiness probe fails -> entry gate immediately flips back to False.
	w2 = refreshPodInCache(t, c, ms.Namespace, w2.Name).DeepCopy()
	w2.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	_, err = client.CoreV1().Pods(ms.Namespace).UpdateStatus(ctx, w2, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshPodInCache(t, c, ms.Namespace, w2.Name)

	client.ClearActions()
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	require.Equal(t, 1, countPodStatusPatches(client, entry.Name))
	entry = refreshPodInCache(t, c, ms.Namespace, entry.Name)
	cond = utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType)
	require.Equal(t, corev1.ConditionFalse, cond.Status)
	require.Contains(t, cond.Message, "1/2")

	// 7. Worker-2 recovers -> entry gate flips back to True.
	w2 = w2.DeepCopy()
	w2.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err = client.CoreV1().Pods(ms.Namespace).UpdateStatus(ctx, w2, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshPodInCache(t, c, ms.Namespace, w2.Name)

	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	entry = refreshPodInCache(t, c, ms.Namespace, entry.Name)
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType).Status)

	// 8. Worker-1 enters Terminating -> entry gate flips to False even before Pod deletion completes.
	now := metav1.Now()
	w1 = refreshPodInCache(t, c, ms.Namespace, w1.Name).DeepCopy()
	w1.DeletionTimestamp = &now
	require.NoError(t, c.podsInformer.GetIndexer().Update(w1))

	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	entry = refreshPodInCache(t, c, ms.Namespace, entry.Name)
	require.Equal(t, corev1.ConditionFalse, utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType).Status)

	// 9. Worker-1 deleted from cache -> entry gate stays False.
	require.NoError(t, c.podsInformer.GetIndexer().Delete(w1))
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	entry = refreshPodInCache(t, c, ms.Namespace, entry.Name)
	require.Equal(t, corev1.ConditionFalse, utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType).Status)
}

func TestEntryReadinessGateIsolatesRoleInstancesAndSkipsLegacyPods(t *testing.T) {
	ms := newReadinessGateTestModelServing("gate-isolation", 2, 1)
	revision := utils.ModelServingRevision(ms)
	c := newRevisionTestController(t, ms)
	client := c.kubeClientSet.(*kubefake.Clientset)

	group := utils.GenerateServingGroupName(ms.Name, 0)
	entry0, workers0 := seedRolePodsForReadinessGate(t, c, ms, group, 0, revision)
	entry1, workers1 := seedRolePodsForReadinessGate(t, c, ms, group, 1, revision)

	// Make role instance 0 ready, and role instance 1 unready.
	for _, pod := range []*corev1.Pod{entry0, workers0[0]} {
		p := pod.DeepCopy()
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		_, err := client.CoreV1().Pods(ms.Namespace).UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
		require.NoError(t, err)
		refreshPodInCache(t, c, ms.Namespace, p.Name)
	}
	e1 := entry1.DeepCopy()
	e1.Status.Phase = corev1.PodRunning
	_, err := client.CoreV1().Pods(ms.Namespace).UpdateStatus(context.Background(), e1, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshPodInCache(t, c, ms.Namespace, e1.Name)
	_ = workers1

	// Also add a legacy entry Pod without the readiness gate in spec (pre-upgrade pod).
	legacyEntry := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, group, "prefill-2", revision, utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0]))
	legacyEntry.UID = "legacy-entry-uid"
	legacyEntry.Spec.ReadinessGates = nil
	legacyEntry.Status.Phase = corev1.PodRunning
	_, err = client.CoreV1().Pods(ms.Namespace).Create(context.Background(), legacyEntry, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(legacyEntry))

	ctx := c.withRevisionHistory(context.Background(), ms)
	client.ClearActions()
	for _, entry := range []*corev1.Pod{entry0, entry1, legacyEntry} {
		require.NoError(t, c.syncEntryReadinessGate(ctx, namespacedKey(ms.Namespace, entry.Name)))
	}

	entry0 = refreshPodInCache(t, c, ms.Namespace, entry0.Name)
	entry1 = refreshPodInCache(t, c, ms.Namespace, entry1.Name)
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry0.Status, workloadv1alpha1.RoleReadyConditionType).Status)
	require.Equal(t, corev1.ConditionFalse, utils.GetPodCondition(&entry1.Status, workloadv1alpha1.RoleReadyConditionType).Status)
	require.Zero(t, countPodStatusPatches(client, legacyEntry.Name), "legacy entry pods without the gate must not be patched")
}

// The gate reads only the workers' Ready condition. A worker that restarts on
// another image and revision while it stays Ready keeps the gate True.
func TestEntryReadinessGateFollowsWorkerReadyOnly(t *testing.T) {
	ms := newReadinessGateTestModelServing("gate-ready-only", 1, 1)
	revision := utils.ModelServingRevision(ms)
	c := newRevisionTestController(t, ms)
	client := c.kubeClientSet.(*kubefake.Clientset)

	group := utils.GenerateServingGroupName(ms.Name, 0)
	entry, workers := seedRolePodsForReadinessGate(t, c, ms, group, 0, revision)
	entryKey := namespacedKey(ms.Namespace, entry.Name)
	worker := workers[0]

	// Seed both pods Running and Ready, with the gate True.
	for _, pod := range []*corev1.Pod{entry, worker} {
		p := pod.DeepCopy()
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if utils.IsEntryPod(p) {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
				Type:   workloadv1alpha1.RoleReadyConditionType,
				Status: corev1.ConditionTrue,
			})
		}
		_, err := client.CoreV1().Pods(ms.Namespace).UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
		require.NoError(t, err)
		refreshPodInCache(t, c, ms.Namespace, p.Name)
	}

	ctx := c.withRevisionHistory(context.Background(), ms)
	requireGate := func(want corev1.ConditionStatus, patches int) {
		t.Helper()
		client.ClearActions()
		require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
		require.Equal(t, patches, countPodStatusPatches(client, entry.Name))
		got := refreshPodInCache(t, c, ms.Namespace, entry.Name)
		require.Equal(t, want, utils.GetPodCondition(&got.Status, workloadv1alpha1.RoleReadyConditionType).Status)
	}

	// 1. The worker restarts on another image and revision but stays Ready.
	worker = refreshPodInCache(t, c, ms.Namespace, worker.Name).DeepCopy()
	worker.Labels[workloadv1alpha1.RevisionLabelKey] = "other-revision"
	worker.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "engine", Image: "img:v2", RestartCount: 1, Ready: true}}
	_, err := client.CoreV1().Pods(ms.Namespace).Update(ctx, worker, metav1.UpdateOptions{})
	require.NoError(t, err)
	worker = refreshPodInCache(t, c, ms.Namespace, worker.Name)
	require.NotEqual(t, utils.ObjectRevision(entry), utils.ObjectRevision(worker))
	require.Equal(t, int32(1), worker.Status.ContainerStatuses[0].RestartCount)
	requireGate(corev1.ConditionTrue, 0)

	// 2. The worker turns NotReady.
	worker = worker.DeepCopy()
	worker.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	_, err = client.CoreV1().Pods(ms.Namespace).UpdateStatus(ctx, worker, metav1.UpdateOptions{})
	require.NoError(t, err)
	refreshPodInCache(t, c, ms.Namespace, worker.Name)
	requireGate(corev1.ConditionFalse, 1)
}

func TestUpdateAndDeletePodEnqueuesForReadinessGate(t *testing.T) {
	ms := newReadinessGateTestModelServing("gate-enqueue", 1, 1)
	revision := utils.ModelServingRevision(ms)
	group := utils.GenerateServingGroupName(ms.Name, 0)
	role := ms.Spec.Template.Roles[0]
	roleID := utils.GenerateRoleID(role.Name, 0)
	hash := utils.CalRoleTemplateHash(role)

	makePod := func(isEntry bool) *corev1.Pod {
		var p *corev1.Pod
		if isEntry {
			p = utils.GenerateEntryPod(role, ms, group, roleID, revision, hash)
		} else {
			p = utils.GenerateWorkerPod(role, ms, group, roleID, 1, revision, hash)
		}
		p.UID = types.UID(p.Name + "-uid")
		return p
	}
	entryKey := namespacedKey(ms.Namespace, makePod(true).Name)

	t.Run("worker NotReady to Ready enqueues", func(t *testing.T) {
		c := newRevisionTestController(t, ms)
		oldW := makePod(false)
		oldW.Status.Phase = corev1.PodRunning
		newW := oldW.DeepCopy()
		newW.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		require.NoError(t, c.podsInformer.GetIndexer().Add(newW))

		c.updatePod(oldW, newW)
		assertReadinessGateQueued(t, c, entryKey)
	})

	t.Run("worker Ready to NotReady enqueues", func(t *testing.T) {
		c := newRevisionTestController(t, ms)
		oldW := makePod(false)
		oldW.Status.Phase = corev1.PodRunning
		oldW.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		newW := oldW.DeepCopy()
		newW.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		require.NoError(t, c.podsInformer.GetIndexer().Add(newW))

		c.updatePod(oldW, newW)
		assertReadinessGateQueued(t, c, entryKey)
	})

	t.Run("ready worker starting termination enqueues", func(t *testing.T) {
		c := newRevisionTestController(t, ms)
		oldW := makePod(false)
		oldW.Status.Phase = corev1.PodRunning
		oldW.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		newW := oldW.DeepCopy()
		now := metav1.Now()
		newW.DeletionTimestamp = &now
		require.NoError(t, c.podsInformer.GetIndexer().Add(newW))

		c.updatePod(oldW, newW)
		assertReadinessGateQueued(t, c, entryKey)
	})

	t.Run("worker deletion enqueues", func(t *testing.T) {
		c := newRevisionTestController(t, ms)
		w := makePod(false)
		w.Status.Phase = corev1.PodRunning
		w.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}

		c.deletePod(w)
		assertReadinessGateQueued(t, c, entryKey)
	})

	t.Run("entry Pending to Running enqueues", func(t *testing.T) {
		c := newRevisionTestController(t, ms)
		oldE := makePod(true)
		oldE.Status.Phase = corev1.PodPending
		newE := oldE.DeepCopy()
		newE.Status.Phase = corev1.PodRunning
		require.NoError(t, c.podsInformer.GetIndexer().Add(newE))

		c.updatePod(oldE, newE)
		assertReadinessGateQueued(t, c, entryKey)
	})

	t.Run("entry gate status update while already Running does not re-enqueue", func(t *testing.T) {
		c := newRevisionTestController(t, ms)
		oldE := makePod(true)
		oldE.Status.Phase = corev1.PodRunning
		newE := oldE.DeepCopy()
		newE.Status.Conditions = []corev1.PodCondition{{
			Type:   workloadv1alpha1.RoleReadyConditionType,
			Status: corev1.ConditionFalse,
		}}
		require.NoError(t, c.podsInformer.GetIndexer().Add(newE))

		c.updatePod(oldE, newE)
		require.Zero(t, c.readinessGateQueue.Len())
	})
}

func TestHashEntryReadinessGateUpdateAndSync(t *testing.T) {
	ctx := t.Context()
	ms := newReadinessGateTestModelServing("hash-gate-with-a-very-long-modelserving-name-for-fallback", 1, 1)
	ms.Spec.ReplicaIdentity = workloadv1alpha1.ReplicaIdentityHash
	c := newRevisionTestController(t, ms)
	revision := "hash-rev-1"
	recordTestRevision(t, c.kubeClientSet, ms, revision)

	gid, rid := utils.NewInstanceID(), utils.NewInstanceID()
	groupName := utils.HashGroupName(ms.Name, gid)
	roleID := utils.HashRoleID(rid)
	role := ms.Spec.Template.Roles[0]
	entry := utils.GenerateEntryPod(role, ms, groupName, roleID, revision, "tpl")
	entry.Name = utils.HashPodName(groupName, roleID, 0)
	entry.Labels[workloadv1alpha1.RankLabelKey] = "0"
	entry.Status.Phase = corev1.PodRunning
	worker := utils.GenerateWorkerPod(role, ms, groupName, roleID, 1, revision, "tpl")
	worker.Name = utils.HashPodName(groupName, roleID, 1)
	worker.Labels[workloadv1alpha1.RankLabelKey] = "1"
	worker.Status.Phase = corev1.PodPending

	for _, pod := range []*corev1.Pod{entry, worker} {
		_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(ctx, pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
	}

	readyWorker := worker.DeepCopy()
	readyWorker.Status.Phase = corev1.PodRunning
	readyWorker.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	require.NoError(t, c.podsInformer.GetIndexer().Update(readyWorker))

	c.updatePod(worker, readyWorker)
	entryKey := namespacedKey(ms.Namespace, entry.Name)
	assertReadinessGateQueued(t, c, entryKey)

	// When Hash webhook protection is disabled (validateHash == nil), Hash readiness gate sync must be skipped.
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	skippedEntry, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Nil(t, utils.GetPodCondition(&skippedEntry.Status, workloadv1alpha1.RoleReadyConditionType))

	// With Hash validation enabled, the entry Pod readiness gate is synced normally.
	c.validateHash = func(*workloadv1alpha1.ModelServing) utils.HashValidation { return utils.HashValidation{} }
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	updatedEntry, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Get(ctx, entry.Name, metav1.GetOptions{})
	require.NoError(t, err)
	cond := utils.GetPodCondition(&updatedEntry.Status, workloadv1alpha1.RoleReadyConditionType)
	require.NotNil(t, cond)
	require.Equal(t, corev1.ConditionTrue, cond.Status)
}
