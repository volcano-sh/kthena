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

type hashUnit struct {
	id                       string
	version                  hashVersion
	ready, leaving, updating bool
	cost                     int
	pods                     []*corev1.Pod
}

type hashPool struct {
	n, partition, surge, unavailable int
	target, stable                   string
	units                            []*hashUnit
	counts                           [3]int
	active, ready                    int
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
		if (quota == 0 && count > 0) || (count < quota && p.active >= p.n) {
			return true
		}
	}
	return false
}

func (p *hashPool) deficit() string {
	allowed := func(limits *roleRolloutLimits) bool {
		return limits == nil || (limits.allowTargetStart && (p.active < p.n || limits.remainingDeletions > 0))
	}
	if p.counts[hashStable] < p.partition && allowed(p.reverse) {
		return p.stable
	}
	if p.counts[hashTarget] < p.n-p.partition && allowed(p.limits) {
		return p.target
	}
	return ""
}

func (p *hashPool) surplus(u *hashUnit) bool {
	if u.leaving || (u.updating && p.n > 0) || p.counts[u.version] <= p.quota(u.version) {
		return false
	}
	if p.limits != nil && p.limits.retainOldReplica && u.version != hashTarget && p.active-p.counts[hashTarget] <= 1 {
		return false
	}
	if p.reverse != nil && p.reverse.retainOldReplica && u.version != hashStable && p.active-p.counts[hashStable] <= 1 {
		return false
	}
	return true
}

func compareHashVictims(a, b *hashUnit) int {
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

func (p *hashPool) next(inPlace bool) hashAction {
	deficit := p.deficit()
	allowed := deficit != ""
	physical := len(p.units)
	if p.active < p.n {
		if allowed && physical < p.n {
			return hashAction{create: deficit}
		}
		return hashAction{}
	}
	var victims []*hashUnit
	var unhealthy [3]int
	for _, u := range p.units {
		if !p.surplus(u) {
			continue
		}
		if u.ready && p.n > 0 && p.ready <= p.n-p.unavailable {
			continue
		}
		victims = append(victims, u)
		if !u.ready {
			unhealthy[u.version]++
		}
	}
	// Only unhealthy units in excess of their own version quota can
	// contribute disruption credit. A pending target supplies none.
	credit := p.ready - max(0, p.n-p.unavailable)
	for v, count := range unhealthy {
		credit += min(count, max(0, p.counts[v]-p.quota(hashVersion(v))))
	}
	// Surge belongs only to a rollout. Scaling down a pool of identical
	// pending units must still free capacity when none can be scheduled.
	surge := p.surge
	if !p.versionWork() && (p.partition == 0 || p.partition == p.n) {
		surge = 0
	}
	if credit <= 0 && p.n > 0 && p.active-p.n <= surge {
		victims = nil
	}
	slices.SortFunc(victims, compareHashVictims)
	if len(victims) > 0 {
		if p.active > p.n {
			return hashAction{retire: victims[0]}
		}
		if allowed && inPlace && p.unavailable > 0 && victims[0].ready {
			return hashAction{create: deficit, retire: victims[0]}
		}
	}
	if !allowed {
		return hashAction{}
	}
	// A terminating unit occupies its slot until the last member disappears.
	if physical-p.n < surge {
		return hashAction{create: deficit}
	}
	if len(victims) > 0 && physical == p.active {
		return hashAction{retire: victims[0]}
	}
	return hashAction{}
}
