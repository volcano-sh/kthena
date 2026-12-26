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
	"maps"
	"slices"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// hashDependencies holds the precomputed roleCoordination dependency DAG for a ModelServing.
type hashDependencies struct {
	// closures maps caller Role name -> sorted slice of all transitive dependency Role names.
	closures map[string][]string
	// called maps dependency Role name -> true if any other Role depends on it (includes internal DAG nodes).
	called map[string]bool
}

// dependenciesOf computes the transitive dependency closures and called set from a RoleCoordination spec.
func dependenciesOf(coord *api.RoleCoordination) hashDependencies {
	d := hashDependencies{closures: map[string][]string{}, called: map[string]bool{}}
	edges := map[string][]string{}
	for _, edge := range coord.Dependencies {
		edges[edge.Role] = edge.DependsOn
		for _, name := range edge.DependsOn {
			d.called[name] = true
		}
	}
	for caller := range edges {
		seen := map[string]bool{}
		var walk func(string)
		walk = func(name string) {
			for _, child := range edges[name] {
				if !seen[child] {
					seen[child] = true
					walk(child)
				}
			}
		}
		walk(caller)
		d.closures[caller] = slices.Sorted(maps.Keys(seen))
	}
	return d
}

func (d hashDependencies) root(name string) bool {
	return len(d.closures[name]) > 0 && !d.called[name]
}

// All the dependencies must match *one* revision. An equivalent intermediate
// template cannot splice the first half of A onto the second half of B.
func (r *hashRound) pathReady(g *hashGroup, caller, rev string, remove *hashReplica) (bool, error) {
	for _, name := range g.dependencies.closures[caller] {
		found := false
		for _, x := range g.instances {
			if x == remove || x.role != name || !x.ready || x.leaving {
				continue
			}
			same, err := r.matches(x.revision, rev, name)
			if err != nil {
				return false, err
			}
			if same {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

// checkReverseClosureInHPrime protects ready dependency Role instances in group g from deletion
// whenever a live, pending, or granted caller Role still relies on them under a shared revision history.
func (r *hashRound) checkReverseClosureInHPrime(g *hashGroup) error {
	g.dependencies = dependenciesOf(roleCoordination(r.ms))
	if len(g.dependencies.closures) == 0 {
		return nil
	}
	histories := map[string]bool{r.ms.Status.CurrentRevision: true, r.target: true, r.ms.Status.UpdateRevision: true}
	for _, rev := range r.ms.Status.RoleCurrentRevisions {
		histories[rev] = true
	}
	type obligation struct{ role, rev string }
	callers := map[obligation]bool{}
	add := func(role, rev string) {
		if rev == "" {
			return
		}
		histories[rev] = true
		if len(g.dependencies.closures[role]) > 0 {
			callers[obligation{role, rev}] = true
		}
	}
	for _, x := range g.instances {
		add(x.role, x.revision)
		for _, pod := range x.pods {
			s := inplace.StateOf(pod)
			if !s.InProgress() || !podFinished(r.ms, s, pod) {
				add(x.role, utils.ObjectRevision(pod))
			}
			if s.InProgress() {
				add(x.role, s.Revision)
			}
		}
	}
	for _, b := range r.state.pending {
		if b.gid == g.id && b.generation == r.ms.Generation {
			add(b.role, b.revision)
		}
	}
	for name := range g.pools {
		if grant, ok := r.state.grants[poolKey(g, name)]; ok && grant.generation == r.ms.Generation {
			add(name, grant.revision)
		}
	}
	delete(histories, "")
	refs := slices.Sorted(maps.Keys(histories))
	for _, victim := range g.instances {
		if !victim.ready || !g.dependencies.called[victim.role] {
			continue
		}
		for caller := range callers {
			if !slices.Contains(g.dependencies.closures[caller.role], victim.role) {
				continue
			}
			// Internal nodes may start before their own target dependencies.
			// An unsatisfied D-B -> E-B edge cannot lock all old E-A
			// replicas when D-B cannot use E-A in any referenced history.
			relevant, covered := false, false
			for _, rev := range refs {
				same, err := r.matches(caller.rev, rev, caller.role)
				if err != nil {
					return err
				}
				if !same {
					continue
				}
				canUse, err := r.matches(victim.revision, rev, victim.role)
				if err != nil {
					return err
				}
				relevant = relevant || canUse
				ok, err := r.pathReady(g, caller.role, rev, victim)
				if err != nil {
					return err
				}
				if ok {
					covered = true
					break
				}
			}
			if relevant && !covered {
				victim.protected = true
				p := g.pools[victim.role]
				if p.counts[victim.version] > p.quota(victim.version) {
					r.roles.addHashDirection(g.name, hashOther, roleRolloutGroupPolicy{inProgress: true, blocker: &coordinatedRoleBlocker{
						reason: coordinatedRoleOldVersionDependencyPresent, message: fmt.Sprintf("Role %s retains capacity for a live caller", victim.role)}})
				}
				break
			}
		}
	}
	return nil
}

// Each component promotes together. Dormant Roles supply no running
// evidence, and are never a prerequisite for promotion of a serving Role.
func (r *hashRound) promoteComponents(s *api.ModelServingStatus) {
	adj := map[string][]string{}
	full, changed := map[string]bool{}, map[string]bool{}
	for _, role := range r.ms.Spec.Template.Roles {
		if roleReplicas(role) == 0 {
			continue
		}
		ok := true
		for _, g := range r.groups {
			p := g.pools[role.Name]
			if g.guard != nil || g.leaving || g.auxMissing || p == nil || !p.exact() || p.ready != p.n || p.counts[hashTarget] != p.n {
				ok = false
				break
			}
			// rolePool has already compared the semantic projections.
			// Do not churn pointers when only another component changed.
			changed[role.Name] = p.stable == "" || p.distinct || s.CurrentRevision == r.target && s.RoleCurrentRevisions[role.Name] != ""
			for _, x := range g.instances {
				if x.role == role.Name && g.serviceMissing[x.id] {
					ok = false
					break
				}
			}
		}
		full[role.Name] = ok
	}
	if coord := roleCoordination(r.ms); coord != nil {
		for _, edge := range coord.Dependencies {
			if _, active := full[edge.Role]; !active {
				continue
			}
			for _, d := range edge.DependsOn {
				if _, active := full[d]; !active {
					continue
				}
				adj[edge.Role] = append(adj[edge.Role], d)
				adj[d] = append(adj[d], edge.Role)
			}
		}
	}
	seen := map[string]bool{}
	for name := range full {
		if seen[name] {
			continue
		}
		seen[name] = true
		component := []string{name}
		ok, promote := true, false
		for i := 0; i < len(component); i++ {
			n := component[i]
			if ready, active := full[n]; active {
				ok = ok && ready
				promote = promote || changed[n]
			}
			for _, child := range adj[n] {
				if !seen[child] {
					seen[child] = true
					component = append(component, child)
				}
			}
		}
		if !ok || !promote {
			continue
		}
		for _, n := range component {
			if !full[n] {
				continue
			}
			if s.CurrentRevision == r.target {
				delete(s.RoleCurrentRevisions, n)
				continue
			}
			if s.RoleCurrentRevisions == nil {
				s.RoleCurrentRevisions = map[string]string{}
			}
			s.RoleCurrentRevisions[n] = r.target
		}
	}
}
