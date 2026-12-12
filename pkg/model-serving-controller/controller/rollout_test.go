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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func TestCoordinatedRolloutRefreshesPolicyAfterInPlaceCompletionWhenSwitchedToRecreate(t *testing.T) {
	f := newCoordinatedInPlaceFixture(t)

	// Start wave 1 (ordinal 3 for both roles) via InPlaceUpdateMethod.
	f.reconcileRollout(t)
	for _, role := range []string{"prefill", "decode"} {
		require.Equal(t, []int{3}, f.startedOrdinals(t, role))
	}

	// Finish restarts on ordinal 3, then switch UpdateMethod back to Recreate.
	for _, role := range []string{"prefill", "decode"} {
		for member := 0; member < 2; member++ {
			f.restartMember(t, role, 3, member)
		}
	}
	f.ms.Spec.RolloutStrategy.UpdateMethod = workloadv1alpha1.RecreateUpdateMethod
	require.NoError(t, f.controller.modelServingsInformer.GetIndexer().Update(f.ms))

	// Completing wave 1 writes Pods, so coordinated rollout refreshes policy and
	// starts wave 2 (ordinal 2) via Recreate in the same round.
	f.reconcileRollout(t)

	for _, role := range []string{"prefill", "decode"} {
		for member := 0; member < 2; member++ {
			completed := f.pod(t, role, 3, member)
			assert.Equal(t, f.newRev, utils.ObjectRevision(completed), "wave 1 %s member %d should complete in place", role, member)

			_, err := f.controller.kubeClientSet.CoreV1().Pods(f.ms.Namespace).Get(
				context.Background(),
				utils.GeneratePodName(f.group, utils.GenerateRoleID(role, 2), member),
				metav1.GetOptions{},
			)
			assert.True(t, apierrors.IsNotFound(err), "wave 2 %s member %d should be recreated in the same round after in-place completion", role, member)
		}
	}
}
