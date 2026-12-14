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
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	volcanofake "volcano.sh/apis/pkg/client/clientset/versioned/fake"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func drainTestModelServing(annotations map[string]string) *workload.ModelServing {
	return &workload.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "drain-ms", Namespace: "default", Annotations: annotations},
		Spec: workload.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workload.ServingGroup{Roles: []workload.Role{{
				Name:     "prefill",
				Replicas: ptr.To[int32](1),
				EntryTemplate: workload.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  "engine",
					Image: "engine:v1",
					Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 8000}},
				}}}},
			}}},
		},
	}
}

func TestBuildPluginChainDrain(t *testing.T) {
	c, err := NewModelServingController(kubefake.NewSimpleClientset(), kthenafake.NewSimpleClientset(), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
	require.NoError(t, err)

	t.Run("disabled keeps the chain nil", func(t *testing.T) {
		chain, err := c.buildPluginChain(drainTestModelServing(nil))
		require.NoError(t, err)
		assert.Nil(t, chain)
	})

	t.Run("enabled allows in-place updates", func(t *testing.T) {
		ms := drainTestModelServing(map[string]string{workload.DrainTimeoutAnnotationKey: "300s"})
		chain, err := c.buildPluginChain(ms)
		require.NoError(t, err)
		require.NotNil(t, chain)
		name, unsupported := chain.PluginWithoutInPlaceUpdate()
		assert.False(t, unsupported, "plugin %s forces recreate", name)
	})
}

// The drain hook is injected by the plugin chain when the controller creates the Pod,
// not when the Pod object is rendered.
func TestCreatePodInjectsDrainHookThroughPlugin(t *testing.T) {
	for _, tt := range []struct {
		name        string
		annotations map[string]string
		wantHook    bool
	}{
		{name: "enabled", annotations: map[string]string{workload.DrainTimeoutAnnotationKey: "300s"}, wantHook: true},
		{name: "disabled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			c, err := NewModelServingController(kubeClient, kthenafake.NewSimpleClientset(), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			ms := drainTestModelServing(tt.annotations)
			role := ms.Spec.Template.Roles[0]

			rendered := utils.GenerateEntryPod(role, ms, "drain-ms-0", "prefill-0", "rev", "hash")
			assert.Nil(t, rendered.Spec.Containers[0].Lifecycle, "rendering a Pod must not inject the drain hook")

			chain, err := c.buildPluginChain(ms)
			require.NoError(t, err)
			require.NoError(t, c.createPodsByRoleWithContext(context.Background(), role, ms, 0, 0, "rev", "hash", chain))

			pod, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), utils.GeneratePodName("drain-ms-0", "prefill-0", 0), metav1.GetOptions{})
			require.NoError(t, err)
			lifecycle := pod.Spec.Containers[0].Lifecycle
			if !tt.wantHook {
				assert.True(t, lifecycle == nil || lifecycle.PreStop == nil)
				return
			}
			require.NotNil(t, lifecycle)
			require.NotNil(t, lifecycle.PreStop)
			require.NotNil(t, lifecycle.PreStop.HTTPGet)
			assert.Equal(t, "/drain", lifecycle.PreStop.HTTPGet.Path)
			require.Len(t, pod.Spec.InitContainers, 1)
			assert.Equal(t, ptr.To(corev1.ContainerRestartPolicyAlways), pod.Spec.InitContainers[0].RestartPolicy)
		})
	}
}
