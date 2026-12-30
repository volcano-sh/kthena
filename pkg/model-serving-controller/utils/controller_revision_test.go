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

package utils

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func TestCreateControllerRevision(t *testing.T) {
	ctx := context.Background()
	client := kubefake.NewSimpleClientset()

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
			UID:       "test-uid",
		},
		TypeMeta: metav1.TypeMeta{
			APIVersion: "workload.kthena.io/v1alpha1",
			Kind:       "ModelServing",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name: "prefill",
					},
				},
			},
		},
	}

	templateData := ms.Spec.Template.Roles

	// Test creating a ControllerRevision
	cr, err := CreateControllerRevision(ctx, client, ms, "revision-v1", templateData)
	assert.NoError(t, err)
	assert.NotNil(t, cr)
	assert.Equal(t, "test-ms-revision-v1", cr.Name)
	assert.Equal(t, "default", cr.Namespace)
	assert.Equal(t, "test-ms", cr.Labels[ControllerRevisionLabelKey])
	assert.Equal(t, "revision-v1", cr.Labels[ControllerRevisionRevisionLabelKey])

	// A hash collision or corrupted historical snapshot must never be repaired
	// by overwriting data referenced by live stable or surge resources.
	_, err = CreateControllerRevision(ctx, client, ms, "revision-v1", []workloadv1alpha1.Role{{Name: "decode"}})
	assert.ErrorContains(t, err, "already exists with different template data")
	persisted, err := GetControllerRevision(ctx, client, ms, "revision-v1")
	assert.NoError(t, err)
	roles, err := GetRolesFromControllerRevision(persisted)
	assert.NoError(t, err)
	assert.Equal(t, "prefill", roles[0].Name)
}

func TestGetControllerRevision(t *testing.T) {
	ctx := context.Background()
	client := kubefake.NewSimpleClientset()

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
			UID:       "test-uid",
		},
		TypeMeta: metav1.TypeMeta{
			APIVersion: "workload.kthena.io/v1alpha1",
			Kind:       "ModelServing",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name: "prefill",
					},
				},
			},
		},
	}

	templateData := ms.Spec.Template.Roles

	// Create multiple ControllerRevisions
	revisions := []string{"revision-v1", "revision-v2", "revision-v3"}
	for _, rev := range revisions {
		_, err := CreateControllerRevision(ctx, client, ms, rev, templateData)
		assert.NoError(t, err)
	}

	// GetControllerRevision should return the ControllerRevision
	cr, err := GetControllerRevision(ctx, client, ms, "revision-v2")
	assert.NoError(t, err)
	assert.NotNil(t, cr)
	assert.Equal(t, "test-ms-revision-v2", cr.Name)
	assert.Equal(t, "revision-v2", cr.Labels[ControllerRevisionRevisionLabelKey])

	// A complete, owned suffix object is not a substitute for a missing source.
	alias := cr.DeepCopy()
	alias.Name += "-baseline"
	alias.Annotations = map[string]string{
		ControllerRevisionDataVersionAnnotation:          ControllerRevisionDataVersionV1,
		"modelserving.volcano.sh/legacy-revision-source": cr.Name,
	}
	data, err := BuildRevisionData(ms)
	require.NoError(t, err)
	alias.Data.Raw = data
	_, err = client.AppsV1().ControllerRevisions(ms.Namespace).Create(ctx, alias, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, client.AppsV1().ControllerRevisions(ms.Namespace).Delete(ctx, cr.Name, metav1.DeleteOptions{}))
	client.ClearActions()
	missing, err := GetControllerRevision(ctx, client, ms, "revision-v2")
	require.NoError(t, err)
	require.Nil(t, missing)
	require.Len(t, client.Actions(), 1, "missing history must not probe a suffix alias")
	require.Equal(t, cr.Name, client.Actions()[0].(clienttesting.GetAction).GetName())

	wantErr := apierrors.NewServiceUnavailable("injected primary read failure")
	client.PrependReactor("get", "controllerrevisions", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.GetAction).GetName() == cr.Name {
			return true, nil, wantErr
		}
		return false, nil, nil
	})
	missing, err = GetControllerRevision(ctx, client, ms, "revision-v2")
	require.ErrorIs(t, err, wantErr)
	require.Nil(t, missing)
}

// TestCleanupOldControllerRevisions_PreservesCurrentAndUpdateRevisions tests that
// CleanupOldControllerRevisions always preserves CurrentRevision and UpdateRevision
func TestCleanupOldControllerRevisions_PreservesCurrentAndUpdateRevisions(t *testing.T) {
	ctx := context.Background()
	client := kubefake.NewSimpleClientset()

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
			UID:       "test-uid",
		},
		TypeMeta: metav1.TypeMeta{
			APIVersion: "workload.kthena.io/v1alpha1",
			Kind:       "ModelServing",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name: "prefill",
					},
				},
			},
		},
		Status: workloadv1alpha1.ModelServingStatus{
			// Set CurrentRevision and UpdateRevision to older revisions that would normally be deleted
			CurrentRevision: "revision-v1",
			UpdateRevision:  "revision-v5",
		},
	}

	templateData := ms.Spec.Template.Roles

	// Create a few revisions to test cleanup
	// The revisions that are not CurrentRevision or UpdateRevision should be deleted
	revisions := []string{"revision-v1", "revision-v2", "revision-v3", "revision-v4", "revision-v5"}
	for _, rev := range revisions {
		_, err := CreateControllerRevision(ctx, client, ms, rev, templateData)
		assert.NoError(t, err)
	}

	// Manually run cleanup
	err := CleanupOldControllerRevisions(ctx, client, ms)
	assert.NoError(t, err)

	// List all remaining ControllerRevisions
	selector := labels.SelectorFromSet(map[string]string{
		ControllerRevisionLabelKey: ms.Name,
	})
	list, err := client.AppsV1().ControllerRevisions(ms.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector.String(),
	})
	assert.NoError(t, err)

	// Verify CurrentRevision and UpdateRevision are preserved
	currentRevisionName := GenerateControllerRevisionName(ms.GetName(), ms.Status.CurrentRevision)
	updateRevisionName := GenerateControllerRevisionName(ms.GetName(), ms.Status.UpdateRevision)

	remainingRevisionNames := make(map[string]bool)
	for _, cr := range list.Items {
		remainingRevisionNames[cr.Name] = true
	}

	// CurrentRevision should be preserved even though it's old
	currentCR, err := GetControllerRevision(ctx, client, ms, ms.Status.CurrentRevision)
	assert.NoError(t, err, "CurrentRevision should be preserved")
	assert.NotNil(t, currentCR, "CurrentRevision ControllerRevision should exist")
	assert.True(t, remainingRevisionNames[currentRevisionName],
		"CurrentRevision %s should be in remaining revisions", currentRevisionName)

	// UpdateRevision should be preserved even though it's old
	updateCR, err := GetControllerRevision(ctx, client, ms, ms.Status.UpdateRevision)
	assert.NoError(t, err, "UpdateRevision should be preserved")
	assert.NotNil(t, updateCR, "UpdateRevision ControllerRevision should exist")
	assert.True(t, remainingRevisionNames[updateRevisionName],
		"UpdateRevision %s should be in remaining revisions", updateRevisionName)

	// Verify other revisions (not CurrentRevision or UpdateRevision) are deleted
	assert.False(t, remainingRevisionNames["revision-v2"], "revision-v2 should be deleted")
	assert.False(t, remainingRevisionNames["revision-v3"], "revision-v3 should be deleted")
	assert.False(t, remainingRevisionNames["revision-v4"], "revision-v4 should be deleted")

	// The total number of preserved revisions should be exactly 2 (CurrentRevision and UpdateRevision)
	assert.Equal(t, 2, len(list.Items),
		"Should preserve exactly CurrentRevision and UpdateRevision")
}

func TestModelServingAtRevision(t *testing.T) {
	ctx := context.Background()
	newMS := func(schedulerName, image string) *workloadv1alpha1.ModelServing {
		return &workloadv1alpha1.ModelServing{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ms", Namespace: "default", UID: "test-uid"},
			Spec: workloadv1alpha1.ModelServingSpec{
				SchedulerName: schedulerName,
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
					Name: "decode",
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "engine", Image: image}},
					}},
				}}},
			},
		}
	}
	current := newMS("current-scheduler", "engine:v2")
	source := newMS("source-scheduler", "engine:v1")

	t.Run("legacy revision restores the Roles only", func(t *testing.T) {
		client := kubefake.NewSimpleClientset()
		cr, err := CreateControllerRevision(ctx, client, current, "legacy", source.Spec.Template.Roles)
		require.NoError(t, err)

		got, err := ModelServingAtRevision(current, cr)
		require.NoError(t, err)
		assert.Equal(t, "engine:v1", got.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image)
		assert.Equal(t, "current-scheduler", got.Spec.SchedulerName)
		assert.Equal(t, "engine:v2", current.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image, "the input is not mutated")
	})

	t.Run("v1 revision restores every revisioned field", func(t *testing.T) {
		client := kubefake.NewSimpleClientset()
		data, err := BuildRevisionData(source)
		require.NoError(t, err)
		cr, _, err := RecordModelServingRevision(ctx, client, current, data)
		require.NoError(t, err)

		got, err := ModelServingAtRevision(current, cr)
		require.NoError(t, err)
		assert.Equal(t, "engine:v1", got.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image)
		assert.Equal(t, "source-scheduler", got.Spec.SchedulerName)
	})

	t.Run("unreadable revision", func(t *testing.T) {
		_, err := ModelServingAtRevision(current, &appsv1.ControllerRevision{})
		assert.Error(t, err)
	})
}

func TestReleaseControllerRevisions(t *testing.T) {
	ctx := context.Background()
	ms := &workloadv1alpha1.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "serve", Namespace: "default", UID: "ms-uid"}}
	previous := ms.DeepCopy()
	previous.UID = "previous-uid"
	controller := *metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind)
	nonController := controller
	nonController.Controller = nil
	other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid"}
	data := []byte(`{"spec":{"schedulerName":"volcano","plugins":[]}}`)
	newRevision := func(name string, owners ...metav1.OwnerReference) *appsv1.ControllerRevision {
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: ms.Namespace,
				Labels:          map[string]string{ControllerRevisionLabelKey: ms.Name},
				OwnerReferences: owners,
			},
			Data:     runtime.RawExtension{Raw: data},
			Revision: 1,
		}
	}
	client := kubefake.NewSimpleClientset(
		newRevision("serve-a", controller, other),
		newRevision("serve-b", nonController),
		// Owned by an earlier ModelServing with the same name.
		newRevision("serve-c", *metav1.NewControllerRef(previous, workloadv1alpha1.ModelServingKind)),
	)

	require.NoError(t, ReleaseControllerRevisions(ctx, client, ms))

	want := map[string][]metav1.OwnerReference{
		"serve-a": {other},
		"serve-b": nil,
		"serve-c": {*metav1.NewControllerRef(previous, workloadv1alpha1.ModelServingKind)},
	}
	for name, owners := range want {
		got, err := client.AppsV1().ControllerRevisions(ms.Namespace).Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.ElementsMatch(t, owners, got.OwnerReferences, name)
		assert.Equal(t, data, got.Data.Raw, name)
	}
}
