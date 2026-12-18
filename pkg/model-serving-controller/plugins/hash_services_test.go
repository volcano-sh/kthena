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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func hashHeadlessRequest(t *testing.T) (*HookRequest, *fake.Clientset) {
	t.Helper()
	client := fake.NewSimpleClientset()
	req := headlessTestRequest()
	ms := req.ModelServing
	ms.Name = strings.Repeat("m", 40)
	ms.Spec.ReplicaIdentity = workload.ReplicaIdentityHash
	ms.Spec.Plugins = []workload.PluginSpec{{Name: HeadlessServicePluginName, Type: workload.PluginTypeBuiltIn}}
	ms.Spec.Template.Roles = []workload.Role{*req.Role}
	req.KubeClient = client
	req.GroupInstanceID, req.RoleInstanceID = utils.NewInstanceID(), utils.NewInstanceID()
	req.ServingGroup = utils.HashGroupName(ms.Name, req.GroupInstanceID)
	req.RoleID = utils.HashRoleID(req.RoleName, req.RoleInstanceID)
	data, err := utils.BuildRevisionData(ms)
	require.NoError(t, err)
	cr, _, err := utils.RecordModelServingRevision(t.Context(), client, ms, data)
	require.NoError(t, err)
	req.Revision = cr.Labels[utils.ControllerRevisionRevisionLabelKey]
	req.RoleTemplateHash, err = utils.RoleRevisionHash(ms, req.RoleName)
	require.NoError(t, err)
	plugin := &HeadlessServicePlugin{}
	require.NoError(t, plugin.OnRoleSync(t.Context(), req))
	services := client.CoreV1().Services(ms.Namespace)
	list, err := services.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	for i := range list.Items {
		s := &list.Items[i]
		s.UID, s.ResourceVersion = types.UID(s.Name+"-uid"), "4"
		_, err := services.Update(t.Context(), s, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	return req, client
}

func TestHashHeadlessAddressesAndSelectors(t *testing.T) {
	req, client := hashHeadlessRequest(t)
	ms := req.ModelServing
	ctx := t.Context()
	plugin := &HeadlessServicePlugin{}
	entry := utils.HashPodName(req.ServingGroup, req.RoleID, 0)
	require.NotEqual(t, utils.GeneratePodName(req.ServingGroup, req.RoleID, 0), entry)
	services := client.CoreV1().Services(ms.Namespace)
	for _, name := range []string{entry, DiscoveryServiceName(entry)} {
		s, err := services.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, s.Spec.PublishNotReadyAddresses)
		require.Equal(t, name == entry, s.Spec.Selector[workload.EntryLabelKey] == utils.Entry)
		require.Equal(t, req.GroupInstanceID, s.Spec.Selector[workload.GroupInstanceIDLabelKey])
		require.Equal(t, req.RoleInstanceID, s.Spec.Selector[workload.RoleInstanceIDLabelKey])
		require.Equal(t, req.Revision, utils.ObjectRevision(s))
		require.Equal(t, req.RoleTemplateHash, utils.ObjectRoleTemplateHash(s))
		_, _, _, managed := ManagedHeadlessServiceIdentity(s, ms)
		require.True(t, managed)
	}
	req.Pod = utils.GenerateWorkerPod(*req.Role, ms, req.ServingGroup, req.RoleID, 1, req.Revision, req.RoleTemplateHash)
	req.Pod.Spec.Containers = []corev1.Container{{Name: "worker"}}
	require.NoError(t, plugin.OnPodCreate(ctx, req))
	require.Equal(t, req.Pod.Name, req.Pod.Spec.Hostname)
	require.Equal(t, DiscoveryServiceName(entry), req.Pod.Spec.Subdomain)
	require.Equal(t, entry+"."+ms.Namespace, envMap(req.Pod.Spec.Containers[0].Env)[workload.EntryAddressEnv])

	client.ClearActions()
	require.NoError(t, plugin.OnRoleSync(ctx, req))
	for _, action := range client.Actions() {
		require.Equal(t, "get", action.GetVerb())
	}
	// The displayed short name alone cannot authorize a write.
	if req.RoleInstanceID[12] == 'a' {
		req.RoleInstanceID = req.RoleInstanceID[:12] + "b" + req.RoleInstanceID[13:]
	} else {
		req.RoleInstanceID = req.RoleInstanceID[:12] + "a" + req.RoleInstanceID[13:]
	}
	require.ErrorContains(t, plugin.OnRoleSync(ctx, req), "occupied")
}

func TestHashHeadlessCleanup(t *testing.T) {
	ctx := t.Context()
	req, client := hashHeadlessRequest(t)
	ms := req.ModelServing
	services := client.CoreV1().Services(ms.Namespace)
	pods := client.CoreV1().Pods(ms.Namespace)
	entry := utils.HashPodName(req.ServingGroup, req.RoleID, 0)
	pending, err := CleanupHashServices(ctx, client, ms, map[string]bool{req.RoleInstanceID: true})
	require.NoError(t, err)
	require.False(t, pending)

	// A terminating Pod may still be using DNS even without owner/labels.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: ms.Namespace,
		DeletionTimestamp: ptr.To(metav1.Now()), Finalizers: []string{"example.org/retain"}},
		Spec: corev1.PodSpec{Subdomain: DiscoveryServiceName(entry)}}
	_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	pending, err = CleanupHashServices(ctx, client, ms, nil)
	require.NoError(t, err)
	require.True(t, pending)
	pod.Spec.Subdomain = ""
	pod.Spec.InitContainers = []corev1.Container{{Name: "init", Env: []corev1.EnvVar{{
		Name: workload.EntryAddressEnv, Value: entry + "." + ms.Namespace + ".svc.cluster.local",
	}}}}
	_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	pending, err = CleanupHashServices(ctx, client, ms, nil)
	require.NoError(t, err)
	require.True(t, pending)
	list, err := services.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	require.NoError(t, pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}))
	// Changing the desired Role count does not invalidate its applied layout.
	ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](0)
	client.ClearActions()
	pending, err = CleanupHashServices(ctx, client, ms, nil)
	require.NoError(t, err)
	require.True(t, pending)
	count := 0
	for _, action := range client.Actions() {
		if a, ok := action.(k8stesting.DeleteAction); ok {
			check := a.GetDeleteOptions().Preconditions
			require.NotNil(t, check)
			require.Equal(t, types.UID(a.GetName()+"-uid"), *check.UID)
			require.Equal(t, "4", *check.ResourceVersion)
			count++
		}
	}
	require.Equal(t, 2, count)
	pending, err = CleanupHashServices(ctx, client, ms, nil)
	require.NoError(t, err)
	require.False(t, pending)
}

func TestHashHeadlessRejectsAmbiguousCleanup(t *testing.T) {
	for name, change := range map[string]func(*corev1.Service){
		"selector": func(s *corev1.Service) { delete(s.Spec.Selector, workload.GroupInstanceIDLabelKey) },
		"layout":   func(s *corev1.Service) { s.Labels[workload.RoleTemplateHashLabelKey] = "other" },
		"group":    func(s *corev1.Service) { s.Labels[workload.GroupInstanceIDLabelKey] = "invalid" },
	} {
		t.Run(name, func(t *testing.T) {
			req, client := hashHeadlessRequest(t)
			ms := req.ModelServing
			services := client.CoreV1().Services(ms.Namespace)
			list, err := services.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			for i := range list.Items {
				s := &list.Items[i]
				change(s)
				_, err := services.Update(t.Context(), s, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			_, err = CleanupHashServices(t.Context(), client, ms, nil)
			require.Error(t, err)
			list, err = services.List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, list.Items, 2)
		})
	}
}
