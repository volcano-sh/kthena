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
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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
	unsupported := target.DeepCopy()
	unsupported.Annotations[ControllerRevisionDataVersionAnnotation] = "v2"
	withoutCount := target.DeepCopy()
	withoutCount.Data.Raw = bytes.Replace(target.Data.Raw, []byte(`"workerReplicas":1,`), nil, 1)
	require.True(t, json.Valid(withoutCount.Data.Raw))
	nullCount := target.DeepCopy()
	nullCount.Data.Raw = bytes.Replace(target.Data.Raw, []byte(`"workerReplicas":1`), []byte(`"workerReplicas":null`), 1)
	withoutPlugins := target.DeepCopy()
	withoutPlugins.Data.Raw = bytes.Replace(target.Data.Raw, []byte(`"plugins":[],`), nil, 1)
	reordered := target.DeepCopy()
	patch, err := decodeRevisionPatch(target.Data.Raw)
	require.NoError(t, err)
	slices.Reverse(patch.Spec.Template.Roles)
	reordered.Data.Raw, err = json.Marshal(patch)
	require.NoError(t, err)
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
		{"serving group impact dominates role impact", live(plugins, entry), ScaleUnchanged, group},
		{"role order", live(reordered), ScaleUnchanged, RevisionImpact{Kind: ImpactNone}},
		{"missing worker count", live(withoutCount), ScaleUnchanged, unknown},
		{"null worker count", live(nullCount), ScaleUnchanged, unknown},
		{"missing plugins", live(withoutPlugins), ScaleUnchanged, unknown},
		{"unsupported version", live(unsupported), ScaleUnchanged, unknown},
		{"no sources", nil, ScaleUnchanged, unknown},
		{"missing", live(nil, entry), ScaleUnchanged, unknown},
		{"missing worker", live(missingWorker), ScaleUnchanged, unknown},
		{"legacy", live(legacy), ScaleUnchanged, unknown},
		{"malformed", live(broken), ScaleUnchanged, unknown},
		{"duplicate names", live(duplicate), ScaleUnchanged, unknown},
		{"unknown after group", live(plugins, broken), ScaleUnchanged, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ClassifyRevisionImpact(tc.sources, target, tc.scale))
			if len(tc.sources) > 1 {
				reversed := slices.Clone(tc.sources)
				slices.Reverse(reversed)
				assert.Equal(t, tc.want, ClassifyRevisionImpact(reversed, target, tc.scale))
			}
		})
	}
	require.Equal(t, unknown, ClassifyRevisionImpact(live(entry), nil, ScaleUnchanged))
	require.Equal(t, group, ClassifyRevisionImpact(live(target), fewer, ScaleUnchanged))
	assert.Equal(t, unknown, ClassifyRevisionImpact(live(target), broken, ScaleUnchanged))
	assert.Equal(t, unknown, ClassifyRevisionImpact(live(target), withoutCount, ScaleUnchanged))

	t.Run("equivalent CPU quantities", func(t *testing.T) {
		one := change(func(ms *workloadv1alpha1.ModelServing) {
			ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"),
			}
		})
		milli := one.DeepCopy()
		milli.Data.Raw = bytes.Replace(one.Data.Raw, []byte(`"cpu":"1"`), []byte(`"cpu":"1000m"`), 1)
		require.NotEqual(t, one.Data.Raw, milli.Data.Raw)
		assert.Equal(t, RevisionImpact{Kind: ImpactNone}, ClassifyRevisionImpact(live(one), milli, ScaleUnchanged))
	})

	t.Run("effective rollout inputs", func(t *testing.T) {
		ms := base.DeepCopy()
		ms.Spec.Template.Roles[0].WorkerReplicas = 0
		ms.Spec.Template.Roles[1].WorkerReplicas = 0
		ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{{
			Name: "demo", Scope: &workloadv1alpha1.PluginScope{Target: workloadv1alpha1.PluginTargetWorker},
		}}
		before := revision(ms)
		check := func(name string, before, after *appsv1.ControllerRevision, want RevisionImpact) {
			t.Run(name, func(t *testing.T) {
				require.NotEqual(t, before.Data.Raw, after.Data.Raw)
				assert.Equal(t, want, ClassifyRevisionImpact(live(before), after, ScaleUnchanged))
			})
		}
		unused := ms.DeepCopy()
		unused.Spec.Template.Roles[1].WorkerTemplate.Spec.Containers[0].Image = "unused"
		check("inactive worker", before, revision(unused), RevisionImpact{Kind: ImpactNone})
		unused.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "p:v2"
		check("inactive worker and active entry", before, revision(unused), prefill)

		noPlugin := ms.DeepCopy()
		noPlugin.Spec.Plugins = nil
		check("inactive plugin", before, revision(noPlugin), group)
		noPlugin.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "p:v2"
		check("inactive plugin and active entry", before, revision(noPlugin), group)

		activated := ms.DeepCopy()
		activated.Spec.Template.Roles[0].WorkerReplicas = 1
		check("worker activates existing plugin", before, revision(activated), prefill)
		withWorkers := revision(activated)
		activated.Spec.Plugins = nil
		check("active worker plugin", withWorkers, revision(activated), group)

		ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{{Name: "headless-service", Type: workloadv1alpha1.PluginTypeBuiltIn}}
		headless := revision(ms)
		ms.Spec.Template.Roles[0].WorkerTemplate.Spec.Containers[0].Image = "unused"
		check("headless ignores inactive image", headless, revision(ms), RevisionImpact{Kind: ImpactNone})
		ms.Spec.Template.Roles[0].WorkerTemplate = nil
		check("headless uses template presence", headless, revision(ms), prefill)
	})
}

func TestProjectRevisionRolePreservesSnapshot(t *testing.T) {
	ms := revisionTestModelServing(revisionTestRole("prefill", "p:v1"))
	ms.Spec.Template.Roles[0].WorkerReplicas = 0
	ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{{
		Name: "demo", Scope: &workloadv1alpha1.PluginScope{Roles: []string{"prefill"}},
	}}
	patch, err := buildRevisionPatch(ms)
	require.NoError(t, err)
	before, err := json.Marshal(patch)
	require.NoError(t, err)
	projectRevisionRole(patch, patch.Spec.Template.Roles[0])
	after, err := json.Marshal(patch)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
