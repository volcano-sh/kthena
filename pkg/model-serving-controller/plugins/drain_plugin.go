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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const DrainPluginName = "drain"

// drainPlugin injects the drain preStop hook into the Pods of a ModelServing
// that enables it through the drain-timeout annotation.
//
// It is a managed plugin: the controller adds it to the chain from the
// annotation, so it is never listed in spec.plugins. It runs after the
// configured plugins, so a preStop hook they declare is kept.
type drainPlugin struct {
	BasePlugin
}

var (
	_ Plugin              = (*drainPlugin)(nil)
	_ InPlaceUpdatePlugin = (*drainPlugin)(nil)
)

// NewDrainPlugin returns the managed plugin for ms, or nil when ms does not
// enable drain.
func NewDrainPlugin(ms *workloadv1alpha1.ModelServing) Plugin {
	if ms == nil || !utils.ParseDrainConfig(ms).Enabled {
		return nil
	}
	return &drainPlugin{}
}

func (p *drainPlugin) Name() string { return DrainPluginName }

// SupportsInPlaceUpdate is true, because the hook and its env depend only on
// annotations and ports, which an image patch does not change.
func (p *drainPlugin) SupportsInPlaceUpdate() bool { return true }

func (p *drainPlugin) OnPodCreate(_ context.Context, req *HookRequest) error {
	if req == nil || req.Pod == nil || req.ModelServing == nil {
		return nil
	}
	var role workloadv1alpha1.Role
	if req.Role != nil {
		role = *req.Role
	}
	if err := utils.ApplyDrain(req.Pod, role, req.ModelServing); err != nil {
		klog.ErrorS(err, "Skipping drain injection", "pod", klog.KObj(req.Pod))
		if req.Recorder != nil {
			req.Recorder.Eventf(req.ModelServing, corev1.EventTypeWarning, "DrainSkipped", "Pod %s: %v", req.Pod.Name, err)
		}
	}
	return nil
}
