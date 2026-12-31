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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	kthenascheme "github.com/volcano-sh/kthena/client-go/clientset/versioned/scheme"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/reference"
	volcanofake "volcano.sh/apis/pkg/client/clientset/versioned/fake"
)

func TestEventRecorderSchemeRecognizesKthenaTypes(t *testing.T) {
	tests := []struct {
		name string
		obj  runtime.Object
		want schema.GroupVersionKind
	}{
		{
			name: "ModelServing",
			obj:  &workloadv1alpha1.ModelServing{},
			want: workloadv1alpha1.SchemeGroupVersion.WithKind("ModelServing"),
		},
		{
			name: "ModelServingList",
			obj:  &workloadv1alpha1.ModelServingList{},
			want: workloadv1alpha1.SchemeGroupVersion.WithKind("ModelServingList"),
		},
		{
			name: "ModelBooster",
			obj:  &workloadv1alpha1.ModelBooster{},
			want: workloadv1alpha1.SchemeGroupVersion.WithKind("ModelBooster"),
		},
		{
			name: "AutoscalingPolicy",
			obj:  &workloadv1alpha1.AutoscalingPolicy{},
			want: workloadv1alpha1.SchemeGroupVersion.WithKind("AutoscalingPolicy"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gvks, _, err := kthenascheme.Scheme.ObjectKinds(tt.obj)
			require.NoError(t, err)
			require.NotEmpty(t, gvks)
			assert.Equal(t, tt.want, gvks[0])
		})
	}
}

func TestEventRecorderSchemeResolvesModelServingReference(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
			UID:       "test-uid",
		},
	}

	ref, err := reference.GetReference(kthenascheme.Scheme, ms)
	require.NoError(t, err)
	assert.Equal(t, "ModelServing", ref.Kind)
	assert.Equal(t, workloadv1alpha1.SchemeGroupVersion.String(), ref.APIVersion)
	assert.Equal(t, ms.Name, ref.Name)
	assert.Equal(t, ms.Namespace, ref.Namespace)
	assert.Equal(t, ms.UID, ref.UID)
}

func TestNewModelServingControllerDoesNotMutateGlobalScheme(t *testing.T) {
	c, err := NewModelServingController(
		kubefake.NewSimpleClientset(),
		kthenafake.NewSimpleClientset(),
		volcanofake.NewSimpleClientset(),
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)
	require.NotNil(t, c)

	_, _, err = kubescheme.Scheme.ObjectKinds(&workloadv1alpha1.ModelServing{})
	assert.True(t, runtime.IsNotRegisteredError(err),
		"constructing the controller must not register workload types into the shared client-go scheme, got err=%v", err)
}
