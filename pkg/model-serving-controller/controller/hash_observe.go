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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/podgroupmanager"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// hashAuxiliary holds the auxiliary resource snapshot (ControllerRevisions, Services, and PodGroups)
// observed in one reconcile round. Cleanup may only delete an original UID from allowed,
// even if a live LIST discovers another orphan later.
type hashAuxiliary struct {
	// history lists all ControllerRevisions observed for the ModelServing in this round.
	history []*appsv1.ControllerRevision
	// references maps ControllerRevision name -> true when referenced by any live Pod, status pointer, or pending birth.
	references map[string]bool
	// groups maps ServingGroup ID (gid) -> true for ServingGroups still referenced by live Pods or anchors.
	groups map[string]bool
	// roles maps Role instance ID (rid) -> true for Role instances still referenced by live Pods or pending births.
	roles map[string]bool
	// observedGroups and observedRoles track all group/role IDs currently held by observed auxiliary Services/PodGroups
	// (including terminating or orphan tail objects) so fresh ID allocation avoids collisions while cleanup runs.
	observedGroups map[string]bool
	observedRoles  map[string]bool
	// allowed maps auxiliary object UID (Service or PodGroup) -> object name authorized for tail deletion in this round.
	allowed map[types.UID]string
	// serviceTail, pgTail, and historyTail indicate whether orphan Services, PodGroups, or old revisions remain.
	serviceTail, pgTail, historyTail bool
	// serviceWork and pgWork indicate whether immediate tail cleanup work can be dispatched in this round.
	serviceWork, pgWork bool
}

// pending reports whether any Service or PodGroup tail cleanup is still outstanding.
func (a *hashAuxiliary) pending() bool { return a.serviceTail || a.pgTail }

// inspectRevisions lists ControllerRevisions for r.ms (using live API fallback when refreshHistory is set),
// decodes historical revision snapshots, and sets r.target.
// Returns (needsBind=true, nil) when a new ControllerRevision must be created before reconciling.
func (r *hashRound) inspectRevisions() (bool, error) {
	data, err := utils.BuildRevisionData(r.ms)
	if err != nil {
		return false, err
	}
	selector := labels.SelectorFromSet(labels.Set{utils.ControllerRevisionLabelKey: r.ms.Name})
	if r.initialSync.Load() {
		if r.revisionsInformer == nil || !r.revisionsInformer.HasSynced() {
			return false, fmt.Errorf("ControllerRevision cache is not ready")
		}
		err = cache.ListAllByNamespace(r.revisionsInformer.GetIndexer(), r.ms.Namespace, selector, func(obj any) {
			r.aux.history = append(r.aux.history, obj.(*appsv1.ControllerRevision))
		})
		if err != nil {
			return false, err
		}
	}
	if !r.initialSync.Load() || r.state.refreshHistory {
		// Bind or GC may have succeeded with no watch delivery. Retain
		// the live read until the revision cache catches up.
		seen := make(map[string]*appsv1.ControllerRevision, len(r.aux.history))
		for _, cr := range r.aux.history {
			seen[cr.Name] = cr
		}
		r.aux.history = nil
		if !r.guardRequest(false, nil) {
			return false, utils.ErrHashBatchFull
		}
		list, err := r.kubeClientSet.AppsV1().ControllerRevisions(r.ms.Namespace).List(r.ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return false, err
		}
		fresh := len(seen) == len(list.Items)
		for i := range list.Items {
			cr := &list.Items[i]
			cached := seen[cr.Name]
			fresh = fresh && cached != nil && cr.UID == cached.UID && cr.ResourceVersion == cached.ResourceVersion && cr.Revision == cached.Revision
			r.aux.history = append(r.aux.history, cr)
		}
		r.state.refreshHistory = r.initialSync.Load() && !fresh
	}
	latest, match, _ := utils.FindModelServingRevision(r.ms, data, r.aux.history)
	if match == nil || latest != match {
		return true, nil
	}
	r.target = match.Labels[utils.ControllerRevisionRevisionLabelKey]
	if match.DeletionTimestamp != nil {
		return false, fmt.Errorf("revision %s is terminating", match.Name)
	}
	for _, cr := range r.aux.history {
		rev := cr.Labels[utils.ControllerRevisionRevisionLabelKey]
		if rev != "" && cr.Name == utils.GenerateControllerRevisionName(r.ms.Name, rev) && metav1.IsControlledBy(cr, r.ms) {
			r.history.snapshots[rev] = r.history.decode(cr)
		}
	}
	if err := r.history.snapshots[r.target].err; err != nil {
		return false, err
	}
	r.workloads[r.target] = r.ms
	return false, nil
}

// observeReservations reads the eviction tracker ConfigMap for r.ms (with live API fallback when
// refreshReservations is set) and returns a predicate reporting whether a Pod is currently reserved.
func (r *hashRound) observeReservations() (func(*corev1.Pod) bool, error) {
	if r.trackersInformer == nil || !r.initialSync.Load() || r.ms.Spec.RolloutStrategy == nil || r.ms.Spec.RolloutStrategy.EvictionStrategy == nil {
		return r.readReservations()
	}
	obj, exists, err := r.trackersInformer.GetIndexer().GetByKey(r.ms.Namespace + "/" + utils.HashTrackerName(r.ms.Name))
	if err != nil {
		return nil, err
	}
	var tracker *corev1.ConfigMap
	if exists {
		tracker = obj.(*corev1.ConfigMap)
	}
	if r.state.refreshReservations {
		if !r.guardRequest(false, nil) {
			return nil, utils.ErrHashBatchFull
		}
		live, err := r.kubeClientSet.CoreV1().ConfigMaps(r.ms.Namespace).Get(r.ctx, utils.HashTrackerName(r.ms.Name), metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			r.state.refreshReservations = exists
			tracker = nil
		case err != nil:
			return nil, err
		default:
			r.state.refreshReservations = tracker == nil || tracker.UID != live.UID || tracker.ResourceVersion != live.ResourceVersion
			tracker = live
		}
	}
	if tracker == nil {
		return func(*corev1.Pod) bool { return false }, nil
	}
	reserved, expires, err := r.hashTrackerSnapshot(r.ms, tracker, r.now)
	r.wakeAt(expires)
	return reserved, err
}

func sameAuxiliary[T metav1.Object](a, b map[string]T) bool {
	return maps.EqualFunc(a, b, func(x, y T) bool {
		return x.GetUID() == y.GetUID() && x.GetResourceVersion() == y.GetResourceVersion()
	})
}

// readAuxiliary lists Headless Services and Volcano PodGroups belonging to r.ms, falling back to live
// API LISTs when initialSync is false or state.refreshAux is set.
// Returns maps of Service name -> *corev1.Service and PodGroup name -> *scheduling.PodGroup.
func (r *hashRound) readAuxiliary() (map[string]*corev1.Service, map[string]*scheduling.PodGroup, error) {
	selector := labels.SelectorFromSet(labels.Set{api.ModelServingNameLabelKey: r.ms.Name})
	services := map[string]*corev1.Service{}
	groups := map[string]*scheduling.PodGroup{}
	if r.initialSync.Load() {
		items, err := r.servicesLister.Services(r.ms.Namespace).List(selector)
		if err != nil {
			return nil, nil, err
		}
		for _, s := range items {
			services[s.Name] = s
		}
	}
	if r.podGroupManager.HasPodGroupCRD() {
		informer := r.podGroupManager.GetPodGroupInformer()
		if informer == nil || !informer.HasSynced() {
			return nil, nil, fmt.Errorf("PodGroup cache is not ready")
		}
		err := cache.ListAllByNamespace(informer.GetIndexer(), r.ms.Namespace, selector, func(obj any) { pg := obj.(*scheduling.PodGroup); groups[pg.Name] = pg })
		if err != nil {
			return nil, nil, err
		}
	}
	if r.initialSync.Load() && !r.state.refreshAux {
		return services, groups, nil
	}
	if !r.guardRequest(false, nil) {
		return nil, nil, utils.ErrHashBatchFull
	}
	items, err := r.kubeClientSet.CoreV1().Services(r.ms.Namespace).List(r.ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, nil, err
	}
	live := map[string]*corev1.Service{}
	for i := range items.Items {
		s := &items.Items[i]
		live[s.Name] = s
	}
	fresh := sameAuxiliary(services, live)
	if r.state.refreshAux && r.podGroupManager.HasPodGroupCRD() {
		mgr, ok := r.podGroupManager.(podgroupmanager.HashManager)
		if !ok {
			return nil, nil, fmt.Errorf("missing PodGroup manager")
		}
		liveGroups, err := mgr.ListHashPodGroups(r.ctx, r.ms)
		if err != nil {
			return nil, nil, err
		}
		fresh = fresh && sameAuxiliary(groups, liveGroups)
		groups = liveGroups
	}
	r.state.refreshAux = r.initialSync.Load() && !fresh
	return live, groups, nil
}

func (r *hashRound) observeAuxiliary() error {
	a := &r.aux
	a.allowed = map[types.UID]string{}
	a.groups, a.roles = map[string]bool{}, map[string]bool{}
	a.observedGroups, a.observedRoles = map[string]bool{}, map[string]bool{}
	used := map[string]bool{r.target: true, r.ms.Status.CurrentRevision: true, r.ms.Status.UpdateRevision: true}
	a.references = used
	for _, grant := range r.state.grants {
		if grant.generation == r.ms.Generation {
			used[grant.revision] = true
		}
	}
	for _, loss := range r.state.losses {
		used[loss.revision] = true
	}
	for _, rev := range r.state.anchors {
		used[rev] = true
	}
	for _, rev := range r.ms.Status.RoleCurrentRevisions {
		used[rev] = true
	}
	for _, g := range r.groups {
		a.groups[g.id] = true
		used[g.revision] = true
		for _, x := range g.instances {
			a.roles[x.id] = true
			used[x.revision] = true
			for _, pod := range x.pods {
				used[utils.ObjectRevision(pod)] = true
				if s := inplace.StateOf(pod); s.InProgress() {
					used[s.Revision] = true
				}
			}
		}
	}
	for key, b := range r.state.pending {
		unconfirmed := slices.ContainsFunc(r.doubts, func(q *hashReceipt) bool { return q.kind == writeCreate && q.rid == b.rid })
		if a.roles[b.rid] || (b.generation != r.ms.Generation || r.pool.n == 0) && !unconfirmed {
			delete(r.state.pending, key)
			continue
		}
		used[b.revision] = true
		a.groups[b.gid], a.roles[b.rid] = true, true
	}
	for _, q := range r.doubts {
		a.groups[q.gid], a.roles[q.rid] = true, true
		if q.kind == writeCreate || q.kind == writeStart || q.kind == writeFinish {
			used[q.value] = true
		}
	}
	services, groups, err := r.readAuxiliary()
	if err != nil {
		return err
	}
	if err := r.checkCleanup(services, groups); err != nil {
		return err
	}
	for _, s := range services {
		if !metav1.IsControlledBy(s, r.ms) {
			continue
		}
		used[utils.ObjectRevision(s)] = true
		rid := utils.GetRoleID(s)
		gid, _ := utils.HashGroupID(r.ms.Name, s.Labels[api.GroupNameLabelKey])
		if gid != "" {
			a.observedGroups[gid] = true
		}
		if rid != "" {
			a.observedRoles[rid] = true
		}
		if s.Labels[plugins.HeadlessServicePluginLabelKey] == plugins.HeadlessServicePluginName && !a.roles[rid] {
			a.serviceTail = true
			a.allowed[s.UID] = roleScope(gid, rid)
			_, pending := r.state.cleaning[s.UID]
			if pending {
				a.roles[rid] = true // do not resend while the UID is unsettled
			} else if s.DeletionTimestamp == nil {
				a.serviceWork = true
			}
		}
	}
	for _, pg := range groups {
		gid, _ := utils.HashGroupID(r.ms.Name, pg.Labels[api.GroupNameLabelKey])
		if metav1.IsControlledBy(pg, r.ms) {
			if gid != "" {
				a.observedGroups[gid] = true
			}
			if !a.groups[gid] {
				a.pgTail = true
				a.allowed[pg.UID] = groupScope(gid)
				_, pending := r.state.cleaning[pg.UID]
				if pending {
					a.groups[gid] = true
				} else if pg.DeletionTimestamp == nil {
					a.pgWork = true
				}
			}
		}
	}
	var unused []*appsv1.ControllerRevision
	for _, cr := range a.history {
		if metav1.IsControlledBy(cr, r.ms) && !used[utils.ObjectRevision(cr)] && cr.DeletionTimestamp == nil {
			unused = append(unused, cr)
		}
	}
	for _, cr := range utils.ExcessHashHistory(r.ms, unused) {
		a.allowed[cr.UID] = "history"
		a.historyTail = true
	}
	for _, g := range r.groups {
		if g.guard != nil || g.leaving || r.pool.n == 0 {
			continue
		}
		if mgr, ok := r.podGroupManager.(interface {
			InspectHashPodGroups(*api.ModelServing, string, *scheduling.PodGroup) bool
		}); ok {
			layout, err := r.groupLayout(g)
			if err != nil {
				return err
			}
			g.auxMissing = !mgr.InspectHashPodGroups(layout, g.id, groups[g.name])
		}
		g.serviceMissing = map[string]bool{}
		for _, x := range g.instances {
			if x.leaving || len(r.ms.Spec.Plugins) == 0 {
				continue
			}
			ms, err := r.workload(x.revision)
			if err != nil {
				return err
			}
			role, err := historicalRole(ms, x.role, x.revision)
			if err != nil {
				return err
			}
			if role.WorkerTemplate == nil {
				continue
			}
			hash, err := utils.RoleRevisionHash(ms, x.role)
			if err != nil {
				return err
			}
			req := &plugins.HookRequest{ModelServing: ms, ServingGroup: g.name, RoleName: x.role, RoleID: utils.HashRoleID(x.id),
				Role: role.DeepCopy(), Revision: x.revision, RoleTemplateHash: hash}
			if !plugins.InspectHashServices(req, services) {
				g.serviceMissing[x.id] = true
			}
		}
	}
	return nil
}

func (r *hashRound) guardRequest(write bool, deleting metav1.Object) bool {
	r.lastRequestWrite = write
	if !write {
		if r.reads >= hashMaxReads {
			r.truncated = true
			return false
		}
		r.reads++
		return true
	}
	if !r.canWrite() {
		return false
	}
	if deleting != nil {
		// Each auxiliary deletion is a distinct logical authorization.
		if r.writes >= hashMaxActions {
			r.truncated = true
			return false
		}
		if _, ok := r.aux.allowed[deleting.GetUID()]; !ok {
			r.truncated = true
			return false
		}
	}
	r.writes++
	return true
}

type hashCleanupReceipt struct {
	scope, name string
	service     bool
	recheck     time.Time
}

func (r *hashRound) recordCleanup(obj metav1.Object, err error) {
	if rejectedHashWrite(err) {
		return
	}
	scope := r.aux.allowed[obj.GetUID()]
	if r.state.cleaning == nil {
		r.state.cleaning = map[types.UID]hashCleanupReceipt{}
	}
	_, service := obj.(*corev1.Service)
	at := r.now.Add(hashWatchFallback)
	if err != nil {
		at = r.now.Add(time.Second)
	}
	r.state.cleaning[obj.GetUID()] = hashCleanupReceipt{scope: scope, name: obj.GetName(), service: service, recheck: at}
	r.state.seal(scope, nil)
	r.state.retiringEpochs[scope].cleanupInFlight = true
	r.wakeAt(at)
}

// Only a previously issued request can keep an old epoch alive. A failed
// delete followed by a late Pod must not pin the parent in SealGuard.
func (r *hashRound) checkCleanup(services map[string]*corev1.Service, groups map[string]*scheduling.PodGroup) error {
	// Process expired receipts in deterministic pages. Leave capacity
	// for live revalidation of other work, even with many finalizers.
	for _, uid := range slices.Sorted(maps.Keys(r.state.cleaning)) {
		receipt := r.state.cleaning[uid]
		var obj metav1.Object
		if receipt.service {
			if s := services[receipt.name]; s != nil {
				obj = s
			}
		} else if pg := groups[receipt.name]; pg != nil {
			obj = pg
		}
		if obj == nil || obj.GetUID() != uid {
			delete(r.state.cleaning, uid)
			continue
		}
		if !receipt.recheck.After(r.now) && r.reads >= hashMaxReads/2 {
			r.truncated = true
		} else if !receipt.recheck.After(r.now) {
			var err error
			if receipt.service {
				if !r.guardRequest(false, nil) {
					return utils.ErrHashBatchFull
				}
				obj, err = r.kubeClientSet.CoreV1().Services(r.ms.Namespace).Get(r.ctx, receipt.name, metav1.GetOptions{})
			} else {
				mgr, ok := r.podGroupManager.(podgroupmanager.HashManager)
				if !ok {
					return fmt.Errorf("missing PodGroup manager")
				}
				obj, err = mgr.GetHashPodGroup(r.ctx, r.ms.Namespace, receipt.name)
			}
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			if apierrors.IsNotFound(err) || obj.GetUID() != uid {
				r.state.refreshAux = r.initialSync.Load()
				if receipt.service {
					delete(services, receipt.name)
				} else {
					delete(groups, receipt.name)
				}
				delete(r.state.cleaning, uid)
				continue
			}
			if obj.GetDeletionTimestamp() == nil {
				delete(r.state.cleaning, uid)
				continue
			}
			receipt.recheck = r.now.Add(hashWatchFallback)
			r.state.cleaning[uid] = receipt
		}
		r.wakeAt(receipt.recheck)
	}
	// Commit the new flags only after all readbacks succeeded. Otherwise
	// a failed GET could release a seal before the next Pod observation.
	for _, ep := range r.state.retiringEpochs {
		ep.cleanupInFlight = false
	}
	for _, receipt := range r.state.cleaning {
		if ep := r.state.retiringEpochs[receipt.scope]; ep != nil {
			ep.cleanupInFlight = true
		}
	}
	before := len(r.state.retiringEpochs)
	r.reconcileRetiringEpochs()
	if len(r.state.retiringEpochs) != before {
		r.truncated = true // reproject a late Pod in its new epoch
	}
	return nil
}

func (r *hashRound) cleanupAuxiliary() error {
	before := r.writes
	var err error
	if r.aux.serviceWork {
		_, err = plugins.CleanupHashServices(r.ctx, r.kubeClientSet, r.ms, r.aux.roles)
	} else if mgr, ok := r.podGroupManager.(podgroupmanager.HashManager); ok {
		_, err = mgr.CleanupHashPodGroups(r.ctx, r.ms, r.aux.groups)
	}
	if before == r.writes && err == nil {
		// A foreign reference outside the label-filtered informer needs a
		// live recheck. Do not let that tail monopolize Resume meanwhile.
		r.state.refreshAux = r.initialSync.Load()
		r.state.tailRetry = r.now.Add(30 * time.Second)
		r.wakeAt(r.state.tailRetry)
		r.truncated = true
	}
	return err
}
