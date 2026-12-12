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
	"path"
	"regexp"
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
	var modelEnv []corev1.EnvVar
	if model == "" && engineContainer != nil {
		// Served name wins over --model, which may be a local path.
		raw, fromShell := modelArg(engineContainer)
		if raw != "" {
			resolved, envs, ok := resolveModelValue(engineContainer, raw, fromShell)
			if !ok {
				klog.Warningf("ModelServing %s/%s: cannot resolve model value %q from container env variables; set spec.runtime.model or define the variable in the container env", ms.Namespace, ms.Name, raw)
			} else {
				model, modelEnv = resolved, envs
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
		Env: mergeRuntimeEnv(runtimeEnv(spec.SyncMode, engine), modelEnv),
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

// modelArg returns the model flag value and whether it came from a shell script.
func modelArg(c *corev1.Container) (string, bool) {
	names := []string{"--served-model-name", "--model", "--model-path"}
	for _, n := range names {
		for _, seq := range [][]string{c.Command, c.Args} {
			for i, a := range seq {
				if a == n && i+1 < len(seq) {
					return stripQuotes(seq[i+1]), false
				}
				if strings.HasPrefix(a, n+"=") {
					return stripQuotes(strings.TrimPrefix(a, n+"=")), false
				}
			}
		}
		for _, seq := range [][]string{c.Command, c.Args} {
			for _, a := range seq {
				toks := strings.Fields(a)
				for i, tok := range toks {
					if tok == n && i+1 < len(toks) {
						return stripQuotes(toks[i+1]), isShellContainer(c)
					}
					if strings.HasPrefix(tok, n+"=") {
						return stripQuotes(strings.TrimPrefix(tok, n+"=")), isShellContainer(c)
					}
				}
			}
		}
	}
	return "", false
}

func isShellContainer(c *corev1.Container) bool {
	if len(c.Command) < 2 || c.Command[1] != "-c" {
		return false
	}
	switch path.Base(c.Command[0]) {
	case "sh", "bash", "dash", "ash", "zsh":
		return true
	}
	return false
}

// runtimeModelEnvRef matches $(VAR), ${VAR} and bare $VAR references.
var runtimeModelEnvRef = regexp.MustCompile(`\$(?:\(([A-Za-z_][A-Za-z0-9_.-]*)\)|\{([A-Za-z_][A-Za-z0-9_.-]*)\}|([A-Za-z_][A-Za-z0-9_]*))`)

// resolveModelValue expands env references in a model flag value. Bare $VAR is
// only expanded for shell script arguments. It reports ok=false when a
// referenced variable is not declared on the container.
func resolveModelValue(container *corev1.Container, raw string, fromShell bool) (string, []corev1.EnvVar, bool) {
	matches := runtimeModelEnvRef.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return raw, nil, true
	}
	expanded := raw
	envs := make([]corev1.EnvVar, 0, len(matches))
	for _, match := range matches {
		if match[3] != "" && !fromShell {
			// Bare $VAR is literal in direct argv; kubelet does not expand it.
			continue
		}
		name := match[1]
		if name == "" {
			name = match[2]
		}
		if name == "" {
			name = match[3]
		}
		env := containerEnv(container, name)
		if env == nil {
			return "", nil, false
		}
		envs = append(envs, *env.DeepCopy())
		switch {
		case env.Value != "":
			expanded = strings.ReplaceAll(expanded, match[0], env.Value)
		case match[1] == "":
			// kubelet only expands $(VAR); rewrite other forms for the sidecar.
			expanded = strings.ReplaceAll(expanded, match[0], "$("+name+")")
		}
	}
	return expanded, envs, true
}

func containerEnv(container *corev1.Container, name string) *corev1.EnvVar {
	for i := range container.Env {
		if container.Env[i].Name == name {
			return &container.Env[i]
		}
	}
	return nil
}

// mergeRuntimeEnv keeps the sidecar's own env on name collisions.
func mergeRuntimeEnv(base, extra []corev1.EnvVar) []corev1.EnvVar {
	seen := make(map[string]struct{}, len(base))
	out := make([]corev1.EnvVar, 0, len(base)+len(extra))
	for _, env := range base {
		seen[env.Name] = struct{}{}
		out = append(out, env)
	}
	for _, env := range extra {
		if _, ok := seen[env.Name]; ok {
			continue
		}
		seen[env.Name] = struct{}{}
		out = append(out, env)
	}
	return out
}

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
