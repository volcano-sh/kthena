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

// hashUnit is an immutable projection for this round. A patch occupies its
// destination quota, but supplies neither readiness nor general exit credit.
type hashUnit struct {
	state                              hashUnitState
	epoch                              uint64
	protected, reserved, unschedulable bool
	retry                              bool
	patch                              *hashPatch
	fault                              bool
	id                                 string
	version                            hashVersion
	ready, leaving, updating           bool
	cost                               int
	pods                               []*corev1.Pod
}

// hashPool counts physical units separately from active version quotas.
type hashPool struct {
	// A witnessed change from a partial partition to an endpoint releases
	// the ambiguous shrink hold without treating an ongoing surge as scaling.
	released, distinct               bool
	n, partition, surge, unavailable int
	target, stable                   string
	units                            []*hashUnit
	counts                           [3]int
	active, ready                    int
	rollErr                          error
	limits, reverse                  *roleRolloutLimits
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
