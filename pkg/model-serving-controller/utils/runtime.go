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
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

const (
	runtimeContainerName = "runtime"
	defaultRuntimePort   = 9000
	defaultRuntimeImage  = "ghcr.io/volcano-sh/runtime:latest"
	defaultVLLMPort      = 8000
	defaultSGLangPort    = 30000
	defaultMetricsPath   = "/metrics"
	defaultEngine        = "vllm"
)

// ApplyRuntimeSidecar appends the kvcache-aware runtime sidecar when enabled.
func ApplyRuntimeSidecar(pod *corev1.Pod, tmpl *corev1.PodSpec, ms *workloadv1alpha1.ModelServing) {
	if pod == nil || tmpl == nil || ms == nil || ms.Spec.Runtime == nil || !ms.Spec.Runtime.Enabled {
		return
	}
	// Idempotent: skip when the sidecar already exists.
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == runtimeContainerName {
			return
		}
	}

	spec := ms.Spec.Runtime
	engineContainer := findEngineContainer(tmpl)

	model := spec.Model
	if model == "" && engineContainer != nil {
		// Served name wins over --model, which may be a local path.
		for _, flag := range []string{"--served-model-name", "--model", "--model-path"} {
			if model = argValue(engineContainer, flag); model != "" {
				break
			}
		}
	}
	if model == "" {
		klog.Warningf("ModelServing %s/%s: runtime sidecar skipped, cannot derive model name", ms.Namespace, ms.Name)
		return
	}

	engine := strings.ToLower(spec.Engine)
	if engine == "" && engineContainer != nil {
		engine = engineFromImage(engineContainer.Image)
	}
	if engine == "" {
		engine = defaultEngine
	}

	enginePort := defaultEnginePortFor(engine)
	if engineContainer != nil {
		enginePort = enginePortOf(engineContainer, engine)
	}

	port := spec.Port
	if port == 0 {
		port = defaultRuntimePort
	}
	metricsPath := spec.MetricsPath
	if metricsPath == "" {
		metricsPath = defaultMetricsPath
	}
	image := spec.Image
	if image == "" {
		image = defaultRuntimeImage
	}
	resources := corev1.ResourceRequirements{}
	if spec.Resources != nil {
		resources = *spec.Resources.DeepCopy()
	}

	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
		Name:  runtimeContainerName,
		Image: image,
		Ports: []corev1.ContainerPort{{ContainerPort: port}},
		Args: []string{
			"--port", strconv.Itoa(int(port)),
			"--engine", engine,
			"--engine-base-url", "http://localhost:" + strconv.Itoa(enginePort),
			"--engine-metrics-path", metricsPath,
			"--pod", "$(POD_NAME).$(NAMESPACE)",
			"--model", model,
		},
		Env: runtimeEnv(spec.SyncMode, engine),
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(port)},
			},
			InitialDelaySeconds: 5,
			PeriodSeconds:       10,
		},
		Resources: resources,
	})
}

// findEngineContainer returns the container serving the model.
func findEngineContainer(tmpl *corev1.PodSpec) *corev1.Container {
	for i := range tmpl.Containers {
		if argValue(&tmpl.Containers[i], "--served-model-name", "--model", "--model-path") != "" {
			return &tmpl.Containers[i]
		}
	}
	for i := range tmpl.Containers {
		if tmpl.Containers[i].Name == "engine" {
			return &tmpl.Containers[i]
		}
	}
	if len(tmpl.Containers) > 0 {
		return &tmpl.Containers[0]
	}
	return nil
}

// argValue returns the value following any of the given args, in Command or
// Args, including flags embedded in a sh -c script string.
func argValue(c *corev1.Container, names ...string) string {
	for _, seq := range [][]string{c.Command, c.Args} {
		// Separate-element form, e.g. Args: ["--port", "8000"].
		for i, a := range seq {
			for _, n := range names {
				if a == n && i+1 < len(seq) {
					return stripQuotes(seq[i+1])
				}
				if strings.HasPrefix(a, n+"=") {
					return stripQuotes(strings.TrimPrefix(a, n+"="))
				}
			}
		}
		// Embedded form, e.g. a single "python ... --port 8000 ..." string.
		for _, a := range seq {
			toks := strings.Fields(a)
			for i, tok := range toks {
				for _, n := range names {
					if tok == n && i+1 < len(toks) {
						return stripQuotes(toks[i+1])
					}
					if strings.HasPrefix(tok, n+"=") {
						return stripQuotes(strings.TrimPrefix(tok, n+"="))
					}
				}
			}
		}
	}
	return ""
}

func stripQuotes(s string) string { return strings.Trim(s, `"'`) }

// engineFromImage infers the engine type from the image name.
func engineFromImage(image string) string {
	img := strings.ToLower(image)
	switch {
	case strings.Contains(img, "sglang"):
		return "sglang"
	case strings.Contains(img, "vllm"):
		return "vllm"
	default:
		return ""
	}
}

// enginePortOf returns the engine port from args, then container ports.
func enginePortOf(c *corev1.Container, engine string) int {
	if v := argValue(c, "--port"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p <= 65535 {
			return p
		}
	}
	for _, p := range c.Ports {
		if p.ContainerPort > 0 {
			return int(p.ContainerPort)
		}
	}
	return defaultEnginePortFor(engine)
}

func defaultEnginePortFor(engine string) int {
	if engine == "sglang" {
		return defaultSGLangPort
	}
	return defaultVLLMPort
}

// runtimeEnv builds the sidecar environment.
func runtimeEnv(mode workloadv1alpha1.RuntimeSyncMode, engine string) []corev1.EnvVar {
	if mode == "" {
		mode = workloadv1alpha1.RuntimeSyncModeMemory
	}
	envs := []corev1.EnvVar{
		{Name: "POD_NAME", ValueFrom: fieldRef("metadata.name")},
		{Name: "NAMESPACE", ValueFrom: fieldRef("metadata.namespace")},
		{Name: "KV_EVENT_SYNC_MODE", Value: string(mode)},
	}
	if engine == "vllm" {
		envs = append(envs, corev1.EnvVar{Name: "VLLM_USE_V1", Value: "1"})
	}
	if mode == workloadv1alpha1.RuntimeSyncModeRedis {
		envs = append(envs,
			corev1.EnvVar{Name: "REDIS_HOST", ValueFrom: configMapRef("redis-config", "REDIS_HOST")},
			corev1.EnvVar{Name: "REDIS_PORT", ValueFrom: configMapRef("redis-config", "REDIS_PORT")},
			corev1.EnvVar{Name: "REDIS_PASSWORD", ValueFrom: secretRef("redis-secret", "REDIS_PASSWORD")},
		)
	}
	return envs
}

func fieldRef(path string) *corev1.EnvVarSource {
	return &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: path}}
}

func configMapRef(name, key string) *corev1.EnvVarSource {
	return &corev1.EnvVarSource{
		ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
			Key:                  key,
			Optional:             ptr.To(true),
		},
	}
}

func secretRef(name, key string) *corev1.EnvVarSource {
	return &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
			Key:                  key,
			Optional:             ptr.To(true),
		},
	}
}
