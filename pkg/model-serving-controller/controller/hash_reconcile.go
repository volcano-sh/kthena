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
	"reflect"
	"slices"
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
func WithHashProtection(enabled bool, validate func(*api.ModelServing) error) Option {
	return func(c *ModelServingController) {
		if enabled {
			c.validateHash = validate
		}
	}
}

type hashReservationReader func(context.Context, kubernetes.Interface, *api.ModelServing) (func(*corev1.Pod) bool, error)

// WithEvictionTracking enables reads of the existing eviction tracker only
// when the corresponding admission handler is running.
func WithEvictionTracking(enabled bool, read hashReservationReader) Option {
	return func(c *ModelServingController) {
		if enabled {
			c.hashReservations = read
		}
	}
}

func (c *ModelServingController) reconcileHash(ctx context.Context, cached *api.ModelServing) error {
	ms, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(cached.Namespace).Get(ctx, cached.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if ms.UID != cached.UID || ms.DeletionTimestamp != nil {
		return nil
	}
	if c.validateHash == nil {
		c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "HashProtectionDisabled", "Hash requires the ModelServing admission webhooks")
		return nil
	}
	if err := c.validateHash(ms); err != nil {
		c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "InvalidHashSpec", err.Error())
		return err
	}
	value, _ := c.hashStates.LoadOrStore(ms.UID, &hashState{
		failures: map[types.UID]time.Time{}, losses: map[string]hashMember{}, sealed: map[types.UID]string{}, anchors: map[string]string{},
	})
	r := &hashRound{ModelServingController: c, ctx: ctx, ms: ms, state: value.(*hashState), history: c.revisionHistory(ctx, ms),
		roleMode:  ms.Spec.RolloutStrategy != nil && ms.Spec.RolloutStrategy.Type == api.RoleRollingUpdate,
		roles:     &roleRolloutPolicy{enabled: roleCoordination(ms) != nil},
		workloads: map[string]*api.ModelServing{}, comparisons: map[[3]string]bool{}}
	r.reserved, err = r.readReservations()
	if err != nil {
		return err
	}
	if err := r.run(); err != nil {
		if !apierrors.IsConflict(err) {
			c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "HashReconcileFailed", err.Error())
		}
		return err
	}
	return nil
}

func (r *hashRound) readReservations() (func(*corev1.Pod) bool, error) {
	if r.hashReservations != nil && r.ms.Spec.RolloutStrategy != nil && r.ms.Spec.RolloutStrategy.EvictionStrategy != nil {
		return r.hashReservations(r.ctx, r.kubeClientSet, r.ms)
	}
	return func(*corev1.Pod) bool { return false }, nil
}

func (r *hashRound) run() error {
	var err error
	r.target, err = r.history.desiredRevision(r.ctx)
	if err != nil {
		return err
	}
	r.workloads[r.target] = r.ms
	if err := r.groupPool(); err != nil {
		return err
	}
	if err := r.observe(); err != nil {
		return err
	}
	if acted, err := r.finishExits(); err != nil || acted {
		r.requeue()
		return err
	}
	if err := r.runModelServingSyncPlugins(r.ctx, r.ms); err != nil {
		return err
	}
	for _, g := range r.groups {
		if r.pool.n == 0 {
			// An explicit clear requires the verified owner and identity,
			// but never needs to render a missing historical template.
			g.leaving = true
			for _, pod := range g.pods {
				if pod.DeletionTimestamp == nil {
					g.leaving = false
					break
				}
			}
		} else if err := r.evaluateGroup(g); err != nil {
			return err
		}
		r.pool.add(&g.hashUnit)
	}
	pending, err := r.cleanup()
	if err != nil {
		return err
	}
	// Keep /scale correct across first admission, scale-to-zero and the
	// replacement of the old representative. Never change a Pod's identity.
	for _, g := range r.groups {
		if changed, err := r.representative(g); changed || err != nil {
			r.requeue()
			return err
		}
	}
	// A complete Pod set cannot prove that the required Service and
	// PodGroup still belong to it. Verify them before promoting history.
	for _, g := range r.groups {
		if g.complete && !g.leaving {
			if _, err := r.ensureExisting(g); err != nil {
				g.complete, g.ready = false, false
				if statusErr := r.publish(true); statusErr != nil {
					return statusErr
				}
				return err
			}
		}
	}
	if err := r.publish(pending); err != nil {
		return err
	}
	// Orphaned auxiliary objects block promotion, not independent repairs
	// or scaling. Their identities are never reused for a new birth.
	return r.advance()
}

func (r *hashRound) ensureExisting(g *hashGroup) (bool, error) {
	if err := r.ensureGroup(g); err != nil {
		return false, err
	}
	for _, x := range g.instances {
		if !x.leaving {
			if changed, err := r.ensureMembers(g, x); changed || err != nil {
				return changed, err
			}
		}
	}
	return false, nil
}

// Plan against a single snapshot. A write invalidates the snapshot and
// returns to the parent queue, including when the API response was lost.
func (r *hashRound) advance() error {
	root := r.pool.next(r.updatesInPlace(r.ms))
	updating := slices.ContainsFunc(r.groups, func(g *hashGroup) bool { return g.updating })
	if root.retire != nil && r.pool.active > r.pool.n && !updating {
		r.requeue()
		return r.retire(nil, root.retire)
	}
	if r.pool.n == 0 {
		return nil
	}
	// Explicit Role removal wins over repair and an unfinished image
	// update, even when another Role keeps the parent group alive.
	for _, g := range r.groups {
		if !g.leaving {
			for _, x := range g.instances {
				if g.pools[x.role].n == 0 && !x.leaving {
					r.requeue()
					return r.retire(g, &x.hashUnit)
				}
			}
		}
	}
	if acted, err := r.recoverMembers(); acted || err != nil {
		r.requeue()
		return err
	}
	for _, g := range r.groups {
		if g.leaving || g.complete {
			continue
		}
		if changed, err := r.ensureExisting(g); changed || err != nil {
			r.requeue()
			return err
		}
	}
	// Finish explicit Role scaling before spending another rollout slot.
	for _, scale := range []bool{true, false} {
		// Finish admitted groups before trying to admit another seed.
		// A blocked cold start must not starve its own source.
		if !scale && !updating && root.create != "" && r.pool.active < r.pool.n {
			r.requeue()
			return r.birth(nil, "", root.create)
		}
		for _, g := range r.groups {
			if g.leaving || g.updating {
				continue
			}
			for _, role := range slices.Sorted(maps.Keys(g.pools)) {
				p := g.pools[role]
				if (p.active != p.n) != scale {
					continue
				}
				action := p.next(r.updatesInPlace(r.ms))
				if action.create != "" || action.retire != nil {
					r.requeue()
					return r.execute(g, role, action)
				}
			}
		}
	}
	if updating {
		return nil
	}
	if root.create != "" || root.retire != nil {
		r.requeue()
		return r.execute(nil, "", root)
	}
	return nil
}

func (r *hashRound) execute(g *hashGroup, role string, a hashAction) error {
	if a.retire == nil {
		return r.birth(g, role, a.create)
	}
	if a.create != "" {
		if started, err := r.patchImages(a.retire.pods, a.create, role); err != nil || started {
			return err
		}
		r.emitRoleStatusEvent(r.ms, corev1.EventTypeNormal, "InPlaceUpdateFallback", "Recreating "+a.retire.id+" because the change cannot be applied in place")
		pool := &r.pool
		if g != nil {
			pool = g.pools[role]
		}
		// Recreate can use a spare slot to keep the old unit available.
		a = pool.next(false)
		if a.create != "" {
			return r.birth(g, role, a.create)
		}
		if a.retire == nil {
			return nil
		}
	}
	return r.retire(g, a.retire)
}

func (r *hashRound) publish(pending bool) error {
	copy := r.ms.DeepCopy()
	s := &copy.Status
	r.history.copyCollisionCount(copy)
	s.LabelSelector = labels.Set{api.ModelServingNameLabelKey: copy.Name, api.ScaleRepresentativeLabelKey: string(copy.UID), api.EntryLabelKey: "true"}.String()
	s.ObservedGeneration = copy.Generation
	s.Replicas, s.CurrentReplicas, s.UpdatedReplicas, s.AvailableReplicas = 0, 0, 0, 0
	s.UnschedulableReplicas, s.UnschedulableSince = 0, nil
	s.UpdateRevision = r.target
	exact := !pending && r.pool.exact() && r.pool.ready == r.pool.n
	partitioned := r.pool.partition > 0
	changing := r.pool.versionWork()
	for _, g := range r.groups {
		if len(g.pods) > 0 {
			s.Replicas++
		}
		if g.complete && g.current {
			s.CurrentReplicas++
		}
		if g.complete && g.updated {
			s.UpdatedReplicas++
		}
		if g.ready {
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
			changing = changing || p.versionWork()
		}
		exact = exact && g.complete
	}
	promote := exact && r.pool.n > 0 && int(s.UpdatedReplicas) == r.pool.n
	// A dormant Role has no running instance proving that its new
	// template works. Do not promote it on the strength of its siblings.
	if promote && (s.CurrentRevision != "" || r.roleMode) {
		for _, role := range copy.Spec.Template.Roles {
			if roleReplicas(role) != 0 {
				continue
			}
			stable := s.RoleCurrentRevisions[role.Name]
			if stable == "" {
				stable = s.CurrentRevision
			}
			same, err := r.matches(stable, r.target, role.Name)
			if err != nil {
				return err
			}
			promote = promote && same
		}
	}
	if promote {
		s.CurrentRevision, s.CurrentReplicas, s.RoleCurrentRevisions = r.target, s.UpdatedReplicas, nil
	} else if !pending && r.roleMode && len(r.groups) == r.pool.n && r.pool.n > 0 {
		for _, role := range copy.Spec.Template.Roles {
			if roleReplicas(role) == 0 {
				continue
			}
			full := true
			for _, g := range r.groups {
				p := g.pools[role.Name]
				full = full && !g.leaving && p.exact() && p.ready == p.n && p.counts[hashTarget] == p.n
			}
			if full && s.CurrentRevision != r.target {
				if s.RoleCurrentRevisions == nil {
					s.RoleCurrentRevisions = map[string]string{}
				}
				s.RoleCurrentRevisions[role.Name] = r.target
			} else if full {
				delete(s.RoleCurrentRevisions, role.Name)
			}
		}
	}
	phase, reason := api.ModelServingProgressing, "Reconciling"
	switch {
	case exact && r.pool.n == 0:
		phase, reason = api.ModelServingAvailable, "ScaledToZero"
	case exact && partitioned:
		phase, reason = api.ModelServingAvailable, "PartitionReached"
	case exact:
		phase, reason = api.ModelServingAvailable, "AllGroupsReady"
	case r.pool.n > 0 && (changing || s.CurrentRevision != "" && s.CurrentRevision != r.target):
		phase, reason = api.ModelServingUpdateInProgress, "RollingUpdate"
	case pending:
		reason = "CleanupPending"
	}
	for _, kind := range []api.ModelServingConditionType{api.ModelServingAvailable, api.ModelServingProgressing, api.ModelServingUpdateInProgress} {
		condition := metav1.Condition{Type: string(kind), Status: metav1.ConditionFalse, Reason: reason, ObservedGeneration: copy.Generation,
			Message: fmt.Sprintf("Ready groups %d/%d, updated groups %d", s.AvailableReplicas, r.pool.n, s.UpdatedReplicas)}
		if phase == kind {
			condition.Status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&s.Conditions, condition)
	}
	if exact {
		r.roles.blocker = nil
		r.roles.inProgress = false
	}
	r.roles.setCondition(copy)
	if !exact {
		r.enqueueModelServingAfter(r.ms, 3*time.Second)
	}
	if reflect.DeepEqual(r.ms.Status, *s) {
		if exact {
			return r.cleanupHistory(r.ms)
		}
		return nil
	}
	updated, err := r.modelServingClient.WorkloadV1alpha1().ModelServings(copy.Namespace).UpdateStatus(r.ctx, copy, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	if exact {
		return r.cleanupHistory(updated)
	}
	return nil
}

func (r *hashRound) cleanupHistory(ms *api.ModelServing) error {
	return utils.CleanupOldControllerRevisions(r.ctx, r.kubeClientSet, ms, slices.Collect(maps.Values(ms.Status.RoleCurrentRevisions))...)
}
