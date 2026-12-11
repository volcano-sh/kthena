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

	corev1 "k8s.io/api/core/v1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func runtimeMS(enabled bool, mode workloadv1alpha1.RuntimeSyncMode) *workloadv1alpha1.ModelServing {
	return &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{
		Runtime: &workloadv1alpha1.RuntimeSpec{Enabled: enabled, SyncMode: mode},
	}}
}

func engineTemplate(image string, args ...string) *corev1.PodSpec {
	return &corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: image, Args: args}}}
}

func argMap(args []string) map[string]string {
	m := map[string]string{}
	for i := 0; i+1 < len(args); i += 2 {
		m[args[i]] = args[i+1]
	}
	return m
}

func TestApplyRuntimeSidecarVLLM(t *testing.T) {
	tmpl := engineTemplate("vllm/vllm-openai:latest", "--port", "8000", "--model", "/models/x", "--served-model-name", "Qwen/Qwen3-0.6B")
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	if len(pod.Spec.Containers) != 2 {
		t.Fatalf("want 2 containers, got %d", len(pod.Spec.Containers))
	}
	rt := pod.Spec.Containers[1]
	if rt.Name != runtimeContainerName {
		t.Fatalf("want container %q, got %q", runtimeContainerName, rt.Name)
	}
	args := argMap(rt.Args)
	if args["--port"] != "9000" || args["--engine"] != "vllm" ||
		args["--engine-base-url"] != "http://localhost:8000" ||
		args["--engine-metrics-path"] != "/metrics" ||
		args["--pod"] != "$(POD_NAME).$(NAMESPACE)" ||
		args["--model"] != "Qwen/Qwen3-0.6B" {
		t.Fatalf("unexpected args: %v", rt.Args)
	}
	if rt.ReadinessProbe == nil || rt.ReadinessProbe.HTTPGet == nil || rt.ReadinessProbe.HTTPGet.Path != "/health" {
		t.Fatalf("missing readiness probe")
	}
	envs := map[string]string{}
	for _, e := range rt.Env {
		envs[e.Name] = e.Value
	}
	if envs["KV_EVENT_SYNC_MODE"] != "memory" || envs["VLLM_USE_V1"] != "1" {
		t.Fatalf("unexpected env: %v", envs)
	}
	if _, ok := envs["REDIS_HOST"]; ok {
		t.Fatalf("memory mode must not set REDIS_HOST")
	}
}

func TestApplyRuntimeSidecarSGLang(t *testing.T) {
	tmpl := engineTemplate("lmsysorg/sglang:latest", "--model-path", "/models/y")
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeRedis))

	args := argMap(pod.Spec.Containers[1].Args)
	if args["--engine"] != "sglang" || args["--engine-base-url"] != "http://localhost:30000" || args["--model"] != "/models/y" {
		t.Fatalf("unexpected args: %v", pod.Spec.Containers[1].Args)
	}
	envs := map[string]corev1.EnvVar{}
	for _, e := range pod.Spec.Containers[1].Env {
		envs[e.Name] = e
	}
	if _, ok := envs["VLLM_USE_V1"]; ok {
		t.Fatalf("sglang must not set VLLM_USE_V1")
	}
	if _, ok := envs["REDIS_HOST"]; !ok {
		t.Fatalf("redis mode must set REDIS_HOST")
	}
}

func TestApplyRuntimeSidecarIdempotent(t *testing.T) {
	tmpl := engineTemplate("vllm/vllm-openai:latest", "--model", "m")
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: runtimeContainerName})

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	if len(pod.Spec.Containers) != 2 {
		t.Fatalf("sidecar must not be duplicated, got %d containers", len(pod.Spec.Containers))
	}
}

func TestApplyRuntimeSidecarDisabled(t *testing.T) {
	for _, ms := range []*workloadv1alpha1.ModelServing{
		{Spec: workloadv1alpha1.ModelServingSpec{}},
		runtimeMS(false, workloadv1alpha1.RuntimeSyncModeMemory),
	} {
		tmpl := engineTemplate("vllm/vllm-openai:latest", "--model", "m")
		pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}
		ApplyRuntimeSidecar(pod, tmpl, ms)
		if len(pod.Spec.Containers) != 1 {
			t.Fatalf("sidecar must not be injected when disabled")
		}
	}
}

func TestApplyRuntimeSidecarNoModel(t *testing.T) {
	tmpl := engineTemplate("custom/engine:latest")
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("sidecar must be skipped without a derivable model")
	}
}

func TestApplyRuntimeSidecarScript(t *testing.T) {
	script := "python3 -m vllm.entrypoints.openai.api_server " +
		"--port \"8000\" --model /models/x --served-model-name Qwen/Qwen3-0.6B"
	tmpl := &corev1.PodSpec{Containers: []corev1.Container{{
		Name:    "server",
		Image:   "vllm/vllm-openai:latest",
		Command: []string{"sh", "-c"},
		Args:    []string{script},
	}}}
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	args := argMap(pod.Spec.Containers[1].Args)
	if args["--model"] != "Qwen/Qwen3-0.6B" || args["--engine-base-url"] != "http://localhost:8000" {
		t.Fatalf("unexpected args: %v", pod.Spec.Containers[1].Args)
	}
}

func TestApplyRuntimeSidecarModelFromEnv(t *testing.T) {
	tmpl := engineTemplate("vllm/vllm-openai:latest", "--served-model-name", "$(MODEL_NAME)")
	tmpl.Containers[0].Env = []corev1.EnvVar{{Name: "MODEL_NAME", Value: "Qwen/Qwen3-0.6B"}}
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	args := argMap(pod.Spec.Containers[1].Args)
	if args["--model"] != "Qwen/Qwen3-0.6B" {
		t.Fatalf("want the env value, got %q", args["--model"])
	}
	envs := map[string]corev1.EnvVar{}
	for _, e := range pod.Spec.Containers[1].Env {
		envs[e.Name] = e
	}
	if envs["MODEL_NAME"].Value != "Qwen/Qwen3-0.6B" {
		t.Fatalf("sidecar must carry MODEL_NAME, got %+v", envs["MODEL_NAME"])
	}
}

func TestApplyRuntimeSidecarModelFromValueFrom(t *testing.T) {
	tmpl := engineTemplate("vllm/vllm-openai:latest", "--served-model-name", "${MODEL_NAME}")
	tmpl.Containers[0].Env = []corev1.EnvVar{{
		Name: "MODEL_NAME",
		ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "models"},
			Key:                  "MODEL_NAME",
		}},
	}}
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	args := argMap(pod.Spec.Containers[1].Args)
	// kubelet only expands $(VAR), so ${VAR} is rewritten for the sidecar.
	if args["--model"] != "$(MODEL_NAME)" {
		t.Fatalf("want $(MODEL_NAME), got %q", args["--model"])
	}
	envs := map[string]corev1.EnvVar{}
	for _, e := range pod.Spec.Containers[1].Env {
		envs[e.Name] = e
	}
	if envs["MODEL_NAME"].ValueFrom == nil || envs["MODEL_NAME"].ValueFrom.ConfigMapKeyRef == nil {
		t.Fatalf("sidecar must carry the ValueFrom env, got %+v", envs["MODEL_NAME"])
	}
}

func TestApplyRuntimeSidecarModelFallback(t *testing.T) {
	tmpl := engineTemplate("vllm/vllm-openai:latest", "--model", "$(MODEL_NAME)")
	tmpl.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "models"},
	}}}
	ms := runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory)
	ms.Spec.Runtime.Model = "explicit-model"
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, ms)

	args := argMap(pod.Spec.Containers[1].Args)
	if args["--model"] != "explicit-model" {
		t.Fatalf("want the spec.model fallback, got %q", args["--model"])
	}
}

func TestApplyRuntimeSidecarModelUnresolvedSkipped(t *testing.T) {
	tmpl := engineTemplate("vllm/vllm-openai:latest", "--model", "$(MODEL_NAME)")
	tmpl.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "models"},
	}}}
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("sidecar must be skipped when the model value cannot be resolved")
	}
}

func TestApplyRuntimeSidecarModelFromShellVar(t *testing.T) {
	tmpl := &corev1.PodSpec{Containers: []corev1.Container{{
		Name:    "server",
		Image:   "vllm/vllm-openai:latest",
		Command: []string{"sh", "-c"},
		Args:    []string{`vllm --served-model-name "$MODEL_NAME" --port 8000`},
		Env:     []corev1.EnvVar{{Name: "MODEL_NAME", Value: "Qwen/Qwen3-0.6B"}},
	}}}
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	args := argMap(pod.Spec.Containers[1].Args)
	if args["--model"] != "Qwen/Qwen3-0.6B" {
		t.Fatalf("want the shell variable value, got %q", args["--model"])
	}
}

func TestApplyRuntimeSidecarModelLiteralDollarArg(t *testing.T) {
	tmpl := engineTemplate("vllm/vllm-openai:latest", "--model", "$MODEL_NAME")
	tmpl.Containers[0].Env = []corev1.EnvVar{{Name: "MODEL_NAME", Value: "Qwen/Qwen3-0.6B"}}
	pod := &corev1.Pod{Spec: *tmpl.DeepCopy()}

	ApplyRuntimeSidecar(pod, tmpl, runtimeMS(true, workloadv1alpha1.RuntimeSyncModeMemory))

	args := argMap(pod.Spec.Containers[1].Args)
	if args["--model"] != "$MODEL_NAME" {
		t.Fatalf("bare $VAR in direct argv must stay literal, got %q", args["--model"])
	}
}
