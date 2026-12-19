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

package plugins

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func drainTestModelServing(annotations map[string]string) *workloadv1alpha1.ModelServing {
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "ms", Namespace: "default", Annotations: annotations},
	}
}

func drainTestPod() *corev1.Pod {
	return &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name:  "engine",
		Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 8000}},
	}}}}
}

func TestNewDrainPlugin(t *testing.T) {
	for _, tt := range []struct {
		name string
		ms   *workloadv1alpha1.ModelServing
		want bool
	}{
		{name: "nil ModelServing"},
		{name: "annotation missing", ms: drainTestModelServing(nil)},
		{name: "disabled", ms: drainTestModelServing(map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: "0s"})},
		{name: "invalid", ms: drainTestModelServing(map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: "abc"})},
		{name: "too small", ms: drainTestModelServing(map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: "30s"})},
		{name: "enabled", ms: drainTestModelServing(map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: "300s"}), want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NewDrainPlugin(tt.ms) != nil)
		})
	}
}

func TestDrainPluginOnPodCreate(t *testing.T) {
	ms := drainTestModelServing(map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: "300s"})
	plugin := NewDrainPlugin(ms)
	require.NotNil(t, plugin)

	t.Run("injects the hook and env", func(t *testing.T) {
		pod := drainTestPod()
		require.NoError(t, plugin.OnPodCreate(context.Background(), &HookRequest{ModelServing: ms, Pod: pod, Role: &workloadv1alpha1.Role{}}))

		container := pod.Spec.Containers[0]
		require.NotNil(t, container.Lifecycle)
		require.NotNil(t, container.Lifecycle.PreStop)
		require.NotNil(t, container.Lifecycle.PreStop.HTTPGet)
		assert.Equal(t, "/drain", container.Lifecycle.PreStop.HTTPGet.Path)
		require.Len(t, pod.Spec.InitContainers, 1)
		assert.Contains(t, pod.Spec.InitContainers[0].Args, "http://localhost:8000")
	})

	t.Run("reads the KV buffer from the Role", func(t *testing.T) {
		role := &workloadv1alpha1.Role{EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Metadata: &workloadv1alpha1.Metadata{Annotations: map[string]string{workloadv1alpha1.DrainKVBufferAnnotationKey: "20s"}},
		}}
		pod := drainTestPod()
		require.NoError(t, plugin.OnPodCreate(context.Background(), &HookRequest{ModelServing: ms, Pod: pod, Role: role}))

		env := map[string]string{}
		for _, e := range pod.Spec.InitContainers[0].Env {
			env[e.Name] = e.Value
		}
		assert.Equal(t, "20", env["DRAIN_BUFFER_SECONDS"])
	})

	t.Run("tolerates a missing Role", func(t *testing.T) {
		pod := drainTestPod()
		require.NoError(t, plugin.OnPodCreate(context.Background(), &HookRequest{ModelServing: ms, Pod: pod}))
		assert.NotNil(t, pod.Spec.Containers[0].Lifecycle.PreStop)
	})

	t.Run("warns instead of reserving a shared host port", func(t *testing.T) {
		pod := drainTestPod()
		pod.Spec.HostNetwork = true
		before := pod.DeepCopy()
		recorder := record.NewFakeRecorder(1)
		require.NoError(t, plugin.OnPodCreate(context.Background(), &HookRequest{ModelServing: ms, Pod: pod, Recorder: recorder}))
		assert.Equal(t, before, pod)
		require.Len(t, recorder.Events, 1)
		event := <-recorder.Events
		assert.Contains(t, event, "Warning DrainSkipped")
		assert.Contains(t, event, "hostNetwork")
	})

	t.Run("keeps a preStop hook declared earlier", func(t *testing.T) {
		pod := drainTestPod()
		existing := &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"sleep", "5"}}}
		pod.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{PreStop: existing}
		recorder := record.NewFakeRecorder(1)
		require.NoError(t, plugin.OnPodCreate(context.Background(), &HookRequest{ModelServing: ms, Pod: pod, Recorder: recorder}))
		require.Len(t, recorder.Events, 1)
		assert.Contains(t, <-recorder.Events, "DrainSkipped")
		assert.Equal(t, existing, pod.Spec.Containers[0].Lifecycle.PreStop)
	})

	t.Run("ignores requests without a Pod or ModelServing", func(t *testing.T) {
		require.NoError(t, plugin.OnPodCreate(context.Background(), nil))
		require.NoError(t, plugin.OnPodCreate(context.Background(), &HookRequest{ModelServing: ms}))
		require.NoError(t, plugin.OnPodCreate(context.Background(), &HookRequest{Pod: drainTestPod()}))
	})
}

func TestDrainPluginSupportsInPlaceUpdate(t *testing.T) {
	ms := drainTestModelServing(map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: "300s"})
	chain := (*Chain)(nil).WithManagedPlugin(NewDrainPlugin(ms), nil)

	name, unsupported := chain.PluginWithoutInPlaceUpdate()
	assert.False(t, unsupported, "drain must not force a fallback to recreate, got %q", name)
}
