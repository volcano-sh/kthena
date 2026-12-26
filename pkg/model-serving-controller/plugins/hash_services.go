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

package plugins

import (
	"context"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// validHashRoleRequest checks that req carries a valid, non-deleting Hash ModelServing,
// Role metadata, revision/template hashes, and single-ID group/role identifiers.
func validHashRoleRequest(req *HookRequest) bool {
	ms := req.ModelServing
	_, ok := utils.HashGroupID(ms.Name, req.ServingGroup)
	return ms.UID != "" && ms.DeletionTimestamp == nil &&
		req.RoleName != "" && req.RoleName == req.Role.Name &&
		req.Revision != "" && req.RoleTemplateHash != "" &&
		ok && utils.ValidInstanceID(req.RoleID)
}

func managedHashService(s *corev1.Service, ms *workload.ModelServing, group, role, id string) bool {
	gid, ok := utils.HashGroupID(ms.Name, group)
	entry := utils.HashPodName(group, id, 0)
	return ok && utils.HasHashGroupIdentity(s, ms, gid) && utils.ValidInstanceID(id) &&
		s.Labels[workload.GroupNameLabelKey] == group && s.Labels[workload.RoleLabelKey] == role &&
		s.Labels[workload.RoleIDKey] == id &&
		s.Labels[HeadlessServicePluginLabelKey] == HeadlessServicePluginName &&
		utils.ObjectRevision(s) != "" && utils.ObjectRoleTemplateHash(s) != "" &&
		s.Spec.ClusterIP == corev1.ClusterIPNone &&
		(s.Name == entry || s.Name == DiscoveryServiceName(entry))
}

// CleanupHashServices removes dedicated Services only after all of an instance's
// members are gone. keepRoles includes requests whose outcome is still unknown.
// A true result means the parent must reobserve before releasing any PodGroup.
func CleanupHashServices(ctx context.Context, client kubernetes.Interface, ms *workload.ModelServing, keepRoles map[string]bool) (bool, error) {
	if ms.Spec.ReplicaIdentity != workload.ReplicaIdentityHash || ms.DeletionTimestamp != nil {
		return false, nil
	}
	services := client.CoreV1().Services(ms.Namespace)
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return true, err
	}
	list, err := services.List(ctx, metav1.ListOptions{LabelSelector: labels.Set{workload.ModelServingNameLabelKey: ms.Name}.String()})
	if err != nil {
		return false, err
	}
	var candidates []*corev1.Service
	for i := range list.Items {
		s := &list.Items[i]
		if !metav1.IsControlledBy(s, ms) || s.Labels[HeadlessServicePluginLabelKey] != HeadlessServicePluginName {
			continue
		}
		group, role, id, ok := ManagedHeadlessServiceIdentity(s, ms)
		if !ok {
			return false, fmt.Errorf("Headless Service %s/%s has invalid Hash identity", ms.Namespace, s.Name)
		}
		rid := id
		if keepRoles[rid] {
			continue
		}
		selector := roleSelector(&HookRequest{
			ModelServing: ms, ServingGroup: group, RoleName: role, RoleID: id,
		})
		if s.Name == utils.HashPodName(group, id, 0) {
			selector[workload.EntryLabelKey] = utils.Entry
		}
		if s.UID == "" || !maps.Equal(selector, s.Spec.Selector) {
			return false, fmt.Errorf("Headless Service %s/%s has unknown UID or selector", ms.Namespace, s.Name)
		}
		candidates = append(candidates, s)
	}
	if len(candidates) == 0 {
		return false, nil
	}

	refs, err := hashServiceReferences(ctx, client, ms.Namespace)
	if err != nil {
		return false, err
	}
	// Verify the recorded layout once per revision/Role in this bounded batch.
	verified := map[[2]string]string{}
	deleted := 0
	for _, s := range candidates {
		group := s.Labels[workload.GroupNameLabelKey]
		roleID := utils.GetRoleID(s)
		entry := utils.HashPodName(group, roleID, 0)
		if s.DeletionTimestamp != nil || refs[roleID] ||
			refs[group+"/"+roleID] || refs[entry] || refs[DiscoveryServiceName(entry)] {
			continue
		}
		key := [2]string{utils.ObjectRevision(s), utils.GetRoleName(s)}
		if _, ok := verified[key]; !ok {
			if err := utils.HashRequest(ctx, false, nil); err != nil {
				return true, err
			}
			cr, err := utils.GetControllerRevision(ctx, client, ms, key[0])
			if err != nil {
				return true, err
			}
			historical, err := utils.ApplyRevision(ms, cr)
			if err != nil {
				return true, err
			}
			hash, err := utils.RoleRevisionHash(historical, key[1])
			if err != nil {
				return true, err
			}
			verified[key] = hash
		}
		if verified[key] != utils.ObjectRoleTemplateHash(s) {
			return true, fmt.Errorf("Headless Service %s/%s has conflicting Role history", ms.Namespace, s.Name)
		}
		opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &s.UID, ResourceVersion: &s.ResourceVersion}}
		err := utils.DeleteHashAuxiliary(ctx, s, func() error {
			return services.Delete(ctx, s.Name, opts)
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

// hashServiceReferences scans all Pods in namespace (including terminating, failed, and foreign Pods)
// and returns a set (key -> true) of referenced role IDs, "group/roleID" keys, subdomains, and entry Service names.
func hashServiceReferences(ctx context.Context, client kubernetes.Interface, namespace string) (map[string]bool, error) {
	if err := utils.HashRequest(ctx, false, nil); err != nil {
		return nil, err
	}
	list, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	refs := map[string]bool{}
	for i := range list.Items {
		pod := &list.Items[i]
		roleID := utils.GetRoleID(pod)
		if roleID != "" {
			refs[roleID] = true
		}
		refs[pod.Labels[workload.GroupNameLabelKey]+"/"+roleID] = true
		refs[pod.Spec.Subdomain] = true
		for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
			for _, c := range containers {
				for _, env := range c.Env {
					if env.Name == workload.EntryAddressEnv {
						name, domain, _ := strings.Cut(env.Value, ".")
						ns, _, _ := strings.Cut(domain, ".")
						if ns == namespace || ns == "" {
							refs[name] = true
						}
					}
				}
			}
		}
	}
	return refs, nil
}

// InspectHashServices checks the entry and discovery Headless Services for a single applied Role
// against the cached services map (Service name -> *Service) without calling OnRoleSync.
// Returns true if no Services are required or all required Services exist and match the expected selector and hashes.
func InspectHashServices(req *HookRequest, services map[string]*corev1.Service) bool {
	if !requiresHeadlessService(req.Role) {
		return true
	}
	enabled := false
	for _, plugin := range req.ModelServing.Spec.Plugins {
		if plugin.Name == HeadlessServicePluginName && shouldRunRole(plugin, req) {
			enabled = true
			break
		}
	}
	if !enabled {
		return true
	}
	entry := utils.HashPodName(req.ServingGroup, req.RoleID, 0)
	for _, name := range []string{entry, DiscoveryServiceName(entry)} {
		s := services[name]
		if s == nil || s.DeletionTimestamp != nil || !managedHashService(s, req.ModelServing, req.ServingGroup, req.RoleName, req.RoleID) ||
			!s.Spec.PublishNotReadyAddresses || utils.ObjectRevision(s) != req.Revision || utils.ObjectRoleTemplateHash(s) != req.RoleTemplateHash {
			return false
		}
		selector := roleSelector(req)
		if name == entry {
			selector[workload.EntryLabelKey] = utils.Entry
		}
		if !maps.Equal(s.Spec.Selector, selector) {
			return false
		}
	}
	return true
}
