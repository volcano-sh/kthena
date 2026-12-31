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
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

type patchRule uint8

const (
	patchNone patchRule = iota
	patchInspect
	patchFinish
	patchExitObsolete
	patchHoldObsolete
	patchFault
	patchPatchNext
	patchOverdue
	patchPending
)

// hashPatchScope freezes the observed Role counts and start time of a ServingGroup in-place update.
// A scope only exists while an unfinished annotation proves the commitment.
// Revision data deliberately excludes replica counts. Freeze observed demand
// at the first patch instead of rereading a later scaling request.
type hashPatchScope struct {
	// revision is the destination ControllerRevision name of the in-place update.
	revision string
	// counts maps Role name -> frozen Role instance count observed when the group patch started.
	counts map[string]int
	// started is the earliest in-place update start timestamp observed across the group's Pods.
	started time.Time
}

// hashPatch holds the projected in-place update decision for one hashGroup or hashReplica in this round.
type hashPatch struct {
	// rule is the selected patchRule action (e.g., patchFinish, patchPatchNext, patchFault, patchExitObsolete).
	rule patchRule
	// revision is the destination revision; role is the Role name when scoped to a single Role instance.
	revision, role string
	// started is the in-place update start timestamp used for progress-deadline evaluation.
	started time.Time
	// fault points to a failed member replica requiring recovery; missing points to an incomplete replica needing refill.
	fault, missing *hashReplica
	// missingRole names a Role whose entire instance was lost during a group patch and must be recreated at revision.
	missingRole string
}

// hashPatchContext summarizes the boolean predicates used by evaluatePatch to pick a patchRule.
// Only unpatched original ranks and a proven hole in the frozen layout can
// request continuation. A Pending replacement carries no original deadline.
type hashPatchContext struct {
	// inFlight: write receipt pending; ready: all patched Pods completed; clearOrParentExit: parent exiting/cleared; bDesired: destination revision still desired.
	inFlight, ready, clearOrParentExit, bDesired bool
	// gateA/gateB: disruption gates for abandoning obsolete patch; faultDue: member faulted; recoveryEnabled: recoveryPolicy active;
	// unpatchedOrig: original Pod still awaits image patch; deadlineExpired: progressDeadlineSeconds elapsed.
	gateA, gateB, faultDue, recoveryEnabled, unpatchedOrig, deadlineExpired bool
}

// evaluatePatch maps a hashPatchContext to the deterministic patchRule action for this round.
func evaluatePatch(c hashPatchContext) patchRule {
	switch {
	case c.inFlight:
		return patchInspect
	case c.ready:
		return patchFinish
	case c.clearOrParentExit || !c.bDesired && (c.gateA || c.gateB):
		return patchExitObsolete
	case !c.bDesired:
		return patchHoldObsolete
	case c.faultDue && c.recoveryEnabled:
		return patchFault
	case c.unpatchedOrig:
		return patchPatchNext
	case c.deadlineExpired:
		return patchOverdue
	default:
		return patchPending
	}
}

func (r *hashRound) freezePatchLayout(g *hashGroup) {
	if r.state.patches == nil {
		r.state.patches = make(map[string]*hashPatchScope)
	}
	key := groupScope(g.id)
	scope := r.state.patches[key]
	if scope == nil || scope.revision != g.revision {
		scope = &hashPatchScope{revision: g.revision, counts: map[string]int{}}
		known := map[string]bool{}
		for _, x := range g.instances {
			scope.counts[x.role]++
			known[x.id] = true
		}
		for rid, m := range r.state.losses {
			if m.gid == g.id && !known[rid] {
				scope.counts[m.role]++
			}
		}
		r.state.patches[key] = scope
	}
	for role, p := range g.pools {
		p.n = scope.counts[role]
	}
}

func (r *hashRound) projectPatches() {
	active := map[string]bool{}
	for _, g := range r.groups {
		if g.guard != nil || g.leaving {
			continue
		}
		if g.state == unitPatch {
			active[groupScope(g.id)] = true
			r.projectPatch(g, nil, &r.pool)
		} else if r.roleMode {
			for _, x := range g.instances {
				if x.state == unitPatch {
					r.projectPatch(g, x, g.pools[x.role])
				}
			}
		}
	}
	for key := range r.state.patches {
		if !active[key] {
			delete(r.state.patches, key)
		}
	}
}

func (r *hashRound) projectPatch(g *hashGroup, x *hashReplica, pool *hashPool) {
	u, members, patch := &g.hashUnit, g.instances, &hashPatch{revision: g.revision}
	if x != nil {
		u, members, patch.revision, patch.role = &x.hashUnit, []*hashReplica{x}, x.revision, x.role
	} else if scope := r.state.patches[groupScope(g.id)]; scope != nil {
		patch.started = scope.started
	}
	for _, pod := range u.pods {
		if state := inplace.StateOf(pod); state.InProgress() && (patch.started.IsZero() || state.StartedAt.Time.Before(patch.started)) {
			patch.started = state.StartedAt.Time
		}
	}
	if x == nil {
		if scope := r.state.patches[groupScope(g.id)]; scope != nil {
			scope.started = patch.started
		}
	}
	deadline, _ := inPlaceDeadline(r.ms, patch.started)
	expires := patch.started.Add(deadline)
	expired := !r.now.Before(expires)
	r.wakeAt(expires)
	ctx := hashPatchContext{
		ready: len(members) > 0, bDesired: pool.counts[u.version] <= pool.quota(u.version),
		clearOrParentExit: pool.n == 0, recoveryEnabled: !recoveryDisabled(r.ms), deadlineExpired: expired,
		gateA: pool.ready >= pool.n,
		gateB: (expired || inplace.UpdateMethodOf(r.ms) == api.RecreateUpdateMethod) && pool.independentExit(u),
	}
	if x == nil {
		for _, name := range slices.Sorted(maps.Keys(g.pools)) {
			p := g.pools[name]
			if len(p.units) < p.n {
				patch.missingRole = name
				ctx.ready = false
				ctx.unpatchedOrig = true
				break
			}
		}
	}
	for _, member := range members {
		if member.leaving || member.state == unitMarked {
			ctx.inFlight = true
		}
		if member.fault {
			patch.fault = member
		}
		if len(member.ranks) == 0 || !member.complete && len(member.ranks) < r.requiredRanks(member) {
			patch.missing = member
			ctx.ready = false
			ctx.unpatchedOrig = true
		}
		for _, p := range member.pods {
			if p.DeletionTimestamp != nil || r.state.sealed[p.UID] != "" {
				ctx.inFlight = true
			}
			if s := inplace.StateOf(p); s.InProgress() {
				if !podFinished(r.ms, s, p) {
					ctx.ready = false
					// Like a failed Pod, an overdue update gets the restart
					// grace period, counted from the progress deadline.
					if expired && r.graceElapsed(expires) {
						patch.fault = member
					}
				}
			} else if utils.ObjectRevision(p) != patch.revision {
				ctx.unpatchedOrig = true
				ctx.ready = false
				// A patch that keeps failing must not leave the unit half
				// updated forever. The original Pod is healthy, so there
				// is no recovery to wait for.
				if expired {
					patch.fault = member
				}
			} else if !utils.IsPodRunningAndReady(p) {
				ctx.ready = false
			}
		}
	}
	ctx.faultDue = patch.fault != nil || x == nil && g.fault && r.ms.Spec.RecoveryPolicy == api.ServingGroupRecreate
	patch.rule = evaluatePatch(ctx)
	u.patch = patch
	if patch.rule == patchHoldObsolete && expired {
		// Multiple I[B] commitments cannot lend one another exit
		// credit, even after a shrink. Expose this conservative wait.
		r.block("InPlaceRecoveryBlocked", fmt.Sprintf("%s waiting for independent exit capacity at revision %s", u.id, patch.revision))
	}
	if patch.rule == patchOverdue {
		for _, pod := range u.pods {
			s := inplace.StateOf(pod)
			if (s.InProgress() && !podFinished(r.ms, s, pod)) || !utils.IsPodRunningAndReady(pod) {
				r.block("InPlaceRecoveryBlocked", fmt.Sprintf("Unit %s at revision %s since %s needs Pod %s to run its target image and become Ready", u.id, patch.revision, patch.started.UTC().Format(time.RFC3339), pod.Name))
				break
			}
		}
	}
}

func (r *hashRound) requiredRanks(x *hashReplica) int {
	w := r.workloads[x.revision]
	if w != nil {
		for _, role := range w.Spec.Template.Roles {
			if role.Name == x.role {
				return int(role.WorkerReplicas) + 1
			}
		}
	}
	return 1
}

// Reclassify just this obsolete commitment as an unavailable replica. Its
// credit cannot be borrowed by another candidate in the same batch.
func (p *hashPool) independentExit(u *hashUnit) bool {
	if u.protected || u.reserved || p.rollErr != nil || p.counts[u.version] <= p.quota(u.version) {
		return false
	}
	if p.active <= p.n && p.deficit() == "" {
		return false
	}
	// Substitute exactly this I as W. Another in-place commitment
	// cannot be used to satisfy this version's retained quota.
	s := p.clone()
	i := slices.Index(s.units, u)
	if i < 0 {
		return false
	}
	candidate := *u
	candidate.state, candidate.updating, candidate.patch = unitUnready, false, nil
	s.units[i] = &candidate
	excess, credit := s.exitCapacity()
	return excess[u.version] > 0 && credit > 0
}

// graceElapsed reports whether restartGracePeriodSeconds has passed since the
// given instant, and schedules a wakeup for that moment otherwise.
func (r *hashRound) graceElapsed(since time.Time) bool {
	grace := r.ms.Spec.Template.RestartGracePeriodSeconds
	if grace == nil || *grace <= 0 {
		return true
	}
	expires := since.Add(time.Duration(*grace) * time.Second)
	r.wakeAt(expires)
	return !r.now.Before(expires)
}

// unexpectedRestarts counts the container restarts of a Pod that an in-place
// update does not explain.
func unexpectedRestarts(state *inplace.State, p *corev1.Pod) int32 {
	var n int32
	for _, status := range p.Status.InitContainerStatuses {
		n += status.RestartCount
	}
	for _, status := range p.Status.ContainerStatuses {
		expected := int32(0)
		if state != nil {
			expected = state.Expected[status.Name]
		}
		n += max(0, status.RestartCount-expected)
	}
	return n
}

// failed reports whether a Pod must be recovered according to recoveryPolicy.
// A reconcile only sees the latest state, so a container that crashed and
// became Ready again before this round would otherwise go unnoticed. Without
// a grace period such a crash still recovers its unit, as it does for an Index
// workload; restarts tolerated earlier are not recovered again.
func (r *hashRound) failed(p *corev1.Pod) bool {
	state := inplace.StateOf(p)
	restarts := unexpectedRestarts(state, p)
	accepted, seen := r.state.restarts[p.UID]
	if !seen {
		accepted = restarts
	}
	if r.state.restarts == nil {
		r.state.restarts = map[types.UID]int32{}
	}
	r.state.restarts[p.UID] = accepted
	healthy := func() bool {
		r.state.restarts[p.UID] = restarts
		delete(r.state.failures, p.UID)
		return false
	}
	if p.DeletionTimestamp != nil || recoveryDisabled(r.ms) {
		return healthy()
	}
	grace := r.ms.Spec.Template.RestartGracePeriodSeconds
	immediate := grace == nil || *grace <= 0
	crashed := state.UnexpectedRestart(p)
	if immediate && crashed && restarts > accepted {
		return true
	}
	if !state.InProgress() && utils.IsPodRunningAndReady(p) {
		return healthy()
	}
	if !utils.IsPodFailed(p) && !crashed {
		return healthy()
	}
	if immediate {
		return true
	}
	since, ok := r.state.failures[p.UID]
	if !ok {
		since = r.now
		r.state.failures[p.UID] = since
	}
	expires := since.Add(time.Duration(*grace) * time.Second)
	r.wakeAt(expires)
	return !r.now.Before(expires)
}

func (r *hashRound) imagePatches(pods []*corev1.Pod, rev, role string) (map[*corev1.Pod]map[string]string, error) {
	target, err := r.workload(rev)
	if err != nil {
		return nil, err
	}
	// The planner checks the update method for a new action. Its first
	// successful patch commits the scope, even if the user later selects
	// Recreate while the remaining members are being patched.
	patches := make(map[*corev1.Pod]map[string]string)
	for _, p := range pods {
		if p.DeletionTimestamp != nil || restartPolicyBlocksInPlace(p) != "" {
			return nil, nil
		}
		if utils.ObjectRevision(p) == rev || inplace.InProgress(p) {
			continue
		}
		old, err := r.workload(utils.ObjectRevision(p))
		if err != nil {
			return nil, err
		}
		if role == "" {
			same, err := inplace.OnlyImagesChanged(old, target)
			if !same || err != nil {
				return nil, err
			}
		} else if !inplace.OnlyRoleImagesChanged(old, target, role) {
			return nil, nil
		}
		images, drift := inplace.ImagesToPatch(p, inplace.TargetImages(target, p), inplace.TargetImages(old, p))
		if len(drift) > 0 || len(inplace.MissingContainers(target, p)) > 0 {
			return nil, nil
		}
		patches[p] = images
	}
	return patches, nil
}

func (r *hashRound) patchImages(u *hashUnit, rev, role string, started time.Time) error {
	patches, err := r.imagePatches(u.pods, rev, role)
	if err != nil {
		return err
	}
	if len(patches) == 0 {
		return fmt.Errorf("cannot resume in-place update of %s at %s", u.id, rev)
	}
	for _, pod := range u.pods {
		images, ok := patches[pod]
		if !ok {
			continue
		}
		if r.retry != nil {
			if r.retry.groupUpdate != (role == "") {
				continue
			}
			started = r.retry.started
		}
		if !r.beginPodWrite(pod, writeStart, rev) {
			continue
		}
		q := r.state.inFlight[pod.Name]
		q.started, q.groupUpdate = started, role == ""
		_, err := inplace.StartScoped(r.ctx, r.kubeClientSet, pod, images, rev, started, role == "")
		if err = r.endPodWrite(pod, err); err != nil {
			return err
		}
	}
	return nil
}

func (r *hashRound) finishPatch(u *hashUnit) error {
	rev := u.patch.revision
	target, err := r.workload(rev)
	if err != nil {
		return err
	}
	// Preserve the earliest marker through a partial completion or
	// takeover. The last marker is cleared in a newly revalidated round
	// after every other member, including replacements, is observed.
	var anchor *corev1.Pod
	markers := 0
	for _, pod := range u.pods {
		state := inplace.StateOf(pod)
		if !state.InProgress() {
			continue
		}
		markers++
		if anchor == nil || state.StartedAt.Time.Before(inplace.StateOf(anchor).StartedAt.Time) {
			anchor = pod
		}
	}
	for _, pod := range u.pods {
		if !inplace.InProgress(pod) || markers > 1 && pod == anchor {
			continue
		}
		hash, err := utils.RoleRevisionHash(target, utils.GetRoleName(pod))
		if err != nil {
			return err
		}
		if !r.beginPodWrite(pod, writeFinish, rev) {
			continue
		}
		if err = r.endPodWrite(pod, inplace.Complete(r.ctx, r.kubeClientSet, pod, rev, hash)); err != nil {
			return err
		}
	}
	return nil
}
