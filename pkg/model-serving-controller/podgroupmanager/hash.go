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

package podgroupmanager

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// HashManager manages group-scoped resources separately from ordinal cleanup.
type HashManager interface {
	ListHashPodGroups(ctx context.Context, ms *workload.ModelServing) (map[string]*scheduling.PodGroup, error)
	GetHashPodGroup(ctx context.Context, namespace, name string) (*scheduling.PodGroup, error)
	EnsureHashPodGroup(ctx context.Context, ms *workload.ModelServing, gid string) error
	CleanupHashPodGroups(ctx context.Context, ms *workload.ModelServing, keepGroups map[string]bool) (bool, error)
}

func matchesHashPodGroup(pg *scheduling.PodGroup, ms *workload.ModelServing, gid string) bool {
	return utils.HasHashGroupIdentity(pg, ms, gid) &&
		pg.Name == pg.Labels[workload.GroupNameLabelKey] &&
		pg.Annotations[scheduling.KubeGroupNameAnnotationKey] == pg.Name
}

// ListHashPodGroups revalidates a stale informer after a missing watch.
func (m *Manager) ListHashPodGroups(ctx context.Context, ms *workload.ModelServing) (map[string]*scheduling.PodGroup, error) {
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return nil, err
	}
	items, err := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{workload.ModelServingNameLabelKey: ms.Name}.String()})
	if err != nil {
		return nil, err
	}
	groups := make(map[string]*scheduling.PodGroup, len(items.Items))
	for i := range items.Items {
		pg := &items.Items[i]
		groups[pg.Name] = pg
	}
	return groups, nil
}

// GetHashPodGroup rechecks a pending deletion after its watch deadline.
func (m *Manager) GetHashPodGroup(ctx context.Context, namespace, name string) (*scheduling.PodGroup, error) {
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return nil, err
	}
	return m.volcanoClient.SchedulingV1beta1().PodGroups(namespace).Get(ctx, name, metav1.GetOptions{})
}

// EnsureHashPodGroup uses the layout selected by the parent for this group.
// A concurrent create must pass the same ownership checks as a live GET.
func (m *Manager) EnsureHashPodGroup(ctx context.Context, ms *workload.ModelServing, gid string) error {
	if !m.shouldCreatePodGroup(ms) {
		return nil
	}
	if ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash || ms.UID == "" || ms.DeletionTimestamp != nil || !utils.ValidInstanceID(gid) {
		return fmt.Errorf("cannot ensure PodGroup for invalid Hash group %q", gid)
	}
	name := utils.HashGroupName(ms.Name, gid)
	groups := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace)
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return err
	}
	pg, err := groups.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// The scheduler groups Pods by namespace/name, even across owners.
		// Recreate a missing PG only for an unambiguous group.
		if err := m.checkHashGroupMembers(ctx, ms, name, gid); err != nil {
			return err
		}
		desired := m.newPodGroup(ms, name)
		desired.Labels[workload.GroupInstanceIDLabelKey] = gid
		if err := utils.HashRequest(ctx, true, nil); err != nil {
			return err
		}
		pg, err = groups.Create(ctx, desired, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			if err := utils.HashRequest(ctx, false, nil); err != nil {
				return err
			}
			pg, err = groups.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return err
	}
	if !matchesHashPodGroup(pg, ms, gid) || pg.DeletionTimestamp != nil {
		return fmt.Errorf("PodGroup %s/%s is terminating or has a conflicting identity", ms.Namespace, name)
	}
	updated := pg.DeepCopy()
	m.applyRequirements(ms, updated)
	if hasPodGroupChanged(pg, updated) {
		if err := utils.HashRequest(ctx, true, nil); err != nil {
			return err
		}
		_, err = groups.Update(ctx, updated, metav1.UpdateOptions{})
	}
	return err
}

type memberIndexKey struct{}

type hashMemberIndex struct {
	namespace string
	byRef     map[string][]*corev1.Pod
}

// WithHashMemberSnapshot shares one live namespace check across the serial
// PodGroup creations of a single authorized batch. It must not span rounds.
func WithHashMemberSnapshot(ctx context.Context) context.Context {
	return context.WithValue(ctx, memberIndexKey{}, &hashMemberIndex{})
}

func (m *Manager) checkHashGroupMembers(ctx context.Context, ms *workload.ModelServing, name, gid string) error {
	index, ok := ctx.Value(memberIndexKey{}).(*hashMemberIndex)
	if !ok {
		index = &hashMemberIndex{}
	}
	if index.byRef == nil || index.namespace != ms.Namespace {
		if err := utils.HashRequest(ctx, false, nil); err != nil {
			return err
		}
		pods, err := m.kubeClient.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		index.namespace = ms.Namespace
		index.byRef = make(map[string][]*corev1.Pod)
		for i := range pods.Items {
			p := &pods.Items[i]
			for _, ref := range []string{p.Annotations[scheduling.KubeGroupNameAnnotationKey], p.Labels[workload.GroupNameLabelKey], p.Labels[workload.GroupInstanceIDLabelKey]} {
				if ref != "" {
					index.byRef[ref] = append(index.byRef[ref], p)
				}
			}
		}
	}
	for _, ref := range []string{name, gid} {
		for _, p := range index.byRef[ref] {
			rid := p.Labels[workload.RoleInstanceIDLabelKey]
			if p.Annotations[scheduling.KubeGroupNameAnnotationKey] != name || !utils.HasHashGroupIdentity(p, ms, gid) || !utils.ValidInstanceID(rid) ||
				utils.GetRoleName(p) == "" || utils.HashRoleID(utils.GetRoleName(p), rid) != utils.GetRoleID(p) ||
				p.Annotations[batch.TaskSpecKey] != utils.GetRoleID(p) {
				return fmt.Errorf("Pod %s/%s has a conflicting reference to PodGroup %s", ms.Namespace, p.Name, name)
			}
		}
	}
	return nil
}

// CleanupHashPodGroups runs after dedicated Service cleanup. keepGroups includes
// live groups and in-flight reservations (including an empty group changing its
// last Role). A true result means the parent should reobserve the resources.
func (m *Manager) CleanupHashPodGroups(ctx context.Context, ms *workload.ModelServing, keepGroups map[string]bool) (bool, error) {
	if !m.HasPodGroupCRD() || ms.DeletionTimestamp != nil || ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash {
		return false, nil
	}
	// A scheduler change is forbidden for Hash. Older objects may still
	// carry an orphaned PG. Only inspect such a tail when the PG informer
	// actually observed it, leaving the no-PG path free of API calls.
	if !m.shouldCreatePodGroup(ms) {
		informer := m.GetPodGroupInformer()
		if informer == nil || !informer.HasSynced() {
			return false, nil
		}
	}
	groups := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace)
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return false, err
	}
	list, err := groups.List(ctx, metav1.ListOptions{LabelSelector: labels.Set{workload.ModelServingNameLabelKey: ms.Name}.String()})
	if err != nil {
		return false, err
	}
	var candidates []*scheduling.PodGroup
	for i := range list.Items {
		pg := &list.Items[i]
		if !metav1.IsControlledBy(pg, ms) {
			continue
		}
		gid := pg.Labels[workload.GroupInstanceIDLabelKey]
		if pg.UID == "" || !matchesHashPodGroup(pg, ms, gid) {
			return false, fmt.Errorf("PodGroup %s/%s has invalid Hash identity", ms.Namespace, pg.Name)
		}
		if !keepGroups[gid] {
			candidates = append(candidates, pg)
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	references, err := m.hashGroupReferences(ctx, ms.Namespace)
	if err != nil {
		return false, err
	}
	deleted := 0
	for _, pg := range candidates {
		if pg.DeletionTimestamp != nil || references[pg.Name] || references[pg.Labels[workload.GroupInstanceIDLabelKey]] {
			continue
		}
		opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pg.UID, ResourceVersion: &pg.ResourceVersion}}
		err := utils.DeleteHashAuxiliary(ctx, pg, func() error {
			return groups.Delete(ctx, pg.Name, opts)
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return true, err
		}
		deleted++
		if deleted == 16 {
			break
		}
	}
	return true, nil
}

// References include terminating members and objects with unknown ownership.
// In particular an annotation-only Pod need not carry any ModelServing labels.
func (m *Manager) hashGroupReferences(ctx context.Context, namespace string) (map[string]bool, error) {
	refs := make(map[string]bool)
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return nil, err
	}
	services, err := m.kubeClient.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for i := range services.Items {
		s := &services.Items[i]
		refs[s.Labels[workload.GroupNameLabelKey]] = true
		refs[s.Labels[workload.GroupInstanceIDLabelKey]] = true
		refs[s.Spec.Selector[workload.GroupNameLabelKey]] = true
		refs[s.Spec.Selector[workload.GroupInstanceIDLabelKey]] = true
	}
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return nil, err
	}
	pods, err := m.kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		refs[p.Annotations[scheduling.KubeGroupNameAnnotationKey]] = true
		refs[p.Labels[workload.GroupNameLabelKey]] = true
		refs[p.Labels[workload.GroupInstanceIDLabelKey]] = true
	}
	return refs, nil
}

// InspectHashPodGroups compares the same projected requirements as the
// writer, without copying anything back into the informer.
func (m *Manager) InspectHashPodGroups(ms *workload.ModelServing, gid string, pg *scheduling.PodGroup) bool {
	if !m.shouldCreatePodGroup(ms) {
		return true
	}
	if pg == nil || pg.DeletionTimestamp != nil || !matchesHashPodGroup(pg, ms, gid) {
		return false
	}
	desired := pg.DeepCopy()
	m.applyRequirements(ms, desired)
	return !hasPodGroupChanged(pg, desired)
}
