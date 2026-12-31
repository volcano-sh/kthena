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

package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

// maxSkew measures the same progress for both identities: Ready replicas of the
// version a direction adds, divided by all desired replicas. Replicas held
// back by the partition stay in the denominator. Coordinated Roles share one
// partition proportion, so they still reach their quotas together.
func TestHashMaxSkewUsesReplicasAsDenominator(t *testing.T) {
	// mix describes the Ready stable and target copies of one Role.
	type mix struct{ replicas, partition, stable, target int }
	// starts holds the additional starts allowed per Role; -1 means the direction is not coordinated.
	type starts struct{ decode, prefill int }
	for _, tc := range []struct {
		name            string
		decode, prefill mix
		forward         starts
		backward        starts
	}{
		{
			name:    "rolling update follows the slower Role",
			decode:  mix{replicas: 12, partition: 2, stable: 8, target: 4},
			prefill: mix{replicas: 12, partition: 2, stable: 7, target: 5},
			// ceil((4/12 + 10%) * 12) = 6 cumulative target copies.
			forward: starts{decode: 2, prefill: 1},
			// ceil((7/12 + 10%) * 12) = 9 cumulative stable copies; neither Role lacks stable copies.
			backward: starts{decode: 1, prefill: 2},
		},
		{
			name:    "rollback measures Ready stable copies",
			decode:  mix{replicas: 12, partition: 10, stable: 8, target: 4},
			prefill: mix{replicas: 12, partition: 10, stable: 7, target: 5},
			forward: starts{decode: 2, prefill: 1},
			// ceil((7/12 + 10%) * 12) = 9 cumulative stable copies.
			backward: starts{decode: 1, prefill: 2},
		},
		{
			name:    "protected replicas stay in the denominator",
			decode:  mix{replicas: 100, partition: 90, stable: 100},
			prefill: mix{replicas: 100, partition: 90, stable: 100},
			// ceil((0/100 + 10%) * 100) = 10, the whole target quota.
			forward:  starts{decode: 10, prefill: 10},
			backward: starts{decode: 0, prefill: 0},
		},
		{
			name:     "full rollout has no backward direction",
			decode:   mix{replicas: 10, stable: 10},
			prefill:  mix{replicas: 10, stable: 10},
			forward:  starts{decode: 1, prefill: 1},
			backward: starts{decode: -1, prefill: -1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stable := hashTestMS("decode", "prefill")
			stable.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate,
				RoleCoordination: &api.RoleCoordination{MaxSkew: ptr.To(intstr.FromString("10%"))}}
			target := stable.DeepCopy()
			target.Status.CurrentRevision = "A"
			for i := range target.Spec.Template.Roles {
				target.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = "b"
			}
			r := &hashRound{ms: target, ModelServingController: &ModelServingController{}, target: "B", roleMode: true, state: &hashState{},
				roles:     &roleRolloutPolicy{enabled: true},
				workloads: map[string]*api.ModelServing{"A": stable, "B": target}, comparisons: map[[3]string]bool{}}
			g := &hashGroup{hashUnit: hashUnit{id: "g"}, name: "g", pools: map[string]*hashPool{}}
			for name, m := range map[string]mix{"decode": tc.decode, "prefill": tc.prefill} {
				p := &hashPool{n: m.replicas, partition: m.partition, surge: m.replicas, unavailable: m.replicas, stable: "A", target: "B", distinct: true}
				for i := range m.stable {
					p.add(&hashUnit{id: fmt.Sprintf("%s-a%d", name, i), version: hashStable, ready: true})
				}
				for i := range m.target {
					p.add(&hashUnit{id: fmt.Sprintf("%s-b%d", name, i), version: hashTarget, ready: true})
				}
				g.pools[name] = p
			}
			require.NoError(t, r.coordinate(g))
			allowed := func(limits *roleRolloutLimits) int {
				if limits == nil {
					return -1
				}
				return limits.remainingDeletions
			}
			assert.Equal(t, tc.forward, starts{decode: allowed(g.pools["decode"].limits), prefill: allowed(g.pools["prefill"].limits)}, "forward")
			assert.Equal(t, tc.backward, starts{decode: allowed(g.pools["decode"].reverse), prefill: allowed(g.pools["prefill"].reverse)}, "backward")
		})
	}
}
