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

// hashState holds process-local reconciliation evidence for a single Hash ModelServing UID:
// observations, in-term creations, retiring epochs, and unfinished writes. After a controller
// restart, retained copies with verified missing ranks fall back to recoveryPolicy once
// desired quotas and planned operations are applied.
type hashState struct {
	// dirty and ownerChanges are the only fields touched by informer callbacks.
	// dirty increments on any child event to invalidate status and the next disruptive choice;
	// ownerChanges increments on owner spec/UID changes to cancel unsent remainders of multi-member actions.
	dirty, ownerChanges atomic.Uint64
	// members maps live Pod UID -> last observed Hash identity (gid, rid, role, revision, rank, inPlace).
	members map[types.UID]hashMember
	// losses maps Role instance ID (rid) -> member metadata for a Pod observed to disappear in this term.
	losses map[string]hashMember
	// creating maps Role instance ID (rid) -> true while an instance born in this term is still refilling its initial ranks.
	creating map[string]bool
	// failures maps Pod UID -> timestamp when the Pod first entered a failed/restarted state for grace-period tracking.
	failures map[types.UID]time.Time
	// restarts maps Pod UID -> number of unexpected container restarts already accounted for: those seen at the
	// first observation in this term (their history is unknown), or tolerated because the Pod recovered within a
	// grace period or while recovery was disabled. A higher live count is a new crash.
	restarts map[types.UID]int32
	// sealed maps Pod UID -> verified HashDeletionAnnotationKey marker value written or observed for that Pod.
	sealed map[types.UID]string
	// anchors maps ServingGroup ID (gid) -> revision holding an empty parent group alive while replacing its last Role instance.
	anchors map[string]string
	// pending maps Role instance ID (rid) -> deterministic birth identity awaiting observation of its first Pod.
	pending map[string]*hashBirth
	// epoch is a monotonically increasing local sequence assigned to each newly sealed retiring epoch.
	epoch uint64
	// retiringEpochs maps unit scope key ("g:<gid>" or "r:<gid>/<rid>") -> active retiring epoch tracking marked Pod UIDs.
	retiringEpochs map[string]*hashRetiringEpoch
	// grants maps pool key ("" for root, "<gid>/<role>" for Role pool) -> serialized rollout/replacement grant.
	grants map[string]hashGrant
	// patches maps unit scope key ("g:<gid>") -> frozen layout and start time for an active ServingGroup in-place update.
	patches map[string]*hashPatchScope
	// lastClass records the root action class committed in the previous batch for fairness/ordering diagnostics.
	lastClass hashRootClass
	// nextWakeup tracks the earliest scheduled requeue timestamp to avoid redundant timer enqueues.
	nextWakeup time.Time
	// inFlight maps Pod name -> receipt of an outstanding or doubtful API write (create/mark/delete/start/finish).
	inFlight map[string]*hashReceipt
	// partitions maps pool key -> last observed partition hold state used to detect partition transitions.
	partitions map[string]hashPartitionHold
	// cleaning maps auxiliary object UID (Service or PodGroup) -> pending deletion receipt awaiting confirmation.
	cleaning map[types.UID]hashCleanupReceipt
	// tailRetry is the earliest time to retry auxiliary Service/PodGroup tail cleanup after a transient failure.
	tailRetry time.Time
	// refreshPods forces a live API Pod LIST on the next round instead of reading the informer cache.
	refreshPods bool
	// refreshReservations forces a live API read of the eviction tracker ConfigMap on the next round.
	refreshReservations bool
	// stalePods maps Pod name -> last known UID/ResourceVersion that the informer cache must catch up to.
	stalePods map[string]hashPodVersion
	// refreshHistory forces a live API ControllerRevision LIST on the next round.
	refreshHistory bool
	// batchSequence is a monotonically increasing counter incremented for each executed write batch.
	batchSequence uint64
	// refreshAux forces live API LISTs of auxiliary Services and PodGroups on the next round.
	refreshAux bool
	// fallbackGeneration records the ModelServing generation where a fallback condition was last surfaced.
	fallbackGeneration int64
}

// hashMember captures the verified single-ID Hash identity of one Pod member.
type hashMember struct {
	// gid is the 8-char ServingGroup hash ID extracted from group-name.
	// rid is the 8-char Role instance hash ID stored in role-id.
	// role is the Role name and revision is the applied ControllerRevision name.
	gid, rid, role, revision string
	// rank is the 0-based member ordinal within the Role instance (0 = entry, 1..WorkerReplicas = workers).
	rank int
	// inPlace records whether the Pod had an active in-place update annotation when last observed.
	inPlace bool
}

// hashBirth stores a deterministic identity allocated for a new ServingGroup or Role instance
// until its first Pod is observed. group and pools are populated only on a per-round proposal.
type hashBirth struct {
	// pool is the pool key ("" for root, "<gid>/<role>" for Role pool); desired is the target revision.
	pool, desired string
	// group points to the parent hashGroup when birthing a Role instance inside an existing group.
	group *hashGroup
	// pools lists bootstrap acceleration pool keys evaluated for this birth.
	pools []bootstrap.PoolKey
	// generation is the ModelServing generation under which this birth was proposed.
	generation int64
	// gid, rid, role, and revision identify the allocated ServingGroup, Role instance, Role name, and revision.
	gid, rid, role, revision string
}

// hashGroup represents one observed ServingGroup in a single reconcile round.
type hashGroup struct {
	hashUnit
	// name is the full DNS-safe group-name label value (msName-<gid> or g-<gid>); revision is the group's applied revision.
	name, revision string
	// instances lists all observed Role instances belonging to this ServingGroup.
	instances []*hashReplica
	// pools maps Role name -> per-Role capacity and rollout hashPool within this ServingGroup.
	pools map[string]*hashPool
	// current, updated, and complete summarize whether the group matches stable revision, target revision, and full readiness.
	current, updated, complete bool
	// dependencies stores roleCoordination dependency gates computed for this ServingGroup.
	dependencies hashDependencies
	// guard holds a non-nil integrity error when this group has conflicting or invalid state and must not be mutated.
	guard error
	// auxMissing is true when the ServingGroup's Volcano PodGroup is missing or drifted and needs repair.
	auxMissing bool
	// serviceMissing maps Role instance ID (rid) -> true when that instance's Headless Services are missing or drifted.
	serviceMissing map[string]bool
}

// hashReplica represents one observed Role instance within a hashGroup.
type hashReplica struct {
	hashUnit
	// role is the Role name and revision is the applied ControllerRevision name for this instance.
	role, revision string
	// ranks maps member rank (0 = entry, 1..WorkerReplicas = workers) -> observed *corev1.Pod.
	ranks map[int]*corev1.Pod
	// complete is true when all expected ranks exist, are not terminating/sealed, and are not updating.
	complete bool
	// awaitingExit is true when ranks are missing after a restart while another member is still exiting under a
	// recreating recoveryPolicy. Missing ranks are not refilled; the whole instance is recovered once the exit completes.
	awaitingExit bool
}

// hashRound holds all per-reconcile inputs, snapshots, projections, and execution state
// for a single pass of reconcileHash.
type hashRound struct {
	*ModelServingController
	// ctx carries the per-round HashRequestGuard and cancellation deadline.
	ctx context.Context
	// ms is the live ModelServing fetched at the start of this round.
	ms *api.ModelServing
	// state is the persistent process-local hashState for ms.UID.
	state *hashState
	// validation holds fatal spec errors and non-fatal per-Role rollout budget errors.
	validation utils.HashValidation
	// history provides ControllerRevision lookup and caching for ms.
	history *revisionHistory
	// target is the ControllerRevision name corresponding to the current ms.Spec.
	target string
	// roleMode is true when RolloutStrategy.Type is RoleRollingUpdate.
	roleMode bool
	// groups lists all ServingGroups observed in this round, sorted deterministically.
	groups []*hashGroup
	// pool tracks ServingGroup-level capacity, quotas, and rollout budget.
	pool hashPool
	// roles holds Role-level rollout coordination policy when roleCoordination is configured.
	roles *roleRolloutPolicy
	// workloads maps ControllerRevision name -> reconstructed historical *api.ModelServing.
	workloads map[string]*api.ModelServing
	// comparisons maps [revA, revB, roleName] -> cached role revision equality result.
	comparisons map[[3]string]bool
	// reserved reports whether a given Pod currently holds an active eviction reservation.
	reserved func(*corev1.Pod) bool
	// observed and ownerVersion capture state.dirty and state.ownerChanges at round start to detect concurrent mutations.
	observed, ownerVersion uint64
	// now is the frozen round clock; wakeup is the earliest requested requeue time for this round.
	now, wakeup time.Time
	// writes and reads count API write and read requests issued during this round against per-round caps.
	writes, reads int
	// lastRequestWrite records whether the most recent API request was a write (for budget accounting).
	lastRequestWrite bool
	// doubts lists unresolved doubtful write receipts that must be verified via live readback before new work.
	doubts []*hashReceipt
	// retry points to a single confirmed-missing write receipt eligible for immediate retry in this round.
	retry *hashReceipt
	// truncated is true when this round hit the read/write/action cap and must requeue to continue.
	truncated bool
	// blocker and detail hold the condition reason and message when progress is blocked (e.g., PendingWrite).
	blocker, detail string
	// fates maps ServingGroup ID (gid) -> classified hashFate (retained vs dispensable for scale-down).
	fates map[string]hashFate
	// candidates accumulates proposed actions collected during Phase 2 before selecting one root class to execute.
	candidates []hashCandidate
	// reused maps Role instance ID (rid) -> true for existing births reused in this round.
	reused map[string]bool
	// aux holds the auxiliary resource snapshot (Services, PodGroups, history tail) observed in this round.
	aux hashAuxiliary
}

// workload returns the historical *api.ModelServing for rev from the round cache or revisionHistory.
// Returns ErrHashBatchFull if a live API fetch is needed and the round read budget is exhausted.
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

// hashIdentity extracts and strictly validates the single-ID Hash identity labels and name on Pod p.
// Returns the populated hashMember or an error if any label, ownership, rank, or Pod name invariant fails.
func hashIdentity(ms *api.ModelServing, p *corev1.Pod) (hashMember, error) {
	l := p.Labels
	gid, ok := utils.HashGroupID(ms.Name, l[api.GroupNameLabelKey])
	rid := utils.GetRoleID(p)
	m := hashMember{gid: gid, rid: rid, role: utils.GetRoleName(p), revision: utils.ObjectRevision(p)}
	rank, err := strconv.Atoi(l[api.RankLabelKey])
	if err != nil || rank < 0 || strconv.Itoa(rank) != l[api.RankLabelKey] || p.UID == "" ||
		!ok || !utils.HasHashGroupIdentity(p, ms, m.gid) || !utils.ValidInstanceID(m.rid) || m.role == "" || m.revision == "" ||
		(rank == 0) != (l[api.EntryLabelKey] == utils.Entry) ||
		utils.HashPodName(l[api.GroupNameLabelKey], m.rid, rank) != p.Name {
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
	for uid := range r.state.restarts {
		if _, ok := members[uid]; !ok {
			delete(r.state.restarts, uid)
		}
	}
	for rid := range r.state.creating {
		if instances[rid] == nil && r.state.pending[rid] == nil {
			delete(r.state.creating, rid)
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
