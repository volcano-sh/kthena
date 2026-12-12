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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const (
	roleReadyReasonWorkersReady    = "WorkersReady"
	roleReadyReasonWorkersNotReady = "WorkersNotReady"
)

type podStatusConditionsPatch struct {
	Conditions []corev1.PodCondition `json:"conditions"`
}

type podStatusPatch struct {
	Status podStatusConditionsPatch `json:"status"`
}

// enqueueEntryReadinessGate queues the entry Pod of the Role instance that pod
// belongs to. pod can be the entry itself or one of its workers. The entry Pod
// always has index 0, see utils.GenerateEntryPod.
func (c *ModelServingController) enqueueEntryReadinessGate(pod *corev1.Pod) {
	entryName := utils.GeneratePodName(pod.Labels[workloadv1alpha1.GroupNameLabelKey], utils.GetRoleID(pod), 0)
	c.readinessGateQueue.Add(pod.Namespace + "/" + entryName)
}

func (c *ModelServingController) readinessGateWorker(ctx context.Context) {
	for c.processNextReadinessGate(ctx) {
	}
}

func (c *ModelServingController) processNextReadinessGate(ctx context.Context) bool {
	key, quit := c.readinessGateQueue.Get()
	if quit {
		return false
	}
	defer c.readinessGateQueue.Done(key)

	err := c.syncEntryReadinessGate(ctx, key)
	if err == nil {
		c.readinessGateQueue.Forget(key)
		return true
	}

	utilruntime.HandleError(fmt.Errorf("sync readiness gate of pod %q failed with %v", key, err))
	c.readinessGateQueue.AddRateLimited(key)

	return true
}

// syncEntryReadinessGate reconciles the modelserving.volcano.sh/role-ready
// Pod readiness gate condition of one entry Pod. The condition is set to True
// only when all required worker Pods in the same Role instance are running and
// ready, preventing the entry Pod from becoming Ready before its workers.
func (c *ModelServingController) syncEntryReadinessGate(ctx context.Context, key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}
	entryPod, err := c.podsLister.Pods(namespace).Get(name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if utils.IsPodTerminating(entryPod) || !utils.HasReadinessGate(entryPod, workloadv1alpha1.RoleReadyConditionType) {
		return nil
	}
	ms, _, err := c.getModelServingByChildResource(entryPod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !utils.IsOwnedByModelServingWithUID(entryPod, ms.UID) {
		return nil
	}

	selector := labels.SelectorFromSet(map[string]string{
		workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
		workloadv1alpha1.GroupNameLabelKey:        entryPod.Labels[workloadv1alpha1.GroupNameLabelKey],
		workloadv1alpha1.RoleIDKey:                utils.GetRoleID(entryPod),
	})
	pods, err := c.podsLister.Pods(namespace).List(selector)
	if err != nil {
		return fmt.Errorf("list pods for readiness gate: %w", err)
	}
	var rolePods []*corev1.Pod
	for _, pod := range pods {
		if utils.IsOwnedByModelServingWithUID(pod, ms.UID) {
			rolePods = append(rolePods, pod)
		}
	}

	// rolePods only has the Pods that exist. Check every expected worker, so a
	// missing one counts as not ready.
	expectedWorkers, err := c.expectedWorkerReplicasForEntry(ctx, ms, entryPod)
	if err != nil {
		return err
	}
	ready, readyCount := evaluateRoleWorkersReady(ms, entryPod, rolePods, expectedWorkers)
	return c.patchEntryReadinessGateCondition(ctx, entryPod, ready, readyCount, expectedWorkers)
}

func (c *ModelServingController) expectedWorkerReplicasForEntry(ctx context.Context, ms *workloadv1alpha1.ModelServing, entryPod *corev1.Pod) (int, error) {
	roleName := utils.GetRoleName(entryPod)
	revision := utils.ObjectRevision(entryPod)
	roles, err := c.revisionHistory(ctx, ms).roles(ctx, revision)
	if err != nil {
		return 0, err
	}
	for _, role := range roles {
		if role.Name == roleName {
			return int(role.WorkerReplicas), nil
		}
	}
	return 0, fmt.Errorf("role %s not found in revision %s for entry pod %s/%s", roleName, revision, entryPod.Namespace, entryPod.Name)
}

func evaluateRoleWorkersReady(ms *workloadv1alpha1.ModelServing, entryPod *corev1.Pod, rolePods []*corev1.Pod, expectedWorkers int) (bool, int) {
	if expectedWorkers <= 0 {
		return true, 0
	}
	groupName := entryPod.Labels[workloadv1alpha1.GroupNameLabelKey]
	roleID := utils.GetRoleID(entryPod)
	targetRevision := podTargetRevision(entryPod)

	podsByName := make(map[string]*corev1.Pod, len(rolePods))
	for _, pod := range rolePods {
		podsByName[pod.Name] = pod
	}

	readyCount := 0
	for ordinal := 1; ordinal <= expectedWorkers; ordinal++ {
		workerName := utils.GeneratePodName(groupName, roleID, ordinal)
		if isWorkerPodReadyForEntry(ms, targetRevision, podsByName[workerName]) {
			readyCount++
		}
	}
	return readyCount == expectedWorkers, readyCount
}

func isWorkerPodReadyForEntry(ms *workloadv1alpha1.ModelServing, targetRevision string, worker *corev1.Pod) bool {
	if worker == nil || utils.IsPodTerminating(worker) {
		return false
	}
	if !utils.IsPodRunningAndReady(worker) {
		return false
	}
	workerInPlace := inplace.StateOf(worker)
	if workerInPlace.InProgress() {
		// Wait until the worker has restarted onto its target image and is Ready,
		// without waiting for inplace.Complete (which itself waits for the entry Pod
		// to become Ready, so checking InProgress alone would deadlock).
		return podFinished(ms, workerInPlace, worker) && workerInPlace.Revision == targetRevision
	}
	return utils.ObjectRevision(worker) == targetRevision
}

// podTargetRevision returns the revision of the unfinished in-place update of
// pod, or its revision label when no update is in progress.
func podTargetRevision(pod *corev1.Pod) string {
	if state := inplace.StateOf(pod); state.InProgress() {
		return state.Revision
	}
	return utils.ObjectRevision(pod)
}

func (c *ModelServingController) patchEntryReadinessGateCondition(ctx context.Context, entryPod *corev1.Pod, ready bool, readyCount, expectedWorkers int) error {
	desiredStatus := corev1.ConditionFalse
	reason := roleReadyReasonWorkersNotReady
	message := fmt.Sprintf("%d/%d worker pods are ready", readyCount, expectedWorkers)
	if ready {
		desiredStatus = corev1.ConditionTrue
		reason = roleReadyReasonWorkersReady
		if expectedWorkers <= 0 {
			message = "no worker pods required"
		} else {
			message = fmt.Sprintf("all %d worker pods are ready", expectedWorkers)
		}
	}

	existing := utils.GetPodCondition(&entryPod.Status, workloadv1alpha1.RoleReadyConditionType)
	if existing != nil && existing.Status == desiredStatus {
		return nil
	}
	// Kubelet already treats an absent readiness gate condition as False; avoid
	// patching False onto unscheduled/Pending entry Pods until they enter Running.
	if existing == nil && desiredStatus == corev1.ConditionFalse && entryPod.Status.Phase != corev1.PodRunning {
		return nil
	}

	// Strategic Merge Patch merges status.conditions by type so kubelet-owned
	// conditions (PodScheduled, Initialized, ContainersReady, Ready) are never overwritten.
	patchBytes, err := json.Marshal(podStatusPatch{
		Status: podStatusConditionsPatch{
			Conditions: []corev1.PodCondition{
				{
					Type:               workloadv1alpha1.RoleReadyConditionType,
					Status:             desiredStatus,
					LastTransitionTime: metav1.Now(),
					Reason:             reason,
					Message:            message,
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("marshal readiness gate patch for pod %s/%s: %w", entryPod.Namespace, entryPod.Name, err)
	}

	_, err = c.kubeClientSet.CoreV1().Pods(entryPod.Namespace).Patch(
		ctx,
		entryPod.Name,
		types.StrategicMergePatchType,
		patchBytes,
		metav1.PatchOptions{},
		"status",
	)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("patch readiness gate on entry pod %s/%s: %w", entryPod.Namespace, entryPod.Name, err)
	}
	klog.V(4).Infof("Updated readiness gate %s=%s on entry pod %s/%s (%s)",
		workloadv1alpha1.RoleReadyConditionType, desiredStatus, entryPod.Namespace, entryPod.Name, message)
	return nil
}

// shouldSyncReadinessGateOnPodUpdate reports whether a Pod add/update event
// can affect an entry Pod's role-ready condition and should enqueue a reconcile.
func shouldSyncReadinessGateOnPodUpdate(oldPod, newPod *corev1.Pod) bool {
	if utils.IsEntryPod(newPod) {
		if !utils.HasReadinessGate(newPod, workloadv1alpha1.RoleReadyConditionType) {
			return false
		}
		if newPod.Status.Phase == corev1.PodRunning && (oldPod == nil || oldPod.Status.Phase != corev1.PodRunning) {
			return true
		}
		if oldPod == nil {
			return false
		}
		// Workers must be ready on the entry's target revision.
		return podTargetRevision(oldPod) != podTargetRevision(newPod)
	}

	// Worker Pod events: enqueue when an already-Ready worker is added, or on
	// readiness, termination, target revision, or in-place update state transitions.
	if oldPod == nil {
		return utils.IsPodRunningAndReady(newPod)
	}
	if utils.IsPodRunningAndReady(oldPod) != utils.IsPodRunningAndReady(newPod) ||
		utils.IsPodTerminating(oldPod) != utils.IsPodTerminating(newPod) ||
		podTargetRevision(oldPod) != podTargetRevision(newPod) {
		return true
	}
	// During an in-place update, a worker counts only when podFinished is true.
	// podFinished uses OnTarget or Completed, depending on the recovery policy.
	// Both can change while Ready stays the same, for example when the kubelet
	// reports a quick container restart in a single status update.
	oldState := inplace.StateOf(oldPod)
	newState := inplace.StateOf(newPod)
	return oldState.InProgress() != newState.InProgress() ||
		oldState.OnTarget(oldPod) != newState.OnTarget(newPod) ||
		oldState.Completed(oldPod) != newState.Completed(newPod)
}
