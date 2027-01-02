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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	volcanofake "volcano.sh/apis/pkg/client/clientset/versioned/fake"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// A Role that reconciliation finds ready must report the transition the same
// way the Pod handler does, otherwise the Event stream depends on which path
// happened to observe it first.
func TestReconciliationEmitsRoleRunningEvent(t *testing.T) {
	c, client, ms, svc := auxiliaryFixture(t)
	events := record.NewFakeRecorder(10)
	c.recorder = events

	const (
		groupName = "cleanup-0"
		roleID    = "infer-0"
		revision  = "v1"
	)
	ms.Spec.Replicas = ptr.To[int32](1)
	role := workload.Role{Name: "infer", Replicas: ptr.To[int32](1), WorkerReplicas: 0}
	ms.Spec.Template.Roles = []workload.Role{role}
	c.store.AddRole(utils.GetNamespaceName(ms), groupName, role.Name, roleID, revision, "hash")
	_, err := utils.CreateControllerRevision(context.Background(), c.kubeClientSet, ms, revision, ms.Spec.Template.Roles)
	require.NoError(t, err)

	labels := map[string]string{}
	for k, v := range svc.Labels {
		labels[k] = v
	}
	labels[workload.RevisionLabelKey] = revision
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            utils.GeneratePodName(groupName, roleID, 0),
			Namespace:       ms.Namespace,
			UID:             types.UID("entry"),
			Labels:          labels,
			OwnerReferences: svc.OwnerReferences,
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	_, err = client.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(pod))

	require.Equal(t, datastore.RoleCreating, c.store.GetRoleStatus(utils.GetNamespaceName(ms), groupName, role.Name, roleID))
	require.NoError(t, c.manageRoleReplicasPerGroup(context.Background(), ms, groupName, role, 0, revision, true, nil))
	require.Equal(t, datastore.RoleRunning, c.store.GetRoleStatus(utils.GetNamespaceName(ms), groupName, role.Name, roleID),
		"a complete, Ready Role must reconcile to Running")

	announced := false
	for len(events.Events) > 0 {
		if strings.Contains(<-events.Events, "RoleRunning") {
			announced = true
		}
	}
	require.True(t, announced, "reconciling a Role to Running must emit a RoleRunning Event")
	require.Zero(t, c.workqueue.Len(), "without Role coordination the same sync already uses the Running Role")
}

// A coordinated sync that finds a Role Running after it planned must requeue,
// like the Pod handler does. The Ready events that come later find the Role
// Running and do not requeue, so without this the rollout waits for an event
// that never comes. This also holds for a Role outside roleCoordination.roles.
func TestReconciliationRequeuesCoordinatedRoleRunning(t *testing.T) {
	for _, listed := range [][]string{nil, {"decode"}} {
		t.Run(fmt.Sprintf("roles-%v", listed), func(t *testing.T) {
			c, ms, role, group, revision := newCoordinatedCreationFixture(t)
			ms.Spec.RolloutStrategy.RoleCoordination.Roles = listed
			key, id := utils.GetNamespaceName(ms), utils.GenerateRoleID(role.Name, 0)
			pods := addMergeReadyInstance(t, c, ms, group, role, 0, revision, revision, utils.CalRoleTemplateHash(role))
			require.NoError(t, c.updateRoleStatus(ms, group, role.Name, id, datastore.RoleCreating))
			require.Zero(t, c.workqueue.Len(), "a Role that is not Running cannot let the rollout continue")

			require.NoError(t, c.refreshCoordinatedAvailabilityInRound(withCoordinatedRound(context.Background(), ms), ms))
			require.Equal(t, datastore.RoleRunning, c.store.GetRoleStatus(key, group, role.Name, id))
			for _, pod := range pods {
				require.NoError(t, c.handleReadyPod(ms, group, pod))
			}
			require.Equal(t, 1, c.workqueue.Len(), "the rollout must sync again after the Role turned Running")

			item, _ := c.workqueue.Get()
			c.workqueue.Done(item)
			require.NoError(t, c.refreshCoordinatedAvailabilityInRound(withCoordinatedRound(context.Background(), ms), ms))
			require.Zero(t, c.workqueue.Len(), "a Role that stays Running must not requeue, or every sync starts the next one")
		})
	}
}

// Re-running a sync that changes nothing must stay quiet, so the Event stream
// is not one entry per resync.
func TestRepeatedRoleStatusUpdateEmitsOneEvent(t *testing.T) {
	c, _, ms, _ := auxiliaryFixture(t)
	events := record.NewFakeRecorder(10)
	c.recorder = events
	c.store.AddRole(utils.GetNamespaceName(ms), "cleanup-0", "infer", "infer-0", "v1", "hash")

	for i := 0; i < 3; i++ {
		require.NoError(t, c.updateRoleStatus(ms, "cleanup-0", "infer", "infer-0", datastore.RoleRunning))
	}
	require.Len(t, events.Events, 1, "only the transition is an Event, not every sync that re-asserts it")
}

// The event recorder created by NewModelServingController must resolve a
// ModelServing without TypeMeta into an Event with the correct involvedObject.
func TestModelServingControllerRecordsEventWithInvolvedObject(t *testing.T) {
	ms := &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "event-ms",
			Namespace: "default",
			UID:       types.UID("ms-event-uid"),
		},
	}
	kubeClient := kubefake.NewSimpleClientset()
	c, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(ms), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
	require.NoError(t, err)

	c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "RoleRunning", "role is running")

	var recorded corev1.Event
	require.Eventually(t, func() bool {
		events, err := kubeClient.CoreV1().Events(ms.Namespace).List(context.Background(), metav1.ListOptions{})
		if err != nil || len(events.Items) == 0 {
			return false
		}
		recorded = events.Items[0]
		return true
	}, 5*time.Second, 50*time.Millisecond, "controller recorder did not record a ModelServing event")

	require.Equal(t, "ModelServing", recorded.InvolvedObject.Kind)
	require.Equal(t, workload.SchemeGroupVersion.String(), recorded.InvolvedObject.APIVersion)
	require.Equal(t, ms.Name, recorded.InvolvedObject.Name)
	require.Equal(t, ms.Namespace, recorded.InvolvedObject.Namespace)
	require.Equal(t, ms.UID, recorded.InvolvedObject.UID)
	require.Equal(t, corev1.EventTypeNormal, recorded.Type)
	require.Equal(t, "RoleRunning", recorded.Reason)
	require.Equal(t, "role is running", recorded.Message)
	require.Equal(t, "modelserving-controller", recorded.Source.Component)
}
