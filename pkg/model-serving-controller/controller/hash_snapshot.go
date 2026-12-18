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
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// The workqueue serializes all accesses for a namespace/name. No business
// operation is authorized by a child event or by the ordinal datastore.
func (c *ModelServingController) enqueueHashChild(obj metav1.Object) bool {
	if c.modelServingLister == nil {
		return false
	}
	ms, _, err := c.getModelServingByChildResource(obj)
	if err != nil {
		return false
	}
	if ms.Spec.ReplicaIdentity.Effective() == api.ReplicaIdentityIndex {
		return !utils.IsOwnedByModelServingWithUID(obj, ms.UID)
	}
	if metav1.IsControlledBy(obj, ms) {
		c.enqueueModelServing(ms)
	}
	return true
}

// Process-local evidence is deliberately limited to observations and unfinished
// writes. A new leader starts empty and never infers a failure from a hole.
type hashState struct {
	members  map[types.UID]hashMember
	losses   map[string]hashMember
	failures map[types.UID]time.Time
	sealed   map[types.UID]string
	// While replacing the last Role instance, hold the parent even at zero Pods.
	anchors map[string]string
	pending *hashBirth
}
type hashMember struct {
	gid, rid, role, revision string
	rank                     int
}
type hashBirth struct {
	generation               int64
	gid, rid, role, revision string
}

type hashGroup struct {
	hashUnit
	name, revision             string
	instances                  []*hashReplica
	pools                      map[string]*hashPool
	current, updated, complete bool
}
type hashReplica struct {
	hashUnit
	role, revision string
	ranks          map[int]*corev1.Pod
	complete       bool
}
type hashRound struct {
	*ModelServingController
	ctx         context.Context
	ms          *api.ModelServing
	state       *hashState
	history     *revisionHistory
	target      string
	roleMode    bool
	groups      []*hashGroup
	pool        hashPool
	roles       *roleRolloutPolicy
	workloads   map[string]*api.ModelServing
	comparisons map[[3]string]bool
	reserved    func(*corev1.Pod) bool
}

func (r *hashRound) workload(rev string) (*api.ModelServing, error) {
	if ms := r.workloads[rev]; ms != nil {
		return ms, nil
	}
	ms, err := r.history.workload(r.ctx, rev)
	if err != nil {
		return nil, err
	}
	r.workloads[rev] = ms
	return ms, nil
}

func (r *hashRound) matches(a, b, role string) (bool, error) {
	if a == "" || b == "" {
		return false, nil
	}
	if a == b {
		return true, nil
	}
	key := [3]string{a, b, role}
	if same, ok := r.comparisons[key]; ok {
		return same, nil
	}
	left, err := r.workload(a)
	if err != nil {
		return false, err
	}
	right, err := r.workload(b)
	if err != nil {
		return false, err
	}
	if _, err := historicalRole(left, role, a); err != nil {
		return false, nil
	}
	if _, err := historicalRole(right, role, b); err != nil {
		return false, nil
	}
	same, err := utils.EqualRoleRevisions(a, b, left, right, role)
	if err == nil {
		r.comparisons[key] = same
	}
	return same, err
}

func hashIdentity(ms *api.ModelServing, p *corev1.Pod) (hashMember, error) {
	l := p.Labels
	m := hashMember{gid: l[api.GroupInstanceIDLabelKey], rid: l[api.RoleInstanceIDLabelKey], role: utils.GetRoleName(p), revision: utils.ObjectRevision(p)}
	rank, err := strconv.Atoi(l[api.RankLabelKey])
	if err != nil || rank < 0 || strconv.Itoa(rank) != l[api.RankLabelKey] || p.UID == "" ||
		!utils.HasHashGroupIdentity(p, ms, m.gid) || !utils.ValidInstanceID(m.rid) || m.role == "" || m.revision == "" ||
		utils.HashRoleID(m.role, m.rid) != utils.GetRoleID(p) ||
		(rank == 0) != (l[api.EntryLabelKey] == utils.Entry) ||
		utils.HashPodName(l[api.GroupNameLabelKey], utils.GetRoleID(p), rank) != p.Name {
		return m, fmt.Errorf("unverifiable Hash identity on Pod %s", p.Name)
	}
	m.rank = rank
	return m, nil
}

func (r *hashRound) listPods() (*corev1.PodList, error) {
	return r.kubeClientSet.CoreV1().Pods(r.ms.Namespace).List(r.ctx, metav1.ListOptions{
		LabelSelector: labels.Set{api.ModelServingNameLabelKey: r.ms.Name}.String(),
	})
}

func (r *hashRound) observe() error {
	list, err := r.listPods()
	if err != nil {
		return err
	}
	groups := map[string]*hashGroup{}
	instances := map[string]*hashReplica{}
	names := map[string]string{}
	members := map[types.UID]hashMember{}
	groupFor := func(gid, rev string) *hashGroup {
		if groups[gid] == nil {
			groups[gid] = &hashGroup{hashUnit: hashUnit{id: gid}, name: utils.HashGroupName(r.ms.Name, gid), revision: rev, pools: map[string]*hashPool{}}
		}
		return groups[gid]
	}
	for i := range list.Items {
		p := &list.Items[i]
		if !metav1.IsControlledBy(p, r.ms) {
			continue
		}
		m, err := hashIdentity(r.ms, p)
		if err != nil {
			return err
		}
		if marker := p.Annotations[api.HashDeletionAnnotationKey]; marker != "" && !validHashMarker(r.ms, p, marker) {
			return fmt.Errorf("invalid deletion target on Pod %s", p.Name)
		}
		g := groupFor(m.gid, m.revision)
		for key, id := range map[string]string{g.name: m.gid, g.name + "/" + utils.GetRoleID(p): m.rid, m.rid + "/parent": m.gid} {
			if existing := names[key]; existing != "" && existing != id {
				return fmt.Errorf("ambiguous Hash identity %s", key)
			}
			names[key] = id
		}
		instance := instances[m.rid]
		if instance == nil {
			instance = &hashReplica{hashUnit: hashUnit{id: m.rid}, role: m.role, revision: m.revision, ranks: map[int]*corev1.Pod{}}
			instances[m.rid] = instance
			g.instances = append(g.instances, instance)
		}
		if instance.role != m.role || instance.ranks[m.rank] != nil {
			return fmt.Errorf("conflicting member %s", p.Name)
		}
		// If this is the last known rank and it disappears mid-update,
		// a None repair must start the committed image on the first try.
		if state := inplace.StateOf(p); state.InProgress() {
			m.revision = state.Revision
		}
		members[p.UID] = m
		instance.ranks[m.rank] = p
		instance.pods = append(instance.pods, p)
		g.pods = append(g.pods, p)
		if p.Annotations[api.HashDeletionAnnotationKey] != "" {
			r.state.sealed[p.UID] = p.Annotations[api.HashDeletionAnnotationKey]
		}
	}
	// Only a loss observed across successful lists can widen the repair scope.
	for uid, m := range r.state.members {
		if _, ok := members[uid]; ok {
			continue
		}
		delete(r.state.failures, uid)
		if _, planned := r.state.sealed[uid]; !planned {
			if instance := instances[m.rid]; instance == nil || instance.ranks[m.rank] == nil {
				r.state.losses[m.rid] = m
				if groups[m.gid] == nil && r.ms.Spec.RecoveryPolicy != api.ServingGroupRecreate {
					r.state.anchors[m.gid] = m.revision
				}
			}
		}
	}
	r.state.members = members
	for uid := range r.state.sealed {
		if _, ok := members[uid]; !ok {
			delete(r.state.sealed, uid)
		}
	}
	for _, gid := range slices.Sorted(maps.Keys(r.state.anchors)) {
		rev := r.state.anchors[gid]
		if groups[gid] == nil {
			if len(groups) < r.pool.n {
				groupFor(gid, rev)
			} else {
				delete(r.state.anchors, gid)
			}
		} else if len(r.state.sealed) == 0 {
			delete(r.state.anchors, gid)
		}
	}
	for _, rid := range slices.Sorted(maps.Keys(r.state.losses)) {
		m := r.state.losses[rid]
		g := groups[m.gid]
		if g == nil {
			delete(r.state.losses, rid)
			continue
		}
		switch r.ms.Spec.RecoveryPolicy {
		case api.ServingGroupRecreate:
			// A surviving group is the recovery boundary.
		case api.NoneRestartPolicy:
			// If no rank survives, retain the original instance only for
			// an observed loss and only while its capacity is still needed.
			if instances[rid] != nil || !r.needsInstance(g, m.role) {
				delete(r.state.losses, rid)
				continue
			}
			g.instances = append(g.instances, &hashReplica{hashUnit: hashUnit{id: rid},
				role: m.role, revision: m.revision, ranks: map[int]*corev1.Pod{}})
		default:
			if instances[rid] == nil {
				delete(r.state.losses, rid)
			}
		}
	}
	for _, gid := range slices.Sorted(maps.Keys(groups)) {
		g := groups[gid]
		slices.SortFunc(g.instances, func(a, b *hashReplica) int { return compareHashVictims(&a.hashUnit, &b.hashUnit) })
		r.groups = append(r.groups, g)
	}
	return nil
}

func (r *hashRound) needsInstance(g *hashGroup, name string) bool {
	desired := 0
	for _, role := range r.ms.Spec.Template.Roles {
		if role.Name == name {
			desired = roleReplicas(role)
			break
		}
	}
	for _, x := range g.instances {
		if x.role == name {
			desired--
		}
	}
	return desired > 0
}
