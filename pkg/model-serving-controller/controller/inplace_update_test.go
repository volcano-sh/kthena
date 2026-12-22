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
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const inPlaceTestGroup = "ms-0"

type inPlaceFixture struct {
	controller *ModelServingController
	kubeClient *kubefake.Clientset
	oldMS      *workloadv1alpha1.ModelServing
	newMS      *workloadv1alpha1.ModelServing
	oldRev     string
	newRev     string
}

func newInPlaceModelServing(image string, mutate func(*workloadv1alpha1.ModelServing)) *workloadv1alpha1.ModelServing {
	ms := createStandardModelServing("ms", 1, 1)
	ms.UID = types.UID("ms-uid")
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = image
	ms.Spec.RolloutStrategy = &workloadv1alpha1.RolloutStrategy{
		Type:                       workloadv1alpha1.ServingGroupRollingUpdate,
		UpdateMethod:               workloadv1alpha1.InPlaceUpdateMethod,
		RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: ptr.To(intstr.FromInt(1))},
	}
	if mutate != nil {
		mutate(ms)
	}
	return ms
}

// newInPlaceFixture stores a v1 ServingGroup whose only Pod runs oldMS, and returns
// a controller that is asked to roll it out to newMS.
func newInPlaceFixture(t *testing.T, newMutate func(*workloadv1alpha1.ModelServing), podMutate func(*corev1.Pod)) *inPlaceFixture {
	t.Helper()
	kubeClient := kubefake.NewSimpleClientset()
	trackPodGeneration(kubeClient)
	controller, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	controller.store = datastore.New()

	oldMS := newInPlaceModelServing("img:v1", nil)
	newMS := newInPlaceModelServing("img:v2", newMutate)
	f := &inPlaceFixture{
		controller: controller,
		kubeClient: kubeClient,
		oldMS:      oldMS,
		newMS:      newMS,
		oldRev:     utils.ModelServingRevision(oldMS),
		newRev:     utils.ModelServingRevision(newMS),
	}

	_, err = utils.CreateControllerRevision(context.Background(), kubeClient, oldMS, f.oldRev, oldMS.Spec.Template.Roles)
	require.NoError(t, err)

	name := utils.GetNamespaceName(oldMS)
	controller.store.AddServingGroup(name, 0, f.oldRev)
	require.NoError(t, controller.store.UpdateServingGroupStatus(name, inPlaceTestGroup, datastore.ServingGroupRunning))
	// A real ServingGroup has Role records before any member can complete.
	f.addRunningRole(t)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "ms-0-prefill-0-0",
			UID:       "pod-uid",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: "ms",
				workloadv1alpha1.GroupNameLabelKey:        inPlaceTestGroup,
				workloadv1alpha1.RoleLabelKey:             "prefill",
				workloadv1alpha1.RoleIDKey:                "prefill-0",
				workloadv1alpha1.EntryLabelKey:            utils.Entry,
				workloadv1alpha1.RevisionLabelKey:         f.oldRev,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
				Kind:       workloadv1alpha1.ModelServingKind.Kind,
				Name:       "ms",
				UID:        oldMS.UID,
			}},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers:    []corev1.Container{{Name: "prefill-container", Image: "img:v1"}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "prefill-container", Image: "img:v1", ImageID: "id-v1", ContainerID: "containerd://old"}},
		},
	}
	if podMutate != nil {
		podMutate(pod)
	}
	created, err := kubeClient.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, controller.podsInformer.GetIndexer().Add(created))
	return f
}

// syncPodFromAPI refreshes the informer cache from the fake API server.
func (f *inPlaceFixture) syncPodFromAPI(t *testing.T) *corev1.Pod {
	t.Helper()
	pod, err := f.kubeClient.CoreV1().Pods("default").Get(context.Background(), "ms-0-prefill-0-0", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, f.controller.podsInformer.GetIndexer().Update(pod))
	return pod
}

// trackPodGeneration makes the fake API server create Pods the way a cluster with Pod
// generation tracking (Kubernetes 1.34+) reports them once kubelet synced them.
// In-place updates fall back to recreating Pods that do not report it. The fake never
// bumps the generation, so kubelet always counts as having observed the latest spec.
func trackPodGeneration(client *kubefake.Clientset) {
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if pod, ok := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod); ok && pod.Generation == 0 {
			pod.Generation, pod.Status.ObservedGeneration = 1, 1
		}
		return false, nil, nil
	})
}

// kubeletRestart simulates kubelet restarting the container on the given image.
func kubeletRestart(image, imageID string) func(*corev1.ContainerStatus) {
	return func(status *corev1.ContainerStatus) {
		status.RestartCount++
		status.ContainerID = "containerd://" + imageID
		status.Image = image
		status.ImageID = imageID
	}
}

func TestUpdateServingGroupInPlaceOrRecreate(t *testing.T) {
	tests := []struct {
		name          string
		newMutate     func(*workloadv1alpha1.ModelServing)
		podMutate     func(*corev1.Pod)
		wantInPlace   bool
		wantRecreated bool
	}{
		{
			name:        "image-only change is patched in place",
			wantInPlace: true,
		},
		{
			name: "non-image change is recreated",
			newMutate: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "A", Value: "B"}}
			},
			wantRecreated: true,
		},
		{
			name: "Recreate update method is recreated",
			newMutate: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.UpdateMethod = workloadv1alpha1.RecreateUpdateMethod
			},
			wantRecreated: true,
		},
		{
			name: "zero maxUnavailable is recreated",
			newMutate: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxUnavailable = ptr.To(intstr.FromInt(0))
			},
			wantRecreated: true,
		},
		{
			name:          "restartPolicy Never is recreated",
			podMutate:     func(pod *corev1.Pod) { pod.Spec.RestartPolicy = corev1.RestartPolicyNever },
			wantRecreated: true,
		},
		{
			name: "container restartPolicy OnFailure is recreated",
			podMutate: func(pod *corev1.Pod) {
				pod.Spec.Containers[0].RestartPolicy = ptr.To(corev1.ContainerRestartPolicyOnFailure)
			},
			wantRecreated: true,
		},
		{
			name: "container restartPolicyRules are recreated",
			podMutate: func(pod *corev1.Pod) {
				pod.Spec.Containers[0].RestartPolicyRules = []corev1.ContainerRestartRule{{
					Action:    corev1.ContainerRestartRuleActionRestart,
					ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{Operator: corev1.ContainerRestartRuleOnExitCodesOpIn, Values: []int32{1}},
				}}
			},
			wantRecreated: true,
		},
		{
			name: "pod of another ModelServing is ignored and the group recreated",
			podMutate: func(pod *corev1.Pod) {
				pod.OwnerReferences[0].UID = "other-uid"
			},
			wantRecreated: true,
		},
		{
			name: "container renamed by admission is recreated",
			podMutate: func(pod *corev1.Pod) {
				pod.Spec.Containers[0].Name = "renamed"
				pod.Status.ContainerStatuses[0].Name = "renamed"
			},
			wantRecreated: true,
		},
		{
			name: "terminating pod waits",
			podMutate: func(pod *corev1.Pod) {
				now := metav1.Now()
				pod.DeletionTimestamp = &now
			},
		},
		{
			name: "kubelet that does not report observedGeneration is recreated",
			podMutate: func(pod *corev1.Pod) {
				pod.Generation, pod.Status.ObservedGeneration = 2, 0
				pod.Status.StartTime = ptr.To(metav1.Now())
			},
			wantRecreated: true,
		},
		{
			name: "pod kubelet has not acknowledged yet waits",
			podMutate: func(pod *corev1.Pod) {
				pod.Generation = 1
				pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
			},
		},
		{
			// A Pod that cannot be scheduled is never acknowledged; fixing its template must
			// still replace it.
			name: "pod kubelet has not acknowledged is recreated when more than images change",
			newMutate: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.Template.Roles[0].EntryTemplate.Spec.NodeSelector = map[string]string{"pool": "gpu"}
			},
			podMutate: func(pod *corev1.Pod) {
				pod.Generation = 1
				pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
			},
			wantRecreated: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, tt.newMutate, tt.podMutate)
			sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}

			require.NoError(t, f.controller.updateServingGroup(context.Background(), f.newMS, sg, f.newRev))

			status := f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(f.newMS), inPlaceTestGroup)
			pod, err := f.kubeClient.CoreV1().Pods("default").Get(context.Background(), "ms-0-prefill-0-0", metav1.GetOptions{})
			require.NoError(t, err)

			assert.Equal(t, tt.wantRecreated, status == datastore.ServingGroupDeleting)
			if !tt.wantInPlace {
				assert.Equal(t, "img:v1", pod.Spec.Containers[0].Image)
				assert.Nil(t, inplace.GetState(pod))
				return
			}
			assert.Equal(t, "img:v2", pod.Spec.Containers[0].Image)
			assert.Equal(t, f.oldRev, utils.ObjectRevision(pod), "revision label flips only on completion")
			state := inplace.GetState(pod)
			require.NotNil(t, state)
			assert.Equal(t, f.newRev, state.Revision)
			assert.Equal(t, map[string]inplace.PatchedContainer{
				"prefill-container": {Image: "img:v2", PrevContainerID: "containerd://old", PrevImageID: "id-v1"},
			}, state.Patched)
			assert.Equal(t, map[string]int32{"prefill-container": 1}, state.Expected)
			assert.Equal(t, datastore.ServingGroupCreating, status, "group must count against the unavailable budget")
		})
	}
}

func TestSyncInPlaceUpdates(t *testing.T) {
	tests := []struct {
		name        string
		startedAgo  time.Duration
		policy      workloadv1alpha1.RecoveryPolicy
		grace       *int64
		status      func(*corev1.ContainerStatus)
		wantFlipped bool
	}{
		{
			name:       "extra crash on the target image waits for recovery",
			startedAgo: time.Minute,
			status: func(s *corev1.ContainerStatus) {
				kubeletRestart("img:v2", "id-v2")(s)
				kubeletRestart("img:v2", "id-v2b")(s)
			},
		},
		{
			name:       "extra crash on the target image completes with recoveryPolicy None",
			startedAgo: time.Minute,
			policy:     workloadv1alpha1.NoneRestartPolicy,
			status: func(s *corev1.ContainerStatus) {
				kubeletRestart("img:v2", "id-v2")(s)
				kubeletRestart("img:v2", "id-v2b")(s)
			},
			wantFlipped: true,
		},
		{
			name:       "extra crash on the target image completes with grace -1",
			startedAgo: time.Minute,
			grace:      ptr.To[int64](-1),
			status: func(s *corev1.ContainerStatus) {
				kubeletRestart("img:v2", "id-v2")(s)
				kubeletRestart("img:v2", "id-v2b")(s)
			},
			wantFlipped: true,
		},
		{
			name:        "restarted and ready flips the revision",
			startedAgo:  time.Minute,
			status:      kubeletRestart("img:v2", "id-v2"),
			wantFlipped: true,
		},
		{
			name:        "runtime reports a normalized image name",
			startedAgo:  time.Minute,
			status:      kubeletRestart("docker.io/library/img:v2", "id-v2"),
			wantFlipped: true,
		},
		{
			name:       "stale ready without restart keeps waiting",
			startedAgo: time.Minute,
		},
		{
			name:       "crash of the old image is not completion",
			startedAgo: time.Minute,
			status:     kubeletRestart("img:v1", "id-v1"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
				if tt.policy != "" {
					ms.Spec.RecoveryPolicy = tt.policy
				}
				ms.Spec.Template.RestartGracePeriodSeconds = tt.grace
			}, nil)
			ctx := context.Background()
			sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
			require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))

			// Simulate a controller restart: only Pod state survives.
			pod := f.syncPodFromAPI(t)
			state := inplace.GetState(pod)
			state.StartedAt = metav1.NewTime(time.Now().Add(-tt.startedAgo))
			pod = pod.DeepCopy()
			pod.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey] = marshalState(t, state)
			if tt.status != nil {
				tt.status(&pod.Status.ContainerStatuses[0])
			}
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			_, err := f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.syncPodFromAPI(t)

			require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))

			got, err := f.kubeClient.CoreV1().Pods("default").Get(ctx, pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantFlipped, utils.ObjectRevision(got) == f.newRev)
			assert.Equal(t, tt.wantFlipped, !inplace.InProgress(got))
			if tt.wantFlipped {
				revision, ok := f.controller.store.GetServingGroupRevision(utils.GetNamespaceName(f.newMS), inPlaceTestGroup)
				assert.True(t, ok)
				assert.Equal(t, f.newRev, revision)
				if !recoveryDisabled(f.newMS) {
					assert.False(t, inplace.HasUnexpectedRestart(got), "the expected restart must not trigger recovery")
				}
			}
		})
	}
}

func TestSurgeDisabledWhileUpdatingInPlace(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*workloadv1alpha1.ModelServing)
		wantInUse bool
	}{
		{name: "InPlace with unavailable budget", wantInUse: true},
		{
			name: "InPlace without unavailable budget keeps surge path",
			mutate: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxUnavailable = ptr.To(intstr.FromInt(0))
			},
		},
		{
			name: "Recreate keeps surge path",
			mutate: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.UpdateMethod = workloadv1alpha1.RecreateUpdateMethod
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, tt.mutate, nil)
			assert.Equal(t, tt.wantInUse, !f.controller.rolloutRecreatesUnit(f.newMS, nil, ""))
		})
	}
}

func TestUpdatePodDoesNotRecoverInPlaceUpdatingPod(t *testing.T) {
	f := newInPlaceFixture(t, nil, nil)
	ctx := context.Background()
	f.controller.initialSync.Store(true)
	require.NoError(t, f.controller.modelServingsInformer.GetIndexer().Add(f.newMS))

	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
	require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))
	pod := f.syncPodFromAPI(t)
	kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}

	f.controller.updatePod(nil, pod)

	assert.Equal(t, datastore.ServingGroupCreating, f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(f.newMS), inPlaceTestGroup))
	_, loaded := f.controller.graceMap.Load(getPodGracePeriodKey(pod))
	assert.False(t, loaded, "an expected restart must not enter the recovery grace period")
}

func marshalState(t *testing.T, state *inplace.State) string {
	t.Helper()
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	return string(raw)
}

func roleModeMutate(maxUnavailable int, extra func(*workloadv1alpha1.ModelServing)) func(*workloadv1alpha1.ModelServing) {
	return func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.RolloutStrategy.Type = workloadv1alpha1.RoleRollingUpdate
		ms.Spec.RolloutStrategy.RollingUpdateConfiguration = nil
		ms.Spec.Template.Roles[0].MaxUnavailable = ptr.To(intstr.FromInt(maxUnavailable))
		if extra != nil {
			extra(ms)
		}
	}
}

func (f *inPlaceFixture) addRunningRole(t *testing.T) {
	t.Helper()
	name := utils.GetNamespaceName(f.oldMS)
	f.controller.store.AddRole(name, inPlaceTestGroup, "prefill", "prefill-0", f.oldRev, utils.CalRoleTemplateHash(f.oldMS.Spec.Template.Roles[0]))
	require.NoError(t, f.controller.store.UpdateRoleStatus(name, inPlaceTestGroup, "prefill", "prefill-0", datastore.RoleRunning))
}

func (f *inPlaceFixture) roleStatus() datastore.RoleStatus {
	return f.controller.store.GetRoleStatus(utils.GetNamespaceName(f.newMS), inPlaceTestGroup, "prefill", "prefill-0")
}

func TestUpdateRoleInPlaceOrRecreate(t *testing.T) {
	tests := []struct {
		name          string
		newMutate     func(*workloadv1alpha1.ModelServing)
		wantInPlace   bool
		wantRecreated bool
	}{
		{
			name:        "image-only change is patched in place",
			newMutate:   roleModeMutate(1, nil),
			wantInPlace: true,
		},
		{
			name: "non-image change is recreated",
			newMutate: roleModeMutate(1, func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "A", Value: "B"}}
			}),
			wantRecreated: true,
		},
		{
			name:          "role maxUnavailable 0 is recreated",
			newMutate:     roleModeMutate(0, nil),
			wantRecreated: true,
		},
		{
			name: "Recreate update method is recreated",
			newMutate: roleModeMutate(1, func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.UpdateMethod = workloadv1alpha1.RecreateUpdateMethod
			}),
			wantRecreated: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, tt.newMutate, nil)
			f.addRunningRole(t)

			require.NoError(t, f.controller.updateRole(context.Background(), f.newMS, inPlaceTestGroup, "prefill", "prefill-0", f.newRev))

			pod, err := f.kubeClient.CoreV1().Pods("default").Get(context.Background(), "ms-0-prefill-0-0", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantRecreated, f.roleStatus() == datastore.RoleDeleting)
			if !tt.wantInPlace {
				assert.Equal(t, "img:v1", pod.Spec.Containers[0].Image)
				assert.Nil(t, inplace.GetState(pod))
				return
			}
			assert.Equal(t, "img:v2", pod.Spec.Containers[0].Image)
			assert.Equal(t, f.oldRev, utils.ObjectRevision(pod))
			assert.True(t, inplace.InProgress(pod))
			assert.Equal(t, datastore.RoleCreating, f.roleStatus(), "role must count against its unavailable budget")
		})
	}
}

// restartScopeModelServing has a prefill Role with prefillWorkers workers and, when
// decodeWorkers is set, a decode Role whose images never change.
func restartScopeModelServing(image string, strategy workloadv1alpha1.RolloutStrategyType, policy workloadv1alpha1.RecoveryPolicy, grace *int64, prefillWorkers int32, decodeWorkers *int32) *workloadv1alpha1.ModelServing {
	ms := newInPlaceModelServing(image, nil)
	if strategy == workloadv1alpha1.RoleRollingUpdate {
		roleModeMutate(1, nil)(ms)
	}
	ms.Spec.RecoveryPolicy = policy
	ms.Spec.Template.RestartGracePeriodSeconds = grace
	prefill := &ms.Spec.Template.Roles[0]
	prefill.EntryTemplate.Spec.RestartPolicy = corev1.RestartPolicyAlways
	if prefillWorkers > 0 {
		prefill.WorkerReplicas = prefillWorkers
		prefill.WorkerTemplate = prefill.EntryTemplate.DeepCopy()
	}
	if decodeWorkers != nil {
		decode := workloadv1alpha1.Role{
			Name:           "decode",
			Replicas:       ptr.To[int32](1),
			WorkerReplicas: *decodeWorkers,
			EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyAlways,
				Containers:    []corev1.Container{{Name: "decode-container", Image: "img:decode"}},
			}},
		}
		if *decodeWorkers > 0 {
			decode.WorkerTemplate = decode.EntryTemplate.DeepCopy()
		}
		ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, decode)
	}
	return ms
}

// seedRunningServingGroup stores ServingGroup 0 of ms as Running with all its Pods Ready,
// and returns its revision.
func seedRunningServingGroup(t *testing.T, c *ModelServingController, kubeClient *kubefake.Clientset, ms *workloadv1alpha1.ModelServing) string {
	t.Helper()
	ctx := context.Background()
	data, err := utils.BuildRevisionData(ms)
	require.NoError(t, err)
	cr, _, err := utils.RecordModelServingRevision(ctx, kubeClient, ms, data)
	require.NoError(t, err)
	revision := cr.Labels[utils.ControllerRevisionRevisionLabelKey]
	key := utils.GetNamespaceName(ms)
	c.store.AddServingGroup(key, 0, revision)
	require.NoError(t, c.store.UpdateServingGroupStatus(key, inPlaceTestGroup, datastore.ServingGroupRunning))
	for _, role := range ms.Spec.Template.Roles {
		hash, err := utils.RoleRevisionHash(ms, role.Name)
		require.NoError(t, err)
		roleID := utils.GenerateRoleID(role.Name, 0)
		c.store.AddRole(key, inPlaceTestGroup, role.Name, roleID, revision, hash)
		require.NoError(t, c.store.UpdateRoleStatus(key, inPlaceTestGroup, role.Name, roleID, datastore.RoleRunning))
		pods := []*corev1.Pod{utils.GenerateEntryPod(role, ms, inPlaceTestGroup, roleID, revision, hash)}
		for worker := 1; worker <= int(role.WorkerReplicas); worker++ {
			pods = append(pods, utils.GenerateWorkerPod(role, ms, inPlaceTestGroup, roleID, worker, revision, hash))
		}
		for _, pod := range pods {
			pod.UID = types.UID(pod.Name)
			pod.Generation = 1
			pod.Status = corev1.PodStatus{
				Phase:              corev1.PodRunning,
				ObservedGeneration: 1,
				Conditions:         []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, ObservedGeneration: 1}},
			}
			for _, container := range pod.Spec.Containers {
				pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
					Name: container.Name, Image: container.Image, ImageID: "id-" + container.Image, ContainerID: "containerd://" + pod.Name, Ready: true,
				})
			}
			created, err := kubeClient.CoreV1().Pods(ms.Namespace).Create(ctx, pod, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.podsInformer.GetIndexer().Add(created))
		}
	}
	return revision
}

// RoleRecreate and ServingGroupRecreate restart all Pods of a Role or ServingGroup together.
// An in-place update restarts Pods one by one, so it may only restart a Pod that is alone
// in that scope; otherwise the unit is recreated, as with the Recreate method.
func TestRecoveryPolicyDecidesWhichPodsUpdateInPlace(t *testing.T) {
	groupMode, roleMode := workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRollingUpdate
	tests := []struct {
		name           string
		strategy       workloadv1alpha1.RolloutStrategyType
		policy         workloadv1alpha1.RecoveryPolicy
		grace          *int64
		prefillWorkers int32
		decodeWorkers  *int32
		// wantUsable is whether in-place updates are used at all (they disable surge).
		wantUsable   bool
		wantInPlace  bool
		wantFallback string
	}{
		{name: "RoleRecreate, Role without workers", strategy: groupMode, policy: workloadv1alpha1.RoleRecreate, wantUsable: true, wantInPlace: true},
		{
			name: "RoleRecreate, every Role has workers", strategy: groupMode, policy: workloadv1alpha1.RoleRecreate, prefillWorkers: 1,
			wantFallback: "recoveryPolicy RoleRecreate restarts all Pods of Role prefill together",
		},
		{
			name: "default empty recoveryPolicy, Role with workers", strategy: groupMode, prefillWorkers: 1,
			wantFallback: "recoveryPolicy RoleRecreate restarts all Pods of Role prefill together",
		},
		{
			name: "RoleRecreate, the changed Role has workers", strategy: groupMode, policy: workloadv1alpha1.RoleRecreate, prefillWorkers: 1, decodeWorkers: ptr.To[int32](0),
			wantFallback: "recoveryPolicy RoleRecreate restarts all Pods of Role prefill together",
		},
		{name: "RoleRecreate, only a Role without workers changes", strategy: groupMode, policy: workloadv1alpha1.RoleRecreate, decodeWorkers: ptr.To[int32](1), wantUsable: true, wantInPlace: true},
		{name: "ServingGroupRecreate, ServingGroup of one Pod", strategy: groupMode, policy: workloadv1alpha1.ServingGroupRecreate, wantUsable: true, wantInPlace: true},
		{
			name: "ServingGroupRecreate, ServingGroup of more Pods", strategy: groupMode, policy: workloadv1alpha1.ServingGroupRecreate, decodeWorkers: ptr.To[int32](0),
			wantFallback: "recoveryPolicy ServingGroupRecreate restarts all Pods of a ServingGroup together",
		},
		{name: "None, Role with workers", strategy: groupMode, policy: workloadv1alpha1.NoneRestartPolicy, prefillWorkers: 1, wantUsable: true, wantInPlace: true},
		{
			name: "restartGracePeriodSeconds -1 with RoleRecreate, Role with workers", strategy: groupMode, policy: workloadv1alpha1.RoleRecreate, grace: ptr.To[int64](-1), prefillWorkers: 1,
			wantFallback: "recoveryPolicy RoleRecreate restarts all Pods of Role prefill together",
		},
		{
			name: "RoleRollingUpdate, RoleRecreate, Role with workers", strategy: roleMode, policy: workloadv1alpha1.RoleRecreate, prefillWorkers: 1, decodeWorkers: ptr.To[int32](0),
			wantFallback: "recoveryPolicy RoleRecreate restarts all Pods of Role prefill together",
		},
		{name: "RoleRollingUpdate, RoleRecreate, Role without workers", strategy: roleMode, policy: workloadv1alpha1.RoleRecreate, decodeWorkers: ptr.To[int32](1), wantUsable: true, wantInPlace: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			trackPodGeneration(kubeClient)
			c, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(), nil, apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			c.store = datastore.New()
			events := record.NewFakeRecorder(16)
			c.recorder = events
			oldMS := restartScopeModelServing("img:v1", tt.strategy, tt.policy, tt.grace, tt.prefillWorkers, tt.decodeWorkers)
			newMS := restartScopeModelServing("img:v2", tt.strategy, tt.policy, tt.grace, tt.prefillWorkers, tt.decodeWorkers)
			oldRev := seedRunningServingGroup(t, c, kubeClient, oldMS)
			newRev := utils.ModelServingRevision(newMS)
			ctx, key := c.withRevisionHistory(context.Background(), newMS), utils.GetNamespaceName(newMS)

			if tt.strategy == roleMode {
				assert.Equal(t, tt.wantUsable, !c.rolloutRecreatesUnit(newMS, nil, "prefill"))
				require.NoError(t, c.updateRole(ctx, newMS, inPlaceTestGroup, "prefill", "prefill-0", newRev))
				assert.Equal(t, !tt.wantInPlace, c.store.GetRoleStatus(key, inPlaceTestGroup, "prefill", "prefill-0") == datastore.RoleDeleting)
			} else {
				sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: oldRev, Status: datastore.ServingGroupRunning}
				assert.Equal(t, tt.wantUsable, c.outdatedGroupsUseInPlaceUpdate(ctx, newMS, []datastore.ServingGroup{sg}, newRev, 0))
				require.NoError(t, c.updateServingGroup(ctx, newMS, sg, newRev))
				assert.Equal(t, !tt.wantInPlace, c.store.GetServingGroupStatus(key, inPlaceTestGroup) == datastore.ServingGroupDeleting)
			}
			pods, err := kubeClient.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			for _, pod := range pods.Items {
				if utils.GetRoleName(&pod) != "prefill" {
					assert.Equal(t, "img:decode", pod.Spec.Containers[0].Image, "the unchanged Role is not restarted")
					continue
				}
				if tt.wantInPlace {
					assert.Equal(t, "img:v2", pod.Spec.Containers[0].Image, pod.Name)
					assert.Equal(t, newRev, inplace.GetState(&pod).Revision, pod.Name)
				} else {
					assert.Nil(t, inplace.GetState(&pod), pod.Name)
				}
			}
			var fallbacks []string
			for len(events.Events) > 0 {
				if event := <-events.Events; strings.Contains(event, "InPlaceUpdateFallback") {
					fallbacks = append(fallbacks, event)
				}
			}
			if tt.wantFallback == "" {
				assert.Empty(t, fallbacks)
			} else if assert.Len(t, fallbacks, 1) {
				assert.Contains(t, fallbacks[0], tt.wantFallback)
			}
		})
	}
}

// TestManageRollingUpdateInPlaceEndToEnd drives the whole rollout through
// manageRollingUpdate: start, a stale reconcile, the container restart, and completion.
func TestManageRollingUpdateInPlaceEndToEnd(t *testing.T) {
	tests := []struct {
		name      string
		newMutate func(*workloadv1alpha1.ModelServing)
		roleMode  bool
	}{
		{name: "ServingGroupRollingUpdate"},
		{name: "RoleRollingUpdate", newMutate: roleModeMutate(1, nil), roleMode: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, tt.newMutate, nil)
			ctx := context.Background()
			name := utils.GetNamespaceName(f.newMS)
			if tt.roleMode {
				f.addRunningRole(t)
			}

			require.NoError(t, f.controller.manageRollingUpdateWithPolicy(ctx, f.newMS, f.newRev, &roleRolloutPolicy{}))
			pod := f.syncPodFromAPI(t)
			assert.Equal(t, "img:v2", pod.Spec.Containers[0].Image)
			assert.True(t, inplace.InProgress(pod))
			resourceVersion := pod.ResourceVersion

			// Nothing has restarted yet: reconciling again must neither re-patch nor flip.
			require.NoError(t, f.controller.manageRollingUpdateWithPolicy(ctx, f.newMS, f.newRev, &roleRolloutPolicy{}))
			pod = f.syncPodFromAPI(t)
			assert.Equal(t, resourceVersion, pod.ResourceVersion)
			assert.Equal(t, f.oldRev, utils.ObjectRevision(pod))

			// kubelet restarts the container and the Pod becomes Ready again.
			pod = pod.DeepCopy()
			kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			_, err := f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
			require.NoError(t, err)
			f.syncPodFromAPI(t)

			require.NoError(t, f.controller.manageRollingUpdateWithPolicy(ctx, f.newMS, f.newRev, &roleRolloutPolicy{}))
			pod = f.syncPodFromAPI(t)
			assert.Equal(t, f.newRev, utils.ObjectRevision(pod))
			assert.False(t, inplace.InProgress(pod))
			assert.False(t, inplace.HasUnexpectedRestart(pod))
			if tt.roleMode {
				hash, err := utils.RoleRevisionHash(f.newMS, "prefill")
				require.NoError(t, err)
				assert.Equal(t, hash, utils.ObjectRoleTemplateHash(pod))
				roles, err := f.controller.store.GetRoleList(name, inPlaceTestGroup, "prefill")
				require.NoError(t, err)
				require.Len(t, roles, 1)
				assert.Equal(t, f.newRev, roles[0].Revision)
			} else {
				revision, ok := f.controller.store.GetServingGroupRevision(name, inPlaceTestGroup)
				assert.True(t, ok)
				assert.Equal(t, f.newRev, revision)
			}
			assert.NotEqual(t, datastore.ServingGroupDeleting, f.controller.store.GetServingGroupStatus(name, inPlaceTestGroup))
		})
	}
}

func podDeleted(f *inPlaceFixture) bool {
	for _, action := range f.kubeClient.Actions() {
		if action.Matches("delete", "pods") {
			return true
		}
	}
	return false
}

// expireInPlaceDeadline makes the unfinished update of the fixture Pod older than its deadline.
func expireInPlaceDeadline(t *testing.T, f *inPlaceFixture) {
	t.Helper()
	pod := f.syncPodFromAPI(t).DeepCopy()
	state := inplace.GetState(pod)
	state.StartedAt = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	pod.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey] = marshalState(t, state)
	_, err := f.kubeClient.CoreV1().Pods("default").Update(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.syncPodFromAPI(t)
}

func TestInPlaceDeadlineFollowsRecoveryPolicy(t *testing.T) {
	tests := []struct {
		name       string
		roleMode   bool
		policy     workloadv1alpha1.RecoveryPolicy
		grace      *int64
		wantDelete bool
	}{
		{name: "ServingGroup update, RoleRecreate", policy: workloadv1alpha1.RoleRecreate, wantDelete: true},
		{name: "ServingGroup update, ServingGroupRecreate", policy: workloadv1alpha1.ServingGroupRecreate, wantDelete: true},
		{name: "ServingGroup update, None", policy: workloadv1alpha1.NoneRestartPolicy},
		{name: "ServingGroup update, RoleRecreate with grace -1", policy: workloadv1alpha1.RoleRecreate, grace: ptr.To[int64](-1)},
		{name: "Role update, RoleRecreate", roleMode: true, policy: workloadv1alpha1.RoleRecreate, wantDelete: true},
		{name: "Role update, ServingGroupRecreate", roleMode: true, policy: workloadv1alpha1.ServingGroupRecreate, wantDelete: true},
		{name: "Role update, None", roleMode: true, policy: workloadv1alpha1.NoneRestartPolicy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mutate := func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
				ms.Spec.RecoveryPolicy = tt.policy
				ms.Spec.Template.RestartGracePeriodSeconds = tt.grace
			}
			if tt.roleMode {
				mutate = roleModeMutate(1, mutate)
			}
			f := newInPlaceFixture(t, mutate, nil)
			ctx := context.Background()
			if tt.roleMode {
				f.addRunningRole(t)
				require.NoError(t, f.controller.updateRole(ctx, f.newMS, inPlaceTestGroup, "prefill", "prefill-0", f.newRev))
			} else {
				sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
				require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))
			}
			expireInPlaceDeadline(t, f)

			require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))

			if tt.wantDelete {
				assert.Eventually(t, func() bool { return podDeleted(f) }, 5*time.Second, 20*time.Millisecond, "the stuck Pod is handled as an error Pod")
			} else {
				assert.Never(t, func() bool { return podDeleted(f) }, 300*time.Millisecond, 20*time.Millisecond, "disabled recovery must leave the Pod alone")
				assert.True(t, inplace.InProgress(f.syncPodFromAPI(t)))
			}
		})
	}
}

func TestUpdatePodRecoversCrashDuringInPlaceUpdate(t *testing.T) {
	f := newInPlaceFixture(t, nil, nil)
	ctx := context.Background()
	f.controller.initialSync.Store(true)
	require.NoError(t, f.controller.modelServingsInformer.GetIndexer().Add(f.newMS))
	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
	require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))

	pod := f.syncPodFromAPI(t)
	// One restart for the update and one crash on top of it.
	kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
	kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	require.True(t, inplace.HasUnexpectedRestart(pod))

	f.controller.updatePod(nil, pod)

	assert.Eventually(t, func() bool {
		for _, action := range f.kubeClient.Actions() {
			if action.Matches("delete", "pods") {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "a crash during the update must trigger recovery")
}

func TestUpdateServingGroupRevisionLookup(t *testing.T) {
	tests := []struct {
		name          string
		prepare       func(f *inPlaceFixture)
		wantErr       bool
		wantInPlace   bool
		wantRecreated bool
	}{
		{
			name: "API error is retried, not recreated",
			prepare: func(f *inPlaceFixture) {
				f.kubeClient.PrependReactor("get", "controllerrevisions", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("etcd timeout")
				})
			},
			wantErr: true,
		},
		{
			name: "missing source revision pauses the unit",
			prepare: func(f *inPlaceFixture) {
				require.NoError(t, f.kubeClient.AppsV1().ControllerRevisions("default").Delete(context.Background(),
					utils.GenerateControllerRevisionName("ms", f.oldRev), metav1.DeleteOptions{}))
			},
			wantErr: true,
		},
		{
			name: "existing target revision with other replicas does not block the update",
			prepare: func(f *inPlaceFixture) {
				other := f.newMS.DeepCopy()
				other.Spec.Template.Roles[0].Replicas = ptr.To[int32](5)
				_, err := utils.CreateControllerRevision(context.Background(), f.kubeClient, other, f.newRev, other.Spec.Template.Roles)
				require.NoError(t, err)
			},
			wantInPlace: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, nil, nil)
			tt.prepare(f)
			sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}

			err := f.controller.updateServingGroup(context.Background(), f.newMS, sg, f.newRev)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			status := f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(f.newMS), inPlaceTestGroup)
			assert.Equal(t, tt.wantRecreated, status == datastore.ServingGroupDeleting)
			pod := f.syncPodFromAPI(t)
			assert.Equal(t, tt.wantInPlace, inplace.InProgress(pod))
		})
	}
}

func TestRevertedUnitIsRecreatedUnlessFinished(t *testing.T) {
	tests := []struct {
		name           string
		restartedOnNew bool
	}{
		{name: "kubelet has not replaced the container yet"},
		{name: "kubelet already runs the new image", restartedOnNew: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, nil, nil)
			ctx := context.Background()
			sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
			require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))
			if tt.restartedOnNew {
				pod := f.syncPodFromAPI(t).DeepCopy()
				kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
				_, err := f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			f.syncPodFromAPI(t)

			// The spec is reverted while the unit is updated in place.
			require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.oldMS, f.oldRev))

			status := f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(f.oldMS), inPlaceTestGroup)
			pod := f.syncPodFromAPI(t)
			if !tt.restartedOnNew {
				assert.Equal(t, datastore.ServingGroupDeleting, status, "an unfinished update is not redirected, its unit is recreated")
				assert.Equal(t, "img:v2", pod.Spec.Containers[0].Image)
				return
			}
			// The finished unit completes on its own target; the rollout then moves it
			// back to the old images like any other outdated unit.
			assert.NotEqual(t, datastore.ServingGroupDeleting, status)
			assert.False(t, inplace.InProgress(pod))
			assert.Equal(t, f.newRev, utils.ObjectRevision(pod))
			assert.False(t, podDeleted(f))
		})
	}
}

func TestSyncInPlaceUpdatesRepairsStoreAfterLostCompleteResponse(t *testing.T) {
	tests := []struct {
		name      string
		specMoved bool
	}{
		{name: "target is desired"},
		{name: "spec moved on after the update completed", specMoved: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, nil, nil)
			ctx := context.Background()
			sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
			require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))

			// The Complete patch reached the API server, but the controller never recorded it.
			pod := f.syncPodFromAPI(t)
			kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
			require.NoError(t, inplace.CompleteUpdate(ctx, f.kubeClient, pod, f.newRev, ""))
			f.syncPodFromAPI(t)
			revision, _ := f.controller.store.GetServingGroupRevision(utils.GetNamespaceName(f.newMS), inPlaceTestGroup)
			require.Equal(t, f.oldRev, revision)

			desired, desiredRev := f.newMS, f.newRev
			if tt.specMoved {
				desired = newInPlaceModelServing("img:v3", nil)
				desiredRev = utils.ModelServingRevision(desired)
			}
			require.NoError(t, f.controller.syncInPlaceUpdates(ctx, desired, desiredRev))

			revision, _ = f.controller.store.GetServingGroupRevision(utils.GetNamespaceName(f.newMS), inPlaceTestGroup)
			assert.Equal(t, f.newRev, revision, "the store follows the revision the Pods were flipped to")
		})
	}
}

func TestSyncInPlaceUpdatesStillRunsAfterSwitchToRecreate(t *testing.T) {
	f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
	}, nil)
	ctx := context.Background()
	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
	require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))
	expireInPlaceDeadline(t, f)

	switched := f.newMS.DeepCopy()
	switched.Spec.RolloutStrategy.UpdateMethod = workloadv1alpha1.RecreateUpdateMethod
	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, switched, f.newRev))

	assert.Eventually(t, func() bool { return podDeleted(f) }, 5*time.Second, 20*time.Millisecond)
}

func TestRetargetedUnitFinishesItsOwnUpdate(t *testing.T) {
	tests := []struct {
		name         string
		policy       workloadv1alpha1.RecoveryPolicy
		finished     bool
		wantComplete bool
	}{
		{name: "stuck unit, RoleRecreate", policy: workloadv1alpha1.RoleRecreate},
		{name: "stuck unit, None", policy: workloadv1alpha1.NoneRestartPolicy},
		{name: "unit that finished is completed on its own target", policy: workloadv1alpha1.RoleRecreate, finished: true, wantComplete: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
				ms.Spec.RecoveryPolicy = tt.policy
			}, nil)
			ctx := context.Background()
			sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
			require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))
			if tt.finished {
				pod := f.syncPodFromAPI(t).DeepCopy()
				kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				_, err := f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			expireInPlaceDeadline(t, f)

			// The spec moves on to a third revision that no rollout selects (partition).
			third := newInPlaceModelServing("img:v3", func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
				ms.Spec.RecoveryPolicy = tt.policy
			})
			thirdRev := utils.ModelServingRevision(third)
			require.NotEqual(t, f.newRev, thirdRev)

			require.NoError(t, f.controller.syncInPlaceUpdates(ctx, third, thirdRev))

			status := f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(third), inPlaceTestGroup)
			if !tt.wantComplete {
				assert.Equal(t, datastore.ServingGroupDeleting, status, "an unfinished update the spec moved away from is recreated, whatever recoveryPolicy says")
				return
			}
			assert.NotEqual(t, datastore.ServingGroupDeleting, status)
			assert.Never(t, func() bool { return podDeleted(f) }, 300*time.Millisecond, 20*time.Millisecond)
			pod := f.syncPodFromAPI(t)
			// Labels and store describe what the Pod runs: the target of its own update,
			// not the desired revision. The rollout updates it again from there.
			wantHash, err := utils.RoleRevisionHash(f.newMS, "prefill")
			require.NoError(t, err)
			assert.False(t, inplace.InProgress(pod))
			assert.Equal(t, f.newRev, utils.ObjectRevision(pod))
			assert.Equal(t, wantHash, utils.ObjectRoleTemplateHash(pod))
			name := utils.GetNamespaceName(f.newMS)
			groupRevision, _ := f.controller.store.GetServingGroupRevision(name, inPlaceTestGroup)
			assert.Equal(t, f.newRev, groupRevision)
			roles, err := f.controller.store.GetRoleList(name, inPlaceTestGroup, "prefill")
			require.NoError(t, err)
			require.Len(t, roles, 1)
			assert.Equal(t, f.newRev, roles[0].Revision)
			assert.Equal(t, wantHash, roles[0].RoleTemplateHash)
		})
	}
}

func TestUnitCompletedOnStaleTargetIsUpdatedAgainInLaterRound(t *testing.T) {
	f := newInPlaceFixture(t, nil, nil)
	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
	require.NoError(t, f.controller.updateServingGroup(context.Background(), f.newMS, sg, f.newRev))
	pod := f.syncPodFromAPI(t).DeepCopy()
	kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
	_, err := f.kubeClient.CoreV1().Pods("default").Update(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.syncPodFromAPI(t)
	third := newInPlaceModelServing("img:v3", nil)
	thirdRev := utils.ModelServingRevision(third)

	// One round completes the unit on v2, which makes it outdated for the rollout right away.
	ctx := withPodWrites(context.Background())
	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, third, thirdRev))
	completed := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.newRev, Status: datastore.ServingGroupRunning}
	require.NoError(t, f.controller.updateServingGroup(ctx, third, completed, thirdRev), "the cached Pod predates the completion")
	got, err := f.kubeClient.CoreV1().Pods("default").Get(ctx, pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, f.newRev, utils.ObjectRevision(got))
	require.False(t, inplace.InProgress(got))

	// The next round starts the update to v3 from the completed Pod.
	f.syncPodFromAPI(t)
	require.NoError(t, f.controller.updateServingGroup(withPodWrites(context.Background()), third, completed, thirdRev))
	got = f.syncPodFromAPI(t)
	assert.Equal(t, "img:v3", got.Spec.Containers[0].Image)
	assert.Equal(t, thirdRev, inplace.GetState(got).Revision)
	assert.Equal(t, f.newRev, utils.ObjectRevision(got))
	assert.NotEqual(t, datastore.ServingGroupDeleting, f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(third), inPlaceTestGroup), "updated in place, not recreated")
}

func TestRetargetedHalfPatchedUnitHitsDeadline(t *testing.T) {
	f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
		ms.Spec.RecoveryPolicy = workloadv1alpha1.RoleRecreate
	}, nil)
	ctx := context.Background()
	second := f.syncPodFromAPI(t).DeepCopy()
	second.Name, second.UID, second.ResourceVersion = "ms-0-prefill-0-extra", "pod-uid-2", ""
	_, err := f.kubeClient.CoreV1().Pods("default").Create(ctx, second, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.controller.podsInformer.GetIndexer().Add(second))

	// Only the first Pod was patched, and it finished; then the spec moved on to v3.
	_, err = utils.CreateControllerRevision(ctx, f.kubeClient, f.newMS, f.newRev, f.newMS.Spec.Template.Roles)
	require.NoError(t, err)
	_, err = inplace.UpdateImages(ctx, f.kubeClient, f.syncPodFromAPI(t), map[string]string{"prefill-container": "img:v2"}, f.newRev, time.Now())
	require.NoError(t, err)
	pod := f.syncPodFromAPI(t).DeepCopy()
	kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
	_, err = f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	expireInPlaceDeadline(t, f)
	third := newInPlaceModelServing("img:v3", func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
		ms.Spec.RecoveryPolicy = workloadv1alpha1.RoleRecreate
	})
	f.kubeClient.ClearActions()

	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, third, utils.ModelServingRevision(third)))

	assert.Equal(t, datastore.ServingGroupDeleting, f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(third), inPlaceTestGroup),
		"an unfinished update the spec moved away from is recreated, so the never patched Pod is not left behind")
	got, err := f.kubeClient.CoreV1().Pods("default").Get(ctx, second.Name, metav1.GetOptions{})
	if err == nil {
		assert.False(t, inplace.InProgress(got), "the never patched Pod is not patched towards an abandoned revision")
	}
}

func TestUpdateServingGroupAlreadyStartedMakesNoAPICalls(t *testing.T) {
	f := newInPlaceFixture(t, nil, nil)
	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupCreating}
	require.NoError(t, f.controller.updateServingGroup(context.Background(), f.newMS, sg, f.newRev))
	f.syncPodFromAPI(t)
	f.kubeClient.ClearActions()

	require.NoError(t, f.controller.updateServingGroup(context.Background(), f.newMS, sg, f.newRev))

	for _, action := range f.kubeClient.Actions() {
		assert.False(t, action.Matches("get", "controllerrevisions") || action.Matches("patch", "pods"),
			"unexpected %s %s", action.GetVerb(), action.GetResource().Resource)
	}
	assert.True(t, inplace.InProgress(f.syncPodFromAPI(t)))
}

func TestRoleLevelRevertRecreatesUnfinishedRole(t *testing.T) {
	roleHash := utils.CalRoleTemplateHash(newInPlaceModelServing("img:v1", nil).Spec.Template.Roles[0])
	f := newInPlaceFixture(t, roleModeMutate(1, nil), func(pod *corev1.Pod) {
		pod.Labels[workloadv1alpha1.RoleTemplateHashLabelKey] = roleHash
	})
	ctx := context.Background()
	f.addRunningRole(t)
	require.NoError(t, f.controller.updateRole(ctx, f.newMS, inPlaceTestGroup, "prefill", "prefill-0", f.newRev))
	f.syncPodFromAPI(t)

	// The prefill template goes back to v1 while another Role changes, so the overall
	// revision matches neither the Pod's label nor the first target.
	reverted := f.oldMS.DeepCopy()
	reverted.Spec.RolloutStrategy.Type = workloadv1alpha1.RoleRollingUpdate
	other := *reverted.Spec.Template.Roles[0].DeepCopy()
	other.Name = "decode"
	reverted.Spec.Template.Roles = append(reverted.Spec.Template.Roles, other)
	revertedRev := utils.ModelServingRevision(reverted)
	require.NotEqual(t, f.oldRev, revertedRev)

	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, reverted, revertedRev))

	assert.Equal(t, datastore.RoleDeleting, f.roleStatus(), "an unfinished Role update is not redirected, the Role is recreated")
	pod := f.syncPodFromAPI(t)
	assert.Equal(t, f.newRev, inplace.GetState(pod).Revision)
}

func TestPartiallyStartedUnitIsResumed(t *testing.T) {
	f := newInPlaceFixture(t, nil, nil)
	ctx := context.Background()
	second := f.syncPodFromAPI(t).DeepCopy()
	second.Name, second.UID, second.ResourceVersion = "ms-0-prefill-0-extra", "pod-uid-2", ""
	_, err := f.kubeClient.CoreV1().Pods("default").Create(ctx, second, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.controller.podsInformer.GetIndexer().Add(second))

	// Only the first Pod was patched before the second patch failed.
	first := f.syncPodFromAPI(t)
	_, err = inplace.UpdateImages(ctx, f.kubeClient, first, map[string]string{"prefill-container": "img:v2"}, f.newRev, time.Now())
	require.NoError(t, err)
	f.syncPodFromAPI(t)

	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))

	got, err := f.kubeClient.CoreV1().Pods("default").Get(ctx, second.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "img:v2", got.Spec.Containers[0].Image)
	assert.True(t, inplace.InProgress(got))
}

func TestSyncInPlaceUpdatesFailsOnUnknownStoreError(t *testing.T) {
	f := newInPlaceFixture(t, nil, nil)
	f.controller.store = datastore.New()
	require.NoError(t, f.controller.syncInPlaceUpdates(context.Background(), f.newMS, f.newRev), "no ServingGroup yet is not an error")
}

func TestImageRewrittenAfterCreationIsRecreated(t *testing.T) {
	f := newInPlaceFixture(t, nil, func(pod *corev1.Pod) { pod.Spec.Containers[0].Image = "img:webhook" })
	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}

	require.NoError(t, f.controller.updateServingGroup(context.Background(), f.newMS, sg, f.newRev))

	assert.Equal(t, datastore.ServingGroupDeleting, f.controller.store.GetServingGroupStatus(utils.GetNamespaceName(f.newMS), inPlaceTestGroup))
	assert.Nil(t, inplace.GetState(f.syncPodFromAPI(t)))
}

func TestHalfPatchedUnitHitsDeadline(t *testing.T) {
	tests := []struct {
		name         string
		policy       workloadv1alpha1.RecoveryPolicy
		grace        *int64
		wantRecovery bool
	}{
		{name: "RoleRecreate recovers the overdue Pod instead of patching its sibling", policy: workloadv1alpha1.RoleRecreate, wantRecovery: true},
		{name: "None keeps patching", policy: workloadv1alpha1.NoneRestartPolicy},
		{name: "grace -1 keeps patching", policy: workloadv1alpha1.RoleRecreate, grace: ptr.To[int64](-1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
				ms.Spec.RecoveryPolicy = tt.policy
				ms.Spec.Template.RestartGracePeriodSeconds = tt.grace
			}, nil)
			ctx := context.Background()
			second := f.syncPodFromAPI(t).DeepCopy()
			second.Name, second.UID, second.ResourceVersion = "ms-0-prefill-0-extra", "pod-uid-2", ""
			second, err := f.kubeClient.CoreV1().Pods("default").Create(ctx, second, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, f.controller.podsInformer.GetIndexer().Add(second))
			_, err = inplace.UpdateImages(ctx, f.kubeClient, f.syncPodFromAPI(t), map[string]string{"prefill-container": "img:v2"}, f.newRev, time.Now())
			require.NoError(t, err)
			expireInPlaceDeadline(t, f)
			f.kubeClient.ClearActions()

			require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))

			got, err := f.kubeClient.CoreV1().Pods("default").Get(ctx, second.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if tt.wantRecovery {
				assert.Eventually(t, func() bool { return podDeleted(f) }, 5*time.Second, 20*time.Millisecond, "the overdue Pod is handled as an error Pod")
				assert.False(t, inplace.InProgress(got), "a unit that is recreated anyway is not patched further")
				return
			}
			assert.False(t, podDeleted(f))
			assert.True(t, inplace.InProgress(got), "disabled recovery keeps patching the unit")
		})
	}
}

func TestGraceTimeKeepsOnlyPodsThatFinishedTheUpdate(t *testing.T) {
	tests := []struct {
		name         string
		finished     bool
		startedAgain bool
		wantDelete   bool
	}{
		{name: "ready on the old container instance is still deleted", wantDelete: true},
		{name: "ready after finishing the update is kept", finished: true},
		// The new update has its own progress deadline; the old timer must not cut it short.
		{name: "finished and started another update is kept", finished: true, startedAgain: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.Template.RestartGracePeriodSeconds = ptr.To[int64](1)
			}, nil)
			ctx := context.Background()
			sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
			require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))
			errPod := f.syncPodFromAPI(t).DeepCopy()
			pod := errPod.DeepCopy()
			if tt.finished {
				kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
				_, err := f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
				require.NoError(t, err)
				pod = f.syncPodFromAPI(t)
			}
			if tt.startedAgain {
				require.NoError(t, inplace.CompleteUpdate(ctx, f.kubeClient, pod, f.newRev, ""))
				_, err := inplace.UpdateImages(ctx, f.kubeClient, f.syncPodFromAPI(t), map[string]string{"prefill-container": "img:v3"}, "rev-v3", time.Now())
				require.NoError(t, err)
				require.True(t, inplace.IsUpdating(f.syncPodFromAPI(t)))
			} else {
				errPod = pod
			}
			f.kubeClient.ClearActions()

			f.controller.handlePodAfterGraceTime(f.newMS, errPod)

			assert.Equal(t, tt.wantDelete, podDeleted(f))
		})
	}
}

func TestRestartWhileInPlaceUpdateFinishes(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	trackPodGeneration(kubeClient)
	controller, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	controller.store = datastore.New()

	withWorker := func(image string) *workloadv1alpha1.ModelServing {
		ms := newInPlaceModelServing(image, func(m *workloadv1alpha1.ModelServing) {
			m.Spec.Template.Roles[0].WorkerReplicas = 1
			m.Spec.Template.Roles[0].WorkerTemplate = m.Spec.Template.Roles[0].EntryTemplate.DeepCopy()
		})
		return ms
	}
	oldMS := withWorker("img:v1")
	newMS := withWorker("img:v2")
	oldRev := utils.ModelServingRevision(oldMS)
	newRev := utils.ModelServingRevision(newMS)

	ctx := context.Background()
	_, err = utils.CreateControllerRevision(ctx, kubeClient, oldMS, oldRev, oldMS.Spec.Template.Roles)
	require.NoError(t, err)
	_, err = utils.CreateControllerRevision(ctx, kubeClient, newMS, newRev, newMS.Spec.Template.Roles)
	require.NoError(t, err)

	doneAnn, err := json.Marshal(&inplace.State{Revision: newRev, Done: true})
	require.NoError(t, err)
	inProgressAnn, err := json.Marshal(&inplace.State{
		Revision:  newRev,
		StartedAt: metav1.NewTime(time.Now()),
		Patched: map[string]inplace.PatchedContainer{
			"prefill-container": {Image: "img:v2", PrevContainerID: "containerd://old", PrevImageID: "id-v1"},
		},
	})
	require.NoError(t, err)

	ownerRef := []metav1.OwnerReference{{
		APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
		Kind:       workloadv1alpha1.ModelServingKind.Kind,
		Name:       "ms",
		UID:        newMS.UID,
	}}
	entryPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "ms-0-prefill-0-0",
			UID:       "entry-uid",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: "ms",
				workloadv1alpha1.GroupNameLabelKey:        inPlaceTestGroup,
				workloadv1alpha1.RoleLabelKey:             "prefill",
				workloadv1alpha1.RoleIDKey:                "prefill-0",
				workloadv1alpha1.EntryLabelKey:            utils.Entry,
				workloadv1alpha1.RevisionLabelKey:         newRev,
			},
			Annotations:     map[string]string{workloadv1alpha1.InPlaceUpdateStateAnnotationKey: string(doneAnn)},
			OwnerReferences: ownerRef,
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers:    []corev1.Container{{Name: "prefill-container", Image: "img:v2"}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "prefill-container", Image: "img:v2", ImageID: "id-v2", ContainerID: "containerd://new-entry", Ready: true}},
		},
	}
	workerPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "ms-0-prefill-0-1",
			UID:       "worker-uid",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: "ms",
				workloadv1alpha1.GroupNameLabelKey:        inPlaceTestGroup,
				workloadv1alpha1.RoleLabelKey:             "prefill",
				workloadv1alpha1.RoleIDKey:                "prefill-0",
				workloadv1alpha1.RevisionLabelKey:         oldRev,
			},
			Annotations:     map[string]string{workloadv1alpha1.InPlaceUpdateStateAnnotationKey: string(inProgressAnn)},
			OwnerReferences: ownerRef,
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			Containers:    []corev1.Container{{Name: "prefill-container", Image: "img:v2"}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "prefill-container", Image: "img:v2", ImageID: "id-v2", ContainerID: "containerd://new-worker", Ready: true}},
		},
	}

	for _, p := range []*corev1.Pod{entryPod, workerPod} {
		_, err = kubeClient.CoreV1().Pods("default").Create(ctx, p, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, controller.podsInformer.GetIndexer().Add(p))
	}

	// Simulate controller restart observing the completed entry Pod first, which
	// initializes the rebuilt ServingGroup and Role with newRev while the worker
	// Pod still carries oldRev and an unfinished in-place update targeting newRev.
	msKey := utils.GetNamespaceName(newMS)
	controller.store.AddRunningPodToServingGroup(msKey, inPlaceTestGroup, entryPod.Name, newRev, "", "prefill", "prefill-0")
	controller.store.AddRunningPodToServingGroup(msKey, inPlaceTestGroup, workerPod.Name, oldRev, "", "prefill", "prefill-0")

	require.NoError(t, controller.syncRoleReplicas(ctx, newMS, newRev, nil))
	require.NoError(t, controller.syncInPlaceUpdates(ctx, newMS, newRev))

	updatedWorker, err := kubeClient.CoreV1().Pods("default").Get(ctx, workerPod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, newRev, utils.ObjectRevision(updatedWorker))
	state := inplace.GetState(updatedWorker)
	require.NotNil(t, state)
	assert.True(t, state.Done)
}

func newTwoRoleInPlaceModelServing(prefillImg, decodeImg string) *workloadv1alpha1.ModelServing {
	ms := createStandardModelServing("ms", 1, 1)
	ms.UID = types.UID("ms-uid")
	ms.Spec.RecoveryPolicy = workloadv1alpha1.RoleRecreate
	ms.Spec.RolloutStrategy = &workloadv1alpha1.RolloutStrategy{
		Type:                       workloadv1alpha1.ServingGroupRollingUpdate,
		UpdateMethod:               workloadv1alpha1.InPlaceUpdateMethod,
		ProgressDeadlineSeconds:    ptr.To[int32](60),
		RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{MaxUnavailable: ptr.To(intstr.FromInt(1))},
	}
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.RestartPolicy = corev1.RestartPolicyAlways
	ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = prefillImg
	decode := *ms.Spec.Template.Roles[0].DeepCopy()
	decode.Name = "decode"
	decode.EntryTemplate.Spec.Containers[0].Name = "decode-container"
	decode.EntryTemplate.Spec.Containers[0].Image = decodeImg
	ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, decode)
	return ms
}

// TestInPlacePartialTimeoutRecoversStuckRoleWithoutLoop covers the default
// ServingGroupRollingUpdate + RoleRecreate combination when one Role finishes
// its in-place update while a sibling Role times out and is recreated.
func TestInPlacePartialTimeoutRecoversStuckRoleWithoutLoop(t *testing.T) {
	ctx := context.Background()
	oldMS := newTwoRoleInPlaceModelServing("img:v1", "img:v1")
	newMS := newTwoRoleInPlaceModelServing("img:v2", "img:v2")

	kubeClient := kubefake.NewSimpleClientset()
	trackPodGeneration(kubeClient)
	kthenaClient := kthenafake.NewSimpleClientset(newMS)
	var nextUID int
	kubeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		if pod.UID == "" {
			nextUID++
			pod.UID = types.UID(fmt.Sprintf("recreated-uid-%d", nextUID))
		}
		return false, nil, nil
	})

	controller, err := NewModelServingController(kubeClient, kthenaClient, nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	controller.store = datastore.New()
	controller.initialSync.Store(true)
	require.NoError(t, controller.modelServingsInformer.GetIndexer().Add(newMS))

	oldData, err := utils.BuildRevisionData(oldMS)
	require.NoError(t, err)
	oldCR, _, err := utils.RecordModelServingRevision(ctx, kubeClient, oldMS, oldData)
	require.NoError(t, err)
	oldRev := oldCR.Labels[utils.ControllerRevisionRevisionLabelKey]

	syncInformerPods := func() map[string]*corev1.Pod {
		list, listErr := kubeClient.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
		require.NoError(t, listErr)
		live := make(map[string]*corev1.Pod, len(list.Items))
		for i := range list.Items {
			p := list.Items[i].DeepCopy()
			live[p.Name] = p
			if _, exists, getErr := controller.podsInformer.GetIndexer().Get(p); getErr == nil && exists {
				require.NoError(t, controller.podsInformer.GetIndexer().Update(p))
			} else {
				require.NoError(t, controller.podsInformer.GetIndexer().Add(p))
			}
		}
		for _, cached := range controller.podsInformer.GetIndexer().List() {
			p := cached.(*corev1.Pod)
			if _, ok := live[p.Name]; !ok {
				require.NoError(t, controller.podsInformer.GetIndexer().Delete(p))
			}
		}
		return live
	}

	msKey := utils.GetNamespaceName(oldMS)
	controller.store.AddServingGroup(msKey, 0, oldRev)
	require.NoError(t, controller.store.UpdateServingGroupStatus(msKey, inPlaceTestGroup, datastore.ServingGroupRunning))
	for _, role := range oldMS.Spec.Template.Roles {
		roleID := role.Name + "-0"
		hash, hashErr := utils.RoleRevisionHash(oldMS, role.Name)
		require.NoError(t, hashErr)
		controller.store.AddRole(msKey, inPlaceTestGroup, role.Name, roleID, oldRev, hash)
		require.NoError(t, controller.store.UpdateRoleStatus(msKey, inPlaceTestGroup, role.Name, roleID, datastore.RoleRunning))

		pod := utils.GenerateEntryPod(role, oldMS, inPlaceTestGroup, roleID, oldRev, hash)
		pod.UID = types.UID("orig-" + role.Name)
		pod.Status = corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        role.EntryTemplate.Spec.Containers[0].Name,
				Image:       "img:v1",
				ImageID:     "id-v1",
				ContainerID: "containerd://old-" + role.Name,
				Ready:       true,
			}},
		}
		_, err = kubeClient.CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{})
		require.NoError(t, err)
		controller.store.AddRunningPodToServingGroup(msKey, inPlaceTestGroup, pod.Name, oldRev, hash, role.Name, roleID)
	}
	syncInformerPods()

	// 1. Start the ServingGroup in-place update to img:v2.
	require.NoError(t, controller.syncModelServing(ctx, "default/ms"))
	pods := syncInformerPods()
	origPrefill := pods["ms-0-prefill-0-0"].DeepCopy()
	origDecode := pods["ms-0-decode-0-0"].DeepCopy()
	require.True(t, inplace.InProgress(origPrefill))
	require.True(t, inplace.InProgress(origDecode))
	newRev := inplace.GetState(origDecode).Revision

	// 2. decode-0 finishes on img:v2, while prefill-0 stays stuck past the deadline.
	expired := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	for _, p := range []*corev1.Pod{origPrefill, origDecode} {
		st := inplace.GetState(p)
		st.StartedAt = expired
		p.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey] = marshalState(t, st)
	}
	kubeletRestart("img:v2", "id-v2")(&origDecode.Status.ContainerStatuses[0])
	origDecode.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	origPrefill.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	for _, p := range []*corev1.Pod{origPrefill, origDecode} {
		_, err = kubeClient.CoreV1().Pods("default").Update(ctx, p, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	syncInformerPods()
	controller.updatePod(nil, origDecode)

	// 3. Reconcile triggers InPlaceUpdateTimeout on prefill-0 only; decode-0 is preserved.
	require.NoError(t, controller.syncModelServing(ctx, "default/ms"))
	require.Eventually(t, func() bool {
		_, getErr := kubeClient.CoreV1().Pods("default").Get(ctx, origPrefill.Name, metav1.GetOptions{})
		return apierrors.IsNotFound(getErr)
	}, 5*time.Second, 20*time.Millisecond, "the stuck prefill Pod must be deleted by recovery")
	survivingDecode, err := kubeClient.CoreV1().Pods("default").Get(ctx, origDecode.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, types.UID("orig-decode"), survivingDecode.UID, "the finished decode Pod must not be deleted")

	// Deliver deletePod for the removed prefill Pod so RoleRecreate deletes prefill-0.
	syncInformerPods()
	controller.deletePod(origPrefill)

	// 4. Reconcile recreates prefill-0; once observed in the informer, the next
	// reconcile resumes its in-place patch onto img:v2 with a fresh deadline
	// instead of deleting it against decode-0's expired StartedAt.
	require.NoError(t, controller.syncModelServing(ctx, "default/ms"))
	pods = syncInformerPods()
	require.NotNil(t, pods["ms-0-prefill-0-0"])
	recreatedUID := pods["ms-0-prefill-0-0"].UID
	assert.NotEqual(t, origPrefill.UID, recreatedUID)

	require.NoError(t, controller.syncModelServing(ctx, "default/ms"))
	pods = syncInformerPods()
	recreatedPrefill := pods["ms-0-prefill-0-0"]
	require.NotNil(t, recreatedPrefill)
	assert.Equal(t, recreatedUID, recreatedPrefill.UID, "newly recreated prefill Pod must not be deleted on observation")
	assert.Equal(t, "img:v2", recreatedPrefill.Spec.Containers[0].Image, "recreated Role must be resumed onto target image")
	prefillState := inplace.GetState(recreatedPrefill)
	require.NotNil(t, prefillState)
	assert.True(t, prefillState.InProgress())
	assert.Equal(t, int32(1), prefillState.Expected["prefill-container"], "must not double-patch in the same reconcile")

	// 5. Repeated reconciles while recreated prefill-0 is starting must NOT delete it again.
	kubeClient.ClearActions()
	for range 3 {
		require.NoError(t, controller.syncModelServing(ctx, "default/ms"))
		pods = syncInformerPods()
		require.NotNil(t, pods["ms-0-prefill-0-0"])
		assert.Equal(t, recreatedUID, pods["ms-0-prefill-0-0"].UID, "recreated prefill Pod must not be killed by decode's expired StartedAt")
	}
	for _, action := range kubeClient.Actions() {
		assert.False(t, action.Matches("delete", "pods"), "no Pod should be deleted while recreated prefill is within its own deadline")
	}

	// 6. Recreated prefill-0 starts img:v2 and becomes Ready; the whole ServingGroup completes.
	readyPrefill := pods["ms-0-prefill-0-0"].DeepCopy()
	readyPrefill.Status = corev1.PodStatus{
		Phase:              corev1.PodRunning,
		Conditions:         []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		ObservedGeneration: readyPrefill.Generation,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:        "prefill-container",
			Image:       "img:v2",
			ImageID:     "id-v2",
			ContainerID: "containerd://new-prefill",
			Ready:       true,
		}},
	}
	_, err = kubeClient.CoreV1().Pods("default").Update(ctx, readyPrefill, metav1.UpdateOptions{})
	require.NoError(t, err)
	syncInformerPods()
	controller.updatePod(nil, readyPrefill)

	require.NoError(t, controller.syncModelServing(ctx, "default/ms"))
	pods = syncInformerPods()
	for _, name := range []string{"ms-0-prefill-0-0", "ms-0-decode-0-0"} {
		p := pods[name]
		require.NotNil(t, p)
		assert.Equal(t, newRev, utils.ObjectRevision(p), "pod %s should flip to target revision", name)
		assert.False(t, inplace.InProgress(p), "pod %s should complete in-place state", name)
	}
	assert.Equal(t, types.UID("orig-decode"), pods["ms-0-decode-0-0"].UID, "decode Pod kept its original UID across recovery")
	assert.Equal(t, recreatedUID, pods["ms-0-prefill-0-0"].UID, "recreated prefill Pod converged on first retry")
}

func TestInPlaceTimeoutRespectsPerPodDeadlineAndGracePeriod(t *testing.T) {
	f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
		ms.Spec.RecoveryPolicy = workloadv1alpha1.RoleRecreate
		ms.Spec.Template.RestartGracePeriodSeconds = ptr.To[int64](30)
		ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](2)
	}, nil)
	ctx := context.Background()
	name := utils.GetNamespaceName(f.oldMS)
	f.controller.store.AddRole(name, inPlaceTestGroup, "prefill", "prefill-1", f.oldRev, utils.CalRoleTemplateHash(f.oldMS.Spec.Template.Roles[0]))

	// prefill-0 timed out and is already in its grace period.
	first := f.syncPodFromAPI(t)
	_, err := inplace.UpdateImages(ctx, f.kubeClient, first, map[string]string{"prefill-container": "img:v2"}, f.newRev, time.Now().Add(-2*time.Minute))
	require.NoError(t, err)
	first = f.syncPodFromAPI(t)
	f.controller.graceMap.Store(getPodGracePeriodKey(first), time.Now())

	// prefill-1 was just recreated on oldRev while prefill-0 is still in grace.
	second := first.DeepCopy()
	second.Name, second.UID, second.ResourceVersion = "ms-0-prefill-1-0", "pod-uid-2", ""
	second.Labels[workloadv1alpha1.RoleIDKey] = "prefill-1"
	second.Annotations = nil
	second.Spec.Containers[0].Image = "img:v1"
	_, err = f.kubeClient.CoreV1().Pods("default").Create(ctx, second, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.controller.podsInformer.GetIndexer().Add(second))
	f.kubeClient.ClearActions()

	// First reconcile resumes prefill-1 instead of deleting it against prefill-0's expired StartedAt.
	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))
	assert.False(t, podDeleted(f), "recreated sibling must be patched, not deleted during grace period")

	patchedSecond, err := f.kubeClient.CoreV1().Pods("default").Get(ctx, second.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, inplace.InProgress(patchedSecond))
	require.NoError(t, f.controller.podsInformer.GetIndexer().Update(patchedSecond))
	f.kubeClient.ClearActions()

	// Next reconcile sees prefill-0 expired (in grace) and prefill-1 fresh; neither is deleted now.
	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))
	assert.False(t, podDeleted(f), "freshly patched sibling must keep its own deadline")
	_, inGrace := f.controller.graceMap.Load(getPodGracePeriodKey(patchedSecond))
	assert.False(t, inGrace, "freshly patched sibling must not enter grace period")
}

func TestRetargetedHalfPatchedMultiRoleUnitRecoversBothRoles(t *testing.T) {
	ctx := context.Background()
	v1MS := newTwoRoleInPlaceModelServing("img:v1", "img:v1")
	v2MS := newTwoRoleInPlaceModelServing("img:v2", "img:v2")
	v3MS := newTwoRoleInPlaceModelServing("img:v3", "img:v3")
	v3MS.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(1))

	kubeClient := kubefake.NewSimpleClientset()
	trackPodGeneration(kubeClient)
	controller, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(v3MS), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	controller.store = datastore.New()

	for _, ms := range []*workloadv1alpha1.ModelServing{v1MS, v2MS, v3MS} {
		data, buildErr := utils.BuildRevisionData(ms)
		require.NoError(t, buildErr)
		_, _, recErr := utils.RecordModelServingRevision(ctx, kubeClient, ms, data)
		require.NoError(t, recErr)
	}
	v1Rev := utils.ModelServingRevision(v1MS)
	v2Rev := utils.ModelServingRevision(v2MS)
	v3Rev := utils.ModelServingRevision(v3MS)

	msKey := utils.GetNamespaceName(v1MS)
	controller.store.AddServingGroup(msKey, 0, v1Rev)
	for _, role := range v1MS.Spec.Template.Roles {
		roleID := role.Name + "-0"
		hash, hashErr := utils.RoleRevisionHash(v1MS, role.Name)
		require.NoError(t, hashErr)
		controller.store.AddRole(msKey, inPlaceTestGroup, role.Name, roleID, v1Rev, hash)
		pod := utils.GenerateEntryPod(role, v1MS, inPlaceTestGroup, roleID, v1Rev, hash)
		pod.UID = types.UID("uid-" + role.Name)
		pod.Status = corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:        role.EntryTemplate.Spec.Containers[0].Name,
				Image:       "img:v1",
				ImageID:     "id-v1",
				ContainerID: "containerd://old-" + role.Name,
				Ready:       true,
			}},
		}
		created, err := kubeClient.CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, controller.podsInformer.GetIndexer().Add(created))
	}

	// Only decode-0 was patched to v2 and finished; prefill-0 stayed unpatched on v1, and spec moved to v3.
	decodePod, err := kubeClient.CoreV1().Pods("default").Get(ctx, "ms-0-decode-0-0", metav1.GetOptions{})
	require.NoError(t, err)
	_, err = inplace.UpdateImages(ctx, kubeClient, decodePod, map[string]string{"decode-container": "img:v2"}, v2Rev, time.Now().Add(-2*time.Minute))
	require.NoError(t, err)
	decodePod, err = kubeClient.CoreV1().Pods("default").Get(ctx, "ms-0-decode-0-0", metav1.GetOptions{})
	require.NoError(t, err)
	kubeletRestart("img:v2", "id-v2")(&decodePod.Status.ContainerStatuses[0])
	_, err = kubeClient.CoreV1().Pods("default").Update(ctx, decodePod, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, controller.podsInformer.GetIndexer().Update(decodePod))

	require.NoError(t, controller.syncInPlaceUpdates(ctx, v3MS, v3Rev))

	_, err = kubeClient.CoreV1().Pods("default").Get(ctx, "ms-0-prefill-0-0", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "unpatched prefill Pod must be deleted")
	assert.Eventually(t, func() bool {
		_, getErr := kubeClient.CoreV1().Pods("default").Get(ctx, "ms-0-decode-0-0", metav1.GetOptions{})
		return apierrors.IsNotFound(getErr)
	}, 5*time.Second, 20*time.Millisecond, "decode Pod on abandoned v2 must also be recovered so the unit can converge")
}

// continuousModelServing runs image in every container of one or two Roles.
func continuousModelServing(image string, strategy workloadv1alpha1.RolloutStrategyType, policy workloadv1alpha1.RecoveryPolicy, roles int, workers int32) *workloadv1alpha1.ModelServing {
	ms := newInPlaceModelServing(image, nil)
	if strategy == workloadv1alpha1.RoleRollingUpdate {
		roleModeMutate(1, nil)(ms)
	}
	ms.Spec.RecoveryPolicy = policy
	base := ms.Spec.Template.Roles[0]
	base.EntryTemplate.Spec.RestartPolicy = corev1.RestartPolicyAlways
	base.WorkerReplicas = workers
	if workers > 0 {
		base.WorkerTemplate = base.EntryTemplate.DeepCopy()
	}
	ms.Spec.Template.Roles = []workloadv1alpha1.Role{base}
	if roles > 1 {
		decode := *base.DeepCopy()
		decode.Name = "decode"
		decode.EntryTemplate.Spec.Containers[0].Name = "decode-container"
		if decode.WorkerTemplate != nil {
			decode.WorkerTemplate.Spec.Containers[0].Name = "decode-container"
		}
		ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, decode)
	}
	return ms
}

// TestInPlaceContinuousUpdatesConverge changes the spec again and again while units are
// being updated, in random order with kubelet progress, failed PATCH requests and reverts.
// Once the spec stops changing, every unit must end on the final revision.
func TestInPlaceContinuousUpdatesConverge(t *testing.T) {
	increasing := []string{"img:v1", "img:v2", "img:v3", "img:v4"}
	// Flapping makes most spec changes a revert to the source of a unit being updated.
	flapping := []string{"img:v1", "img:v2"}
	variants := []struct {
		name     string
		strategy workloadv1alpha1.RolloutStrategyType
		policy   workloadv1alpha1.RecoveryPolicy
		roles    int
		workers  int32
		versions []string
	}{
		{name: "two single-Pod Roles, RoleRecreate", strategy: workloadv1alpha1.ServingGroupRollingUpdate, policy: workloadv1alpha1.RoleRecreate, roles: 2, versions: increasing},
		{name: "two single-Pod Roles, RoleRecreate, flapping", strategy: workloadv1alpha1.ServingGroupRollingUpdate, policy: workloadv1alpha1.RoleRecreate, roles: 2, versions: flapping},
		{name: "Role with a worker, None", strategy: workloadv1alpha1.ServingGroupRollingUpdate, policy: workloadv1alpha1.NoneRestartPolicy, roles: 1, workers: 1, versions: increasing},
		{name: "RoleRollingUpdate, Roles with a worker, None, flapping", strategy: workloadv1alpha1.RoleRollingUpdate, policy: workloadv1alpha1.NoneRestartPolicy, roles: 2, workers: 1, versions: flapping},
	}
	for _, variant := range variants {
		for seed := int64(1); seed <= 40; seed++ {
			t.Run(fmt.Sprintf("%s/seed-%d", variant.name, seed), func(t *testing.T) {
				rng := rand.New(rand.NewSource(seed))
				k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
					return continuousModelServing(image, variant.strategy, variant.policy, variant.roles, variant.workers)
				}, variant.versions[0])
				// A unit whose update the spec abandons is recreated rather than redirected.
				k.recreateAllowed = true
				k.failPatch = func(string) bool { return rng.Intn(4) == 0 }
				for step := 0; step < 30; step++ {
					switch n := rng.Intn(10); {
					case n < 3:
						k.setSpec(variant.versions[rng.Intn(len(variant.versions))])
					case n < 6:
						k.kubelet(k.names[rng.Intn(len(k.names))])
					default:
						// Injected PATCH failures fail some syncs.
						_ = k.reconcile()
					}
				}
				// The spec stops changing and requests succeed again.
				k.requireConverged()
			})
		}
	}
}

// Complete moves the members of a unit to the target one by one, and the store follows
// once all of them moved. When only some moved before the spec changed, the unit carries
// two revisions while it is updated again, and the sync recreates the Role on the store
// revision. That must find the moved members to be its own: failing on them aborted every
// later sync before the update could finish.
func TestInPlaceUnitPartiallyCompletedBeforeSpecChangeConverges(t *testing.T) {
	k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
		return continuousModelServing(image, workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.NoneRestartPolicy, 1, 1)
	}, "img:v1")
	v1 := utils.ModelServingRevision(k.ms)
	v2 := k.setSpec("img:v2")
	require.NoError(t, k.reconcile())
	for _, name := range k.names {
		k.kubelet(name)
	}
	// Only the first Complete request succeeds.
	completed := ""
	k.failPatch = func(pod string) bool {
		if completed == "" {
			completed = pod
		}
		return pod != completed
	}
	require.Error(t, k.reconcile())
	k.failPatch = nil
	for _, name := range k.names {
		want := v1
		if name == completed {
			want = v2
		}
		require.Equal(t, want, utils.ObjectRevision(k.pod(name)), "Complete applied to %s only", completed)
	}

	// Back to v1: the completed member stays on v2, which is no longer desired.
	k.setSpec("img:v1")
	require.NoError(t, k.reconcile())
	// v2 again before any restart: the completed member is patched back to v2, its own
	// revision, while the store still records v1 for the unit.
	k.setSpec("img:v2")
	require.NoError(t, k.reconcile())
	require.NoError(t, k.reconcile())
	k.requireConverged()
}

// When the member an interrupted Complete did not flip is lost before the retry, it is
// recreated on the revision the store records, and no member is mid-update any more.
// After the spec is reverted to that revision, the unit carries the abandoned revision
// on its flipped member, so it is recreated and must end on the desired revision.
func TestInPlaceUnitSplitByInterruptedCompleteConvergesAfterRevert(t *testing.T) {
	ctx := context.Background()
	k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
		return continuousModelServing(image, workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.NoneRestartPolicy, 1, 1)
	}, "img:v1")
	v1 := utils.ModelServingRevision(k.ms)
	v2 := k.setSpec("img:v2")
	require.NoError(t, k.reconcile())
	for _, name := range k.names {
		k.kubelet(name)
	}
	// Only the first Complete request succeeds.
	completed := ""
	k.failPatch = func(pod string) bool {
		if completed == "" {
			completed = pod
		}
		return pod != completed
	}
	require.Error(t, k.reconcile())
	k.failPatch = nil
	require.Equal(t, v2, utils.ObjectRevision(k.pod(completed)))

	// The other member is evicted; recoveryPolicy None refills it on the store revision v1.
	lost := k.names[0]
	if lost == completed {
		lost = k.names[1]
	}
	evicted := k.pod(lost)
	require.NoError(t, k.kubeClient.CoreV1().Pods("default").Delete(ctx, lost, metav1.DeleteOptions{}))
	require.NoError(t, k.c.podsInformer.GetIndexer().Delete(evicted))
	k.c.deletePod(evicted)

	require.Equal(t, v1, k.setSpec("img:v1"))
	require.NoError(t, k.reconcile(), "the flipped member is still a member of the Role")
	k.recreateAllowed = true
	k.requireConverged()
}

// Earlier releases redirected unfinished updates, so a controller upgrade can find the
// members of one unit updated in place to different revisions. Completing the unit on
// any of them would label a member with a revision whose images it does not run.
func TestUnitUpdatedToDifferentRevisionsIsRecreated(t *testing.T) {
	ctx := context.Background()
	k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
		return continuousModelServing(image, workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRecreate, 2, 0)
	}, "img:v1")
	v2 := utils.ModelServingRevision(k.spec("img:v2"))
	v3 := k.setSpec("img:v3")
	started := time.Now()
	for i, update := range []struct{ image, revision string }{{"img:v2", v2}, {"img:v3", v3}} {
		pod := k.pod(k.names[i])
		_, err := inplace.UpdateImages(ctx, k.kubeClient, pod, map[string]string{pod.Spec.Containers[0].Name: update.image}, update.revision, started.Add(time.Duration(i)*time.Second))
		require.NoError(t, err)
	}
	k.syncPods()

	k.recreateAllowed = true
	k.requireConverged()
}

// The API server creates every Pod without status.observedGeneration, and kubelet reports
// it once it acknowledged the Pod. A member that recovery just recreated is not proof of a
// cluster without generation tracking, which would recreate its healthy siblings as well.
func TestInPlaceWaitsForKubeletToAcknowledgeRecreatedMember(t *testing.T) {
	ctx := context.Background()
	k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
		return continuousModelServing(image, workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRecreate, 2, 0)
	}, "img:v1")
	v2 := k.setSpec("img:v2")
	require.NoError(t, k.reconcile())
	sibling, recreated := k.names[0], k.names[1]
	require.True(t, inplace.InProgress(k.pod(sibling)))

	// Recovery replaced the member on its old revision, and kubelet has not seen it yet.
	lost := k.pod(recreated)
	replacement := lost.DeepCopy()
	replacement.UID, replacement.ResourceVersion, replacement.Generation = "replacement-uid", "", 1
	delete(replacement.Annotations, workloadv1alpha1.InPlaceUpdateStateAnnotationKey)
	replacement.Spec.Containers[0].Image = "img:v1"
	replacement.Status = corev1.PodStatus{Phase: corev1.PodPending}
	require.NoError(t, k.kubeClient.CoreV1().Pods("default").Delete(ctx, recreated, metav1.DeleteOptions{}))
	replacement, err := k.kubeClient.CoreV1().Pods("default").Create(ctx, replacement, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, k.c.podsInformer.GetIndexer().Update(replacement))
	k.uids[recreated] = replacement.UID
	k.kubeClient.ClearActions()

	require.NoError(t, k.c.syncInPlaceUpdates(ctx, k.latest(), v2))
	assert.NotEqual(t, datastore.ServingGroupDeleting, k.c.store.GetServingGroupStatus(utils.GetNamespaceName(k.ms), inPlaceTestGroup))
	assert.False(t, k.c.store.GetServingGroupStatus(utils.GetNamespaceName(k.ms), inPlaceTestGroup) == datastore.ServingGroupNotFound)
	for _, action := range k.kubeClient.Actions() {
		assert.False(t, action.Matches("delete", "pods"), "the update waits for kubelet instead of recreating the unit")
	}

	// Kubelet starts the member and reports the generation it observed, so it is patched too.
	k.kubelet(recreated)
	k.requireConverged()
}

// inPlaceCluster runs ServingGroup 0 of a ModelServing against fake API servers. Pod
// changes reach the informer and its handlers, a kubelet restarts containers whose image
// changed, and Pod PATCH requests fail while failPatch says so.
type inPlaceCluster struct {
	t            *testing.T
	c            *ModelServingController
	kubeClient   *kubefake.Clientset
	kthenaClient *kthenafake.Clientset
	spec         func(image string) *workloadv1alpha1.ModelServing
	ms           *workloadv1alpha1.ModelServing
	names        []string
	uids         map[string]types.UID
	restarts     int
	failPatch    func(pod string) bool
	// recreateAllowed lets converged accept Pods that were recreated; otherwise every
	// Pod must keep the UID recorded in uids, which proves it was updated in place.
	recreateAllowed bool
}

func newInPlaceCluster(t *testing.T, spec func(image string) *workloadv1alpha1.ModelServing, image string) *inPlaceCluster {
	t.Helper()
	k := &inPlaceCluster{t: t, spec: spec, ms: spec(image), uids: map[string]types.UID{}}
	k.kubeClient = kubefake.NewSimpleClientset()
	trackPodGeneration(k.kubeClient)
	k.kthenaClient = kthenafake.NewSimpleClientset(k.ms)
	// The API server increments metadata.generation on every Pod spec change.
	k.kubeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pa := action.(k8stesting.PatchAction)
		if k.failPatch != nil && k.failPatch(pa.GetName()) {
			return true, nil, errors.New("injected patch failure")
		}
		if strings.Contains(string(pa.GetPatch()), `"spec"`) {
			if obj, err := k.kubeClient.Tracker().Get(pa.GetResource(), pa.GetNamespace(), pa.GetName()); err == nil {
				stored := obj.(*corev1.Pod).DeepCopy()
				stored.Generation++
				_ = k.kubeClient.Tracker().Update(pa.GetResource(), stored, pa.GetNamespace())
			}
		}
		return false, nil, nil
	})
	var err error
	k.c, err = NewModelServingController(k.kubeClient, k.kthenaClient, nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	k.c.store = datastore.New()
	k.c.initialSync.Store(true)
	require.NoError(t, k.c.modelServingsInformer.GetIndexer().Add(k.ms))
	seedRunningServingGroup(t, k.c, k.kubeClient, k.ms)
	for _, obj := range k.c.podsInformer.GetIndexer().List() {
		pod := obj.(*corev1.Pod)
		k.uids[pod.Name] = pod.UID
		k.names = append(k.names, pod.Name)
	}
	sort.Strings(k.names)
	return k
}

func (k *inPlaceCluster) pod(name string) *corev1.Pod {
	k.t.Helper()
	pod, err := k.kubeClient.CoreV1().Pods("default").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(k.t, err)
	return pod
}

// podIfExists returns Pod name, or nil while it is deleted and not recreated yet.
func (k *inPlaceCluster) podIfExists(name string) *corev1.Pod {
	k.t.Helper()
	pod, err := k.kubeClient.CoreV1().Pods("default").Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(k.t, err)
	return pod
}

// syncPods delivers the Pod changes, deletions included, to the informer and its handlers.
func (k *inPlaceCluster) syncPods() {
	k.t.Helper()
	list, err := k.kubeClient.CoreV1().Pods("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(k.t, err)
	live := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		pod := list.Items[i].DeepCopy()
		live[pod.Name] = true
		cached, exists, err := k.c.podsInformer.GetIndexer().Get(pod)
		require.NoError(k.t, err)
		require.NoError(k.t, k.c.podsInformer.GetIndexer().Update(pod))
		if exists && cached.(*corev1.Pod).ResourceVersion != pod.ResourceVersion {
			k.c.updatePod(cached, pod)
		}
	}
	for _, obj := range k.c.podsInformer.GetIndexer().List() {
		if cached := obj.(*corev1.Pod); !live[cached.Name] {
			require.NoError(k.t, k.c.podsInformer.GetIndexer().Delete(cached))
			k.c.deletePod(cached)
		}
	}
}

// kubelet starts the containers of a new Pod, restarts every container whose image
// changed, and advances status.observedGeneration. A Pod that does not exist is skipped.
func (k *inPlaceCluster) kubelet(name string) {
	k.t.Helper()
	pod := k.podIfExists(name)
	if pod == nil {
		return
	}
	changed := false
	if len(pod.Status.ContainerStatuses) == 0 {
		pod.Status = corev1.PodStatus{
			Phase:              corev1.PodRunning,
			ObservedGeneration: pod.Generation,
			Conditions:         []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, ObservedGeneration: pod.Generation}},
		}
		for _, container := range pod.Spec.Containers {
			pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
				Name: container.Name, Image: container.Image, ImageID: "id-" + container.Image, ContainerID: "containerd://start-" + pod.Name, Ready: true,
			})
		}
		changed = true
	}
	for i, container := range pod.Spec.Containers {
		status := &pod.Status.ContainerStatuses[i]
		if status.Image != container.Image {
			k.restarts++
			status.RestartCount++
			status.ContainerID = fmt.Sprintf("containerd://restart-%d", k.restarts)
			status.Image, status.ImageID = container.Image, "id-"+container.Image
			changed = true
		}
	}
	if pod.Status.ObservedGeneration != pod.Generation {
		pod.Status.ObservedGeneration = pod.Generation
		changed = true
	}
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].ObservedGeneration != pod.Generation {
			pod.Status.Conditions[i].ObservedGeneration = pod.Generation
			changed = true
		}
	}
	if changed {
		_, err := k.kubeClient.CoreV1().Pods("default").Update(context.Background(), pod, metav1.UpdateOptions{})
		require.NoError(k.t, err)
		k.syncPods()
	}
}

// latest delivers the ModelServing as the API server stores it, status included.
func (k *inPlaceCluster) latest() *workloadv1alpha1.ModelServing {
	k.t.Helper()
	stored, err := k.kthenaClient.WorkloadV1alpha1().ModelServings("default").Get(context.Background(), "ms", metav1.GetOptions{})
	require.NoError(k.t, err)
	require.NoError(k.t, k.c.modelServingsInformer.GetIndexer().Update(stored))
	k.ms = stored
	return stored
}

// setSpec runs image in every container from now on, and returns the revision of that spec.
func (k *inPlaceCluster) setSpec(image string) string {
	k.t.Helper()
	stored := k.latest()
	stored.Spec = k.spec(image).Spec
	stored.Generation++
	_, err := k.kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(context.Background(), stored, metav1.UpdateOptions{})
	require.NoError(k.t, err)
	return utils.ModelServingRevision(k.latest())
}

// reconcile runs one sync and delivers the Pod changes it made.
func (k *inPlaceCluster) reconcile() error {
	k.t.Helper()
	k.latest()
	err := k.c.syncModelServing(context.Background(), "default/ms")
	k.syncPods()
	return err
}

// converged reports whether every Pod runs the spec, in place, and the Pods and the store
// are on the revision the controller resolved the spec to.
func (k *inPlaceCluster) converged() bool {
	ms := k.latest()
	revision := ms.Status.UpdateRevision
	if revision == "" || ms.Status.ObservedGeneration != ms.Generation {
		return false
	}
	image := ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image
	for _, name := range k.names {
		pod, err := k.kubeClient.CoreV1().Pods("default").Get(context.Background(), name, metav1.GetOptions{})
		if err != nil || len(pod.Status.ContainerStatuses) == 0 || (!k.recreateAllowed && pod.UID != k.uids[name]) || utils.ObjectRevision(pod) != revision ||
			inplace.InProgress(pod) || pod.Spec.Containers[0].Image != image || pod.Status.ContainerStatuses[0].Image != image {
			return false
		}
	}
	key := utils.GetNamespaceName(ms)
	for _, role := range ms.Spec.Template.Roles {
		instances, err := k.c.store.GetRoleList(key, inPlaceTestGroup, role.Name)
		if err != nil {
			return false
		}
		for _, instance := range instances {
			if instance.Revision != revision {
				return false
			}
		}
	}
	group, _ := k.c.store.GetServingGroupRevision(key, inPlaceTestGroup)
	return ms.Spec.RolloutStrategy.Type == workloadv1alpha1.RoleRollingUpdate || group == revision
}

// requireConverged lets the kubelet and the controller run, with every request
// succeeding, until all units run the spec.
func (k *inPlaceCluster) requireConverged() {
	k.t.Helper()
	k.failPatch = nil
	for round := 0; round < 20 && !k.converged(); round++ {
		for _, name := range k.names {
			k.kubelet(name)
		}
		require.NoError(k.t, k.reconcile())
	}
	if !k.converged() {
		for _, name := range k.names {
			pod, err := k.kubeClient.CoreV1().Pods("default").Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				k.t.Logf("%s: %v", name, err)
				continue
			}
			running := ""
			if len(pod.Status.ContainerStatuses) > 0 {
				running = pod.Status.ContainerStatuses[0].Image
			}
			k.t.Logf("%s uid=%s revision=%s image=%s running=%s ready=%t state=%s", name, pod.UID, utils.ObjectRevision(pod),
				pod.Spec.Containers[0].Image, running, utils.IsPodRunningAndReady(pod),
				pod.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey])
		}
		key := utils.GetNamespaceName(k.ms)
		group, _ := k.c.store.GetServingGroupRevision(key, inPlaceTestGroup)
		k.t.Logf("store: ServingGroup revision=%s status=%s", group, k.c.store.GetServingGroupStatus(key, inPlaceTestGroup))
	}
	require.True(k.t, k.converged(), "every unit ends on revision %s (generation %d observed %d), in place",
		k.ms.Status.UpdateRevision, k.ms.Generation, k.ms.Status.ObservedGeneration)
}

func TestMixedRolesServingGroupRolloutProvisionsSurgeWhenMultiPodRoleChanges(t *testing.T) {
	for _, changePrefill := range []bool{true, false} {
		name := "single-pod-role-changes-in-place-without-surge"
		if changePrefill {
			name = "multi-pod-role-changes-recreates-with-surge"
		}
		t.Run(name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			trackPodGeneration(kubeClient)
			c, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(), nil, apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			c.store = datastore.New()
			c.recorder = record.NewFakeRecorder(16)

			oldMS := restartScopeModelServing("img:v1", workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRecreate, nil, 1, ptr.To[int32](0))
			oldMS.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge = ptr.To(intstr.FromInt(1))
			newMS := oldMS.DeepCopy()
			if changePrefill {
				newMS.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "img:v2"
				newMS.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "img:v2"
			} else {
				newMS.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = "img:decode-v2"
			}
			seedRunningServingGroup(t, c, kubeClient, oldMS)
			newRev := utils.ModelServingRevision(newMS)
			recordTestRevision(t, kubeClient, newMS, newRev)

			ctx := c.withRevisionHistory(context.Background(), newMS)
			require.NoError(t, c.syncServingGroupReplicas(ctx, newMS, newRev))

			groups, err := c.store.GetServingGroupByModelServing(utils.GetNamespaceName(newMS))
			require.NoError(t, err)
			if changePrefill {
				assert.Len(t, groups, 2, "maxSurge must create a surge ServingGroup when every outdated group recreates due to RoleRecreate")
			} else {
				assert.Len(t, groups, 1, "maxSurge must stay unused when only the single-pod Role updates in place")
			}
		})
	}
}

func TestSyncInPlaceUpdatesSkipsSteadyStateUnits(t *testing.T) {
	f := newInPlaceFixture(t, nil, nil)
	f.controller.recorder = record.NewFakeRecorder(16)
	ctx := context.Background()

	// Without any in-place state annotation, syncInPlaceUpdates is a pure no-op.
	f.kubeClient.ClearActions()
	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.oldMS, f.oldRev))
	assert.Empty(t, f.kubeClient.Actions())

	// Start and complete an in-place update.
	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: f.oldRev, Status: datastore.ServingGroupRunning}
	require.NoError(t, f.controller.updateServingGroup(ctx, f.newMS, sg, f.newRev))
	pod := f.syncPodFromAPI(t).DeepCopy()
	kubeletRestart("img:v2", "id-v2")(&pod.Status.ContainerStatuses[0])
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err := f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.syncPodFromAPI(t)

	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))
	f.syncPodFromAPI(t)

	// Once the store is already synced to the completed revision, subsequent reconciles make no API calls.
	f.kubeClient.ClearActions()
	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, f.newMS, f.newRev))
	assert.Empty(t, f.kubeClient.Actions())
}

func TestMixedTopologyRetryDoesNotRecreateServingGroupForNoOpMembers(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	trackPodGeneration(kubeClient)
	c, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	c.store = datastore.New()
	c.recorder = record.NewFakeRecorder(16)

	oldMS := restartScopeModelServing("img:v1", workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRecreate, nil, 1, ptr.To[int32](0))
	newMS := oldMS.DeepCopy()
	// Only the single-Pod decode Role changes image; multi-Pod prefill Role is unchanged.
	newMS.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image = "img:decode-v2"

	seedRunningServingGroup(t, c, kubeClient, oldMS)
	newRev := utils.ModelServingRevision(newMS)
	recordTestRevision(t, kubeClient, newMS, newRev)

	ctx := c.withRevisionHistory(context.Background(), newMS)
	sg := datastore.ServingGroup{Name: inPlaceTestGroup, Revision: utils.ModelServingRevision(oldMS), Status: datastore.ServingGroupRunning}
	require.NoError(t, c.updateServingGroup(ctx, newMS, sg, newRev))

	// Sync patched Pods into informer before kubelet finishes restarting decode.
	pods, err := kubeClient.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for i := range pods.Items {
		require.NoError(t, c.podsInformer.GetIndexer().Update(&pods.Items[i]))
	}
	kubeClient.ClearActions()

	// Reconciling again before kubelet finishes must not treat the unchanged prefill
	// Pods (whose Patched map is empty) as restarting and recreate the ServingGroup.
	require.NoError(t, c.updateServingGroup(ctx, newMS, sg, newRev))
	for _, action := range kubeClient.Actions() {
		assert.False(t, action.Matches("delete", "pods"), "unchanged multi-Pod Role must not trigger ServingGroup recreation on retry")
	}
}

func TestSplitUnitConvergesAfterControllerRestartRebuildsStore(t *testing.T) {
	ctx := context.Background()
	k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
		ms := continuousModelServing(image, workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRecreate, 2, 0)
		ms.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(0))
		return ms
	}, "img:v1")
	v1 := utils.ModelServingRevision(k.ms)
	v2 := k.setSpec("img:v2")
	require.NoError(t, k.reconcile())
	for _, name := range k.names {
		k.kubelet(name)
	}

	// Interrupt Complete after flipping only one Role's Pod to v2.
	completed := ""
	k.failPatch = func(pod string) bool {
		if completed == "" {
			completed = pod
		}
		return pod != completed
	}
	require.Error(t, k.reconcile())
	k.failPatch = nil

	// Recreate the sibling on v1 (as if lost before Complete was retried).
	other := k.names[0]
	if other == completed {
		other = k.names[1]
	}
	evicted := k.pod(other)
	require.NoError(t, k.kubeClient.CoreV1().Pods("default").Delete(ctx, other, metav1.DeleteOptions{}))
	require.NoError(t, k.c.podsInformer.GetIndexer().Delete(evicted))
	k.c.deletePod(evicted)

	// Revert to v1 and protect ordinal 0 with Partition=1 persisted in the API.
	require.Equal(t, v1, k.setSpec("img:v1"))
	stored := k.latest()
	stored.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(1))
	_, err := k.kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(ctx, stored, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Equal(t, int32(1), k.latest().Spec.RolloutStrategy.RollingUpdateConfiguration.Partition.IntVal)
	require.NoError(t, k.reconcile())
	refilled := k.pod(other)
	require.Equal(t, v1, utils.ObjectRevision(refilled))
	k.uids[other] = refilled.UID

	// Simulate controller restart: rebuild store from live Pods so each Role record
	// matches its own Pod label (v2 for completed, v1 for refilled).
	k.c.store = datastore.New()
	pods, err := k.kubeClient.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	for i := range pods.Items {
		pod := &pods.Items[i]
		require.NoError(t, k.c.podsInformer.GetIndexer().Update(pod))
		k.c.addPod(pod)
	}
	require.Equal(t, v2, utils.ObjectRevision(k.pod(completed)))
	require.Equal(t, v1, utils.ObjectRevision(k.pod(other)))

	// Even after store rebuild and with Partition=1 persisted, the unit is found to carry
	// the abandoned revision v2 on durable Pod metadata, recreated, and converges to v1.
	k.recreateAllowed = true
	k.requireConverged()
	require.Equal(t, int32(1), k.latest().Spec.RolloutStrategy.RollingUpdateConfiguration.Partition.IntVal)
}

func threeRoleServingGroup(image string) *workloadv1alpha1.ModelServing {
	ms := continuousModelServing(image, workloadv1alpha1.ServingGroupRollingUpdate, workloadv1alpha1.RoleRecreate, 2, 0)
	router := *ms.Spec.Template.Roles[0].DeepCopy()
	router.Name = "router"
	router.EntryTemplate.Spec.Containers[0].Name = "router-container"
	ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, router)
	return ms
}

func TestWholeUnitTimeoutDeletesCompletedMemberAfterInterruptedCompletion(t *testing.T) {
	ctx := context.Background()
	k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
		ms := threeRoleServingGroup(image)
		ms.Spec.RolloutStrategy.ProgressDeadlineSeconds = ptr.To[int32](60)
		ms.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(0))
		return ms
	}, "img:v1")
	v1 := utils.ModelServingRevision(k.ms)
	v2 := k.setSpec("img:v2")
	require.NoError(t, k.reconcile())
	for _, name := range k.names {
		k.kubelet(name)
	}

	// Interrupt Complete after flipping only one member to Done(v2).
	doneName := ""
	k.failPatch = func(pod string) bool {
		if doneName == "" {
			doneName = pod
		}
		return pod != doneName
	}
	require.Error(t, k.reconcile())
	k.failPatch = nil
	var remaining []string
	for _, name := range k.names {
		if name != doneName {
			remaining = append(remaining, name)
		}
	}
	require.Len(t, remaining, 2)
	inProgName, unpatchedName := remaining[0], remaining[1]
	require.Equal(t, v2, utils.ObjectRevision(k.pod(doneName)))
	require.False(t, inplace.InProgress(k.pod(doneName)))

	// Lose unpatchedName and refill it on v1 without in-place state.
	evicted := k.pod(unpatchedName)
	require.NoError(t, k.kubeClient.CoreV1().Pods("default").Delete(ctx, unpatchedName, metav1.DeleteOptions{}))
	require.NoError(t, k.c.podsInformer.GetIndexer().Delete(evicted))
	k.c.deletePod(evicted)
	require.NoError(t, k.c.syncRoleReplicas(ctx, k.latest(), v2, nil))
	k.syncPods()
	require.Equal(t, v1, utils.ObjectRevision(k.pod(unpatchedName)))
	require.Nil(t, inplace.GetState(k.pod(unpatchedName)))

	// Age inProgName's StartedAt past the 60s progress deadline.
	inProg := k.pod(inProgName).DeepCopy()
	st := inplace.GetState(inProg)
	require.True(t, st.InProgress())
	st.StartedAt = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	raw, err := json.Marshal(st)
	require.NoError(t, err)
	inProg.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey] = string(raw)
	_, err = k.kubeClient.CoreV1().Pods("default").Update(ctx, inProg, metav1.UpdateOptions{})
	require.NoError(t, err)
	k.syncPods()

	// Move spec to v3 behind a raised Partition=1 so rollout cannot retarget the group.
	v3 := k.setSpec("img:v3")
	stored := k.latest()
	stored.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(1))
	_, err = k.kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(ctx, stored, metav1.UpdateOptions{})
	require.NoError(t, err)
	k.kubeClient.ClearActions()

	require.NoError(t, k.c.syncInPlaceUpdates(ctx, k.latest(), v3))
	deletedPods := func() map[string]bool {
		out := map[string]bool{}
		for _, action := range k.kubeClient.Actions() {
			if del, ok := action.(k8stesting.DeleteAction); ok && del.GetResource().Resource == "pods" {
				out[del.GetName()] = true
			}
		}
		return out
	}
	require.Eventually(t, func() bool {
		d := deletedPods()
		return d[doneName] && d[unpatchedName] && d[inProgName]
	}, 2*time.Second, 10*time.Millisecond, "whole-unit timeout must delete Done(%s), unpatched, and in-progress members", v2)
}

func TestSplitUnitBehindRaisedPartitionRepairsToHistoricalRevision(t *testing.T) {
	tests := []struct {
		name           string
		strategy       workloadv1alpha1.RolloutStrategyType
		policy         workloadv1alpha1.RecoveryPolicy
		roles          int
		workers        int32
		raisePartition func(ms *workloadv1alpha1.ModelServing)
	}{
		{
			name:     "ServingGroupRollingUpdate with raised group Partition",
			strategy: workloadv1alpha1.ServingGroupRollingUpdate,
			policy:   workloadv1alpha1.RoleRecreate,
			roles:    2,
			raisePartition: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(1))
			},
		},
		{
			name:     "RoleRollingUpdate with raised role Partition",
			strategy: workloadv1alpha1.RoleRollingUpdate,
			policy:   workloadv1alpha1.NoneRestartPolicy,
			roles:    1,
			workers:  1,
			raisePartition: func(ms *workloadv1alpha1.ModelServing) {
				ms.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(1))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
				ms := continuousModelServing(image, tt.strategy, tt.policy, tt.roles, tt.workers)
				if tt.strategy == workloadv1alpha1.RoleRollingUpdate {
					ms.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(0))
				} else {
					ms.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(0))
				}
				return ms
			}, "img:v1")
			v1 := utils.ModelServingRevision(k.ms)
			v2 := k.setSpec("img:v2")
			require.NoError(t, k.reconcile())
			for _, name := range k.names {
				k.kubelet(name)
			}

			// Interrupt Complete after flipping only one member to Done(v2).
			completed := ""
			k.failPatch = func(pod string) bool {
				if completed == "" {
					completed = pod
				}
				return pod != completed
			}
			require.Error(t, k.reconcile())
			k.failPatch = nil
			other := k.names[0]
			if other == completed {
				other = k.names[1]
			}
			require.Equal(t, v2, utils.ObjectRevision(k.pod(completed)))
			require.False(t, inplace.InProgress(k.pod(completed)))

			// Lose sibling and refill it at v1 (unannotated), leaving no member InProgress.
			evicted := k.pod(other)
			require.NoError(t, k.kubeClient.CoreV1().Pods("default").Delete(ctx, other, metav1.DeleteOptions{}))
			require.NoError(t, k.c.podsInformer.GetIndexer().Delete(evicted))
			k.c.deletePod(evicted)
			require.NoError(t, k.c.syncRoleReplicas(ctx, k.latest(), v2, nil))
			k.syncPods()
			require.Equal(t, v1, utils.ObjectRevision(k.pod(other)))
			require.Nil(t, inplace.GetState(k.pod(other)))

			// Move spec to v3 AND raise Partition=1 so regular rollout cannot select ordinal 0.
			v3 := k.setSpec("img:v3")
			stored := k.latest()
			tt.raisePartition(stored)
			_, err := k.kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(ctx, stored, metav1.UpdateOptions{})
			require.NoError(t, err)

			for step := 0; step < 10; step++ {
				require.NoError(t, k.reconcile())
				for _, name := range k.names {
					k.kubelet(name)
				}
				first, second := k.podIfExists(completed), k.podIfExists(other)
				if first != nil && second != nil && utils.ObjectRevision(first) == utils.ObjectRevision(second) &&
					!inplace.InProgress(first) && !inplace.InProgress(second) {
					break
				}
			}

			gotRev0 := utils.ObjectRevision(k.pod(completed))
			gotRev1 := utils.ObjectRevision(k.pod(other))
			assert.Equal(t, gotRev0, gotRev1, "partition-protected split unit must converge to a single revision")
			assert.NotEqual(t, v3, gotRev0, "partition-protected unit must not advance to desired revision v3")
			assert.Contains(t, []string{v1, v2}, gotRev0, "repaired revision must be a permitted historical revision")
			assert.False(t, inplace.InProgress(k.pod(completed)))
			assert.False(t, inplace.InProgress(k.pod(other)))
		})
	}
}

func TestRoleRollingUpdateSplitUnitConvergesAfterStoreRebuildFromEntry(t *testing.T) {
	ctx := context.Background()
	k := newInPlaceCluster(t, func(image string) *workloadv1alpha1.ModelServing {
		ms := continuousModelServing(image, workloadv1alpha1.RoleRollingUpdate, workloadv1alpha1.NoneRestartPolicy, 1, 1)
		ms.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(0))
		return ms
	}, "img:v1")
	v1 := utils.ModelServingRevision(k.ms)
	v2 := k.setSpec("img:v2")
	require.NoError(t, k.reconcile())
	for _, name := range k.names {
		k.kubelet(name)
	}

	entryName := k.names[0]
	workerName := k.names[1]
	// Interrupt Complete after flipping entry to Done(v2) only.
	k.failPatch = func(pod string) bool { return pod != entryName }
	require.Error(t, k.reconcile())
	k.failPatch = nil

	// Delete worker and let replica sync refill it at v1 (unannotated).
	evicted := k.pod(workerName)
	require.NoError(t, k.kubeClient.CoreV1().Pods("default").Delete(ctx, workerName, metav1.DeleteOptions{}))
	require.NoError(t, k.c.podsInformer.GetIndexer().Delete(evicted))
	k.c.deletePod(evicted)
	require.NoError(t, k.c.syncRoleReplicas(ctx, k.latest(), v2, nil))
	k.syncPods()
	refilled := k.pod(workerName)
	require.Equal(t, v1, utils.ObjectRevision(refilled))
	require.Nil(t, inplace.GetState(refilled))
	k.uids[workerName] = refilled.UID

	// Revert to v1 behind role Partition=1 persisted in the API.
	require.Equal(t, v1, k.setSpec("img:v1"))
	stored := k.latest()
	stored.Spec.Template.Roles[0].Partition = ptr.To(intstr.FromInt(1))
	_, err := k.kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(ctx, stored, metav1.UpdateOptions{})
	require.NoError(t, err)

	// Rebuild store visiting entry (Done v2) FIRST so Role records revision v2.
	k.c.store = datastore.New()
	entryPod := k.pod(entryName)
	workerPod := k.pod(workerName)
	require.NoError(t, k.c.podsInformer.GetIndexer().Update(entryPod))
	require.NoError(t, k.c.podsInformer.GetIndexer().Update(workerPod))
	k.c.addPod(entryPod)
	k.c.addPod(workerPod)

	// Replica sync must accept the unannotated v1 worker via Role-scoped sibling proof,
	// so the Role, which carries the abandoned revision v2 on its entry, is recreated on v1.
	k.recreateAllowed = true
	k.requireConverged()
}

func TestRoleRollingUpdateSiblingInPlaceProofIsScopedToRoleID(t *testing.T) {
	ctx := context.Background()
	kubeClient := kubefake.NewSimpleClientset()
	trackPodGeneration(kubeClient)
	c, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)

	ms := continuousModelServing("img:v2", workloadv1alpha1.RoleRollingUpdate, workloadv1alpha1.NoneRestartPolicy, 1, 0)
	ms.UID = "ms-uid"
	ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](2)
	roleName := ms.Spec.Template.Roles[0].Name
	v2 := utils.ModelServingRevision(ms)
	recordTestRevision(t, kubeClient, ms, v2)

	// Role instance prefill-1 has Done(v2), while prefill-0 has an unannotated v1 Pod.
	doneState, err := json.Marshal(&inplace.State{Revision: v2, Done: true})
	require.NoError(t, err)
	otherInstancePod := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, "ms-0", roleName+"-1", v2, utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0]))
	otherInstancePod.Annotations = map[string]string{workloadv1alpha1.InPlaceUpdateStateAnnotationKey: string(doneState)}
	_, err = kubeClient.CoreV1().Pods("default").Create(ctx, otherInstancePod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(otherInstancePod))

	mismatched := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, "ms-0", roleName+"-0", "v1-old", "hash-old")
	_, err = kubeClient.CoreV1().Pods("default").Create(ctx, mismatched, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(mismatched))

	desiredPod := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, "ms-0", roleName+"-0", v2, utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0]))
	err = c.createPod(ctx, ms, "ms-0", roleName, roleName+"-0", ms.Spec.Template.Roles[0].DeepCopy(), desiredPod, true, nil, "entry")
	require.ErrorContains(t, err, "does not match expected identity", "sibling Role instance %s-1 must not relax identity verification for %s-0", roleName, roleName)
}

func TestStatuslessFirstStartDigestRevertFallsBackToRecreate(t *testing.T) {
	ctx := context.Background()
	f := newInPlaceFixture(t, func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.RecoveryPolicy = workloadv1alpha1.NoneRestartPolicy
	}, func(pod *corev1.Pod) {
		pod.Generation = 1
		pod.OwnerReferences[0].Controller = ptr.To(true)
	})
	// Simulate a Pod created on v1 (generation 1) before kubelet reported any ContainerStatuses.
	pod := f.syncPodFromAPI(t).DeepCopy()
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
	_, err := f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	pod = f.syncPodFromAPI(t)

	// Patch v1 -> v2 before any container status arrives.
	_, err = utils.CreateControllerRevision(ctx, f.kubeClient, f.newMS, f.newRev, f.newMS.Spec.Template.Roles)
	require.NoError(t, err)
	_, err = inplace.UpdateImages(ctx, f.kubeClient, pod, map[string]string{"prefill-container": "img:v2"}, f.newRev, time.Now())
	require.NoError(t, err)
	pod = f.syncPodFromAPI(t).DeepCopy()
	pod.Generation = 2

	// Kubelet starts c1 from generation 1 (observedGeneration=1) and reports a bare digest image.
	pod.Status = corev1.PodStatus{
		Phase:              corev1.PodRunning,
		ObservedGeneration: 1,
		Conditions:         []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, ObservedGeneration: 1}},
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:        "prefill-container",
			ContainerID: "c1",
			Image:       "sha256:1111111111111111111111111111111111111111111111111111111111111111",
			ImageID:     "id-v1",
		}},
	}
	_, err = f.kubeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.syncPodFromAPI(t)
	f.kubeClient.ClearActions()

	// The spec reverts to v1 (with recoveryPolicy: None) before the update finished.
	// Kubelet reports a generation as observed before it replaces the container, so
	// neither the generation nor a digest-only status tells whether c1 runs v1 or v2.
	// An unfinished update is never redirected, so the unit is recreated.
	revertedMS := f.oldMS.DeepCopy()
	revertedMS.Spec.RecoveryPolicy = workloadv1alpha1.NoneRestartPolicy
	require.NoError(t, f.controller.syncInPlaceUpdates(ctx, revertedMS, f.oldRev))
	assert.True(t, podDeleted(f), "a revert of an unfinished update falls back to recreation")
}
