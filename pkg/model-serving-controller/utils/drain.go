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
	"fmt"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

const (
	// DrainMinTimeout is the minimal accepted drain-timeout annotation value.
	DrainMinTimeout = 60 * time.Second
	// DrainMaxKVBuffer is the hard upper bound of the KV buffer.
	DrainMaxKVBuffer = 30 * time.Second
	drainPort        = 8900
)

// DrainConfig is the parsed drain-timeout annotation of a ModelServing.
type DrainConfig struct {
	Enabled        bool
	TimeoutSeconds int
	Invalid        bool
	Reason         string
}

// ParseDrainConfig parses the drain-timeout annotation. Missing or "0" keeps
// the drain disabled; invalid or too-small values are reported as Invalid.
func ParseDrainConfig(ms *workloadv1alpha1.ModelServing) DrainConfig {
	raw, ok := ms.Annotations[workloadv1alpha1.DrainTimeoutAnnotationKey]
	if !ok {
		return DrainConfig{}
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return DrainConfig{Invalid: true, Reason: fmt.Sprintf("invalid %s value %q: %v", workloadv1alpha1.DrainTimeoutAnnotationKey, raw, err)}
	}
	if d <= 0 {
		return DrainConfig{}
	}
	if d < DrainMinTimeout {
		return DrainConfig{Invalid: true, Reason: fmt.Sprintf("%s value %q is below the minimal %s", workloadv1alpha1.DrainTimeoutAnnotationKey, raw, DrainMinTimeout)}
	}
	return DrainConfig{Enabled: true, TimeoutSeconds: int(d.Seconds())}
}

// ParseRoleBuffer parses the optional drain-kv-buffer annotation of a role
// template, clamped to DrainMaxKVBuffer.
func ParseRoleBuffer(role workloadv1alpha1.Role) int {
	if role.EntryTemplate.Metadata == nil {
		return 0
	}
	raw, ok := role.EntryTemplate.Metadata.Annotations[workloadv1alpha1.DrainKVBufferAnnotationKey]
	if !ok {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0
	}
	if d > DrainMaxKVBuffer {
		d = DrainMaxKVBuffer
	}
	return int(d.Seconds())
}

// Prefer the container declaring "metrics" over the first TCP port.
func drainTarget(containers []corev1.Container) (*corev1.Container, int32) {
	var target *corev1.Container
	var port int32
	for i := range containers {
		for _, p := range containers[i].Ports {
			if p.ContainerPort <= 0 || (p.Protocol != "" && p.Protocol != corev1.ProtocolTCP) {
				continue
			}
			if p.Name == "metrics" {
				return &containers[i], p.ContainerPort
			}
			if target == nil {
				target, port = &containers[i], p.ContainerPort
			}
		}
	}
	return target, port
}

func drainSecurityContext(pod *corev1.PodSecurityContext) *corev1.SecurityContext {
	sc := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		RunAsNonRoot:             ptr.To(true),
	}
	// The Runtime image defaults to root. Inherit a non-root Pod UID and any
	// restricted Pod seccomp profile instead of overriding them.
	if pod == nil || ptr.Deref(pod.RunAsUser, 0) == 0 {
		sc.RunAsUser = ptr.To[int64](65532)
	}
	if pod == nil || pod.SeccompProfile == nil || pod.SeccompProfile.Type == corev1.SeccompProfileTypeUnconfined {
		sc.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	}
	return sc
}

func drainResourceQuantity(env, defaultValue string) (resource.Quantity, error) {
	value := os.Getenv(env)
	if value == "" {
		value = defaultValue
	}
	q, err := resource.ParseQuantity(value)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("invalid %s %q: %w", env, value, err)
	}
	if q.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("%s must be positive, got %q", env, value)
	}
	return q, nil
}

func drainRuntime(spec *corev1.PodSpec, metricsPort int32) (*corev1.Container, error) {
	for _, c := range spec.Containers {
		if c.Name == "runtime" {
			return nil, fmt.Errorf("move runtime to initContainers with restartPolicy Always before enabling drain")
		}
	}
	for i := range spec.InitContainers {
		c := &spec.InitContainers[i]
		if c.Name != "runtime" {
			continue
		}
		if ptr.Deref(c.RestartPolicy, "") != corev1.ContainerRestartPolicyAlways || len(c.Ports) != 1 ||
			(c.Ports[0].Protocol != "" && c.Ports[0].Protocol != corev1.ProtocolTCP) {
			return nil, fmt.Errorf("runtime must be a native sidecar with one declared TCP port")
		}
		return c, nil
	}
	if spec.HostNetwork {
		return nil, fmt.Errorf("hostNetwork pods require an explicit native runtime with a node-unique port")
	}
	for _, containers := range [][]corev1.Container{spec.Containers, spec.InitContainers} {
		for _, c := range containers {
			for _, p := range c.Ports {
				if p.ContainerPort == drainPort {
					return nil, fmt.Errorf("drain port %d already declared by %s; configure a native runtime on another port", drainPort, c.Name)
				}
			}
		}
	}
	cpu, err := drainResourceQuantity("KTHENA_DRAIN_RUNTIME_CPU", "100m")
	if err != nil {
		return nil, err
	}
	memory, err := drainResourceQuantity("KTHENA_DRAIN_RUNTIME_MEMORY", "128Mi")
	if err != nil {
		return nil, err
	}
	// Matching requests and limits preserve Guaranteed QoS for the engine Pod.
	resources := corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: memory}
	image := os.Getenv("KTHENA_RUNTIME_IMAGE")
	if image == "" {
		image = "ghcr.io/volcano-sh/runtime:latest"
	}
	spec.InitContainers = append(spec.InitContainers, corev1.Container{
		Name:            "runtime",
		Image:           image,
		Resources:       corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()},
		SecurityContext: drainSecurityContext(spec.SecurityContext),
		RestartPolicy:   ptr.To(corev1.ContainerRestartPolicyAlways),
		Ports:           []corev1.ContainerPort{{ContainerPort: drainPort}},
		Env: []corev1.EnvVar{{
			Name: "POD_IP",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"},
			},
		}},
		Args: []string{
			"--drain-only", "--host", "$(POD_IP)", "--port", strconv.Itoa(drainPort),
			"--engine-base-url", fmt.Sprintf("http://localhost:%d", metricsPort),
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(drainPort)}},
			PeriodSeconds: 2, FailureThreshold: 30,
		},
	})
	return &spec.InitContainers[len(spec.InitContainers)-1], nil
}

// ApplyDrain installs an engine HTTP hook and configures its native Runtime.
// A conflict leaves the Pod unchanged so the caller can report it without blocking creation.
func ApplyDrain(pod *corev1.Pod, role workloadv1alpha1.Role, ms *workloadv1alpha1.ModelServing) error {
	cfg := ParseDrainConfig(ms)
	if !cfg.Enabled {
		return nil
	}
	engine, port := drainTarget(pod.Spec.Containers)
	if engine == nil {
		return nil
	}
	if engine.Lifecycle != nil && engine.Lifecycle.PreStop != nil {
		return fmt.Errorf("container %s already has a preStop hook", engine.Name)
	}
	grace := ptr.Deref(pod.Spec.TerminationGracePeriodSeconds, int64(30))
	budget := min(int64(cfg.TimeoutSeconds), grace*7/10)
	if budget <= 0 {
		return fmt.Errorf("terminationGracePeriodSeconds %d leaves no drain budget", grace)
	}
	runtime, err := drainRuntime(&pod.Spec, port)
	if err != nil {
		return err
	}
	addEnvVars(runtime,
		corev1.EnvVar{Name: "DRAIN_BUDGET_SECONDS", Value: strconv.FormatInt(budget, 10)},
		corev1.EnvVar{Name: "DRAIN_BUFFER_SECONDS", Value: strconv.Itoa(ParseRoleBuffer(role))},
	)
	if engine.Lifecycle == nil {
		engine.Lifecycle = &corev1.Lifecycle{}
	}
	engine.Lifecycle.PreStop = &corev1.LifecycleHandler{
		HTTPGet: &corev1.HTTPGetAction{Path: "/drain", Port: intstr.FromInt32(runtime.Ports[0].ContainerPort)},
	}
	return nil
}
