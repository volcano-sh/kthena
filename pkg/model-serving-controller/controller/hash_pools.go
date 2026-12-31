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

// groupPool populates r.pool with ServingGroup-level desired replicas, target/stable revisions,
// partition, and resolved maxSurge/maxUnavailable rollout budgets.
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
	p.unavailable = min(p.unavailable, p.n)
	p.rollErr = r.validation.RollBudgetErr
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
				p.distinct = true
				p.partition, _, err = r.getPartition(modelServingPartition(r.ms), p.n)
				p.partition = min(p.partition, p.n)
				return err
			}
		}
	}
	return err
}

// rolePool constructs the per-Role hashPool for role under revision rev, resolving Role-level
// target/stable revisions, partition, maxSurge, maxUnavailable, and rollout budget errors.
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
		p.distinct = true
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
	p.unavailable = min(u, p.n)
	p.rollErr = r.validation.RoleRollErrs[role.Name]
	return p, nil
}

// evaluateReplica projects readiness, completeness, deletion cost, fault status (including post-restart
// recoveryPolicy fallback for incomplete copies not created in this term), and lifecycle state for replica x.
func (r *hashRound) evaluateReplica(g *hashGroup, x *hashReplica) error {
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
	_, x.fault = r.state.losses[x.id]
	hasExiting := false
	for rank, pod := range x.ranks {
		if rank > int(role.WorkerReplicas) {
			return fmt.Errorf("rank outside applied layout on %s", pod.Name)
		}
		if pod.DeletionTimestamp != nil || r.state.sealed[pod.UID] != "" {
			x.complete = false
			hasExiting = true
		}
		if inplace.InProgress(pod) && !g.updating {
			x.updating = true
		}
		x.reserved = x.reserved || r.reserved(pod)
		if r.failed(pod) {
			x.fault = true
		}
		if !utils.IsPodRunningAndReady(pod) || x.reserved || x.fault {
			x.ready = false
		}
		x.cost += r.getPodDeletionCost(pod)
	}
	if x.complete {
		delete(r.state.creating, x.id)
	}
	// After a restart or leader change, an incomplete copy that was not created
	// in this term has unknown prior state and falls back to recoveryPolicy once
	// desired quotas and planned operations are applied. Setting x.fault lets
	// evaluateGroup promote to g.fault only when !g.ready under ServingGroupRecreate.
	if len(x.ranks) < 1+int(role.WorkerReplicas) && !r.state.creating[x.id] && !x.updating && !g.updating && !recoveryDisabled(r.ms) {
		switch r.ms.Spec.RecoveryPolicy {
		case api.RoleRecreate, api.ServingGroupRecreate:
			// The copy is recreated as a whole once its exiting member is
			// gone. A rank created meanwhile would only be torn down again.
			if hasExiting {
				x.awaitingExit = true
			} else {
				x.fault = true
			}
		}
	}
	_, x.unschedulable = unschedulableSince(x.pods)
	r.projectUnit(roleScope(g.id, x.id), "role", &x.hashUnit, unitSignals{
		changing: x.updating, lost: x.fault, incomplete: !x.complete, down: !x.ready, ready: x.ready,
	})
	x.complete = x.complete && !x.updating && !x.leaving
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
		// A single update can put a Role to sleep and change its
		// template. Its last old members are a child scale-down, not
		// evidence that the entire serving group must be replaced.
		if x.leaving || slices.ContainsFunc(r.ms.Spec.Template.Roles, func(role api.Role) bool {
			return role.Name == x.role && roleReplicas(role) == 0
		}) {
			continue
		}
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
	if g.updating {
		r.freezePatchLayout(g)
	}
	for _, x := range g.instances {
		if err := r.evaluateReplica(g, x); err != nil {
			return err
		}
		g.cost += x.cost
		g.reserved = g.reserved || x.reserved
		if x.state == unitMarked || x.leaving {
			g.protected = true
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
	g.ready = len(g.pods) > 0 && !g.updating
	g.complete = g.ready
	for _, p := range g.pools {
		g.ready = g.ready && p.ready >= p.n
		g.complete = g.complete && len(p.units) == p.n && p.active == p.n
	}
	for _, x := range g.instances {
		g.complete = g.complete && x.complete
	}
	_, g.unschedulable = unschedulableSince(g.pods)
	for _, loss := range r.state.losses {
		if loss.gid == g.id && !g.ready {
			g.fault = true
			break
		}
	}
	for _, x := range g.instances {
		g.fault = g.fault || x.fault && !g.ready
	}
	r.projectUnit(groupScope(g.id), "group", &g.hashUnit, unitSignals{changing: g.updating, lost: g.fault,
		incomplete: !g.complete && !g.ready, down: !g.ready, ready: g.ready})
	g.complete = g.complete && !g.leaving && !g.updating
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
	if err := r.checkReverseClosureInHPrime(g); err != nil {
		return err
	}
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
		// As for Index, progress is the share of all desired replicas that
		// are Ready at the version this direction adds. Coordinated Roles
		// share one partition proportion, so they reach their quotas together.
		started := p.counts[dest]
		state := coordinatedRoleState{roleName: name, hashDirection: true, netGrowth: len(p.units) < p.n, userPartition: p.n - p.quota(dest), totalToUpdate: p.quota(dest),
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
	for _, name := range slices.Sorted(maps.Keys(policy.roles)) {
		limits := policy.roles[name]
		p := g.pools[name]
		rev := p.target
		if direction == hashStable {
			rev = p.stable
		}
		if p.counts[direction] == 0 && p.quota(direction) > 0 && g.dependencies.root(name) {
			ready, err := r.pathReady(g, name, rev, nil)
			if err != nil {
				return err
			}
			limits.allowTargetStart = ready
			if !ready && (policy.blocker == nil || policy.blocker.reason != coordinatedRoleDependencyNotReady) {
				policy.blocker = &coordinatedRoleBlocker{reason: coordinatedRoleDependencyNotReady, message: fmt.Sprintf("Role %s needs Ready dependencies at %s", name, rev)}
			}
		}
		policy.roles[name] = limits
		if direction == hashStable {
			p.reverse = &limits
		} else {
			p.limits = &limits
		}
	}
	// A simulated birth must not report a blocker for a nonexistent group.
	if len(g.instances) > 0 {
		r.roles.addHashDirection(g.name, direction, policy)
	}
	return nil
}
