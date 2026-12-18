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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/bootstrap"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/podgroupmanager"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func hashMarker(ms *api.ModelServing, p *corev1.Pod, scope string) string {
	return string(ms.UID) + "/" + string(p.UID) + "/" + scope
}
func validHashMarker(ms *api.ModelServing, p *corev1.Pod, marker string) bool {
	return marker == hashMarker(ms, p, "group") || marker == hashMarker(ms, p, "role")
}
func isGroupExit(ms *api.ModelServing, p *corev1.Pod) bool {
	return p.Annotations[api.HashDeletionAnnotationKey] == hashMarker(ms, p, "group")
}

func (r *hashRound) patchMember(p *corev1.Pod, field, key string, value any) (*corev1.Pod, error) {
	data, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": p.UID, "resourceVersion": p.ResourceVersion, field: map[string]any{key: value},
	}})
	if err != nil {
		return nil, err
	}
	return r.kubeClientSet.CoreV1().Pods(p.Namespace).Patch(r.ctx, p.Name, types.MergePatchType, data, metav1.PatchOptions{})
}

// Freeze the original UID set once the first mark succeeds. A successor
// reconstructs only the subset actually marked on surviving Pods.
func (r *hashRound) retire(g *hashGroup, u *hashUnit) error {
	scope := "group"
	if g != nil {
		scope = "role"
	}
	targets := map[types.UID]string{}
	for _, p := range u.pods {
		if p.DeletionTimestamp == nil {
			targets[p.UID] = hashMarker(r.ms, p, scope)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	if err := r.verifyDisruption(); err != nil {
		return err
	}
	for _, p := range u.pods {
		if marker := targets[p.UID]; marker != "" {
			if _, err := r.patchMember(p, "annotations", api.HashDeletionAnnotationKey, marker); err != nil {
				return err
			}
			break
		}
	}
	if g != nil {
		r.state.anchors[g.id] = g.revision
	}
	maps.Copy(r.state.sealed, targets)
	return nil
}

// Never let a partial PATCH or stale delete authorize a replacement UID.
func (r *hashRound) finishExits() (bool, error) {
	var marked []*corev1.Pod
	for _, g := range r.groups {
		for _, p := range g.pods {
			marker := r.state.sealed[p.UID]
			if marker == "" || p.DeletionTimestamp != nil {
				continue
			}
			if p.Annotations[api.HashDeletionAnnotationKey] != marker {
				if _, err := r.patchMember(p, "annotations", api.HashDeletionAnnotationKey, marker); err != nil {
					return false, err
				}
				return true, nil
			}
			marked = append(marked, p)
		}
	}
	for i, p := range marked {
		if i >= 64 {
			break
		}
		err := r.kubeClientSet.CoreV1().Pods(p.Namespace).Delete(r.ctx, p.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &p.UID, ResourceVersion: &p.ResourceVersion},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return len(marked) > 0, nil
}

func (r *hashRound) stillCurrent() error {
	ms, err := r.modelServingClient.WorkloadV1alpha1().ModelServings(r.ms.Namespace).Get(r.ctx, r.ms.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if ms.UID != r.ms.UID || ms.Generation != r.ms.Generation || ms.DeletionTimestamp != nil || ms.Spec.ReplicaIdentity != api.ReplicaIdentityHash {
		return fmt.Errorf("ModelServing %s changed during reconciliation", ms.Name)
	}
	return nil
}

// Refresh the budget inputs immediately before committing the first mark
// or image patch. The API cannot atomically update independent objects.
func (r *hashRound) verifyDisruption() error {
	if err := r.stillCurrent(); err != nil {
		return err
	}
	if r.pool.n == 0 {
		return nil
	}
	pods, err := r.listPods()
	if err != nil {
		return err
	}
	live := make(map[types.UID]string, len(pods.Items))
	for i := range pods.Items {
		p := &pods.Items[i]
		if metav1.IsControlledBy(p, r.ms) {
			live[p.UID] = p.ResourceVersion
		}
	}
	reserved, err := r.readReservations()
	if err != nil {
		return err
	}
	for _, g := range r.groups {
		for _, p := range g.pods {
			if version, ok := live[p.UID]; !ok || version != p.ResourceVersion || reserved(p) != r.reserved(p) {
				return fmt.Errorf("Pod %s or its eviction reservation changed during planning", p.Name)
			}
			delete(live, p.UID)
		}
	}
	if len(live) > 0 {
		return fmt.Errorf("new Pods appeared during planning for %s", r.ms.Name)
	}
	return nil
}

func (r *hashRound) cleanup() (bool, error) {
	groups, roles := map[string]bool{}, map[string]bool{}
	for _, g := range r.groups {
		groups[g.id] = true
		for _, x := range g.instances {
			roles[x.id] = true
		}
	}
	if p := r.state.pending; p != nil {
		if r.pool.n == 0 || p.generation != r.ms.Generation || roles[p.rid] {
			r.state.pending = nil
		} else {
			groups[p.gid], roles[p.rid] = true, true
		}
	}
	if busy, err := plugins.CleanupHashServices(r.ctx, r.kubeClientSet, r.ms, roles); busy || err != nil {
		return busy, err
	}
	if mgr, ok := r.podGroupManager.(podgroupmanager.HashManager); ok {
		return mgr.CleanupHashPodGroups(r.ctx, r.ms, groups)
	}
	return false, nil
}

func (r *hashRound) ensureGroup(g *hashGroup) error {
	mgr, ok := r.podGroupManager.(podgroupmanager.HashManager)
	if !ok || !r.podGroupManager.HasPodGroupCRD() {
		return nil
	}
	layout, err := r.workload(g.revision)
	if err != nil {
		return err
	}
	if r.roleMode {
		layout = r.ms.DeepCopy()
		for i := range layout.Spec.Template.Roles {
			role := &layout.Spec.Template.Roles[i]
			// Do not make a dependency wait for a caller that cannot
			// start until the dependency is ready. Explicit minima win.
			p := g.pools[role.Name]
			if p != nil && p.active < p.n && p.deficit() == "" {
				if layout.Spec.Template.GangPolicy == nil {
					layout.Spec.Template.GangPolicy = &api.GangPolicy{}
				}
				gang := layout.Spec.Template.GangPolicy
				if gang.MinRoleReplicas == nil {
					gang.MinRoleReplicas = make(map[string]int32)
				}
				if _, explicit := gang.MinRoleReplicas[role.Name]; !explicit {
					gang.MinRoleReplicas[role.Name] = int32(p.active)
				}
			}
			for _, x := range g.instances {
				if x.role != role.Name || x.leaving {
					continue
				}
				applied, err := r.workload(x.revision)
				if err != nil {
					return err
				}
				original, err := historicalRole(applied, x.role, x.revision)
				if err != nil {
					return err
				}
				role.WorkerReplicas = min(role.WorkerReplicas, original.WorkerReplicas)
			}
		}
	}
	return mgr.EnsureHashPodGroup(r.ctx, layout, g.id)
}

func (r *hashRound) bootstrapAllowed(w *api.ModelServing) bool {
	if !bootstrap.Enabled(r.ms) {
		return true
	}
	var observations []bootstrap.GroupObservation
	for _, g := range r.groups {
		if g.leaving {
			continue
		}
		var observed bootstrap.GroupObservation
		// Count partially created groups against their scoped seed pools
		// even before the first Pod of the corresponding Role exists.
		if layout := r.workloads[g.revision]; layout != nil {
			for _, role := range layout.Spec.Template.Roles {
				if bootstrap.InScope(r.ms, role.Name) && roleReplicas(role) > 0 &&
					!slices.ContainsFunc(g.instances, func(x *hashReplica) bool { return x.role == role.Name && !x.leaving }) {
					observed.Pools = append(observed.Pools, bootstrap.PoolFor(layout, role.Name))
				}
			}
		}
		for _, x := range g.instances {
			if x.leaving || len(x.pods) == 0 || !bootstrap.InScope(r.ms, x.role) {
				continue
			}
			pool := bootstrap.PoolKey{Role: x.role, TemplateHash: utils.ObjectRoleTemplateHash(x.pods[0])}
			observed.Pools = append(observed.Pools, pool)
			if x.ready {
				observed.ReadyReplicas = append(observed.ReadyReplicas, pool)
			}
		}
		observations = append(observations, observed)
	}
	return bootstrap.NewAdmitter(r.ms, observations).AdmitGroup(w)
}

// Start one instance. The very first entry establishes the group identity;
// subsequent rounds fill the remaining pools against their own quotas.
func (r *hashRound) birth(g *hashGroup, role, rev string) error {
	if err := r.stillCurrent(); err != nil {
		return err
	}
	pending := r.state.pending
	if g == nil {
		layout, err := r.workload(rev)
		if err != nil {
			return err
		}
		if !r.bootstrapAllowed(layout) {
			r.enqueueModelServingAfter(r.ms, enqueueAfter)
			return nil
		}
		gid := utils.NewInstanceID()
		if pending != nil && !slices.ContainsFunc(r.groups, func(existing *hashGroup) bool { return existing.id == pending.gid }) {
			gid = pending.gid
		}
		g = &hashGroup{hashUnit: hashUnit{id: gid}, name: utils.HashGroupName(r.ms.Name, gid), revision: rev, pools: map[string]*hashPool{}}
		if err := r.evaluateGroup(g); err != nil {
			return err
		}
		for _, name := range slices.Sorted(maps.Keys(g.pools)) {
			if action := g.pools[name].next(false); action.create != "" {
				role, rev = name, action.create
				break
			}
		}
		if role == "" {
			return fmt.Errorf("no eligible first Role for Hash group %s", g.name)
		}
	}
	if pending == nil || pending.role != role || pending.revision != rev || pending.gid != g.id {
		pending = &hashBirth{gid: g.id, rid: utils.NewInstanceID(), role: role, revision: rev, generation: r.ms.Generation}
		r.state.pending = pending
	}
	if err := r.ensureGroup(g); err != nil {
		return err
	}
	x := &hashReplica{hashUnit: hashUnit{id: pending.rid}, role: role, revision: rev}
	_, err := r.ensureMembers(g, x)
	return err
}

// Render against the applied revision, including the worker layout and
// plugins. A repair retains the instance ID and creates only absent ranks.
func (r *hashRound) ensureMembers(g *hashGroup, x *hashReplica) (bool, error) {
	if g.updating {
		for _, pod := range g.pods {
			if state := inplace.StateOf(pod); state.InProgress() && (state.GroupUpdate || pod.Labels[api.RoleInstanceIDLabelKey] == x.id) {
				copy := *x
				copy.revision = state.Revision
				x = &copy
				break
			}
		}
	}
	ms, err := r.workload(x.revision)
	if err != nil {
		return false, err
	}
	role, err := historicalRole(ms, x.role, x.revision)
	if err != nil {
		return false, err
	}
	hash, err := utils.RoleRevisionHash(ms, x.role)
	if err != nil {
		return false, err
	}
	chain, err := r.buildPluginChain(ms)
	if err != nil {
		return false, err
	}
	id := utils.HashRoleID(x.role, x.id)
	req := plugins.HookRequest{ModelServing: ms, ServingGroup: g.name, RoleName: x.role, RoleID: id,
		Role: role.DeepCopy(), KubeClient: r.kubeClientSet, GroupInstanceID: g.id, RoleInstanceID: x.id, Revision: x.revision, RoleTemplateHash: hash}
	if chain != nil {
		if err := chain.OnRoleSync(r.ctx, &req); err != nil {
			return false, err
		}
	}
	writes := 0
	for rank := 0; rank <= int(role.WorkerReplicas) && writes < 64; rank++ {
		if x.ranks[rank] != nil {
			continue
		}
		if writes == 0 {
			if err := r.stillCurrent(); err != nil {
				return false, err
			}
		}
		var p *corev1.Pod
		if rank == 0 {
			p = utils.GenerateEntryPod(role, ms, g.name, id, x.revision, hash)
		} else {
			p = utils.GenerateWorkerPod(role, ms, g.name, id, rank, x.revision, hash)
		}
		if p == nil {
			return false, fmt.Errorf("cannot render rank %d of %s", rank, id)
		}
		p.Labels[api.GroupInstanceIDLabelKey] = g.id
		p.Labels[api.RoleInstanceIDLabelKey] = x.id
		p.Labels[api.RankLabelKey] = strconv.Itoa(rank)
		r.podGroupManager.AnnotatePodWithPodGroup(p, ms, g.name, id)
		if chain != nil {
			req.Pod, req.IsEntry = p, rank == 0
			if err := chain.OnPodCreate(r.ctx, &req); err != nil {
				return false, err
			}
		}
		if p.Labels[api.GroupInstanceIDLabelKey] != g.id || p.Labels[api.RoleInstanceIDLabelKey] != x.id ||
			p.Labels[api.RankLabelKey] != strconv.Itoa(rank) || !utils.HasHashGroupIdentity(p, ms, g.id) ||
			utils.GetRoleID(p) != id || utils.GetRoleName(p) != x.role || utils.ObjectRevision(p) != x.revision ||
			utils.ObjectRoleTemplateHash(p) != hash || p.Annotations[api.HashDeletionAnnotationKey] != "" {
			return false, fmt.Errorf("plugin changed reserved identity of Pod %s", p.Name)
		}
		_, err = r.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(r.ctx, p, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}
		writes++
	}
	return writes > 0, nil
}

// One entry per group is selected by /scale. Remove an old representative
// before installing its successor, even if the old entry is terminating.
func (r *hashRound) representative(g *hashGroup) (bool, error) {
	var candidate *corev1.Pod
	bestRole, ready := len(r.ms.Spec.Template.Roles), false
	for _, x := range g.instances {
		p := x.ranks[0]
		if p == nil || x.leaving || g.leaving || p.DeletionTimestamp != nil {
			continue
		}
		if p.Labels[api.ScaleRepresentativeLabelKey] == string(r.ms.UID) {
			candidate = p
			break
		}
		// Instances are sorted by immutable ID. Preserve that tie break
		// after preferring the first nonempty Role and a ready instance.
		i := slices.IndexFunc(r.ms.Spec.Template.Roles, func(role api.Role) bool {
			return role.Name == x.role && roleReplicas(role) > 0
		})
		if i >= 0 && (i < bestRole || (i == bestRole && x.ready && !ready)) {
			candidate, bestRole, ready = p, i, x.ready
		}
	}
	for _, p := range g.pods {
		if _, ok := p.Labels[api.ScaleRepresentativeLabelKey]; ok && p != candidate && p.DeletionTimestamp == nil {
			_, err := r.patchMember(p, "labels", api.ScaleRepresentativeLabelKey, nil)
			return true, err
		}
		if p != candidate && p.DeletionTimestamp != nil && p.Labels[api.ScaleRepresentativeLabelKey] != "" {
			return false, nil
		}
	}
	if candidate != nil && candidate.Labels[api.ScaleRepresentativeLabelKey] != string(r.ms.UID) {
		_, err := r.patchMember(candidate, "labels", api.ScaleRepresentativeLabelKey, string(r.ms.UID))
		return true, err
	}
	return false, nil
}

func (r *hashRound) requeue() {
	r.enqueueModelServingAfter(r.ms, 100*time.Millisecond)
}
