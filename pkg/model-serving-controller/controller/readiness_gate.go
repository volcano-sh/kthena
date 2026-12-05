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
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const (
	groupReadyReasonWorkersReady    = "WorkersReady"
	groupReadyReasonWorkersNotReady = "WorkersNotReady"
)

type roleInstanceKey struct {
	groupName string
	roleName  string
	roleID    string
}

type podStatusConditionsPatch struct {
	Conditions []corev1.PodCondition `json:"conditions"`
}

type podStatusPatch struct {
	Status podStatusConditionsPatch `json:"status"`
}

// syncEntryReadinessGates reconciles the modelserving.volcano.sh/group-ready
// Pod readiness gate condition on every owned, non-terminating entry Pod that
// declares it. The condition is set to True only when all required worker Pods
// in the same Role instance are running and ready, preventing the entry Pod
// from becoming Ready before its workers.
func (c *ModelServingController) syncEntryReadinessGates(ctx context.Context, ms *workloadv1alpha1.ModelServing) error {
	selector := labels.SelectorFromSet(map[string]string{
		workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
	})
	pods, err := c.podsLister.Pods(ms.Namespace).List(selector)
	if err != nil {
		return fmt.Errorf("list pods for readiness gates: %w", err)
	}

	rolePods := make(map[roleInstanceKey][]*corev1.Pod)
	var entryPods []*corev1.Pod
	for _, pod := range pods {
		if !utils.IsOwnedByModelServingWithUID(pod, ms.UID) {
			continue
		}
		key := roleInstanceKey{
			groupName: pod.Labels[workloadv1alpha1.GroupNameLabelKey],
			roleName:  utils.GetRoleName(pod),
			roleID:    utils.GetRoleID(pod),
		}
		rolePods[key] = append(rolePods[key], pod)
		if utils.IsEntryPod(pod) {
			entryPods = append(entryPods, pod)
		}
	}

	var syncErr error
	for _, entryPod := range entryPods {
		if utils.IsPodTerminating(entryPod) || !utils.HasReadinessGate(entryPod, workloadv1alpha1.GroupReadyConditionType) {
			continue
		}
		expectedWorkers, err := c.expectedWorkerReplicasForEntry(ctx, ms, entryPod)
		if err != nil {
			syncErr = errors.Join(syncErr, err)
			continue
		}
		key := roleInstanceKey{
			groupName: entryPod.Labels[workloadv1alpha1.GroupNameLabelKey],
			roleName:  utils.GetRoleName(entryPod),
			roleID:    utils.GetRoleID(entryPod),
		}
		ready, readyCount := evaluateRoleWorkersReady(ms, entryPod, rolePods[key], expectedWorkers)
		if err := c.patchEntryReadinessGateCondition(ctx, entryPod, ready, readyCount, expectedWorkers); err != nil {
			syncErr = errors.Join(syncErr, err)
		}
	}
	return syncErr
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
	targetRevision := utils.ObjectRevision(entryPod)
	if entryInPlace := inplace.StateOf(entryPod); entryInPlace.InProgress() {
		targetRevision = entryInPlace.Revision
	}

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

func (c *ModelServingController) patchEntryReadinessGateCondition(ctx context.Context, entryPod *corev1.Pod, ready bool, readyCount, expectedWorkers int) error {
	desiredStatus := corev1.ConditionFalse
	reason := groupReadyReasonWorkersNotReady
	message := fmt.Sprintf("%d/%d worker pods are ready", readyCount, expectedWorkers)
	if ready {
		desiredStatus = corev1.ConditionTrue
		reason = groupReadyReasonWorkersReady
		if expectedWorkers <= 0 {
			message = "no worker pods required"
		} else {
			message = fmt.Sprintf("all %d worker pods are ready", expectedWorkers)
		}
	}

	existing := utils.GetPodCondition(&entryPod.Status, workloadv1alpha1.GroupReadyConditionType)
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
					Type:               workloadv1alpha1.GroupReadyConditionType,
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
		workloadv1alpha1.GroupReadyConditionType, desiredStatus, entryPod.Namespace, entryPod.Name, message)
	return nil
}

// shouldSyncReadinessGateOnPodUpdate reports whether a Pod add/update event
// can affect an entry Pod's group-ready condition and should enqueue a reconcile.
func shouldSyncReadinessGateOnPodUpdate(oldPod, newPod *corev1.Pod) bool {
	if utils.IsEntryPod(newPod) {
		if !utils.HasReadinessGate(newPod, workloadv1alpha1.GroupReadyConditionType) {
			return false
		}
		if newPod.Status.Phase == corev1.PodRunning && (oldPod == nil || oldPod.Status.Phase != corev1.PodRunning) {
			return true
		}
		if oldPod == nil {
			return false
		}
		return inplace.InProgress(oldPod) != inplace.InProgress(newPod) ||
			utils.ObjectRevision(oldPod) != utils.ObjectRevision(newPod)
	}

	// Worker Pod events: enqueue when an already-Ready worker is added, or on
	// readiness, revision, or in-place update state transitions.
	if oldPod == nil {
		return utils.IsPodRunningAndReady(newPod)
	}
	if utils.IsPodRunningAndReady(oldPod) != utils.IsPodRunningAndReady(newPod) ||
		utils.ObjectRevision(oldPod) != utils.ObjectRevision(newPod) {
		return true
	}
	oldState := inplace.StateOf(oldPod)
	newState := inplace.StateOf(newPod)
	return oldState.InProgress() != newState.InProgress() ||
		oldState.OnTarget(oldPod) != newState.OnTarget(newPod) ||
		oldState.Completed(oldPod) != newState.Completed(newPod)
}
