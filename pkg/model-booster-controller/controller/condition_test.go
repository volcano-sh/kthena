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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workloadLister "github.com/volcano-sh/kthena/client-go/listers/workload/v1alpha1"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

// newConditionTestController returns a controller whose lister and clientset
// both hold mb, which is what updateModelBoosterStatus reads and writes.
func newConditionTestController(t *testing.T, mb *workload.ModelBooster) (*ModelBoosterController, *kthenafake.Clientset) {
	t.Helper()
	client := kthenafake.NewSimpleClientset(mb.DeepCopy())
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(mb.DeepCopy()))
	return &ModelBoosterController{
		client:             client,
		modelBoosterLister: workloadLister.NewModelBoosterLister(indexer),
	}, client
}

func testModelBooster() *workload.ModelBooster {
	return &workload.ModelBooster{
		ObjectMeta: metav1.ObjectMeta{Name: "mb", Namespace: "default", Generation: 3},
	}
}

func storedCondition(t *testing.T, client *kthenafake.Clientset, condType workload.ModelStatusConditionType) *metav1.Condition {
	t.Helper()
	got, err := client.WorkloadV1alpha1().ModelBoosters("default").Get(context.Background(), "mb", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(3), got.Status.ObservedGeneration)
	return meta.FindStatusCondition(got.Status.Conditions, string(condType))
}

func TestSetModelConditions(t *testing.T) {
	tests := []struct {
		name     string
		set      func(*ModelBoosterController, *workload.ModelBooster) error
		condType workload.ModelStatusConditionType
		status   metav1.ConditionStatus
		reason   string
		message  string
	}{
		{
			name: "init",
			set: func(mc *ModelBoosterController, mb *workload.ModelBooster) error {
				return mc.setModelInitCondition(context.Background(), mb)
			},
			condType: workload.ModelStatusConditionTypeInitialized,
			status:   metav1.ConditionTrue,
			reason:   ModelInitsReason,
			message:  "ModelBooster initialized",
		},
		{
			name: "processing",
			set: func(mc *ModelBoosterController, mb *workload.ModelBooster) error {
				return mc.setModelProcessingCondition(context.Background(), mb)
			},
			condType: workload.ModelStatusConditionTypeActive,
			status:   metav1.ConditionFalse,
			reason:   ModelProcessingReason,
			message:  "ModelBooster not ready yet",
		},
		{
			name: "active",
			set: func(mc *ModelBoosterController, mb *workload.ModelBooster) error {
				return mc.setModelActiveCondition(context.Background(), mb)
			},
			condType: workload.ModelStatusConditionTypeActive,
			status:   metav1.ConditionTrue,
			reason:   ModelActiveReason,
			message:  "ModelBooster is ready",
		},
		{
			name: "failed",
			set: func(mc *ModelBoosterController, mb *workload.ModelBooster) error {
				mc.setModelFailedCondition(context.Background(), mb, errors.New("boom"))
				return nil
			},
			condType: workload.ModelStatusConditionTypeFailed,
			status:   metav1.ConditionTrue,
			reason:   ModelFailedReason,
			message:  "boom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mb := testModelBooster()
			mc, client := newConditionTestController(t, mb)

			require.NoError(t, tt.set(mc, mb))

			cond := storedCondition(t, client, tt.condType)
			require.NotNil(t, cond)
			assert.Equal(t, tt.status, cond.Status)
			assert.Equal(t, tt.reason, cond.Reason)
			assert.Equal(t, tt.message, cond.Message)
			// The caller's object reflects the persisted status.
			assert.NotNil(t, meta.FindStatusCondition(mb.Status.Conditions, string(tt.condType)))
		})
	}
}

func TestSetModelActiveAfterProcessingFlipsActiveCondition(t *testing.T) {
	mb := testModelBooster()
	mc, client := newConditionTestController(t, mb)

	require.NoError(t, mc.setModelProcessingCondition(context.Background(), mb))
	require.NoError(t, mc.setModelActiveCondition(context.Background(), mb))

	cond := storedCondition(t, client, workload.ModelStatusConditionTypeActive)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, ModelActiveReason, cond.Reason)
}

func TestSetModelConditionReturnsErrorWhenNotInLister(t *testing.T) {
	mc := &ModelBoosterController{
		client:             kthenafake.NewSimpleClientset(),
		modelBoosterLister: workloadLister.NewModelBoosterLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
	}
	mb := testModelBooster()

	assert.Error(t, mc.setModelInitCondition(context.Background(), mb))
	assert.Error(t, mc.setModelProcessingCondition(context.Background(), mb))
	assert.Error(t, mc.setModelActiveCondition(context.Background(), mb))
	// setModelFailedCondition only logs the update error; it must not panic.
	mc.setModelFailedCondition(context.Background(), mb, errors.New("boom"))
}
