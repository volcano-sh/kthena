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
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/podgroupmanager"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

type hashRootClass uint8

const (
	rootNone hashRootClass = iota
	rootBind
	rootResume
	rootScale
	rootRepair
	rootRoll
	rootWait
	rootEmpty
	rootSplit
	rootFull
)

type hashOperation uint8

const (
	bindRevision hashOperation = iota
	setRepresentative
	resumeExit
	cleanupTail
	cleanupHistory
	ensurePG
	ensureReplica
	createReplica
	retireUnit
	startImages
	continueImages
	finishImages
)

// hashGrant reserves permission for the next replacement start after a retire-first decision.
// It is revalidated against generation, deficit, and Role dependencies before use.
type hashGrant struct {
	// generation is the ModelServing generation under which the grant was issued.
	generation int64
	// revision is the target ControllerRevision name authorized by this grant.
	revision string
}

// hashCandidate represents one proposed logical action collected in Phase 2 of a hashRound.
// Group-level actions leave parent nil; members of one pool form an ordered, simulated prefix.
type hashCandidate struct {
	// class is the root priority class (rootBind, rootResume, rootScale, rootRepair, rootRoll, etc.).
	class hashRootClass
	// op is the concrete operation to execute (createReplica, retireUnit, ensurePG, startImages, etc.).
	op hashOperation
	// parent is the owning *hashGroup for Role-level actions (nil for group-level actions).
	parent *hashGroup
	// x is the target *hashReplica for replica-scoped operations (ensureReplica, in-place patch).
	x *hashReplica
	// unit is the target *hashUnit for retirement or repair actions.
	unit *hashUnit
	// pod is the specific *corev1.Pod for Pod-level operations (resumeExit, setRepresentative).
	pod *corev1.Pod
	// value carries operation-specific payload (e.g., representative label value or patch details).
	value any
	// birth holds the pre-allocated deterministic identity for createReplica actions.
	birth *hashBirth
	// role is the Role name, rev is the target revision, and grantKey is the pool key for retire-first grants.
	role, rev, grantKey string
	// pool points to the owning *hashPool for budget and quota accounting.
	pool *hashPool
	// urgent prioritizes completing missing deletion marks; fallback marks non-preferred recovery actions.
	urgent, fallback bool
}

func (r *hashRound) block(reason, detail string) {
	if r.blocker == "" {
		r.blocker, r.detail = reason, detail
	}
}

func (r *hashRound) offer(a hashCandidate) {
	if a.op == retireUnit && a.unit != nil && len(a.unit.pods) > 0 && !a.unit.canMark() {
		return // wait for the terminating UID without claiming the root
	}
	r.candidates = append(r.candidates, a)
}

// collectCandidates inspects all observed groups, replicas, and auxiliary tails to populate
// r.candidates with eligible actions for this round without performing any API writes.
func (r *hashRound) collectCandidates() error {
	// Finish all still-missing marks in a cohort before deleting any of it.
	for _, g := range r.groups {
		if g.guard != nil {
			r.block("InvalidHashIdentity", g.guard.Error())
			continue
		}
		unmarked := false
		for _, p := range g.pods {
			if marker := r.state.sealed[p.UID]; marker != "" && p.DeletionTimestamp == nil && p.Annotations[api.HashDeletionAnnotationKey] != marker {
				unmarked = true
				break
			}
		}
		// On a whole group exit, clear callers before their dependencies.
		// A terminating caller with a finalizer is still a live obligation.
		waitForCallers := map[string]bool{}
		if !unmarked && g.leaving && roleCoordination(r.ms) != nil {
			d := dependenciesOf(roleCoordination(r.ms))
			for _, pod := range g.pods {
				// SealGuard never acquires late members. A new caller
				// cannot hold up the old epoch's committed deletions.
				if r.state.sealed[pod.UID] == "" {
					continue
				}
				for _, dependency := range d.closures[utils.GetRoleName(pod)] {
					waitForCallers[dependency] = true
				}
			}
		}
		for _, p := range g.pods {
			if waitForCallers[utils.GetRoleName(p)] {
				continue
			}
			marker := r.state.sealed[p.UID]
			if marker != "" && p.DeletionTimestamp == nil && (!unmarked || p.Annotations[api.HashDeletionAnnotationKey] != marker) {
				r.offer(hashCandidate{class: rootResume, op: resumeExit, parent: g, pod: p, urgent: unmarked})
			}
		}
		if g.leaving || r.pool.n == 0 {
			continue
		}
		if p, value := r.representative(g); p != nil {
			r.offer(hashCandidate{class: rootBind, op: setRepresentative, parent: g, pod: p, value: value})
		}
		if r.fates[g.id] != fateRetained || g.state == unitMarked {
			continue
		}
		if g.auxMissing {
			r.offer(hashCandidate{class: rootRepair, op: ensurePG, parent: g})
		}
		if g.patch != nil {
			if err := r.collectPatch(g, nil); err != nil {
				return err
			}
			continue
		}
		if g.fault && r.ms.Spec.RecoveryPolicy == api.ServingGroupRecreate && !recoveryDisabled(r.ms) {
			if !g.reserved && !g.protected {
				r.offer(hashCandidate{class: rootRepair, op: retireUnit, unit: &g.hashUnit})
			}
			continue
		}
		retiring := map[*hashUnit]bool{}
		if r.roleMode {
			for _, p := range g.pools {
				for _, victim := range p.directVictims() {
					retiring[victim] = true
				}
			}
		}
		for _, x := range g.instances {
			if x.leaving || x.state == unitMarked || x.state == unitGuard || g.pools[x.role].n == 0 {
				continue
			}
			if x.patch != nil {
				if err := r.collectPatch(g, x); err != nil {
					return err
				}
				continue
			}
			if retiring[&x.hashUnit] {
				continue
			}
			if x.fault && !recoveryDisabled(r.ms) {
				if !x.reserved && !x.protected {
					r.offer(hashCandidate{class: rootRepair, op: retireUnit, parent: g, unit: &x.hashUnit, role: x.role})
				}
			} else if x.awaitingExit {
				continue
			} else if len(x.ranks) < r.requiredRanks(x) || g.serviceMissing[x.id] {
				r.offer(hashCandidate{class: rootRepair, op: ensureReplica, parent: g, x: x, unit: &x.hashUnit})
			}
		}
		for _, role := range slices.Sorted(maps.Keys(g.pools)) {
			if err := r.collectPool(g, role, g.pools[role]); err != nil {
				return err
			}
		}
	}
	if r.aux.serviceWork || r.aux.pgWork && !r.aux.serviceTail {
		if r.state.tailRetry.After(r.now) {
			r.wakeAt(r.state.tailRetry)
		} else {
			r.offer(hashCandidate{class: rootResume, op: cleanupTail})
		}
	}
	if err := r.collectPool(nil, "", &r.pool); err != nil {
		return err
	}
	// A stalled rollout may accumulate many superseded targets. Once
	// status reflects the current target, actual references (not readiness)
	// determine retention. Never preempt a rollout or a pending request.
	if len(r.candidates) == 0 && r.aux.historyTail && !r.aux.pending() &&
		r.ms.Status.UpdateRevision == r.target && r.ms.Status.ObservedGeneration == r.ms.Generation &&
		len(r.state.inFlight) == 0 && len(r.state.cleaning) == 0 && !slices.ContainsFunc(r.groups, func(g *hashGroup) bool { return g.guard != nil }) {
		r.offer(hashCandidate{class: rootResume, op: cleanupHistory})
	}
	return nil
}

func (r *hashRound) collectPatch(g *hashGroup, x *hashReplica) error {
	u := &g.hashUnit
	if x != nil {
		u = &x.hashUnit
	}
	p := u.patch
	switch p.rule {
	case patchPending, patchOverdue:
		// An already committed replacement may need its DNS records
		// before it can become Ready. The frozen scope permits only
		// the Service hook here. Missing ranks use patchPatchNext.
		for _, member := range g.instances {
			if (x == nil || x == member) && g.serviceMissing[member.id] && len(member.ranks) == r.requiredRanks(member) {
				r.offer(hashCandidate{class: rootRepair, op: ensureReplica, parent: g, x: member, unit: &member.hashUnit})
			}
		}
	case patchFinish:
		r.offer(hashCandidate{class: rootResume, op: finishImages, parent: g, unit: u})
	case patchFault:
		if r.ms.Spec.RecoveryPolicy == api.ServingGroupRecreate {
			if !g.reserved && !g.protected {
				r.offer(hashCandidate{class: rootRepair, op: retireUnit, unit: &g.hashUnit})
			}
		} else if p.fault != nil && !p.fault.reserved && !p.fault.protected {
			r.offer(hashCandidate{class: rootRepair, op: retireUnit, parent: g, role: p.fault.role, unit: &p.fault.hashUnit})
		}
	case patchPatchNext:
		switch {
		case p.missing != nil:
			r.offer(hashCandidate{class: rootResume, op: ensureReplica, parent: g, x: p.missing, unit: u})
		case p.missingRole != "":
			b, err := r.planBirth(g, p.missingRole, p.revision)
			if err != nil {
				return err
			}
			r.offer(hashCandidate{class: rootResume, op: createReplica, parent: g, birth: b, unit: u})
		default:
			r.offer(hashCandidate{class: rootResume, op: continueImages, parent: g, unit: u})
		}
	}
	return nil
}

func poolKey(g *hashGroup, role string) string {
	if g == nil {
		return "groups"
	}
	return g.id + "/" + role
}

// Simulate in a private pool. Unit objects are never modified in place.
func (p *hashPool) clone() hashPool {
	s := *p
	s.units = slices.Clone(p.units)
	if p.limits != nil {
		v := *p.limits
		s.limits = &v
	}
	if p.reverse != nil {
		v := *p.reverse
		s.reverse = &v
	}
	return s
}

func (p *hashPool) debit(a hashAction) {
	if a.retire != nil {
		for i, u := range p.units {
			if u != a.retire {
				continue
			}
			p.counts[u.version]--
			p.active--
			if u.ready {
				p.ready--
			}
			if a.create == "" {
				p.units[i] = &hashUnit{leaving: true, state: unitDrain}
			} else {
				p.units = slices.Delete(p.units, i, i+1)
			}
			break
		}
	}
	if a.create != "" {
		version, limits := hashTarget, p.limits
		if p.stable != "" && p.stable != p.target && a.create == p.stable {
			version, limits = hashStable, p.reverse
		}
		if limits != nil && limits.remainingDeletions > 0 {
			limits.remainingDeletions--
		}
		p.add(&hashUnit{version: version, state: unitReserve})
	}
}

func (r *hashRound) collectPool(g *hashGroup, role string, p *hashPool) error {
	key := poolKey(g, role)
	s := p.clone()
	if p.rollErr != nil && p.versionWork() {
		r.block("InvalidRolloutStrategy", p.rollErr.Error())
	}
	grant := r.state.grants[key]
	if grant.generation != r.ms.Generation || s.active >= s.n || s.deficit() != grant.revision {
		delete(r.state.grants, key)
		grant = hashGrant{}
	}
	if p.waitingForShrink() {
		r.block("WaitingForReady", p.shrinkDetail(key))
	}
	inPlace := r.updatesInPlace(r.ms)
	var batchClass hashRootClass
	var batchOp hashOperation
	for slot := 0; slot < hashMaxActions; slot++ {
		action := s.next(inPlace)
		fallback := !inPlace || p.unavailable == 0
		if action.create != "" && action.retire != nil {
			patches, err := r.imagePatches(action.retire.pods, action.create, role)
			if err != nil {
				return err
			}
			if len(patches) == 0 {
				action = s.next(false)
				fallback = true
			}
		}
		if action.create == "" && action.retire == nil {
			break
		}
		class := rootRoll
		if len(s.units) < s.n || s.scaleDown() > 0 || s.n == 0 {
			class = rootScale
		}
		if slot == 0 && grant.revision != "" && grant.revision == action.create && action.retire == nil {
			class = rootResume
		}
		if batchClass != rootNone && batchClass != class {
			break
		}
		batchClass = class
		cand := hashCandidate{class: class, parent: g, role: role, rev: action.create, unit: action.retire, pool: p}
		switch {
		case action.retire == nil:
			b, err := r.planBirth(g, role, action.create)
			if err != nil || b == nil {
				return err
			}
			cand.op, cand.birth = createReplica, b
			if class == rootResume {
				cand.grantKey = key
			}
		case action.create != "":
			cand.op = startImages
		default:
			cand.op = retireUnit
			if s.active <= s.n && s.n > 0 {
				cand.grantKey = key
				cand.rev = s.deficit()
			}
		}
		// A synthetic Reserve cannot justify a retirement in this batch.
		// Reobserve a create-first rollout before committing the first mark.
		if slot > 0 && batchOp != cand.op {
			break
		}
		batchOp = cand.op
		cand.fallback = class == rootRoll && fallback && s.deficit() != "" && inplace.UpdateMethodOf(r.ms) == api.InPlaceUpdateMethod
		r.offer(cand)
		s.debit(action)
		// A retire-first action needs a fresh observation before its grant
		// can be fulfilled. One grant per pool is sufficient.
		if cand.grantKey != "" || cand.op == retireUnit && s.active < s.n {
			break
		}
	}
	return nil
}

func (a hashCandidate) groupID() string {
	if a.parent != nil {
		return a.parent.id
	}
	if a.birth != nil {
		return a.birth.gid
	}
	if a.unit != nil {
		return a.unit.id
	}
	return ""
}

// A cold pool can veto every new group. Such a proposal cannot win the
// root and starve the repair of the only possible bootstrap source.
func (r *hashRound) selectBatch() (hashRootClass, []hashCandidate, error) {
	for {
		class := r.chooseRootClass()
		if class >= rootWait {
			return class, nil, nil
		}
		plan, err := r.admitBatch(class)
		if err != nil || len(plan) != 0 {
			return class, plan, err
		}
		r.candidates = slices.DeleteFunc(r.candidates, func(a hashCandidate) bool { return a.class == class })
	}
}

func (r *hashRound) chooseRootClass() hashRootClass {
	class := rootWait
	for _, a := range r.candidates {
		class = min(class, a.class)
	}
	if class == rootResume && r.state.lastClass == rootResume {
		independent := false
		for _, a := range r.candidates {
			if a.class == rootResume && a.urgent {
				return rootResume
			}
			if a.class == rootScale && !slices.ContainsFunc(r.candidates, func(b hashCandidate) bool {
				return b.class == rootResume && b.groupID() == a.groupID()
			}) {
				independent = true
			}
		}
		if independent {
			return rootScale
		}
	}
	if class == rootWait && r.pool.exact() && r.pool.ready == r.pool.n && !r.aux.pending() && r.blocker == "" {
		if r.pool.n == 0 {
			return rootEmpty
		}
		if r.pool.partition > 0 {
			return rootSplit
		}
		for _, g := range r.groups {
			if !g.complete || g.auxMissing || len(g.serviceMissing) > 0 {
				return rootWait
			}
			for _, p := range g.pools {
				if !p.exact() {
					return rootWait
				}
				if p.partition > 0 {
					return rootSplit
				}
			}
		}
		return rootFull
	}
	return class
}

func candidatePriority(a hashCandidate) int {
	switch {
	case a.urgent:
		return 0
	case a.op == createReplica && a.parent != nil:
		return 1
	case a.op == createReplica:
		return 2
	case a.op == cleanupTail || a.op == cleanupHistory:
		return 4
	default:
		return 3
	}
}

// Preserve destructive and per-pool prefixes. For independent materialization
// and continuation work, rotate equal-priority shards so a repeatedly failing
// write cannot permanently starve a later group.
func (r *hashRound) orderCandidates(class hashRootClass) []hashCandidate {
	candidates := slices.DeleteFunc(slices.Clone(r.candidates), func(a hashCandidate) bool { return a.class != class })
	slices.SortStableFunc(candidates, func(a, b hashCandidate) int {
		return cmp.Or(cmp.Compare(candidatePriority(a), candidatePriority(b)), cmp.Compare(a.op, b.op))
	})
	for start := 0; start < len(candidates); {
		first := candidates[start]
		end := start + 1
		for end < len(candidates) && candidates[end].op == first.op && candidatePriority(candidates[end]) == candidatePriority(first) {
			end++
		}
		if end-start > 1 {
			run := candidates[start:end]
			// Rotate whole pool prefixes, never individual grants in a
			// simulated prefix. Non-pool candidates are independent.
			starts := []int{0}
			for i := 1; i < len(run); i++ {
				if run[i].pool == nil || run[i].pool != run[i-1].pool {
					starts = append(starts, i)
				}
			}
			offset := starts[r.state.batchSequence%uint64(len(starts))]
			slices.Reverse(run[:offset])
			slices.Reverse(run[offset:])
			slices.Reverse(run)
		}
		start = end
	}
	return candidates
}

// Per-pool candidates were simulated in dependency order. Preserve every
// prefix and additionally fence group/child conflicts and shared cold pools.
func (r *hashRound) admitBatch(class hashRootClass) ([]hashCandidate, error) {
	var plan []hashCandidate
	seeds, err := r.seedAdmitter()
	if err != nil {
		return nil, err
	}
	parents, children := map[string]bool{}, map[string]bool{}
	locked := map[*hashUnit]bool{}
	blocked := map[*hashPool]bool{}
	coord := map[string]bool{}
	candidates := r.orderCandidates(class)
	for _, a := range candidates {
		if a.pool != nil && blocked[a.pool] {
			continue
		}
		if len(plan) >= hashMaxActions {
			r.truncated = true
			break
		}
		id := a.groupID()
		disruptive := a.op == retireUnit || a.op == startImages
		if id != "" && (parents[id] || a.parent == nil && children[id]) || locked[a.unit] ||
			(disruptive && coord[id]) {
			if a.pool != nil {
				blocked[a.pool] = true
			}
			continue
		}
		if a.birth != nil && !seeds.AdmitPools(a.birth.pools) {
			if a.pool != nil {
				blocked[a.pool] = true
			}
			continue
		}
		if a.op == cleanupTail || a.op == cleanupHistory {
			if len(plan) > 0 {
				continue
			}
			return []hashCandidate{a}, nil
		}
		if a.parent == nil {
			parents[id] = true
		} else {
			children[id] = true
		}
		if a.unit != nil {
			locked[a.unit] = true
		}
		if roleCoordination(r.ms) != nil && (disruptive || a.op == createReplica && isCoordinatedRole(r.ms, a.role)) {
			// Observe newly admitted callers before removing providers
			// whose readiness was used to authorize their first start.
			coord[id] = true
		}
		plan = append(plan, a)
	}
	return plan, nil
}

func (r *hashRound) recheckPlan(plan []hashCandidate) error {
	if len(plan) == 0 {
		return nil
	}
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	if r.state.dirty.Load() != r.observed {
		r.truncated = true
		return errHashWaiting
	}
	if slices.ContainsFunc(plan, func(a hashCandidate) bool {
		return a.op == retireUnit || a.op == startImages || a.op == continueImages || a.op == finishImages || a.op == resumeExit
	}) {
		return r.verifyDisruption()
	}
	return r.stillCurrent()
}

func (r *hashRound) executeBatch(class hashRootClass, plan []hashCandidate) error {
	if err := r.recheckPlan(plan); err != nil {
		return err
	}
	defer func() {
		if r.writes > 0 {
			r.state.lastClass = class
		}
	}()
	// OnModelServingSync runs on every reconcile that reaches planning, also
	// when nothing is left to do, so a plugin's RequeueAfter keeps working on a
	// settled workload. Binding a revision is the only step of its observation.
	if len(plan) == 0 || plan[0].op != bindRevision {
		if len(plan) > 0 && r.ms.Spec.SchedulerName == "volcano" {
			r.ctx = podgroupmanager.WithHashMemberSnapshot(r.ctx)
		}
		if err := r.runModelServingSyncPlugins(r.ctx, r.ms); err != nil {
			return err
		}
	}
	for i, a := range plan {
		if !r.canWrite() || r.reads >= hashMaxReads {
			r.truncated = true
			break
		}
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if (a.op == retireUnit || a.op == startImages || a.op == finishImages) && r.state.dirty.Load() != r.observed {
			r.truncated = true
			break
		}
		if i == 0 {
			// Even a pre-write lookup failure should give another shard
			// a chance next round. Only actual writes affect lastClass.
			r.state.batchSequence++
		}
		before := r.writes
		if err := r.execute(a); err != nil {
			if errors.Is(err, utils.ErrHashBatchFull) {
				r.truncated = true
				break
			}
			return err
		}
		if a.fallback && r.writes > before && r.state.fallbackGeneration != r.ms.Generation {
			r.state.fallbackGeneration = r.ms.Generation
			r.emitRoleStatusEvent(r.ms, corev1.EventTypeNormal, "InPlaceUpdateFallback", "This rollout requires recreation because the unit or its budget does not support an in-place update")
		}
		if r.initialSync.Load() && r.writes == before && (a.op == ensurePG || a.op == ensureReplica && a.parent.serviceMissing[a.x.id]) {
			// The live ensure already found the expected auxiliary object.
			// A stale lister must not hold Repair forever.
			r.state.refreshAux = true
			r.truncated = true
		}
	}
	return nil
}

func (r *hashRound) execute(a hashCandidate) error {
	switch a.op {
	case bindRevision:
		rev, err := r.history.desiredRevision(r.ctx)
		if err != nil {
			return err
		}
		r.target = rev
		r.state.refreshHistory = r.initialSync.Load()
		r.wakeAt(r.now.Add(hashWatchFallback))
		copy := r.ms.DeepCopy()
		if r.history.copyCollisionCount(copy) {
			return r.writeStatus(copy)
		}
	case setRepresentative:
		return r.patchMember(a.pod, "labels", api.ScaleRepresentativeLabelKey, a.value)
	case resumeExit:
		return r.finishExit(a.pod)
	case cleanupTail:
		return r.cleanupAuxiliary()
	case cleanupHistory:
		r.state.refreshHistory = r.initialSync.Load()
		r.wakeAt(r.now.Add(hashWatchFallback))
		return r.cleanupHistory(r.ms)
	case ensurePG:
		return r.ensureGroup(a.parent)
	case ensureReplica:
		return r.ensureMembers(a.parent, a.x)
	case createReplica:
		if err := r.birth(a.birth); err != nil {
			return err
		}
		delete(r.state.grants, a.grantKey)
	case retireUnit:
		return r.retire(a)
	case startImages:
		return r.patchImages(a.unit, a.rev, a.role, r.now)
	case continueImages:
		return r.patchImages(a.unit, a.unit.patch.revision, a.unit.patch.role, a.unit.patch.started)
	case finishImages:
		return r.finishPatch(a.unit)
	default:
		return fmt.Errorf("unknown Hash operation %d", a.op)
	}
	return nil
}
