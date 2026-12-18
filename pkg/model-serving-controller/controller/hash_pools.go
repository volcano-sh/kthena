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

func (r *hashRound) groupPool() error {
	p := &r.pool
	p.n, p.target, p.stable = modelServingReplicas(r.ms), r.target, r.ms.Status.CurrentRevision
	if !slices.ContainsFunc(r.ms.Spec.Template.Roles, func(role api.Role) bool { return roleReplicas(role) > 0 }) {
		p.n = 0
	}
	if r.roleMode || p.n == 0 {
		return nil
	}
	var err error
	p.surge, err = utils.GetMaxSurge(r.ms)
	if err != nil {
		return err
	}
	p.unavailable, err = utils.GetMaxUnavailable(r.ms)
	if err != nil {
		return err
	}
	if p.stable != "" && p.stable != p.target {
		for _, role := range r.ms.Spec.Template.Roles {
			if roleReplicas(role) == 0 {
				continue
			}
			same, err := r.matches(p.stable, p.target, role.Name)
			if err != nil {
				return err
			}
			if !same {
				p.partition, _, err = r.getPartition(modelServingPartition(r.ms), p.n)
				p.partition = min(p.partition, p.n)
				return err
			}
		}
	}
	return err
}

func (r *hashRound) rolePool(role api.Role, rev string) (*hashPool, error) {
	p := &hashPool{n: roleReplicas(role), target: rev}
	if !r.roleMode || p.n == 0 {
		return p, nil
	}
	p.target = r.target
	p.stable = r.ms.Status.RoleCurrentRevisions[role.Name]
	if p.stable == "" {
		p.stable = r.pool.stable
	}
	if p.stable != "" {
		base, err := r.workload(p.stable)
		if err != nil {
			return nil, err
		}
		if _, err := historicalRole(base, role.Name, p.stable); err != nil {
			p.stable = ""
		}
	}
	same, err := r.matches(p.stable, p.target, role.Name)
	if err != nil {
		return nil, err
	}
	if p.stable != "" && !same {
		p.partition, _, err = r.getPartition(role.Partition, p.n)
		if err != nil {
			return nil, err
		}
		p.partition = min(p.partition, p.n)
	}
	p.surge, err = utils.GetMaxSurgeForRole(role)
	if err != nil {
		return nil, err
	}
	u, configured, err := utils.GetMaxUnavailableForRole(role)
	if err != nil {
		return nil, err
	}
	if !configured {
		u = 1
	}
	p.unavailable = u
	return p, nil
}

func (r *hashRound) evaluateReplica(x *hashReplica) error {
	applied, err := r.workload(x.revision)
	if err != nil {
		return err
	}
	role, err := historicalRole(applied, x.role, x.revision)
	if err != nil {
		return err
	}
	x.complete = len(x.ranks) == 1+int(role.WorkerReplicas)
	x.ready = x.complete
	x.leaving = len(x.pods) > 0
	for rank, pod := range x.ranks {
		if rank > int(role.WorkerReplicas) {
			return fmt.Errorf("rank outside applied layout on %s", pod.Name)
		}
		if pod.DeletionTimestamp == nil && r.state.sealed[pod.UID] == "" {
			x.leaving = false
		} else {
			x.complete = false
		}
		if inplace.InProgress(pod) {
			x.updating = true
		}
		if r.state.sealed[pod.UID] != "" || pod.DeletionTimestamp != nil || !utils.IsPodRunningAndReady(pod) || r.reserved(pod) {
			x.ready = false
		}
		x.cost += r.getPodDeletionCost(pod)
	}
	x.complete = x.complete && !x.updating && !x.leaving
	x.ready = x.ready && x.complete
	return nil
}

// Match every applied Role projection. Comparing whole revision IDs here
// would restart untouched Roles when a sibling was updated independently.
func (r *hashRound) groupMatches(g *hashGroup, rev string) (bool, error) {
	if rev == "" {
		return false, nil
	}
	w, err := r.workload(rev)
	if err != nil {
		return false, err
	}
	for _, x := range g.instances {
		same, err := r.matches(x.revision, rev, x.role)
		if !same || err != nil {
			return false, err
		}
	}
	// A newly introduced Role must trigger group replacement. Missing
	// instances of the existing layout, by contrast, are a local repair.
	for _, role := range w.Spec.Template.Roles {
		if roleReplicas(role) == 0 {
			continue
		}
		if !slices.ContainsFunc(g.instances, func(x *hashReplica) bool { return x.role == role.Name }) {
			same, err := r.matches(g.revision, rev, role.Name)
			if !same || err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func (r *hashRound) evaluateGroup(g *hashGroup) error {
	layout, err := r.workload(g.revision)
	if err != nil {
		return err
	}
	if r.roleMode {
		layout = r.ms
	}
	for _, role := range layout.Spec.Template.Roles {
		p, err := r.rolePool(role, g.revision)
		if err != nil {
			return err
		}
		g.pools[role.Name] = p
	}
	g.leaving = len(g.pods) > 0
	for _, x := range g.instances {
		if err := r.evaluateReplica(x); err != nil {
			return err
		}
		g.cost += x.cost
		g.updating = g.updating || x.updating
		for _, pod := range x.pods {
			if !isGroupExit(r.ms, pod) {
				g.leaving = false
			}
		}
		p := g.pools[x.role]
		if p == nil {
			p = &hashPool{}
			g.pools[x.role] = p
		}
		if r.roleMode {
			match, err := r.matches(x.revision, p.target, x.role)
			if err != nil {
				return err
			}
			if !match {
				match, err = r.matches(x.revision, p.stable, x.role)
				if err != nil {
					return err
				}
				x.version = hashOther
				if match {
					x.version = hashStable
				}
			}
		}
		p.add(&x.hashUnit)
	}
	g.ready = !g.leaving && len(g.pods) > 0
	g.complete = g.ready
	for _, p := range g.pools {
		g.ready = g.ready && p.ready >= p.n
		g.complete = g.complete && len(p.units) == p.n && p.active == p.n
	}
	for _, x := range g.instances {
		g.complete = g.complete && x.complete
	}
	g.current, err = r.groupMatches(g, r.pool.stable)
	if err != nil {
		return err
	}
	g.updated, err = r.groupMatches(g, r.target)
	if err != nil {
		return err
	}
	if !r.roleMode && !g.updated {
		g.version = hashOther
		if g.current {
			g.version = hashStable
		}
	}
	if r.roleMode && roleCoordination(r.ms) != nil {
		return r.coordinate(g)
	}
	return nil
}

// Project the count pools onto the common dependency/skew calculator. A
// started surge is a real target, and consumes a start allowance only once.
func (r *hashRound) coordinate(g *hashGroup) error {
	if err := r.coordinateDirection(g, hashTarget); err != nil {
		return err
	}
	for _, p := range g.pools {
		if p.partition > 0 {
			return r.coordinateDirection(g, hashStable)
		}
	}
	return nil
}

func (r *hashRound) coordinateDirection(g *hashGroup, direction hashVersion) error {
	var states []coordinatedRoleState
	for _, name := range slices.Sorted(maps.Keys(g.pools)) {
		if !isCoordinatedRole(r.ms, name) {
			continue
		}
		p := g.pools[name]
		equivalent, err := r.matches(p.stable, p.target, name)
		if err != nil {
			return err
		}
		dest := direction
		if equivalent || p.stable == "" {
			dest = hashTarget
		}
		started := p.counts[dest]
		state := coordinatedRoleState{roleName: name, userPartition: p.n - p.quota(dest), totalToUpdate: p.quota(dest),
			startedCount: started, versionStarted: started, versionTotal: p.n, versionChanged: !equivalent && p.stable != "",
			tailReady: direction == hashTarget && p.counts[hashOther] == 0 && p.ready == p.n && len(p.units) == p.n, inProgress: !p.exact() || p.ready < p.n}
		for _, u := range p.units {
			if u.version != dest {
				state.versionOld++
			} else if u.ready && !u.leaving {
				state.versionReady++
			}
		}
		state.hasOldVersion = state.versionOld > 0
		if started > 0 {
			state.targetState = targetStarted
		}
		if state.versionReady > 0 {
			state.targetState = targetReady
		}
		states = append(states, state)
	}
	policy, err := calculateRoleRolloutLimits(states, roleCoordination(r.ms))
	if err != nil {
		return err
	}
	for name, limits := range policy.roles {
		if direction == hashStable {
			g.pools[name].reverse = &limits
		} else {
			g.pools[name].limits = &limits
		}
	}
	r.roles.addGroup(g.name, policy)
	return nil
}
