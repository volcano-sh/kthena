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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const (
	hashMaxActions    = 16
	hashMaxWrites     = 64
	hashMaxReads      = 32
	hashWatchFallback = 5 * time.Second
)

var errHashWaiting = errors.New("pending Hash writes")

type hashWrite uint8

const (
	writeCreate hashWrite = iota
	writeMark
	writeDelete
	writeStart
	writeFinish
	writeRepresentative
)

type writeState uint8

const (
	writeSent writeState = iota
	writeAccepted
	writeDoubt
)

// hashReceipt tracks one in-flight or doubtful Pod API mutation keyed by Pod name.
// At most one mutation per Pod name is permitted in a plan. The key survives a timeout,
// and the observed UID and desired effect disambiguate a same-name arrival.
type hashReceipt struct {
	// kind identifies the API mutation type (create, mark, delete, start/finish in-place update, representative).
	kind hashWrite
	// state tracks write acknowledgement lifecycle (writeSent, writeAccepted, or writeDoubt).
	state writeState
	// uid is the target Pod UID (empty before create acceptance).
	uid types.UID
	// name is the Pod name; rv is the expected ResourceVersion; gid/rid are ServingGroup and Role instance IDs;
	// value is the expected annotation/label/revision effect used to verify observation.
	name, rv, gid, rid, value string
	// rank, role, and template record the Pod's expected rank, Role name, and role-template-hash for disambiguation.
	rank, role, template string
	// started is the in-place update start timestamp; recheck is the next wakeup time if still unobserved.
	started, recheck time.Time
	// groupUpdate is true when an in-place update receipt belongs to a ServingGroup-scoped patch.
	groupUpdate bool
	// retirement holds the pending cohort commitment for the first deletion mark until acceptance or readback.
	retirement *hashRetirement
}

func (r *hashRound) wakeAt(at time.Time) {
	if at.After(r.now) && (r.wakeup.IsZero() || at.Before(r.wakeup)) {
		r.wakeup = at
	}
}

func (r *hashRound) scheduleNextWakeup() {
	if r.workqueue == nil {
		return
	}
	if r.truncated {
		r.enqueueModelServing(r.ms)
	}
	if r.writes > 0 {
		r.wakeAt(r.now.Add(hashWatchFallback))
	}
	for _, receipt := range r.state.inFlight {
		r.wakeAt(receipt.recheck)
	}
	// AddRateLimited can replace this key's delayed entry with an
	// earlier retry. Once consumed, that retry does not restore the old
	// deadline. Always register this round's minimum and let the delaying
	// queue coalesce equal keys. Idle rounds have no timer.
	r.state.nextWakeup = r.wakeup
	if !r.state.nextWakeup.IsZero() {
		r.enqueueModelServingAfter(r.ms, max(time.Millisecond, time.Until(r.state.nextWakeup)))
	}
}

func (r *hashRound) canWrite() bool {
	if r.writes >= hashMaxWrites || r.ctx.Err() != nil || r.state.ownerChanges.Load() != r.ownerVersion {
		r.truncated = true
		return false
	}
	return true
}

// beginPodWrite reserves a write slot and registers a hashReceipt in r.state.inFlight for Pod p.
// Returns true if the caller may proceed with the API request, or false if the write budget is full
// or another receipt already owns p.Name.
func (r *hashRound) beginPodWrite(p *corev1.Pod, kind hashWrite, value string) bool {
	if !r.canWrite() {
		return false
	}
	if r.state.inFlight == nil {
		r.state.inFlight = make(map[string]*hashReceipt)
	}
	q := r.state.inFlight[p.Name]
	if retry := r.retry; retry != nil {
		if q != retry || q.state != writeDoubt || q.kind != kind || q.uid != p.UID || q.rv != p.ResourceVersion ||
			q.value != value || !q.sameMember(p) {
			return false
		}
		q.state = writeSent
		q.recheck = r.now.Add(hashWatchFallback)
	} else {
		// canWrite limits attempts in this batch. An older DELETE
		// receipt may still track a physically present, terminating
		// UID. It must not consume a slot in every subsequent batch.
		if q != nil {
			return false
		}
		var msName string
		if r.ms != nil {
			msName = r.ms.Name
		}
		gid, _ := utils.HashGroupID(msName, p.Labels[api.GroupNameLabelKey])
		r.state.inFlight[p.Name] = &hashReceipt{kind: kind, state: writeSent, name: p.Name, uid: p.UID, rv: p.ResourceVersion, value: value,
			role: utils.GetRoleName(p), rank: p.Labels[api.RankLabelKey], template: utils.ObjectRoleTemplateHash(p),
			gid: gid, rid: utils.GetRoleID(p), recheck: r.now.Add(hashWatchFallback)}
	}
	r.lastRequestWrite = true
	r.writes++
	return true
}

func rejectedHashWrite(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsNotFound(err) ||
		apierrors.IsAlreadyExists(err) || apierrors.IsBadRequest(err) || apierrors.IsUnauthorized(err) || apierrors.IsTooManyRequests(err)
}

// endPodWrite updates the hashReceipt for Pod p after an API call completes: marks writeAccepted on
// success, deletes the receipt on definite API rejection (triggering Pod refresh on conflict/not-found),
// or transitions to writeDoubt for readback verification on uncertain errors.
func (r *hashRound) endPodWrite(p *corev1.Pod, err error) error {
	q := r.state.inFlight[p.Name]
	switch {
	case err == nil:
		q.state = writeAccepted
	case rejectedHashWrite(err) && q != r.retry:
		delete(r.state.inFlight, p.Name)
		// The rejected request has no outstanding permit. A different
		// request may have won, including a late CREATE after a timeout.
		if apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			r.state.refreshPods = true
		}
	default:
		// A refusal of this retry says nothing about the first attempt.
		q.state = writeDoubt
		q.recheck = r.now.Add(time.Second)
	}
	return err
}

func (q *hashReceipt) sameMember(p *corev1.Pod) bool {
	return p.Name == q.name && utils.GetRoleID(p) == q.rid &&
		p.Labels[api.RankLabelKey] == q.rank && utils.GetRoleName(p) == q.role && utils.ObjectRoleTemplateHash(p) == q.template
}

func (q *hashReceipt) observed(p *corev1.Pod) bool {
	if q.kind == writeCreate {
		return p != nil && (q.uid == "" || p.UID == q.uid) && q.sameMember(p) && utils.ObjectRevision(p) == q.value
	}
	if p == nil || p.UID != q.uid {
		return true
	}
	switch q.kind {
	case writeDelete:
		return false // HTTP 202 is not evidence that the UID is gone.
	case writeMark:
		return p.Annotations[api.HashDeletionAnnotationKey] == q.value
	case writeRepresentative:
		return p.Labels[api.ScaleRepresentativeLabelKey] == q.value
	case writeFinish:
		return !inplace.InProgress(p) && utils.ObjectRevision(p) == q.value
	case writeStart:
		s := inplace.StateOf(p)
		if !s.InProgress() || s.Revision != q.value {
			return false
		}
		for name, patch := range s.Patched {
			found := false
			for _, container := range p.Spec.Containers {
				if container.Name == name && container.Image == patch.Image {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	return false
}

func (r *hashRound) observedReceipts(pods []*corev1.Pod, live bool) (bool, error) {
	byName := make(map[string]*corev1.Pod, len(pods))
	for _, p := range pods {
		byName[p.Name] = p
	}
	waiting := false
	for name, q := range r.state.inFlight {
		p := byName[name]
		if !live && p == nil && q.state == writeDoubt {
			waiting = true
			continue
		}
		if q.observed(p) {
			if q.kind == writeCreate {
				if _, err := hashIdentity(r.ms, p); err != nil {
					return false, err
				}
			}
			if q.retirement != nil && p != nil && p.UID == q.uid {
				r.commitRetirement(q.retirement)
			}
			delete(r.state.inFlight, name)
			continue
		}
		if q.kind == writeDelete && p != nil && p.DeletionTimestamp != nil {
			// The terminating unit still occupies space. Let independent
			// actions proceed while waiting for the original UID to vanish.
			if live {
				q.recheck = r.now.Add(hashWatchFallback)
			}
			continue
		}
		if !live {
			waiting = true
			continue
		}
		if q.kind == writeCreate && p != nil {
			q.recheck = r.now.Add(hashWatchFallback)
			return false, fmt.Errorf("conflicting Pod identity at %s", name)
		}
		// Every update/delete is conditional on UID and resourceVersion.
		// Once the live version advances an old request can no longer win.
		// A successful CREATE followed by a live absence is also settled.
		if q.kind != writeCreate && q.rv != "" && p.ResourceVersion != q.rv ||
			q.kind == writeCreate && q.state == writeAccepted {
			delete(r.state.inFlight, name)
			continue
		}
		if q.state != writeDoubt {
			q.recheck = r.now.Add(hashWatchFallback)
			waiting = true
			continue
		}
		// A single negative read cannot release a permit. Preserve its
		// scope even if the current spec no longer authorizes a retry.
		r.doubts = append(r.doubts, q)
		r.wakeAt(r.now.Add(hashWatchFallback))
	}
	return waiting, nil
}

// Only the original operation may reclaim a doubtful permit. It must
// still be proposed and admitted by the current round's policy.
func (q *hashReceipt) matches(a hashCandidate) bool {
	switch a.op {
	case createReplica:
		return q.kind == writeCreate && a.birth.gid == q.gid && a.birth.rid == q.rid && a.birth.revision == q.value
	case ensureReplica:
		return q.kind == writeCreate && a.parent.id == q.gid && a.x.id == q.rid && a.x.revision == q.value
	case setRepresentative:
		value, _ := a.value.(string)
		return q.kind == writeRepresentative && a.pod.UID == q.uid && value == q.value
	case resumeExit:
		return (q.kind == writeMark || q.kind == writeDelete) && a.pod.UID == q.uid
	case retireUnit:
		return q.retirement != nil && q.retirement.unitID == a.unit.id &&
			(a.parent == nil && q.retirement.parentID == "" || a.parent != nil && q.retirement.parentID == a.parent.id)
	case startImages, continueImages, finishImages:
		if !slices.ContainsFunc(a.unit.pods, func(p *corev1.Pod) bool { return p.UID == q.uid }) {
			return false
		}
		if a.op == finishImages {
			return q.kind == writeFinish && q.value == a.unit.patch.revision
		}
		rev, role := a.rev, a.role
		if a.op == continueImages {
			rev, role = a.unit.patch.revision, a.unit.patch.role
		}
		return q.kind == writeStart && q.value == rev && q.groupUpdate == (role == "")
	}
	return false
}

// A due retry must be reauthorized by the normal planner. If the
// operation has become obsolete, keep the disputed permit and its history,
// but do not pin unrelated groups or suppress the reason for the wait.
func (r *hashRound) reconcileDoubts() error {
	slices.SortFunc(r.doubts, func(a, b *hashReceipt) int { return strings.Compare(a.name, b.name) })
	held := make(map[string]bool, len(r.doubts))
	for _, q := range r.doubts {
		held[q.gid] = true
		if r.now.Before(q.recheck) {
			continue
		}
		q.recheck = r.now.Add(hashWatchFallback)
		if r.retry == nil && slices.ContainsFunc(r.candidates, q.matches) {
			r.retry = q
		}
	}
	r.candidates = slices.DeleteFunc(r.candidates, func(a hashCandidate) bool {
		if r.retry != nil {
			return !r.retry.matches(a)
		}
		if held[a.groupID()] {
			return true
		}
		// These proposals spend no new cross-group capacity or exit
		// credit. In particular, never transfer an uncertain first mark.
		switch a.op {
		case setRepresentative, resumeExit, ensurePG, ensureReplica, continueImages, finishImages, cleanupTail:
			return false
		case retireUnit:
			return r.pool.n != 0
		case createReplica:
			return a.parent == nil
		default:
			return true
		}
	})
	class, plan, err := r.selectBatch()
	if err != nil {
		return err
	}
	if err := r.executeBatch(class, plan); err != nil {
		return err
	}
	if r.retry != nil && r.retry.state == writeAccepted {
		return nil
	}
	r.blocker = "PendingWrite"
	r.detail = fmt.Sprintf("Waiting for confirmation of a prior write to Pod %s. Verify the live Pod and its owner before retrying", r.doubts[0].name)
	return r.publish(r.ms.DeepCopy(), true)
}

// A disputed first mark or image change may still land. Its original
// authorization is held, but the planner must see the actual Pod to decide
// whether to retry that exact operation. Deduct the loss only when reporting
// the blocked observation. Each Role instance can lose readiness only once.
func (r *hashRound) confirmedGroup(g *hashGroup) (ready, complete bool) {
	ready, complete = g.ready, g.complete
	if len(r.doubts) == 0 {
		return ready, complete
	}
	losses := make(map[string]int)
	for _, x := range g.instances {
		lost := false
		for _, pod := range x.pods {
			q := r.state.inFlight[pod.Name]
			if q == nil || q.state != writeDoubt || q.uid != pod.UID || q.kind != writeStart && q.retirement == nil {
				continue
			}
			if q.kind == writeStart {
				complete = false
			}
			if q.groupUpdate || q.retirement != nil && q.retirement.parentID == "" {
				ready = false
			}
			lost = true
		}
		if lost && x.ready {
			losses[x.role]++
			p := g.pools[x.role]
			ready = ready && p.ready-losses[x.role] >= p.n
		}
	}
	return ready, complete
}

type hashPodVersion struct {
	uid types.UID
	rv  string
}

func podVersions(items []*corev1.Pod) map[string]hashPodVersion {
	versions := make(map[string]hashPodVersion, len(items))
	for _, p := range items {
		versions[p.Name] = hashPodVersion{p.UID, p.ResourceVersion}
	}
	return versions
}

func (r *hashRound) observePods() ([]*corev1.Pod, error) {
	var cached []*corev1.Pod
	if r.initialSync.Load() {
		items, err := r.podsLister.Pods(r.ms.Namespace).List(labels.SelectorFromSet(labels.Set{api.ModelServingNameLabelKey: r.ms.Name}))
		if err != nil || !r.state.refreshPods && len(r.state.inFlight) == 0 && len(r.state.stalePods) == 0 {
			return items, err
		}
		cached = items
		if len(r.state.stalePods) > 0 {
			versions := podVersions(items)
			for name, version := range r.state.stalePods {
				if versions[name] == version {
					delete(r.state.stalePods, name)
				}
			}
		}
		waiting := false
		due := r.state.refreshPods || len(r.state.stalePods) > 0
		if !due {
			waiting, err = r.observedReceipts(items, false)
			if err != nil {
				return nil, err
			}
		}
		for _, q := range r.state.inFlight {
			if !q.recheck.After(r.now) {
				due = true
				break
			}
		}
		if !due {
			if waiting {
				return nil, errHashWaiting
			}
			return items, nil
		}
	}
	list, err := r.listPods()
	if err != nil {
		return nil, err
	}
	items := make([]*corev1.Pod, len(list.Items))
	for i := range list.Items {
		items[i] = &list.Items[i]
	}
	if r.initialSync.Load() {
		// Do not settle a missed DELETE from the live list and then
		// resurrect that UID from an older lister in the next round.
		seen, current := podVersions(cached), podVersions(items)
		diff := make(map[string]hashPodVersion)
		for name, item := range current {
			if item != seen[name] {
				diff[name] = item
			}
		}
		for name := range seen {
			if _, ok := current[name]; !ok {
				diff[name] = hashPodVersion{}
			}
		}
		r.state.stalePods = diff
		r.state.refreshPods = false
	}
	if len(r.state.inFlight) > 0 {
		waiting, err := r.observedReceipts(items, true)
		if err != nil {
			return nil, err
		}
		if waiting {
			return nil, errHashWaiting
		}
	}
	return items, nil
}
