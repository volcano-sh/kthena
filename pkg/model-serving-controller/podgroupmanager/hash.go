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
	EnsureHashPodGroup(ctx context.Context, ms *workload.ModelServing, gid string) error
	CleanupHashPodGroups(ctx context.Context, ms *workload.ModelServing, keepGroups map[string]bool) (bool, error)
}

func matchesHashPodGroup(pg *scheduling.PodGroup, ms *workload.ModelServing, gid string) bool {
	return utils.HasHashGroupIdentity(pg, ms, gid) &&
		pg.Name == pg.Labels[workload.GroupNameLabelKey] &&
		pg.Annotations[scheduling.KubeGroupNameAnnotationKey] == pg.Name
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
	pg, err := groups.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// The scheduler groups Pods by namespace/name, even across owners.
		// Recreate a missing PG only for an unambiguous group.
		if err := m.checkHashGroupMembers(ctx, ms, name, gid); err != nil {
			return err
		}
		desired := m.newPodGroup(ms, name)
		desired.Labels[workload.GroupInstanceIDLabelKey] = gid
		pg, err = groups.Create(ctx, desired, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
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
		_, err = groups.Update(ctx, updated, metav1.UpdateOptions{})
	}
	return err
}

func (m *Manager) checkHashGroupMembers(ctx context.Context, ms *workload.ModelServing, name, gid string) error {
	pods, err := m.kubeClient.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		group := p.Annotations[scheduling.KubeGroupNameAnnotationKey]
		if group != name && p.Labels[workload.GroupNameLabelKey] != name && p.Labels[workload.GroupInstanceIDLabelKey] != gid {
			continue
		}
		rid := p.Labels[workload.RoleInstanceIDLabelKey]
		if group != name || !utils.HasHashGroupIdentity(p, ms, gid) || !utils.ValidInstanceID(rid) ||
			utils.GetRoleName(p) == "" || utils.HashRoleID(utils.GetRoleName(p), rid) != utils.GetRoleID(p) ||
			p.Annotations[batch.TaskSpecKey] != utils.GetRoleID(p) {
			return fmt.Errorf("Pod %s/%s has a conflicting reference to PodGroup %s", ms.Namespace, p.Name, name)
		}
	}
	return nil
}

// CleanupHashPodGroups runs after dedicated Service cleanup. keepGroups includes
// live groups and in-flight reservations (including an empty group changing its
// last Role). A true result means the parent should reobserve the resources.
func (m *Manager) CleanupHashPodGroups(ctx context.Context, ms *workload.ModelServing, keepGroups map[string]bool) (bool, error) {
	if !m.shouldCreatePodGroup(ms) || ms.DeletionTimestamp != nil || ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash {
		return false, nil
	}
	groups := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace)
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
		if err := groups.Delete(ctx, pg.Name, opts); err != nil && !apierrors.IsNotFound(err) {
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
