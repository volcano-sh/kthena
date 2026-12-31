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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	volcanoclient "volcano.sh/apis/pkg/client/clientset/versioned"

	"github.com/volcano-sh/kthena/test/e2e/utils"
)

// TestModelServingPriorityClass verifies that gang priority is applied to every
// ServingGroup PodGroup, can be changed and cleared, and remains independent of Pod priority.
func TestModelServingPriorityClass(t *testing.T) {
	ctx, kthenaClient, kubeClient := setupControllerManagerE2ETest(t)
	config, err := utils.GetKubeConfig()
	require.NoError(t, err)
	volcanoClient, err := volcanoclient.NewForConfig(config)
	require.NoError(t, err)

	priorityClasses := kubeClient.SchedulingV1().PriorityClasses()
	high := testNamespace + "-high"
	low := testNamespace + "-low"
	for _, priorityClass := range []schedulingv1.PriorityClass{
		{ObjectMeta: metav1.ObjectMeta{Name: high}, Value: 1000},
		{ObjectMeta: metav1.ObjectMeta{Name: low}, Value: 100},
	} {
		_, err := priorityClasses.Create(ctx, &priorityClass, metav1.CreateOptions{})
		require.NoError(t, err)
		t.Cleanup(func() {
			err := priorityClasses.Delete(context.Background(), priorityClass.Name, metav1.DeleteOptions{})
			if !apierrors.IsNotFound(err) {
				assert.NoError(t, err)
			}
		})
	}

	ms := createBasicModelServing("test-gang-priority", 2, 1)
	ms.Spec.SchedulerName = "volcano"
	ms.Spec.PriorityClassName = high
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.PriorityClassName = low
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.TerminationGracePeriodSeconds = ptr.To[int64](1)
	modelServings := kthenaClient.WorkloadV1alpha1().ModelServings(testNamespace)

	invalid := ms.DeepCopy()
	invalid.Spec.PriorityClassName = testNamespace + "-missing"
	_, err = modelServings.Create(ctx, invalid, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	require.ErrorContains(t, err, "spec.priorityClassName")

	// Other schedulers do not use the Volcano PodGroup priority.
	nonVolcano := invalid.DeepCopy()
	nonVolcano.Spec.SchedulerName = "default-scheduler"
	_, err = modelServings.Create(ctx, nonVolcano, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	require.NoError(t, err)

	_, err = modelServings.Create(ctx, ms, metav1.CreateOptions{})
	require.NoError(t, err)
	selector := modelServingLabelSelector(ms.Name)
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		err := modelServings.Delete(cleanupCtx, ms.Name, metav1.DeleteOptions{})
		if !apierrors.IsNotFound(err) {
			assert.NoError(t, err)
		}
		waitForPodsGone(t, cleanupCtx, kubeClient, selector, 2*time.Minute)
	})

	podGroups := volcanoClient.SchedulingV1beta1().PodGroups(testNamespace)
	checkPriority := func(expected string) map[string]types.UID {
		t.Helper()
		var identities map[string]types.UID
		require.Eventually(t, func() bool {
			groups, err := podGroups.List(ctx, metav1.ListOptions{LabelSelector: selector})
			if err != nil || len(groups.Items) != 2 {
				return false
			}
			found := make(map[string]types.UID, len(groups.Items))
			for _, group := range groups.Items {
				if group.Spec.PriorityClassName != expected {
					return false
				}
				found[group.Name] = group.UID
			}
			identities = found
			return true
		}, 2*time.Minute, time.Second, "Both ServingGroup PodGroups should have priority class %q", expected)
		return identities
	}
	patchPriority := func(name string, opts metav1.PatchOptions) error {
		patch := []byte(fmt.Sprintf(`{"spec":{"priorityClassName":%q}}`, name))
		_, err := modelServings.Patch(ctx, ms.Name, types.MergePatchType, patch, opts)
		return err
	}

	originalGroups := checkPriority(high)
	utils.WaitForModelServingReady(t, ctx, kthenaClient, testNamespace, ms.Name)

	require.ErrorContains(t, patchPriority(invalid.Spec.PriorityClassName, metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}), "spec.priorityClassName")
	assert.Equal(t, originalGroups, checkPriority(high))

	require.NoError(t, patchPriority(low, metav1.PatchOptions{}))
	assert.Equal(t, originalGroups, checkPriority(low))

	require.NoError(t, patchPriority("", metav1.PatchOptions{}))
	assert.Equal(t, originalGroups, checkPriority(""))

	pods, err := kubeClient.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	require.NoError(t, err)
	require.Len(t, pods.Items, 2)
	for _, pod := range pods.Items {
		assert.Equal(t, low, pod.Spec.PriorityClassName, "Pod-level priority should remain independent")
	}
}
