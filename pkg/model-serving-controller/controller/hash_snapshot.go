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
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/bootstrap"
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
		c.markHashDirty(ms)
	}
	return true
}

func (c *ModelServingController) watchHashResource(informer cache.SharedIndexInformer) {
	wake := func(obj any) {
		m := getMetaObject(obj)
		if m == nil {
			return
		}
		owner := metav1.GetControllerOfNoCopy(m)
		if owner == nil || owner.Kind != api.ModelServingKind.Kind {
			return
		}
		ms, err := c.modelServingLister.ModelServings(m.GetNamespace()).Get(owner.Name)
		if err == nil && ms.UID == owner.UID && ms.Spec.ReplicaIdentity == api.ReplicaIdentityHash {
			c.markHashDirty(ms)
		}
	}
	_, _ = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: wake, DeleteFunc: wake, UpdateFunc: func(old, next any) {
			if a, b := getMetaObject(old), getMetaObject(next); a != nil && b != nil && a.GetUID() != b.GetUID() {
				wake(old)
			}
			wake(next)
		},
	})
}

func (c *ModelServingController) markHashDirty(ms *api.ModelServing) {
	if s, ok := c.hashStates.Load(ms.UID); ok {
		s.(*hashState).dirty.Add(1)
	}
	c.enqueueModelServing(ms)
}

// Process-local evidence is deliberately limited to observations and unfinished
// writes. A new leader starts empty and never infers a failure from a hole.
type hashState struct {
	// Only these counters are touched by informer callbacks. Child events
	// invalidate the status and the next disruptive choice. An owner change
	// also cancels the unsent remainder of a multi-member action.
	dirty, ownerChanges atomic.Uint64
	members             map[types.UID]hashMember
	losses              map[string]hashMember
	failures            map[types.UID]time.Time
	sealed              map[types.UID]string
	// While replacing the last Role instance, hold the parent even at zero Pods.
	anchors        map[string]string
	pending        map[string]*hashBirth
	epoch          uint64
	retiringEpochs map[string]*hashRetiringEpoch
	grants         map[string]hashGrant
	patches        map[string]*hashPatchScope
	lastClass      hashRootClass
	nextWakeup     time.Time
	inFlight       map[string]*hashReceipt
	partitions     map[string]hashPartitionHold
	cleaning       map[types.UID]hashCleanupReceipt
	tailRetry      time.Time
	// Retain the last live version until the informer catches up. A
	// delayed intermediate update alone cannot settle a missed watch.
	refreshPods         bool
	refreshReservations bool
	stalePods           map[string]hashPodVersion
	refreshHistory      bool
	batchSequence       uint64
	refreshAux          bool
	fallbackGeneration  int64
}
type hashMember struct {
	gid, rid, role, revision string
	rank                     int
	inPlace                  bool
}

// hashBirth stores a deterministic identity until the first Pod is observed.
// group and pools are populated only on a per-round proposal.
type hashBirth struct {
	pool, desired            string
	group                    *hashGroup
	pools                    []bootstrap.PoolKey
	generation               int64
	gid, rid, role, revision string
}

type hashGroup struct {
	hashUnit
	name, revision             string
	instances                  []*hashReplica
	pools                      map[string]*hashPool
	current, updated, complete bool
	dependencies               hashDependencies
	guard                      error
	auxMissing                 bool
	serviceMissing             map[string]bool
}
type hashReplica struct {
	hashUnit
	role, revision string
	ranks          map[int]*corev1.Pod
	complete       bool
}
type hashRound struct {
	*ModelServingController
	ctx                    context.Context
	ms                     *api.ModelServing
	state                  *hashState
	validation             utils.HashValidation
	history                *revisionHistory
	target                 string
	roleMode               bool
	groups                 []*hashGroup
	pool                   hashPool
	roles                  *roleRolloutPolicy
	workloads              map[string]*api.ModelServing
	comparisons            map[[3]string]bool
	reserved               func(*corev1.Pod) bool
	observed, ownerVersion uint64
	now, wakeup            time.Time
	writes, reads          int
	lastRequestWrite       bool
	doubts                 []*hashReceipt
	retry                  *hashReceipt
	truncated              bool
	blocker, detail        string
	fates                  map[string]hashFate
	candidates             []hashCandidate
	reused                 map[string]bool
	aux                    hashAuxiliary
}

func (r *hashRound) workload(rev string) (*api.ModelServing, error) {
	if ms := r.workloads[rev]; ms != nil {
		return ms, nil
	}
	// A complete informer snapshot is the entire read set for this round.
	// A missing revision must not silently turn into an unbounded series of GETs.
	if _, ok := r.history.snapshots[rev]; !ok {
		if r.initialSync.Load() {
			return nil, fmt.Errorf("ControllerRevision %q absent from snapshot", rev)
		}
		if !r.guardRequest(false, nil) {
			return nil, utils.ErrHashBatchFull
		}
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
	if !r.guardRequest(false, nil) {
		return nil, utils.ErrHashBatchFull
	}
	return r.kubeClientSet.CoreV1().Pods(r.ms.Namespace).List(r.ctx, metav1.ListOptions{
		LabelSelector: labels.Set{api.ModelServingNameLabelKey: r.ms.Name}.String(),
	})
}

func (r *hashRound) observe() error {
	list, err := r.observePods()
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
	for _, p := range list {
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
			m.inPlace = true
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
	lost := map[string]hashMember{}
	for uid, m := range r.state.members {
		if _, ok := members[uid]; ok {
			continue
		}
		delete(r.state.failures, uid)
		if _, planned := r.state.sealed[uid]; !planned {
			if instance := instances[m.rid]; instance == nil || instance.ranks[m.rank] == nil {
				// The committed destination wins if all ranks of a Role
				// disappear together mid-patch. Break ties by rank.
				prev, found := lost[m.rid]
				if !found || m.inPlace && !prev.inPlace || m.inPlace == prev.inPlace && m.rank < prev.rank {
					lost[m.rid] = m
				}
				if groups[m.gid] == nil && r.ms.Spec.RecoveryPolicy != api.ServingGroupRecreate {
					// Simultaneous losses arrive in arbitrary map order.
					// Prefer the witnessed group commitment, otherwise
					// break ties deterministically among applied layouts.
					rev := r.state.anchors[m.gid]
					if scope := r.state.patches[groupScope(m.gid)]; scope != nil {
						rev = scope.revision
					} else if rev == "" || m.revision == r.target || rev != r.target && m.revision < rev {
						rev = m.revision
					}
					r.state.anchors[m.gid] = rev
				}
			}
		}
	}
	maps.Copy(r.state.losses, lost)
	r.state.members = members
	r.reconcileRetiringEpochs()
	for uid := range r.state.sealed {
		if _, ok := members[uid]; !ok {
			delete(r.state.sealed, uid)
		}
	}
	for _, gid := range slices.Sorted(maps.Keys(r.state.anchors)) {
		rev := r.state.anchors[gid]
		if groups[gid] == nil {
			if len(groups) < r.pool.n && r.pool.n > 0 {
				groupFor(gid, rev)
			} else {
				delete(r.state.anchors, gid)
			}
		} else if !slices.ContainsFunc(groups[gid].pods, func(p *corev1.Pod) bool { return r.state.sealed[p.UID] != "" }) {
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
		// A repaired rank is positive evidence. In particular, grace=-1
		// only disables failure-driven replacement, not restoration of holes.
		if x := instances[rid]; x != nil && x.ranks[m.rank] != nil {
			delete(r.state.losses, rid)
			continue
		}
		switch r.ms.Spec.RecoveryPolicy {
		case api.ServingGroupRecreate:
			// A replacement can have a new rid when recovery is disabled.
			// Do not carry the old slot into a subsequent patch or failure.
			if instances[rid] == nil && !r.needsInstance(g, m.role) {
				delete(r.state.losses, rid)
			}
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
				// A whole Role can disappear between two observations of a
				// group patch. Keep its slot until the frozen layout sees it.
				committed := slices.ContainsFunc(g.pods, func(p *corev1.Pod) bool {
					s := inplace.StateOf(p)
					return s.InProgress() && s.GroupUpdate
				})
				if !committed || r.state.patches[groupScope(g.id)] != nil {
					delete(r.state.losses, rid)
				}
			}
		}
	}
	for _, gid := range slices.Sorted(maps.Keys(groups)) {
		g := groups[gid]
		sortHashPods(g.pods)
		for _, x := range g.instances {
			sortHashPods(x.pods)
			// A marked sibling is no evidence for the surviving layout.
			for _, pod := range x.pods {
				if r.state.sealed[pod.UID] == "" {
					x.revision = utils.ObjectRevision(pod)
					break
				}
			}
		}
		slices.SortFunc(g.instances, func(a, b *hashReplica) int { return compareHashVictims(&a.hashUnit, &b.hashUnit) })
		if r.pool.n > 0 {
			g.guard = r.resolveLayout(g)
		}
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

func sortHashPods(pods []*corev1.Pod) {
	slices.SortFunc(pods, func(a, b *corev1.Pod) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.UID, b.UID))
	})
}

// Reconstruct the committed scope before looking at demand. A Role rolling
// group can contain many histories. A group rolling layout must have a single
// history explaining every live Role, allowing semantically unchanged Roles
// to retain their old labels after an in-place finish or a dormant change.
func (r *hashRound) resolveLayout(g *hashGroup) error {
	var groupRev string
	for _, x := range g.instances {
		var next string
		for _, p := range x.pods {
			s := inplace.StateOf(p)
			if _, ok := p.Annotations[api.InPlaceUpdateStateAnnotationKey]; ok && (s == nil || s.Revision == "" || !s.Done && s.StartedAt.IsZero()) {
				return fmt.Errorf("invalid in-place record on %s", p.Name)
			}
			if !s.InProgress() {
				continue
			}
			if s.GroupUpdate {
				if r.roleMode || groupRev != "" && groupRev != s.Revision {
					return fmt.Errorf("conflicting group patch on %s", p.Name)
				}
				groupRev = s.Revision
			} else if !r.roleMode || next != "" && next != s.Revision {
				return fmt.Errorf("conflicting Role patch on %s", p.Name)
			}
			next = s.Revision
		}
		if next != "" {
			x.revision = next
			x.updating = groupRev == ""
		}
	}
	if groupRev != "" {
		g.revision = groupRev
		g.updating = true
	}
	for _, x := range g.instances {
		if groupRev != "" {
			x.revision = groupRev
		}
		for _, p := range x.pods {
			if r.state.sealed[p.UID] != "" {
				continue
			}
			rev := utils.ObjectRevision(p)
			if rev == x.revision {
				continue
			}
			if !x.updating && !g.updating {
				return fmt.Errorf("conflicting Role histories on %s", p.Name)
			}
			source, err := r.workload(rev)
			if err != nil {
				return err
			}
			dest, err := r.workload(x.revision)
			if err != nil {
				return err
			}
			same, err := r.matches(rev, x.revision, x.role)
			if err != nil {
				return err
			}
			if !same && !inplace.OnlyRoleImagesChanged(source, dest, x.role) {
				return fmt.Errorf("incompatible in-place layout on %s", p.Name)
			}
		}
	}
	if g.updating || len(g.instances) == 0 {
		return nil
	}
	if r.roleMode {
		g.revision = r.target
		return nil
	}
	// The first Pod of a new group carries its selected history, even
	// when this particular Role did not change. Preferring the stable
	// semantic match here would discard that group before its siblings
	// could start. A promoted dormant template is authoritative on wakeup.
	// A virtual slot records an identity to restore, not a surviving
	// image. In particular it may have lost the only patch annotation.
	var live []*hashReplica
	for _, x := range g.instances {
		if slices.ContainsFunc(x.pods, func(p *corev1.Pod) bool { return r.state.sealed[p.UID] == "" }) {
			live = append(live, x)
		}
	}
	candidates := []string{r.pool.stable, r.target}
	if len(live) == 0 {
		candidates = append([]string{g.revision}, candidates...)
	} else if r.pool.stable != r.target {
		rev := live[0].revision
		if !slices.ContainsFunc(live, func(x *hashReplica) bool { return x.revision != rev }) {
			// Older Pods may be the only witnesses left after a dormant
			// template was promoted. Prefer the newer stable projection
			// if it matches every survivor. An intermediate group born
			// after that promotion still owns its exact layout.
			if rev != r.target && r.history != nil && r.history.snapshots[rev].sequence < r.history.snapshots[r.pool.stable].sequence {
				candidates = []string{r.pool.stable, rev, r.target}
			} else {
				candidates = append([]string{rev}, candidates...)
			}
		}
	}
	for _, x := range live {
		candidates = append(candidates, x.revision)
	}
	seen := map[string]bool{}
	for _, rev := range candidates {
		if rev == "" || seen[rev] {
			continue
		}
		seen[rev] = true
		matches := true
		for _, x := range live {
			same, err := r.matches(x.revision, rev, x.role)
			if err != nil {
				return err
			}
			if !same {
				matches = false
				break
			}
		}
		if matches {
			g.revision = rev
			for _, x := range g.instances {
				if len(x.pods) == 0 {
					x.revision = rev
				}
			}
			return nil
		}
	}
	return fmt.Errorf("no common ServingGroup layout for %s", g.name)
}
