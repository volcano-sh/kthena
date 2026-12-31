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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/bootstrap"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/podgroupmanager"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func hashMarker(ms *api.ModelServing, p *corev1.Pod, scope string) string {
	return utils.HashDeletionMarker(ms, p, scope)
}
func validHashMarker(ms *api.ModelServing, p *corev1.Pod, marker string) bool {
	return marker == hashMarker(ms, p, utils.HashGroupMarkerScope) || marker == hashMarker(ms, p, "role")
}

func (r *hashRound) patchMember(p *corev1.Pod, field, key string, value any) error {
	data, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": p.UID, "resourceVersion": p.ResourceVersion, field: map[string]any{key: value},
	}})
	if err != nil {
		return err
	}
	kind := writeRepresentative
	if key == api.HashDeletionAnnotationKey {
		kind = writeMark
	}
	expected, _ := value.(string)
	if !r.beginPodWrite(p, kind, expected) {
		return nil
	}
	_, err = r.kubeClientSet.CoreV1().Pods(p.Namespace).Patch(r.ctx, p.Name, types.MergePatchType, data, metav1.PatchOptions{})
	return r.endPodWrite(p, err)
}

func (r *hashRound) commitSeal(id string, targets map[types.UID]string) {
	if r.state.sealed == nil {
		r.state.sealed = map[types.UID]string{}
	}
	maps.Copy(r.state.sealed, targets)
	r.state.seal(id, targets)
}

// hashRetirement captures the immutable cohort identity and grant authorization for a
// retiring ServingGroup or Role instance. A delayed acknowledgement has the same effect as a 200.
type hashRetirement struct {
	// scope is the retiring epoch key ("g:<gid>" or "r:<gid>/<rid>"); unitID is the retiring gid or rid;
	// parentID and parentRevision identify the parent group when retiring a Role instance.
	scope, unitID, parentID, parentRevision string
	// targets maps Pod UID -> verified HashDeletionAnnotationKey marker value for every Pod in the retiring cohort.
	targets map[types.UID]string
	// grantKey is the pool key to credit with grant upon commitment (empty if no retire-first grant applies).
	grantKey string
	// grant holds the generation and revision authorized for the replacement after this retirement seals.
	grant hashGrant
}

// commitRetirement records a sealed retiring epoch, anchors the parent group if retiring a Role instance,
// clears loss records for the retiring unit, and registers any retire-first replacement grant.
func (r *hashRound) commitRetirement(m *hashRetirement) {
	r.commitSeal(m.scope, m.targets)
	if m.parentID != "" {
		if r.state.anchors == nil {
			r.state.anchors = map[string]string{}
		}
		r.state.anchors[m.parentID] = m.parentRevision
	}
	r.forgetLosses(m.parentID, m.unitID)
	if m.grantKey != "" && r.ms.Generation == m.grant.generation {
		if r.state.grants == nil {
			r.state.grants = map[string]hashGrant{}
		}
		r.state.grants[m.grantKey] = m.grant
	}
}

// retire seals the first unmarked Pod in candidate a's unit with HashDeletionAnnotationKey.
// The first successful marker commits the original cohort; an uncertain result retains
// the pending hashRetirement on the write receipt for readback verification.
func (r *hashRound) retire(a hashCandidate) error {
	g, u := a.parent, a.unit
	scope := "group"
	m := &hashRetirement{scope: groupScope(u.id), unitID: u.id, grantKey: a.grantKey, grant: hashGrant{generation: r.ms.Generation, revision: a.rev}}
	if g != nil {
		scope, m.scope = "role", roleScope(g.id, u.id)
		m.parentID, m.parentRevision = g.id, g.revision
	}
	targets := map[types.UID]string{}
	var first *corev1.Pod
	for _, p := range u.pods {
		if p.DeletionTimestamp == nil && r.state.sealed[p.UID] == "" {
			targets[p.UID] = hashMarker(r.ms, p, scope)
			if first == nil || r.retry != nil && r.retry.uid == p.UID {
				first = p
			}
		}
	}
	if first == nil {
		if len(u.pods) == 0 {
			// No physical UID remains to mark. A live, revalidated exit
			// releases only this process's retention obligation. A new
			// observation will fill any resulting shortage.
			if g == nil {
				delete(r.state.anchors, u.id)
			}
			r.forgetLosses(m.parentID, u.id)
			r.truncated = true
		}
		return nil
	}
	err := r.patchMember(first, "annotations", api.HashDeletionAnnotationKey, targets[first.UID])
	if receipt := r.state.inFlight[first.Name]; receipt != nil {
		m.targets = targets
		if receipt.retirement != nil {
			m = receipt.retirement // Never extend the cohort on retry.
		}
		if receipt.state == writeAccepted {
			r.commitRetirement(m)
			receipt.retirement = nil
		} else if receipt.state == writeDoubt {
			receipt.retirement = m
		}
	}
	return err
}

func (r *hashRound) forgetLosses(parent, id string) {
	for rid, loss := range r.state.losses {
		if parent == "" && loss.gid == id || parent != "" && rid == id {
			delete(r.state.losses, rid)
		}
	}
}

func (r *hashRound) finishExit(p *corev1.Pod) error {
	marker := r.state.sealed[p.UID]
	if marker == "" || p.DeletionTimestamp != nil {
		return nil
	}
	if p.Annotations[api.HashDeletionAnnotationKey] != marker {
		return r.patchMember(p, "annotations", api.HashDeletionAnnotationKey, marker)
	}
	if !r.beginPodWrite(p, writeDelete, "") {
		return nil
	}
	err := r.kubeClientSet.CoreV1().Pods(p.Namespace).Delete(r.ctx, p.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &p.UID, ResourceVersion: &p.ResourceVersion},
	})
	err = r.endPodWrite(p, err)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *hashRound) stillCurrent() error {
	if !r.guardRequest(false, nil) {
		return utils.ErrHashBatchFull
	}
	ms, err := r.modelServingClient.WorkloadV1alpha1().ModelServings(r.ms.Namespace).Get(r.ctx, r.ms.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if ms.UID != r.ms.UID || ms.Generation != r.ms.Generation || ms.DeletionTimestamp != nil || ms.Spec.ReplicaIdentity != api.ReplicaIdentityHash ||
		ms.Annotations[scheduling.QueueNameAnnotationKey] != r.ms.Annotations[scheduling.QueueNameAnnotationKey] {
		return fmt.Errorf("ModelServing %s changed during reconciliation", ms.Name)
	}
	return nil
}

// verifyDisruption re-reads the live ModelServing and Pod list immediately before committing
// a disruptive mutation (first deletion mark or image patch) to ensure budget inputs have not drifted.
func (r *hashRound) verifyDisruption() error {
	if err := r.stillCurrent(); err != nil {
		return err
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
			if version, ok := live[p.UID]; !ok || version != p.ResourceVersion {
				r.state.refreshPods = true
				return fmt.Errorf("Pod %s changed during planning", p.Name)
			}
			if reserved(p) != r.reserved(p) {
				r.state.refreshReservations = true
				return fmt.Errorf("eviction reservation changed during planning for Pod %s", p.Name)
			}
			delete(live, p.UID)
		}
	}
	if len(live) > 0 {
		r.state.refreshPods = true
		return fmt.Errorf("new Pods appeared during planning for %s", r.ms.Name)
	}
	return nil
}

func (r *hashRound) groupLayout(g *hashGroup) (*api.ModelServing, error) {
	layout, err := r.workload(g.revision)
	if err != nil {
		return nil, err
	}
	if g.updating && !r.roleMode {
		// The gang must use the same frozen demand as an SG patch.
		layout = layout.DeepCopy()
		for i := range layout.Spec.Template.Roles {
			role := &layout.Spec.Template.Roles[i]
			if pool := g.pools[role.Name]; pool != nil {
				n := int32(pool.n)
				role.Replicas = &n
			}
		}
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
					return nil, err
				}
				original, err := historicalRole(applied, x.role, x.revision)
				if err != nil {
					return nil, err
				}
				role.WorkerReplicas = min(role.WorkerReplicas, original.WorkerReplicas)
			}
		}
	}
	return layout, nil
}

// A candidate includes both partition directions, even a caller which can
// only start after its dependencies. No PG or Service exists at this point.
func (r *hashRound) actualPools(g *hashGroup, missingOnly bool) ([]bootstrap.PoolKey, error) {
	var pools []bootstrap.PoolKey
	for _, name := range slices.Sorted(maps.Keys(g.pools)) {
		if !bootstrap.InScope(r.ms, name) {
			continue
		}
		p := g.pools[name]
		for _, v := range []hashVersion{hashStable, hashTarget} {
			if p.quota(v) == 0 || missingOnly && (p.counts[v] >= p.quota(v) || p.active >= p.n) {
				continue
			}
			rev := p.target
			if v == hashStable {
				rev = p.stable
			}
			layout, err := r.workload(rev)
			if err != nil {
				return nil, err
			}
			pools = append(pools, bootstrap.PoolFor(layout, name))
		}
	}
	return pools, nil
}

func (r *hashRound) seedAdmitter() (*bootstrap.Admitter, error) {
	if !bootstrap.Enabled(r.ms) {
		return nil, nil
	}
	var observations []bootstrap.GroupObservation
	for _, g := range r.groups {
		if g.leaving {
			continue
		}
		missing, err := r.actualPools(g, true)
		if err != nil {
			return nil, err
		}
		observed := bootstrap.GroupObservation{Pools: missing}
		for _, x := range g.instances {
			if x.leaving || !bootstrap.InScope(r.ms, x.role) {
				continue
			}
			// A committed in-place change occupies its destination pool
			// before the first member's revision label switches. Count all
			// visible sources too, once per group in NewAdmitter.
			var pool bootstrap.PoolKey
			if g.updating || x.updating || len(x.pods) == 0 {
				dest, err := r.workload(x.revision)
				if err != nil {
					return nil, err
				}
				pool = bootstrap.PoolFor(dest, x.role)
				observed.Pools = append(observed.Pools, pool)
			} else {
				pool = bootstrap.PoolKey{Role: x.role, TemplateHash: utils.ObjectRoleTemplateHash(x.pods[0])}
			}
			// A witnessed whole-instance loss with a pending repair
			// consumes a seed, but cannot supply one.
			ready := x.ready && len(x.pods) > 0
			for _, p := range x.pods {
				source := bootstrap.PoolKey{Role: x.role, TemplateHash: utils.ObjectRoleTemplateHash(p)}
				observed.Pools = append(observed.Pools, source)
				ready = ready && source == pool && !inplace.InProgress(p)
			}
			if ready {
				observed.ReadyReplicas = append(observed.ReadyReplicas, pool)
			}
		}
		observations = append(observations, observed)
	}
	return bootstrap.NewAdmitter(r.ms, observations), nil
}

func (r *hashRound) ensureGroup(g *hashGroup) error {
	mgr, ok := r.podGroupManager.(podgroupmanager.HashManager)
	if !ok || !r.podGroupManager.HasPodGroupCRD() || r.ms.Spec.SchedulerName != "volcano" {
		return nil
	}
	layout, err := r.groupLayout(g)
	if err != nil {
		return err
	}
	return mgr.EnsureHashPodGroup(r.ctx, layout, g.id)
}

func (r *hashRound) planBirth(parent *hashGroup, role, rev string) (*hashBirth, error) {
	// The next batch may have a different size or ordering. Reuse the
	// original identity by pool and requested history, never by slot.
	key := poolKey(parent, role)
	desired := rev
	var pending *hashBirth
	for _, id := range slices.Sorted(maps.Keys(r.state.pending)) {
		b := r.state.pending[id]
		if b.pool == key && b.desired == rev && !r.reused[id] {
			pending = b
			break
		}
	}
	g := parent
	var pools []bootstrap.PoolKey
	if g == nil {
		gid := r.newGroupID()
		if pending != nil {
			gid = pending.gid
		}
		g = &hashGroup{hashUnit: hashUnit{id: gid}, name: utils.HashGroupName(r.ms.Name, gid), revision: rev, pools: map[string]*hashPool{}}
		if err := r.evaluateGroup(g); err != nil {
			return nil, err
		}
		for _, name := range slices.Sorted(maps.Keys(g.pools)) {
			p := g.pools[name]
			if p.n > 0 && p.deficit() == "" && r.ms.Spec.SchedulerName == "volcano" && r.ms.Spec.Template.GangPolicy != nil && r.ms.Spec.Template.GangPolicy.MinRoleReplicas[name] > 0 {
				r.block("GangDependencyBlocked", "explicit minimum requires blocked Role "+name)
				return nil, nil
			}
			if role == "" && p.deficit() != "" {
				role, rev = name, p.deficit()
			}
		}
		if role == "" {
			return nil, nil
		}
		if bootstrap.Enabled(r.ms) {
			var err error
			pools, err = r.actualPools(g, false)
			if err != nil {
				return nil, err
			}
		}
	}
	rid := r.newRoleID()
	if pending != nil && pending.gid == g.id && pending.revision == rev && pending.role == role {
		rid = pending.rid
		if r.reused == nil {
			r.reused = map[string]bool{}
		}
		r.reused[rid] = true
	}
	return &hashBirth{gid: g.id, rid: rid, role: role, revision: rev, generation: r.ms.Generation, pool: key, desired: desired, group: g, pools: pools}, nil
}

func (r *hashRound) newGroupID() string {
	for {
		gid := utils.NewInstanceID()
		if r.aux.groups[gid] || r.aux.observedGroups[gid] {
			continue
		}
		used := false
		for _, g := range r.groups {
			if g.id == gid {
				used = true
				break
			}
		}
		if !used {
			for _, b := range r.state.pending {
				if b.gid == gid {
					used = true
					break
				}
			}
		}
		if !used {
			return gid
		}
	}
}

func (r *hashRound) newRoleID() string {
	for {
		rid := utils.NewInstanceID()
		if r.state.pending[rid] != nil || r.aux.roles[rid] || r.aux.observedRoles[rid] {
			continue
		}
		used := false
		for _, g := range r.groups {
			for _, inst := range g.instances {
				if inst.id == rid {
					used = true
					break
				}
			}
			if used {
				break
			}
		}
		if !used {
			return rid
		}
	}
}

func (r *hashRound) birth(b *hashBirth) error {
	if r.state.pending == nil {
		r.state.pending = map[string]*hashBirth{}
	}
	if r.state.creating == nil {
		r.state.creating = map[string]bool{}
	}
	// Do not retain a previous round's object graph.
	identity := *b
	identity.group, identity.pools = nil, nil
	r.state.pending[b.rid] = &identity
	r.state.creating[b.rid] = true
	if err := r.ensureGroup(b.group); err != nil {
		return err
	}
	x := &hashReplica{hashUnit: hashUnit{id: b.rid}, role: b.role, revision: b.revision}
	return r.ensureMembers(b.group, x)
}

// Render against the applied revision, including the worker layout and
// plugins. A repair retains the instance ID and creates only absent ranks.
func (r *hashRound) ensureMembers(g *hashGroup, x *hashReplica) error {
	ms, err := r.workload(x.revision)
	if err != nil {
		return err
	}
	role, err := historicalRole(ms, x.role, x.revision)
	if err != nil {
		return err
	}
	hash, err := utils.RoleRevisionHash(ms, x.role)
	if err != nil {
		return err
	}
	chain, err := r.buildPluginChain(ms)
	if err != nil {
		return err
	}
	id := utils.HashRoleID(x.id)
	req := plugins.HookRequest{ModelServing: ms, ServingGroup: g.name, RoleName: x.role, RoleID: id,
		Role: role.DeepCopy(), KubeClient: r.kubeClientSet, Revision: x.revision, RoleTemplateHash: hash}
	if chain != nil {
		if err := chain.OnRoleSync(r.ctx, &req); err != nil {
			return err
		}
	}
	for rank := 0; rank <= int(role.WorkerReplicas); rank++ {
		if x.ranks[rank] != nil {
			continue
		}
		if r.writes >= hashMaxWrites {
			r.truncated = true
			break
		}
		var p *corev1.Pod
		if rank == 0 {
			p = utils.GenerateEntryPod(role, ms, g.name, id, x.revision, hash)
		} else {
			p = utils.GenerateWorkerPod(role, ms, g.name, id, rank, x.revision, hash)
		}
		if p == nil {
			return fmt.Errorf("cannot render rank %d of %s", rank, id)
		}
		p.Labels[api.RankLabelKey] = strconv.Itoa(rank)
		r.podGroupManager.AnnotatePodWithPodGroup(p, ms, g.name, id)
		if chain != nil {
			req.Pod, req.IsEntry = p, rank == 0
			if err := chain.OnPodCreate(r.ctx, &req); err != nil {
				return err
			}
		}
		if p.Labels[api.RankLabelKey] != strconv.Itoa(rank) || !utils.HasHashGroupIdentity(p, ms, g.id) ||
			utils.GetRoleID(p) != id || utils.GetRoleName(p) != x.role || utils.ObjectRevision(p) != x.revision ||
			utils.ObjectRoleTemplateHash(p) != hash || p.Annotations[api.HashDeletionAnnotationKey] != "" {
			return fmt.Errorf("plugin changed reserved identity of Pod %s", p.Name)
		}
		if !r.beginPodWrite(p, writeCreate, x.revision) {
			continue
		}
		created, err := r.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(r.ctx, p, metav1.CreateOptions{})
		if err = r.endPodWrite(p, err); err != nil {
			return err
		}
		r.state.inFlight[p.Name].uid = created.UID
	}
	return nil
}

// One entry per group is selected by /scale. Remove an old representative
// before installing its successor, even if the old entry is terminating.
func (r *hashRound) representative(g *hashGroup) (*corev1.Pod, any) {
	var candidate, incumbent *corev1.Pod
	bestRole, ready := len(r.ms.Spec.Template.Roles), false
	for _, x := range g.instances {
		p := x.ranks[0]
		if p == nil || x.leaving || g.leaving || p.DeletionTimestamp != nil {
			continue
		}
		if p.Labels[api.ScaleRepresentativeLabelKey] == string(r.ms.UID) {
			if x.ready {
				candidate, ready = p, true
				break
			}
			incumbent = p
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
	if !ready && incumbent != nil {
		candidate = incumbent
	}
	for _, p := range g.pods {
		if _, ok := p.Labels[api.ScaleRepresentativeLabelKey]; ok && p != candidate {
			return p, nil
		}
	}
	if candidate != nil && candidate.Labels[api.ScaleRepresentativeLabelKey] != string(r.ms.UID) {
		return candidate, string(r.ms.UID)
	}
	return nil, nil
}
