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

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// Recovery never infers an external deletion from an incomplete rank set.
// Offline losses and interrupted initial creates therefore share the repair
// path. A confirmed loss, crash or overdue update can authorize a wider exit.
func (r *hashRound) recoverMembers() (bool, error) {
	for _, g := range r.groups {
		if g.leaving {
			continue
		}
		for rid, loss := range r.state.losses {
			if loss.gid == g.id && r.ms.Spec.RecoveryPolicy == api.ServingGroupRecreate {
				return true, r.recoverLoss(rid, nil, &g.hashUnit)
			}
		}
		for _, x := range g.instances {
			if x.leaving {
				continue
			}
			_, lost := r.state.losses[x.id]
			for _, p := range x.pods {
				if r.failed(p) {
					lost = true
				}
			}
			if lost {
				if r.ms.Spec.RecoveryPolicy == api.ServingGroupRecreate {
					return true, r.recoverLoss(x.id, nil, &g.hashUnit)
				}
				if r.ms.Spec.RecoveryPolicy != api.NoneRestartPolicy {
					return true, r.recoverLoss(x.id, g, &x.hashUnit)
				}
			}
		}
		for _, x := range g.instances {
			if x.updating && !x.leaving {
				if acted, err := r.resumeUnit(g, x); acted || err != nil {
					return acted, err
				}
				break
			}
		}
	}
	return false, nil
}

// Keep the commitment visible until the entire original scope has members.
// A surviving Pod may itself need its missing peers to become Ready.
func (r *hashRound) resumeUnit(g *hashGroup, x *hashReplica) (bool, error) {
	for _, pod := range x.pods {
		state := inplace.StateOf(pod)
		if !state.InProgress() {
			continue
		}
		members, pods, role := []*hashReplica{x}, x.pods, x.role
		if state.GroupUpdate {
			members, pods, role = g.instances, g.pods, ""
			for _, name := range slices.Sorted(maps.Keys(g.pools)) {
				pool := g.pools[name]
				if len(pool.units) < pool.n {
					return true, r.birth(g, name, state.Revision)
				}
				if pool.active < pool.n {
					return false, nil
				}
			}
		}
		target, err := r.workload(state.Revision)
		if err != nil {
			return false, err
		}
		for _, member := range members {
			layout, err := historicalRole(target, member.role, state.Revision)
			if err != nil {
				return false, err
			}
			if len(member.pods) < 1+int(layout.WorkerReplicas) {
				// ensureExisting repairs these ranks under their original ID.
				return false, nil
			}
		}
		return r.resumeImages(pods, role)
	}
	return false, nil
}

func (r *hashRound) recoverLoss(id string, g *hashGroup, u *hashUnit) error {
	if err := r.retire(g, u); err != nil {
		return err
	}
	delete(r.state.losses, id)
	return nil
}

func (r *hashRound) failed(p *corev1.Pod) bool {
	if p.DeletionTimestamp != nil || recoveryDisabled(r.ms) {
		return false
	}
	state := inplace.StateOf(p)
	if !state.InProgress() && utils.IsPodRunningAndReady(p) {
		delete(r.state.failures, p.UID)
		return false
	}
	if state.InProgress() && !podFinished(r.ms, state, p) {
		if _, left := inPlaceDeadline(r.ms, state.StartedAt.Time); left <= 0 {
			return true
		}
	}
	if !utils.IsPodFailed(p) && !state.UnexpectedRestart(p) {
		delete(r.state.failures, p.UID)
		return false
	}
	grace := r.ms.Spec.Template.RestartGracePeriodSeconds
	if grace == nil || *grace <= 0 {
		return true
	}
	since, ok := r.state.failures[p.UID]
	if !ok {
		since = time.Now()
		r.state.failures[p.UID] = since
	}
	remaining := time.Duration(*grace)*time.Second - time.Since(since)
	if remaining > 0 {
		r.enqueueModelServingAfter(r.ms, remaining)
	}
	return remaining <= 0
}

func (r *hashRound) patchImages(pods []*corev1.Pod, rev, role string) (bool, error) {
	target, err := r.workload(rev)
	if err != nil {
		return false, err
	}
	// The planner checks the update method for a new action. Its first
	// successful patch commits the scope, even if the user later selects
	// Recreate while the remaining members are being patched.
	patches := make(map[*corev1.Pod]map[string]string)
	for _, p := range pods {
		if p.DeletionTimestamp != nil || restartPolicyBlocksInPlace(p) != "" {
			return false, nil
		}
		if utils.ObjectRevision(p) == rev || inplace.InProgress(p) {
			continue
		}
		old, err := r.workload(utils.ObjectRevision(p))
		if err != nil {
			return false, err
		}
		if role == "" {
			same, err := inplace.OnlyImagesChanged(old, target)
			if !same || err != nil {
				return false, err
			}
		} else if !inplace.OnlyRoleImagesChanged(old, target, role) {
			return false, nil
		}
		images, drift := inplace.ImagesToPatch(p, inplace.TargetImages(target, p), inplace.TargetImages(old, p))
		if len(drift) > 0 || len(inplace.MissingContainers(target, p)) > 0 {
			return false, nil
		}
		patches[p] = images
	}
	if err := r.verifyDisruption(); err != nil {
		return false, err
	}
	for _, p := range pods {
		if images, ok := patches[p]; ok {
			if _, err := inplace.StartScoped(r.ctx, r.kubeClientSet, p, images, rev, time.Now(), role == ""); err != nil {
				return false, err
			}
		}
	}
	return len(patches) > 0, nil
}

func (r *hashRound) resumeImages(pods []*corev1.Pod, role string) (bool, error) {
	var rev string
	complete := true
	for _, p := range pods {
		state := inplace.StateOf(p)
		if state.InProgress() {
			if rev != "" && rev != state.Revision {
				return false, fmt.Errorf("conflicting in-place destinations in %s", p.Name)
			}
			rev = state.Revision
			complete = complete && podFinished(r.ms, state, p)
		}
	}
	for _, p := range pods {
		if inplace.InProgress(p) {
			continue
		}
		if utils.ObjectRevision(p) != rev {
			return r.patchImages(pods, rev, role)
		}
		// A missing rank can be created directly on the target. Keep the
		// surviving markers until those new containers are serving too.
		complete = complete && p.DeletionTimestamp == nil && utils.IsPodRunningAndReady(p)
	}
	if !complete {
		return false, nil
	}
	target, err := r.workload(rev)
	if err != nil {
		return false, err
	}
	for _, p := range pods {
		if !inplace.InProgress(p) {
			continue
		}
		hash, err := utils.RoleRevisionHash(target, utils.GetRoleName(p))
		if err != nil {
			return false, err
		}
		if err := inplace.Complete(r.ctx, r.kubeClientSet, p, rev, hash); err != nil {
			return false, err
		}
	}
	return true, nil
}
