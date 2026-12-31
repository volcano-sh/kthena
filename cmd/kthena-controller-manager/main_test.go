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

package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/controller"
)

func TestParseControllers(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected map[string]bool
	}{
		{
			name:  "wildcard_only",
			input: []string{"*"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
				controller.AutoscalerController:   true,
			},
		},
		{
			name:  "wildcard_with_other_controllers",
			input: []string{"*", "modelserving"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
				controller.AutoscalerController:   true,
			},
		},
		{
			name:  "single_controller_modelserving",
			input: []string{"modelserving"},
			expected: map[string]bool{
				controller.ModelServingController: true,
			},
		},
		{
			name:  "single_controller_modelbooster",
			input: []string{"modelbooster"},
			expected: map[string]bool{
				controller.ModelBoosterController: true,
			},
		},
		{
			name:  "single_controller_autoscaler",
			input: []string{"autoscaler"},
			expected: map[string]bool{
				controller.AutoscalerController: true,
			},
		},
		{
			name:  "multiple_controllers",
			input: []string{"modelserving", "modelbooster"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
			},
		},
		{
			name:  "all_controllers_explicit",
			input: []string{"modelserving", "modelbooster", "autoscaler"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
				controller.AutoscalerController:   true,
			},
		},
		{
			name:  "controllers_with_spaces",
			input: []string{" modelserving ", " modelbooster "},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
			},
		},
		{
			name:  "invalid_controller_name",
			input: []string{"invalid"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
				controller.AutoscalerController:   true,
			},
		},
		{
			name:  "mixed_valid_and_invalid_controllers",
			input: []string{"modelserving", "invalid"},
			expected: map[string]bool{
				controller.ModelServingController: true,
			},
		},
		{
			name:  "only_commas",
			input: []string{",,"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
				controller.AutoscalerController:   true,
			},
		},
		{
			name:  "invalid_with_no_valid_controllers",
			input: []string{"invalid1", "invalid2"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
				controller.AutoscalerController:   true,
			},
		},
		{
			name:  "duplicate_valid_controllers",
			input: []string{"modelserving", "modelserving"},
			expected: map[string]bool{
				controller.ModelServingController: true,
			},
		},
		{
			name:  "invalid_controller",
			input: []string{"*modelserving"},
			expected: map[string]bool{
				controller.ModelServingController: true,
				controller.ModelBoosterController: true,
				controller.AutoscalerController:   true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseControllers(tt.input)
			assert.Equal(t, tt.expected, result, "parseControllers(%q) result mismatch", tt.input)
		})
	}
}

func TestNewEvictionHandlerServesFromCache(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ms", UID: "ms-uid"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace:       "default",
		Name:            "pod",
		Labels:          map[string]string{workloadv1alpha1.ModelServingNameLabelKey: ms.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind)},
	}}
	kubeClient := kubefake.NewClientset(pod)
	kthenaClient := kthenafake.NewClientset(ms)
	handler := newEvictionHandler(t.Context(), kubeClient, kthenaClient, time.Minute)

	const review = `{"request":{"uid":"1","namespace":"default","name":"pod","resource":{"version":"v1","resource":"pods"},"subResource":"eviction"}}`
	isGet := func(a k8stesting.Action) bool { return a.GetVerb() == "get" }

	assert.Eventually(t, func() bool {
		kubeClient.ClearActions()
		kthenaClient.ClearActions()
		w := httptest.NewRecorder()
		handler.Handle(w, httptest.NewRequest(http.MethodPost, "/validate-eviction", strings.NewReader(review)))
		assert.Contains(t, w.Body.String(), `"allowed":true`)
		return !slices.ContainsFunc(kubeClient.Actions(), isGet) && !slices.ContainsFunc(kthenaClient.Actions(), isGet)
	}, 5*time.Second, 10*time.Millisecond, "eviction still reads the Pod or ModelServing from the API server")
}
