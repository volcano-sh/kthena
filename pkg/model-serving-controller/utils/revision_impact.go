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
	"encoding/json"

	appsv1 "k8s.io/api/apps/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
)

// ScaleChange describes desired replica changes, which are not stored in
// workload revisions. ScaleUnchanged requires persisted evidence that the
// desired ModelServing and all Role replica counts stayed unchanged across
// the update. Matching live Pod counts cannot prove this. Use ScaleUnknown
// when that history is unavailable.
type ScaleChange int

const (
	ScaleUnknown ScaleChange = iota
	ScaleUnchanged
	ScaleChanged
)

// ImpactKind describes the combined change across all live workload revisions.
type ImpactKind int

const (
	ImpactUnknown ImpactKind = iota
	ImpactNone
	ImpactScaleOnly
	ImpactRole
	ImpactServingGroup
)

// RevisionImpact identifies the smallest scope justified by revision data.
// Role is populated only for ImpactRole. Rollout policy may widen this scope.
type RevisionImpact struct {
	Kind ImpactKind
	Role string
}

// ClassifyRevisionImpact compares every live revision with the target. Callers
// supply revisions belonging to the same ModelServing, including a nil entry
// for any missing reference. Unknown impact requires ServingGroup fallback.
func ClassifyRevisionImpact(live []*appsv1.ControllerRevision, target *appsv1.ControllerRevision, scale ScaleChange) RevisionImpact {
	desired := impactPatch(target)
	if desired == nil || len(live) == 0 {
		return RevisionImpact{Kind: ImpactUnknown}
	}

	roles := make(map[string]modelServingRevisionRole, len(desired.Spec.Template.Roles))
	for i := range desired.Spec.Template.Roles {
		role := &desired.Spec.Template.Roles[i]
		roles[role.Name] = projectRevisionRole(desired, *role).Role
	}

	impact := RevisionImpact{Kind: ImpactNone}
	for _, revision := range live {
		source := impactPatch(revision)
		if source == nil {
			return RevisionImpact{Kind: ImpactUnknown}
		}
		impact = mergeRevisionImpact(impact, source, desired, roles)
	}

	// Scale history matters only when deciding whether an isolated change
	// is safe. Missing history alone must not trigger a rollout.
	switch {
	case impact.Kind == ImpactNone && scale == ScaleChanged:
		return RevisionImpact{Kind: ImpactScaleOnly}
	case impact.Kind == ImpactRole && scale != ScaleUnchanged:
		return RevisionImpact{Kind: ImpactServingGroup}
	default:
		return impact
	}
}

// Only changes confined to the same Role in every source can stay local.
func mergeRevisionImpact(impact RevisionImpact, source, desired *modelServingRevisionPatch, roles map[string]modelServingRevisionRole) RevisionImpact {
	// Plugin lifecycle hooks can run even when no Pod uses the plugin.
	// Adaptive rollout therefore requires identical canonical declarations.
	if impact.Kind == ImpactServingGroup ||
		!apiequality.Semantic.DeepEqual(source.Spec.Plugins, desired.Spec.Plugins) ||
		source.Spec.SchedulerName != desired.Spec.SchedulerName ||
		len(source.Spec.Template.Roles) != len(roles) {
		return RevisionImpact{Kind: ImpactServingGroup}
	}
	for i := range source.Spec.Template.Roles {
		old := &source.Spec.Template.Roles[i]
		next, ok := roles[old.Name]
		if !ok {
			return RevisionImpact{Kind: ImpactServingGroup}
		}
		previous := projectRevisionRole(source, *old)
		if apiequality.Semantic.DeepEqual(previous.Role, next) {
			continue
		}
		if impact.Kind == ImpactRole && impact.Role != old.Name {
			return RevisionImpact{Kind: ImpactServingGroup}
		}
		impact = RevisionImpact{Kind: ImpactRole, Role: old.Name}
	}
	return impact
}

func impactPatch(revision *appsv1.ControllerRevision) *modelServingRevisionPatch {
	if revision == nil || revision.Annotations[ControllerRevisionDataVersionAnnotation] != ControllerRevisionDataVersionV1 {
		return nil
	}
	patch, err := decodeRevisionPatch(revision.Data.Raw)
	if err != nil || patch.Spec.SchedulerName == "" || patch.Spec.Plugins == nil || !hasWorkerCounts(revision.Data.Raw) {
		return nil
	}
	for i := range patch.Spec.Template.Roles {
		role := &patch.Spec.Template.Roles[i]
		if role.Name == "" || len(role.EntryTemplate.Spec.Containers) == 0 || role.WorkerReplicas < 0 ||
			(role.WorkerReplicas > 0 && (role.WorkerTemplate == nil || len(role.WorkerTemplate.Spec.Containers) == 0)) {
			return nil
		}
	}
	return patch
}

// The shared decoder maps both absent and null workerReplicas to zero.
// Only the adaptive classifier needs to distinguish these from explicit zero.
func hasWorkerCounts(data []byte) bool {
	var fields struct {
		Spec struct {
			Template struct {
				Roles []struct {
					WorkerReplicas *int32
				}
			}
		}
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return false
	}
	for _, role := range fields.Spec.Template.Roles {
		if role.WorkerReplicas == nil {
			return false
		}
	}
	return true
}
