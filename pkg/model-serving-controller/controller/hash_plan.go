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
	"slices"

	corev1 "k8s.io/api/core/v1"
)

// A pool is either the ServingGroups of a ModelServing, or the instances
// of a single named Role in one group. Intervening versions can serve but
// never count toward the stable quota.
type hashVersion uint8

const (
	hashTarget hashVersion = iota
	hashStable
	hashOther
)

// hashUnit is an immutable projection of one ServingGroup or Role instance for this round.
// A patch occupies its destination quota, but supplies neither readiness nor general exit credit.
type hashUnit struct {
	// state is the projected lifecycle state (e.g., unitReady, unitBuild, unitPatch, unitDrain).
	state hashUnitState
	// epoch is the local retiring epoch when sealed, or the prospective next epoch (hashState.epoch + 1) before sealing.
	epoch uint64
	// protected is true when a child/member is already marked or leaving; reserved is true when an eviction
	// reservation is active; unschedulable is true when any Pod has PodScheduled=False(Unschedulable).
	protected, reserved, unschedulable bool
	// retry is true when an unresolved doubtful write targets this unit's scope.
	retry bool
	// patch holds the projected in-place update plan when state is unitPatch.
	patch *hashPatch
	// fault is true when a Pod failure, loss, or post-restart incomplete fallback marks this unit for recovery.
	fault bool
	// id is the short 8-char group ID (for hashGroup) or role ID (for hashReplica).
	id string
	// version classifies this unit against the pool's quotas (hashTarget, hashStable, or hashOther).
	version hashVersion
	// ready indicates full readiness; leaving indicates draining/sealed; updating indicates active in-place patch.
	ready, leaving, updating bool
	// cost is the sum of pod-deletion-cost annotations across all Pods in this unit.
	cost int
	// pods holds all live Pods observed for this unit in this round.
	pods []*corev1.Pod
}

// hashPool counts physical units separately from active version quotas for either
// the root ServingGroup pool or a single named Role pool within a group.
type hashPool struct {
	// released indicates a witnessed partition change to an endpoint that clears ambiguous shrink holds.
	// distinct is true when target and stable revisions differ for this pool.
	released, distinct bool
	// n is desired replica count; partition is desired stable quota; surge/unavailable are resolved rollout budgets.
	n, partition, surge, unavailable int
	// target and stable are the ControllerRevision names for the new and baseline versions.
	target, stable string
	// units lists all physical units (active and leaving) belonging to this pool.
	units []*hashUnit
	// counts tallies active (non-leaving) units indexed by hashVersion (0=target, 1=stable, 2=other).
	counts [3]int
	// active is total non-leaving units; ready is total active ready units.
	active, ready int
	// rollErr holds any non-fatal rollout budget error blocking rollout (but not repair) in this pool.
	rollErr error
	// limits and reverse hold roleCoordination rollout allowances for forward (target) and rollback (stable) directions.
	limits, reverse *roleRolloutLimits
}

func (p *hashPool) add(u *hashUnit) {
	p.units = append(p.units, u)
	if !u.leaving {
		p.active++
		p.counts[u.version]++
		if u.ready {
			p.ready++
		}
	}
}

func (p *hashPool) quota(v hashVersion) int {
	switch v {
	case hashStable:
		return p.partition
	case hashTarget:
		return p.n - p.partition
	default:
		return 0
	}
}

func (p *hashPool) exact() bool {
	return len(p.units) == p.n && p.counts[hashStable] == p.partition && p.counts[hashTarget] == p.n-p.partition
}

// A version with no quota must leave even when another version has
// already filled its quota. A simple change in replica count has no surge.
func (p *hashPool) versionWork() bool {
	if p.n == 0 {
		return false
	}
	for v, count := range p.counts {
		quota := p.quota(hashVersion(v))
		if (count > quota && (quota == 0 || p.active < p.n)) || (count < quota && p.active >= p.n) {
			return true
		}
	}
	return false
}

// Report version work separately from the decision to spend rollout
// budget. At an exact partition only loss of target readiness is rollout
// work. A stable replica losing readiness needs ordinary repair.
func (p *hashPool) updatingStatus() bool {
	if p.distinct && !p.exact() {
		return true
	}
	for _, u := range p.units {
		if u.updating || u.version == hashOther || p.distinct && u.version == hashTarget && !u.ready {
			return true
		}
	}
	return false
}

func (p *hashPool) deficit() string {
	allowed := func(limits *roleRolloutLimits) bool {
		return limits == nil || (limits.allowTargetStart && (len(p.units) < p.n || limits.remainingDeletions > 0))
	}
	if p.counts[hashStable] < p.partition && allowed(p.reverse) {
		return p.stable
	}
	if p.counts[hashTarget] < p.n-p.partition && allowed(p.limits) {
		return p.target
	}
	return ""
}

func (u *hashUnit) canMark() bool {
	for _, p := range u.pods {
		if p.DeletionTimestamp == nil {
			return true
		}
	}
	return false
}

func (p *hashPool) eligible(u *hashUnit) bool {
	if len(u.pods) > 0 && !u.canMark() {
		return false
	}
	if u.leaving || u.state == unitGuard || u.state == unitMarked || u.state == unitReserve {
		return false
	}
	if p.n == 0 {
		// Local scale-to-zero still owes a terminating caller its last path.
		return !u.protected
	}
	return !u.protected && !u.reserved && !u.updating
}

// An outstanding in-place change, a reservation or an ambiguous identity
// cannot justify discarding an otherwise required version.
func (p *hashPool) exitCapacity() (excess [3]int, credit int) {
	var bad [3]int
	for _, u := range p.units {
		if p.eligible(u) {
			excess[u.version]++
			if !u.ready {
				bad[u.version]++
			}
		} else if !u.leaving && !u.updating && u.state != unitGuard && u.state != unitReserve {
			// Retained replicas still satisfy their own version quota.
			excess[u.version]++
		}
	}
	credit = p.ready - max(0, p.n-p.unavailable)
	for v := range excess {
		excess[v] = max(0, excess[v]-p.quota(hashVersion(v)))
		credit += min(excess[v], bad[v])
	}
	return excess, credit
}

func (p *hashPool) scaleDown() int {
	s := p.surge
	if p.released || (!p.versionWork() && (p.partition == 0 || p.partition == p.n)) {
		s = 0
	}
	return max(0, p.active-p.n-s)
}

// directVictims is independent of create-first preference. Simulate each
// debit, including the extra healthy floor for a Ready victim. Patch exit
// credit belongs exclusively to that candidate.
func (p *hashPool) directVictims() []*hashUnit {
	excess, credit := p.exitCapacity()
	healthy := max(0, p.ready-max(0, p.n-p.unavailable))
	shrink := p.scaleDown()
	var victims []*hashUnit
	for _, u := range p.units {
		if p.eligible(u) && excess[u.version] > 0 || u.patch != nil && u.patch.rule == patchExitObsolete && !u.protected && !u.reserved && !u.leaving {
			victims = append(victims, u)
		}
	}
	slices.SortFunc(victims, compareHashVictims)
	selected := victims[:0]
	left := p.counts
	for _, u := range victims {
		v := u.version
		if left[v] <= p.quota(v) || (u.ready && healthy <= 0 && p.n > 0) {
			continue
		}
		if p.n > 0 && p.active-len(selected) <= p.n && (p.rollErr != nil || p.deficit() == "") {
			break
		}
		if u.updating && p.n > 0 {
			if u.patch == nil || u.patch.rule != patchExitObsolete {
				continue
			}
		} else {
			if excess[v] == 0 || (credit <= 0 && (shrink <= 0 || u.ready) && p.n > 0) {
				continue
			}
			excess[v]--
			credit--
		}
		if u.ready {
			healthy--
		}
		left[v]--
		shrink--
		selected = append(selected, u)
	}
	return selected
}

func compareHashVictims(a, b *hashUnit) int {
	// Preserve an already allocated permit ahead of mutable sort keys.
	// Eligibility, dependency checks and budget debits still apply.
	if a.retry != b.retry {
		if a.retry {
			return -1
		}
		return 1
	}
	if a.unschedulable != b.unschedulable {
		if a.unschedulable {
			return -1
		}
		return 1
	}
	if a.ready != b.ready {
		if a.ready {
			return 1
		}
		return -1
	}
	if a.version != b.version {
		return cmp.Compare(b.version, a.version)
	}
	if a.cost != b.cost {
		return cmp.Compare(a.cost, b.cost)
	}
	return cmp.Compare(a.id, b.id)
}

// If both fields are set, the victim can be replaced in place. Otherwise
// create first when a surge slot exists, or drain and recompute on release.
type hashAction struct {
	create string
	retire *hashUnit
}

// next returns the first action in the simulated prefix. Net growth never
// consumes a rollout slot. A terminating unit always occupies physical space.
func (p *hashPool) next(inPlace bool) hashAction {
	deficit := p.deficit()
	if p.active < p.n {
		// A terminating UID still occupies its slot. Only an independent
		// version deficit may borrow surge during a shrink and regrowth.
		if len(p.units) < p.n || (p.rollErr == nil && p.versionWork() && len(p.units)-p.n < p.surge) {
			return hashAction{create: deficit}
		}
		return hashAction{}
	}
	victims := p.directVictims()
	if len(victims) > 0 && (p.n == 0 || p.scaleDown() > 0) {
		return hashAction{retire: victims[0]}
	}
	if p.rollErr != nil {
		return hashAction{}
	}
	if len(victims) > 0 && inPlace && p.unavailable > 0 && deficit != "" && victims[0].ready {
		return hashAction{create: deficit, retire: victims[0]}
	}
	if deficit != "" && len(p.units)-p.n < p.surge {
		return hashAction{create: deficit}
	}
	if len(victims) > 0 && (p.active > p.n || deficit != "" && len(p.units) == p.active) {
		return hashAction{retire: victims[0]}
	}
	return hashAction{}
}

type hashFate uint8

const (
	fateRetained hashFate = iota
	fateDispensable
	fateExiting
)

// classifyFates is a pure projection. It does not reserve a replacement or
// commit a retirement. A group can be dispensable even if surge is available.
func (r *hashRound) classifyFates() map[string]hashFate {
	fates := make(map[string]hashFate, len(r.groups))
	for _, g := range r.groups {
		fates[g.id] = fateRetained
		if r.pool.n == 0 || g.leaving || g.state == unitCleanup || g.state == unitSealGuard {
			fates[g.id] = fateExiting
		}
	}
	for _, u := range r.pool.directVictims() {
		if fates[u.id] != fateExiting {
			fates[u.id] = fateDispensable
		}
	}
	return fates
}
