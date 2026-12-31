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
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

type hashUnitState uint8

const (
	unitScan hashUnitState = iota
	unitGuard
	unitDrain
	unitCleanup
	unitSealGuard
	unitMarked
	unitPatch
	unitReserve
	unitLost
	unitBuild
	unitUnready
	unitReady
	unitGone
)

// hashRetiringEpoch tracks a sealed retiring ServingGroup or Role instance.
// Only the single root worker touches an epoch. Its original UID set can
// shrink, never grow. Auxiliary writes are tracked by their own object UIDs.
type hashRetiringEpoch struct {
	// epoch is the monotonically assigned local sequence number for this retirement.
	epoch uint64
	// markedUIDs maps Pod UID -> true for each Pod that was sealed with the deletion marker in this epoch.
	markedUIDs map[types.UID]bool
	// cleanupInFlight is true while auxiliary Service/PodGroup deletions for this epoch are still pending.
	cleanupInFlight bool
}

// unitSignals describes all observed boolean conditions for one logical identity in a single round.
// A partial mark after takeover is deliberately weaker than a local seal.
type unitSignals struct {
	// invalid: identity/ownership violation; retiring: all members sealed; late: unmarked Pod appeared in retiring epoch;
	// partial: only subset of members marked; changing: in-place update active; booked: reserved by eviction;
	// lost: fault/recovery triggered; tail: auxiliary cleanup still pending.
	invalid, retiring, late, partial, changing, booked, lost, tail bool
	// absent: zero Pods remain; incomplete: missing ranks; down: not ready; ready: all members ready.
	absent, incomplete, down, ready bool
}

// projectUnitState transitions a unit's previous hashUnitState using the current round's unitSignals
// and returns the next hashUnitState.
func projectUnitState(previous hashUnitState, s unitSignals) hashUnitState {
	switch previous {
	case unitGone:
		return unitGone
	case unitDrain, unitCleanup, unitSealGuard:
		switch {
		case s.invalid || s.late:
			return unitSealGuard
		case s.retiring && previous != unitCleanup:
			return unitDrain
		case s.tail:
			return unitCleanup
		case s.absent:
			return unitGone
		default:
			return unitSealGuard
		}
	}
	switch {
	case s.invalid:
		return unitGuard
	case s.retiring:
		return unitDrain
	case s.partial:
		return unitMarked
	case s.changing:
		if previous == unitReserve {
			return unitGuard
		}
		return unitPatch
	case s.booked:
		if previous != unitScan && previous != unitReserve && previous != unitGuard {
			return unitGuard
		}
		return unitReserve
	case s.lost:
		return unitLost
	case s.tail:
		return unitCleanup
	case s.absent:
		return unitGone
	case s.incomplete:
		return unitBuild
	case s.down:
		return unitUnready
	case s.ready:
		return unitReady
	default:
		return unitGuard
	}
}

func groupScope(gid string) string     { return "g:" + gid }
func roleScope(gid, rid string) string { return "r:" + gid + "/" + rid }

func (s *hashState) seal(id string, original map[types.UID]string) {
	if s.retiringEpochs == nil {
		s.retiringEpochs = make(map[string]*hashRetiringEpoch)
	}
	if s.retiringEpochs[id] != nil {
		return
	}
	s.epoch++
	ep := &hashRetiringEpoch{epoch: s.epoch, markedUIDs: make(map[types.UID]bool, len(original))}
	for uid := range original {
		ep.markedUIDs[uid] = true
	}
	s.retiringEpochs[id] = ep
}

// Presence in sealed alone does not establish a parent seal. In particular
// the union of several Role exits never authorizes a group deletion.
func (r *hashRound) projectUnit(id, scope string, u *hashUnit, signals unitSignals) {
	marked := make(map[types.UID]string)
	for _, pod := range u.pods {
		if q := r.state.inFlight[pod.Name]; q != nil && q.state == writeDoubt && q.uid == pod.UID {
			if q.retirement != nil && q.retirement.scope == id || q.kind == writeStart && q.groupUpdate == (scope == "group") {
				u.retry = true
			}
		}
		if value := r.state.sealed[pod.UID]; value == hashMarker(r.ms, pod, scope) {
			marked[pod.UID] = value
		}
	}
	if len(marked) > 0 && len(marked) == len(u.pods) {
		r.state.seal(id, marked)
	}
	previous := unitScan
	if ep := r.state.retiringEpochs[id]; ep != nil {
		previous = unitDrain
		u.epoch = ep.epoch
		signals.late = slices.ContainsFunc(u.pods, func(p *corev1.Pod) bool { return !ep.markedUIDs[p.UID] })
		signals.retiring = len(ep.markedUIDs) > 0
		signals.tail = ep.cleanupInFlight || signals.tail
	} else {
		signals.partial = len(marked) > 0
		u.epoch = r.state.epoch + 1
	}
	u.state = projectUnitState(previous, signals)
	u.leaving = u.state == unitDrain || u.state == unitSealGuard || u.state == unitCleanup || u.state == unitGone
	u.ready = u.state == unitReady
	if u.state == unitGuard || u.state == unitMarked {
		u.protected = true
	}
}

// Once all original members and previously submitted cleanup writes are
// settled, the next projection starts at Scan even if an unmarked Pod now
// uses the same logical key. A referenced PG never pins the old epoch.
func (r *hashRound) reconcileRetiringEpochs() {
	for id, ep := range r.state.retiringEpochs {
		for uid := range ep.markedUIDs {
			if _, ok := r.state.members[uid]; !ok {
				delete(ep.markedUIDs, uid)
			}
		}
		if len(ep.markedUIDs) == 0 && !ep.cleanupInFlight {
			delete(r.state.retiringEpochs, id)
		}
	}
}
