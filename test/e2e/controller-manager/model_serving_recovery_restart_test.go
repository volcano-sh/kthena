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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/test/e2e/utils"
)

// Pin the existing Role through the Deployment restart. Otherwise the old
// controller could finish the rollout before its replacement ever lists Pods.
func TestModelServingRecoveryDisabledRestart(t *testing.T) {
	ctx, kthena, kube := setupControllerManagerE2ETest(t)
	role := createRole("decode", 1, 0)
	role.Partition = ptr.To(intstr.FromInt(1))
	container := &role.EntryTemplate.Spec.Containers[0]
	container.Command = []string{"sh", "-c", "exit 1"}
	container.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt(80)},
	}}
	ms := createBasicModelServing("failed-restart-"+utils.RandomString(5), 1, 0, role)
	ms.Spec.RecoveryPolicy = workload.NoneRestartPolicy
	ms.Spec.RolloutStrategy = &workload.RolloutStrategy{Type: workload.RoleRollingUpdate}
	client := kthena.WorkloadV1alpha1().ModelServings(testNamespace)
	waitForWebhookReady(t, ctx, kthena, testNamespace)
	_, err := client.Create(ctx, ms, metav1.CreateOptions{})
	require.NoError(t, err)
	selector := modelServingLabelSelector(ms.Name)
	t.Cleanup(func() {
		require.NoError(t, client.Delete(context.Background(), ms.Name, metav1.DeleteOptions{}))
		waitForPodsGone(t, context.Background(), kube, selector, 2*time.Minute)
	})
	var failed corev1.Pod
	require.Eventually(t, func() bool {
		pods, err := kube.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil || len(pods.Items) != 1 {
			return false
		}
		failed = pods.Items[0]
		if failed.DeletionTimestamp != nil {
			return false
		}
		if failed.Status.Phase == corev1.PodFailed {
			return true
		}
		for _, s := range failed.Status.ContainerStatuses {
			if s.RestartCount > 0 && s.State.Waiting != nil && s.State.Waiting.Reason == "CrashLoopBackOff" {
				return true
			}
		}
		return false
	}, 3*time.Minute, time.Second, "the old single-Pod Role should fail before changing its image")
	oldRevision := failed.Labels[workload.RevisionLabelKey]
	require.NotEmpty(t, oldRevision)
	updateModelServingWithRetry(t, ctx, kthena, ms.Name, func(target *workload.ModelServing) {
		container := &target.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0]
		container.Image, container.Command = nginxAlpineImage, nil
	})
	managers := kube.CoreV1().Pods(kthenaNamespace)
	previous, err := managers.List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=kthena-controller-manager"})
	require.NoError(t, err)
	require.NotEmpty(t, previous.Items)
	require.NoError(t, utils.RolloutRestartDeployment(ctx, kube, kthenaNamespace, "kthena-controller-manager", 3*time.Minute))
	// Deployment availability can precede the disappearance of terminating Pods.
	for _, old := range previous.Items {
		require.Eventually(t, func() bool {
			current, err := managers.Get(ctx, old.Name, metav1.GetOptions{})
			return apierrors.IsNotFound(err) || (err == nil && current.UID != old.UID)
		}, 2*time.Minute, time.Second, "previous controller-manager %s must exit before releasing the partition", old.Name)
	}
	waitForWebhookReady(t, ctx, kthena, testNamespace)
	stillFailed, err := kube.CoreV1().Pods(testNamespace).Get(ctx, failed.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, failed.UID, stillFailed.UID)
	require.Nil(t, stillFailed.DeletionTimestamp)
	require.Equal(t, oldRevision, stillFailed.Labels[workload.RevisionLabelKey])
	updateModelServingWithRetry(t, ctx, kthena, ms.Name, func(target *workload.ModelServing) {
		target.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(0))
	})
	final := waitForRollingUpdateConverged(t, ctx, kthena, kube, ms.Name, 1, oldRevision, nginxAlpineImage)
	require.Equal(t, final.Generation, final.Status.ObservedGeneration)
	replacement, err := kube.CoreV1().Pods(testNamespace).Get(ctx, failed.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEqual(t, failed.UID, replacement.UID)
	require.True(t, utils.IsPodReady(*replacement))
}
