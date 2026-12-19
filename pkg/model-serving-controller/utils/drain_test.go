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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func msWithAnnotation(value string) *workloadv1alpha1.ModelServing {
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "demo",
			Namespace:   "default",
			Annotations: map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: value},
		},
	}
}

func TestParseDrainConfig(t *testing.T) {
	cases := []struct {
		name        string
		value       string
		set         bool
		wantEnabled bool
		wantInvalid bool
		wantSeconds int
	}{
		{name: "missing", set: false},
		{name: "zero", value: "0s", set: true},
		{name: "invalid", value: "abc", set: true, wantInvalid: true},
		{name: "too small", value: "30s", set: true, wantInvalid: true},
		{name: "enabled", value: "300s", set: true, wantEnabled: true, wantSeconds: 300},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := &workloadv1alpha1.ModelServing{}
			if tc.set {
				ms.Annotations = map[string]string{workloadv1alpha1.DrainTimeoutAnnotationKey: tc.value}
			}
			got := ParseDrainConfig(ms)
			if got.Enabled != tc.wantEnabled || got.Invalid != tc.wantInvalid || got.TimeoutSeconds != tc.wantSeconds {
				t.Fatalf("ParseDrainConfig(%q) = %+v", tc.value, got)
			}
		})
	}
}

func TestParseRoleBuffer(t *testing.T) {
	roleWith := func(value string, set bool) workloadv1alpha1.Role {
		role := workloadv1alpha1.Role{}
		if set {
			role.EntryTemplate.Metadata = &workloadv1alpha1.Metadata{
				Annotations: map[string]string{workloadv1alpha1.DrainKVBufferAnnotationKey: value},
			}
		}
		return role
	}
	cases := []struct {
		name  string
		value string
		set   bool
		want  int
	}{
		{name: "missing", set: false},
		{name: "zero", value: "0s", set: true, want: 0},
		{name: "invalid", value: "abc", set: true, want: 0},
		{name: "negative", value: "-5s", set: true, want: 0},
		{name: "normal", value: "20s", set: true, want: 20},
		{name: "clamped", value: "120s", set: true, want: 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseRoleBuffer(roleWith(tc.value, tc.set)); got != tc.want {
				t.Fatalf("ParseRoleBuffer(%q) = %d, want %d", tc.value, got, tc.want)
			}
		})
	}
}

func drainTestPod(withPorts bool) *corev1.Pod {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "engine"}},
		},
	}
	if withPorts {
		pod.Spec.Containers[0].Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8000}}
	}
	return pod
}

func TestApplyDrain(t *testing.T) {
	t.Setenv("KTHENA_RUNTIME_IMAGE", "registry/runtime:test")
	pod := drainTestPod(true)
	pod.Spec.InitContainers = []corev1.Container{{Name: "downloader"}}
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
		Name: "inference", Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 8001}},
	})
	require.NoError(t, ApplyDrain(pod, workloadv1alpha1.Role{}, msWithAnnotation("300s")))
	assert.Nil(t, pod.Spec.Containers[0].Lifecycle)
	engine := pod.Spec.Containers[1]
	assert.Empty(t, engine.Env)
	require.NotNil(t, engine.Lifecycle)
	require.NotNil(t, engine.Lifecycle.PreStop)
	hook := engine.Lifecycle.PreStop.HTTPGet
	require.NotNil(t, hook)
	assert.Equal(t, "/drain", hook.Path)
	assert.Equal(t, 8900, hook.Port.IntValue())
	require.Len(t, pod.Spec.InitContainers, 2)
	assert.Equal(t, corev1.Container{Name: "downloader"}, pod.Spec.InitContainers[0])
	runtime := pod.Spec.InitContainers[1]
	assert.Equal(t, "registry/runtime:test", runtime.Image)
	assert.Equal(t, ptr.To(corev1.ContainerRestartPolicyAlways), runtime.RestartPolicy)
	assert.Contains(t, runtime.Args, "--drain-only")
	assert.Contains(t, runtime.Args, "http://localhost:8001")
	assert.Contains(t, runtime.Env, corev1.EnvVar{Name: "DRAIN_BUDGET_SECONDS", Value: "21"})
}

func TestDrainRuntimeDefaults(t *testing.T) {
	defaultProfile := &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	for _, tc := range []struct {
		name        string
		podContext  *corev1.PodSecurityContext
		wantUID     *int64
		wantProfile *corev1.SeccompProfile
	}{
		{"image defaults to root", nil, ptr.To[int64](65532), defaultProfile},
		{"non-root without UID", &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true)}, ptr.To[int64](65532), defaultProfile},
		{"restricted pod", &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true), SeccompProfile: defaultProfile}, ptr.To[int64](65532), nil},
		{"root pod", &corev1.PodSecurityContext{
			RunAsUser: ptr.To[int64](0), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
		}, ptr.To[int64](65532), defaultProfile},
		{"inherit explicit UID and profile", &corev1.PodSecurityContext{
			RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To[int64](1234),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeLocalhost, LocalhostProfile: ptr.To("profiles/runtime.json")},
		}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KTHENA_RUNTIME_IMAGE", "")
			pod := drainTestPod(true)
			pod.Spec.SecurityContext = tc.podContext.DeepCopy()
			require.NoError(t, ApplyDrain(pod, workloadv1alpha1.Role{}, msWithAnnotation("60s")))
			require.Len(t, pod.Spec.InitContainers, 1)
			runtime := pod.Spec.InitContainers[0]
			assert.Empty(t, runtime.ImagePullPolicy, "leave image pull policy to Kubernetes defaulting")
			assert.Equal(t, tc.podContext, pod.Spec.SecurityContext)
			assert.Nil(t, pod.Spec.Containers[0].SecurityContext)
			sc := runtime.SecurityContext
			require.NotNil(t, sc)
			assert.Equal(t, tc.wantUID, sc.RunAsUser)
			assert.Equal(t, ptr.To(true), sc.RunAsNonRoot)
			assert.Equal(t, ptr.To(false), sc.AllowPrivilegeEscalation)
			assert.Equal(t, &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, sc.Capabilities)
			assert.Equal(t, tc.wantProfile, sc.SeccompProfile)
		})
	}
}

func TestReuseDrainRuntime(t *testing.T) {
	pod := drainTestPod(true)
	pod.Spec.HostNetwork = true
	pod.Spec.TerminationGracePeriodSeconds = ptr.To[int64](300)
	pod.Spec.InitContainers = []corev1.Container{{
		Name: "runtime", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
		Ports: []corev1.ContainerPort{{ContainerPort: 9100}},
		Args:  []string{"--port", "9100"}, Env: []corev1.EnvVar{{Name: "KV_EVENT_SYNC_MODE", Value: "memory"}},
	}}
	role := workloadv1alpha1.Role{}
	role.EntryTemplate.Metadata = &workloadv1alpha1.Metadata{
		Annotations: map[string]string{workloadv1alpha1.DrainKVBufferAnnotationKey: "30s"},
	}
	require.NoError(t, ApplyDrain(pod, role, msWithAnnotation("60s")))
	require.Len(t, pod.Spec.InitContainers, 1)
	runtime := pod.Spec.InitContainers[0]
	assert.Nil(t, runtime.SecurityContext, "do not change a user-supplied Runtime's security context")
	assert.Equal(t, []string{"--port", "9100"}, runtime.Args)
	assert.Contains(t, runtime.Env, corev1.EnvVar{Name: "KV_EVENT_SYNC_MODE", Value: "memory"})
	assert.Contains(t, runtime.Env, corev1.EnvVar{Name: "DRAIN_BUDGET_SECONDS", Value: "60"})
	assert.Contains(t, runtime.Env, corev1.EnvVar{Name: "DRAIN_BUFFER_SECONDS", Value: "30"})
	assert.Equal(t, 9100, pod.Spec.Containers[0].Lifecycle.PreStop.HTTPGet.Port.IntValue())
}

func TestDrainLeavesPodUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(*corev1.Pod)
		conflict string
	}{
		{"no port", func(p *corev1.Pod) { p.Spec.Containers[0].Ports = nil }, ""},
		{"no grace", func(p *corev1.Pod) { p.Spec.TerminationGracePeriodSeconds = ptr.To[int64](1) }, "budget"},
		{"port conflict", func(p *corev1.Pod) { p.Spec.Containers[0].Ports[0].ContainerPort = 8900 }, "8900"},
		{"regular runtime", func(p *corev1.Pod) {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "runtime"})
		}, "initContainers"},
		{"init conflict", func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "runtime"}}
		}, "native sidecar"},
		{"existing hook", func(p *corev1.Pod) {
			p.Spec.Containers[0].Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"custom"}}}}
		}, "preStop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := drainTestPod(true)
			tc.setup(pod)
			before := pod.DeepCopy()
			require.NoError(t, ApplyDrain(pod, workloadv1alpha1.Role{}, msWithAnnotation("0s")))
			assert.Equal(t, before, pod)
			err := ApplyDrain(pod, workloadv1alpha1.Role{}, msWithAnnotation("300s"))
			if tc.conflict != "" {
				assert.ErrorContains(t, err, tc.conflict)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, before, pod)
		})
	}
}
