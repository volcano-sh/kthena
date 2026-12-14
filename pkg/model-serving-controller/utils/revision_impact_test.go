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

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func TestClassifyRevisionImpact(t *testing.T) {
	base := revisionTestModelServing(revisionTestRole("prefill", "p:v1"), revisionTestRole("decode", "d:v1"))
	revision := func(ms *workloadv1alpha1.ModelServing) *appsv1.ControllerRevision {
		t.Helper()
		cr := &appsv1.ControllerRevision{}
		cr.Annotations = map[string]string{ControllerRevisionDataVersionAnnotation: ControllerRevisionDataVersionV1}
		var err error
		cr.Data.Raw, err = BuildRevisionData(ms)
		require.NoError(t, err)
		return cr
	}
	target := revision(base)
	change := func(edit func(*workloadv1alpha1.ModelServing)) *appsv1.ControllerRevision {
		ms := base.DeepCopy()
		edit(ms)
		return revision(ms)
	}
	entry := change(func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "p:v2"
	})
	worker := change(func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "p:v2"
	})
	workers := change(func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.Template.Roles[0].WorkerReplicas++
	})
	scaled := change(func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.Template.Roles[0].Replicas = ptr.To(int32(3))
	})
	require.Equal(t, target.Data.Raw, scaled.Data.Raw)
	decode := revision(revisionTestModelServing(base.Spec.Template.Roles[0], revisionTestRole("decode", "d:v2")))
	both := revision(revisionTestModelServing(revisionTestRole("prefill", "p:v2"), revisionTestRole("decode", "d:v2")))
	renamed := revision(revisionTestModelServing(base.Spec.Template.Roles[0], revisionTestRole("other", "d:v1")))
	fewer := revision(revisionTestModelServing(base.Spec.Template.Roles[0]))
	scheduler := change(func(ms *workloadv1alpha1.ModelServing) { ms.Spec.SchedulerName = "volcano" })
	plugins := change(func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{{Name: "injector"}}
	})
	missingWorker := change(func(ms *workloadv1alpha1.ModelServing) {
		ms.Spec.Template.Roles[0].WorkerTemplate = nil
	})
	legacy := target.DeepCopy()
	legacy.Annotations = nil
	broken := target.DeepCopy()
	broken.Data.Raw = []byte("{")
	duplicate := revision(revisionTestModelServing(base.Spec.Template.Roles[0], base.Spec.Template.Roles[0]))

	live := func(revs ...*appsv1.ControllerRevision) []*appsv1.ControllerRevision { return revs }
	group := RevisionImpact{Kind: ImpactServingGroup}
	prefill := RevisionImpact{Kind: ImpactRole, Role: "prefill"}
	unknown := RevisionImpact{Kind: ImpactUnknown}
	for _, tc := range []struct {
		name    string
		sources []*appsv1.ControllerRevision
		scale   ScaleChange
		want    RevisionImpact
	}{
		{"unchanged", live(target), ScaleUnchanged, RevisionImpact{Kind: ImpactNone}},
		{"unknown scale alone", live(target), ScaleUnknown, RevisionImpact{Kind: ImpactNone}},
		{"scale alone", live(scaled), ScaleChanged, RevisionImpact{Kind: ImpactScaleOnly}},
		{"entry", live(entry), ScaleUnchanged, prefill},
		{"worker", live(worker), ScaleUnchanged, prefill},
		{"worker count", live(workers), ScaleUnchanged, prefill},
		{"same role across revisions", live(entry, target, worker), ScaleUnchanged, prefill},
		{"different roles across revisions", live(entry, decode), ScaleUnchanged, group},
		{"both roles", live(both), ScaleUnchanged, group},
		{"mixed scale and template", live(entry), ScaleChanged, group},
		{"no scale history", live(entry), ScaleUnknown, group},
		{"renamed", live(renamed), ScaleUnchanged, group},
		{"added", live(fewer), ScaleUnchanged, group},
		{"scheduler", live(scheduler), ScaleUnchanged, group},
		{"plugin", live(plugins), ScaleUnchanged, group},
		{"no downgrade", live(plugins, entry), ScaleUnchanged, group},
		{"no sources", nil, ScaleUnchanged, unknown},
		{"missing", live(nil, entry), ScaleUnchanged, unknown},
		{"missing worker", live(missingWorker), ScaleUnchanged, unknown},
		{"legacy", live(legacy), ScaleUnchanged, unknown},
		{"malformed", live(broken), ScaleUnchanged, unknown},
		{"duplicate names", live(duplicate), ScaleUnchanged, unknown},
		{"unknown after group", live(plugins, broken), ScaleUnchanged, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ClassifyRevisionImpact(tc.sources, target, tc.scale))
		})
	}
	require.Equal(t, unknown, ClassifyRevisionImpact(live(entry), nil, ScaleUnchanged))
	require.Equal(t, group, ClassifyRevisionImpact(live(target), fewer, ScaleUnchanged))
	t.Run("effective rollout inputs", func(t *testing.T) {
		ms := base.DeepCopy()
		ms.Spec.Template.Roles[0].WorkerReplicas = 0
		ms.Spec.Template.Roles[1].WorkerReplicas = 0
		ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{{
			Name: "demo", Scope: &workloadv1alpha1.PluginScope{Target: workloadv1alpha1.PluginTargetWorker},
		}}
		before := revision(ms)
		check := func(name string, changed *workloadv1alpha1.ModelServing, want RevisionImpact) {
			t.Run(name, func(t *testing.T) {
				after := revision(changed)
				require.NotEqual(t, before.Data.Raw, after.Data.Raw)
				require.Equal(t, want, ClassifyRevisionImpact(live(before), after, ScaleUnchanged))
			})
		}
		unused := ms.DeepCopy()
		unused.Spec.Template.Roles[1].WorkerTemplate.Spec.Containers[0].Image = "unused"
		check("inactive worker", unused, RevisionImpact{Kind: ImpactNone})
		unused.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "p:v2"
		check("inactive worker and active entry", unused, prefill)

		noPlugin := ms.DeepCopy()
		noPlugin.Spec.Plugins = nil
		check("inactive plugin", noPlugin, RevisionImpact{Kind: ImpactNone})
		noPlugin.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "p:v2"
		check("inactive plugin and active entry", noPlugin, prefill)

		activated := ms.DeepCopy()
		activated.Spec.Template.Roles[0].WorkerReplicas = 1
		check("worker activates existing plugin", activated, prefill)
		before = revision(activated)
		activated.Spec.Plugins = nil
		check("active worker plugin", activated, group)

		ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{{Name: "headless-service", Type: workloadv1alpha1.PluginTypeBuiltIn}}
		before = revision(ms)
		ms.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "unused"
		check("headless ignores inactive image", ms, RevisionImpact{Kind: ImpactNone})
		ms.Spec.Template.Roles[0].WorkerTemplate = nil
		check("headless uses template presence", ms, prefill)
	})
}
