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
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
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

func TestEntryReadinessGateInPlaceUpdateNoDeadlock(t *testing.T) {
	oldMS := newReadinessGateTestModelServing("gate-inplace", 1, 1)
	oldRev := utils.ModelServingRevision(oldMS)

	newMS := oldMS.DeepCopy()
	newMS.Spec.RolloutStrategy = &workloadv1alpha1.RolloutStrategy{
		Type:         workloadv1alpha1.RoleRollingUpdate,
		UpdateMethod: workloadv1alpha1.InPlaceUpdateMethod,
	}
	newMS.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "img:v2"
	newMS.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "img:v2"
	newRev := utils.ModelServingRevision(newMS)

	c := newRevisionTestController(t, newMS)
	client := c.kubeClientSet.(*kubefake.Clientset)
	recordTestRevision(t, c.kubeClientSet, oldMS, oldRev)

	group := utils.GenerateServingGroupName(oldMS.Name, 0)
	entry, workers := seedRolePodsForReadinessGate(t, c, oldMS, group, 0, oldRev)
	entryKey := namespacedKey(newMS.Namespace, entry.Name)
	worker := workers[0]

	// Seed both pods Running and Ready on oldRev.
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
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:        "engine",
			Image:       "img:v1",
			ImageID:     "id-v1",
			ContainerID: "containerd://" + p.Name + "-v1",
		}}
		_, err := client.CoreV1().Pods(newMS.Namespace).UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
		require.NoError(t, err)
		refreshPodInCache(t, c, newMS.Namespace, p.Name)
	}

	ctx := c.withRevisionHistory(context.Background(), newMS)

	// 1. Start in-place update on entry only (partial patch): worker is still unpatched on oldRev -> gate flips False.
	entry = refreshPodInCache(t, c, newMS.Namespace, entry.Name)
	_, err := inplace.Start(ctx, client, entry, map[string]string{"engine": "img:v2"}, newRev, time.Now())
	require.NoError(t, err)
	refreshPodInCache(t, c, newMS.Namespace, entry.Name)

	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	entry = refreshPodInCache(t, c, newMS.Namespace, entry.Name)
	require.Equal(t, corev1.ConditionFalse, utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType).Status)

	// 2. Patch worker too, before kubelet restarts worker: worker still runs img:v1 -> gate stays False.
	worker = refreshPodInCache(t, c, newMS.Namespace, worker.Name)
	_, err = inplace.Start(ctx, client, worker, map[string]string{"engine": "img:v2"}, newRev, time.Now())
	require.NoError(t, err)
	refreshPodInCache(t, c, newMS.Namespace, worker.Name)

	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	entry = refreshPodInCache(t, c, newMS.Namespace, entry.Name)
	require.Equal(t, corev1.ConditionFalse, utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType).Status)

	// 3. Worker finishes restarting onto img:v2 and becomes Ready (still InProgress waiting for entry to complete):
	// entry gate MUST flip to True so kubelet can mark entry PodReady=True and unblock inplace.Complete.
	worker = refreshPodInCache(t, c, newMS.Namespace, worker.Name).DeepCopy()
	worker.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:         "engine",
		Image:        "img:v2",
		ImageID:      "id-v2",
		ContainerID:  "containerd://" + worker.Name + "-v2",
		RestartCount: 1,
	}}
	worker.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err = client.CoreV1().Pods(newMS.Namespace).UpdateStatus(ctx, worker, metav1.UpdateOptions{})
	require.NoError(t, err)
	worker = refreshPodInCache(t, c, newMS.Namespace, worker.Name)
	require.True(t, inplace.InProgress(worker))
	require.True(t, inplace.Completed(worker))

	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	entry = refreshPodInCache(t, c, newMS.Namespace, entry.Name)
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType).Status)

	// 4. Partial completion (entry already flipped to newRev Done, worker still InProgress on newRev):
	// gate MUST stay True (no flapping during retry).
	hash, err := c.roleTemplateHashOf(newMS, entry)
	require.NoError(t, err)
	require.NoError(t, inplace.Complete(ctx, client, entry, newRev, hash))
	entry = refreshPodInCache(t, c, newMS.Namespace, entry.Name)
	require.False(t, inplace.InProgress(entry))

	client.ClearActions()
	require.NoError(t, c.syncEntryReadinessGate(ctx, entryKey))
	require.Zero(t, countPodStatusPatches(client, entry.Name))
	require.Equal(t, corev1.ConditionTrue, utils.GetPodCondition(&entry.Status, workloadv1alpha1.RoleReadyConditionType).Status)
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
		// Only the entry Pod is synced, not the whole ModelServing.
		assertQueueEmpty(t, c.workqueue)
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

	t.Run("worker restarted onto its new image while staying Ready enqueues", func(t *testing.T) {
		// The kubelet can report a quick container restart in one status update,
		// so Ready stays True and only OnTarget and Completed change.
		c := newRevisionTestController(t, ms)
		client := c.kubeClientSet.(*kubefake.Clientset)
		ctx := context.Background()
		w := makePod(false)
		w.Status.Phase = corev1.PodRunning
		w.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		w.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "engine", Image: "img:v1", ImageID: "id-v1", ContainerID: "containerd://w-v1"}}
		_, err := client.CoreV1().Pods(ms.Namespace).Create(ctx, w, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = inplace.Start(ctx, client, w, map[string]string{"engine": "img:v2"}, "rev-2", time.Now())
		require.NoError(t, err)
		oldW, err := client.CoreV1().Pods(ms.Namespace).Get(ctx, w.Name, metav1.GetOptions{})
		require.NoError(t, err)
		newW := oldW.DeepCopy()
		newW.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "engine", Image: "img:v2", ImageID: "id-v2", ContainerID: "containerd://w-v2", RestartCount: 1}}
		require.False(t, inplace.OnTarget(oldW))
		require.True(t, inplace.Completed(newW))
		require.NoError(t, c.podsInformer.GetIndexer().Add(newW))

		c.updatePod(oldW, newW)
		assertReadinessGateQueued(t, c, entryKey)
	})

	t.Run("entry retargeted to a newer revision enqueues", func(t *testing.T) {
		// inplace.Start moves an unfinished update to the newer revision. The entry
		// stays InProgress with the same label, but its workers must now be on rev-3.
		c := newRevisionTestController(t, ms)
		client := c.kubeClientSet.(*kubefake.Clientset)
		ctx := context.Background()
		e := makePod(true)
		e.Status.Phase = corev1.PodRunning
		_, err := client.CoreV1().Pods(ms.Namespace).Create(ctx, e, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = inplace.Start(ctx, client, e, nil, "rev-2", time.Now())
		require.NoError(t, err)
		oldE, err := client.CoreV1().Pods(ms.Namespace).Get(ctx, e.Name, metav1.GetOptions{})
		require.NoError(t, err)
		_, err = inplace.Start(ctx, client, oldE, nil, "rev-3", time.Now())
		require.NoError(t, err)
		newE, err := client.CoreV1().Pods(ms.Namespace).Get(ctx, e.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, inplace.InProgress(newE))
		require.NoError(t, c.podsInformer.GetIndexer().Add(newE))

		c.updatePod(oldE, newE)
		assertReadinessGateQueued(t, c, entryKey)
	})

	t.Run("worker retargeted to a newer revision enqueues", func(t *testing.T) {
		// When only the entry image changes, Start records the newer revision on the
		// worker without patching its image. Nothing else that the filter checks changes.
		c := newRevisionTestController(t, ms)
		client := c.kubeClientSet.(*kubefake.Clientset)
		ctx := context.Background()
		w := makePod(false)
		w.Status.Phase = corev1.PodRunning
		w.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		_, err := client.CoreV1().Pods(ms.Namespace).Create(ctx, w, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = inplace.Start(ctx, client, w, nil, "rev-2", time.Now())
		require.NoError(t, err)
		oldW, err := client.CoreV1().Pods(ms.Namespace).Get(ctx, w.Name, metav1.GetOptions{})
		require.NoError(t, err)
		_, err = inplace.Start(ctx, client, oldW, nil, "rev-3", time.Now())
		require.NoError(t, err)
		newW, err := client.CoreV1().Pods(ms.Namespace).Get(ctx, w.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, inplace.Completed(oldW))
		require.True(t, inplace.Completed(newW))
		require.NoError(t, c.podsInformer.GetIndexer().Add(newW))

		c.updatePod(oldW, newW)
		assertReadinessGateQueued(t, c, entryKey)
	})
}
