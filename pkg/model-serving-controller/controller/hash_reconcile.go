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
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// WithHashProtection enables reconciliation only when admission protects
// controller-owned identity, deletion markers and status.
func WithHashProtection(enabled bool, validate func(*api.ModelServing) utils.HashValidation) Option {
	return func(c *ModelServingController) {
		if enabled {
			c.validateHash = validate
		}
	}
}

type hashReservationReader func(context.Context, kubernetes.Interface, *api.ModelServing) (func(*corev1.Pod) bool, error)

type hashReservationProjection func(*api.ModelServing, *corev1.ConfigMap, time.Time) (func(*corev1.Pod) bool, time.Time, error)

// WithEvictionTrackerCache supplies the same projection as the live
// eviction reader without importing the webhook server into the controller.
func WithEvictionTrackerCache(project hashReservationProjection) Option {
	return func(c *ModelServingController) {
		c.hashTrackerSnapshot = project
	}
}

// WithEvictionTracking enables reads of the existing eviction tracker only
// when the corresponding admission handler is running.
func WithEvictionTracking(enabled bool, read hashReservationReader) Option {
	return func(c *ModelServingController) {
		if enabled {
			c.hashReservations = read
		}
	}
}

// reconcileHash is the top-level reconciliation entry point for a Hash-identity ModelServing.
// It initializes or loads per-UID hashState, fetches the live ModelServing, validates it,
// runs a single bounded hashRound, and schedules any required wakeup. Returns a retryable error on failure.
func (c *ModelServingController) reconcileHash(ctx context.Context, cached *api.ModelServing) error {
	// Install the UID state before the read. A concurrent Delete callback
	// can then invalidate it without a later LoadOrStore reviving the UID.
	value, loaded := c.hashStates.LoadOrStore(cached.UID, &hashState{
		failures: map[types.UID]time.Time{}, losses: map[string]hashMember{}, sealed: map[types.UID]string{}, anchors: map[string]string{}, creating: map[string]bool{},
	})
	state := value.(*hashState)
	ownerVersion := state.ownerChanges.Load()
	ms, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(cached.Namespace).Get(ctx, cached.Name, metav1.GetOptions{})
	if err != nil {
		if !loaded || apierrors.IsNotFound(err) {
			c.hashStates.CompareAndDelete(cached.UID, state)
		}
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if ms.UID != cached.UID || ms.DeletionTimestamp != nil || ms.Spec.ReplicaIdentity != api.ReplicaIdentityHash || c.validateHash == nil {
		c.hashStates.CompareAndDelete(cached.UID, state)
		if c.validateHash == nil && ms.UID == cached.UID && ms.DeletionTimestamp == nil {
			c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "HashProtectionDisabled", "Hash requires the ModelServing admission webhooks")
		}
		return nil
	}
	validation := c.validateHash(ms)
	if state.ownerChanges.Load() != ownerVersion {
		return nil // the callback also enqueued the new spec or owner
	}
	r := &hashRound{ModelServingController: c, ctx: ctx, ms: ms, state: state, history: c.revisionHistory(ctx, ms), validation: validation,
		roleMode:  ms.Spec.RolloutStrategy != nil && ms.Spec.RolloutStrategy.Type == api.RoleRollingUpdate,
		roles:     &roleRolloutPolicy{enabled: roleCoordination(ms) != nil},
		workloads: map[string]*api.ModelServing{}, comparisons: map[[3]string]bool{}}
	r.now = time.Now()
	r.reads = 1 // the live root GET
	r.observed = r.state.dirty.Load()
	r.ownerVersion = ownerVersion
	r.ctx = utils.WithHashRequestGuard(ctx, utils.HashRequestGuard{Allow: r.guardRequest, Deleted: r.recordCleanup})
	defer r.scheduleNextWakeup()
	if err := r.run(); err != nil {
		if errors.Is(err, errHashWaiting) {
			return nil
		}
		// Let the queue apply its normal rate limiter. An immediate
		// continuation for a truncated batch would bypass that backoff.
		r.truncated = false
		if !apierrors.IsConflict(err) {
			c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "HashReconcileFailed", err.Error())
		}
		return err
	}
	return nil
}

func (r *hashRound) readReservations() (func(*corev1.Pod) bool, error) {
	if r.hashReservations != nil && r.ms.Spec.RolloutStrategy != nil && r.ms.Spec.RolloutStrategy.EvictionStrategy != nil {
		if !r.guardRequest(false, nil) {
			return nil, utils.ErrHashBatchFull
		}
		return r.hashReservations(r.ctx, r.kubeClientSet, r.ms)
	}
	return func(*corev1.Pod) bool { return false }, nil
}

// run is the only Hash scheduling entry point. All projections come from
// one observation. Phase 2 cannot write, and only one root class can commit.
func (r *hashRound) run() error {
	if err := r.validation.Fatal; err != nil {
		return r.publishFatal(err)
	}
	bind, err := r.inspectRevisions()
	if err != nil {
		return err
	}
	if bind {
		// Binding a new revision is the only legal proposal in this
		// observation. Do not create history from a failed snapshot, or
		// authorize Pods against a still-unbound revision name.
		if _, err := r.observeReservations(); err != nil {
			return err
		}
		if _, err := r.observePods(); err != nil {
			return err
		}
		if _, _, err := r.readAuxiliary(); err != nil {
			return err
		}
		return r.executeBatch(rootBind, []hashCandidate{{class: rootBind, op: bindRevision}})
	}
	if err := r.project(); err != nil {
		return err
	}
	r.fates = r.classifyFates()
	if err := r.collectCandidates(); err != nil {
		return err
	}
	if len(r.doubts) > 0 {
		return r.reconcileDoubts()
	}
	// A failed birth may no longer have a deficit or a retained parent.
	// Drop its claim so that any unreferenced Service or PG can be reaped.
	for id := range r.state.pending {
		if !r.reused[id] {
			delete(r.state.pending, id)
			r.truncated = true
		}
	}
	// A completed independent component has a new rollback baseline.
	// Commit it before a sibling can fail or begin another rollout. The
	// owner's RV conditions this status write, then planning starts over.
	status := r.ms.DeepCopy()
	if r.roleMode && len(r.groups) == r.pool.n && r.pool.n > 0 {
		r.promoteComponents(&status.Status)
		if !maps.Equal(status.Status.RoleCurrentRevisions, r.ms.Status.RoleCurrentRevisions) {
			if err := r.stillCurrent(); err != nil {
				return err
			}
			return r.publish(status, r.chooseRootClass() == rootBind)
		}
	}
	class, plan, err := r.selectBatch()
	if err != nil {
		return err
	}
	err = r.executeBatch(class, plan)
	if errors.Is(err, errHashWaiting) {
		return err
	}
	if err != nil {
		// A rejected repair confirms the observed deficit. A failed read
		// cannot certify this snapshot, even after a prior write.
		if class == rootRepair && r.lastRequestWrite && rejectedHashWrite(err) {
			return errors.Join(err, r.publish(status, true))
		}
		return err
	}
	return r.publish(status, class == rootBind)
}

func (r *hashRound) project() error {
	var err error
	r.reserved, err = r.observeReservations()
	if err != nil {
		return err
	}
	if err := r.groupPool(); err != nil {
		return err
	}
	if err := r.observe(); err != nil {
		return err
	}
	for _, g := range r.groups {
		if r.pool.n == 0 {
			// Clearing the verified owner does not need an obsolete template.
			r.projectUnit(groupScope(g.id), "group", &g.hashUnit, unitSignals{down: true})
		} else if g.guard == nil {
			if err := r.evaluateGroup(g); err != nil {
				return err
			}
		}
		if g.guard != nil {
			g.state = unitGuard
			g.protected = true
		}
	}
	if err := r.observeAuxiliary(); err != nil {
		return err
	}
	for _, g := range r.groups {
		if g.auxMissing || len(g.serviceMissing) > 0 {
			g.ready = false
			g.complete = false
		}
		r.pool.add(&g.hashUnit)
	}
	r.trackPartitions()
	r.projectPatches()
	// A disappearing parent has no child collectPool call to release G.
	if len(r.state.grants) > 0 {
		live := map[string]bool{"groups": true}
		for _, g := range r.groups {
			if g.leaving || r.pool.n == 0 {
				continue
			}
			for name := range g.pools {
				live[poolKey(g, name)] = true
			}
		}
		maps.DeleteFunc(r.state.grants, func(key string, grant hashGrant) bool {
			return !live[key] || grant.generation != r.ms.Generation
		})
	}
	return nil
}

// hashPartitionHold records a pool that keeps more active units than desired
// while its partition retains both versions, such as a surge-backed shrink that
// waits for Ready capacity. trackPartitions compares the next observation with
// it. When the partition has since moved to an endpoint (0 or n) and the pool has
// the same size and revisions and no additional active unit, the hold is released
// and the surplus is retired without counting as rollout surge.
type hashPartitionHold struct {
	// stable and target are the pool's revisions when the hold was recorded.
	stable, target string
	// n is the desired replica count and active the number of non-leaving units at that time.
	n, active int
}

func (p *hashPool) shrinkDetail(key string) string {
	// Every group of a Role shares one partition. Report that common
	// scope so a new leader can release all equivalent held pools.
	if _, role, ok := strings.Cut(key, "/"); ok {
		key = "Role " + role
	}
	return fmt.Sprintf("waiting for enough Ready capacity to shrink %s from %d to %d", key, p.active, p.n)
}

func (p *hashPool) waitingForShrink() bool {
	return p.active > p.n && p.partition > 0 && p.partition < p.n && p.unavailable == 0 && p.ready < p.n &&
		p.counts[hashStable] >= p.partition && p.counts[hashTarget] >= p.n-p.partition &&
		p.scaleDown() == 0 && len(p.directVictims()) == 0
}

// The partition can change during leader election. Recognize only the
// immediately preceding wait for this same pool, size and history. Match
// the entire diagnostic suffix without extracting any values from it.
// All victims and their health/dependency checks still come from live Pods.
func (r *hashRound) previousShrink(key string, p *hashPool) bool {
	if r.state.partitions != nil || r.ms == nil || !p.distinct || p.unavailable != 0 || p.surge <= 0 ||
		p.ready >= p.n || p.counts[hashStable] == 0 || p.counts[hashTarget] == 0 {
		return false
	}
	s := &r.ms.Status
	if s.ObservedGeneration+1 != r.ms.Generation || s.UpdateRevision != r.target {
		return false
	}
	wait := meta.FindStatusCondition(s.Conditions, string(api.ModelServingUpdateInProgress))
	return wait != nil && wait.Status == metav1.ConditionTrue && wait.ObservedGeneration == s.ObservedGeneration &&
		wait.Reason == "WaitingForReady" && strings.HasSuffix(wait.Message, ". "+p.shrinkDetail(key))
}

func (r *hashRound) trackPartitions() {
	now := map[string]hashPartitionHold{}
	note := func(key string, p *hashPool) {
		// A simultaneous resize and rollout (aabb -> aabbb) is an ordinary
		// surge and must still satisfy the availability floor.
		if p.active <= p.n || p.n == 0 {
			return
		}
		if p.partition == 0 || p.partition == p.n {
			old, ok := r.state.partitions[key]
			p.released = ok && old.n == p.n && old.active >= p.active && old.stable == p.stable && old.target == p.target || r.previousShrink(key, p)
		}
		if p.released || p.waitingForShrink() {
			now[key] = hashPartitionHold{stable: p.stable, target: p.target, n: p.n, active: p.active}
		}
	}
	note("groups", &r.pool)
	for _, g := range r.groups {
		for name, p := range g.pools {
			note(poolKey(g, name), p)
		}
	}
	r.state.partitions = now
}

func (r *hashRound) publishFatal(problem error) error {
	copy := r.ms.DeepCopy()
	copy.Status.ObservedGeneration = copy.Generation
	for _, kind := range []api.ModelServingConditionType{api.ModelServingAvailable, api.ModelServingProgressing, api.ModelServingUpdateInProgress} {
		status := metav1.ConditionFalse
		if kind == api.ModelServingProgressing {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&copy.Status.Conditions, metav1.Condition{Type: string(kind), Status: status, Reason: "InvalidHashSpec", Message: problem.Error(), ObservedGeneration: copy.Generation})
	}
	if !reflect.DeepEqual(copy.Status, r.ms.Status) {
		r.emitRoleStatusEvent(copy, corev1.EventTypeWarning, "InvalidHashSpec", problem.Error())
	}
	return r.writeStatus(copy)
}

// publish writes the status projected from this observation. unsettled means
// the observation cannot certify completion: a revision is still being bound
// or a repair was rejected. Cleanup of orphan Services and PodGroups does not
// hold back availability or promotion: an object kept by a foreign finalizer
// would otherwise pin the previous stable revision indefinitely.
func (r *hashRound) publish(copy *api.ModelServing, unsettled bool) error {
	pending := unsettled || r.aux.pending()
	s := &copy.Status
	r.history.copyCollisionCount(copy)
	if r.ms.Status.ObservedGeneration != r.ms.Generation {
		for _, warning := range r.validation.Warnings {
			r.emitRoleStatusEvent(copy, corev1.EventTypeNormal, "RolloutLimitClamped", warning)
		}
	}
	s.LabelSelector = labels.Set{api.ModelServingNameLabelKey: copy.Name, api.ScaleRepresentativeLabelKey: string(copy.UID), api.EntryLabelKey: "true"}.String()
	s.ObservedGeneration = copy.Generation
	s.Replicas, s.CurrentReplicas, s.UpdatedReplicas, s.AvailableReplicas = 0, 0, 0, 0
	s.UnschedulableReplicas, s.UnschedulableSince = 0, nil
	s.UpdateRevision = r.target
	exact := !unsettled && r.pool.exact() && r.pool.ready == r.pool.n
	partitioned := r.pool.partition > 0
	changing := r.pool.updatingStatus()
	shrinking := len(r.pool.units) > r.pool.n || int(r.ms.Status.Replicas) > r.pool.n
	if old := meta.FindStatusCondition(r.ms.Status.Conditions, string(api.ModelServingAvailable)); old != nil {
		shrinking = shrinking || pending && old.Status == metav1.ConditionTrue && old.Reason == "ScalingDown" && old.ObservedGeneration == copy.Generation
	}
	for _, g := range r.groups {
		if len(g.pods) > 0 {
			s.Replicas++
		}
		ready, complete := r.confirmedGroup(g)
		if complete && g.current {
			s.CurrentReplicas++
		}
		if complete && g.updated {
			s.UpdatedReplicas++
		}
		if ready {
			s.AvailableReplicas++
		} else if since, blocked := unschedulableSince(g.pods); blocked && !g.leaving {
			s.UnschedulableReplicas++
			if since != nil && (s.UnschedulableSince == nil || since.Before(s.UnschedulableSince)) {
				s.UnschedulableSince = since
			}
		}
		for _, p := range g.pools {
			exact = exact && p.exact() && p.ready == p.n
			partitioned = partitioned || p.partition > 0
			changing = changing || p.updatingStatus()
		}
		exact = exact && complete
	}
	promote := exact && r.pool.n > 0 && int(s.UpdatedReplicas) == r.pool.n
	if promote {
		s.CurrentRevision, s.CurrentReplicas, s.RoleCurrentRevisions = r.target, s.UpdatedReplicas, nil
	}
	phase, reason := api.ModelServingProgressing, "GroupProgressing"
	switch {
	case exact && r.pool.n == 0:
		phase, reason = api.ModelServingAvailable, "ScaledToZero"
	case exact && partitioned:
		phase, reason = api.ModelServingAvailable, "PartitionReached"
	case exact:
		phase, reason = api.ModelServingAvailable, "AllGroupsReady"
	case r.blocker != "":
		reason = r.blocker
		if changing {
			phase = api.ModelServingUpdateInProgress
		}
	case r.pool.n > 0 && r.pool.ready >= r.pool.n && !changing && s.CurrentRevision == r.target && shrinking:
		phase, reason = api.ModelServingAvailable, "ScalingDown"
	case r.pool.n > 0 && changing:
		phase, reason = api.ModelServingUpdateInProgress, "GroupsUpdating"
	case pending:
		reason = "CleanupPending"
	}
	for _, kind := range []api.ModelServingConditionType{api.ModelServingAvailable, api.ModelServingProgressing, api.ModelServingUpdateInProgress} {
		condition := metav1.Condition{Type: string(kind), Status: metav1.ConditionFalse, Reason: reason, ObservedGeneration: copy.Generation,
			Message: fmt.Sprintf("Ready groups %d/%d, updated groups %d", s.AvailableReplicas, r.pool.n, s.UpdatedReplicas)}
		if r.detail != "" && reason == r.blocker {
			condition.Message += ". " + r.detail
		}
		if phase == kind {
			condition.Status = metav1.ConditionTrue
		} else if kind == api.ModelServingUpdateInProgress && reason == "AllGroupsReady" {
			condition.Reason = "RolloutComplete"
		}
		meta.SetStatusCondition(&s.Conditions, condition)
	}
	if exact {
		r.roles.blocker = nil
		r.roles.inProgress = false
	} else if r.roles.enabled && slices.ContainsFunc(r.candidates, func(a hashCandidate) bool {
		return a.parent != nil && isCoordinatedRole(r.ms, a.role) &&
			(a.op == createReplica || a.op == startImages || a.op == retireUnit)
	}) {
		// A blocked direction must not mask legal progress in another.
		r.roles.blocker = nil
		r.roles.inProgress = true
	}
	r.roles.setCondition(copy)
	if r.blocker != "" && !exact {
		old := meta.FindStatusCondition(r.ms.Status.Conditions, string(phase))
		if old == nil || old.Reason != r.blocker || old.ObservedGeneration != copy.Generation {
			r.emitRoleStatusEvent(copy, corev1.EventTypeWarning, r.blocker, r.detail)
		}
	}
	return r.writeStatus(copy)
}

func (r *hashRound) writeStatus(copy *api.ModelServing) error {
	if r.state.dirty.Load() != r.observed || r.state.ownerChanges.Load() != r.ownerVersion {
		r.truncated = true
		return nil
	}
	if reflect.DeepEqual(r.ms.Status, copy.Status) {
		return nil
	}
	_, err := r.modelServingClient.WorkloadV1alpha1().ModelServings(copy.Namespace).UpdateStatus(r.ctx, copy, metav1.UpdateOptions{})
	if err == nil && (copy.Status.CurrentRevision != r.ms.Status.CurrentRevision || copy.Status.UpdateRevision != r.ms.Status.UpdateRevision ||
		copy.Status.ObservedGeneration != r.ms.Status.ObservedGeneration || !maps.Equal(copy.Status.RoleCurrentRevisions, r.ms.Status.RoleCurrentRevisions)) {
		r.truncated = true // MS status-only changes do not wake the root.
	}
	return err
}

func (r *hashRound) cleanupHistory(ms *api.ModelServing) error {
	// The target may not be in status yet. Do not release its history.
	refs := append(slices.Collect(maps.Values(ms.Status.RoleCurrentRevisions)), r.target)
	refs = slices.AppendSeq(refs, maps.Keys(r.aux.references))
	return utils.CleanupOldControllerRevisions(r.ctx, r.kubeClientSet, ms, refs...)
}
