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
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/podgroupmanager"
	testhelper "github.com/volcano-sh/kthena/pkg/model-serving-controller/utils/test"
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	lwsv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	volcanofake "volcano.sh/apis/pkg/client/clientset/versioned/fake"
	volcanoinformers "volcano.sh/apis/pkg/client/informers/externalversions"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	informersv1alpha1 "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

type resourceSpec struct {
	name   string
	labels map[string]string
}

type testQueue interface {
	Len() int
	Get() (item interface{}, shutdown bool)
	Done(item interface{})
	Forget(item interface{})
}

func newModelServingForDeleteTest(namespace, name string) *workloadv1alpha1.ModelServing {
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(fmt.Sprintf("%s-uid", name)),
		},
	}
}

func newPodGroupForDeleteTest(ms *workloadv1alpha1.ModelServing, groupName string, ownerUID types.UID) *schedulingv1beta1.PodGroup {
	if ownerUID == "" {
		ownerUID = ms.UID
	}
	return &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      groupName,
			Namespace: ms.Namespace,
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        groupName,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
					Kind:       workloadv1alpha1.ModelServingKind.Kind,
					Name:       ms.Name,
					UID:        ownerUID,
				},
			},
		},
	}
}

func drainWorkqueue(t *testing.T, queue testQueue) {
	t.Helper()
	for queue.Len() > 0 {
		item, shutdown := queue.Get()
		require.False(t, shutdown)
		queue.Done(item)
		queue.Forget(item)
	}
}

func assertQueueEmpty(t *testing.T, queue testQueue) {
	t.Helper()
	require.Equal(t, 0, queue.Len())
}

func assertQueuedKey(t *testing.T, queue testQueue, key string) {
	t.Helper()
	require.Greater(t, queue.Len(), 0, "expected %s to be queued", key)

	item, shutdown := queue.Get()
	require.False(t, shutdown)
	queue.Done(item)
	queue.Forget(item)

	actualKey, ok := item.(string)
	require.True(t, ok, "expected queued item to be a string key")
	require.Equal(t, key, actualKey)
}

func assertQueueStaysEmpty(t *testing.T, queue testQueue, duration time.Duration) {
	t.Helper()
	deadline := time.Now().Add(duration)
	for time.Now().Before(deadline) {
		require.Equal(t, 0, queue.Len())
		time.Sleep(10 * time.Millisecond)
	}
}

// fakePodGroupManager is a test double for PodGroupManager
type fakePodGroupManager struct {
	createOrUpdateFunc func(ctx context.Context, ms *workloadv1alpha1.ModelServing, pgName string) (error, time.Duration)
	deleteFunc         func(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName string) error
	cleanupFunc        func(ctx context.Context, ms *workloadv1alpha1.ModelServing) error
	hasCRD             bool
}

func (f *fakePodGroupManager) CreateOrUpdatePodGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, pgName string) (error, time.Duration) {
	if f.createOrUpdateFunc != nil {
		return f.createOrUpdateFunc(ctx, ms, pgName)
	}
	return nil, 0
}

func (f *fakePodGroupManager) DeletePodGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName string) error {
	if f.deleteFunc != nil {
		return f.deleteFunc(ctx, ms, servingGroupName)
	}
	return nil
}

func (f *fakePodGroupManager) CleanupPodGroups(ctx context.Context, ms *workloadv1alpha1.ModelServing) error {
	if f.cleanupFunc != nil {
		return f.cleanupFunc(ctx, ms)
	}
	return nil
}

func (f *fakePodGroupManager) HasPodGroupCRD() bool {
	return f.hasCRD
}

func (f *fakePodGroupManager) GetPodGroupInformer() cache.SharedIndexInformer {
	return nil
}

func (f *fakePodGroupManager) Run(parentCtx context.Context) error {
	return nil
}

func (f *fakePodGroupManager) GenerateTaskName(roleName string, roleIndex int) string {
	return fmt.Sprintf("%s-%d", roleName, roleIndex)
}

func (f *fakePodGroupManager) AnnotatePodWithPodGroup(pod *corev1.Pod, ms *workloadv1alpha1.ModelServing, groupName, taskName string) {
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations["scheduling.volcano.sh/task-name"] = taskName
}

func TestNewTestController_HasSyncedQueueAndStores(t *testing.T) {
	h := newTestController(t)

	require.NotNil(t, h.controller)
	require.NotNil(t, h.kubeClient)
	require.NotNil(t, h.kthenaClient)
	require.NotNil(t, h.controller.workqueue)
	require.NotNil(t, h.controller.store)
	require.Equal(t, 0, h.controller.workqueue.Len())
	require.True(t, h.controller.podsInformer.HasSynced())
	require.True(t, h.controller.servicesInformer.HasSynced())
	require.True(t, h.controller.modelServingsInformer.HasSynced())
	require.True(t, h.controller.initialSync.Load())
}

func TestCreateOrUpdatePodGroupByServingGroupRequeue(t *testing.T) {
	h := newTestController(t)
	controller := h.controller
	controller.podGroupManager = &fakePodGroupManager{
		createOrUpdateFunc: func(_ context.Context, _ *workloadv1alpha1.ModelServing, _ string) (error, time.Duration) {
			return fmt.Errorf("retry"), 50 * time.Millisecond
		},
	}
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ms",
			Namespace: "default",
		},
	}

	err := controller.createOrUpdatePodGroupByServingGroup(context.Background(), ms, "ms-0")
	assert.NoError(t, err)
	h.expectQueuedKey(namespacedKey(ms.Namespace, ms.Name))
}

func TestCreatePodAlreadyExistsRequeues(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ms",
			Namespace: "default",
			UID:       types.UID("new-uid"),
		},
	}

	h := newTestController(t, ms)
	controller := h.controller

	existing := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ms-entry-0",
			Namespace: "default",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        "ms-0",
				workloadv1alpha1.RoleLabelKey:             "role",
				workloadv1alpha1.RoleIDKey:                "role-0",
				workloadv1alpha1.EntryLabelKey:            utils.Entry,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
					Kind:       workloadv1alpha1.ModelServingKind.Kind,
					UID:        types.UID("old-uid"),
				},
			},
		},
	}

	_, err := h.kubeClient.CoreV1().Pods("default").Create(context.Background(), existing, metav1.CreateOptions{})
	assert.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := controller.podsLister.Pods("default").Get(existing.Name)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	drainQueue := func() {
		for controller.workqueue.Len() > 0 {
			item, shutdown := controller.workqueue.Get()
			require.False(t, shutdown)
			controller.workqueue.Done(item)
			controller.workqueue.Forget(item)
		}
	}
	drainQueue()
	require.Eventually(t, func() bool {
		return controller.workqueue.Len() == 0
	}, 2*time.Second, 10*time.Millisecond)

	newPod := existing.DeepCopy()
	newPod.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
			Kind:       workloadv1alpha1.ModelServingKind.Kind,
			UID:        ms.UID,
		},
	}

	err = controller.createPod(context.Background(), ms, "ms-0", "role", "role-0", nil, newPod, true, nil, "entry")
	assert.ErrorContains(t, err, "does not match expected identity")
	h.expectQueuedKey(namespacedKey(ms.Namespace, ms.Name))
}

func TestDeletePodGroupEnqueues(t *testing.T) {
	ms := newModelServingForDeleteTest("default", "ms")
	h := newTestController(t, ms)
	controller := h.controller

	require.Eventually(t, func() bool {
		_, err := controller.modelServingLister.ModelServings(ms.Namespace).Get(ms.Name)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	drainWorkqueue(t, controller.workqueue)
	assertQueueEmpty(t, controller.workqueue)

	podGroup := newPodGroupForDeleteTest(ms, "ms-0", ms.UID)
	controller.deletePodGroup(podGroup)
	h.expectQueuedKey(namespacedKey(ms.Namespace, ms.Name))
}

func TestDeletePodGroupOwnerMismatchDoesNotEnqueue(t *testing.T) {
	ms := newModelServingForDeleteTest("default", "ms")
	h := newTestController(t, ms)
	controller := h.controller

	require.Eventually(t, func() bool {
		_, err := controller.modelServingLister.ModelServings(ms.Namespace).Get(ms.Name)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	drainWorkqueue(t, controller.workqueue)
	assertQueueEmpty(t, controller.workqueue)

	podGroup := newPodGroupForDeleteTest(ms, "ms-0", types.UID("other-uid"))
	controller.deletePodGroup(podGroup)

	assertQueueStaysEmpty(t, controller.workqueue, 200*time.Millisecond)
}

func TestIsServingGroupOutdated(t *testing.T) {
	ns := "test-ns"
	groupName := "test-group"
	group := datastore.ServingGroup{Name: groupName}
	ms := &workloadv1alpha1.ModelServing{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}
	newHash := "hash123"

	kubeClient := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	podInformer := informerFactory.Core().V1().Pods()
	err := podInformer.Informer().AddIndexers(cache.Indexers{
		GroupNameKey: utils.GroupNameIndexFunc,
		RoleIDKey:    utils.RoleIDIndexFunc,
	})
	assert.NoError(t, err)
	stopCh := make(chan struct{})
	defer close(stopCh)
	informerFactory.Start(stopCh)
	informerFactory.WaitForCacheSync(stopCh)

	c := &ModelServingController{
		podsLister:   podInformer.Lister(),
		podsInformer: podInformer.Informer(),
	}

	cases := []struct {
		name string
		pods []resourceSpec
		want bool
	}{
		{
			name: "no pods",
			pods: nil,
			want: false,
		},
		{
			name: "no revision label",
			pods: []resourceSpec{
				{name: "pod1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
			},
			want: true,
		},
		{
			name: "revision not match",
			pods: []resourceSpec{
				{name: "pod2", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName, workloadv1alpha1.RevisionLabelKey: "oldhash"}},
			},
			want: true,
		},
		{
			name: "revision match",
			pods: []resourceSpec{
				{name: "pod3", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName, workloadv1alpha1.RevisionLabelKey: newHash}},
			},
			want: false,
		},
	}

	indexer := podInformer.Informer().GetIndexer()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// clean indexer
			for _, obj := range indexer.List() {
				err := indexer.Delete(obj)
				assert.NoError(t, err)
			}
			for _, p := range tc.pods {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      p.name,
						Labels:    p.labels,
					},
				}
				err := indexer.Add(pod)
				assert.NoError(t, err)
			}
			got := c.isServingGroupOutdated(group, ms.Namespace, newHash)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestGetPartition tests the getPartition helper for both integer and percentage-based partitions.
func TestShouldSkipObjectsWithoutGeneratedIdentity(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "ms", Namespace: "default", UID: "uid"}}
	owner := []metav1.OwnerReference{{APIVersion: workloadv1alpha1.SchemeGroupVersion.String(), Kind: workloadv1alpha1.ModelServingKind.Kind, Name: "ms", UID: "uid", Controller: ptr.To(true)}}
	tests := []struct {
		name   string
		group  string
		labels map[string]string
		skip   bool
	}{
		{name: "generated Role identity", group: "ms-0", labels: map[string]string{workloadv1alpha1.RoleLabelKey: "prefill", workloadv1alpha1.RoleIDKey: "prefill-1"}},
		{name: "group-only object", group: "ms-2"},
		{name: "foreign ServingGroup parent", group: "other-0", skip: true},
		{name: "ServingGroup without ordinal", group: "ms-a", skip: true},
		{name: "Role ID without ordinal", group: "ms-0", labels: map[string]string{workloadv1alpha1.RoleLabelKey: "prefill", workloadv1alpha1.RoleIDKey: "prefill"}, skip: true},
		{name: "Role ID for another Role", group: "ms-0", labels: map[string]string{workloadv1alpha1.RoleLabelKey: "prefill", workloadv1alpha1.RoleIDKey: "decode-0"}, skip: true},
	}
	c := &ModelServingController{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Labels: tt.labels, OwnerReferences: owner}}
			assert.Equal(t, tt.skip, c.shouldSkipHandling(ms, tt.group, pod))
		})
	}
}

func TestGetPartition(t *testing.T) {
	tests := []struct {
		name      string
		replicas  int32
		partition *intstr.IntOrString
		expected  int
	}{
		{
			name:      "nil partition returns 0",
			replicas:  5,
			partition: nil,
			expected:  0,
		},
		{
			name:      "integer partition returned as-is",
			replicas:  5,
			partition: ptr.To(intstr.FromInt32(3)),
			expected:  3,
		},
		{
			name:      "50% of 3 replicas rounds up to 2",
			replicas:  3,
			partition: ptr.To(intstr.FromString("50%")),
			expected:  2,
		},
		{
			name:      "50% of 4 replicas is exactly 2",
			replicas:  4,
			partition: ptr.To(intstr.FromString("50%")),
			expected:  2,
		},
		{
			name:      "1% of 10 replicas rounds up to 1",
			replicas:  10,
			partition: ptr.To(intstr.FromString("1%")),
			expected:  1,
		},
		{
			name:      "100% of 5 replicas is 5",
			replicas:  5,
			partition: ptr.To(intstr.FromString("100%")),
			expected:  5,
		},
		{
			name:      "0% of 5 replicas is 0",
			replicas:  5,
			partition: ptr.To(intstr.FromString("0%")),
			expected:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
			assert.NoError(t, err)

			got, _, err := controller.getPartition(tt.partition, int(tt.replicas))
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestIsServingGroupOutdatedOnIndexerError(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	podInformer := informerFactory.Core().V1().Pods()
	// Deliberately skip adding indexers to trigger error in getPodsByIndex

	c := &ModelServingController{
		podsInformer: podInformer.Informer(),
	}

	group := datastore.ServingGroup{Name: "test-group-0"}

	// Should return false (conservative) when indexer lookup fails
	result := c.isServingGroupOutdated(group, "default", "revision-123")
	assert.False(t, result, "should return false on indexer error to avoid spurious deletion")
}

// TestGetMetaObject tests the getMetaObject helper for raw objects, tombstones, and invalid inputs.
func TestGetMetaObject(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod-0"}}

	tests := []struct {
		name     string
		obj      interface{}
		wantName string
	}{
		{
			name:     "raw object",
			obj:      pod,
			wantName: "pod-0",
		},
		{
			name:     "tombstone with object",
			obj:      cache.DeletedFinalStateUnknown{Key: "default/pod-0", Obj: pod},
			wantName: "pod-0",
		},
		{
			name: "tombstone with non-object",
			obj:  cache.DeletedFinalStateUnknown{Key: "default/pod-0", Obj: "not-an-object"},
		},
		{
			name: "unexpected type",
			obj:  "not-an-object",
		},
		{
			name: "nil",
			obj:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getMetaObject(tt.obj)
			if tt.wantName == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.wantName, got.GetName())
		})
	}
}

func TestCheckServingGroupReady(t *testing.T) {
	tests := []struct {
		name          string
		setupFunc     func(*testing.T, *ModelServingController, *workloadv1alpha1.ModelServing, string)
		expectedReady bool
		expectError   bool
	}{
		{
			name: "all roles ready",
			setupFunc: func(t *testing.T, c *ModelServingController, ms *workloadv1alpha1.ModelServing, groupName string) {
				ns := ms.Namespace
				newHash := "hash123"
				indexer := c.podsInformer.GetIndexer()

				// Add pods for prefill role (2 replicas, each with 1 entry + 1 worker = 2 pods)
				for i := 0; i < 2; i++ {
					for j := 0; j < 2; j++ {
						pod := &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Namespace:       ns,
								Name:            utils.GeneratePodName(groupName, fmt.Sprintf("prefill-%d", i), j),
								OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.SchemeGroupVersion.WithKind("ModelServing"))},
								Labels: map[string]string{
									workloadv1alpha1.RevisionLabelKey:  newHash,
									workloadv1alpha1.GroupNameLabelKey: groupName,
									workloadv1alpha1.RoleLabelKey:      "prefill",
									workloadv1alpha1.RoleIDKey:         fmt.Sprintf("prefill-%d", i),
								},
							},
							Status: corev1.PodStatus{
								Phase: corev1.PodRunning,
								Conditions: []corev1.PodCondition{
									{
										Type:   corev1.PodReady,
										Status: corev1.ConditionTrue,
									},
								},
							},
						}
						err := indexer.Add(pod)
						assert.NoError(t, err)
					}
					c.store.AddRole(utils.GetNamespaceName(ms), groupName, "prefill", fmt.Sprintf("prefill-%d", i), newHash, "test-roleTemplateHash")
					c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", fmt.Sprintf("prefill-%d", i), datastore.RoleRunning)
				}

				// Add pods for decode role (2 replicas, each with 1 entry + 1 worker = 2 pods)
				for i := 0; i < 2; i++ {
					for j := 0; j < 2; j++ {
						pod := &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Namespace:       ns,
								Name:            utils.GeneratePodName(groupName, fmt.Sprintf("decode-%d", i), j),
								OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.SchemeGroupVersion.WithKind("ModelServing"))},
								Labels: map[string]string{
									workloadv1alpha1.RevisionLabelKey:  newHash,
									workloadv1alpha1.GroupNameLabelKey: groupName,
									workloadv1alpha1.RoleLabelKey:      "decode",
									workloadv1alpha1.RoleIDKey:         fmt.Sprintf("decode-%d", i),
								},
							},
							Status: corev1.PodStatus{
								Phase: corev1.PodRunning,
								Conditions: []corev1.PodCondition{
									{
										Type:   corev1.PodReady,
										Status: corev1.ConditionTrue,
									},
								},
							},
						}
						err := indexer.Add(pod)
						assert.NoError(t, err)
					}
					c.store.AddRole(utils.GetNamespaceName(ms), groupName, "decode", fmt.Sprintf("decode-%d", i), newHash, "test-roleTemplateHash")
					c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "decode", fmt.Sprintf("decode-%d", i), datastore.RoleRunning)
				}
			},
			expectedReady: true,
			expectError:   false,
		},
		{
			name: "not all roles ready",
			setupFunc: func(t *testing.T, c *ModelServingController, ms *workloadv1alpha1.ModelServing, groupName string) {
				ns := ms.Namespace
				newHash := "hash123"
				indexer := c.podsInformer.GetIndexer()

				// Add only 1 prefill pod (incomplete)
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "prefill-entry-0",
						Labels: map[string]string{
							workloadv1alpha1.RevisionLabelKey:  newHash,
							workloadv1alpha1.GroupNameLabelKey: groupName,
							workloadv1alpha1.RoleLabelKey:      "prefill",
							workloadv1alpha1.RoleIDKey:         "prefill-0",
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}
				err := indexer.Add(pod)
				assert.NoError(t, err)

				// Add prefill role to store but not Running status
				c.store.AddRole(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", newHash, "test-roleTemplateHash")
				c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", datastore.RoleCreating)

				// Add decode role
				c.store.AddRole(utils.GetNamespaceName(ms), groupName, "decode", "decode-0", newHash, "test-roleTemplateHash")
				c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "decode", "decode-0", datastore.RoleCreating)
			},
			expectedReady: false,
			expectError:   false,
		},
		{
			name: "missing role",
			setupFunc: func(t *testing.T, c *ModelServingController, ms *workloadv1alpha1.ModelServing, groupName string) {
				// No roles added to store
			},
			expectedReady: false,
			expectError:   true,
		},
		{
			name: "role not running",
			setupFunc: func(t *testing.T, c *ModelServingController, ms *workloadv1alpha1.ModelServing, groupName string) {
				newHash := "hash123"
				// Add role with Creating status instead of Running
				c.store.AddRole(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", newHash, "test-roleTemplateHash")
				c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", datastore.RoleCreating)
			},
			expectedReady: false,
			expectError:   false,
		},
		{
			name: "multiple roles with mixed status",
			setupFunc: func(t *testing.T, c *ModelServingController, ms *workloadv1alpha1.ModelServing, groupName string) {
				ns := ms.Namespace
				newHash := "hash123"
				indexer := c.podsInformer.GetIndexer()

				// Add prefill pod - Running
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      "prefill-entry-0",
						Labels: map[string]string{
							workloadv1alpha1.RevisionLabelKey:  newHash,
							workloadv1alpha1.GroupNameLabelKey: groupName,
							workloadv1alpha1.RoleLabelKey:      "prefill",
							workloadv1alpha1.RoleIDKey:         "prefill-0",
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   corev1.PodReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}
				err := indexer.Add(pod)
				assert.NoError(t, err)

				c.store.AddRole(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", newHash, "test-roleTemplateHash")
				c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", datastore.RoleRunning)

				// Add decode role - Creating (not Running yet)
				c.store.AddRole(utils.GetNamespaceName(ms), groupName, "decode", "decode-0", newHash, "test-roleTemplateHash")
				c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "decode", "decode-0", datastore.RoleCreating)
			},
			expectedReady: false,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := "default"
			groupName := "test-group"

			kubeClient := kubefake.NewSimpleClientset()
			kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
			podInformer := kubeInformerFactory.Core().V1().Pods()
			err := podInformer.Informer().AddIndexers(cache.Indexers{
				GroupNameKey: utils.GroupNameIndexFunc,
				RoleIDKey:    utils.RoleIDIndexFunc,
			})
			assert.NoError(t, err)

			store := datastore.New()
			controller := &ModelServingController{
				kubeClientSet: kubeClient,
				podsInformer:  podInformer.Informer(),
				podsLister:    podInformer.Lister(),
				store:         store,
			}

			stop := make(chan struct{})
			defer close(stop)
			kubeInformerFactory.Start(stop)
			kubeInformerFactory.WaitForCacheSync(stop)

			var replica1 int32 = 2
			var workerReplicas int32 = 1
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      "test-ms",
					UID:       "test-ms-uid",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       &replica1,
								WorkerReplicas: workerReplicas,
							},
							{
								Name:           "decode",
								Replicas:       &replica1,
								WorkerReplicas: workerReplicas,
							},
						},
					},
				},
			}

			recordTestRevision(t, kubeClient, ms, "hash123")

			// Run setup function
			tt.setupFunc(t, controller, ms, groupName)

			// Execute test
			ok, err := controller.checkServingGroupReady(ms, groupName)

			// Assert
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectedReady, ok, "unexpected ready status for test case: %s", tt.name)
		})
	}
}

func TestIsServingGroupDeleted(t *testing.T) {
	ns := "default"
	groupName := "test-ms-0"
	otherGroupName := "other-group"

	// TODO: Add a Test Helper to setup controller test environment
	kubeClient := kubefake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	podInformer := kubeInformerFactory.Core().V1().Pods()
	serviceInformer := kubeInformerFactory.Core().V1().Services()
	podGroupInformerFactory := volcanoinformers.NewSharedInformerFactory(volcanoClient, 0)
	podGroupInformer := podGroupInformerFactory.Scheduling().V1beta1().PodGroups()

	err := podInformer.Informer().AddIndexers(cache.Indexers{
		GroupNameKey: utils.GroupNameIndexFunc,
		RoleIDKey:    utils.RoleIDIndexFunc,
	})
	assert.NoError(t, err)

	err = serviceInformer.Informer().AddIndexers(cache.Indexers{
		GroupNameKey: utils.GroupNameIndexFunc,
		RoleIDKey:    utils.RoleIDIndexFunc,
	})
	assert.NoError(t, err)

	err = podGroupInformer.Informer().AddIndexers(cache.Indexers{
		GroupNameKey: utils.GroupNameIndexFunc,
	})
	assert.NoError(t, err)

	store := datastore.New()
	manager := podgroupmanager.NewManager(kubeClient, volcanoClient, apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD()), nil)
	if manager != nil {
		manager.PodGroupInformer = podGroupInformer.Informer()
		manager.PodGroupLister = podGroupInformer.Lister()
	}
	controller := &ModelServingController{
		podsInformer:     podInformer.Informer(),
		servicesInformer: serviceInformer.Informer(),
		podsLister:       podInformer.Lister(),
		servicesLister:   serviceInformer.Lister(),
		podGroupManager:  manager,
		store:            store,
	}

	stop := make(chan struct{})
	defer close(stop)
	kubeInformerFactory.Start(stop)
	kubeInformerFactory.WaitForCacheSync(stop)
	podGroupInformerFactory.Start(stop)
	podGroupInformerFactory.WaitForCacheSync(stop)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-ms",
		},
	}

	cases := []struct {
		name               string
		pods               []resourceSpec
		services           []resourceSpec
		servingGroupStatus datastore.ServingGroupStatus
		want               bool
	}{
		{
			name:               "ServingGroup status is not Deleting - should return false",
			pods:               nil,
			services:           nil,
			servingGroupStatus: datastore.ServingGroupCreating,
			want:               false,
		},
		{
			name:               "ServingGroup status is Deleting - no resources - should return true",
			pods:               nil,
			services:           nil,
			servingGroupStatus: datastore.ServingGroupDeleting,
			want:               true,
		},
		{
			name: "ServingGroup status is Deleting - target group pods exist - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
			},
			services:           nil,
			servingGroupStatus: datastore.ServingGroupDeleting,
			want:               false,
		},
		{
			name: "ServingGroup status is Deleting - target group services are ignored - should return true",
			pods: nil,
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
			},
			servingGroupStatus: datastore.ServingGroupDeleting,
			want:               true,
		},
		{
			name: "ServingGroup status is Deleting - both target group resources exist - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
			},
			servingGroupStatus: datastore.ServingGroupDeleting,
			want:               false,
		},
		{
			name: "ServingGroup status is Deleting - only other group resources exist - should return true",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: otherGroupName}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: otherGroupName}},
			},
			servingGroupStatus: datastore.ServingGroupDeleting,
			want:               true,
		},
		{
			name: "ServingGroup status is Deleting - mixed group resources - target group exists - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
				{name: "pod-2", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: otherGroupName}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: otherGroupName}},
			},
			servingGroupStatus: datastore.ServingGroupDeleting,
			want:               false,
		},
		{
			name: "ServingGroup status is Deleting - multiple target group resources - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
				{name: "pod-2", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
				{name: "svc-2", labels: map[string]string{workloadv1alpha1.GroupNameLabelKey: groupName}},
			},
			servingGroupStatus: datastore.ServingGroupDeleting,
			want:               false,
		},
	}

	podIndexer := podInformer.Informer().GetIndexer()
	serviceIndexer := serviceInformer.Informer().GetIndexer()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Clean indexers before each test
			for _, obj := range podIndexer.List() {
				err := podIndexer.Delete(obj)
				assert.NoError(t, err)
			}
			for _, obj := range serviceIndexer.List() {
				err := serviceIndexer.Delete(obj)
				assert.NoError(t, err)
			}

			store.AddServingGroup(utils.GetNamespaceName(ms), 0, "test-revision")
			err := store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, tc.servingGroupStatus)
			assert.NoError(t, err)

			// Add test pods
			for _, p := range tc.pods {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      p.name,
						Labels:    p.labels,
					},
				}
				err := podIndexer.Add(pod)
				assert.NoError(t, err)
			}

			// Add test services
			for _, s := range tc.services {
				service := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      s.name,
						Labels:    s.labels,
					},
				}
				err := serviceIndexer.Add(service)
				assert.NoError(t, err)
			}

			// Wait for cache to sync
			sync := waitForObjectInCache(t, 2*time.Second, func() bool {
				pods, _ := controller.podsLister.Pods(ns).List(labels.Everything())
				services, _ := controller.servicesLister.Services(ns).List(labels.Everything())
				return len(pods) == len(tc.pods) && len(services) == len(tc.services)
			})
			assert.True(t, sync, "Resources should be synced in cache")

			// Test the function
			got := controller.isServingGroupDeleted(ms, groupName)
			assert.Equal(t, tc.want, got, "isServingGroupDeleted result should match expected")

			store.DeleteServingGroup(utils.GetNamespaceName(ms), groupName)
		})
	}
}

func TestIsRoleDeleted(t *testing.T) {
	ns := "default"
	groupName := "test-ms-0"
	roleName := "prefill"
	roleID := "prefill-0"

	otherGroupName := "other-group"
	otherRoleName := "decode"
	otherRoleID := "decode-0"

	kubeClient := kubefake.NewSimpleClientset()
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	podInformer := kubeInformerFactory.Core().V1().Pods()
	serviceInformer := kubeInformerFactory.Core().V1().Services()

	err := podInformer.Informer().AddIndexers(cache.Indexers{
		GroupNameKey: utils.GroupNameIndexFunc,
		RoleIDKey:    utils.RoleIDIndexFunc,
	})
	assert.NoError(t, err)

	err = serviceInformer.Informer().AddIndexers(cache.Indexers{
		GroupNameKey: utils.GroupNameIndexFunc,
		RoleIDKey:    utils.RoleIDIndexFunc,
	})
	assert.NoError(t, err)

	store := datastore.New()
	controller := &ModelServingController{
		podsInformer:     podInformer.Informer(),
		servicesInformer: serviceInformer.Informer(),
		podsLister:       podInformer.Lister(),
		servicesLister:   serviceInformer.Lister(),
		store:            store,
	}

	stop := make(chan struct{})
	defer close(stop)
	kubeInformerFactory.Start(stop)
	kubeInformerFactory.WaitForCacheSync(stop)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-ms",
		},
	}

	cases := []struct {
		name       string
		pods       []resourceSpec
		services   []resourceSpec
		roleStatus datastore.RoleStatus
		want       bool
	}{
		{
			name:       "role status is not Deleting - should return false",
			pods:       nil,
			services:   nil,
			roleStatus: datastore.RoleCreating,
			want:       false,
		},
		{
			name:       "role status is Deleting - no resources - should return true",
			pods:       nil,
			services:   nil,
			roleStatus: datastore.RoleDeleting,
			want:       true,
		},
		{
			name: "role status is Deleting - target role pods exist - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			services:   nil,
			roleStatus: datastore.RoleDeleting,
			want:       false,
		},
		{
			name: "role status is Deleting - target role services are ignored - should return true",
			pods: nil,
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			roleStatus: datastore.RoleDeleting,
			want:       true,
		},
		{
			name: "role status is Deleting - both target role resources exist - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			roleStatus: datastore.RoleDeleting,
			want:       false,
		},
		{
			name: "role status is Deleting - only other group resources exist - should return true",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: otherGroupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: otherGroupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			roleStatus: datastore.RoleDeleting,
			want:       true,
		},
		{
			name: "role status is Deleting - only other role resources exist - should return true",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      otherRoleName,
					workloadv1alpha1.RoleIDKey:         otherRoleID,
				}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      otherRoleName,
					workloadv1alpha1.RoleIDKey:         otherRoleID,
				}},
			},
			roleStatus: datastore.RoleDeleting,
			want:       true,
		},
		{
			name: "role status is Deleting - same group and roleName but different roleID - should return true",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         "prefill-1", // different roleID
				}},
			},
			services:   nil,
			roleStatus: datastore.RoleDeleting,
			want:       true,
		},
		{
			name: "role status is Deleting - mixed resources - target role exists - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
				{name: "pod-2", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      otherRoleName,
					workloadv1alpha1.RoleIDKey:         otherRoleID,
				}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: otherGroupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			roleStatus: datastore.RoleDeleting,
			want:       false,
		},
		{
			name: "role status is Deleting - multiple target role resources - should return false",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
				{name: "pod-2", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			services: []resourceSpec{
				{name: "svc-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
				{name: "svc-2", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					workloadv1alpha1.RoleIDKey:         roleID,
				}},
			},
			roleStatus: datastore.RoleDeleting,
			want:       false,
		},
		{
			name: "role status is Deleting - incomplete label matching - missing RoleIDKey - should return true",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					workloadv1alpha1.RoleLabelKey:      roleName,
					// missing RoleIDKey
				}},
			},
			services:   nil,
			roleStatus: datastore.RoleDeleting,
			want:       true,
		},
		{
			name: "role status is Deleting - incomplete label matching - missing RoleLabelKey - should return true",
			pods: []resourceSpec{
				{name: "pod-1", labels: map[string]string{
					workloadv1alpha1.GroupNameLabelKey: groupName,
					// missing RoleLabelKey
					workloadv1alpha1.RoleIDKey: roleID,
				}},
			},
			services:   nil,
			roleStatus: datastore.RoleDeleting,
			want:       true,
		},
	}

	podIndexer := podInformer.Informer().GetIndexer()
	serviceIndexer := serviceInformer.Informer().GetIndexer()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Clean indexers before each test
			for _, obj := range podIndexer.List() {
				err := podIndexer.Delete(obj)
				assert.NoError(t, err)
			}
			for _, obj := range serviceIndexer.List() {
				err := serviceIndexer.Delete(obj)
				assert.NoError(t, err)
			}

			store.AddRole(utils.GetNamespaceName(ms), groupName, roleName, roleID, "test-revision", "test-role-revision")
			err := store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, roleName, roleID, tc.roleStatus)
			assert.NoError(t, err)

			// Add test pods
			for _, p := range tc.pods {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      p.name,
						Labels:    p.labels,
					},
				}
				err := podIndexer.Add(pod)
				assert.NoError(t, err)
			}

			// Add test services
			for _, s := range tc.services {
				service := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      s.name,
						Labels:    s.labels,
					},
				}
				err := serviceIndexer.Add(service)
				assert.NoError(t, err)
			}

			// Wait for cache to sync
			sync := waitForObjectInCache(t, 2*time.Second, func() bool {
				pods, _ := controller.podsLister.Pods(ns).List(labels.Everything())
				services, _ := controller.servicesLister.Services(ns).List(labels.Everything())
				return len(pods) == len(tc.pods) && len(services) == len(tc.services)
			})
			assert.True(t, sync, "Resources should be synced in cache")

			// Test the function
			got := controller.isRoleDeleted(ms, groupName, roleName, roleID)
			assert.Equal(t, tc.want, got, "isRoleDeleted result should match expected")

			store.DeleteServingGroup(utils.GetNamespaceName(ms), groupName)
		})
	}
}

func TestModelServingControllerModelServingLifecycle(t *testing.T) {
	// Create fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()
	apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())

	// Create informer factories
	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	kthenaInformerFactory := informersv1alpha1.NewSharedInformerFactory(kthenaClient, 0)

	// Create controller
	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
	assert.NoError(t, err)

	// The subtests sync directly while the controller's worker runs. The workqueue
	// never syncs one ModelServing twice at the same time, but direct calls skip it,
	// so the worker and the subtests take turns through lockedSync. Set it before Run,
	// because the worker reads syncHandler.
	var syncMu sync.Mutex
	lockedSync := func(ctx context.Context, key string) error {
		syncMu.Lock()
		defer syncMu.Unlock()
		return controller.syncModelServing(ctx, key)
	}
	controller.syncHandler = lockedSync

	stop := make(chan struct{})
	defer close(stop)

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		controller.Run(ctx, 1)
	}()
	// Stop the controller when the test ends. Run returns without waiting for its
	// workers, so also wait for the item a worker is processing; otherwise the worker
	// keeps running and races with the controllers that later tests create.
	defer func() {
		cancel()
		<-runDone
		controller.workqueue.ShutDownWithDrain()
	}()

	// Start informers
	kthenaInformerFactory.Start(stop)
	kubeInformerFactory.Start(stop)

	// Wait for cache sync
	cache.WaitForCacheSync(stop,
		controller.modelServingsInformer.HasSynced,
		controller.podsInformer.HasSynced,
		controller.servicesInformer.HasSynced,
	)

	// Test Case 1: ModelServing Creation
	t.Run("ModelServingCreate", func(t *testing.T) {
		ms := createStandardModelServing("test-ms", 2, 3)
		// Add ModelServing to fake client
		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Wait for object to be available in cache
		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-ms")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Simulate controller processing the creation
		err = lockedSync(context.Background(), "default/test-ms")
		assert.NoError(t, err)

		// Wait for pods to be created and synced to cache
		expectedPodCount := utils.ExpectedPodNum(ms) * int(*ms.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Verify ServingGroups were created in store
		verifyServingGroups(t, controller, ms, 2)
		// Verify each ServingGroup has correct roles
		verifyRoles(t, controller, ms, 2)
		// Verify each ServingGroup has correct pods
		verifyPodCount(t, controller, ms, 2)
	})

	// Test Case 2: ModelServing Scale Up
	t.Run("ModelServingScaleUp", func(t *testing.T) {
		ms := createStandardModelServing("test-ms-scale-up", 1, 2)
		// Create initial ModelServing
		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Wait for object to be available in cache
		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-ms-scale-up")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Process initial creation
		err = lockedSync(context.Background(), "default/test-ms-scale-up")
		assert.NoError(t, err)

		// Verify ServingGroups initial state
		verifyServingGroups(t, controller, ms, 1)

		// Update ModelServing to scale up
		updatedMS := ms.DeepCopy()
		updatedMS.Spec.Replicas = ptr.To[int32](3) // Scale up to 3 ServingGroups

		_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(
			context.Background(), updatedMS, metav1.UpdateOptions{})
		assert.NoError(t, err)

		// Wait for update to be available in cache
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			ms, err := controller.modelServingLister.ModelServings("default").Get("test-ms-scale-up")
			return err == nil && *ms.Spec.Replicas == 3
		})
		assert.True(t, found, "Updated ModelServing should be found in cache")

		// Process the update
		err = lockedSync(context.Background(), "default/test-ms-scale-up")
		assert.NoError(t, err)

		// Wait for pods to be created and synced to cache
		expectedPodCount := utils.ExpectedPodNum(updatedMS) * int(*updatedMS.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: updatedMS.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Verify ServingGroups were created in store
		verifyServingGroups(t, controller, updatedMS, 3)
		// Verify each ServingGroup has correct roles
		verifyRoles(t, controller, updatedMS, 3)
		// Verify each ServingGroup has correct pods
		verifyPodCount(t, controller, updatedMS, 3)
	})

	// Test Case 3: ModelServing Update - Scale Down Replicas
	t.Run("ModelServingUpdateScaleDown", func(t *testing.T) {
		ms := createStandardModelServing("test-ms-scale-down", 3, 2)
		// Create initial ModelServing
		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Wait for object to be available in cache
		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-ms-scale-down")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Process initial creation
		err = lockedSync(context.Background(), "default/test-ms-scale-down")
		assert.NoError(t, err)

		// Wait for pods to be created and synced to cache
		expectedPodCount := utils.ExpectedPodNum(ms) * int(*ms.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Initial status check
		verifyServingGroups(t, controller, ms, 3)
		verifyPodCount(t, controller, ms, 3)
		verifyRoles(t, controller, ms, 3)

		// Update ModelServing to scale down
		updatedMS := ms.DeepCopy()
		updatedMS.Spec.Replicas = ptr.To[int32](1) // Scale down to 1 ServingGroup

		_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(
			context.Background(), updatedMS, metav1.UpdateOptions{})
		assert.NoError(t, err)

		// Wait for update to be available in cache
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			ms, err := controller.modelServingLister.ModelServings("default").Get("test-ms-scale-down")
			return err == nil && *ms.Spec.Replicas == 1
		})
		assert.True(t, found, "Updated ModelServing should be found in cache")

		// Process the update
		err = lockedSync(context.Background(), "default/test-ms-scale-down")
		assert.NoError(t, err)

		requirement, err := labels.NewRequirement(
			workloadv1alpha1.GroupNameLabelKey,
			selection.In,
			[]string{"test-ms-scale-down-1", "test-ms-scale-down-2"},
		)
		assert.NoError(t, err)

		selector := labels.NewSelector().Add(*requirement)
		podsToDelete, err := controller.podsLister.Pods("default").List(selector)
		assert.NoError(t, err)
		servicesToDelete, err := controller.servicesLister.Services("default").List(selector)
		assert.NoError(t, err)

		// Get the indexer of the Service Informer for simulating deletion
		svcIndexer := controller.servicesInformer.GetIndexer()

		// Simulate the deletion process of each Service
		for _, svc := range servicesToDelete {
			// Delete the Service from the indexer (simulating the Service disappearing from the cluster)
			err = svcIndexer.Delete(svc)
			assert.NoError(t, err)
		}

		// Get the indexer of the Pod Informer for simulating deletion
		podIndexer := controller.podsInformer.GetIndexer()

		// Simulate the deletion of each Pod
		for _, pod := range podsToDelete {
			// Delete the Pod from the indexer (simulating the Pod disappearing from the cluster)
			err = podIndexer.Delete(pod)
			assert.NoError(t, err)
			controller.deletePod(pod)
		}

		// Wait for pods to be created and synced to cache
		expectedPodCount = utils.ExpectedPodNum(updatedMS) * int(*updatedMS.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: updatedMS.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Verify ServingGroups were created in store
		verifyServingGroups(t, controller, updatedMS, 1)
		// Verify each ServingGroup has correct roles
		verifyRoles(t, controller, updatedMS, 1)
		// Verify each ServingGroup has correct pods
		verifyPodCount(t, controller, updatedMS, 1)
	})

	// Test Case 4: ModelServing Update - Role Replicas Scale Up
	t.Run("ModelServingRoleReplicasScaleUp", func(t *testing.T) {
		ms := createStandardModelServing("test-role-scale-up", 2, 1)
		// Create initial ModelServing
		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Wait for object to be available in cache
		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-role-scale-up")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Process initial creation
		err = lockedSync(context.Background(), "default/test-role-scale-up")
		assert.NoError(t, err)

		// Verify ServingGroups initial state
		verifyServingGroups(t, controller, ms, 2)

		// Update ModelServing to role scale down
		updatedMS := ms.DeepCopy()
		updatedMS.Spec.Template.Roles[0].Replicas = ptr.To[int32](3) // Scale up to 3 roles

		_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(
			context.Background(), updatedMS, metav1.UpdateOptions{})
		assert.NoError(t, err)

		// Wait for update to be available in cache
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			ms, err := controller.modelServingLister.ModelServings("default").Get("test-role-scale-up")
			return err == nil && *ms.Spec.Template.Roles[0].Replicas == 3
		})
		assert.True(t, found, "Updated ModelServing should be found in cache")

		// Wait for pods to be created and synced to cache
		expectedPodCount := utils.ExpectedPodNum(updatedMS) * int(*updatedMS.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: updatedMS.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Verify ServingGroups were created in store
		verifyServingGroups(t, controller, updatedMS, 2)

		// Verify total number of roles across all groups matches spec (role scaling doesn't guarantee per-group equality)
		servingGroups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(updatedMS))
		assert.NoError(t, err)
		totalRoles := 0
		for _, g := range servingGroups {
			roles, err := controller.store.GetRoleList(utils.GetNamespaceName(updatedMS), g.Name, "prefill")
			assert.NoError(t, err)
			totalRoles += len(roles)
		}
		// Spec says 3 replicas per group, across 2 groups that's 6 total
		assert.Equal(t, 6, totalRoles, "total prefill roles across all groups should match spec")

		// Verify total pods match expected count
		selector := labels.SelectorFromSet(map[string]string{
			workloadv1alpha1.ModelServingNameLabelKey: updatedMS.Name,
		})
		pods, err := controller.podsLister.Pods("default").List(selector)
		assert.NoError(t, err)
		assert.Equal(t, expectedPodCount, len(pods), "total pods across all groups should match expected count")
	})

	// Test Case 5: ModelServing Update - Role Replicas Scale Down
	t.Run("ModelServingRoleReplicasScaleDown", func(t *testing.T) {
		ms := createStandardModelServing("test-role-scale-down", 2, 3)

		// Create initial ModelServing
		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Wait for object to be available in cache
		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-role-scale-down")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Process initial creation
		err = lockedSync(context.Background(), "default/test-role-scale-down")
		assert.NoError(t, err)

		// Wait for pods to be created and synced to cache
		expectedPodCount := utils.ExpectedPodNum(ms) * int(*ms.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Initial status check
		verifyServingGroups(t, controller, ms, 2)
		verifyPodCount(t, controller, ms, 2)
		verifyRoles(t, controller, ms, 2)

		// Update ModelServing to role scale down
		updatedMS := ms.DeepCopy()
		updatedMS.Spec.Template.Roles[0].Replicas = ptr.To[int32](1) // Scale down to 1 role

		_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(
			context.Background(), updatedMS, metav1.UpdateOptions{})
		assert.NoError(t, err)

		// Wait for update to be available in cache
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			ms, err := controller.modelServingLister.ModelServings("default").Get("test-role-scale-down")
			return err == nil && *ms.Spec.Template.Roles[0].Replicas == 1
		})
		assert.True(t, found, "Updated ModelServing should be found in cache")

		// Process the update - may need multiple syncs for role scaling
		err = lockedSync(context.Background(), "default/test-role-scale-down")
		assert.NoError(t, err)

		requirement, err := labels.NewRequirement(
			workloadv1alpha1.RoleIDKey,
			selection.In,
			[]string{"prefill-1", "prefill-2"},
		)
		assert.NoError(t, err)

		selector := labels.NewSelector().Add(*requirement)
		podsToDelete, err := controller.podsLister.Pods("default").List(selector)
		assert.NoError(t, err)
		servicesToDelete, err := controller.servicesLister.Services("default").List(selector)
		assert.NoError(t, err)

		// Get the indexer of the Service Informer for simulating deletion
		svcIndexer := controller.servicesInformer.GetIndexer()

		// Simulate the deletion process of each Service
		for _, svc := range servicesToDelete {
			// Delete the Service from the indexer (simulating the Service disappearing from the cluster)
			err = svcIndexer.Delete(svc)
			assert.NoError(t, err)
		}

		// Get the indexer of the Pod Informer for simulating deletion
		podIndexer := controller.podsInformer.GetIndexer()

		// Simulate the deletion of each Pod
		for _, pod := range podsToDelete {
			// Delete the Pod from the indexer (simulating the Pod disappearing from the cluster)
			err = podIndexer.Delete(pod)
			assert.NoError(t, err)
			controller.deletePod(pod)
		}

		// Wait for pods to be created and synced to cache
		expectedPodCount = utils.ExpectedPodNum(updatedMS) * int(*updatedMS.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: updatedMS.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Verify ServingGroups were created in store
		verifyServingGroups(t, controller, updatedMS, 2)

		// Verify total number of roles across all groups matches spec (role scaling doesn't guarantee per-group equality)
		servingGroups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(updatedMS))
		assert.NoError(t, err)
		totalRoles := 0
		for _, g := range servingGroups {
			roles, err := controller.store.GetRoleList(utils.GetNamespaceName(updatedMS), g.Name, "prefill")
			assert.NoError(t, err)
			totalRoles += len(roles)
		}
		// After scale down, specRole.Replicas == 1 per group, 2 groups total => 2 roles
		assert.Equal(t, 2, totalRoles, "total prefill roles across all groups should match spec after scale down")

		// Verify total pods match expected count
		podSelector := labels.SelectorFromSet(map[string]string{
			workloadv1alpha1.ModelServingNameLabelKey: updatedMS.Name,
		})
		allPods, err := controller.podsLister.Pods("default").List(podSelector)
		assert.NoError(t, err)
		assert.Equal(t, expectedPodCount, len(allPods), "total pods across all groups should match expected count after scale down")
	})

	// Test Case 6: ModelServing Scale Down with BinPack Strategy
	t.Run("ModelServingBinPackScaleDown", func(t *testing.T) {
		// ModelServing with PodDeletionCost annotation - BinPack Scale
		ms := createStandardModelServing("test-binpack-scale", 4, 1)

		// Create initial ModelServing
		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{})
		assert.NoError(t, err)

		// Wait for object to be available in cache
		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-binpack-scale")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Process initial creation
		err = lockedSync(context.Background(), "default/test-binpack-scale")
		assert.NoError(t, err)

		// Wait for pods to be created and synced to cache
		expectedPodCount := utils.ExpectedPodNum(ms) * int(*ms.Spec.Replicas)
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
			})
			pods, _ := controller.podsLister.Pods("default").List(selector)
			return len(pods) == expectedPodCount
		})
		assert.True(t, found, "Pods should be created and synced to cache")

		// Initial status check
		verifyServingGroups(t, controller, ms, 4)
		verifyPodCount(t, controller, ms, 4)
		verifyRoles(t, controller, ms, 4)

		// Add PodDelectionCost annotations to pods
		// Get all pods and add different deletion costs
		pods, err := controller.podsLister.Pods("default").List(labels.SelectorFromSet(map[string]string{
			workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
		}))
		assert.NoError(t, err)

		// Assign different deletion costs to pods in different ServingGroups
		for _, pod := range pods {
			pod = pod.DeepCopy() // Informer objects are shared with event handlers.
			// Extract ServingGroup index from pod name or labels
			groupName, exists := pod.Labels[workloadv1alpha1.GroupNameLabelKey]
			assert.True(t, exists, "Pod should have GroupName label")

			// Determine ServingGroup index from name (e.g., test-binpack-scale-0, test-binpack-scale-1, etc.)
			var groupIndex int
			switch groupName {
			case "test-binpack-scale-0":
				groupIndex = 0
			case "test-binpack-scale-1":
				groupIndex = 1
			case "test-binpack-scale-2":
				groupIndex = 2
			case "test-binpack-scale-3":
				groupIndex = 3
			default:
				groupIndex = 0
			}

			// Add PodDelectionCost annotation - higher cost for group 0, lower for group 2
			cost := groupIndex * 30 // Group 0: 0, Group 1: 30, Group 2: 60, Group 3: 90
			if pod.Annotations == nil {
				pod.Annotations = make(map[string]string)
			}
			pod.Annotations[PodDeletionCostAnnotation] = fmt.Sprintf("%d", cost)

			// Update pod in indexer to simulate annotation addition
			podIndexer := controller.podsInformer.GetIndexer()
			err = podIndexer.Update(pod)
			assert.NoError(t, err)
		}

		// Update ModelServing to scale down from 4 to 1 ServingGroup
		updatedMS := ms.DeepCopy()
		updatedMS.Spec.Replicas = ptr.To[int32](1) // Scale down to 1 ServingGroup

		_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(
			context.Background(), updatedMS, metav1.UpdateOptions{})
		assert.NoError(t, err)

		// Wait for update to be available in cache
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			ms, err := controller.modelServingLister.ModelServings("default").Get("test-binpack-scale")
			return err == nil && *ms.Spec.Replicas == 1
		})
		assert.True(t, found, "Updated ModelServing should be found in cache")

		// Process the update
		err = lockedSync(context.Background(), "default/test-binpack-scale")
		assert.NoError(t, err)

		// Binpack scale-down is based on deletion cost rather than ordinal. Group
		// 3 has the highest cost and remains even though its ordinal is greater
		// than the new replica count.
		requirement, err := labels.NewRequirement(
			workloadv1alpha1.GroupNameLabelKey,
			selection.In,
			[]string{"test-binpack-scale-0", "test-binpack-scale-1", "test-binpack-scale-2"},
		)
		assert.NoError(t, err)

		selector := labels.NewSelector().Add(*requirement)
		podsToDelete, err := controller.podsLister.Pods("default").List(selector)
		assert.NoError(t, err)
		servicesToDelete, err := controller.servicesLister.Services("default").List(selector)
		assert.NoError(t, err)

		// Get the indexer of the Service Informer for simulating deletion
		svcIndexer := controller.servicesInformer.GetIndexer()

		// Simulate the deletion process of each Service
		for _, svc := range servicesToDelete {
			// Delete the Service from the indexer (simulating the Service disappearing from the cluster)
			err = svcIndexer.Delete(svc)
			assert.NoError(t, err)
		}

		// Get the indexer of the Pod Informer for simulating deletion
		podIndexer := controller.podsInformer.GetIndexer()

		// Simulate the deletion of each Pod
		for _, pod := range podsToDelete {
			// Delete the Pod from the indexer (simulating the Pod disappearing from the cluster)
			err = podIndexer.Delete(pod)
			assert.NoError(t, err)
			controller.deletePod(pod)
		}

		// Wait for controller to process deletions
		time.Sleep(100 * time.Millisecond)

		// Instead of using generic helpers (verifyServingGroups/verifyRoles/verifyPodCount) which
		// assume contiguous, fully-populated groups, perform targeted checks for the binpack case.
		servingGroups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(updatedMS))
		assert.NoError(t, err)
		assert.Equal(t, 1, len(servingGroups))

		remainingRoles, err := controller.store.GetRoleList(utils.GetNamespaceName(updatedMS), servingGroups[0].Name, "prefill")
		assert.NoError(t, err)
		assert.Equal(t, 1, len(remainingRoles))
		// We only assert that a single role remains; the exact ordinal is implementation-dependent.
		assert.NotEmpty(t, remainingRoles[0].Name)
	})

	// case 7: ModelServing with gang policy and PodGroups
	// This test verifies that when gang scheduling is enabled, PodGroups are created and updated
	// appropriately during the ModelServing lifecycle.
	t.Run("ModelServingGangPolicyPodGroups", func(t *testing.T) {
		// Create a ModelServing with gang policy enabled
		ms := createGangModelServing("test-gang-ms", 2, 2)

		// Add ModelServing to fake client
		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{},
		)
		assert.NoError(t, err)

		// Wait for object to be available in cache
		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-gang-ms")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Process initial creation
		err = lockedSync(context.Background(), "default/test-gang-ms")
		assert.NoError(t, err)

		// Verify ServingGroups were created in store
		verifyServingGroups(t, controller, ms, 2)

		// Wait until both PodGroups for this ModelServing are created
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			pgList, err := volcanoClient.SchedulingV1beta1().PodGroups("default").List(
				context.Background(), metav1.ListOptions{},
			)
			if err != nil {
				return false
			}
			pgForMI := 0
			for _, pg := range pgList.Items {
				if pg.Labels[workloadv1alpha1.ModelServingNameLabelKey] == ms.Name {
					pgForMI++
				}
			}
			return pgForMI == 2
		})
		assert.True(t, found, "two PodGroups should be created for two ServingGroups of this ModelServing")
		// Verify PodGroup spec fields
		pgList, err := volcanoClient.SchedulingV1beta1().PodGroups("default").List(
			context.Background(), metav1.ListOptions{},
		)
		assert.NoError(t, err)
		for _, pg := range pgList.Items {
			if pg.Labels[workloadv1alpha1.ModelServingNameLabelKey] != ms.Name {
				continue
			}
			// Check MinMember equals per-group pod count for this ModelServing
			expectedMinMember := int32(utils.ExpectedPodNum(ms))
			assert.Equal(t, expectedMinMember, pg.Spec.MinMember, "PodGroup MinMember should match expected per-servinggroup pod count")
		}

		t.Logf("Scaling up ModelServing replicas to trigger PodGroup updates")
		// Scale up ModelServing replicas to trigger PodGroup updates
		updatedMS := ms.DeepCopy()
		updatedMS.Spec.Replicas = ptr.To[int32](3)

		_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Update(
			context.Background(), updatedMS, metav1.UpdateOptions{},
		)
		assert.NoError(t, err)

		// Wait for update to be available in cache
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			ms, err := controller.modelServingLister.ModelServings("default").Get("test-gang-ms")
			return err == nil && *ms.Spec.Replicas == 3
		})
		assert.True(t, found, "Updated ModelServing should be found in cache")

		// Process the update - may need multiple syncs to create new PodGroup
		err = lockedSync(context.Background(), "default/test-gang-ms")
		assert.NoError(t, err)

		// Wait until three PodGroups for this ModelServing are created after scale up
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			pgList, err := volcanoClient.SchedulingV1beta1().PodGroups("default").List(
				context.Background(), metav1.ListOptions{},
			)
			if err != nil {
				return false
			}
			count := 0
			for _, pg := range pgList.Items {
				if pg.Labels[workloadv1alpha1.ModelServingNameLabelKey] == updatedMS.Name {
					count++
				}
			}
			return count == 3
		})
		assert.True(t, found, "three PodGroups should exist after scaling up to three ServingGroups for this ModelServing")

		// Verify PodGroup spec fields after scale up
		pgListScaleUp, err := volcanoClient.SchedulingV1beta1().PodGroups("default").List(
			context.Background(), metav1.ListOptions{},
		)
		assert.NoError(t, err)
		for _, pg := range pgListScaleUp.Items {
			if pg.Labels[workloadv1alpha1.ModelServingNameLabelKey] != updatedMS.Name {
				continue
			}
			// Check MinMember equals per-group pod count for this ModelServing
			expectedMinMember := int32(utils.ExpectedPodNum(updatedMS))
			assert.Equal(t, expectedMinMember, pg.Spec.MinMember, "PodGroup MinMember should match expected per-servinggroup pod count for updated ModelServing")
		}
	})

	// case 8: ModelServing gang policy disabled should cleanup PodGroups
	t.Run("ModelServingGangPolicyCleanupPodGroups", func(t *testing.T) {
		ms := createGangModelServing("test-gang-cleanup", 2, 1)

		_, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(
			context.Background(), ms, metav1.CreateOptions{},
		)
		assert.NoError(t, err)

		found := waitForObjectInCache(t, 2*time.Second, func() bool {
			_, err := controller.modelServingLister.ModelServings("default").Get("test-gang-cleanup")
			return err == nil
		})
		assert.True(t, found, "ModelServing should be found in cache after creation")

		// Wait until both PodGroups for this ModelServing are created
		found = waitForObjectInCache(t, 2*time.Second, func() bool {
			pgList, err := volcanoClient.SchedulingV1beta1().PodGroups("default").List(
				context.Background(), metav1.ListOptions{},
			)
			if err != nil {
				return false
			}
			count := 0
			for _, pg := range pgList.Items {
				if pg.Labels[workloadv1alpha1.ModelServingNameLabelKey] == ms.Name {
					count++
				}
			}
			return count == 2
		})
		assert.True(t, found, "two PodGroups should exist for this ModelServing")
	})
}

// assertPodDeleted asserts that a pod delete action was recorded by the fake client after startActions.
func assertPodDeleted(t *testing.T, kubeClient *kubefake.Clientset, startActions int, podName string, msg string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, action := range kubeClient.Actions()[startActions:] {
			deleteAction, ok := action.(kubetesting.DeleteAction)
			if ok && action.Matches("delete", "pods") && deleteAction.GetName() == podName {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond, msg)
}

// waitForObjectInCache waits for a specific object to appear in the cache
func waitForObjectInCache(t *testing.T, timeout time.Duration, checkFunc func() bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			t.Logf("Object not found in cache after %v timeout", timeout)
			return false
		case <-ticker.C:
			if checkFunc() {
				return true
			}
		}
	}
}

// createStandardModelServing Create a standard ModelServing
func createStandardModelServing(name string, replicas int32, roleReplicas int32) *workloadv1alpha1.ModelServing {
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      name,
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:      ptr.To[int32](replicas),
			SchedulerName: "volcano",
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     "prefill",
						Replicas: ptr.To[int32](roleReplicas),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "prefill-container",
										Image: "test-image:latest",
									},
								},
							},
						},
					},
				},
			},
			RecoveryPolicy: workloadv1alpha1.RoleRecreate,
		},
	}
}

// TestHandleDeletedPodNoneEnqueues verifies the RecoveryPolicy=None branch of
// handleDeletedPod: a deleted pod must re-enqueue the ModelServing so the
// reconcile loop refills it (deployment-style), and must NOT delete the whole
// role/serving group.
func TestHandleDeletedPodNoneEnqueues(t *testing.T) {
	ms := createStandardModelServing("ms-none-recovery", 1, 1)
	ms.Spec.RecoveryPolicy = workloadv1alpha1.NoneRestartPolicy
	h := newTestController(t, ms)
	controller := h.controller

	require.Eventually(t, func() bool {
		_, err := controller.modelServingLister.ModelServings("default").Get(ms.Name)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	drainWorkqueue(t, controller.workqueue)
	assertQueueEmpty(t, controller.workqueue)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ms.Namespace,
			Name:      ms.Name + "-0-prefill-0-0",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        ms.Name + "-0",
			},
		},
	}

	// None must enqueue the ModelServing for reconcile; the other policies
	// delete the role/serving group here, None must not.
	require.NoError(t, controller.handleDeletedPod(ms, ms.Name+"-0", pod))
	h.expectQueuedKey(namespacedKey(ms.Namespace, ms.Name))
}

// createGangModelServing creates a ModelServing with gang policy
func createGangModelServing(name string, replicas int32, roleReplicas int32) *workloadv1alpha1.ModelServing {
	ms := createStandardModelServing(name, replicas, roleReplicas)
	ms.Spec.Template.GangPolicy = &workloadv1alpha1.GangPolicy{
		MinRoleReplicas: map[string]int32{
			"prefill": roleReplicas,
		},
	}
	return ms
}

// verifyServingGroups Verify the number and name of ServingGroup
func verifyServingGroups(t *testing.T, controller *ModelServingController, ms *workloadv1alpha1.ModelServing, expectedCount int) {
	groups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
	assert.NoError(t, err)
	assert.Equal(t, expectedCount, len(groups), fmt.Sprintf("Should have %d ServingGroups", expectedCount))

	// Verify that the ServingGroup name follows the expected pattern
	expectedGroupNames := make([]string, expectedCount)
	for i := 0; i < expectedCount; i++ {
		expectedGroupNames[i] = fmt.Sprintf("%s-%d", ms.Name, i)
	}

	actualGroupNames := make([]string, len(groups))
	for i, group := range groups {
		actualGroupNames[i] = group.Name
	}
	assert.Equal(t, expectedGroupNames, actualGroupNames, "ServingGroup names should follow expected pattern")
}

// verifyPodCount Verify the number of Pods in each ServingGroup
func verifyPodCount(t *testing.T, controller *ModelServingController, ms *workloadv1alpha1.ModelServing, expectedGroups int) {
	expectPodNum := utils.ExpectedPodNum(ms)
	for i := 0; i < expectedGroups; i++ {
		groupName := fmt.Sprintf("%s-%d", ms.Name, i)
		groupSelector := labels.SelectorFromSet(map[string]string{
			workloadv1alpha1.GroupNameLabelKey: groupName,
		})

		groupPods, err := controller.podsLister.Pods(ms.Namespace).List(groupSelector)
		assert.NoError(t, err)
		assert.Equal(t, expectPodNum, len(groupPods), fmt.Sprintf("ServingGroup %s should have %d pods", groupName, expectPodNum))
	}
}

// verifyRoles Verify the number and name of Role
func verifyRoles(t *testing.T, controller *ModelServingController, ms *workloadv1alpha1.ModelServing, expectedGroups int) {
	// Traverse each ServingGroup
	servingGroups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
	assert.NoError(t, err)
	for _, group := range servingGroups {
		groupName := group.Name

		// Traverse each role defined in the ModelServing spec
		for _, specRole := range ms.Spec.Template.Roles {
			roleName := specRole.Name
			expectedRoleReplicas := int(*specRole.Replicas)

			// Get all instances of the role from the store
			roles, err := controller.store.GetRoleList(utils.GetNamespaceName(ms), groupName, roleName)
			assert.NoError(t, err, fmt.Sprintf("Should be able to get role list for %s in group %s", roleName, groupName))

			// Verify the number of roles
			assert.Equal(t, expectedRoleReplicas, len(roles),
				fmt.Sprintf("Group %s should have %d replicas of role %s", groupName, expectedRoleReplicas, roleName))

			// Verify role ID naming conventions
			expectedRoleIDs := make([]string, expectedRoleReplicas)
			for j := 0; j < expectedRoleReplicas; j++ {
				expectedRoleIDs[j] = fmt.Sprintf("%s-%d", roleName, j)
			}

			actualRoleIDs := make([]string, len(roles))
			for j, role := range roles {
				actualRoleIDs[j] = role.Name
			}

			assert.ElementsMatch(t, expectedRoleIDs, actualRoleIDs,
				fmt.Sprintf("Role IDs in group %s for role %s should follow expected pattern", groupName, roleName))
		}
	}
}

func TestFindMissingOrdinals(t *testing.T) {
	tests := []struct {
		name             string
		expectedCount    int
		existingOrdinals []int
		limit            int
		want             []int
	}{
		{name: "zero replicas", expectedCount: 0, existingOrdinals: []int{0}, limit: 1, want: []int{}},
		{name: "zero limit", expectedCount: 3, limit: 0, want: []int{}},
		{name: "empty", expectedCount: 3, limit: 3, want: []int{0, 1, 2}},
		{name: "continuous", expectedCount: 3, existingOrdinals: []int{0, 1, 2}, limit: 3, want: []int{}},
		{name: "gaps", expectedCount: 5, existingOrdinals: []int{0, 2, 4}, limit: 5, want: []int{1, 3}},
		{name: "limited gaps", expectedCount: 5, existingOrdinals: []int{0, 2, 4}, limit: 1, want: []int{1}},
		{name: "unsorted duplicates", expectedCount: 4, existingOrdinals: []int{2, 0, 2}, limit: 4, want: []int{1, 3}},
		{name: "ignore out of range", expectedCount: 3, existingOrdinals: []int{-1, 1, 10}, limit: 3, want: []int{0, 2}},
		{name: "int32 max replicas is lazy", expectedCount: math.MaxInt32, existingOrdinals: []int{0, 1}, limit: 2, want: []int{2, 3}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := []int{}
			forEachMissingOrdinal(tt.expectedCount, tt.existingOrdinals, tt.limit, func(ordinal int) bool {
				got = append(got, ordinal)
				return true
			})
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestScaleUpServingGroups tests the scaleUpServingGroups function with various scenarios
func TestScaleUpServingGroups(t *testing.T) {
	tests := []struct {
		name               string
		existingIndices    []int // Indices of existing ServingGroups
		expectedCount      int   // Target count for scale up
		expectedNewIndices []int // Expected indices for newly created groups
		expectNoCreation   bool  // Whether no new groups should be created
	}{
		{
			name:               "scale up from 0 to 2 groups",
			existingIndices:    []int{},
			expectedCount:      2,
			expectedNewIndices: []int{0, 1},
			expectNoCreation:   false,
		},
		{
			name:               "scale up from 1 to 3 groups with continuous indices",
			existingIndices:    []int{0},
			expectedCount:      3,
			expectedNewIndices: []int{1, 2},
			expectNoCreation:   false,
		},
		{
			name:               "scale up counts high ordinal as existing replica",
			existingIndices:    []int{0, 5}, // Gap: indices 1-4 missing
			expectedCount:      4,
			expectedNewIndices: []int{1, 2},
			expectNoCreation:   false,
		},
		{
			name:               "scale up with only high ordinal existing",
			existingIndices:    []int{10},
			expectedCount:      3,
			expectedNewIndices: []int{0, 1},
			expectNoCreation:   false,
		},
		{
			name:               "no scale up needed - validCount equals expectedCount",
			existingIndices:    []int{0, 1},
			expectedCount:      2,
			expectedNewIndices: []int{},
			expectNoCreation:   true,
		},
		{
			name:               "no scale up needed - validCount exceeds expectedCount",
			existingIndices:    []int{0, 1, 2},
			expectedCount:      2,
			expectedNewIndices: []int{},
			expectNoCreation:   true,
		},
		{
			name:               "scale up from single group",
			existingIndices:    []int{0},
			expectedCount:      5,
			expectedNewIndices: []int{1, 2, 3, 4},
			expectNoCreation:   false,
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fresh fake clients for each test to ensure isolation
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset()

			// Create controller without running it to avoid background sync interference
			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			// Create a unique ModelServing for this test
			msName := fmt.Sprintf("test-scaleup-%d", idx)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](int32(tt.expectedCount)),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			// Pre-populate the store with existing ServingGroups
			for _, ordinal := range tt.existingIndices {
				controller.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, "test-revision")
			}

			// Build the servingGroupList to pass to scaleUpServingGroups
			existingGroups := make([]datastore.ServingGroup, len(tt.existingIndices))
			for i, ordinal := range tt.existingIndices {
				existingGroups[i] = datastore.ServingGroup{
					Name: utils.GenerateServingGroupName(msName, ordinal),
				}
			}

			recordTestRevision(t, kubeClient, ms, "new-revision")
			// Call scaleUpServingGroups directly (not through syncModelServing)
			err = controller.scaleUpServingGroups(context.Background(), ms, existingGroups, tt.expectedCount, "new-revision")
			assert.NoError(t, err)

			// Verify the results
			groups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
			assert.NoError(t, err)

			if tt.expectNoCreation {
				// Verify no new groups were created
				assert.Equal(t, len(tt.existingIndices), len(groups), "No new groups should be created")
			} else {
				// Verify new indices are as expected
				for _, expectedIdx := range tt.expectedNewIndices {
					expectedName := utils.GenerateServingGroupName(msName, expectedIdx)
					found := false
					for _, g := range groups {
						if g.Name == expectedName {
							found = true
							break
						}
					}
					assert.True(t, found, "Expected group %s to be created", expectedName)
				}

				// Verify total groups count
				expectedTotal := len(tt.existingIndices) + len(tt.expectedNewIndices)
				assert.Equal(t, expectedTotal, len(groups), "Total group count should match expected")
				for _, expectedIdx := range tt.expectedNewIndices {
					assert.Less(t, expectedIdx, tt.expectedCount, "New ServingGroup ordinal must be within replicas")
				}
			}
		})
	}
}

// TestScaleUpServingGroupsStopsWhenControllerRevisionCreationFails verifies that
// scale-up does not create a ServingGroup whose revision has no persisted template
// snapshot. A partition-protected recovery may later need that ControllerRevision
// to reconstruct the historical Role templates. Continuing after snapshot creation
// fails would leave Pods and datastore entries referring to a revision that cannot
// be resolved, so the reconciliation must fail before creating any workload.
func TestScaleUpServingGroupsStopsWhenControllerRevisionCreationFails(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	// Simulate an API server failure while persisting the template snapshot for
	// new-revision. The workqueue will retry this reconciliation in production.
	kubeClient.PrependReactor("create", "controllerrevisions", func(kubetesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("injected ControllerRevision creation failure")
	})
	controller, err := NewModelServingController(
		kubeClient,
		kthenafake.NewSimpleClientset(),
		volcanofake.NewSimpleClientset(),
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-revision-failure"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     "prefill",
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "prefill", Image: "test-image"}}},
						},
					},
				},
			},
		},
	}

	_, err = controller.revisionHistory(context.Background(), ms).desiredRevision(context.Background())
	require.ErrorContains(t, err, "injected ControllerRevision creation failure")
	err = controller.scaleUpServingGroups(context.Background(), ms, nil, 1, "new-revision")
	require.ErrorContains(t, err, "ControllerRevision is missing")

	// The ControllerRevision must be created before Pods or datastore state. This
	// keeps the operation retryable and prevents partially created ServingGroups
	// from referencing a missing historical template.
	_, storeErr := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
	assert.ErrorIs(t, storeErr, datastore.ErrServingGroupNotFound)
	pods, listErr := kubeClient.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	assert.Empty(t, pods.Items)
}

// TestScaleUpRoles tests the scaleUpRoles function with various scenarios
func TestScaleUpRoles(t *testing.T) {
	tests := []struct {
		name string

		existingIndices    []int // Indices of existing Roles
		deletingIndices    []int // Subset of existingIndices that are RoleDeleting
		expectedCount      int   // Target count for scale up
		expectedNewIndices []int // Expected indices for newly created roles
		blockTargetStart   bool

		expectNoCreation bool // Whether no new roles should be created
	}{
		{
			name:               "scale up from 0 to 2 roles",
			existingIndices:    []int{},
			expectedCount:      2,
			expectedNewIndices: []int{0, 1},
			expectNoCreation:   false,
		},
		{
			name:               "scale up from 1 to 3 roles with continuous indices",
			existingIndices:    []int{0},
			expectedCount:      3,
			expectedNewIndices: []int{1, 2},
			expectNoCreation:   false,
		},
		{
			name:               "scale up fills gaps within replicas",
			existingIndices:    []int{0, 5}, // Gap: indices 1-4 missing
			expectedCount:      4,
			expectedNewIndices: []int{1, 2},
			expectNoCreation:   false,
		},
		{
			name:               "scale up with only high index existing",
			existingIndices:    []int{10},
			expectedCount:      3,
			expectedNewIndices: []int{0, 1},
			expectNoCreation:   false,
		},
		{
			name:               "no scale up needed - validCount equals expectedCount",
			existingIndices:    []int{0, 1},
			expectedCount:      2,
			expectedNewIndices: []int{},
			expectNoCreation:   true,
		},
		{
			name:               "no scale up needed - validCount exceeds expectedCount",
			existingIndices:    []int{0, 1, 2},
			expectedCount:      2,
			expectedNewIndices: []int{},
			expectNoCreation:   true,
		},
		{
			name:               "scale up from single role",
			existingIndices:    []int{0},
			expectedCount:      5,
			expectedNewIndices: []int{1, 2, 3, 4},
			expectNoCreation:   false,
		},
		{
			// RoleDeleting ordinals must reserve their index so scale-up does not recreate them.
			name:               "scale up reserves RoleDeleting ordinals",
			existingIndices:    []int{0, 1},
			deletingIndices:    []int{1},
			expectedCount:      3,
			expectedNewIndices: []int{2},
			expectNoCreation:   false,
		},
		{
			name:               "dependency gate blocks target-version scale up",
			existingIndices:    []int{0, 1},
			expectedCount:      4,
			expectedNewIndices: []int{},
			blockTargetStart:   true,
			expectNoCreation:   true,
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fresh fake clients for each test to ensure isolation
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset()

			// Create controller without running it to avoid background sync interference
			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			// Create a unique ModelServing for this test
			msName := fmt.Sprintf("test-scaleup-roles-%d", idx)
			roleName := "prefill"
			groupName := utils.GenerateServingGroupName(msName, 0)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](1),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     roleName,
								Replicas: ptr.To[int32](int32(tt.expectedCount)),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			deletingSet := make(map[int]bool, len(tt.deletingIndices))
			for _, ordinal := range tt.deletingIndices {
				deletingSet[ordinal] = true
			}

			// Pre-populate the store with ServingGroup and Roles
			nsn := utils.GetNamespaceName(ms)
			controller.store.AddServingGroup(nsn, 0, "test-revision")
			for _, ordinal := range tt.existingIndices {
				roleID := utils.GenerateRoleID("prefill", ordinal)
				controller.store.AddRole(nsn, groupName, "prefill", roleID, "test-revision", "test-roleTemplateHash")
				if deletingSet[ordinal] {
					assert.NoError(t, controller.store.UpdateRoleStatus(nsn, groupName, "prefill", roleID, datastore.RoleDeleting))
				}
			}

			// Build the roleList to pass to scaleUpRoles
			existingRoles := make([]datastore.Role, len(tt.existingIndices))
			for i, ordinal := range tt.existingIndices {
				status := datastore.RoleCreating
				if deletingSet[ordinal] {
					status = datastore.RoleDeleting
				}
				existingRoles[i] = datastore.Role{
					Name:   utils.GenerateRoleID("prefill", ordinal),
					Status: status,
				}
			}

			targetRole := ms.Spec.Template.Roles[0]

			recordTestRevision(t, kubeClient, ms, utils.ModelServingRevision(ms))
			// Call scaleUpRoles directly
			require.NoError(t, controller.scaleUpRoles(context.Background(), ms, groupName, targetRole, existingRoles, tt.expectedCount, 0, utils.ModelServingRevision(ms), !tt.blockTargetStart))

			// Verify the results
			roles, err := controller.store.GetRoleList(nsn, groupName, "prefill")
			assert.NoError(t, err)

			if tt.expectNoCreation {
				// Verify no new roles were created
				assert.Equal(t, len(tt.existingIndices), len(roles), "No new roles should be created")
			} else {
				// Verify new indices are as expected
				for _, expectedIdx := range tt.expectedNewIndices {
					expectedName := utils.GenerateRoleID("prefill", expectedIdx)
					found := false
					for _, r := range roles {
						if r.Name == expectedName {
							found = true
							break
						}
					}
					assert.True(t, found, "Expected role %s to be created", expectedName)
				}

				// RoleDeleting ordinals must stay reserved and not be recreated.
				for _, ordinal := range tt.deletingIndices {
					roleID := utils.GenerateRoleID("prefill", ordinal)
					assert.Equal(t, datastore.RoleDeleting, controller.store.GetRoleStatus(nsn, groupName, "prefill", roleID),
						"RoleDeleting ordinal %d should remain reserved", ordinal)
				}

				// Verify total roles count
				expectedTotal := len(tt.existingIndices) + len(tt.expectedNewIndices)
				assert.Equal(t, expectedTotal, len(roles), "Total role count should match expected")
				for _, expectedIdx := range tt.expectedNewIndices {
					assert.Less(t, expectedIdx, tt.expectedCount, "New Role ordinal must be within replicas")
				}
			}
		})
	}
}

func TestManageRoleReplicasWithPartitionProtectedServingGroupAlignsToControllerRevision(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()
	apiextfake := apiextfake.NewSimpleClientset()

	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
	assert.NoError(t, err)

	msName := "test-partition-scaleup-roles"
	roleName := "prefill"
	groupOrdinal := 0
	groupName := utils.GenerateServingGroupName(msName, groupOrdinal)

	oldRevision := "revision-old"
	newRevision := "revision-new"

	partition := intstr.FromInt32(1)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      msName,
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:      ptr.To[int32](1),
			SchedulerName: "volcano",
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
					Partition: &partition,
				},
			},
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     roleName,
						Replicas: ptr.To[int32](2),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{
									Name:  "prefill-container",
									Image: "new-image:latest",
								}},
							},
						},
					},
				},
			},
		},
		Status: workloadv1alpha1.ModelServingStatus{
			CurrentRevision: oldRevision,
		},
	}

	oldRoles := []workloadv1alpha1.Role{
		{
			Name:     roleName,
			Replicas: ptr.To[int32](1),
			EntryTemplate: workloadv1alpha1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "prefill-container",
						Image: "old-image:latest",
					}},
				},
			},
		},
	}

	_, err = utils.CreateControllerRevision(context.Background(), kubeClient, ms, oldRevision, oldRoles)
	assert.NoError(t, err)

	controller.store.AddServingGroup(utils.GetNamespaceName(ms), groupOrdinal, oldRevision)
	controller.store.AddRole(utils.GetNamespaceName(ms), groupName, roleName, utils.GenerateRoleID(roleName, 0), oldRevision, "roleTemplateHash")

	err = controller.syncRoleReplicas(context.Background(), ms, newRevision, nil)
	assert.NoError(t, err)

	roles, err := controller.store.GetRoleList(utils.GetNamespaceName(ms), groupName, roleName)
	assert.NoError(t, err)
	// Replica count is operational, not revisioned. Scaling uses the current
	// count while every protected replica retains the historical Pod template.
	assert.Equal(t, 2, len(roles))

	pods, err := kubeClient.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
	assert.NoError(t, err)
	for _, pod := range pods.Items {
		assert.Equal(t, oldRevision, utils.ObjectRevision(&pod))
		assert.Equal(t, "old-image:latest", pod.Spec.Containers[0].Image)
	}

	var createdPod *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Labels[workloadv1alpha1.RoleIDKey] == utils.GenerateRoleID(roleName, 0) && p.Labels[workloadv1alpha1.EntryLabelKey] == utils.Entry {
			createdPod = p
			break
		}
	}
	if assert.NotNil(t, createdPod) {
		assert.Equal(t, oldRevision, createdPod.Labels[workloadv1alpha1.RevisionLabelKey])
		if assert.NotEmpty(t, createdPod.Spec.Containers) {
			assert.Equal(t, "old-image:latest", createdPod.Spec.Containers[0].Image)
		}
	}
}

func TestManageRoleReplicas(t *testing.T) {
	tests := []struct {
		name             string
		roleReplicas     int32
		workerReplicas   int32
		initialRoleIDs   []int
		addEntryPod      bool
		mismatchOwnerUID bool
		expectedRoleSize int
		expectedPodCount int
		expectRequeue    bool
	}{
		{
			name:             "recreate missing pods when role count matches",
			roleReplicas:     1,
			workerReplicas:   1,
			initialRoleIDs:   []int{0},
			addEntryPod:      true,
			expectedRoleSize: 1,
			expectedPodCount: 2,
			expectRequeue:    false,
		},
		{
			name:             "scale up when role replicas are less than expected",
			roleReplicas:     2,
			workerReplicas:   0,
			initialRoleIDs:   []int{0},
			addEntryPod:      false,
			expectedRoleSize: 2,
			expectedPodCount: 2,
			expectRequeue:    false,
		},
		{
			name:             "scale down when role replicas are more than expected",
			roleReplicas:     1,
			workerReplicas:   0,
			initialRoleIDs:   []int{0, 1},
			addEntryPod:      false,
			expectedRoleSize: 1,
			expectedPodCount: 1,
			expectRequeue:    false,
		},
		{
			name:             "reenqueue when pod owner UID mismatches",
			roleReplicas:     1,
			workerReplicas:   0,
			initialRoleIDs:   []int{0},
			addEntryPod:      true,
			mismatchOwnerUID: true,
			expectedRoleSize: 1,
			expectedPodCount: 1,
			expectRequeue:    true,
		},
	}

	for idx, tt := range tests {
		// set klog verbsity to error to reduce test output noise

		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextClient := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
			assert.NoError(t, err)

			roleName := "default"
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      fmt.Sprintf("test-manage-role-%d", idx),
					UID:       types.UID(fmt.Sprintf("ms-uid-%d", idx)),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           roleName,
								Replicas:       ptr.To[int32](tt.roleReplicas),
								WorkerReplicas: tt.workerReplicas,
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{
											Name:  "entry-container",
											Image: "test-image:latest",
										}},
									},
								},
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{
											Name:  "worker-container",
											Image: "test-image:latest",
										}},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			groupName := utils.GenerateServingGroupName(ms.Name, 0)
			revision := utils.ModelServingRevision(ms)
			recordTestRevision(t, kubeClient, ms, revision)
			roleTemplateHash, err := utils.RoleRevisionHash(ms, roleName)
			require.NoError(t, err)
			controller.store.AddServingGroup(utils.GetNamespaceName(ms), 0, revision)
			for _, roleID := range tt.initialRoleIDs {
				controller.store.AddRole(utils.GetNamespaceName(ms), groupName, roleName, utils.GenerateRoleID(roleName, roleID), revision, roleTemplateHash)
			}

			if tt.addEntryPod {
				entryPod := utils.GenerateEntryPod(*ms.Spec.Template.Roles[0].DeepCopy(), ms, groupName, utils.GenerateRoleID(roleName, 0), revision, roleTemplateHash)
				entryPod.UID = "original-entry-uid"
				if tt.mismatchOwnerUID && len(entryPod.OwnerReferences) > 0 {
					entryPod.OwnerReferences[0].UID = types.UID("mismatched-uid")
				}
				_, err = kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), entryPod, metav1.CreateOptions{})
				assert.NoError(t, err)
				assert.NoError(t, controller.podsInformer.GetIndexer().Add(entryPod))
			}

			err = controller.manageRoleReplicasPerGroup(context.Background(), ms, groupName, ms.Spec.Template.Roles[0], 0, revision, true, nil)
			if tt.mismatchOwnerUID {
				require.ErrorContains(t, err, "does not match expected identity: owner=false")
			} else {
				require.NoError(t, err)
			}

			roles, err := controller.store.GetRoleList(utils.GetNamespaceName(ms), groupName, roleName)
			assert.NoError(t, err)
			activeRole := 0
			for i := range roles {
				if roles[i].Status != datastore.RoleDeleting {
					activeRole += 1
				}
			}
			assert.Equal(t, tt.expectedRoleSize, activeRole, "role list should match expected count")

			//if tt.expectedPodCount > 0 {
			selector := labels.SelectorFromSet(map[string]string{
				workloadv1alpha1.GroupNameLabelKey: groupName,
				workloadv1alpha1.RoleLabelKey:      roleName,
			})
			pods, err := kubeClient.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{LabelSelector: selector.String()})
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedPodCount, len(pods.Items), "pod count should match expected")
			if len(tt.initialRoleIDs) > int(tt.roleReplicas) {
				require.Len(t, pods.Items, 1)
				assert.Equal(t, utils.GenerateRoleID(roleName, 0), pods.Items[0].Labels[workloadv1alpha1.RoleIDKey], "the retained Role must keep its desired Pod")
				for _, action := range kubeClient.Actions() {
					if action.Matches("create", "pods") {
						created := action.(kubetesting.CreateAction).GetObject().(*corev1.Pod)
						assert.NotEqual(t, utils.GenerateRoleID(roleName, 1), created.Labels[workloadv1alpha1.RoleIDKey], "shrink must not refill the removed store-only Role first")
					}
				}
			}
			//}

			if tt.expectRequeue {
				require.Len(t, pods.Items, 1)
				assert.Equal(t, types.UID("original-entry-uid"), pods.Items[0].UID, "foreign Pod must not be replaced or adopted")
				requeued := waitForObjectInCache(t, 2*time.Second, func() bool {
					return controller.workqueue.Len() > 0
				})
				assert.True(t, requeued, "model serving should be requeued for owner UID mismatch")
			}
		})
	}
}

func TestManageRoleReplicasUsesMaxSurgeDuringRoleRollingUpdate(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	controller, err := NewModelServingController(
		kubeClient,
		kthenafake.NewSimpleClientset(),
		nil,
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	maxUnavailable := intstr.FromInt(0)
	maxSurge := intstr.FromInt(1)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "role-surge", UID: types.UID("role-surge-uid")},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:        ptr.To[int32](1),
			RecoveryPolicy:  workloadv1alpha1.RoleRecreate,
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
				Name:           "decode",
				Replicas:       ptr.To[int32](2),
				WorkerReplicas: 0,
				RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
					MaxUnavailable: &maxUnavailable,
					MaxSurge:       &maxSurge,
				},
				EntryTemplate: workloadv1alpha1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "entry", Image: "new-image"}}},
				},
			}}},
		},
	}
	oldRoles := ms.DeepCopy().Spec.Template.Roles
	oldRoles[0].EntryTemplate.Spec.Containers[0].Image = "old-image"
	_, err = utils.CreateControllerRevision(context.Background(), kubeClient, ms, "old-revision", oldRoles)
	require.NoError(t, err)
	key := utils.GetNamespaceName(ms)
	groupName := utils.GenerateServingGroupName(ms.Name, 0)
	old := ms.DeepCopy()
	old.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "old-image"
	_, err = utils.CreateControllerRevision(context.Background(), kubeClient, ms, "old-revision", old.Spec.Template.Roles)
	require.NoError(t, err)
	controller.store.AddServingGroup(key, 0, "old-revision")
	for ordinal := 0; ordinal < 2; ordinal++ {
		controller.store.AddRole(key, groupName, "decode", utils.GenerateRoleID("decode", ordinal), "old-revision", "old-hash")
	}

	recordTestRevision(t, kubeClient, ms, utils.ModelServingRevision(ms))
	newRevision := utils.ModelServingRevision(ms)
	require.NoError(t, controller.manageRoleReplicasPerGroup(context.Background(), ms, groupName, ms.Spec.Template.Roles[0], 0, newRevision, true, nil))

	roles, err := controller.store.GetRoleList(key, groupName, "decode")
	require.NoError(t, err)
	require.Len(t, roles, 3)
	assert.Equal(t, "decode-2", roles[2].Name)
	assert.Equal(t, newRevision, roles[2].Revision)
	targetHash, err := utils.RoleRevisionHash(ms, "decode")
	require.NoError(t, err)
	assert.Equal(t, targetHash, roles[2].RoleTemplateHash)

	pods, err := kubeClient.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, pods.Items, 3)
}

func TestHasUpdateableOutdatedRole(t *testing.T) {
	partition := intstr.FromInt(1)
	targetRole := workloadv1alpha1.Role{
		Name:     "decode",
		Replicas: ptr.To[int32](2),
		RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
			Partition: &partition,
		},
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "entry", Image: "new-image"}}},
		},
	}
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test", UID: "test-uid"},
		Spec: workloadv1alpha1.ModelServingSpec{
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
			Template:        workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{targetRole}},
		},
	}
	oldRole := *targetRole.DeepCopy()
	oldRole.EntryTemplate.Spec.Containers[0].Image = "old-image"
	kubeClient := kubefake.NewSimpleClientset()
	_, err := utils.CreateControllerRevision(context.Background(), kubeClient, ms, "old", []workloadv1alpha1.Role{oldRole})
	require.NoError(t, err)
	controller := &ModelServingController{kubeClientSet: kubeClient}
	newHash := utils.CalRoleTemplateHash(targetRole)

	tests := []struct {
		name  string
		roles []datastore.Role
		want  bool
	}{
		{
			name: "outdated replica after partition enables surge",
			roles: []datastore.Role{
				{Name: "decode-0", Revision: "old", RoleTemplateHash: "old-hash", Status: datastore.RoleRunning},
				{Name: "decode-4", Revision: "old", RoleTemplateHash: "old-hash", Status: datastore.RoleRunning},
			},
			want: true,
		},
		{
			name: "partition-protected outdated replica does not enable surge",
			roles: []datastore.Role{
				{Name: "decode-0", Revision: "old", RoleTemplateHash: "old-hash", Status: datastore.RoleRunning},
				{Name: "decode-4", RoleTemplateHash: newHash, Status: datastore.RoleRunning},
			},
		},
		{
			name: "all replicas updated",
			roles: []datastore.Role{
				{Name: "decode-0", RoleTemplateHash: newHash, Status: datastore.RoleRunning},
				{Name: "decode-4", RoleTemplateHash: newHash, Status: datastore.RoleRunning},
			},
		},
		{
			name: "deleting outdated replica does not enable surge",
			roles: []datastore.Role{
				{Name: "decode-0", RoleTemplateHash: newHash, Status: datastore.RoleRunning},
				{Name: "decode-4", Revision: "old", RoleTemplateHash: "old-hash", Status: datastore.RoleDeleting},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := controller.withRevisionHistory(context.Background(), ms)
			assert.Equal(t, tt.want, controller.hasUpdateableOutdatedRoleInRound(ctx, ms, "test-0", targetRole, tt.roles))
		})
	}
}

// TestScaleDownServingGroups tests the scaleDownServingGroups function with various scenarios
func TestScaleDownServingGroups(t *testing.T) {
	tests := []struct {
		name                   string
		existingIndices        []int    // Indices of existing ServingGroups
		expectedCount          int      // Target count after scale down
		expectedRemainingNames []string // Expected remaining ServingGroup names (without test prefix)
	}{
		{
			name:                   "scale down from 4 to 2 - delete highest indices",
			existingIndices:        []int{0, 1, 2, 3},
			expectedCount:          2,
			expectedRemainingNames: []string{"0", "1"}, // Higher indices deleted first
		},
		{
			name:                   "scale down from 3 to 1",
			existingIndices:        []int{0, 1, 2},
			expectedCount:          1,
			expectedRemainingNames: []string{"0"},
		},
		{
			name:                   "scale down from 5 to 3",
			existingIndices:        []int{0, 1, 2, 3, 4},
			expectedCount:          3,
			expectedRemainingNames: []string{"0", "1", "2"},
		},
		{
			name:                   "no scale down needed - equal count",
			existingIndices:        []int{0, 1},
			expectedCount:          2,
			expectedRemainingNames: []string{"0", "1"},
		},
		{
			name:                   "scale down with non-continuous indices",
			existingIndices:        []int{0, 2, 5, 8},
			expectedCount:          2,
			expectedRemainingNames: []string{"0", "2"}, // Higher indices (5, 8) deleted first
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			msName := fmt.Sprintf("test-scaledown-%d", idx)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](int32(tt.expectedCount)),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			// Pre-populate the store with existing ServingGroups
			for _, ordinal := range tt.existingIndices {
				controller.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, "test-revision")
			}

			// Build the servingGroupList to pass to scaleDownServingGroups
			existingGroups := make([]datastore.ServingGroup, len(tt.existingIndices))
			for i, ordinal := range tt.existingIndices {
				existingGroups[i] = datastore.ServingGroup{
					Name: utils.GenerateServingGroupName(msName, ordinal),
				}
			}

			// Call scaleDownServingGroups directly (no binpack - all scores are 0)
			err = controller.scaleDownServingGroups(context.Background(), ms, existingGroups, tt.expectedCount)
			assert.NoError(t, err)

			// Verify the results
			groups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
			assert.NoError(t, err)

			// Verify remaining group count
			assert.Equal(t, tt.expectedCount, len(groups), "Remaining group count should match expected")

			// Verify remaining group names
			actualNames := make([]string, len(groups))
			for i, g := range groups {
				// Extract just the index suffix from the name
				_, idx := utils.GetParentNameAndOrdinal(g.Name)
				actualNames[i] = fmt.Sprintf("%d", idx)
			}
			assert.ElementsMatch(t, tt.expectedRemainingNames, actualNames, "Remaining group indices should match expected")
		})
	}
}

// TestScaleDownServingGroupsWithPriorityAndDeletionCost tests the scaleDownServingGroups function with priority and deletion cost scenarios
func TestScaleDownServingGroupsWithPriorityAndDeletionCost(t *testing.T) {
	tests := []struct {
		name                   string
		existingIndices        []int
		expectedCount          int
		groupStatuses          map[int]datastore.ServingGroupStatus // Index -> Status
		podDeletionCosts       map[int]int                          // Index -> DeletionCost
		unschedulableGroups    []int
		expectedRemainingNames []string
		description            string
	}{
		{
			name:            "deletes unschedulable groups before groups that are starting",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   3,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupCreating,
				2: datastore.ServingGroupCreating,
				3: datastore.ServingGroupCreating,
			},
			podDeletionCosts: map[int]int{
				1: 1000, // High cost and low index, but the scheduler cannot place it
			},
			unschedulableGroups:    []int{1},
			expectedRemainingNames: []string{"0", "2", "3"},
			description:            "An unschedulable group should be deleted before other not-ready groups",
		},
		{
			name:            "deletes groups that are still creating before running groups",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupCreating, // Not ready - should be deleted first
				3: datastore.ServingGroupRunning,
			},
			podDeletionCosts:       map[int]int{},
			expectedRemainingNames: []string{"0", "1"}, // Group 2 (not ready) and highest ready index (3) deleted
			description:            "Groups in non-running state should be deleted first regardless of index",
		},
		{
			name:            "deletes groups with lower deletion cost first when all are running",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
			},
			podDeletionCosts: map[int]int{
				0: 100, // High cost - protected
				1: 50,  // Medium cost
				2: 0,   // Low cost - delete first
				3: 75,  // Medium-high cost
			},
			expectedRemainingNames: []string{"0", "3"}, // Groups 2 (cost 0) and 1 (cost 50) deleted, keeping 0 and 3
			description:            "Among ready groups, lower deletion cost should be deleted first",
		},
		{
			name:            "deletes creating groups even if they have high deletion cost",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupCreating, // Not ready - deleted first despite high cost
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
			},
			podDeletionCosts: map[int]int{
				0: 10,
				1: 1000, // Very high cost but not ready - still deleted
				2: 20,
				3: 30,
			},
			expectedRemainingNames: []string{"2", "3"}, // Group 1 (not ready) and Group 0 (lowest cost among ready) deleted
			description:            "Not-ready status should take priority over deletion cost",
		},
		{
			name:            "deletes scaling and deleting groups first then picks lowest cost among running",
			existingIndices: []int{0, 1, 2, 3, 4},
			expectedCount:   2,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupScaling, // Not ready
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupDeleting, // Not ready
				4: datastore.ServingGroupRunning,
			},
			podDeletionCosts: map[int]int{
				0: 100,
				1: 0,
				2: 50,
				3: 0,
				4: 200, // Highest cost among ready groups
			},
			expectedRemainingNames: []string{"0", "4"}, // Groups 1,3 (not ready) and 2 (lowest cost among ready) deleted
			description:            "Complex scenario with mixed status and costs",
		},
		{
			name:            "falls back to deleting higher indices when all groups are not ready",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupCreating,
				1: datastore.ServingGroupScaling,
				2: datastore.ServingGroupCreating,
				3: datastore.ServingGroupScaling,
			},
			podDeletionCosts:       map[int]int{},
			expectedRemainingNames: []string{"0", "1"}, // All not ready, delete by index
			description:            "When all groups are not ready, fall back to index-based deletion",
		},
		{
			name:            "uses higher index as tiebreaker when deletion costs are equal",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
			},
			podDeletionCosts: map[int]int{
				0: 50,
				1: 50, // Same cost as 0
				2: 50,
				3: 50,
			},
			expectedRemainingNames: []string{"0", "1"}, // All same cost, delete by index
			description:            "When deletion costs are equal, use index as tiebreaker",
		},
		{
			name:            "prioritizes deleting groups with negative deletion cost",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
			},
			podDeletionCosts: map[int]int{
				0: 100,
				1: -100, // Negative cost - high deletion priority
				2: 50,
				3: 75,
			},
			expectedRemainingNames: []string{"0", "3"}, // Group 1 (negative cost) and 2 (low positive cost) deleted
			description:            "Negative deletion cost should prioritize deletion",
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
			assert.NoError(t, err)

			msName := fmt.Sprintf("test-priority-scaledown-%d", idx)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
					UID:       types.UID(fmt.Sprintf("%s-uid", msName)),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](int32(tt.expectedCount)),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			podIndexer := controller.podsInformer.GetIndexer()

			// Pre-populate the store with existing ServingGroups and set their statuses
			for _, ordinal := range tt.existingIndices {
				groupName := utils.GenerateServingGroupName(msName, ordinal)
				controller.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, "test-revision")
				if status, exists := tt.groupStatuses[ordinal]; exists {
					controller.store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, status)
				}

				// Create a mock pod for each group with deletion cost annotation
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ms.Namespace,
						Name:      fmt.Sprintf("pod-%s", groupName),
						OwnerReferences: []metav1.OwnerReference{
							*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind),
						},
						Labels: map[string]string{
							workloadv1alpha1.ModelServingNameLabelKey: msName,
							workloadv1alpha1.GroupNameLabelKey:        groupName,
							workloadv1alpha1.RoleLabelKey:             "prefill",
							workloadv1alpha1.RoleIDKey:                "prefill-0",
						},
					},
				}

				// Add deletion cost annotation if specified
				if cost, exists := tt.podDeletionCosts[ordinal]; exists {
					if pod.Annotations == nil {
						pod.Annotations = make(map[string]string)
					}
					pod.Annotations[PodDeletionCostAnnotation] = fmt.Sprintf("%d", cost)
				}
				if slices.Contains(tt.unschedulableGroups, ordinal) {
					pod.Status.Conditions = []corev1.PodCondition{{
						Type:   corev1.PodScheduled,
						Status: corev1.ConditionFalse,
						Reason: corev1.PodReasonUnschedulable,
					}}
				}

				err := podIndexer.Add(pod)
				assert.NoError(t, err)
			}

			// Build the servingGroupList to pass to scaleDownServingGroups
			existingGroups := make([]datastore.ServingGroup, len(tt.existingIndices))
			for i, ordinal := range tt.existingIndices {
				existingGroups[i] = datastore.ServingGroup{
					Name: utils.GenerateServingGroupName(msName, ordinal),
				}
			}

			// Call scaleDownServingGroups with priority and deletion cost
			err = controller.scaleDownServingGroups(context.Background(), ms, existingGroups, tt.expectedCount)
			assert.NoError(t, err)

			// Manually delete ServingGroups that are marked as Deleting from the store
			// This simulates the deletion process that would happen in the real controller
			for _, ordinal := range tt.existingIndices {
				groupName := utils.GenerateServingGroupName(msName, ordinal)
				status := controller.store.GetServingGroupStatus(utils.GetNamespaceName(ms), groupName)
				if status == datastore.ServingGroupDeleting {
					// Simulate pods and services being deleted
					selector := labels.SelectorFromSet(map[string]string{
						workloadv1alpha1.GroupNameLabelKey: groupName,
					})
					pods, _ := controller.podsLister.Pods(ms.Namespace).List(selector)
					for _, pod := range pods {
						podIndexer.Delete(pod)
					}

					// Check if ServingGroup is fully deleted and remove from store
					if controller.isServingGroupDeleted(ms, groupName) {
						controller.store.DeleteServingGroup(utils.GetNamespaceName(ms), groupName)
					}
				}
			}

			// Verify the results
			groups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
			assert.NoError(t, err)

			// Verify remaining group count
			assert.Equal(t, tt.expectedCount, len(groups),
				fmt.Sprintf("[%s] Remaining group count should match expected", tt.description))

			// Verify remaining group names
			actualNames := make([]string, len(groups))
			for i, g := range groups {
				_, idx := utils.GetParentNameAndOrdinal(g.Name)
				actualNames[i] = fmt.Sprintf("%d", idx)
			}
			assert.ElementsMatch(t, tt.expectedRemainingNames, actualNames,
				fmt.Sprintf("[%s] Remaining group indices should match expected. Got: %v, Want: %v",
					tt.description, actualNames, tt.expectedRemainingNames))
		})
	}
}

// Partition limits template updates, not explicit shrink selection.
func TestScaleDownServingGroupsWithPartition(t *testing.T) {
	tests := []struct {
		name                   string
		partition              *intstr.IntOrString
		existingIndices        []int
		expectedCount          int
		podDeletionCosts       map[int]int // Index -> DeletionCost
		groupStatuses          map[int]datastore.ServingGroupStatus
		expectedRemainingNames []string
		description            string
	}{
		{
			name:            "partition does not override deletion costs",
			partition:       ptr.To(intstr.FromInt32(3)),
			existingIndices: []int{0, 1, 2, 3, 4},
			expectedCount:   3,
			podDeletionCosts: map[int]int{
				0: 0,
				1: 0,
				2: 0,
				3: 100,
				4: 50,
			},
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
				4: datastore.ServingGroupRunning,
			},
			expectedRemainingNames: []string{"0", "3", "4"},
			description:            "Low-cost groups are removed first, including below partition; ties prefer high ordinals",
		},
		{
			name:             "partition does not override NotReady priority",
			partition:        ptr.To(intstr.FromInt32(3)),
			existingIndices:  []int{0, 1, 2, 3, 4},
			expectedCount:    3,
			podDeletionCosts: map[int]int{},
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupCreating,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
				4: datastore.ServingGroupRunning,
			},
			expectedRemainingNames: []string{"0", "2", "3"},
			description:            "NotReady group 1 is removed before healthy group 4",
		},
		{
			name:            "sparse shrink keeps the higher-cost group",
			partition:       ptr.To(intstr.FromInt32(1)),
			existingIndices: []int{2, 5},
			expectedCount:   1,
			podDeletionCosts: map[int]int{
				2: 0,
				5: 100,
			},
			groupStatuses: map[int]datastore.ServingGroupStatus{
				2: datastore.ServingGroupRunning,
				5: datastore.ServingGroupRunning,
			},
			expectedRemainingNames: []string{"5"},
			description:            "Sparse identities do not change explicit shrink priority",
		},
		{
			name:            "no partition, all replicas can be deleted",
			partition:       nil,
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			podDeletionCosts: map[int]int{
				0: 100, // High cost
				1: 50,  // Medium cost
				2: 0,   // Low cost - should be deleted
				3: 75,  // Medium-high cost
			},
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
			},
			expectedRemainingNames: []string{"0", "3"}, // R-2 (low cost) and R-1 (medium cost) deleted
			description:            "Without partition, all replicas are candidates for deletion based on binpack scoring",
		},
		{
			name:            "legacy invalid partition does not block explicit shrink",
			partition:       ptr.To(intstr.FromInt32(5)),
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2, // Scale down to trigger deletion of protected replicas
			podDeletionCosts: map[int]int{
				0: 100, // High cost, protected
				1: 50,  // Medium cost, protected
				2: 0,   // Low cost, protected (should be deleted first)
				3: 200, // Very high cost, protected (should be deleted last)
			},
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
			},
			expectedRemainingNames: []string{"0", "3"}, // All groups are protected equally; binpack cost decides which remain
			description:            "Existing invalid partition does not suppress a safe replica-count decrease",
		},
		{
			name:            "legacy partition above new count does not override costs",
			partition:       ptr.To(intstr.FromInt32(3)),
			existingIndices: []int{0, 1, 2, 3, 4},
			expectedCount:   2, // Scale down below partition value
			podDeletionCosts: map[int]int{
				0: 100, // High cost, protected
				1: 50,  // Medium cost, protected
				2: 0,   // Low cost, protected
				3: 200, // Very high cost, not protected
				4: 150, // High cost, not protected
			},
			groupStatuses: map[int]datastore.ServingGroupStatus{
				0: datastore.ServingGroupRunning,
				1: datastore.ServingGroupRunning,
				2: datastore.ServingGroupRunning,
				3: datastore.ServingGroupRunning,
				4: datastore.ServingGroupRunning,
			},
			expectedRemainingNames: []string{"3", "4"},
			description:            "Even a legacy invalid partition does not change binpack cost ordering",
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
			assert.NoError(t, err)

			msName := fmt.Sprintf("test-partition-scaledown-%d", idx)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
					UID:       types.UID(fmt.Sprintf("%s-uid", msName)),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](int32(tt.expectedCount)),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: workloadv1alpha1.ServingGroupRollingUpdate,
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							Partition: tt.partition,
						},
					},
				},
			}

			podIndexer := controller.podsInformer.GetIndexer()

			// Pre-populate the store with existing ServingGroups and set their statuses
			for _, ordinal := range tt.existingIndices {
				groupName := utils.GenerateServingGroupName(msName, ordinal)
				controller.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, "test-revision")
				if status, exists := tt.groupStatuses[ordinal]; exists {
					controller.store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, status)
				}

				// Create a mock pod for each group with deletion cost annotation
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ms.Namespace,
						Name:      fmt.Sprintf("pod-%s", groupName),
						OwnerReferences: []metav1.OwnerReference{
							*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind),
						},
						Labels: map[string]string{
							workloadv1alpha1.ModelServingNameLabelKey: msName,
							workloadv1alpha1.GroupNameLabelKey:        groupName,
							workloadv1alpha1.RoleLabelKey:             "prefill",
							workloadv1alpha1.RoleIDKey:                "prefill-0",
						},
					},
				}

				// Add deletion cost annotation if specified
				if cost, exists := tt.podDeletionCosts[ordinal]; exists {
					if pod.Annotations == nil {
						pod.Annotations = make(map[string]string)
					}
					pod.Annotations[PodDeletionCostAnnotation] = fmt.Sprintf("%d", cost)
				}

				err := podIndexer.Add(pod)
				assert.NoError(t, err)
			}

			// Build the servingGroupList to pass to scaleDownServingGroups
			existingGroups := make([]datastore.ServingGroup, len(tt.existingIndices))
			for i, ordinal := range tt.existingIndices {
				existingGroups[i] = datastore.ServingGroup{
					Name: utils.GenerateServingGroupName(msName, ordinal),
				}
			}

			// Call scaleDownServingGroups with partition protection
			err = controller.scaleDownServingGroups(context.Background(), ms, existingGroups, tt.expectedCount)
			assert.NoError(t, err)

			// Manually delete ServingGroups that are marked as Deleting from the store
			// This simulates the deletion process that would happen in the real controller
			for _, ordinal := range tt.existingIndices {
				groupName := utils.GenerateServingGroupName(msName, ordinal)
				status := controller.store.GetServingGroupStatus(utils.GetNamespaceName(ms), groupName)
				if status == datastore.ServingGroupDeleting {
					// Simulate pods and services being deleted
					selector := labels.SelectorFromSet(map[string]string{
						workloadv1alpha1.GroupNameLabelKey: groupName,
					})
					pods, _ := controller.podsLister.Pods(ms.Namespace).List(selector)
					for _, pod := range pods {
						podIndexer.Delete(pod)
					}

					// Check if ServingGroup is fully deleted and remove from store
					if controller.isServingGroupDeleted(ms, groupName) {
						controller.store.DeleteServingGroup(utils.GetNamespaceName(ms), groupName)
					}
				}
			}

			// Verify the results
			groups, err := controller.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
			assert.NoError(t, err)

			// Verify remaining group count
			assert.Equal(t, tt.expectedCount, len(groups),
				fmt.Sprintf("[%s] Remaining group count should match expected", tt.description))

			// Verify remaining group names
			actualNames := make([]string, len(groups))
			for i, g := range groups {
				_, idx := utils.GetParentNameAndOrdinal(g.Name)
				actualNames[i] = fmt.Sprintf("%d", idx)
			}
			assert.ElementsMatch(t, tt.expectedRemainingNames, actualNames,
				fmt.Sprintf("[%s] Remaining group indices should match expected. Got: %v, Want: %v",
					tt.description, actualNames, tt.expectedRemainingNames))
		})
	}
}

func TestScaleDownServingGroupsDoesNotRepeatTerminatingDeletions(t *testing.T) {
	ms := createStandardModelServing("shrink-in-flight", 2, 1)
	ms.UID = "shrink-owner"
	c := newRevisionTestController(t, ms)
	key := utils.GetNamespaceName(ms)
	for ordinal, status := range []datastore.ServingGroupStatus{
		datastore.ServingGroupRunning, datastore.ServingGroupCreating,
		datastore.ServingGroupCreating, datastore.ServingGroupDeleting,
	} {
		group := utils.GenerateServingGroupName(ms.Name, ordinal)
		c.store.AddServingGroup(key, ordinal, "observed")
		require.NoError(t, c.store.UpdateServingGroupStatus(key, group, status))
		pod := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, group, "prefill-0", "observed", "hash")
		pod.UID = types.UID(pod.Name + "-uid")
		pod.Annotations = map[string]string{PodDeletionCostAnnotation: "100"}
		if ordinal == 1 || ordinal == 2 {
			pod.Annotations[PodDeletionCostAnnotation] = "-100"
		}
		_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
	}
	for attempt := 0; attempt < 2; attempt++ {
		groups, err := c.store.GetServingGroupByModelServing(key)
		require.NoError(t, err)
		require.NoError(t, c.scaleDownServingGroups(context.Background(), ms, groups, 2))
		require.Equal(t, datastore.ServingGroupRunning, c.store.GetServingGroupStatus(key, ms.Name+"-0"))
		require.Equal(t, datastore.ServingGroupCreating, c.store.GetServingGroupStatus(key, ms.Name+"-1"))
		require.Equal(t, datastore.ServingGroupDeleting, c.store.GetServingGroupStatus(key, ms.Name+"-2"))
		require.Equal(t, datastore.ServingGroupDeleting, c.store.GetServingGroupStatus(key, ms.Name+"-3"))
	}
}

// TestModelServingVersionControl tests the version control functionality for ModelServing
// This test verifies that when partition is set, deleted servingGroups below partition
// can be recreated with their historical revision instead of the new revision.
// The test directly calls scaleUpServingGroups to verify its behavior.
func TestModelServingVersionControl(t *testing.T) {
	tests := []struct {
		name                    string
		partition               *intstr.IntOrString
		initialReplicas         int32
		initialRevision         string
		existingGroups          []int // Ordinals of existing groups before scale up
		scaleUpTo               int32
		expectedRecreatedRevs   map[int]string // ordinal -> expected revision for recreated groups
		expectedCurrentRevision string
		expectedUpdateRevision  string
	}{
		{
			name:            "partition=2, create new group above partition should use new revision",
			partition:       ptr.To(intstr.FromInt32(2)),
			initialReplicas: 2, // R-0, R-1 (both < partition=2, protected)
			initialRevision: "revision-v1",
			existingGroups:  []int{0, 1}, // Existing groups
			scaleUpTo:       4,           // Create new groups R-2, R-3 (both >= partition=2, not protected)
			expectedRecreatedRevs: map[int]string{
				2: "revision-v2", // Should use new revision (ordinal >= partition)
				3: "revision-v2", // Should use new revision (ordinal >= partition)
			},
			expectedCurrentRevision: "revision-v1",
			expectedUpdateRevision:  "revision-v2",
		},
		{
			name:            "partition=2, recreate protected group should use historical revision",
			partition:       ptr.To(intstr.FromInt32(2)),
			initialReplicas: 3, // R-0, R-1, R-2 (R-0, R-1 < partition=2, R-2 >= partition=2)
			initialRevision: "revision-v1",
			existingGroups:  []int{0, 2}, // R-1 was deleted, needs to be recreated
			scaleUpTo:       4,           // Recreate R-1 and create R-3
			expectedRecreatedRevs: map[int]string{
				1: "revision-v1", // Should use historical revision (ordinal < partition, protected)
				3: "revision-v2", // Should use new revision (ordinal >= partition, new group)
			},
			expectedCurrentRevision: "revision-v1",
			expectedUpdateRevision:  "revision-v2",
		},
		{
			name:            "no partition, recreated group should use new revision",
			partition:       nil,
			initialReplicas: 3,
			initialRevision: "revision-v1",
			existingGroups:  []int{0, 1}, // R-2 was deleted
			scaleUpTo:       3,           // Recreate R-2
			expectedRecreatedRevs: map[int]string{
				2: "revision-v2", // Recreated group, should use new revision (no partition, no history)
			},
			expectedCurrentRevision: "revision-v1",
			expectedUpdateRevision:  "revision-v2",
		},
		{
			name:            "partition=3, recreate multiple groups below partition",
			partition:       ptr.To(intstr.FromInt32(3)),
			initialReplicas: 5,
			initialRevision: "revision-v1",
			existingGroups:  []int{0, 3, 4}, // R-1 and R-2 were deleted
			scaleUpTo:       5,              // Recreate R-1 and R-2
			expectedRecreatedRevs: map[int]string{
				1: "revision-v1", // Should use historical revision
				2: "revision-v1", // Should use historical revision
			},
			expectedCurrentRevision: "revision-v1",
			expectedUpdateRevision:  "revision-v2",
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			msName := fmt.Sprintf("test-version-control-%d", idx)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](tt.scaleUpTo),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: workloadv1alpha1.ServingGroupRollingUpdate,
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							Partition: tt.partition,
						},
					},
				},
				Status: workloadv1alpha1.ModelServingStatus{
					CurrentRevision: tt.initialRevision,
				},
			}

			// Create ControllerRevision for historical revision if partition is set
			// This simulates the scenario where a partition-protected group was deleted and its revision was recorded
			if tt.partition != nil {
				historicalRoles := ms.DeepCopy().Spec.Template.Roles
				historicalRoles[0].EntryTemplate.Spec.Containers[0].Image = "historical-image:v1"
				_, err := utils.CreateControllerRevision(context.Background(), kubeClient, ms, tt.initialRevision, historicalRoles)
				assert.NoError(t, err, "Failed to create ControllerRevision for initial revision")
			}

			// Set up existing groups in store (simulating the state before scale up)
			existingGroupsList := make([]datastore.ServingGroup, 0, len(tt.existingGroups))
			for _, ordinal := range tt.existingGroups {
				groupName := utils.GenerateServingGroupName(msName, ordinal)
				controller.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, tt.initialRevision)
				existingGroupsList = append(existingGroupsList, datastore.ServingGroup{
					Name:     groupName,
					Revision: tt.initialRevision,
				})
			}

			// Create ModelServing in API server first
			_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(context.Background(), ms, metav1.CreateOptions{})
			assert.NoError(t, err)

			// Add to informer indexer so lister can find it
			err = controller.modelServingsInformer.GetIndexer().Add(ms)
			assert.NoError(t, err)

			// Call scaleUpServingGroups directly to test its behavior
			newRevision := "revision-v2"
			recordTestRevision(t, kubeClient, ms, newRevision)
			err = controller.scaleUpServingGroups(context.Background(), ms, existingGroupsList, int(tt.scaleUpTo), newRevision)
			assert.NoError(t, err)

			// Verify created/recreated groups have correct revisions
			for ordinal, expectedRevision := range tt.expectedRecreatedRevs {
				groupName := utils.GenerateServingGroupName(msName, ordinal)
				revision, exists := controller.store.GetServingGroupRevision(utils.GetNamespaceName(ms), groupName)
				assert.True(t, exists, "Group at ordinal %d should exist", ordinal)
				if exists {
					assert.Equal(t, expectedRevision, revision,
						"Group at ordinal %d should have revision %s, got %s", ordinal, expectedRevision, revision)
				}
			}

			// Verify status revisions
			err = controller.UpdateModelServingStatus(ms, newRevision)
			assert.NoError(t, err)

			// Get updated ModelServing to check status
			updatedMS, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Get(context.Background(), msName, metav1.GetOptions{})
			assert.NoError(t, err)
			if tt.expectedCurrentRevision != "" {
				assert.Equal(t, tt.expectedCurrentRevision, updatedMS.Status.CurrentRevision,
					"CurrentRevision should match expected")
			}
			if tt.expectedUpdateRevision != "" {
				assert.Equal(t, tt.expectedUpdateRevision, updatedMS.Status.UpdateRevision,
					"UpdateRevision should match expected")
			}
		})
	}
}

// TestScaleUpServingGroups_TemplateRecovery tests that for ordinal < partition:
// 1. Priority: use template from ControllerRevision (recovery scenario)
// 2. Fail safely when a historical ControllerRevision no longer exists.
func TestScaleUpServingGroups_TemplateRecovery(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name                   string
		partition              int32
		ordinal                int
		hasControllerRevision  bool
		expectedTemplateSource string // "ControllerRevision" or "ms.Spec.Template.Roles"
		currentRevision        string
		initialTemplateRoles   []workloadv1alpha1.Role
		recoveryTemplateRoles  []workloadv1alpha1.Role // Template stored in ControllerRevision
		currentTemplateRoles   []workloadv1alpha1.Role // Current ms.Spec.Template.Roles
		wantError              bool
	}{
		{
			name:                   "recovery_with_controller_revision",
			partition:              3,
			ordinal:                1,
			hasControllerRevision:  true,
			expectedTemplateSource: "ControllerRevision",
			currentRevision:        "revision-v1",
			initialTemplateRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](2),
				},
			},
			recoveryTemplateRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](2),
				},
				{
					Name:     "decode",
					Replicas: ptr.To[int32](1),
				},
			},
			currentTemplateRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](3),
				},
			},
		},
		{
			name:                   "missing_historical_controller_revision_fails_safely",
			partition:              3,
			ordinal:                1,
			hasControllerRevision:  false,
			expectedTemplateSource: "ms.Spec.Template.Roles",
			currentRevision:        "revision-v1",
			initialTemplateRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](2),
				},
			},
			currentTemplateRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](2),
				},
			},
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			// Use short name to avoid Kubernetes label length limits
			msName := fmt.Sprintf("test-tmpl-rec-%d", len(tt.name))
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](5),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: tt.currentTemplateRoles,
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: workloadv1alpha1.ServingGroupRollingUpdate,
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							Partition: ptr.To(intstr.FromInt32(tt.partition)),
						},
					},
				},
				Status: workloadv1alpha1.ModelServingStatus{
					CurrentRevision: tt.currentRevision,
				},
			}

			// Create ControllerRevision with recovery template if needed
			if tt.hasControllerRevision {
				_, err := utils.CreateControllerRevision(ctx, kubeClient, ms, tt.currentRevision, tt.recoveryTemplateRoles)
				assert.NoError(t, err, "Failed to create ControllerRevision")
			}

			// Verify ControllerRevision exists or doesn't exist as expected
			cr, _ := utils.GetControllerRevision(ctx, kubeClient, ms, tt.currentRevision)
			if tt.hasControllerRevision {
				assert.NotNil(t, cr, "ControllerRevision should exist")
				// Verify the template stored in ControllerRevision
				recoveredRoles, err := utils.GetRolesFromControllerRevision(cr)
				assert.NoError(t, err)
				assert.Equal(t, len(tt.recoveryTemplateRoles), len(recoveredRoles), "Recovered roles count should match")
				for i, expectedRole := range tt.recoveryTemplateRoles {
					assert.Equal(t, expectedRole.Name, recoveredRoles[i].Name, "Recovered role name should match")
				}
			} else {
				// ControllerRevision should not exist (GetControllerRevision returns nil, nil for NotFound)
				assert.Nil(t, cr, "ControllerRevision should be nil when not found")
			}

			// Test scaleUpServingGroups with missing ordinal
			// Create existing groups but skip the target ordinal
			existingGroups := []datastore.ServingGroup{}
			for i := 0; i < int(tt.partition); i++ {
				if i != tt.ordinal {
					existingGroups = append(existingGroups, datastore.ServingGroup{
						Name:     utils.GenerateServingGroupName(msName, i),
						Revision: tt.currentRevision,
					})
					controller.store.AddServingGroup(utils.GetNamespaceName(ms), i, tt.currentRevision)
				}
			}

			newRevision := "revision-v2"
			err = controller.scaleUpServingGroups(ctx, ms, existingGroups, int(tt.partition), newRevision)
			if tt.wantError {
				assert.ErrorContains(t, err, "ControllerRevision is missing")
				return
			}
			assert.NoError(t, err)

			// Verify the group was created with correct revision
			groupName := utils.GenerateServingGroupName(msName, tt.ordinal)
			revision, exists := controller.store.GetServingGroupRevision(utils.GetNamespaceName(ms), groupName)
			assert.True(t, exists, "Group should be created")
			if exists {
				// For ordinal < partition, it should use CurrentRevision
				assert.Equal(t, tt.currentRevision, revision,
					"Group at ordinal %d should use CurrentRevision %s", tt.ordinal, tt.currentRevision)
			}

			// Verify which template was used by checking the created pods
			// Get pods for this group
			pods, err := kubeClient.CoreV1().Pods(ms.Namespace).List(ctx, metav1.ListOptions{
				LabelSelector: fmt.Sprintf("%s=%s", workloadv1alpha1.GroupNameLabelKey, groupName),
			})
			assert.NoError(t, err)

			if len(pods.Items) > 0 && tt.hasControllerRevision {
				// Check which roles exist in the pods to determine which template was used
				// If recovery template has "decode" role and current template doesn't,
				// pods with decode role indicate ControllerRevision template was used
				recoveryHasDecode := false
				currentHasDecode := false
				for _, role := range tt.recoveryTemplateRoles {
					if role.Name == "decode" {
						recoveryHasDecode = true
						break
					}
				}
				for _, role := range tt.currentTemplateRoles {
					if role.Name == "decode" {
						currentHasDecode = true
						break
					}
				}

				if recoveryHasDecode && !currentHasDecode {
					// Count roles by checking pod labels
					roleNames := make(map[string]bool)
					for _, pod := range pods.Items {
						roleName := pod.Labels[workloadv1alpha1.RoleLabelKey]
						if roleName != "" {
							roleNames[roleName] = true
						}
					}

					// If recovery template has decode but current doesn't, and we see decode pods,
					// it means ControllerRevision template was used
					if tt.expectedTemplateSource == "ControllerRevision" {
						assert.True(t, roleNames["decode"], "Should have decode role pods if ControllerRevision template was used")
					}
				}
			}
		})
	}
}

// TestUpdateModelServingStatusRevisionFields tests the CurrentRevision and UpdateRevision logic
// following StatefulSet's behavior
func TestUpdateModelServingStatusLabelSelector(t *testing.T) {
	tests := []struct {
		name           string
		msName         string
		existingGroups map[int]string // ordinal -> revision; nil means no groups (ErrServingGroupNotFound path)
		revision       string
	}{
		{
			name:           "no ServingGroups yet — labelSelector is set on empty status",
			msName:         "my-llm",
			existingGroups: nil,
			revision:       "rev-1",
		},
		{
			name:   "existing ServingGroups — labelSelector is set consistently",
			msName: "my-llm",
			existingGroups: map[int]string{
				0: "rev-1",
				1: "rev-1",
			},
			revision: "rev-1",
		},
		{
			name:   "name with special characters — selector encodes correctly",
			msName: "serving-gpt-4o-mini",
			existingGroups: map[int]string{
				0: "rev-abc",
			},
			revision: "rev-abc",
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextClient := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
			assert.NoError(t, err)

			replicas := int32(len(tt.existingGroups))
			if tt.existingGroups == nil {
				replicas = 1
			}
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      tt.msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To(replicas),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{Name: "c", Image: "img:latest"},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(context.Background(), ms, metav1.CreateOptions{})
			assert.NoError(t, err)
			err = controller.modelServingsInformer.GetIndexer().Add(ms)
			assert.NoError(t, err)

			// Populate store only when groups exist; nil means the "not found" path.
			if tt.existingGroups != nil {
				for ordinal, rev := range tt.existingGroups {
					controller.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, rev)
					groupName := utils.GenerateServingGroupName(tt.msName, ordinal)
					controller.store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, datastore.ServingGroupRunning)
				}
			}

			err = controller.UpdateModelServingStatus(ms, tt.revision)
			assert.NoError(t, err, "case %d: UpdateModelServingStatus should not error", idx)

			updated, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Get(context.Background(), tt.msName, metav1.GetOptions{})
			assert.NoError(t, err)

			expectedSelector := labels.Set{
				workloadv1alpha1.ModelServingNameLabelKey: tt.msName,
				workloadv1alpha1.EntryLabelKey:            utils.Entry,
				workloadv1alpha1.RoleLabelKey:             "prefill",
				workloadv1alpha1.RoleIDKey:                utils.GenerateRoleID("prefill", 0),
			}.String()

			assert.Equal(t, expectedSelector, updated.Status.LabelSelector,
				"case %d: status.labelSelector must be %q", idx, expectedSelector)
		})
	}
}

func TestUpdateModelServingStatusCountsAllServingGroups(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	controller, err := NewModelServingController(kubeClient, kthenaClient, nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "status-surge"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](2),
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
				Name: "decode", Replicas: ptr.To[int32](1),
			}}},
		},
		Status: workloadv1alpha1.ModelServingStatus{CurrentRevision: "old-revision"},
	}
	_, err = kthenaClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Create(context.Background(), ms, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, controller.modelServingsInformer.GetIndexer().Add(ms))

	key := utils.GetNamespaceName(ms)
	for ordinal := 0; ordinal < 3; ordinal++ {
		controller.store.AddServingGroup(key, ordinal, "new-revision")
		require.NoError(t, controller.store.UpdateServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, ordinal), datastore.ServingGroupRunning))
	}

	require.NoError(t, controller.UpdateModelServingStatus(ms, "new-revision"))
	updated, err := kthenaClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(context.Background(), ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int32(3), updated.Status.Replicas)
	assert.Equal(t, int32(3), updated.Status.AvailableReplicas)
	assert.Equal(t, int32(3), updated.Status.UpdatedReplicas)
	assert.Zero(t, updated.Status.CurrentReplicas)
	assert.Equal(t, "old-revision", updated.Status.CurrentRevision, "temporary capacity must drain before the baseline advances")
	assert.Equal(t, "new-revision", updated.Status.UpdateRevision)
	require.NotEmpty(t, updated.Status.Conditions)
	assert.Equal(t, string(workloadv1alpha1.ModelServingProgressing), updated.Status.Conditions[len(updated.Status.Conditions)-1].Type)
}

func TestUpdateModelServingStatusDistinguishesScalingFromRollingUpdate(t *testing.T) {
	tests := []struct {
		name           string
		replicas       int32
		groupRevisions []string
		newRevision    string
		wantCondition  workloadv1alpha1.ModelServingConditionType
	}{
		{
			name:           "pure scale up is progressing",
			replicas:       2,
			groupRevisions: []string{"current"},
			newRevision:    "current",
			wantCondition:  workloadv1alpha1.ModelServingProgressing,
		},
		{
			name:           "pure scale down is progressing",
			replicas:       1,
			groupRevisions: []string{"current", "current"},
			newRevision:    "current",
			wantCondition:  workloadv1alpha1.ModelServingProgressing,
		},
		{
			name:           "revision rollout is update in progress",
			replicas:       2,
			groupRevisions: []string{"old", "current"},
			newRevision:    "current",
			wantCondition:  workloadv1alpha1.ModelServingUpdateInProgress,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			controller, err := NewModelServingController(kubeClient, kthenaClient, nil, apiextfake.NewSimpleClientset())
			require.NoError(t, err)

			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "condition-state"},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To(tt.replicas),
					Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
						Name: "decode", Replicas: ptr.To[int32](1),
					}}},
				},
			}
			_, err = kthenaClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Create(context.Background(), ms, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, controller.modelServingsInformer.GetIndexer().Add(ms))

			key := utils.GetNamespaceName(ms)
			for ordinal, revision := range tt.groupRevisions {
				controller.store.AddServingGroup(key, ordinal, revision)
				require.NoError(t, controller.store.UpdateServingGroupStatus(
					key, utils.GenerateServingGroupName(ms.Name, ordinal), datastore.ServingGroupRunning,
				))
			}
			if slices.Contains(tt.groupRevisions, "old") {
				oldRoles := ms.DeepCopy().Spec.Template.Roles
				oldRoles[0].EntryTemplate.Spec.Containers = []corev1.Container{{Name: "decode", Image: "old-image"}}
				_, err = utils.CreateControllerRevision(context.Background(), kubeClient, ms, "old", oldRoles)
				require.NoError(t, err)
			}

			require.NoError(t, controller.UpdateModelServingStatus(ms, tt.newRevision))
			updated, err := kthenaClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(context.Background(), ms.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotEmpty(t, updated.Status.Conditions)
			assert.Equal(t, string(tt.wantCondition), updated.Status.Conditions[len(updated.Status.Conditions)-1].Type)
		})
	}
}

func TestUpdateModelServingStatusRevisionFields(t *testing.T) {
	tests := []struct {
		name                    string
		existingGroups          map[int]string // ordinal -> revision
		statusCurrentRevision   string         // Existing CurrentRevision in status
		newRevision             string         // New revision being applied
		expectedCurrentRevision string
		expectedUpdateRevision  string
		description             string
	}{
		{
			name: "no existing CurrentRevision, compute from groups",
			existingGroups: map[int]string{
				0: "revision-v1",
				1: "revision-v1",
				2: "revision-v1",
			},
			statusCurrentRevision:   "",
			newRevision:             "revision-v2",
			expectedCurrentRevision: "revision-v1", // Most common non-updated revision
			expectedUpdateRevision:  "revision-v2",
			description:             "When Status.CurrentRevision is empty, should compute from current groups",
		},
		{
			name: "existing CurrentRevision is valid, should keep it",
			existingGroups: map[int]string{
				0: "revision-v1",
				1: "revision-v1",
				2: "revision-v2", // Updated
			},
			statusCurrentRevision:   "revision-v1",
			newRevision:             "revision-v2",
			expectedCurrentRevision: "revision-v1", // Should keep existing CurrentRevision
			expectedUpdateRevision:  "revision-v2",
			description:             "When Status.CurrentRevision exists and is still valid, should keep it",
		},
		{
			name: "all groups updated, CurrentRevision should equal UpdateRevision",
			existingGroups: map[int]string{
				0: "revision-v2", // All updated
				1: "revision-v2",
				2: "revision-v2",
			},
			statusCurrentRevision:   "revision-v1", // Completed baseline no longer used by a live group.
			newRevision:             "revision-v2",
			expectedCurrentRevision: "revision-v2", // Should equal UpdateRevision when all updated
			expectedUpdateRevision:  "revision-v2",
			description:             "Complete Ready target capacity advances the prior completed baseline",
		},
		{
			name: "multiple old revisions, should use most common",
			existingGroups: map[int]string{
				0: "revision-v1",
				1: "revision-v1",
				2: "revision-v0", // Less common
				3: "revision-v2", // Updated
			},
			statusCurrentRevision:   "",
			newRevision:             "revision-v2",
			expectedCurrentRevision: "revision-v1", // Most common (2 groups)
			expectedUpdateRevision:  "revision-v2",
			description:             "When multiple old revisions exist, should use the most common one",
		},
		{
			name:                    "no groups exist",
			existingGroups:          map[int]string{},
			statusCurrentRevision:   "",
			newRevision:             "revision-v1",
			expectedCurrentRevision: "revision-v1", // Should equal UpdateRevision
			expectedUpdateRevision:  "revision-v1",
			description:             "When no groups exist, CurrentRevision should equal UpdateRevision",
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			msName := fmt.Sprintf("test-revision-fields-%d", idx)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
					UID:       types.UID(msName + "-owner"),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To(int32(len(tt.existingGroups))),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
				Status: workloadv1alpha1.ModelServingStatus{
					CurrentRevision: tt.statusCurrentRevision,
				},
			}

			// Create ModelServing in API server
			_, err = kthenaClient.WorkloadV1alpha1().ModelServings("default").Create(context.Background(), ms, metav1.CreateOptions{})
			assert.NoError(t, err)

			// Add to informer indexer so lister can find it
			err = controller.modelServingsInformer.GetIndexer().Add(ms)
			assert.NoError(t, err)

			_, err = utils.CreateControllerRevision(context.Background(), kubeClient, ms, tt.newRevision, ms.Spec.Template.Roles)
			require.NoError(t, err)
			// Create servingGroups with specified revisions
			for ordinal, revision := range tt.existingGroups {
				controller.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, revision)
				// Mark groups as Running to simulate real scenario
				groupName := utils.GenerateServingGroupName(msName, ordinal)
				role := ms.Spec.Template.Roles[0]
				addMergeReadyInstance(t, controller, ms, groupName, role, 0, revision, revision, utils.CalRoleTemplateHash(role))
				controller.store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, datastore.ServingGroupRunning)
			}

			// Call UpdateModelServingStatus
			err = controller.UpdateModelServingStatus(ms, tt.newRevision)
			assert.NoError(t, err)

			// Get updated ModelServing to check status
			updatedMS, err := kthenaClient.WorkloadV1alpha1().ModelServings("default").Get(context.Background(), msName, metav1.GetOptions{})
			assert.NoError(t, err)

			assert.Equal(t, tt.expectedCurrentRevision, updatedMS.Status.CurrentRevision,
				"CurrentRevision: %s", tt.description)
			assert.Equal(t, tt.expectedUpdateRevision, updatedMS.Status.UpdateRevision,
				"UpdateRevision: %s", tt.description)
		})
	}
}

// TestScaleDownRoles tests the scaleDownRoles function with various scenarios
func TestScaleDownRoles(t *testing.T) {
	tests := []struct {
		name                   string
		existingIndices        []int // Indices of existing Roles
		expectedCount          int   // Target count after scale down
		partition              *intstr.IntOrString
		roleStatuses           map[int]datastore.RoleStatus
		expectedRemainingNames []string // Expected remaining Role names (without test prefix)
	}{
		{
			name:                   "scale down from 4 to 2 - delete highest indices",
			existingIndices:        []int{0, 1, 2, 3},
			expectedCount:          2,
			expectedRemainingNames: []string{"prefill-0", "prefill-1"}, // Higher indices deleted first
		},
		{
			name:                   "scale down from 3 to 1",
			existingIndices:        []int{0, 1, 2},
			expectedCount:          1,
			expectedRemainingNames: []string{"prefill-0"},
		},
		{
			name:                   "scale down from 5 to 3",
			existingIndices:        []int{0, 1, 2, 3, 4},
			expectedCount:          3,
			expectedRemainingNames: []string{"prefill-0", "prefill-1", "prefill-2"},
		},
		{
			name:                   "no scale down needed - equal count",
			existingIndices:        []int{0, 1},
			expectedCount:          2,
			expectedRemainingNames: []string{"prefill-0", "prefill-1"},
		},
		{
			name:                   "scale down with non-continuous indices",
			existingIndices:        []int{0, 2, 5, 8},
			expectedCount:          2,
			expectedRemainingNames: []string{"prefill-0", "prefill-2"}, // Higher indices (5, 8) deleted first
		},
		{
			name:                   "partition does not change shrink ordering with sparse ordinals",
			existingIndices:        []int{1, 3, 5, 8},
			expectedCount:          2,
			partition:              ptr.To(intstr.FromInt(2)),
			expectedRemainingNames: []string{"prefill-1", "prefill-3"},
		},
		{
			name:                   "partition does not protect an unhealthy low ordinal from shrink",
			existingIndices:        []int{0, 1, 2},
			expectedCount:          2,
			partition:              ptr.To(intstr.FromInt(1)),
			roleStatuses:           map[int]datastore.RoleStatus{0: datastore.RoleCreating},
			expectedRemainingNames: []string{"prefill-1", "prefill-2"},
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			msName := fmt.Sprintf("test-role-scaledown-%d", idx)
			groupName := utils.GenerateServingGroupName(msName, 0)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](1),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](int32(tt.expectedCount)),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			ms.Spec.RolloutStrategy = &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate}
			targetRole := ms.Spec.Template.Roles[0]
			targetRole.RollingUpdateConfiguration.Partition = tt.partition

			// Pre-populate the store with ServingGroup and Roles
			controller.store.AddServingGroup(utils.GetNamespaceName(ms), 0, "test-revision")
			for _, ordinal := range tt.existingIndices {
				roleID := utils.GenerateRoleID("prefill", ordinal)
				controller.store.AddRole(utils.GetNamespaceName(ms), groupName, "prefill", roleID, "test-revision", "test-roleTemplateHash")
				status := datastore.RoleRunning
				if requested, exists := tt.roleStatuses[ordinal]; exists {
					status = requested
				}
				require.NoError(t, controller.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", roleID, status))
			}

			// Build the roleList to pass to scaleDownRoles
			existingRoles := make([]datastore.Role, len(tt.existingIndices))
			for i, ordinal := range tt.existingIndices {
				existingRoles[i] = datastore.Role{
					Name:   utils.GenerateRoleID("prefill", ordinal),
					Status: controller.store.GetRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", utils.GenerateRoleID("prefill", ordinal)),
				}
			}

			// Call scaleDownRoles directly (no binpack - all scores are 0)
			controller.scaleDownRoles(context.Background(), ms, groupName, targetRole, existingRoles, tt.expectedCount)

			// Verify the results
			roles, err := controller.store.GetRoleList(utils.GetNamespaceName(ms), groupName, "prefill")
			assert.NoError(t, err)
			activeRoleCount := 0
			activeRoles := []datastore.Role{}
			for i := range roles {
				if roles[i].Status != datastore.RoleDeleting {
					activeRoleCount += 1
					activeRoles = append(activeRoles, roles[i])
				}
			}
			// Verify remaining role count
			assert.Equal(t, tt.expectedCount, activeRoleCount, "Remaining role count should match expected")

			// Verify remaining role names
			actualNames := make([]string, len(activeRoles))
			for i, r := range activeRoles {
				actualNames[i] = r.Name
			}
			assert.ElementsMatch(t, tt.expectedRemainingNames, actualNames, "Remaining role names should match expected")
		})
	}
}

func TestScaleDownRolesSkipsDeletingRolesWhenActiveCountMatchesExpected(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()

	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
	assert.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-role-scaledown-skip-deleting",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:      ptr.To[int32](1),
			SchedulerName: "volcano",
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     "prefill",
						Replicas: ptr.To[int32](2),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "prefill-container",
										Image: "test-image:latest",
									},
								},
							},
						},
					},
				},
			},
			RecoveryPolicy: workloadv1alpha1.RoleRecreate,
		},
	}

	nsn := utils.GetNamespaceName(ms)
	groupName := utils.GenerateServingGroupName(ms.Name, 0)
	targetRole := ms.Spec.Template.Roles[0]
	controller.store.AddServingGroup(nsn, 0, "test-revision")
	assert.NoError(t, controller.store.UpdateServingGroupStatus(nsn, groupName, datastore.ServingGroupRunning))

	for _, roleID := range []string{"prefill-0", "prefill-1", "prefill-2"} {
		controller.store.AddRole(nsn, groupName, "prefill", roleID, "test-revision", "test-roleTemplateHash")
		assert.NoError(t, controller.store.UpdateRoleStatus(nsn, groupName, "prefill", roleID, datastore.RoleRunning))
	}
	assert.NoError(t, controller.store.UpdateRoleStatus(nsn, groupName, "prefill", "prefill-2", datastore.RoleDeleting))

	roleList, err := controller.store.GetRoleList(nsn, groupName, "prefill")
	assert.NoError(t, err)

	controller.scaleDownRoles(context.Background(), ms, groupName, targetRole, roleList, 2)

	assert.Equal(t, datastore.ServingGroupRunning, controller.store.GetServingGroupStatus(nsn, groupName))
	assert.Equal(t, datastore.RoleRunning, controller.store.GetRoleStatus(nsn, groupName, "prefill", "prefill-0"))
	assert.Equal(t, datastore.RoleRunning, controller.store.GetRoleStatus(nsn, groupName, "prefill", "prefill-1"))
	assert.Equal(t, datastore.RoleDeleting, controller.store.GetRoleStatus(nsn, groupName, "prefill", "prefill-2"))
}

// TestScaleDownRolesWithPriorityAndDeletionCost tests the scaleDownRoles function with priority and deletion cost scenarios
func TestScaleDownRolesWithPriorityAndDeletionCost(t *testing.T) {
	tests := []struct {
		name                   string
		existingIndices        []int
		expectedCount          int
		roleStatuses           map[int]datastore.RoleStatus // Index -> Status
		podDeletionCosts       map[int]int                  // Index -> DeletionCost
		expectedRemainingNames []string
		description            string
	}{
		{
			name:            "deletes roles that are still creating before running roles",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleRunning,
				2: datastore.RoleCreating, // Not ready - should be deleted first
				3: datastore.RoleRunning,
			},
			podDeletionCosts:       map[int]int{},
			expectedRemainingNames: []string{"prefill-0", "prefill-1"}, // Role 2 (not ready) and highest ready index (3) deleted
			description:            "Roles in non-running state should be deleted first regardless of index",
		},
		{
			name:            "deletes roles with lower deletion cost first when all are running",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleRunning,
				2: datastore.RoleRunning,
				3: datastore.RoleRunning,
			},
			podDeletionCosts: map[int]int{
				0: 100, // High cost - protected
				1: 50,  // Medium cost
				2: 0,   // Low cost - delete first
				3: 75,  // Medium-high cost
			},
			expectedRemainingNames: []string{"prefill-0", "prefill-3"}, // Roles 2 (cost 0) and 1 (cost 50) deleted, keeping 0 and 3
			description:            "Among ready roles, lower deletion cost should be deleted first",
		},
		{
			name:            "deletes creating roles even if they have high deletion cost",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleCreating, // Not ready - deleted first despite high cost
				2: datastore.RoleRunning,
				3: datastore.RoleRunning,
			},
			podDeletionCosts: map[int]int{
				0: 10,
				1: 1000, // Very high cost but not ready - still deleted
				2: 20,
				3: 30,
			},
			expectedRemainingNames: []string{"prefill-2", "prefill-3"}, // Role 1 (not ready) and Role 0 (lowest cost among ready) deleted
			description:            "Not-ready status should take priority over deletion cost",
		},
		{
			name:            "skips deleting roles and deletes not-found roles first then picks lowest cost among running",
			existingIndices: []int{0, 1, 2, 3, 4},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleNotFound, // Not ready
				2: datastore.RoleRunning,
				3: datastore.RoleDeleting, // Already deleting, should be skipped
				4: datastore.RoleRunning,
			},
			podDeletionCosts: map[int]int{
				0: 100,
				1: 0,
				2: 50,
				3: 0,
				4: 200, // Highest cost among ready roles
			},
			expectedRemainingNames: []string{"prefill-0", "prefill-4"}, // Role 3 is already deleting; roles 1 and 2 are newly deleted
			description:            "Complex scenario with mixed status and costs skips already deleting roles",
		},
		{
			name:            "falls back to deleting higher indices when all roles are not ready",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleCreating,
				1: datastore.RoleCreating,
				2: datastore.RoleNotFound,
				3: datastore.RoleCreating,
			},
			podDeletionCosts:       map[int]int{},
			expectedRemainingNames: []string{"prefill-0", "prefill-1"}, // All not ready, delete by index
			description:            "When all roles are not ready, fall back to index-based deletion",
		},
		{
			name:            "uses higher index as tiebreaker when deletion costs are equal",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleRunning,
				2: datastore.RoleRunning,
				3: datastore.RoleRunning,
			},
			podDeletionCosts: map[int]int{
				0: 50,
				1: 50, // Same cost as 0
				2: 50,
				3: 50,
			},
			expectedRemainingNames: []string{"prefill-0", "prefill-1"}, // All same cost, delete by index
			description:            "When deletion costs are equal, use index as tiebreaker",
		},
		{
			name:            "prioritizes deleting roles with negative deletion cost",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleRunning,
				2: datastore.RoleRunning,
				3: datastore.RoleRunning,
			},
			podDeletionCosts: map[int]int{
				0: 100,
				1: -100, // Negative cost - high deletion priority
				2: 50,
				3: 75,
			},
			expectedRemainingNames: []string{"prefill-0", "prefill-3"}, // Role 1 (negative cost) and 2 (low positive cost) deleted
			description:            "Negative deletion cost should prioritize deletion",
		},
		{
			name:            "treats roles without deletion cost annotation as zero cost",
			existingIndices: []int{0, 1, 2, 3},
			expectedCount:   2,
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleRunning,
				2: datastore.RoleRunning,
				3: datastore.RoleRunning,
			},
			podDeletionCosts: map[int]int{
				0: 100, // High cost
				2: 50,  // Medium cost
				// Roles 1 and 3 have no explicit cost (default to 0)
			},
			expectedRemainingNames: []string{"prefill-0", "prefill-2"}, // Roles 1 and 3 (default cost 0) deleted, keeping 0 and 2
			description:            "Roles without explicit deletion cost should default to 0",
		},
	}

	for idx, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
			assert.NoError(t, err)

			msName := fmt.Sprintf("test-role-priority-scaledown-%d", idx)
			groupName := utils.GenerateServingGroupName(msName, 0)
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      msName,
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:      ptr.To[int32](1),
					SchedulerName: "volcano",
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](int32(tt.expectedCount)),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "prefill-container",
												Image: "test-image:latest",
											},
										},
									},
								},
							},
						},
					},
					RecoveryPolicy: workloadv1alpha1.RoleRecreate,
				},
			}

			targetRole := ms.Spec.Template.Roles[0]
			podIndexer := controller.podsInformer.GetIndexer()

			// Pre-populate the store with ServingGroup and Roles
			controller.store.AddServingGroup(utils.GetNamespaceName(ms), 0, "test-revision")
			for _, ordinal := range tt.existingIndices {
				roleID := utils.GenerateRoleID("prefill", ordinal)
				controller.store.AddRole(utils.GetNamespaceName(ms), groupName, "prefill", roleID, "test-revision", "test-roleTemplateHash")
				if status, exists := tt.roleStatuses[ordinal]; exists {
					controller.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", roleID, status)
				}

				// Create a mock pod for each role with deletion cost annotation
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ms.Namespace,
						Name:      fmt.Sprintf("pod-%s", roleID),
						Labels: map[string]string{
							workloadv1alpha1.ModelServingNameLabelKey: msName,
							workloadv1alpha1.GroupNameLabelKey:        groupName,
							workloadv1alpha1.RoleLabelKey:             "prefill",
							workloadv1alpha1.RoleIDKey:                roleID,
						},
					},
				}

				// Add deletion cost annotation if specified
				if cost, exists := tt.podDeletionCosts[ordinal]; exists {
					if pod.Annotations == nil {
						pod.Annotations = make(map[string]string)
					}
					pod.Annotations[PodDeletionCostAnnotation] = fmt.Sprintf("%d", cost)
				}

				err := podIndexer.Add(pod)
				assert.NoError(t, err)
			}

			// Build the roleList to pass to scaleDownRoles
			existingRoles := make([]datastore.Role, len(tt.existingIndices))
			for i, ordinal := range tt.existingIndices {
				status := datastore.RoleCreating
				if roleStatus, exists := tt.roleStatuses[ordinal]; exists {
					status = roleStatus
				}
				existingRoles[i] = datastore.Role{
					Name:   utils.GenerateRoleID("prefill", ordinal),
					Status: status,
				}
			}

			// Call scaleDownRoles with priority and deletion cost
			controller.scaleDownRoles(context.Background(), ms, groupName, targetRole, existingRoles, tt.expectedCount)

			// Manually delete Roles that are marked as Deleting from the store
			// This simulates the deletion process that would happen in the real controller
			for _, ordinal := range tt.existingIndices {
				roleID := utils.GenerateRoleID("prefill", ordinal)
				status := controller.store.GetRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", roleID)
				if status == datastore.RoleDeleting {
					// Simulate pods and services being deleted
					selector := labels.SelectorFromSet(map[string]string{
						workloadv1alpha1.GroupNameLabelKey: groupName,
						workloadv1alpha1.RoleLabelKey:      "prefill",
						workloadv1alpha1.RoleIDKey:         roleID,
					})
					pods, _ := controller.podsLister.Pods(ms.Namespace).List(selector)
					for _, pod := range pods {
						podIndexer.Delete(pod)
					}

					// Check if Role is fully deleted and remove from store
					if controller.isRoleDeleted(ms, groupName, "prefill", roleID) {
						controller.store.DeleteRole(utils.GetNamespaceName(ms), groupName, "prefill", roleID)
					}
				}
			}

			// Verify the results
			roles, err := controller.store.GetRoleList(utils.GetNamespaceName(ms), groupName, "prefill")
			assert.NoError(t, err)

			// Verify remaining role count
			assert.Equal(t, tt.expectedCount, len(roles),
				fmt.Sprintf("[%s] Remaining role count should match expected", tt.description))

			// Verify remaining role names
			actualNames := make([]string, len(roles))
			for i, r := range roles {
				actualNames[i] = r.Name
			}
			assert.ElementsMatch(t, tt.expectedRemainingNames, actualNames,
				fmt.Sprintf("[%s] Remaining role names should match expected. Got: %v, Want: %v",
					tt.description, actualNames, tt.expectedRemainingNames))
		})
	}
}

// TestCalculateRoleScore tests the priority-based scoring for role scale-down
func TestCalculateRoleScore(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()

	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
	assert.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-scoring",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:      ptr.To[int32](1),
			SchedulerName: "volcano",
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     "prefill",
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "prefill-container",
										Image: "test-image:latest",
									},
								},
							},
						},
					},
				},
			},
			RecoveryPolicy: workloadv1alpha1.RoleRecreate,
		},
	}

	groupName := utils.GenerateServingGroupName(ms.Name, 0)

	tests := []struct {
		name             string
		roleStatus       datastore.RoleStatus
		podDeletionCost  int
		expectedPriority int
		description      string
	}{
		{
			name:             "creating_status",
			roleStatus:       datastore.RoleCreating,
			podDeletionCost:  0,
			expectedPriority: 0, // PriorityUnhealthy
			description:      "Creating status should not be ready",
		},
		{
			name:             "notfound_status",
			roleStatus:       datastore.RoleNotFound,
			podDeletionCost:  0,
			expectedPriority: 0, // PriorityUnhealthy
			description:      "NotFound status should not be ready",
		},
		{
			name:             "running_status",
			roleStatus:       datastore.RoleRunning,
			podDeletionCost:  0,
			expectedPriority: 1, // PriorityHealthy
			description:      "Running status should be ready",
		},
		{
			name:             "deleting_status",
			roleStatus:       datastore.RoleDeleting,
			podDeletionCost:  0,
			expectedPriority: 0, // PriorityUnhealthy
			description:      "Deleting status should not be ready",
		},
		{
			name:             "positive_deletion_cost",
			roleStatus:       datastore.RoleCreating,
			podDeletionCost:  50,
			expectedPriority: 0, // PriorityUnhealthy // Creating status is not ready
			description:      "Positive deletion cost with Creating status",
		},
		{
			name:             "large_deletion_cost",
			roleStatus:       datastore.RoleRunning,
			podDeletionCost:  500, // No longer capped
			expectedPriority: 1,   // PriorityReady // Running status is ready
			description:      "Large deletion cost with Running status",
		},
		{
			name:             "negative_deletion_cost",
			roleStatus:       datastore.RoleCreating,
			podDeletionCost:  -500, // No longer capped
			expectedPriority: 0,    // PriorityNotReady // Creating status is not ready
			description:      "Negative deletion cost with Creating status",
		},
		{
			name:             "extra_positive_deletion_cost",
			roleStatus:       datastore.RoleRunning,
			podDeletionCost:  99, //
			expectedPriority: 1,  // PriorityReady // Running status is ready
			description:      "Positive deletion cost with Running status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset store for each test
			controller.store = datastore.New()

			// Pre-populate the store with ServingGroup and Role
			controller.store.AddServingGroup(utils.GetNamespaceName(ms), 0, "test-revision")
			controller.store.AddRole(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", "test-revision", "test-roleTemplateHash")
			controller.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, "prefill", "prefill-0", tt.roleStatus)

			// Create a mock pod with deletion cost
			podIndexer := controller.podsInformer.GetIndexer()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "pod-prefill-0",
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
						workloadv1alpha1.GroupNameLabelKey:        groupName,
						workloadv1alpha1.RoleLabelKey:             "prefill",
						workloadv1alpha1.RoleIDKey:                "prefill-0",
						workloadv1alpha1.EntryLabelKey:            utils.Entry,
					},
					Annotations: map[string]string{
						PodDeletionCostAnnotation: fmt.Sprintf("%d", tt.podDeletionCost),
					},
				},
			}
			err := podIndexer.Add(pod)
			assert.NoError(t, err)

			// Calculate score
			score := controller.calculateRoleScore(ms, groupName, "prefill", "prefill-0")

			// Verify the Priority field
			assert.Equal(t, tt.expectedPriority, score.Priority,
				fmt.Sprintf("%s: expected Priority %d, got %d", tt.description, tt.expectedPriority, score.Priority))

			// Verify the deletion cost matches expected
			assert.Equal(t, tt.podDeletionCost, score.DeletionCost,
				fmt.Sprintf("%s: expected deletion cost %d, got %d", tt.description, tt.podDeletionCost, score.DeletionCost))
		})
	}
}

// TestScaleDownRolesRunningStatusDeprioritized tests that roles with RoleRunning status
// are deprioritized (deleted last) during scale-down operations compared to roles
// in RoleCreating or RoleNotFound states.
func TestScaleDownRolesRunningStatusDeprioritized(t *testing.T) {
	tests := []struct {
		name                   string
		existingIndices        []int
		roleStatuses           map[int]datastore.RoleStatus
		expectedCount          int
		expectedRemainingNames []string
		description            string
	}{
		{
			name:            "keeps running roles and deletes creating roles first",
			existingIndices: []int{0, 1, 2},
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleCreating, // Not ready - should be deleted first
				2: datastore.RoleRunning,
			},
			expectedCount:          2,
			expectedRemainingNames: []string{"prefill-0", "prefill-2"},
			description:            "RoleCreating (index 1) should be deleted before RoleRunning roles",
		},
		{
			name:            "keeps running roles and deletes not-found roles first",
			existingIndices: []int{0, 1, 2},
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleNotFound, // Not ready - should be deleted first
				2: datastore.RoleRunning,
			},
			expectedCount:          2,
			expectedRemainingNames: []string{"prefill-0", "prefill-2"},
			description:            "RoleNotFound (index 1) should be deleted before RoleRunning roles",
		},
		{
			name:            "deletes higher index roles first when all are running",
			existingIndices: []int{0, 1, 2, 3},
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleRunning,
				1: datastore.RoleRunning,
				2: datastore.RoleRunning,
				3: datastore.RoleRunning,
			},
			expectedCount:          2,
			expectedRemainingNames: []string{"prefill-0", "prefill-1"},
			description:            "Among all RoleRunning roles, higher indices (3, 2) should be deleted first",
		},
		{
			name:            "deletes all creating and not-found roles before touching running roles",
			existingIndices: []int{0, 1, 2, 3},
			roleStatuses: map[int]datastore.RoleStatus{
				0: datastore.RoleCreating, // Not ready - delete first
				1: datastore.RoleRunning,
				2: datastore.RoleNotFound, // Not ready - delete first
				3: datastore.RoleRunning,
			},
			expectedCount:          2,
			expectedRemainingNames: []string{"prefill-1", "prefill-3"},
			description:            "Both not-ready roles (0, 2) should be deleted, keeping both Running roles (1, 3)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup fake clients
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextClient := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
			assert.NoError(t, err)

			// Create ModelServing
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					UID:       types.UID("test-ms-uid"),
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "prefill",
								Replicas: ptr.To[int32](int32(tt.expectedCount)),
							},
						},
					},
				},
			}

			groupName := "test-ms-0"
			nsn := utils.GetNamespaceName(ms)

			// Add serving group
			controller.store.AddServingGroup(nsn, 0, "test-revision")

			// Create roles with specified statuses
			var roleList []datastore.Role
			for _, idx := range tt.existingIndices {
				roleID := fmt.Sprintf("prefill-%d", idx)
				controller.store.AddRole(nsn, groupName, "prefill", roleID, "test-revision", "test-roleTemplateHash")
				controller.store.UpdateRoleStatus(nsn, groupName, "prefill", roleID, tt.roleStatuses[idx])
				roleList = append(roleList, datastore.Role{
					Name:     roleID, // In datastore.Role, Name holds the roleID
					Revision: "test-revision",
					Status:   tt.roleStatuses[idx],
				})
			}

			// Create mock pods for each role
			podIndexer := controller.podsInformer.GetIndexer()
			for _, idx := range tt.existingIndices {
				roleID := fmt.Sprintf("prefill-%d", idx)
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:       "default",
						Name:            fmt.Sprintf("pod-%s", roleID),
						UID:             types.UID("uid-" + roleID),
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind)},
						Labels: map[string]string{
							workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
							workloadv1alpha1.GroupNameLabelKey:        groupName,
							workloadv1alpha1.RoleLabelKey:             "prefill",
							workloadv1alpha1.RoleIDKey:                roleID,
							workloadv1alpha1.EntryLabelKey:            utils.Entry,
						},
						Annotations: map[string]string{
							PodDeletionCostAnnotation: "0",
						},
					},
				}
				_, err := kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
				err = podIndexer.Add(pod)
				assert.NoError(t, err)
			}

			// Target role (using first role's spec)
			targetRole := workloadv1alpha1.Role{
				Name:     "prefill",
				Replicas: ptr.To[int32](int32(tt.expectedCount)),
			}

			// Run scaleDownRoles
			require.NoError(t, controller.scaleDownRoles(context.Background(), ms, groupName, targetRole, roleList, tt.expectedCount))

			// Calculate expected deleted roles (all roles except expectedRemainingNames)
			allRoleIDs := make(map[string]bool)
			for _, idx := range tt.existingIndices {
				allRoleIDs[fmt.Sprintf("prefill-%d", idx)] = true
			}
			for _, remaining := range tt.expectedRemainingNames {
				delete(allRoleIDs, remaining)
			}
			var expectedDeletedRoleIDs []string
			var expectedDeleteNames []string
			for id := range allRoleIDs {
				expectedDeletedRoleIDs = append(expectedDeletedRoleIDs, id)
				expectedDeleteNames = append(expectedDeleteNames, "pod-"+id)
			}

			var actualDeletedRoleIDs []string
			var actualDeleteNames []string
			for _, action := range kubeClient.Actions() {
				if !action.Matches("delete", "pods") {
					continue
				}
				deleteAction, ok := action.(kubetesting.DeleteAction)
				require.True(t, ok)
				actualDeleteNames = append(actualDeleteNames, deleteAction.GetName())
				require.NotNil(t, deleteAction.GetDeleteOptions().Preconditions)
				assert.Equal(t, types.UID("uid-"+strings.TrimPrefix(deleteAction.GetName(), "pod-")), *deleteAction.GetDeleteOptions().Preconditions.UID)
			}
			for _, idx := range tt.existingIndices {
				roleID := fmt.Sprintf("prefill-%d", idx)
				if controller.store.GetRoleStatus(nsn, groupName, "prefill", roleID) == datastore.RoleDeleting {
					actualDeletedRoleIDs = append(actualDeletedRoleIDs, roleID)
				}
			}

			// Verify correct roles were marked deleting and targeted through pod delete actions.
			assert.Len(t, actualDeletedRoleIDs, len(tt.existingIndices)-tt.expectedCount)

			sort.Strings(actualDeletedRoleIDs)
			sort.Strings(expectedDeletedRoleIDs)
			assert.Equal(t, expectedDeletedRoleIDs, actualDeletedRoleIDs,
				"%s: expected deleted roles %v, got %v", tt.description, expectedDeletedRoleIDs, actualDeletedRoleIDs)

			sort.Strings(actualDeleteNames)
			sort.Strings(expectedDeleteNames)
			assert.Equal(t, expectedDeleteNames, actualDeleteNames,
				"%s: expected exact pod deletes %v, got %v", tt.description, expectedDeleteNames, actualDeleteNames)
			remainingPods, err := kubeClient.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			var remainingRoleIDs []string
			for _, pod := range remainingPods.Items {
				remainingRoleIDs = append(remainingRoleIDs, pod.Labels[workloadv1alpha1.RoleIDKey])
			}
			assert.ElementsMatch(t, tt.expectedRemainingNames, remainingRoleIDs, "all expected survivor Pods must remain")
		})
	}
}

// TestCalculateServingGroupScore tests the priority-based scoring for serving group scale-down
func TestCalculateServingGroupScore(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()

	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
	assert.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-scoring",
			UID:       "test-scoring-uid",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:      ptr.To[int32](1),
			SchedulerName: "volcano",
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     "prefill",
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "prefill-container",
										Image: "test-image:latest",
									},
								},
							},
						},
					},
				},
			},
			RecoveryPolicy: workloadv1alpha1.RoleRecreate,
		},
	}

	tests := []struct {
		name              string
		groupStatus       datastore.ServingGroupStatus
		podDeletionCost   int
		unschedulable     bool
		foreignUnschedPod bool
		expectedPriority  int
		description       string
	}{
		{
			name:             "unschedulable_creating_status",
			groupStatus:      datastore.ServingGroupCreating,
			podDeletionCost:  50,
			unschedulable:    true,
			expectedPriority: PriorityServingGroupUnschedulable,
			description:      "An unschedulable group should be deleted before other not-ready groups",
		},
		{
			name:              "foreign_unschedulable_pod_ignored",
			groupStatus:       datastore.ServingGroupCreating,
			podDeletionCost:   50,
			foreignUnschedPod: true,
			expectedPriority:  PriorityServingGroupCreating,
			description:       "An unschedulable Pod owned by another ModelServing must not affect priority",
		},
		{
			name:             "unschedulable_pod_in_running_group",
			groupStatus:      datastore.ServingGroupRunning,
			podDeletionCost:  0,
			unschedulable:    true,
			expectedPriority: PriorityServingGroupRunning,
			description:      "A Running group should stay protected",
		},
		{
			name:             "creating_status",
			groupStatus:      datastore.ServingGroupCreating,
			podDeletionCost:  0,
			expectedPriority: PriorityServingGroupCreating,
			description:      "Creating status should not be ready",
		},
		{
			name:             "scaling_status",
			groupStatus:      datastore.ServingGroupScaling,
			podDeletionCost:  0,
			expectedPriority: PriorityServingGroupScaling,
			description:      "Scaling status should not be ready",
		},
		{
			name:             "notfound_status",
			groupStatus:      datastore.ServingGroupNotFound,
			podDeletionCost:  0,
			expectedPriority: PriorityServingGroupNotFound,
			description:      "NotFound status should not be ready",
		},
		{
			name:             "running_status",
			groupStatus:      datastore.ServingGroupRunning,
			podDeletionCost:  0,
			expectedPriority: PriorityServingGroupRunning,
			description:      "Running status should be ready",
		},
		{
			name:             "deleting_status",
			groupStatus:      datastore.ServingGroupDeleting,
			podDeletionCost:  0,
			expectedPriority: PriorityServingGroupDeleting,
			description:      "Deleting status should not be ready",
		},
		{
			name:             "positive_deletion_cost",
			groupStatus:      datastore.ServingGroupCreating,
			podDeletionCost:  50,
			expectedPriority: PriorityServingGroupCreating,
			description:      "Positive deletion cost with Creating status",
		},
		{
			name:             "large_deletion_cost",
			groupStatus:      datastore.ServingGroupRunning,
			podDeletionCost:  500, // No longer capped
			expectedPriority: PriorityServingGroupRunning,
			description:      "Large deletion cost with Running status",
		},
		{
			name:             "negative_deletion_cost",
			groupStatus:      datastore.ServingGroupCreating,
			podDeletionCost:  -500, // No longer capped
			expectedPriority: PriorityServingGroupCreating,
			description:      "Negative deletion cost with Creating status",
		},
		{
			name:             "extra_positive_deletion_cost",
			groupStatus:      datastore.ServingGroupRunning,
			podDeletionCost:  99,
			expectedPriority: PriorityServingGroupRunning,
			description:      "Positive deletion cost with Running status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reset store for each test
			controller.store = datastore.New()

			// Pre-populate the store with ServingGroup
			groupName := utils.GenerateServingGroupName(ms.Name, 0)
			controller.store.AddServingGroup(utils.GetNamespaceName(ms), 0, "test-revision")
			controller.store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, tt.groupStatus)

			// Create a mock pod with deletion cost
			podIndexer := controller.podsInformer.GetIndexer()
			for _, obj := range podIndexer.List() {
				require.NoError(t, podIndexer.Delete(obj))
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "pod-test",
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind),
					},
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
						workloadv1alpha1.GroupNameLabelKey:        groupName,
						workloadv1alpha1.RoleLabelKey:             "prefill",
						workloadv1alpha1.RoleIDKey:                "prefill-0",
						workloadv1alpha1.EntryLabelKey:            utils.Entry,
					},
					Annotations: map[string]string{
						PodDeletionCostAnnotation: fmt.Sprintf("%d", tt.podDeletionCost),
					},
				},
			}
			if tt.unschedulable {
				pod.Status.Conditions = []corev1.PodCondition{{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionFalse,
					Reason: corev1.PodReasonUnschedulable,
				}}
			}
			err := podIndexer.Add(pod)
			assert.NoError(t, err)
			if tt.foreignUnschedPod {
				foreignMS := ms.DeepCopy()
				foreignMS.UID = "previous-incarnation-uid"
				foreignPod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "pod-foreign",
						OwnerReferences: []metav1.OwnerReference{
							*metav1.NewControllerRef(foreignMS, workloadv1alpha1.ModelServingKind),
						},
						Labels: map[string]string{
							workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
							workloadv1alpha1.GroupNameLabelKey:        groupName,
							workloadv1alpha1.RoleLabelKey:             "prefill",
							workloadv1alpha1.RoleIDKey:                "prefill-0",
						},
						Annotations: map[string]string{
							PodDeletionCostAnnotation: "-999",
						},
					},
					Status: corev1.PodStatus{
						Conditions: []corev1.PodCondition{{
							Type:   corev1.PodScheduled,
							Status: corev1.ConditionFalse,
							Reason: corev1.PodReasonUnschedulable,
						}},
					},
				}
				assert.NoError(t, podIndexer.Add(foreignPod))
			}

			// Calculate score
			score := controller.calculateServingGroupScore(ms, groupName)

			// Verify the Priority field
			assert.Equal(t, tt.expectedPriority, score.Priority,
				fmt.Sprintf("%s: expected Priority %d, got %d", tt.description, tt.expectedPriority, score.Priority))

			// Verify the deletion cost matches expected
			assert.Equal(t, tt.podDeletionCost, score.DeletionCost,
				fmt.Sprintf("%s: expected deletion cost %d, got %d", tt.description, tt.podDeletionCost, score.DeletionCost))
		})
	}
}

// TestCheckRoleReady tests the role readiness check functionality
func TestCheckRoleReady(t *testing.T) {
	// Create a test ModelServing with a role that has 1 replica and 2 worker replicas
	// Expected pods per role replica = 1 entry + 2 workers = 3 pods per replica
	// Total expected = 3 * 1 = 3 pods
	workerReplicas := int32(2)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model-serving",
			Namespace: "default",
			UID:       "test-model-serving-uid",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:           "prefill",
						WorkerReplicas: workerReplicas,
						Replicas:       ptr.To[int32](1),
					},
				},
			},
		},
	}

	tests := []struct {
		name          string
		roleName      string
		roleID        string
		podCount      int
		podPhase      corev1.PodPhase
		podReady      bool
		expectedReady bool
		description   string
	}{
		{
			name:          "all_pods_running_and_ready",
			roleName:      "prefill",
			roleID:        "prefill-0",
			podCount:      3, // 1 entry + 2 workers
			podPhase:      corev1.PodRunning,
			podReady:      true,
			expectedReady: true,
			description:   "Role should be ready when all expected pods are running and ready",
		},
		{
			name:          "not_all_pods_ready",
			roleName:      "prefill",
			roleID:        "prefill-0",
			podCount:      2, // Missing 1 pod
			podPhase:      corev1.PodRunning,
			podReady:      true,
			expectedReady: false,
			description:   "Role should not be ready when not all expected pods are running",
		},
		{
			name:          "pods_running_but_not_ready",
			roleName:      "prefill",
			roleID:        "prefill-0",
			podCount:      3,
			podPhase:      corev1.PodRunning,
			podReady:      false,
			expectedReady: false,
			description:   "Role should not be ready when pods are running but not ready",
		},
		{
			name:          "pods_pending",
			roleName:      "prefill",
			roleID:        "prefill-0",
			podCount:      3,
			podPhase:      corev1.PodPending,
			podReady:      false,
			expectedReady: false,
			description:   "Role should not be ready when pods are pending",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fake clients
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextfake.NewSimpleClientset())
			assert.NoError(t, err)

			groupName := utils.GenerateServingGroupName(ms.Name, 0)

			recordTestRevision(t, kubeClient, ms, "ready-revision")
			controller.store.AddRole(utils.GetNamespaceName(ms), groupName, tt.roleName, tt.roleID, "ready-revision", "role-hash")

			// Create pods for the role
			podIndexer := controller.podsInformer.GetIndexer()
			for i := 0; i < tt.podCount; i++ {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:       ms.Namespace,
						Name:            utils.GeneratePodName(groupName, tt.roleID, i),
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.SchemeGroupVersion.WithKind("ModelServing"))},
						Labels: map[string]string{
							workloadv1alpha1.RevisionLabelKey:         "ready-revision",
							workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
							workloadv1alpha1.GroupNameLabelKey:        groupName,
							workloadv1alpha1.RoleLabelKey:             tt.roleName,
							workloadv1alpha1.RoleIDKey:                tt.roleID,
						},
					},
				}

				// Set pod phase and ready condition
				pod.Status.Phase = tt.podPhase
				if tt.podReady {
					pod.Status.Conditions = []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
					}
				}

				err := podIndexer.Add(pod)
				assert.NoError(t, err)
			}

			// Check role readiness
			ready, err := controller.checkRoleReady(ms, groupName, tt.roleName, tt.roleID)

			// Verify results
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedReady, ready,
				fmt.Sprintf("%s: expected ready=%v, got ready=%v", tt.description, tt.expectedReady, ready))
		})
	}
}

func TestManageHeadlessService(t *testing.T) {
	tests := []struct {
		name                 string
		modelServing         *workloadv1alpha1.ModelServing
		existingRoles        []datastore.Role
		existingServices     []*corev1.Service
		servingGroupStatus   datastore.ServingGroupStatus
		expectedServiceCount int
		expectServiceCreated bool
		createServiceError   error
		expectError          bool
	}{
		{
			name: "create headless service when none exists",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
					UID:       types.UID("test-ms-uid"),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](2),
								WorkerReplicas: 2,
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "container",
												Image: "nginx",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleRunning, Revision: "v1"},
				{Name: "prefill-1", Status: datastore.RoleRunning, Revision: "v1"},
			},
			existingServices:     []*corev1.Service{},
			servingGroupStatus:   datastore.ServingGroupRunning,
			expectedServiceCount: 4, // One for each role
			expectServiceCreated: true,
		},
		{
			name: "return service creation error",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](1),
								WorkerReplicas: 1,
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{},
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleRunning, Revision: "v1"},
			},
			servingGroupStatus: datastore.ServingGroupRunning,
			createServiceError: apierrors.NewInternalError(fmt.Errorf("temporary API failure")),
			expectError:        true,
		},
		{
			name: "do not create headless service when one already exists",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
					UID:       types.UID("test-ms-uid"),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](1),
								WorkerReplicas: 2,
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "container",
												Image: "nginx",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleRunning, Revision: "v1"},
			},
			existingServices: []*corev1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-ms-0-prefill-0-0",
						Namespace: "default",
						Labels: map[string]string{
							plugins.HeadlessServicePluginLabelKey:     plugins.HeadlessServicePluginName,
							workloadv1alpha1.ModelServingNameLabelKey: "test-ms",
							workloadv1alpha1.GroupNameLabelKey:        "test-ms-0",
							workloadv1alpha1.RoleLabelKey:             "prefill",
							workloadv1alpha1.RoleIDKey:                "prefill-0",
						},
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
							Kind:       workloadv1alpha1.ModelServingKind.Kind,
							Name:       "test-ms",
							UID:        types.UID("test-ms-uid"),
							Controller: ptr.To(true),
						}},
					},
					Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
				},
			},
			servingGroupStatus:   datastore.ServingGroupRunning,
			expectedServiceCount: 2,
			expectServiceCreated: false,
		},
		{
			name: "skip creating service when WorkerTemplate is nil",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](1),
								WorkerReplicas: 0,
								WorkerTemplate: nil, // No worker template
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleRunning, Revision: "v1"},
			},
			existingServices:     []*corev1.Service{},
			servingGroupStatus:   datastore.ServingGroupRunning,
			expectedServiceCount: 0,
			expectServiceCreated: false,
		},
		{
			name: "skip creating service for deleting roles",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](1),
								WorkerReplicas: 2,
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "container",
												Image: "nginx",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleDeleting, Revision: "v1"}, // Role is deleting
			},
			existingServices:     []*corev1.Service{},
			servingGroupStatus:   datastore.ServingGroupRunning,
			expectedServiceCount: 0,
			expectServiceCreated: false,
		},
		{
			name: "skip creating service for deleting serving group",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](1),
								WorkerReplicas: 1,
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{
												Name:  "container",
												Image: "nginx",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleRunning, Revision: "v1"},
			},
			existingServices:     []*corev1.Service{},
			servingGroupStatus:   datastore.ServingGroupDeleting,
			expectedServiceCount: 0,
			expectServiceCreated: false,
		},
		{
			name: "do not create headless service when the plugin is omitted",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](1),
								WorkerReplicas: 1,
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{},
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleRunning, Revision: "v1"},
			},
			servingGroupStatus:   datastore.ServingGroupRunning,
			expectedServiceCount: 0,
			expectServiceCreated: false,
		},
		{
			name: "do not create headless service when the plugin list is empty",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           "prefill",
								Replicas:       ptr.To[int32](1),
								WorkerReplicas: 1,
								WorkerTemplate: &workloadv1alpha1.PodTemplateSpec{},
							},
						},
					},
				},
			},
			existingRoles: []datastore.Role{
				{Name: "prefill-0", Status: datastore.RoleRunning, Revision: "v1"},
			},
			servingGroupStatus:   datastore.ServingGroupRunning,
			expectedServiceCount: 0,
			expectServiceCreated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup fake clients
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextClient := apiextfake.NewSimpleClientset()

			// Create controller
			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
			assert.NoError(t, err)

			// Setup the datastore with serving groups and roles
			groupName := utils.GenerateServingGroupName(tt.modelServing.Name, 0)
			controller.store.AddServingGroup(utils.GetNamespaceName(tt.modelServing), 0, "v1")
			err = controller.store.UpdateServingGroupStatus(utils.GetNamespaceName(tt.modelServing), groupName, tt.servingGroupStatus)
			assert.NoError(t, err)

			for _, role := range tt.existingRoles {
				controller.store.AddRole(utils.GetNamespaceName(tt.modelServing), groupName, "prefill", role.Name, role.Revision, "roleTemplateHash")
				controller.store.UpdateRoleStatus(utils.GetNamespaceName(tt.modelServing), groupName, "prefill", role.Name, role.Status)
			}

			// Add existing services to the fake client.
			for _, svc := range tt.existingServices {
				_, err := kubeClient.CoreV1().Services(svc.Namespace).Create(context.TODO(), svc, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			if tt.createServiceError != nil {
				kubeClient.PrependReactor("create", "services", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
					return true, nil, tt.createServiceError
				})
			}

			// Run the Role-scoped plugin hook used by manageRoleReplicas.
			chain, err := controller.buildPluginChain(tt.modelServing)
			assert.NoError(t, err)
			if chain != nil && tt.servingGroupStatus != datastore.ServingGroupDeleting {
				roleSpec := tt.modelServing.Spec.Template.Roles[0].DeepCopy()
				for _, role := range tt.existingRoles {
					if role.Status == datastore.RoleDeleting {
						continue
					}
					_, roleIndex := utils.GetParentNameAndOrdinal(role.Name)
					err = chain.OnRoleSync(context.TODO(), &plugins.HookRequest{
						ModelServing:  tt.modelServing,
						ServingGroup:  groupName,
						RoleName:      "prefill",
						RoleID:        role.Name,
						RoleIndex:     roleIndex,
						Role:          roleSpec,
						KubeClient:    kubeClient,
						ServiceLister: controller.servicesLister,
					})
					if tt.expectError {
						assert.Error(t, err)
						break
					}
					assert.NoError(t, err)
				}
			}

			// Verify the expected number of services exist
			svcList, err := kubeClient.CoreV1().Services("default").List(context.TODO(), metav1.ListOptions{})
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedServiceCount, len(svcList.Items))

			// Check if services were created based on the expected outcome
			if tt.expectServiceCreated {
				// If we expect services to be created, verify they have the correct labels
				for _, item := range svcList.Items {
					assert.Contains(t, item.Labels, workloadv1alpha1.GroupNameLabelKey)
					assert.Contains(t, item.Labels, workloadv1alpha1.RoleLabelKey)
					assert.Contains(t, item.Labels, workloadv1alpha1.RoleIDKey)
					assert.Contains(t, item.Spec.Selector, workloadv1alpha1.GroupNameLabelKey)
					assert.Contains(t, item.Spec.Selector, workloadv1alpha1.RoleLabelKey)
					assert.Contains(t, item.Spec.Selector, workloadv1alpha1.RoleIDKey)
				}
			}
		})
	}
}

func TestCleanupHeadlessServices(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
			UID:       types.UID("test-ms-uid"),
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Plugins: []workloadv1alpha1.PluginSpec{{
				Name: plugins.HeadlessServicePluginName,
				Type: workloadv1alpha1.PluginTypeBuiltIn,
			}},
		},
	}
	ownerRef := func(uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{
			{
				APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
				Kind:       workloadv1alpha1.ModelServingKind.Kind,
				Name:       ms.Name,
				UID:        uid,
				Controller: ptr.To(true),
			},
		}
	}
	service := func(name string, clusterIP string, owners []metav1.OwnerReference) *corev1.Service {
		serviceLabels := map[string]string{workloadv1alpha1.ModelServingNameLabelKey: ms.Name}
		if name == "test-ms-0-prefill-0-0" {
			serviceLabels[workloadv1alpha1.GroupNameLabelKey] = "test-ms-0"
			serviceLabels[workloadv1alpha1.RoleLabelKey] = "prefill"
			serviceLabels[workloadv1alpha1.RoleIDKey] = "prefill-0"
		}
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       ms.Namespace,
				Labels:          serviceLabels,
				OwnerReferences: owners,
			},
			Spec: corev1.ServiceSpec{ClusterIP: clusterIP},
		}
	}

	services := []*corev1.Service{
		service("test-ms-0-prefill-0-0", corev1.ClusterIPNone, ownerRef(ms.UID)),
		service("user-headless", corev1.ClusterIPNone, nil),
		service("stale-headless", corev1.ClusterIPNone, ownerRef(types.UID("stale-uid"))),
		service("owned-cluster-ip", "10.0.0.1", ownerRef(ms.UID)),
	}

	kubeClient := kubefake.NewSimpleClientset()
	controller, err := NewModelServingController(
		kubeClient,
		kthenafake.NewSimpleClientset(),
		volcanofake.NewSimpleClientset(),
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	for _, svc := range services {
		_, err = kubeClient.CoreV1().Services(svc.Namespace).Create(context.TODO(), svc, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, controller.servicesInformer.GetIndexer().Add(svc))
	}

	require.NoError(t, controller.runRoleDeletePlugins(context.TODO(), ms, "test-ms-0", "prefill", "prefill-0"))

	remaining, err := kubeClient.CoreV1().Services(ms.Namespace).List(context.TODO(), metav1.ListOptions{})
	require.NoError(t, err)
	remainingNames := make([]string, 0, len(remaining.Items))
	for _, svc := range remaining.Items {
		remainingNames = append(remainingNames, svc.Name)
	}
	assert.ElementsMatch(t, []string{"user-headless", "stale-headless", "owned-cluster-ip"}, remainingNames)
}

func TestCleanupHeadlessServicesReturnsDeleteError(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
			UID:       types.UID("test-ms-uid"),
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Plugins: []workloadv1alpha1.PluginSpec{{
				Name: plugins.HeadlessServicePluginName,
				Type: workloadv1alpha1.PluginTypeBuiltIn,
			}},
		},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms-0-prefill-0-0",
			Namespace: ms.Namespace,
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        "test-ms-0",
				workloadv1alpha1.RoleLabelKey:             "prefill",
				workloadv1alpha1.RoleIDKey:                "prefill-0",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
					Kind:       workloadv1alpha1.ModelServingKind.Kind,
					Name:       ms.Name,
					UID:        ms.UID,
					Controller: ptr.To(true),
				},
			},
		},
		Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
	}

	kubeClient := kubefake.NewSimpleClientset(svc)
	kubeClient.PrependReactor("delete", "services", func(kubetesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(fmt.Errorf("delete failed"))
	})
	controller, err := NewModelServingController(
		kubeClient,
		kthenafake.NewSimpleClientset(),
		volcanofake.NewSimpleClientset(),
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)
	require.NoError(t, controller.servicesInformer.GetIndexer().Add(svc))

	err = controller.runRoleDeletePlugins(context.TODO(), ms, "test-ms-0", "prefill", "prefill-0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "delete Headless Service default/test-ms-0-prefill-0-0")
}

// TestSyncAllWithFailedPods tests that failed pods at startup are properly handled
// after initial sync completes. This tests the fix for the bug where failed pods
// were silently ignored during controller startup.
func TestSyncAllWithFailedPods(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	roleName := "prefill"
	roleID := "prefill-0"
	revision := "hash123"

	// Setup fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()
	apiextClient := apiextfake.NewSimpleClientset()

	// Create controller first to get access to informers
	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
	assert.NoError(t, err)

	// Create the ModelServing resource with a UID for owner reference
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      msName,
			UID:       "test-ms-uid-123",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     roleName,
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
							},
						},
					},
				},
			},
		},
	}

	// Create failed pod - this simulates a pod that is already in Failed state
	// when the controller starts (e.g., after controller restart)
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-pod-failed",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: msName,
				workloadv1alpha1.GroupNameLabelKey:        groupName,
				workloadv1alpha1.RoleLabelKey:             roleName,
				workloadv1alpha1.RoleIDKey:                roleID,
				workloadv1alpha1.RevisionLabelKey:         revision,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.GroupVersion.String(),
					Kind:       "ModelServing",
					Name:       msName,
					UID:        ms.UID,
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed, // Pod is in Failed state
		},
	}

	// Add resources directly to informer indexers for listers to find them
	err = controller.podsInformer.GetIndexer().Add(failedPod)
	assert.NoError(t, err)
	err = controller.modelServingsInformer.GetIndexer().Add(ms)
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods(ns).Create(context.Background(), failedPod.DeepCopy(), metav1.CreateOptions{})
	assert.NoError(t, err)
	startActions := len(kubeClient.Actions())

	// Verify initialSync is false before syncAll
	assert.False(t, controller.initialSync.Load(), "initialSync should be false before syncAll")

	// Call syncAll - this should handle the failed pod properly after the fix
	controller.syncAll()

	// Verify initialSync is true after syncAll
	assert.True(t, controller.initialSync.Load(), "initialSync should be true after syncAll")

	assertPodDeleted(t, kubeClient, startActions, failedPod.Name, "Failed pod should be deleted after syncAll processes it")
}

// TestSyncAllWithContainerRestartedPods tests that pods with restarted containers
// at startup are properly handled after initial sync completes.
func TestSyncAllWithContainerRestartedPods(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	roleName := "prefill"
	roleID := "prefill-0"
	revision := "hash123"

	// Setup fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()
	apiextClient := apiextfake.NewSimpleClientset()

	// Create controller first to get access to informers
	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
	assert.NoError(t, err)

	// Create the ModelServing resource
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      msName,
			UID:       "test-ms-uid-456",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     roleName,
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
							},
						},
					},
				},
			},
		},
	}

	// Create pod with restarted container - this simulates a CrashLoopBackOff scenario
	restartedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-pod-restarted",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: msName,
				workloadv1alpha1.GroupNameLabelKey:        groupName,
				workloadv1alpha1.RoleLabelKey:             roleName,
				workloadv1alpha1.RoleIDKey:                roleID,
				workloadv1alpha1.RevisionLabelKey:         revision,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.GroupVersion.String(),
					Kind:       "ModelServing",
					Name:       msName,
					UID:        ms.UID,
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:         "main",
					RestartCount: 5, // Container has restarted multiple times
				},
			},
		},
	}

	// Add resources directly to informer indexers for listers to find them
	err = controller.podsInformer.GetIndexer().Add(restartedPod)
	assert.NoError(t, err)
	err = controller.modelServingsInformer.GetIndexer().Add(ms)
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods(ns).Create(context.Background(), restartedPod.DeepCopy(), metav1.CreateOptions{})
	assert.NoError(t, err)
	startActions := len(kubeClient.Actions())

	// Call syncAll
	controller.syncAll()

	assertPodDeleted(t, kubeClient, startActions, restartedPod.Name, "Pod with restarted container should be deleted after syncAll")
}

// TestSyncAllWithMixedPods tests that syncAll properly handles a mix of
// running, failed, and restarted pods at startup.
func TestSyncAllWithMixedPods(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	roleName := "prefill"
	revision := "hash123"

	// Setup fake clients
	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()
	apiextClient := apiextfake.NewSimpleClientset()

	// Create controller first to get access to informers
	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
	assert.NoError(t, err)

	// Create the ModelServing resource
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      msName,
			UID:       "test-ms-uid-789",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     roleName,
						Replicas: ptr.To[int32](3),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
							},
						},
					},
				},
			},
		},
	}

	// Create a running pod (healthy)
	runningPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-pod-running",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: msName,
				workloadv1alpha1.GroupNameLabelKey:        groupName,
				workloadv1alpha1.RoleLabelKey:             roleName,
				workloadv1alpha1.RoleIDKey:                "prefill-0",
				workloadv1alpha1.RevisionLabelKey:         revision,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.GroupVersion.String(),
					Kind:       "ModelServing",
					Name:       msName,
					UID:        ms.UID,
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	// Create a failed pod
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-pod-failed",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: msName,
				workloadv1alpha1.GroupNameLabelKey:        groupName,
				workloadv1alpha1.RoleLabelKey:             roleName,
				workloadv1alpha1.RoleIDKey:                "prefill-1",
				workloadv1alpha1.RevisionLabelKey:         revision,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.GroupVersion.String(),
					Kind:       "ModelServing",
					Name:       msName,
					UID:        ms.UID,
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
		},
	}

	// Create a pod with restarted container
	restartedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-pod-restarted",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: msName,
				workloadv1alpha1.GroupNameLabelKey:        groupName,
				workloadv1alpha1.RoleLabelKey:             roleName,
				workloadv1alpha1.RoleIDKey:                "prefill-2",
				workloadv1alpha1.RevisionLabelKey:         revision,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.GroupVersion.String(),
					Kind:       "ModelServing",
					Name:       msName,
					UID:        ms.UID,
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:         "main",
					RestartCount: 3,
				},
			},
		},
	}

	// Add resources directly to informer indexers for listers to find them
	err = controller.podsInformer.GetIndexer().Add(runningPod)
	assert.NoError(t, err)
	err = controller.podsInformer.GetIndexer().Add(failedPod)
	assert.NoError(t, err)
	err = controller.podsInformer.GetIndexer().Add(restartedPod)
	assert.NoError(t, err)
	err = controller.modelServingsInformer.GetIndexer().Add(ms)
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods(ns).Create(context.Background(), runningPod.DeepCopy(), metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = kubeClient.CoreV1().Pods(ns).Create(context.Background(), failedPod.DeepCopy(), metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = kubeClient.CoreV1().Pods(ns).Create(context.Background(), restartedPod.DeepCopy(), metav1.CreateOptions{})
	assert.NoError(t, err)
	startActions := len(kubeClient.Actions())

	recordTestRevision(t, kubeClient, ms, revision)
	// Call syncAll
	controller.syncAll()

	// Verify initialSync is true
	assert.True(t, controller.initialSync.Load(), "initialSync should be true after syncAll")

	// Verify running pod is NOT in graceMap (it's healthy)
	_, runningInGraceMap := controller.graceMap.Load(getPodGracePeriodKey(runningPod))
	assert.False(t, runningInGraceMap, "Running pod should NOT be in graceMap")

	require.Eventually(t, func() bool {
		deletedPods := map[string]bool{}
		for _, action := range kubeClient.Actions()[startActions:] {
			deleteAction, ok := action.(kubetesting.DeleteAction)
			if !ok || !action.Matches("delete", "pods") {
				continue
			}
			deletedPods[deleteAction.GetName()] = true
		}
		return deletedPods[failedPod.Name] && deletedPods[restartedPod.Name] && !deletedPods[runningPod.Name]
	}, 2*time.Second, 10*time.Millisecond, "Failed and restarted pods should be deleted while the running pod remains")

	// Verify all pods have their serving groups tracked
	servingGroups, err := controller.store.GetServingGroupByModelServing(types.NamespacedName{
		Namespace: ns,
		Name:      msName,
	})
	assert.NoError(t, err)
	assert.NotEmpty(t, servingGroups, "ServingGroups should exist in store")
}

func TestHandlePodAfterGraceTime(t *testing.T) {
	const (
		namespace = "default"
		podName   = "test-model-0-prefill-0-0"
	)
	gracePeriod := int64(1)
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      podName,
			UID:       types.UID("failed-pod"),
		},
	}
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "test-model",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{
				RestartGracePeriodSeconds: &gracePeriod,
			},
		},
	}

	tests := []struct {
		name          string
		currentPodUID types.UID
		wantDeleted   bool
	}{
		{
			name:          "deletes failed pod",
			currentPodUID: failedPod.UID,
			wantDeleted:   true,
		},
		{
			name:          "keeps replacement pod",
			currentPodUID: types.UID("replacement-pod"),
			wantDeleted:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			currentPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
					Name:      podName,
					UID:       tt.currentPodUID,
				},
				Status: corev1.PodStatus{Phase: corev1.PodPending},
			}
			controller, kubeClient := newGracePeriodTestController(t, currentPod)

			controller.handlePodAfterGraceTime(ms, failedPod)

			_, err := kubeClient.CoreV1().Pods(namespace).Get(context.Background(), podName, metav1.GetOptions{})
			if tt.wantDeleted {
				assert.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
			}

			actions := kubeClient.Actions()
			if !tt.wantDeleted {
				for _, action := range actions {
					assert.False(t, action.Matches("delete", "pods"))
				}
				return
			}
			require.Len(t, actions, 2)
			deleteAction, ok := actions[0].(kubetesting.DeleteAction)
			require.True(t, ok)
			require.NotNil(t, deleteAction.GetDeleteOptions().Preconditions)
			require.NotNil(t, deleteAction.GetDeleteOptions().Preconditions.UID)
			assert.Equal(t, failedPod.UID, *deleteAction.GetDeleteOptions().Preconditions.UID)
		})
	}
}

func TestHandlePodWithoutGraceTimeUsesUIDPrecondition(t *testing.T) {
	const (
		namespace = "default"
		podName   = "test-model-0-prefill-0-0"
	)
	podUID := types.UID("failed-pod")
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      podName,
			UID:       podUID,
		},
	}
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "test-model",
		},
	}
	controller, kubeClient := newGracePeriodTestController(t, failedPod)

	controller.handlePodAfterGraceTime(ms, failedPod)

	actions := kubeClient.Actions()
	require.Len(t, actions, 1)
	deleteAction, ok := actions[0].(kubetesting.DeleteAction)
	require.True(t, ok)
	require.NotNil(t, deleteAction.GetDeleteOptions().Preconditions)
	require.NotNil(t, deleteAction.GetDeleteOptions().Preconditions.UID)
	assert.Equal(t, podUID, *deleteAction.GetDeleteOptions().Preconditions.UID)
}

func TestHandleErrorPodTracksReplacementByUID(t *testing.T) {
	const (
		namespace = "default"
		podName   = "test-model-0-prefill-0-0"
	)
	gracePeriod := int64(1)
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      podName,
			UID:       types.UID("failed-pod"),
		},
	}
	replacementPod := failedPod.DeepCopy()
	replacementPod.UID = types.UID("replacement-pod")
	replacementPod.Status.Phase = corev1.PodPending

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "test-model",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{
				RestartGracePeriodSeconds: &gracePeriod,
			},
		},
	}
	controller, kubeClient := newGracePeriodTestController(t, replacementPod)
	controller.store = datastore.New()
	controller.workqueue = workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()) //nolint:staticcheck
	t.Cleanup(controller.workqueue.ShutDown)

	require.NoError(t, controller.handleErrorPod(ms, "test-model-0", failedPod))
	require.NoError(t, controller.handleErrorPod(ms, "test-model-0", replacementPod))

	_, failedPodTracked := controller.graceMap.Load(getPodGracePeriodKey(failedPod))
	_, replacementPodTracked := controller.graceMap.Load(getPodGracePeriodKey(replacementPod))
	require.True(t, failedPodTracked)
	require.True(t, replacementPodTracked)

	require.Eventually(t, func() bool {
		for _, action := range kubeClient.Actions() {
			deleteAction, ok := action.(kubetesting.DeleteAction)
			if !ok || !action.Matches("delete", "pods") {
				continue
			}
			preconditions := deleteAction.GetDeleteOptions().Preconditions
			if preconditions != nil && preconditions.UID != nil && *preconditions.UID == replacementPod.UID {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
}

// TestHandleErrorPodRecoveryDisabledLeavesPod verifies that with RecoveryPolicy=None
// or restartGracePeriodSeconds=-1, a failed or restarted pod is NOT deleted — it is
// left to the pod's own restartPolicy — while the failure is still bookkept:
// role/group transition out of Running and the pod leaves the running set, so
// AvailableReplicas reflects the unavailable replica.
func TestHandleErrorPodRecoveryDisabledLeavesPod(t *testing.T) {
	const (
		namespace = "default"
		msName    = "test-none"
		groupName = msName + "-0"
		roleName  = "prefill"
		roleID    = "prefill-0"
		podName   = groupName + "-prefill-0-0"
	)
	restarted := corev1.PodStatus{
		Phase:             corev1.PodRunning,
		ContainerStatuses: []corev1.ContainerStatus{{RestartCount: 1}},
	}
	failed := corev1.PodStatus{Phase: corev1.PodFailed}
	tests := []struct {
		name   string
		policy workloadv1alpha1.RecoveryPolicy
		grace  *int64
		status corev1.PodStatus
	}{
		{name: "None leaves a restarted pod", policy: workloadv1alpha1.NoneRestartPolicy, status: restarted},
		{name: "None leaves a failed pod", policy: workloadv1alpha1.NoneRestartPolicy, status: failed},
		{name: "grace -1 leaves a failed pod under RoleRecreate", policy: workloadv1alpha1.RoleRecreate, grace: ptr.To[int64](-1), status: failed},
		{name: "grace -1 leaves a restarted pod under ServingGroupRecreate", policy: workloadv1alpha1.ServingGroupRecreate, grace: ptr.To[int64](-1), status: restarted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
					Name:      podName,
					UID:       types.UID("error-pod"),
					Labels: map[string]string{
						workloadv1alpha1.RoleLabelKey: roleName,
						workloadv1alpha1.RoleIDKey:    roleID,
					},
				},
				Status: tt.status,
			}
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: msName},
				Spec: workloadv1alpha1.ModelServingSpec{
					RecoveryPolicy: tt.policy,
					Template:       workloadv1alpha1.ServingGroup{RestartGracePeriodSeconds: tt.grace},
				},
			}
			controller, kubeClient := newGracePeriodTestController(t, errPod)

			// Seed a Running serving group + role with the pod in the running set.
			msKey := types.NamespacedName{Namespace: namespace, Name: msName}
			controller.store = datastore.New()
			controller.store.AddServingGroupAndRole(msKey, groupName, "", "", roleName, roleID)
			controller.store.AddRunningPodToServingGroup(msKey, groupName, podName, "", "", roleName, roleID)
			require.NoError(t, controller.store.UpdateRoleStatus(msKey, groupName, roleName, roleID, datastore.RoleRunning))
			require.NoError(t, controller.store.UpdateServingGroupStatus(msKey, groupName, datastore.ServingGroupRunning))
			controller.workqueue = workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()) //nolint:staticcheck
			t.Cleanup(controller.workqueue.ShutDown)

			require.NoError(t, controller.handleErrorPod(ms, groupName, errPod))

			// Pod not deleted — left to kubelet's restartPolicy.
			assert.Never(t, func() bool {
				for _, action := range kubeClient.Actions() {
					if action.Matches("delete", "pods") {
						return true
					}
				}
				return false
			}, 300*time.Millisecond, 20*time.Millisecond, "recovery is disabled, the pod must not be deleted")
			// Failure bookkeeping: role and group transitioned out of Running.
			assert.Equal(t, datastore.RoleCreating, controller.store.GetRoleStatus(msKey, groupName, roleName, roleID))
			assert.Equal(t, datastore.ServingGroupCreating, controller.store.GetServingGroupStatus(msKey, groupName))
			running, err := controller.store.GetRunningPodNumByServingGroup(msKey, groupName)
			require.NoError(t, err)
			assert.Equal(t, 0, running, "faulty pod must leave the running set")
		})
	}
}

func newGracePeriodTestController(t *testing.T, pod *corev1.Pod) (*ModelServingController, *kubefake.Clientset) {
	t.Helper()

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(pod.DeepCopy()))

	kubeClient := kubefake.NewSimpleClientset(pod.DeepCopy())
	controller := &ModelServingController{
		kubeClientSet: kubeClient,
		podsLister:    corelisters.NewPodLister(indexer),
	}
	return controller, kubeClient
}

// TestSyncAllBeforeFixBehavior documents the previous buggy behavior where
// failed pods at startup were silently ignored when initialSync was false.
// This test verifies that the fix properly addresses this issue.
func TestSyncAllBeforeFixBehavior(t *testing.T) {
	// This test verifies that before the fix, the updatePod function would
	// return early for failed pods when initialSync=false, causing them to
	// never be processed. After the fix, syncAll defers failed pods and
	// processes them after setting initialSync=true.

	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	roleName := "prefill"
	roleID := "prefill-0"
	revision := "hash123"

	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset()
	volcanoClient := volcanofake.NewSimpleClientset()
	apiextClient := apiextfake.NewSimpleClientset()

	// Create controller first to get access to informers
	controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
	assert.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      msName,
			UID:       "test-ms-uid-abc",
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     roleName,
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
							},
						},
					},
				},
			},
		},
	}

	// Create a failed pod
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "test-pod-failed",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: msName,
				workloadv1alpha1.GroupNameLabelKey:        groupName,
				workloadv1alpha1.RoleLabelKey:             roleName,
				workloadv1alpha1.RoleIDKey:                roleID,
				workloadv1alpha1.RevisionLabelKey:         revision,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: workloadv1alpha1.GroupVersion.String(),
					Kind:       "ModelServing",
					Name:       msName,
					UID:        ms.UID,
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
		},
	}

	// Add resources directly to informer indexers for listers to find them
	err = controller.podsInformer.GetIndexer().Add(failedPod)
	assert.NoError(t, err)
	err = controller.modelServingsInformer.GetIndexer().Add(ms)
	assert.NoError(t, err)

	_, err = kubeClient.CoreV1().Pods(ns).Create(context.Background(), failedPod.DeepCopy(), metav1.CreateOptions{})
	assert.NoError(t, err)
	startActions := len(kubeClient.Actions())

	// Verify before syncAll, initialSync is false
	assert.False(t, controller.initialSync.Load())

	// The key test: Before the fix, calling addPod directly with initialSync=false
	// for a failed pod would return early without processing.
	// After the fix, syncAll defers these pods and processes them correctly.

	// Call syncAll which should now properly handle the failed pod
	controller.syncAll()

	assertPodDeleted(t, kubeClient, startActions, failedPod.Name,
		"After fix: Failed pod should be deleted. "+
			"Before fix: This would be false because updatePod returned early when initialSync=false")
}

// TestUpdateModelServingWithNilGangPolicy tests that updateModelServing does not panic
// when NetworkTopology is removed and GangPolicy is nil.
func TestUpdateModelServingWithNilGangPolicy(t *testing.T) {
	tests := []struct {
		name  string
		oldMS *workloadv1alpha1.ModelServing
		newMS *workloadv1alpha1.ModelServing
	}{
		{
			name: "remove NetworkTopology with nil GangPolicy should not panic",
			oldMS: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-ms",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						NetworkTopology: &workloadv1alpha1.NetworkTopology{},
						GangPolicy:      nil, // GangPolicy is nil
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "inference",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{Name: "model", Image: "nginx"},
										},
									},
								},
							},
						},
					},
				},
			},
			newMS: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-ms",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						NetworkTopology: nil, // NetworkTopology removed
						GangPolicy:      nil, // GangPolicy is still nil
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "inference",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{Name: "model", Image: "nginx"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "remove NetworkTopology with GangPolicy set should not panic",
			oldMS: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-ms-2",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						NetworkTopology: &workloadv1alpha1.NetworkTopology{},
						GangPolicy: &workloadv1alpha1.GangPolicy{
							MinRoleReplicas: map[string]int32{"inference": 1},
						},
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "inference",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{Name: "model", Image: "nginx"},
										},
									},
								},
							},
						},
					},
				},
			},
			newMS: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-ms-2",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						NetworkTopology: nil, // NetworkTopology removed
						GangPolicy: &workloadv1alpha1.GangPolicy{
							MinRoleReplicas: map[string]int32{"inference": 1},
						},
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "inference",
								Replicas: ptr.To[int32](1),
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{Name: "model", Image: "nginx"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextClient := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
			assert.NoError(t, err)

			// This should not panic - before fix it would panic with nil pointer dereference
			assert.NotPanics(t, func() {
				controller.updateModelServing(tt.oldMS, tt.newMS)
			}, "updateModelServing should not panic when GangPolicy is nil")
		})
	}
}

func TestUpdateModelServingEnqueuesOnQueueChange(t *testing.T) {
	queueKey := schedulingv1beta1.QueueNameAnnotationKey
	tests := []struct {
		name         string
		oldAnno      map[string]string
		newAnno      map[string]string
		wantEnqueued bool
	}{
		{
			name:    "nothing changed",
			oldAnno: map[string]string{queueKey: "queue-a"},
			newAnno: map[string]string{queueKey: "queue-a"},
		},
		{
			name:    "other annotation changed",
			oldAnno: map[string]string{queueKey: "queue-a"},
			newAnno: map[string]string{queueKey: "queue-a", "team": "infra"},
		},
		{
			name:         "queue added",
			newAnno:      map[string]string{queueKey: "queue-a"},
			wantEnqueued: true,
		},
		{
			name:         "queue changed",
			oldAnno:      map[string]string{queueKey: "queue-a"},
			newAnno:      map[string]string{queueKey: "queue-b"},
			wantEnqueued: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, err := NewModelServingController(kubefake.NewSimpleClientset(), kthenafake.NewSimpleClientset(), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
			require.NoError(t, err)

			oldMS := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Name: "test-ms", Namespace: "default", Annotations: tt.oldAnno},
				Spec:       workloadv1alpha1.ModelServingSpec{SchedulerName: "volcano", Replicas: ptr.To[int32](1)},
			}
			newMS := oldMS.DeepCopy()
			newMS.Annotations = tt.newAnno

			controller.updateModelServing(oldMS, newMS)

			if tt.wantEnqueued {
				assert.Equal(t, 1, controller.workqueue.Len())
			} else {
				assert.Equal(t, 0, controller.workqueue.Len())
			}
		})
	}
}

func TestDeleteRoleAbsentRecordDoesNotAuthorizeDeletion(t *testing.T) {
	client := kubefake.NewSimpleClientset()
	controller, err := NewModelServingController(client, kthenafake.NewSimpleClientset(), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	ms := &workloadv1alpha1.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "default", UID: "ms-uid"}}
	require.Error(t, controller.DeleteRole(context.Background(), ms, "missing-0", "serve", "serve-0"))
	for _, action := range client.Actions() {
		assert.NotEqual(t, "delete", action.GetVerb())
		assert.NotEqual(t, "delete-collection", action.GetVerb())
	}
}

func TestDeleteRoleRetainsDeletionOnFailure(t *testing.T) {
	tests := []struct {
		name                 string
		initialRoleStatus    datastore.RoleStatus
		podDeletionError     error
		serviceDeletionError error
		expectedFinalStatus  datastore.RoleStatus
		expectEnqueueCalled  bool
		description          string
	}{
		{
			name:                 "pod_deletion_failure_keeps_deleting",
			initialRoleStatus:    datastore.RoleRunning,
			podDeletionError:     fmt.Errorf("failed to delete pods"),
			serviceDeletionError: nil,
			expectedFinalStatus:  datastore.RoleDeleting,
			expectEnqueueCalled:  true,
			description:          "failed to delete pods, retains Deleting and re-enqueues",
		},
		{
			name:                 "service_deletion_failure_keeps_deleting",
			initialRoleStatus:    datastore.RoleCreating,
			podDeletionError:     nil,
			serviceDeletionError: fmt.Errorf("failed to delete services"),
			expectedFinalStatus:  datastore.RoleDeleting,
			expectEnqueueCalled:  true,
			description:          "failed to delete services, retains Deleting and re-enqueues",
		},
		{
			name:                 "both_operations_success_no_rollback",
			initialRoleStatus:    datastore.RoleRunning,
			podDeletionError:     nil,
			serviceDeletionError: nil,
			expectedFinalStatus:  datastore.RoleNotFound,
			expectEnqueueCalled:  true,
			description:          "are deletions succeed, no rollback needed",
		},
		{
			name:                 "existing_not_found_status_is_still_a_deletion_target",
			initialRoleStatus:    datastore.RoleNotFound,
			podDeletionError:     apierrors.NewInternalError(fmt.Errorf("internal error")),
			serviceDeletionError: nil,
			expectedFinalStatus:  datastore.RoleDeleting,
			expectEnqueueCalled:  true,
			description:          "pod API error, should re-enqueue",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())

			// Create controller
			controller, err := NewModelServingController(client, kthenaClient, volcanoClient, apiextfake)
			assert.NoError(t, err)

			injectFailure := true
			if tt.podDeletionError != nil {
				client.PrependReactor("delete", "pods", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
					if injectFailure {
						return true, nil, tt.podDeletionError
					}
					return false, nil, nil
				})
			}

			if tt.serviceDeletionError != nil {
				client.PrependReactor("delete", "services", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
					if injectFailure {
						return true, nil, tt.serviceDeletionError
					}
					return false, nil, nil
				})
			}

			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-model-serving",
					Namespace: "default",
					UID:       types.UID("test-model-serving-uid"),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
				},
			}

			groupName := ms.Name + "-0"
			roleName := "test-role"
			roleID := "test-role-0"

			nsn := utils.GetNamespaceName(ms)
			controller.store.AddRole(nsn, groupName, roleName, roleID, "test-revision", "test-role-revision")
			controller.store.UpdateRoleStatus(nsn, groupName, roleName, roleID, tt.initialRoleStatus)

			initialStatus := controller.store.GetRoleStatus(nsn, groupName, roleName, roleID)
			assert.Equal(t, tt.initialRoleStatus, initialStatus)

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-pod",
					UID:             types.UID("test-pod-uid"),
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind)},
					Namespace:       "default",
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
						workloadv1alpha1.GroupNameLabelKey:        groupName,
						workloadv1alpha1.RoleLabelKey:             roleName,
						workloadv1alpha1.RoleIDKey:                roleID,
					},
				},
			}

			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      utils.GeneratePodName(groupName, roleID, 0),
					UID:       types.UID("test-service-uid"),
					Namespace: "default",
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
						workloadv1alpha1.GroupNameLabelKey:        groupName,
						workloadv1alpha1.RoleLabelKey:             roleName,
						workloadv1alpha1.RoleIDKey:                roleID,
					},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
						Kind:       workloadv1alpha1.ModelServingKind.Kind,
						Name:       ms.Name,
						UID:        ms.UID,
						Controller: ptr.To(true),
					}},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			}

			drainWorkqueue(t, controller.workqueue)
			assertQueueEmpty(t, controller.workqueue)

			_, err = client.CoreV1().Pods("default").Create(context.TODO(), pod, metav1.CreateOptions{})
			assert.NoError(t, err)

			_, err = client.CoreV1().Services("default").Create(context.TODO(), service, metav1.CreateOptions{})
			assert.NoError(t, err)
			err = controller.servicesInformer.GetIndexer().Add(service)
			assert.NoError(t, err)

			startAction := len(client.Actions())

			err = controller.DeleteRole(context.Background(), ms, groupName, roleName, roleID)
			if tt.podDeletionError != nil || tt.serviceDeletionError != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			finalStatus := controller.store.GetRoleStatus(nsn, groupName, roleName, roleID)
			assert.Equal(t, tt.expectedFinalStatus, finalStatus)

			if tt.expectEnqueueCalled {
				assertQueuedKey(t, controller.workqueue, namespacedKey(ms.Namespace, ms.Name))
				assertQueueEmpty(t, controller.workqueue)
			} else {
				assertQueueStaysEmpty(t, controller.workqueue, 100*time.Millisecond)
			}
			var podDeleteNames []string
			var serviceDeleteNames []string
			for _, action := range client.Actions()[startAction:] {
				switch {
				case action.Matches("delete", "pods"):
					deleteAction, ok := action.(kubetesting.DeleteAction)
					require.True(t, ok)
					podDeleteNames = append(podDeleteNames, deleteAction.GetName())
					require.NotNil(t, deleteAction.GetDeleteOptions().Preconditions)
					assert.Equal(t, pod.UID, *deleteAction.GetDeleteOptions().Preconditions.UID)
				case action.Matches("delete", "services"):
					deleteAction, ok := action.(kubetesting.DeleteAction)
					require.True(t, ok)
					serviceDeleteNames = append(serviceDeleteNames, deleteAction.GetName())
				}
			}

			assert.Equal(t, []string{pod.Name}, podDeleteNames)
			if tt.podDeletionError != nil {
				assert.Empty(t, serviceDeleteNames)
			} else {
				assert.Equal(t, []string{service.Name}, serviceDeleteNames)
			}
			injectFailure = false
			if tt.podDeletionError != nil || tt.serviceDeletionError != nil {
				require.NoError(t, controller.DeleteRole(context.Background(), ms, groupName, roleName, roleID))
				assert.Equal(t, datastore.RoleNotFound, controller.store.GetRoleStatus(nsn, groupName, roleName, roleID))
				_, err := client.CoreV1().Pods(ms.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
				assert.True(t, apierrors.IsNotFound(err))
				_, err = client.CoreV1().Services(ms.Namespace).Get(context.Background(), service.Name, metav1.GetOptions{})
				assert.True(t, apierrors.IsNotFound(err))
			}
		})
	}
}

// TestHandleReadyPodRoleStatusUpdate tests that handleReadyPod correctly updates
// role status to Running when all pods in the role are ready.
// This tests the fix for the bug where role status was never set to RoleRunning,
// which broke the scale-down priority protection for healthy roles.
func TestHandleReadyPodRoleStatusUpdate(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	roleName := "prefill"
	roleID := "prefill-0"
	revision := "hash123"
	roleTemplateHash := "rolehash123"

	tests := []struct {
		description    string
		workerReplicas int32
		existingPods   []struct {
			name     string
			isReady  bool
			isEntry  bool
			workerID int // 0 for entry, 1+ for workers
		}
		newPodIsEntry      bool
		newPodWorkerID     int
		initialRoleStatus  datastore.RoleStatus
		expectedRoleStatus datastore.RoleStatus
		specRoleReplicas   int32
		expectEnqueued     bool
	}{
		{
			description:    "single entry pod becomes ready - role should transition to Running",
			workerReplicas: 0,
			existingPods: []struct {
				name     string
				isReady  bool
				isEntry  bool
				workerID int
			}{},
			newPodIsEntry:      true,
			newPodWorkerID:     0,
			initialRoleStatus:  datastore.RoleCreating,
			expectedRoleStatus: datastore.RoleRunning,
		},
		{
			description:        "ready role is enqueued when ServingGroup replica count has not converged",
			workerReplicas:     0,
			newPodIsEntry:      true,
			newPodWorkerID:     0,
			initialRoleStatus:  datastore.RoleCreating,
			expectedRoleStatus: datastore.RoleRunning,
			specRoleReplicas:   2,
			expectEnqueued:     true,
		},
		{
			description:    "entry pod ready but workers not ready - role should stay Creating",
			workerReplicas: 2,
			existingPods: []struct {
				name     string
				isReady  bool
				isEntry  bool
				workerID int
			}{
				{name: groupName + "-" + roleName + "-1", isReady: false, isEntry: false, workerID: 1},
				{name: groupName + "-" + roleName + "-2", isReady: false, isEntry: false, workerID: 2},
			},
			newPodIsEntry:      true,
			newPodWorkerID:     0,
			initialRoleStatus:  datastore.RoleCreating,
			expectedRoleStatus: datastore.RoleCreating,
		},
		{
			description:    "all pods ready including new worker - role should transition to Running",
			workerReplicas: 2,
			existingPods: []struct {
				name     string
				isReady  bool
				isEntry  bool
				workerID int
			}{
				{name: groupName + "-" + roleName + "-0", isReady: true, isEntry: true, workerID: 0},
				{name: groupName + "-" + roleName + "-1", isReady: true, isEntry: false, workerID: 1},
			},
			newPodIsEntry:      false,
			newPodWorkerID:     2,
			initialRoleStatus:  datastore.RoleCreating,
			expectedRoleStatus: datastore.RoleRunning,
		},
		{
			description:    "last worker becomes ready - role should transition to Running",
			workerReplicas: 1,
			existingPods: []struct {
				name     string
				isReady  bool
				isEntry  bool
				workerID int
			}{
				{name: groupName + "-" + roleName + "-0", isReady: true, isEntry: true, workerID: 0},
			},
			newPodIsEntry:      false,
			newPodWorkerID:     1,
			initialRoleStatus:  datastore.RoleCreating,
			expectedRoleStatus: datastore.RoleRunning,
		},
		{
			description:    "role already Running - should stay Running",
			workerReplicas: 0,
			existingPods: []struct {
				name     string
				isReady  bool
				isEntry  bool
				workerID int
			}{},
			newPodIsEntry:      true,
			newPodWorkerID:     0,
			initialRoleStatus:  datastore.RoleRunning,
			expectedRoleStatus: datastore.RoleRunning,
		},
		{
			description:    "role in Deleting state - should not change to Running",
			workerReplicas: 0,
			existingPods: []struct {
				name     string
				isReady  bool
				isEntry  bool
				workerID int
			}{},
			newPodIsEntry:      true,
			newPodWorkerID:     0,
			initialRoleStatus:  datastore.RoleDeleting,
			expectedRoleStatus: datastore.RoleDeleting,
		},
		{
			description:    "one of multiple workers still not ready - role should stay Creating",
			workerReplicas: 3,
			existingPods: []struct {
				name     string
				isReady  bool
				isEntry  bool
				workerID int
			}{
				{name: groupName + "-" + roleName + "-0", isReady: true, isEntry: true, workerID: 0},
				{name: groupName + "-" + roleName + "-1", isReady: true, isEntry: false, workerID: 1},
				{name: groupName + "-" + roleName + "-3", isReady: false, isEntry: false, workerID: 3}, // not ready
			},
			newPodIsEntry:      false,
			newPodWorkerID:     2,
			initialRoleStatus:  datastore.RoleCreating,
			expectedRoleStatus: datastore.RoleCreating,
		},
	}

	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			// Setup fake clients
			kubeClient := kubefake.NewSimpleClientset()

			// Create informer factory
			kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
			podInformer := kubeInformerFactory.Core().V1().Pods()
			serviceInformer := kubeInformerFactory.Core().V1().Services()

			err := podInformer.Informer().AddIndexers(cache.Indexers{
				GroupNameKey: utils.GroupNameIndexFunc,
				RoleIDKey:    utils.RoleIDIndexFunc,
			})
			assert.NoError(t, err)

			err = serviceInformer.Informer().AddIndexers(cache.Indexers{
				GroupNameKey: utils.GroupNameIndexFunc,
				RoleIDKey:    utils.RoleIDIndexFunc,
			})
			assert.NoError(t, err)

			// Create store and add initial role status
			store := datastore.New()

			roleReplicas := tt.specRoleReplicas
			if roleReplicas == 0 {
				roleReplicas = 1
			}

			// Create ModelServing
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      msName,
					UID:       "test-ms-uid",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:           roleName,
								Replicas:       ptr.To(roleReplicas),
								WorkerReplicas: tt.workerReplicas,
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
									},
								},
							},
						},
					},
				},
			}

			// Create controller with workqueue
			controller := &ModelServingController{
				kubeClientSet:    kubeClient,
				podsInformer:     podInformer.Informer(),
				podsLister:       podInformer.Lister(),
				servicesInformer: serviceInformer.Informer(),
				servicesLister:   serviceInformer.Lister(),
				store:            store,
				workqueue:        workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()), //nolint:staticcheck
			}

			// Start informers
			stop := make(chan struct{})
			defer close(stop)
			kubeInformerFactory.Start(stop)
			kubeInformerFactory.WaitForCacheSync(stop)

			podIndexer := podInformer.Informer().GetIndexer()

			// Add existing pods to indexer
			for _, existingPod := range tt.existingPods {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: ns,
						Name:      utils.GeneratePodName(groupName, roleID, existingPod.workerID),
						Labels: map[string]string{
							workloadv1alpha1.ModelServingNameLabelKey: msName,
							workloadv1alpha1.GroupNameLabelKey:        groupName,
							workloadv1alpha1.RoleLabelKey:             roleName,
							workloadv1alpha1.RoleIDKey:                roleID,
							workloadv1alpha1.RevisionLabelKey:         revision,
							workloadv1alpha1.RoleTemplateHashLabelKey: roleTemplateHash,
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: workloadv1alpha1.GroupVersion.String(),
								Kind:       "ModelServing",
								Name:       msName,
								UID:        ms.UID,
							},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				}
				if existingPod.isEntry {
					pod.Labels[workloadv1alpha1.EntryLabelKey] = utils.Entry
				}
				if existingPod.isReady {
					pod.Status.Conditions = []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					}
				}
				err := podIndexer.Add(pod)
				assert.NoError(t, err)

				// Add to store's running pods
				store.AddRunningPodToServingGroup(
					types.NamespacedName{Namespace: ns, Name: msName},
					groupName, pod.Name, revision, roleTemplateHash, roleName, roleID,
				)
			}

			// Set initial role status if role exists in store
			if tt.initialRoleStatus != datastore.RoleNotFound {
				// Ensure the role exists in the store first
				store.AddServingGroupAndRole(
					types.NamespacedName{Namespace: ns, Name: msName},
					groupName, revision, roleTemplateHash, roleName, roleID,
				)
				err = store.UpdateRoleStatus(
					types.NamespacedName{Namespace: ns, Name: msName},
					groupName, roleName, roleID, tt.initialRoleStatus,
				)
				assert.NoError(t, err)
			}

			// Create the new pod that triggers handleReadyPod
			var newPodName string
			if tt.newPodIsEntry {
				newPodName = utils.GeneratePodName(groupName, roleID, 0)
			} else {
				newPodName = utils.GeneratePodName(groupName, roleID, tt.newPodWorkerID)
			}

			newPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      newPodName,
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: msName,
						workloadv1alpha1.GroupNameLabelKey:        groupName,
						workloadv1alpha1.RoleLabelKey:             roleName,
						workloadv1alpha1.RoleIDKey:                roleID,
						workloadv1alpha1.RevisionLabelKey:         revision,
						workloadv1alpha1.RoleTemplateHashLabelKey: roleTemplateHash,
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: workloadv1alpha1.GroupVersion.String(),
							Kind:       "ModelServing",
							Name:       msName,
							UID:        ms.UID,
						},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					},
				},
			}
			if tt.newPodIsEntry {
				newPod.Labels[workloadv1alpha1.EntryLabelKey] = utils.Entry
			}

			// Add new pod to indexer
			err = podIndexer.Add(newPod)
			assert.NoError(t, err)

			recordTestRevision(t, controller.kubeClientSet, ms, revision)
			// Call handleReadyPod
			err = controller.handleReadyPod(ms, groupName, newPod)
			assert.NoError(t, err)

			// Verify role status
			actualRoleStatus := store.GetRoleStatus(
				types.NamespacedName{Namespace: ns, Name: msName},
				groupName, roleName, roleID,
			)
			assert.Equal(t, tt.expectedRoleStatus, actualRoleStatus,
				"Role status mismatch: expected %s, got %s", tt.expectedRoleStatus, actualRoleStatus)
			if tt.expectEnqueued {
				assert.Positive(t, controller.workqueue.Len(), "ModelServing should be enqueued when a Role becomes ready")
			}
		})
	}
}

func TestHandleReadyPodEnqueuesIntermediateCoordinatedRole(t *testing.T) {
	const (
		namespace = "default"
		msName    = "test-ms"
		groupName = "test-ms-0"
		roleName  = "a"
		roleID    = "a-0"
	)
	maxSkew := intstr.FromString("10%")

	for _, tt := range []struct {
		name          string
		coordination  *workloadv1alpha1.RoleCoordination
		expectedQueue int
	}{
		{
			name:          "coordinated Role transition enqueues before ServingGroup Ready",
			coordination:  &workloadv1alpha1.RoleCoordination{MaxSkew: &maxSkew},
			expectedQueue: 1,
		},
		{
			name:          "independent Role transition enqueues for maxSurge progress",
			expectedQueue: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			factory := informers.NewSharedInformerFactory(kubeClient, 0)
			podInformer := factory.Core().V1().Pods()
			serviceInformer := factory.Core().V1().Services()
			require.NoError(t, podInformer.Informer().AddIndexers(cache.Indexers{
				GroupNameKey: utils.GroupNameIndexFunc,
				RoleIDKey:    utils.RoleIDIndexFunc,
			}))
			require.NoError(t, serviceInformer.Informer().AddIndexers(cache.Indexers{
				GroupNameKey: utils.GroupNameIndexFunc,
				RoleIDKey:    utils.RoleIDIndexFunc,
			}))

			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: msName, UID: "test-uid"},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type:             workloadv1alpha1.RoleRollingUpdate,
						RoleCoordination: tt.coordination,
					},
					Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{
						{Name: "a", Replicas: ptr.To[int32](1)},
						{Name: "b", Replicas: ptr.To[int32](1)},
					}},
				},
			}
			recordTestRevision(t, kubeClient, ms, "target-revision")
			targetHash, err := utils.RoleRevisionHash(ms, roleName)
			require.NoError(t, err)
			store := datastore.New()
			nsn := utils.GetNamespaceName(ms)
			store.AddServingGroupAndRole(nsn, groupName, "target-revision", targetHash, roleName, roleID)
			store.AddServingGroupAndRole(nsn, groupName, "old-revision", "old-hash", "b", "b-0")

			queue := workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()) //nolint:staticcheck
			defer queue.ShutDown()
			controller := &ModelServingController{
				kubeClientSet:    kubeClient,
				podsInformer:     podInformer.Informer(),
				podsLister:       podInformer.Lister(),
				servicesInformer: serviceInformer.Informer(),
				servicesLister:   serviceInformer.Lister(),
				store:            store,
				workqueue:        queue,
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       namespace,
					Name:            utils.GeneratePodName(groupName, roleID, 0),
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind)},
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: msName,
						workloadv1alpha1.GroupNameLabelKey:        groupName,
						workloadv1alpha1.RoleLabelKey:             roleName,
						workloadv1alpha1.RoleIDKey:                roleID,
						workloadv1alpha1.RoleTemplateHashLabelKey: targetHash,
						workloadv1alpha1.RevisionLabelKey:         "target-revision",
						workloadv1alpha1.EntryLabelKey:            utils.Entry,
					},
				},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			require.NoError(t, podInformer.Informer().GetIndexer().Add(pod))
			require.NoError(t, controller.handleReadyPod(ms, groupName, pod))
			assert.Equal(t, tt.expectedQueue, queue.Len())
		})
	}
}

func TestDeleteServingGroupRetainsDeletionOnFailure(t *testing.T) {
	tests := []struct {
		name                  string
		initialSgStatus       datastore.ServingGroupStatus
		podGroupDeletionError error
		podDeletionError      error
		serviceDeletionError  error
		expectedFinalStatus   datastore.ServingGroupStatus
		expectError           bool
		expectEnqueueCalled   bool
		description           string
	}{
		{
			name:                  "pod_group_deletion_failure_keeps_deleting",
			initialSgStatus:       datastore.ServingGroupRunning,
			podGroupDeletionError: fmt.Errorf("failed to delete pod group"),
			podDeletionError:      nil,
			serviceDeletionError:  nil,
			expectedFinalStatus:   datastore.ServingGroupDeleting,
			expectError:           true,
			expectEnqueueCalled:   true,
			description:           "failed to delete pod group, retains Deleting and re-enqueues",
		},
		{
			name:                  "pod_deletion_failure_keeps_deleting",
			initialSgStatus:       datastore.ServingGroupCreating,
			podGroupDeletionError: nil,
			podDeletionError:      fmt.Errorf("failed to delete pods"),
			serviceDeletionError:  nil,
			expectedFinalStatus:   datastore.ServingGroupDeleting,
			expectError:           true,
			expectEnqueueCalled:   true,
			description:           "failed to delete pods, retains Deleting and re-enqueues",
		},
		{
			name:                  "service_deletion_failure_keeps_deleting",
			initialSgStatus:       datastore.ServingGroupRunning,
			podGroupDeletionError: nil,
			podDeletionError:      nil,
			serviceDeletionError:  fmt.Errorf("failed to delete services"),
			expectedFinalStatus:   datastore.ServingGroupDeleting,
			expectError:           true,
			expectEnqueueCalled:   true,
			description:           "failed to delete services, retains Deleting and re-enqueues",
		},
		{
			name:                  "all_operations_success_no_rollback",
			initialSgStatus:       datastore.ServingGroupRunning,
			podGroupDeletionError: nil,
			podDeletionError:      nil,
			serviceDeletionError:  nil,
			expectedFinalStatus:   datastore.ServingGroupDeleting,
			expectError:           false,
			expectEnqueueCalled:   false,
			description:           "all deletions succeed, no rollback needed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextClient := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())

			// Create controller
			controller, err := NewModelServingController(client, kthenaClient, volcanoClient, apiextClient)
			assert.NoError(t, err)

			podGroupManager := podgroupmanager.NewManager(client, volcanoClient, apiextClient, nil)
			controller.podGroupManager = &fakePodGroupManager{
				deleteFunc: podGroupManager.DeletePodGroup,
			}

			injectFailure := true
			if tt.podGroupDeletionError != nil {
				volcanoClient.PrependReactor("delete", "podgroups", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
					if injectFailure {
						return true, nil, tt.podGroupDeletionError
					}
					return false, nil, nil
				})
			}

			if tt.podDeletionError != nil {
				client.PrependReactor("delete", "pods", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
					if injectFailure {
						return true, nil, tt.podDeletionError
					}
					return false, nil, nil
				})
			}

			if tt.serviceDeletionError != nil {
				client.PrependReactor("delete", "services", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
					if injectFailure {
						return true, nil, tt.serviceDeletionError
					}
					return false, nil, nil
				})
			}

			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-model-serving",
					Namespace: "default",
					UID:       types.UID("test-model-serving-uid"),
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Plugins: []workloadv1alpha1.PluginSpec{{
						Name: plugins.HeadlessServicePluginName,
						Type: workloadv1alpha1.PluginTypeBuiltIn,
					}},
				},
			}

			sgName := "test-model-serving-0"
			roleName := "test-role"
			roleID := "test-role-0"

			nsn := utils.GetNamespaceName(ms)
			controller.store.AddServingGroup(nsn, 0, "test-revision")
			controller.store.AddRole(nsn, sgName, roleName, roleID, "test-revision", "test-role-revision")
			controller.store.UpdateServingGroupStatus(nsn, sgName, tt.initialSgStatus)

			initialStatus := controller.store.GetServingGroupStatus(nsn, sgName)
			assert.Equal(t, tt.initialSgStatus, initialStatus)

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-pod",
					UID:             types.UID("test-pod-uid"),
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ms, workloadv1alpha1.ModelServingKind)},
					Namespace:       "default",
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
						workloadv1alpha1.GroupNameLabelKey:        sgName,
					},
				},
			}

			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      utils.GeneratePodName(sgName, roleID, 0),
					UID:       types.UID("test-service-uid"),
					Namespace: "default",
					Labels: map[string]string{
						workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
						workloadv1alpha1.GroupNameLabelKey:        sgName,
						workloadv1alpha1.RoleLabelKey:             roleName,
						workloadv1alpha1.RoleIDKey:                roleID,
					},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
						Kind:       workloadv1alpha1.ModelServingKind.Kind,
						Name:       ms.Name,
						UID:        ms.UID,
						Controller: ptr.To(true),
					}},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			}

			drainWorkqueue(t, controller.workqueue)
			assertQueueEmpty(t, controller.workqueue)

			_, err = client.CoreV1().Pods("default").Create(context.TODO(), pod, metav1.CreateOptions{})
			assert.NoError(t, err)
			err = controller.podsInformer.GetIndexer().Add(pod)
			assert.NoError(t, err)

			_, err = client.CoreV1().Services("default").Create(context.TODO(), service, metav1.CreateOptions{})
			assert.NoError(t, err)
			err = controller.servicesInformer.GetIndexer().Add(service)
			assert.NoError(t, err)

			startAction := len(client.Actions())
			startVolcanoAction := len(volcanoClient.Actions())

			err = controller.deleteServingGroup(context.Background(), ms, sgName)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			finalStatus := controller.store.GetServingGroupStatus(nsn, sgName)
			assert.Equal(t, tt.expectedFinalStatus, finalStatus, "final ServingGroup status should match expected")

			if tt.expectEnqueueCalled {
				assertQueuedKey(t, controller.workqueue, namespacedKey(ms.Namespace, ms.Name))
				assertQueueEmpty(t, controller.workqueue)
			} else {
				assertQueueStaysEmpty(t, controller.workqueue, 100*time.Millisecond)
			}
			var podDeleteNames []string
			var serviceDeleteNames []string
			for _, action := range client.Actions()[startAction:] {
				switch {
				case action.Matches("delete", "pods"):
					deleteAction, ok := action.(kubetesting.DeleteAction)
					require.True(t, ok)
					podDeleteNames = append(podDeleteNames, deleteAction.GetName())
					require.NotNil(t, deleteAction.GetDeleteOptions().Preconditions)
					assert.Equal(t, pod.UID, *deleteAction.GetDeleteOptions().Preconditions.UID)
				case action.Matches("delete", "services"):
					deleteAction, ok := action.(kubetesting.DeleteAction)
					require.True(t, ok)
					serviceDeleteNames = append(serviceDeleteNames, deleteAction.GetName())
				}
			}
			var podGroupDeleteNames []string
			for _, action := range volcanoClient.Actions()[startVolcanoAction:] {
				if !action.Matches("delete", "podgroups") {
					continue
				}
				deleteAction, ok := action.(kubetesting.DeleteAction)
				require.True(t, ok)
				podGroupDeleteNames = append(podGroupDeleteNames, deleteAction.GetName())
			}

			assert.Equal(t, []string{sgName}, podGroupDeleteNames)

			if tt.podGroupDeletionError != nil {
				assert.Empty(t, podDeleteNames)
				assert.Empty(t, serviceDeleteNames)
			} else {
				assert.Equal(t, []string{pod.Name}, podDeleteNames)
				if tt.podDeletionError != nil {
					assert.Empty(t, serviceDeleteNames)
				} else {
					assert.Equal(t, []string{service.Name}, serviceDeleteNames)
				}
			}
			injectFailure = false
			if tt.expectError {
				require.NoError(t, controller.deleteServingGroup(context.Background(), ms, sgName))
				require.NoError(t, controller.podsInformer.GetIndexer().Delete(pod))
				require.NoError(t, controller.deleteServingGroup(context.Background(), ms, sgName))
				assert.Equal(t, datastore.ServingGroupNotFound, controller.store.GetServingGroupStatus(nsn, sgName))
				_, err := client.CoreV1().Pods(ms.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
				assert.True(t, apierrors.IsNotFound(err))
				_, err = client.CoreV1().Services(ms.Namespace).Get(context.Background(), service.Name, metav1.GetOptions{})
				assert.True(t, apierrors.IsNotFound(err))
			}
		})
	}
}

func TestDeleteOutdatedServingGroups(t *testing.T) {
	tests := []struct {
		name                     string
		rolloutStrategy          *workloadv1alpha1.RolloutStrategy
		maxScaleDown             int
		notRunningOutdatedGroups []datastore.ServingGroup
		runningOutdatedGroups    []datastore.ServingGroup
		expectedUpdateCount      int
	}{
		{
			name:                     "no groups to delete",
			rolloutStrategy:          &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.ServingGroupRollingUpdate},
			maxScaleDown:             2,
			notRunningOutdatedGroups: []datastore.ServingGroup{},
			runningOutdatedGroups:    []datastore.ServingGroup{},
			expectedUpdateCount:      0,
		},
		{
			name: "delete not running groups only",
			rolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type: workloadv1alpha1.ServingGroupRollingUpdate,
			},
			maxScaleDown: 2,
			notRunningOutdatedGroups: []datastore.ServingGroup{
				{Name: "test-group-0", Status: datastore.ServingGroupCreating, Revision: "v1"},
				{Name: "test-group-1", Status: datastore.ServingGroupCreating, Revision: "v1"},
			},
			runningOutdatedGroups: []datastore.ServingGroup{},
			expectedUpdateCount:   2,
		},
		{
			name:                     "delete running groups only",
			rolloutStrategy:          &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.ServingGroupRollingUpdate},
			maxScaleDown:             1,
			notRunningOutdatedGroups: []datastore.ServingGroup{},
			runningOutdatedGroups: []datastore.ServingGroup{
				{Name: "test-group-0", Status: datastore.ServingGroupRunning, Revision: "v1"},
				{Name: "test-group-1", Status: datastore.ServingGroupRunning, Revision: "v1"},
			},
			expectedUpdateCount: 1,
		},
		{
			name: "delete mixed groups with limited maxScaleDown",
			rolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type: workloadv1alpha1.ServingGroupRollingUpdate,
			},
			maxScaleDown: 2,
			notRunningOutdatedGroups: []datastore.ServingGroup{
				{Name: "test-group-0", Status: datastore.ServingGroupCreating, Revision: "v1"},
				{Name: "test-group-1", Status: datastore.ServingGroupCreating, Revision: "v1"},
				{Name: "test-group-2", Status: datastore.ServingGroupCreating, Revision: "v1"},
			},
			runningOutdatedGroups: []datastore.ServingGroup{
				{Name: "test-group-3", Status: datastore.ServingGroupRunning, Revision: "v1"},
			},
			expectedUpdateCount: 2, // Limited by maxScaleDown
		},
		{
			name:                     "nil rollout strategy defaults to servinggroup rolling update",
			maxScaleDown:             1,
			notRunningOutdatedGroups: []datastore.ServingGroup{},
			runningOutdatedGroups: []datastore.ServingGroup{
				{Name: "test-group-0", Status: datastore.ServingGroupRunning, Revision: "v1"},
				{Name: "test-group-1", Status: datastore.ServingGroupRunning, Revision: "v1"},
			},
			expectedUpdateCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			modelServingClient := kthenafake.NewSimpleClientset()
			apiextensionsClient := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, modelServingClient, nil, apiextensionsClient)
			assert.NoError(t, err)

			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-model-serving",
					Namespace: "default",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					RolloutStrategy: tt.rolloutStrategy,
				},
			}

			controller.store = datastore.New()
			for _, group := range append(tt.notRunningOutdatedGroups, tt.runningOutdatedGroups...) {
				_, ordinal := utils.GetParentNameAndOrdinal(group.Name)
				controller.store.AddServingGroup(
					utils.GetNamespaceName(ms),
					ordinal,
					group.Revision,
				)
				controller.store.UpdateServingGroupStatus(
					utils.GetNamespaceName(ms),
					group.Name,
					group.Status,
				)
			}

			groups := append(tt.runningOutdatedGroups, tt.notRunningOutdatedGroups...)
			result, err := controller.deleteOutdatedServingGroups(context.Background(), ms, tt.maxScaleDown, groups, utils.ModelServingRevision(ms))

			assert.NoError(t, err)
			assert.Equal(t, tt.expectedUpdateCount, result)
		})
	}
}

func TestServingGroupMaxSurgeRestoresOrdinals(t *testing.T) {
	controller, err := NewModelServingController(
		kubefake.NewSimpleClientset(),
		kthenafake.NewSimpleClientset(),
		nil,
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	maxUnavailable := intstr.FromInt(0)
	maxSurge := intstr.FromInt(1)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "surge-test", Namespace: "default", UID: types.UID("surge-test-uid")},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](2),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type: workloadv1alpha1.ServingGroupRollingUpdate,
				RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
					MaxUnavailable: &maxUnavailable,
					MaxSurge:       &maxSurge,
				},
			},
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
				Name:     "decode",
				Replicas: ptr.To[int32](1),
				EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "decode", Image: "new-image"}},
				}},
			}}},
		},
	}
	oldRoles := ms.DeepCopy().Spec.Template.Roles
	oldRoles[0].EntryTemplate.Spec.Containers[0].Image = "old-image"
	_, err = utils.CreateControllerRevision(context.Background(), controller.kubeClientSet, ms, "old-revision", oldRoles)
	require.NoError(t, err)
	recordTestRevision(t, controller.kubeClientSet, ms, "new-revision")
	key := utils.GetNamespaceName(ms)
	for ordinal := 0; ordinal < 2; ordinal++ {
		controller.store.AddServingGroup(key, ordinal, "old-revision")
		require.NoError(t, controller.store.UpdateServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, ordinal), datastore.ServingGroupRunning))
	}

	groups, err := controller.store.GetServingGroupByModelServing(key)
	require.NoError(t, err)
	require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new-revision", &roleRolloutPolicy{}))
	require.Len(t, groups, 2, "rolling update waits for replica sync to create surge capacity")

	require.NoError(t, controller.syncServingGroupReplicas(context.Background(), ms, "new-revision"))

	groups, err = controller.store.GetServingGroupByModelServing(key)
	require.NoError(t, err)
	require.Len(t, groups, 3)
	surgeName := utils.GenerateServingGroupName(ms.Name, 2)
	assert.Equal(t, surgeName, groups[2].Name)
	assert.Equal(t, "new-revision", groups[2].Revision)
	// The surge group is created beyond the desired range and carries the marker.
	pods, err := controller.kubeClientSet.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, pods.Items, 1)
	assert.Equal(t, surgeServingGroup, pods.Items[0].Annotations[surgeAnnotation])
	require.NoError(t, controller.podsInformer.GetIndexer().Add(&pods.Items[0]))

	// An unready surge consumes its slot but cannot authorize deletion when
	// maxUnavailable is zero.
	require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new-revision", &roleRolloutPolicy{}))
	for ordinal := 0; ordinal < 2; ordinal++ {
		assert.Equal(t, datastore.ServingGroupRunning, controller.store.GetServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, ordinal)))
	}

	require.NoError(t, controller.store.UpdateServingGroupStatus(key, surgeName, datastore.ServingGroupRunning))
	require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new-revision", &roleRolloutPolicy{}))

	// The highest outdated group is replaced first while the temporary capacity
	// remains available.
	groups, err = controller.store.GetServingGroupByModelServing(key)
	require.NoError(t, err)
	assert.Len(t, groups, 2)
	assert.Equal(t, surgeName, groups[1].Name)
	require.NoError(t, controller.syncServingGroupReplicas(context.Background(), ms, "new-revision"))
	require.NoError(t, controller.store.UpdateServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, 1), datastore.ServingGroupRunning))

	require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new-revision", &roleRolloutPolicy{}))

	// Once all remaining groups use the new revision, the surge group stays in
	// the expected count, so replica synchronization recreates ordinal 0.
	require.NoError(t, controller.syncServingGroupReplicas(context.Background(), ms, "new-revision"))
	groups, err = controller.store.GetServingGroupByModelServing(key)
	require.NoError(t, err)
	require.Len(t, groups, 3)
	restoredName := utils.GenerateServingGroupName(ms.Name, 0)
	assert.Equal(t, restoredName, groups[0].Name)
	assert.Equal(t, "new-revision", groups[0].Revision)
	restored, err := controller.kubeClientSet.CoreV1().Pods(ms.Namespace).Get(context.Background(), utils.GeneratePodName(restoredName, "decode-0", 0), metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, restored.Annotations, surgeAnnotation)

	// With maxUnavailable zero the Ready surge group stays until ordinal 0 is Ready.
	require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new-revision", &roleRolloutPolicy{}))
	assert.Equal(t, datastore.ServingGroupRunning, controller.store.GetServingGroupStatus(key, surgeName))

	// Then the rolling update retires the surge group and ordinals 0 and 1 remain.
	require.NoError(t, controller.store.UpdateServingGroupStatus(key, restoredName, datastore.ServingGroupRunning))
	require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new-revision", &roleRolloutPolicy{}))
	assert.Equal(t, datastore.ServingGroupDeleting, controller.store.GetServingGroupStatus(key, surgeName))
	for ordinal := 0; ordinal < 2; ordinal++ {
		assert.Equal(t, datastore.ServingGroupRunning, controller.store.GetServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, ordinal)))
	}
}

func TestManageRollingUpdateIncludesSurgeStatusInMaxScaleDown(t *testing.T) {
	tests := []struct {
		name             string
		maxSurge         *intstr.IntOrString
		maxUnavailable   intstr.IntOrString
		groups           []datastore.ServingGroup
		wantOutdatedLeft int
	}{
		{
			name:             "without maxSurge preserves original behavior",
			maxUnavailable:   intstr.FromInt(1),
			groups:           []datastore.ServingGroup{{Name: "rollout-0", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-1", Revision: "old", Status: datastore.ServingGroupRunning}},
			wantOutdatedLeft: 1,
		},
		{
			name:             "no additional capacity yields zero budget",
			maxSurge:         ptr.To(intstr.FromInt(1)),
			maxUnavailable:   intstr.FromInt(0),
			groups:           []datastore.ServingGroup{{Name: "rollout-0", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-1", Revision: "new", Status: datastore.ServingGroupRunning}},
			wantOutdatedLeft: 1,
		},
		{
			name:             "does not gate on new revision group count",
			maxSurge:         ptr.To(intstr.FromInt(1)),
			maxUnavailable:   intstr.FromInt(0),
			groups:           []datastore.ServingGroup{{Name: "rollout-0", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-1", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-2", Revision: "old", Status: datastore.ServingGroupRunning}},
			wantOutdatedLeft: 2,
		},
		{
			name:             "unready new revision group does not add availability",
			maxSurge:         ptr.To(intstr.FromInt(1)),
			maxUnavailable:   intstr.FromInt(0),
			groups:           []datastore.ServingGroup{{Name: "rollout-0", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-1", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-2", Revision: "new", Status: datastore.ServingGroupCreating}},
			wantOutdatedLeft: 2,
		},
		{
			name:             "maxUnavailable permits progress with unready new revision group",
			maxSurge:         ptr.To(intstr.FromInt(1)),
			maxUnavailable:   intstr.FromInt(1),
			groups:           []datastore.ServingGroup{{Name: "rollout-0", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-1", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-2", Revision: "new", Status: datastore.ServingGroupCreating}},
			wantOutdatedLeft: 1,
		},
		{
			name:             "ready maxSurge capacity contributes to maxScaleDown",
			maxSurge:         ptr.To(intstr.FromInt(1)),
			maxUnavailable:   intstr.FromInt(0),
			groups:           []datastore.ServingGroup{{Name: "rollout-0", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-1", Revision: "old", Status: datastore.ServingGroupRunning}, {Name: "rollout-2", Revision: "new", Status: datastore.ServingGroupRunning}},
			wantOutdatedLeft: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, err := NewModelServingController(
				kubefake.NewSimpleClientset(),
				kthenafake.NewSimpleClientset(),
				nil,
				apiextfake.NewSimpleClientset(),
			)
			require.NoError(t, err)

			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Name: "rollout", Namespace: "default"},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](2),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
						Type: workloadv1alpha1.ServingGroupRollingUpdate,
						RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
							MaxUnavailable: &tt.maxUnavailable,
							MaxSurge:       tt.maxSurge,
						},
					},
				},
			}
			key := utils.GetNamespaceName(ms)
			for _, group := range tt.groups {
				_, ordinal := utils.GetParentNameAndOrdinal(group.Name)
				controller.store.AddServingGroup(key, ordinal, group.Revision)
				require.NoError(t, controller.store.UpdateServingGroupStatus(key, group.Name, group.Status))
			}

			require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new", &roleRolloutPolicy{}))
			groups, err := controller.store.GetServingGroupByModelServing(key)
			require.NoError(t, err)
			outdatedLeft := 0
			for _, group := range groups {
				if group.Revision != "new" {
					outdatedLeft++
				}
			}
			assert.Equal(t, tt.wantOutdatedLeft, outdatedLeft)
		})
	}
}

func TestManageRollingUpdateTreatsServingGroupNotFoundAsEmpty(t *testing.T) {
	controller, err := NewModelServingController(
		kubefake.NewSimpleClientset(),
		kthenafake.NewSimpleClientset(),
		nil,
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "empty-rollout", Namespace: "default"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](0),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type: workloadv1alpha1.ServingGroupRollingUpdate,
			},
		},
	}

	key := utils.GetNamespaceName(ms)
	_, err = controller.store.GetServingGroupByModelServing(key)
	require.ErrorIs(t, err, datastore.ErrServingGroupNotFound)

	assert.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new", &roleRolloutPolicy{}))
}

func TestHasUpdateableOutdatedServingGroup(t *testing.T) {
	tests := []struct {
		name      string
		groups    []datastore.ServingGroup
		partition int
		want      bool
	}{
		{
			name: "outdated stable groups require surge",
			groups: []datastore.ServingGroup{
				{Name: "recovery-0", Revision: "old", Status: datastore.ServingGroupRunning},
				{Name: "recovery-1", Revision: "old", Status: datastore.ServingGroupRunning},
			},
			want: true,
		},
		{
			name: "sparse high ordinal is not treated as surge",
			groups: []datastore.ServingGroup{
				{Name: "recovery-0", Revision: "new", Status: datastore.ServingGroupRunning},
				{Name: "recovery-2", Revision: "new", Status: datastore.ServingGroupRunning},
			},
			want: false,
		},
		{
			name: "ready state does not define surge capacity",
			groups: []datastore.ServingGroup{
				{Name: "recovery-0", Revision: "new", Status: datastore.ServingGroupRunning},
				{Name: "recovery-1", Revision: "new", Status: datastore.ServingGroupCreating},
				{Name: "recovery-2", Revision: "new", Status: datastore.ServingGroupRunning},
			},
			want: false,
		},
		{
			name: "existing surge is retained while old stable group is deleting",
			groups: []datastore.ServingGroup{
				{Name: "recovery-0", Revision: "new", Status: datastore.ServingGroupRunning},
				{Name: "recovery-1", Revision: "old", Status: datastore.ServingGroupDeleting},
				{Name: "recovery-2", Revision: "new", Status: datastore.ServingGroupRunning},
			},
			want: true,
		},
		{
			name: "surge is released after stable completion",
			groups: []datastore.ServingGroup{
				{Name: "recovery-0", Revision: "new", Status: datastore.ServingGroupRunning},
				{Name: "recovery-1", Revision: "new", Status: datastore.ServingGroupRunning},
				{Name: "recovery-2", Revision: "new", Status: datastore.ServingGroupRunning},
			},
			want: false,
		},
		{
			name: "partition protected old revisions do not start rollout",
			groups: []datastore.ServingGroup{
				{Name: "recovery-0", Revision: "old", Status: datastore.ServingGroupRunning},
				{Name: "recovery-1", Revision: "old", Status: datastore.ServingGroupRunning},
			},
			partition: 2,
			want:      false,
		},
		{
			name: "sparse ordinals above partition remain updateable",
			groups: []datastore.ServingGroup{
				{Name: "recovery-2", Revision: "old", Status: datastore.ServingGroupRunning},
				{Name: "recovery-5", Revision: "new", Status: datastore.ServingGroupRunning},
			},
			partition: 1,
			want:      true,
		},
		{
			name: "outdated groups above absolute partition require surge",
			groups: []datastore.ServingGroup{
				{Name: "recovery-2", Revision: "old", Status: datastore.ServingGroupRunning},
				{Name: "recovery-5", Revision: "old", Status: datastore.ServingGroupRunning},
			},
			partition: 1,
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms := createStandardModelServing("recovery", 2, 1)
			ms.UID = "recovery-uid"
			oldRoles := ms.DeepCopy().Spec.Template.Roles
			oldRoles[0].EntryTemplate.Spec.Containers[0].Image = "old-image"
			kubeClient := kubefake.NewSimpleClientset()
			_, err := utils.CreateControllerRevision(context.Background(), kubeClient, ms, "old", oldRoles)
			require.NoError(t, err)
			controller := &ModelServingController{kubeClientSet: kubeClient}
			ctx := controller.withRevisionHistory(context.Background(), ms)
			assert.Equal(t, tt.want, controller.hasUpdateableOutdatedServingGroup(ctx, ms, tt.groups, "new", tt.partition))
		})
	}
}

func TestSyncServingGroupReplicasPreservesSparseOrdinals(t *testing.T) {
	controller, err := NewModelServingController(
		kubefake.NewSimpleClientset(),
		kthenafake.NewSimpleClientset(),
		nil,
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "gap-test", Namespace: "default", UID: types.UID("gap-test-uid")},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](2),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type: workloadv1alpha1.ServingGroupRollingUpdate,
			},
		},
	}
	key := utils.GetNamespaceName(ms)
	controller.store.AddServingGroup(key, 0, "new")
	controller.store.AddServingGroup(key, 2, "new")
	for _, ordinal := range []int{0, 2} {
		require.NoError(t, controller.store.UpdateServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, ordinal), datastore.ServingGroupRunning))
	}
	// Binpack scale-down can leave sparse ordinals. Replica synchronization is
	// count based and must not delete or replace the high ordinal.
	require.NoError(t, controller.syncServingGroupReplicas(context.Background(), ms, "new"))
	groups, err := controller.store.GetServingGroupByModelServing(key)
	require.NoError(t, err)
	require.Len(t, groups, 2)
	assert.Equal(t, utils.GenerateServingGroupName(ms.Name, 0), groups[0].Name)
	assert.Equal(t, utils.GenerateServingGroupName(ms.Name, 2), groups[1].Name)
}

func TestServingGroupUpdateCreatesSurgeWithoutStoredPhase(t *testing.T) {
	controller, err := NewModelServingController(
		kubefake.NewSimpleClientset(),
		kthenafake.NewSimpleClientset(),
		nil,
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	maxSurge := intstr.FromInt(1)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "scale-down-update", Namespace: "default"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](2),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type:                       workloadv1alpha1.ServingGroupRollingUpdate,
				RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: &maxSurge},
			},
		},
	}
	ms.Spec.Template.Roles = []workloadv1alpha1.Role{{
		Name: "decode", Replicas: ptr.To[int32](1),
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "new"}},
		}},
	}}
	recordTestRevision(t, controller.kubeClientSet, ms, "new")
	old := ms.DeepCopy()
	old.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "old"
	recordTestRevision(t, controller.kubeClientSet, old, "old")
	key := utils.GetNamespaceName(ms)
	for ordinal := 0; ordinal < 2; ordinal++ {
		controller.store.AddServingGroup(key, ordinal, "old")
		require.NoError(t, controller.store.UpdateServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, ordinal), datastore.ServingGroupRunning))
	}
	require.NoError(t, controller.syncServingGroupReplicas(context.Background(), ms, "new"))
	groups, err := controller.store.GetServingGroupByModelServing(key)
	require.NoError(t, err)
	require.Len(t, groups, 3)
	assert.Equal(t, "new", groups[2].Revision)
}

func TestServingGroupRollingUpdateIgnoresUnavailableProtectedGroups(t *testing.T) {
	controller, err := NewModelServingController(
		kubefake.NewSimpleClientset(),
		kthenafake.NewSimpleClientset(),
		nil,
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	maxUnavailable := intstr.FromInt(0)
	maxSurge := intstr.FromInt(1)
	partition := intstr.FromInt(2)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "unavailable-protected", Namespace: "default"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](3),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type: workloadv1alpha1.ServingGroupRollingUpdate,
				RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{
					MaxUnavailable: &maxUnavailable,
					MaxSurge:       &maxSurge,
					Partition:      &partition,
				},
			},
		},
	}
	key := utils.GetNamespaceName(ms)
	groups := []struct {
		ordinal  int
		revision string
		status   datastore.ServingGroupStatus
	}{
		{ordinal: 0, revision: "old", status: datastore.ServingGroupCreating},
		{ordinal: 1, revision: "old", status: datastore.ServingGroupRunning},
		{ordinal: 2, revision: "old", status: datastore.ServingGroupRunning},
		{ordinal: 3, revision: "new", status: datastore.ServingGroupRunning},
	}
	for _, group := range groups {
		controller.store.AddServingGroup(key, group.ordinal, group.revision)
		require.NoError(t, controller.store.UpdateServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, group.ordinal), group.status))
	}
	require.NoError(t, controller.manageRollingUpdateWithPolicy(context.Background(), ms, "new", &roleRolloutPolicy{}))
	assert.Equal(t, datastore.ServingGroupNotFound, controller.store.GetServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, 2)))
}

func TestSyncServingGroupReplicasHonorsReducedMaxSurge(t *testing.T) {
	controller, err := NewModelServingController(
		kubefake.NewSimpleClientset(),
		kthenafake.NewSimpleClientset(),
		nil,
		apiextfake.NewSimpleClientset(),
	)
	require.NoError(t, err)

	maxSurge := intstr.FromInt(0)
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Name: "surge-budget", Namespace: "default"},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](2),
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type:                       workloadv1alpha1.ServingGroupRollingUpdate,
				RollingUpdateConfiguration: &workloadv1alpha1.RollingUpdateConfiguration{MaxSurge: &maxSurge},
			},
		},
	}
	key := utils.GetNamespaceName(ms)
	for ordinal := 0; ordinal < 3; ordinal++ {
		revision := "old"
		if ordinal == 2 {
			revision = "new"
		}
		controller.store.AddServingGroup(key, ordinal, revision)
		status := datastore.ServingGroupRunning
		if ordinal == 1 {
			status = datastore.ServingGroupCreating
		}
		require.NoError(t, controller.store.UpdateServingGroupStatus(key, utils.GenerateServingGroupName(ms.Name, ordinal), status))
	}
	require.NoError(t, controller.syncServingGroupReplicas(context.Background(), ms, "new"))
	groups, err := controller.store.GetServingGroupByModelServing(key)
	require.NoError(t, err)
	require.Len(t, groups, 2)
	assert.Equal(t, utils.GenerateServingGroupName(ms.Name, 0), groups[0].Name)
	assert.Equal(t, utils.GenerateServingGroupName(ms.Name, 2), groups[1].Name)
}

func TestHistoricalServingGroupReadinessUsesCurrentReplicaControlsForEquivalentTemplate(t *testing.T) {
	for _, ordinal := range []int{0, 2} {
		t.Run(fmt.Sprintf("group-%d", ordinal), func(t *testing.T) {
			controller := newAppliedHistoryController(t)
			old := appliedHistoryWorkload(workloadv1alpha1.ServingGroupRollingUpdate, "image:v1", 0)
			current := old.DeepCopy()
			current.Spec.Template.Roles[0].Replicas = ptr.To[int32](2)
			current.Spec.RolloutStrategy.RollingUpdateConfiguration = &workloadv1alpha1.RollingUpdateConfiguration{Partition: ptr.To(intstr.FromInt32(1))}
			_, err := utils.CreateControllerRevision(context.Background(), controller.kubeClientSet, old, "old-revision", old.Spec.Template.Roles)
			require.NoError(t, err)
			groupName := utils.GenerateServingGroupName(current.Name, ordinal)
			seedAppliedRole(t, controller, old, old.Spec.Template.Roles[0], ordinal, 0, "old-revision", -1)
			require.NoError(t, controller.store.UpdateRoleStatus(utils.GetNamespaceName(current), groupName, "decode", "decode-0", datastore.RoleRunning))
			ready, err := controller.checkServingGroupReady(current, groupName)
			require.NoError(t, err)
			require.False(t, ready, "one historical instance cannot satisfy the current requested count of two")
			seedAppliedRole(t, controller, old, old.Spec.Template.Roles[0], ordinal, 1, "old-revision", -1)
			require.NoError(t, controller.store.UpdateRoleStatus(utils.GetNamespaceName(current), groupName, "decode", "decode-1", datastore.RoleRunning))
			ready, err = controller.checkServingGroupReady(current, groupName)
			require.NoError(t, err)
			require.True(t, ready, "both protected and unprotected groups use current counts over historical layouts")
		})
	}
}

func TestDeleteOutdatedRolesForRoleRollingUpdateWithMaxUnavailable(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	oldRevision := "old-revision"
	newRevision := "new-revision"
	outdatedHash := "outdated-hash"

	tests := []struct {
		name              string
		maxUnavailable    *intstr.IntOrString
		statuses          []datastore.RoleStatus
		expectedDeletions int
	}{
		{
			name:              "unset deletes all outdated replicas",
			statuses:          []datastore.RoleStatus{datastore.RoleRunning, datastore.RoleRunning, datastore.RoleRunning, datastore.RoleRunning},
			expectedDeletions: 4,
		},
		{
			name:              "configured value limits running replica deletion",
			maxUnavailable:    ptr.To(intstr.FromInt(2)),
			statuses:          []datastore.RoleStatus{datastore.RoleRunning, datastore.RoleRunning, datastore.RoleRunning, datastore.RoleRunning},
			expectedDeletions: 2,
		},
		{
			name:              "already unavailable outdated replicas can be replaced",
			maxUnavailable:    ptr.To(intstr.FromInt(2)),
			statuses:          []datastore.RoleStatus{datastore.RoleRunning, datastore.RoleRunning, datastore.RoleCreating, datastore.RoleCreating},
			expectedDeletions: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			modelServingClient := kthenafake.NewSimpleClientset()
			apiextensionsClient := apiextfake.NewSimpleClientset()
			controller, err := NewModelServingController(kubeClient, modelServingClient, nil, apiextensionsClient)
			require.NoError(t, err)
			controller.store = datastore.New()

			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: msName, UID: types.UID("ms-uid")},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas:        ptr.To[int32](1),
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "decode",
								Replicas: ptr.To[int32](4),
								RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
									MaxUnavailable: tt.maxUnavailable,
								},
								EntryTemplate: workloadv1alpha1.PodTemplateSpec{
									Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx"}}},
								},
							},
						},
					},
				},
			}
			historicalRoles := ms.DeepCopy().Spec.Template.Roles
			historicalRoles[0].EntryTemplate.Spec.Containers[0].Image = "nginx:old"
			_, err = utils.CreateControllerRevision(context.Background(), kubeClient, ms, oldRevision, historicalRoles)
			require.NoError(t, err)

			nsn := utils.GetNamespaceName(ms)
			controller.store.AddServingGroup(nsn, 0, oldRevision)
			for i, status := range tt.statuses {
				roleID := fmt.Sprintf("decode-%d", i)
				controller.store.AddRole(nsn, groupName, "decode", roleID, oldRevision, outdatedHash)
				require.NoError(t, controller.store.UpdateRoleStatus(nsn, groupName, "decode", roleID, status))
				pod := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, groupName, roleID, oldRevision, outdatedHash)
				pod.UID = types.UID("pod-" + roleID)
				_, err := kubeClient.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
				require.NoError(t, controller.podsInformer.GetIndexer().Add(pod))
			}

			_, err = controller.deleteOutdatedRoles(
				context.Background(), ms,
				[]datastore.ServingGroup{{Name: groupName, Revision: oldRevision, Status: datastore.ServingGroupRunning}},
				newRevision, nil,
			)
			require.NoError(t, err)

			deletions := 0
			for _, action := range kubeClient.Actions() {
				if action.Matches("delete", "pods") {
					deletions++
					deletion := action.(kubetesting.DeleteAction)
					require.NotNil(t, deletion.GetDeleteOptions().Preconditions)
					roleID := strings.TrimSuffix(strings.TrimPrefix(deletion.GetName(), groupName+"-"), "-0")
					assert.Equal(t, types.UID("pod-"+roleID), *deletion.GetDeleteOptions().Preconditions.UID)
				}
			}
			assert.Equal(t, tt.expectedDeletions, deletions)
		})
	}
}

func TestRolesToDeleteForRoleRollingUpdate(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	oldRevision := "old-revision"

	newRole := func(name, image string, replicas int32, maxUnavailable *intstr.IntOrString) workloadv1alpha1.Role {
		return workloadv1alpha1.Role{
			Name:     name,
			Replicas: ptr.To(replicas),
			RollingUpdateConfiguration: workloadv1alpha1.RollingUpdateConfiguration{
				MaxUnavailable: maxUnavailable,
			},
			EntryTemplate: workloadv1alpha1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: image}}},
			},
		}
	}

	addRole := func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing, roleName, roleID, roleTemplateHash string, status datastore.RoleStatus) {
		t.Helper()
		revision := oldRevision
		for _, desired := range ms.Spec.Template.Roles {
			if desired.Name == roleName && roleTemplateHash == utils.CalRoleTemplateHash(desired) {
				revision = "current-revision"
			}
		}
		store.AddRole(utils.GetNamespaceName(ms), groupName, roleName, roleID, revision, roleTemplateHash)
		require.NoError(t, store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, roleName, roleID, status))
	}

	tests := []struct {
		name              string
		roles             []workloadv1alpha1.Role
		setupStore        func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing)
		expected          []roleToDelete
		expectedOutdated  bool
		expectHistoryErr  bool
		expectErrContains string
	}{
		{
			name: "empty serving group has no outdated roles",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 2, nil),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
			},
		},
		{
			name: "current hash roles are not deleted even when unavailable",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 2, nil),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				hash := utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0])
				addRole(t, store, ms, "prefill", "prefill-0", hash, datastore.RoleCreating)
				addRole(t, store, ms, "prefill", "prefill-1", hash, datastore.RoleRunning)
			},
		},
		{
			name: "nil maxUnavailable deletes every outdated role by descending ordinal",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 3, nil),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				for i := 0; i < 3; i++ {
					addRole(t, store, ms, "prefill", fmt.Sprintf("prefill-%d", i), "old-hash", datastore.RoleRunning)
				}
			},
			expected: []roleToDelete{
				{roleName: "prefill", roleID: "prefill-2"},
				{roleName: "prefill", roleID: "prefill-1"},
				{roleName: "prefill", roleID: "prefill-0"},
			},
			expectedOutdated: true,
		},
		{
			name: "maxUnavailable limits deletion and prioritizes not running outdated roles",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 4, ptr.To(intstr.FromInt(2))),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				addRole(t, store, ms, "prefill", "prefill-0", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-1", "old-hash", datastore.RoleCreating)
				addRole(t, store, ms, "prefill", "prefill-2", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-3", "old-hash", datastore.RoleCreating)
			},
			expected: []roleToDelete{
				{roleName: "prefill", roleID: "prefill-3"},
				{roleName: "prefill", roleID: "prefill-1"},
			},
			expectedOutdated: true,
		},
		{
			name: "new unavailable roles consume maxUnavailable budget",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 4, ptr.To(intstr.FromInt(2))),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				hash := utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0])
				addRole(t, store, ms, "prefill", "prefill-0", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-1", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-2", hash, datastore.RoleCreating)
				addRole(t, store, ms, "prefill", "prefill-3", hash, datastore.RoleRunning)
			},
			expected: []roleToDelete{
				{roleName: "prefill", roleID: "prefill-1"},
			},
			expectedOutdated: true,
		},
		{
			name: "ready surge role increases deletion budget",
			roles: []workloadv1alpha1.Role{func() workloadv1alpha1.Role {
				role := newRole("prefill", "nginx:latest", 2, ptr.To(intstr.FromInt(0)))
				role.MaxSurge = ptr.To(intstr.FromInt(1))
				return role
			}()},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				hash := utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0])
				addRole(t, store, ms, "prefill", "prefill-0", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-1", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-2", hash, datastore.RoleRunning)
			},
			expected: []roleToDelete{
				{roleName: "prefill", roleID: "prefill-1"},
			},
			expectedOutdated: true,
		},
		{
			name: "unready surge role blocks deletion with zero maxUnavailable",
			roles: []workloadv1alpha1.Role{func() workloadv1alpha1.Role {
				role := newRole("prefill", "nginx:latest", 2, ptr.To(intstr.FromInt(0)))
				role.MaxSurge = ptr.To(intstr.FromInt(1))
				return role
			}()},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				hash := utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0])
				addRole(t, store, ms, "prefill", "prefill-0", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-1", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-2", hash, datastore.RoleCreating)
			},
			expectedOutdated: true,
		},
		{
			name: "deleting roles consume maxUnavailable budget",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 4, ptr.To(intstr.FromInt(2))),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				hash := utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0])
				addRole(t, store, ms, "prefill", "prefill-0", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-1", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-2", "old-hash", datastore.RoleDeleting)
				addRole(t, store, ms, "prefill", "prefill-3", hash, datastore.RoleCreating)
			},
			expectedOutdated: true,
		},
		{
			name: "roles removed from spec are deleted except already deleting roles",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 1, nil),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				hash := utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0])
				addRole(t, store, ms, "prefill", "prefill-0", hash, datastore.RoleRunning)
				addRole(t, store, ms, "deprecated", "deprecated-0", "deprecated-hash", datastore.RoleRunning)
				addRole(t, store, ms, "deprecated", "deprecated-1", "deprecated-hash", datastore.RoleDeleting)
			},
			expected: []roleToDelete{
				{roleName: "deprecated", roleID: "deprecated-0"},
			},
			expectedOutdated: true,
		},
		{
			name: "invalid maxUnavailable leaves outdated roles pending without returning error",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 2, ptr.To(intstr.FromString("invalid"))),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				addRole(t, store, ms, "prefill", "prefill-0", "old-hash", datastore.RoleRunning)
				addRole(t, store, ms, "prefill", "prefill-1", "old-hash", datastore.RoleRunning)
			},
			expectedOutdated: true,
		},
		{
			name: "missing roleTemplateHash without ControllerRevision is skipped",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 1, nil),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				addRole(t, store, ms, "prefill", "prefill-0", "", datastore.RoleRunning)
			},
			expectedOutdated: true, // Unknown history must not advance the group identity.
			expectHistoryErr: true,
		},
		{
			name: "absolute partition protects only low ordinals in a sparse set",
			roles: []workloadv1alpha1.Role{
				func() workloadv1alpha1.Role {
					role := newRole("prefill", "nginx:latest", 4, nil)
					role.RollingUpdateConfiguration.Partition = ptr.To(intstr.FromInt(2))
					return role
				}(),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
				store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
				for _, ordinal := range []int{1, 3, 5, 8} {
					addRole(t, store, ms, "prefill", fmt.Sprintf("prefill-%d", ordinal), "old-hash", datastore.RoleRunning)
				}
			},
			expected: []roleToDelete{
				{roleName: "prefill", roleID: "prefill-8"},
				{roleName: "prefill", roleID: "prefill-5"},
				{roleName: "prefill", roleID: "prefill-3"},
			},
			expectedOutdated: true,
		},
		{
			name: "missing serving group returns error",
			roles: []workloadv1alpha1.Role{
				newRole("prefill", "nginx:latest", 1, nil),
			},
			setupStore: func(t *testing.T, store datastore.Store, ms *workloadv1alpha1.ModelServing) {
				t.Helper()
			},
			expectErrContains: "failed to get roles for ServingGroup",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: msName},
				Spec: workloadv1alpha1.ModelServingSpec{
					RolloutStrategy: &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate},
					Template:        workloadv1alpha1.ServingGroup{Roles: tt.roles},
				},
			}
			store := datastore.New()
			tt.setupStore(t, store, ms)

			kubeClient := kubefake.NewSimpleClientset()
			if tt.name != "missing roleTemplateHash without ControllerRevision is skipped" && len(tt.roles) > 0 {
				historical := ms.DeepCopy().Spec.Template.Roles
				for i := range historical {
					if len(historical[i].EntryTemplate.Spec.Containers) > 0 {
						historical[i].EntryTemplate.Spec.Containers[0].Image += "-old"
					}
				}
				_, err := utils.CreateControllerRevision(context.Background(), kubeClient, ms, oldRevision, historical)
				require.NoError(t, err)
			}
			recordTestRevision(t, kubeClient, ms, "current-revision")
			controller := &ModelServingController{store: store, kubeClientSet: kubeClient}
			ctx := controller.withRevisionHistory(context.Background(), ms)
			rolesToDelete, hasOutdatedRoles, err := controller.rolesToDeleteForRoleRollingUpdateInRound(ctx, ms, datastore.ServingGroup{Name: groupName, Revision: oldRevision, Status: datastore.ServingGroupRunning}, nil)

			if tt.expectErrContains != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectErrContains)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expectedOutdated, hasOutdatedRoles)
			assert.Equal(t, tt.expected, rolesToDelete)
			if tt.expectHistoryErr {
				require.Empty(t, rolesToDelete, "unresolved history never authorizes deletion")
				require.ErrorContains(t, controller.revisionHistory(ctx, ms).errors(), "ControllerRevision is missing")
			}
		})
	}
}

func TestRolesToDeleteForRoleRollingUpdate_LegacyRoleTemplateHashFromControllerRevision(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	groupName := "test-ms-0"
	oldRevision := "old-revision"
	roleName := "prefill"
	oldRole := workloadv1alpha1.Role{
		Name:     roleName,
		Replicas: ptr.To[int32](1),
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:old"}}},
		},
	}
	newRole := workloadv1alpha1.Role{
		Name:     roleName,
		Replicas: ptr.To[int32](1),
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:new"}}},
		},
	}
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: msName},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{newRole}},
		},
	}

	kubeClient := kubefake.NewSimpleClientset()
	_, err := utils.CreateControllerRevision(context.TODO(), kubeClient, ms, oldRevision, []workloadv1alpha1.Role{oldRole})
	require.NoError(t, err)

	store := datastore.New()
	store.AddServingGroup(utils.GetNamespaceName(ms), 0, oldRevision)
	store.AddRole(utils.GetNamespaceName(ms), groupName, roleName, "prefill-0", oldRevision, "")
	require.NoError(t, store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, roleName, "prefill-0", datastore.RoleRunning))

	controller := &ModelServingController{store: store, kubeClientSet: kubeClient}
	ctx := controller.withRevisionHistory(context.Background(), ms)
	rolesToDelete, hasOutdatedRoles, err := controller.rolesToDeleteForRoleRollingUpdateInRound(ctx, ms, datastore.ServingGroup{Name: groupName, Revision: oldRevision, Status: datastore.ServingGroupRunning}, nil)

	require.NoError(t, err)
	assert.True(t, hasOutdatedRoles)
	assert.Equal(t, []roleToDelete{{roleName: roleName, roleID: "prefill-0"}}, rolesToDelete)
}

func TestRolesToDeleteForRoleRollingUpdate_CoordinatedDependencyStartup(t *testing.T) {
	const (
		namespace = "default"
		msName    = "test-ms"
		groupName = "test-ms-0"
		oldHash   = "old-hash"
	)
	maxSkew := intstr.FromString("20%")
	roleSpec := func(name string) workloadv1alpha1.Role {
		return workloadv1alpha1.Role{
			Name:     name,
			Replicas: ptr.To[int32](10),
			EntryTemplate: workloadv1alpha1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:new"}}},
			},
		}
	}
	newModelServing := func() *workloadv1alpha1.ModelServing {
		return &workloadv1alpha1.ModelServing{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: msName},
			Spec: workloadv1alpha1.ModelServingSpec{
				RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
					Type: workloadv1alpha1.RoleRollingUpdate,
					RoleCoordination: &workloadv1alpha1.RoleCoordination{
						MaxSkew: &maxSkew,
						Dependencies: []workloadv1alpha1.RoleRolloutDependency{
							{Role: "a", DependsOn: []string{"b"}},
							{Role: "b", DependsOn: []string{"c"}},
						},
					},
				},
				Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{
					roleSpec("a"), roleSpec("b"), roleSpec("c"),
				}},
			},
		}
	}
	setup := func(t *testing.T, ms *workloadv1alpha1.ModelServing, readyByRole map[string]int) (*ModelServingController, *roleRolloutGroupPolicy) {
		t.Helper()
		store := datastore.New()
		nsn := utils.GetNamespaceName(ms)
		store.AddServingGroup(nsn, 0, "old-revision")
		for _, role := range ms.Spec.Template.Roles {
			targetHash, err := utils.RoleRevisionHash(ms, role.Name)
			require.NoError(t, err)
			ready := readyByRole[role.Name]
			for ordinal := 0; ordinal < 10; ordinal++ {
				roleID := fmt.Sprintf("%s-%d", role.Name, ordinal)
				hash, revision := oldHash, "old-revision"
				if ordinal >= 10-ready {
					hash, revision = targetHash, "target-revision"
				}
				store.AddRole(nsn, groupName, role.Name, roleID, revision, hash)
				require.NoError(t, store.UpdateRoleStatus(nsn, groupName, role.Name, roleID, datastore.RoleRunning))
			}
		}
		states := make([]coordinatedRoleState, 0, len(ms.Spec.Template.Roles))
		for _, role := range ms.Spec.Template.Roles {
			if !isCoordinatedRole(ms, role.Name) {
				continue
			}
			ready := readyByRole[role.Name]
			states = append(states, newCoordinatedRoleStateForTest(role.Name, 10, ready, 0))
		}
		decision, err := calculateRoleRolloutLimits(states, ms.Spec.RolloutStrategy.RoleCoordination)
		require.NoError(t, err)
		controller := &ModelServingController{store: store, kubeClientSet: kubefake.NewSimpleClientset()}
		recordDifferentRevision(t, controller, ms, "old-revision")
		recordTestRevision(t, controller.kubeClientSet, ms, "target-revision")
		return controller, &decision
	}

	t.Run("B and C prestart while A waits", func(t *testing.T) {
		ms := newModelServing()
		controller, plan := setup(t, ms, nil)
		selected, hasOutdated, err := controller.rolesToDeleteForRoleRollingUpdate(ms, datastore.ServingGroup{
			Name: groupName, Revision: "old-revision", Status: datastore.ServingGroupRunning,
		}, plan)
		require.NoError(t, err)
		assert.True(t, hasOutdated)
		assert.Equal(t, map[string]int{"b": 2, "c": 2}, selectedCountByRole(selected))
	})

	t.Run("ready B and C dependency closure unlocks A", func(t *testing.T) {
		ms := newModelServing()
		controller, plan := setup(t, ms, map[string]int{"b": 2, "c": 2})
		selected, hasOutdated, err := controller.rolesToDeleteForRoleRollingUpdate(ms, datastore.ServingGroup{
			Name: groupName, Revision: "old-revision", Status: datastore.ServingGroupRunning,
		}, plan)
		require.NoError(t, err)
		assert.True(t, hasOutdated)
		assert.Equal(t, map[string]int{"a": 2}, selectedCountByRole(selected))
	})

	t.Run("completion partition retains old B and C while A is incomplete", func(t *testing.T) {
		ms := newModelServing()
		controller, plan := setup(t, ms, map[string]int{"a": 8, "b": 9, "c": 9})
		selected, hasOutdated, err := controller.rolesToDeleteForRoleRollingUpdate(ms, datastore.ServingGroup{
			Name: groupName, Revision: "old-revision", Status: datastore.ServingGroupRunning,
		}, plan)
		require.NoError(t, err)
		assert.True(t, hasOutdated)
		assert.Equal(t, map[string]int{"a": 2}, selectedCountByRole(selected))
	})

	t.Run("A completion releases B but C remains protected", func(t *testing.T) {
		ms := newModelServing()
		controller, plan := setup(t, ms, map[string]int{"a": 10, "b": 9, "c": 9})
		selected, hasOutdated, err := controller.rolesToDeleteForRoleRollingUpdate(ms, datastore.ServingGroup{
			Name: groupName, Revision: "old-revision", Status: datastore.ServingGroupRunning,
		}, plan)
		require.NoError(t, err)
		assert.True(t, hasOutdated)
		assert.Equal(t, map[string]int{"b": 1}, selectedCountByRole(selected))
	})

	t.Run("unselected Role keeps legacy independent candidates", func(t *testing.T) {
		ms := newModelServing()
		coordination := ms.Spec.RolloutStrategy.RoleCoordination
		coordination.Roles = []string{"a", "b"}
		coordination.Dependencies = []workloadv1alpha1.RoleRolloutDependency{
			{Role: "a", DependsOn: []string{"b"}},
		}
		controller, plan := setup(t, ms, nil)
		selected, hasOutdated, err := controller.rolesToDeleteForRoleRollingUpdate(ms, datastore.ServingGroup{
			Name: groupName, Revision: "old-revision", Status: datastore.ServingGroupRunning,
		}, plan)
		require.NoError(t, err)
		assert.True(t, hasOutdated)
		assert.Equal(t, map[string]int{"b": 2, "c": 10}, selectedCountByRole(selected))
	})
}

func TestFindOutdatedRolesInServingGroups(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	newRevision := "new-revision-hash"
	oldRevision := "old-revision-hash"

	tests := []struct {
		description              string
		servingGroups            []datastore.ServingGroup
		msRoles                  []workloadv1alpha1.Role
		storeRoles               map[string]map[string][]datastore.Role // sg.Name -> roleName -> roles
		expectedOutdatedRoleMap  map[string][]string                    // sg.Name -> outdated role names
		expectServingGroupUpdate map[string]bool                        // sg.Name -> should revision be updated
	}{
		{
			description: "role with same revision as spec - should not be outdated",
			servingGroups: []datastore.ServingGroup{
				{Name: "test-ms-0", Status: datastore.ServingGroupRunning, Revision: oldRevision},
			},
			msRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
			},
			storeRoles: map[string]map[string][]datastore.Role{
				"test-ms-0": {
					"prefill": {
						{
							Name:   "prefill-0",
							Status: datastore.RoleRunning,
						},
					},
				},
			},
			expectedOutdatedRoleMap: map[string][]string{
				// No outdated roles
			},
			expectServingGroupUpdate: map[string]bool{
				"test-ms-0": true, // Should update revision
			},
		},
		{
			description: "role with different revision - should be outdated",
			servingGroups: []datastore.ServingGroup{
				{Name: "test-ms-0", Status: datastore.ServingGroupRunning, Revision: oldRevision},
			},
			msRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
			},
			storeRoles: map[string]map[string][]datastore.Role{
				"test-ms-0": {
					"prefill": {
						{
							Name:             "prefill-0",
							Status:           datastore.RoleRunning,
							RoleTemplateHash: "outdated-role-revision-hash", // Different from calculated revision
						},
					},
				},
			},
			expectedOutdatedRoleMap: map[string][]string{
				"test-ms-0": {"prefill"}, // prefill is outdated
			},
			expectServingGroupUpdate: map[string]bool{
				"test-ms-0": false, // Should not update revision since has outdated roles
			},
		},
		{
			description: "role in deleting state with different revision - should not be outdated",
			servingGroups: []datastore.ServingGroup{
				{Name: "test-ms-0", Status: datastore.ServingGroupRunning, Revision: oldRevision},
			},
			msRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
			},
			storeRoles: map[string]map[string][]datastore.Role{
				"test-ms-0": {
					"prefill": {
						{
							Name:             "prefill-0",
							Status:           datastore.RoleDeleting, // Deleting, so don't count as outdated
							RoleTemplateHash: "outdated-role-revision-hash",
						},
					},
				},
			},
			expectedOutdatedRoleMap: map[string][]string{
				// No outdated roles since role is already deleting
			},
			expectServingGroupUpdate: map[string]bool{
				"test-ms-0": true, // Should update revision since deleting role doesn't count as outdated
			},
		},
		{
			description: "role exists in store but not in spec - should be outdated",
			servingGroups: []datastore.ServingGroup{
				{Name: "test-ms-0", Status: datastore.ServingGroupRunning, Revision: oldRevision},
			},
			msRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
			},
			storeRoles: map[string]map[string][]datastore.Role{
				"test-ms-0": {
					"prefill": {
						{
							Name:   "prefill-0",
							Status: datastore.RoleRunning,
						},
					},
					"deprecated_role": {
						{
							Name:   "deprecated_role-0",
							Status: datastore.RoleRunning,
						},
					},
				},
			},
			expectedOutdatedRoleMap: map[string][]string{
				"test-ms-0": {"deprecated_role"}, // deprecated_role should be outdated
			},
			expectServingGroupUpdate: map[string]bool{
				"test-ms-0": false, // Should not update revision since has outdated roles
			},
		},
		{
			description: "multiple outdated roles with different revisions",
			servingGroups: []datastore.ServingGroup{
				{Name: "test-ms-0", Status: datastore.ServingGroupRunning, Revision: oldRevision},
			},
			msRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
				{
					Name:     "decode",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
			},
			storeRoles: map[string]map[string][]datastore.Role{
				"test-ms-0": {
					"prefill": {
						{
							Name:             "prefill-0",
							Status:           datastore.RoleRunning,
							RoleTemplateHash: "outdated-prefill-revision", // outdated
						},
					},
					"decode": {
						{
							Name:             "decode-0",
							Status:           datastore.RoleRunning,
							RoleTemplateHash: "outdated-decode-revision", // outdated
						},
					},
				},
			},
			expectedOutdatedRoleMap: map[string][]string{
				"test-ms-0": {"prefill", "decode"}, // both outdated
			},
			expectServingGroupUpdate: map[string]bool{
				"test-ms-0": false,
			},
		},
		{
			description: "multiple serving groups with different states",
			servingGroups: []datastore.ServingGroup{
				{Name: "test-ms-0", Status: datastore.ServingGroupRunning, Revision: oldRevision},
				{Name: "test-ms-1", Status: datastore.ServingGroupRunning, Revision: oldRevision},
				{Name: "test-ms-2", Status: datastore.ServingGroupRunning, Revision: oldRevision},
			},
			msRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
			},
			storeRoles: map[string]map[string][]datastore.Role{
				"test-ms-0": {
					"prefill": {
						{
							Name:   "prefill-0",
							Status: datastore.RoleRunning,
						},
					},
				},
				"test-ms-1": {
					"prefill": {
						{
							Name:             "prefill-0",
							Status:           datastore.RoleRunning,
							RoleTemplateHash: "outdated-revision", // outdated
						},
					},
				},
				"test-ms-2": {
					"prefill": {
						{
							Name:   "prefill-0",
							Status: datastore.RoleRunning,
						},
					},
				},
			},
			expectedOutdatedRoleMap: map[string][]string{
				"test-ms-1": {"prefill"}, // only test-ms-1 has outdated role
			},
			expectServingGroupUpdate: map[string]bool{
				"test-ms-0": true,  // no outdated
				"test-ms-1": false, // has outdated
				"test-ms-2": true,  // no outdated
			},
		},
		{
			description: "empty store roles",
			servingGroups: []datastore.ServingGroup{
				{Name: "test-ms-0", Status: datastore.ServingGroupRunning, Revision: oldRevision},
			},
			msRoles: []workloadv1alpha1.Role{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](1),
					EntryTemplate: workloadv1alpha1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "container", Image: "nginx"}},
						},
					},
				},
			},
			storeRoles: map[string]map[string][]datastore.Role{
				"test-ms-0": {}, // no roles in store
			},
			expectedOutdatedRoleMap: map[string][]string{
				// No outdated roles since there are no roles in store to be outdated
			},
			expectServingGroupUpdate: map[string]bool{
				"test-ms-0": true, // Should update revision
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			// Create ModelServing with roles
			ms := &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      msName,
					UID:       "test-ms-uid",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Replicas: ptr.To[int32](1),
					Template: workloadv1alpha1.ServingGroup{
						Roles: tt.msRoles,
					},
				},
			}

			// Calculate expected role template hashes from ModelServing spec
			expectedRoleTemplateHashes := make(map[string]string)
			for _, role := range ms.Spec.Template.Roles {
				roleTemplateHash := utils.CalRoleTemplateHash(role)
				expectedRoleTemplateHashes[role.Name] = roleTemplateHash
			}

			// Create fake store
			store := datastore.New()

			// Setup store with serving groups and roles
			for _, sg := range tt.servingGroups {
				store.AddServingGroup(types.NamespacedName{Namespace: ns, Name: msName}, 0, sg.Revision)
				_ = store.UpdateServingGroupStatus(
					types.NamespacedName{Namespace: ns, Name: msName},
					sg.Name,
					sg.Status,
				)
			}

			// Setup store with roles - use expected role revisions
			for sgName, roleMap := range tt.storeRoles {
				for roleName, roles := range roleMap {
					for _, role := range roles {
						// If roleTemplateHash is not set (empty), use the calculated expected revision
						roleTemplateHashToUse := role.RoleTemplateHash
						if roleTemplateHashToUse == "" {
							roleTemplateHashToUse = expectedRoleTemplateHashes[roleName]
						}

						observedRevision := oldRevision
						if role.RoleTemplateHash == "" {
							observedRevision = newRevision
						}
						store.AddRole(
							types.NamespacedName{Namespace: ns, Name: msName},
							sgName,
							roleName,
							role.Name,
							observedRevision,
							roleTemplateHashToUse,
						)
						_ = store.UpdateRoleStatus(
							types.NamespacedName{Namespace: ns, Name: msName},
							sgName,
							roleName,
							role.Name,
							role.Status,
						)
					}
				}
			}

			kubeClient := kubefake.NewSimpleClientset()
			historicalRoles := ms.DeepCopy().Spec.Template.Roles
			for i := range historicalRoles {
				if len(historicalRoles[i].EntryTemplate.Spec.Containers) > 0 {
					historicalRoles[i].EntryTemplate.Spec.Containers[0].Image = "historical-image"
				}
			}
			_, err := utils.CreateControllerRevision(context.Background(), kubeClient, ms, oldRevision, historicalRoles)
			require.NoError(t, err)

			recordTestRevision(t, kubeClient, ms, newRevision)
			// Create controller
			controller := &ModelServingController{
				store:         store,
				kubeClientSet: kubeClient,
			}

			// Call the function
			result := controller.findOutdatedRolesInServingGroups(ms, tt.servingGroups, newRevision)

			// Verify outdated roles map
			// Compare keys first
			assert.Equal(t, len(tt.expectedOutdatedRoleMap), len(result),
				"Outdated roles map should have same number of serving groups for test case: %s", tt.description)

			// Then compare the outdated role names for each serving group using ElementsMatch
			for sgName, expectedRoleNames := range tt.expectedOutdatedRoleMap {
				actualRoleNames, exists := result[sgName]
				assert.True(t, exists, "ServingGroup %s should exist in outdated roles map", sgName)
				assert.ElementsMatch(t, expectedRoleNames, actualRoleNames,
					"Outdated role names for ServingGroup %s should match (order-independent) for test case: %s",
					sgName, tt.description)
			}

			// Verify serving group revision updates
			for sgName, shouldUpdate := range tt.expectServingGroupUpdate {
				if shouldUpdate {
					// Check that revision was updated
					latestRevision, ok := store.GetServingGroupRevision(
						types.NamespacedName{Namespace: ns, Name: msName},
						sgName,
					)
					assert.True(t, ok, "ServingGroup %s revision should be updated", sgName)
					assert.Equal(t, newRevision, latestRevision,
						"ServingGroup %s revision should be updated to %s, but got %s", sgName, newRevision, latestRevision)
				} else {
					// Check that revision was NOT updated
					latestRevision, ok := store.GetServingGroupRevision(
						types.NamespacedName{Namespace: ns, Name: msName},
						sgName,
					)
					assert.True(t, ok, "ServingGroup %s should exist", sgName)
					assert.Equal(t, oldRevision, latestRevision,
						"ServingGroup %s revision should NOT be updated, but got %s", sgName, latestRevision)
				}
			}
		})
	}
}

func TestFindOutdatedRolesInServingGroups_LegacyMissingRoleTemplateHash(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	revision := "same-revision"
	roleName := "prefill"

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      msName,
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     roleName,
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx"}}},
						},
					},
				},
			},
		},
	}

	store := datastore.New()
	nsn := types.NamespacedName{Namespace: ns, Name: msName}
	store.AddServingGroup(nsn, 0, revision)
	store.AddRole(nsn, "test-ms-0", roleName, "prefill-0", revision, "")

	controller := &ModelServingController{store: store}
	result := controller.findOutdatedRolesInServingGroups(ms, []datastore.ServingGroup{{Name: "test-ms-0", Revision: revision, Status: datastore.ServingGroupRunning}}, revision)

	assert.Empty(t, result, "legacy role with missing roleTemplateHash should not be treated as outdated by default")
}

func TestResolveRoleTemplateHashForComparison_FromControllerRevision(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	oldRevision := "old-revision"
	roleName := "prefill"

	oldRole := workloadv1alpha1.Role{
		Name:     roleName,
		Replicas: ptr.To[int32](1),
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:1.25"}}},
		},
	}

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      msName,
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{oldRole},
			},
		},
	}

	kubeClient := kubefake.NewSimpleClientset()
	_, err := utils.CreateControllerRevision(context.TODO(), kubeClient, ms, oldRevision, []workloadv1alpha1.Role{oldRole})
	assert.NoError(t, err)

	controller := &ModelServingController{kubeClientSet: kubeClient}
	hash, ok := controller.resolveRoleTemplateHashForComparison(
		ms,
		datastore.ServingGroup{Name: "test-ms-0", Revision: oldRevision},
		roleName,
		datastore.Role{Name: "prefill-0", RoleTemplateHash: ""},
	)

	assert.True(t, ok)
	expected, err := utils.RoleRevisionHash(ms, roleName)
	require.NoError(t, err)
	assert.Equal(t, expected, hash)
}

func TestResolveRoleTemplateHash_UsesPodRevisionControllerRevision(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	revision := "old-revision"
	roleName := "prefill"

	oldRole := workloadv1alpha1.Role{
		Name:     roleName,
		Replicas: ptr.To[int32](1),
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:1.25"}}},
		},
	}

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: msName},
		Spec: workloadv1alpha1.ModelServingSpec{
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{oldRole}},
		},
	}

	kubeClient := kubefake.NewSimpleClientset()
	_, err := utils.CreateControllerRevision(context.TODO(), kubeClient, ms, revision, []workloadv1alpha1.Role{oldRole})
	assert.NoError(t, err)

	controller := &ModelServingController{kubeClientSet: kubeClient}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns,
		Name:      "test-pod",
		Labels: map[string]string{
			workloadv1alpha1.RevisionLabelKey: revision,
		},
	}}

	hash := controller.resolveRoleTemplateHash(ms, roleName, pod)
	expectedHash, err := utils.RoleRevisionHash(ms, roleName)
	require.NoError(t, err)
	assert.Equal(t, expectedHash, hash)
}

func TestResolveRoleTemplateHash_ReturnsEmptyWhenControllerRevisionNotFound(t *testing.T) {
	ns := "default"
	msName := "test-ms"
	revision := "missing-revision"
	roleName := "prefill"

	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: msName},
	}

	controller := &ModelServingController{kubeClientSet: kubefake.NewSimpleClientset()}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns,
		Name:      "test-pod",
		Labels: map[string]string{
			workloadv1alpha1.RevisionLabelKey: revision,
		},
	}}

	hash := controller.resolveRoleTemplateHash(ms, roleName, pod)
	assert.Equal(t, "", hash)
}

// A group can converge to the new revision while an unchanged Role still uses
// an older snapshot. Both store-only and observed Pod references must survive GC.
func TestStatusGCPreservesUnchangedRoleHistory(t *testing.T) {
	for _, livePods := range []bool{false, true} {
		t.Run(fmt.Sprintf("live-pods=%t", livePods), func(t *testing.T) {
			ctx := context.Background()
			old := createStandardModelServing("mixed-history", 2, 1)
			old.UID = "mixed-ms-uid"
			old.Spec.RolloutStrategy = &workloadv1alpha1.RolloutStrategy{Type: workloadv1alpha1.RoleRollingUpdate}
			old.Spec.Template.Roles = []workloadv1alpha1.Role{
				{Name: "prefill", Replicas: ptr.To[int32](1), EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "v1"}}}}},
				{Name: "decode", Replicas: ptr.To[int32](1), EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "v1"}}}}},
			}
			current := old.DeepCopy()
			current.Generation = 2
			current.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "v2"
			oldRevision, target := utils.ModelServingRevision(old), utils.ModelServingRevision(current)
			current.Status.CurrentRevision, current.Status.UpdateRevision = oldRevision, oldRevision
			kube := kubefake.NewSimpleClientset()
			client := kthenafake.NewSimpleClientset(current)
			c, err := NewModelServingController(kube, client, volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			require.NoError(t, c.modelServingsInformer.GetIndexer().Add(current))
			for _, pair := range []struct {
				ms  *workloadv1alpha1.ModelServing
				rev string
			}{{old, oldRevision}, {current, target}} {
				_, err := utils.CreateControllerRevision(ctx, kube, pair.ms, pair.rev, pair.ms.Spec.Template.Roles)
				require.NoError(t, err)
			}
			key := utils.GetNamespaceName(current)
			for index := 0; index < 2; index++ {
				group := utils.GenerateServingGroupName(current.Name, index)
				c.store.AddServingGroup(key, index, target)
				for _, role := range current.Spec.Template.Roles {
					revision := target
					if role.Name == "decode" {
						revision = oldRevision
					}
					id := utils.GenerateRoleID(role.Name, 0)
					c.store.AddRole(key, group, role.Name, id, revision, utils.CalRoleTemplateHash(role))
					require.NoError(t, c.store.UpdateRoleStatus(key, group, role.Name, id, datastore.RoleRunning))
					if livePods {
						pod := utils.GenerateEntryPod(role, current, group, id, revision, utils.CalRoleTemplateHash(role))
						pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(current, workloadv1alpha1.ModelServingKind)}
						_, err := kube.CoreV1().Pods(current.Namespace).Create(ctx, pod, metav1.CreateOptions{})
						require.NoError(t, err)
					}
				}
				require.NoError(t, c.store.UpdateServingGroupStatus(key, group, datastore.ServingGroupRunning))
			}
			require.NoError(t, c.UpdateModelServingStatus(current, target))
			actual, err := client.WorkloadV1alpha1().ModelServings(current.Namespace).Get(ctx, current.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, target, actual.Status.CurrentRevision)
			require.Equal(t, int32(2), actual.Status.AvailableReplicas)
			historical, err := c.modelServingForRevision(ctx, current, oldRevision)
			require.NoError(t, err, "unchanged decode must remain resolvable after status-driven GC")
			require.Equal(t, "v1", historical.Spec.Template.Roles[1].EntryTemplate.Spec.Containers[0].Image)
		})
	}
}

func TestRoleCreatePersistsTargetBeforePodWrite(t *testing.T) {
	for _, failSnapshot := range []bool{false, true} {
		t.Run(fmt.Sprint(failSnapshot), func(t *testing.T) {
			ctx := context.Background()
			kube := kubefake.NewSimpleClientset()
			c, err := NewModelServingController(kube, kthenafake.NewSimpleClientset(), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
			require.NoError(t, err)
			ms := createStandardModelServing("role-target", 1, 1)
			ms.UID = "role-target-uid"
			revision := utils.ModelServingRevision(ms)
			if failSnapshot {
				kube.PrependReactor("create", "controllerrevisions", func(kubetesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("injected snapshot persistence failure")
				})
			}
			input := ms.DeepCopy()
			err = c.CreatePodsByRole(ctx, ms.Spec.Template.Roles[0], ms, 0, 0, revision, utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0]))
			require.Equal(t, input.Spec, ms.Spec, "Pod rendering must preserve immutable revision inputs")
			if failSnapshot {
				require.ErrorContains(t, err, "injected snapshot persistence failure")
			} else {
				require.NoError(t, err)
				cr, getErr := utils.GetControllerRevision(ctx, kube, ms, revision)
				require.NoError(t, getErr)
				require.NotNil(t, cr)
				original := cr.DeepCopy()
				ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](2)
				require.Equal(t, revision, utils.ModelServingRevision(ms))
				require.NoError(t, c.CreatePodsByRole(ctx, ms.Spec.Template.Roles[0], ms, 1, 0, revision, utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0])))
				cr, getErr = utils.GetControllerRevision(ctx, kube, ms, revision)
				require.NoError(t, getErr)
				require.Equal(t, original, cr, "count-only scale must not rewrite or reject an immutable snapshot")
			}
			snapshotIndex, podIndex := -1, -1
			for index, action := range kube.Actions() {
				if action.GetVerb() != "create" {
					continue
				}
				switch action.GetResource().Resource {
				case "controllerrevisions":
					snapshotIndex = index
				case "pods":
					if podIndex == -1 {
						podIndex = index
					}
				}
			}
			require.NotEqual(t, -1, snapshotIndex)
			if failSnapshot {
				require.Equal(t, -1, podIndex, "failed persistence must prevent every dependent Pod CREATE")
			} else {
				require.Greater(t, podIndex, snapshotIndex)
			}
		})
	}
}

func TestCreatePodsByRoleSyncsRolePluginsBeforePods(t *testing.T) {
	for _, occupied := range []bool{false, true} {
		t.Run(fmt.Sprintf("occupied=%t", occupied), func(t *testing.T) {
			ctx := context.Background()
			c, client, ms := historicalPluginFixture(t)
			ms.Spec.Template.Roles[0].WorkerReplicas = 2
			ms.Spec.Template.Roles[0].WorkerTemplate = &workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "worker"}}}}
			role := ms.Spec.Template.Roles[0]
			if occupied {
				_, err := client.CoreV1().Services(ms.Namespace).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "history-0-infer-0-0", Namespace: ms.Namespace}}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			client.ClearActions()

			err := c.CreatePodsByRole(ctx, role, ms, 0, 0, utils.ModelServingRevision(ms), utils.CalRoleTemplateHash(role))
			serviceCreates, podCreates := 0, 0
			for _, action := range client.Actions() {
				switch {
				case action.Matches("create", "services"):
					require.Zero(t, podCreates, "Role Services must be ensured before any Pod of the Role is created")
					serviceCreates++
				case action.Matches("create", "pods"):
					podCreates++
				case action.Matches("get", "services"):
					require.True(t, occupied, "only a create conflict may bypass the Service lister")
				}
			}
			if occupied {
				require.ErrorContains(t, err, "occupied")
				require.Zero(t, podCreates, "a failed Role sync must block every Pod of the Role")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, serviceCreates, "entry and discovery Services are ensured once per Role, not per Pod")
			require.Equal(t, 3, podCreates)
		})
	}
}

func TestRoleTargetRejectsForeignSnapshotReuseRace(t *testing.T) {
	ctx := context.Background()
	kube := kubefake.NewSimpleClientset()
	c, err := NewModelServingController(kube, kthenafake.NewSimpleClientset(), volcanofake.NewSimpleClientset(), apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	ms := createStandardModelServing("role-race", 1, 1)
	ms.UID = "role-race-uid"
	revision := utils.ModelServingRevision(ms)
	foreign, err := utils.CreateControllerRevision(ctx, kube, ms, revision, ms.Spec.Template.Roles)
	require.NoError(t, err)
	require.NoError(t, kube.AppsV1().ControllerRevisions(ms.Namespace).Delete(ctx, foreign.Name, metav1.DeleteOptions{}))
	foreign.UID = "foreign-snapshot"
	foreign.OwnerReferences[0].UID = "foreign-modelserving"
	replaced := false
	kube.PrependReactor("get", "controllerrevisions", func(action kubetesting.Action) (bool, runtime.Object, error) {
		get := action.(kubetesting.GetAction)
		if get.GetName() != foreign.Name || replaced {
			return false, nil, nil
		}
		if _, err := kube.Tracker().Get(get.GetResource(), ms.Namespace, foreign.Name); err == nil {
			// Persistence has succeeded; replace that API incarnation before
			// the subsequent historical-context read verifies its owner.
			require.NoError(t, kube.Tracker().Delete(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "controllerrevisions"}, ms.Namespace, foreign.Name))
			require.NoError(t, kube.Tracker().Add(foreign))
			replaced = true
		}
		return false, nil, nil
	})
	kube.ClearActions()
	err = c.CreatePodsByRole(ctx, ms.Spec.Template.Roles[0], ms, 0, 0, revision, utils.CalRoleTemplateHash(ms.Spec.Template.Roles[0]))
	require.ErrorContains(t, err, "not controlled")
	require.True(t, replaced, "the race must occur after persistence and before historical-context reuse")
	for _, action := range kube.Actions() {
		require.False(t, action.GetVerb() == "create" && action.GetResource().Resource == "pods", "foreign reuse must not authorize dependent Pods")
	}
	actual, err := kube.AppsV1().ControllerRevisions(ms.Namespace).Get(ctx, foreign.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, foreign, actual)
}

type modelServingSyncTestPlugin struct {
	plugins.BasePlugin
	name   string
	onSync func(ctx context.Context, req *plugins.HookRequest) plugins.HookResult
}

func (p *modelServingSyncTestPlugin) Name() string { return p.name }

func (p *modelServingSyncTestPlugin) OnModelServingSync(ctx context.Context, req *plugins.HookRequest) plugins.HookResult {
	if p.onSync != nil {
		return p.onSync(ctx, req)
	}
	return plugins.HookResult{}
}

func TestSyncModelServingPluginHook(t *testing.T) {
	syncErr := fmt.Errorf("registry init failed")

	tests := []struct {
		name           string
		result         plugins.HookResult
		expectErr      bool
		expectPods     bool
		expectRequeued bool
	}{
		{
			name:       "success continues reconcile without requeue",
			result:     plugins.HookResult{},
			expectPods: true,
		},
		{
			name:           "success with RequeueAfter continues reconcile and requeues",
			result:         plugins.HookResult{RequeueAfter: 20 * time.Millisecond},
			expectPods:     true,
			expectRequeued: true,
		},
		{
			name:       "blocking error aborts reconcile before creating pods",
			result:     plugins.HookResult{Err: syncErr, Continue: false},
			expectErr:  true,
			expectPods: false,
		},
		{
			name:           "continuable error logs and continues reconcile with requeue",
			result:         plugins.HookResult{Err: syncErr, Continue: true, RequeueAfter: 20 * time.Millisecond},
			expectErr:      false,
			expectPods:     true,
			expectRequeued: true,
		},
		{
			name:           "continuable error without RequeueAfter continues reconcile without requeue",
			result:         plugins.HookResult{Err: syncErr, Continue: true},
			expectErr:      false,
			expectPods:     true,
			expectRequeued: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			kthenaClient := kthenafake.NewSimpleClientset()
			volcanoClient := volcanofake.NewSimpleClientset()
			apiextClient := apiextfake.NewSimpleClientset()

			controller, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
			require.NoError(t, err)
			t.Cleanup(controller.workqueue.ShutDown)

			var called bool
			var podsAtHook int
			registry := plugins.NewRegistry()
			registry.Register("sync-hook", func(spec workloadv1alpha1.PluginSpec) (plugins.Plugin, error) {
				return &modelServingSyncTestPlugin{
					name: spec.Name,
					onSync: func(ctx context.Context, req *plugins.HookRequest) plugins.HookResult {
						called = true
						require.NotNil(t, req.ModelServing)
						require.NotNil(t, req.KubeClient)
						require.NotNil(t, req.ServiceLister)
						pods, listErr := req.KubeClient.CoreV1().Pods(req.ModelServing.Namespace).List(ctx, metav1.ListOptions{})
						require.NoError(t, listErr)
						podsAtHook = len(pods.Items)
						return tt.result
					},
				}, nil
			})
			controller.pluginsRegistry = registry

			ms := createStandardModelServing("sync-hook-ms", 1, 1)
			ms.UID = types.UID("sync-hook-ms-uid")
			ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{
				{Name: "sync-hook", Type: workloadv1alpha1.PluginTypeBuiltIn},
			}
			_, err = kthenaClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Create(context.Background(), ms, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, controller.modelServingsInformer.GetIndexer().Add(ms))

			err = controller.syncModelServing(context.Background(), ms.Namespace+"/"+ms.Name)
			require.True(t, called, "OnModelServingSync must be invoked")
			assert.Equal(t, 0, podsAtHook, "OnModelServingSync must run before ServingGroups and Roles create pods")

			if tt.expectErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, syncErr)
			} else {
				require.NoError(t, err)
			}

			pods, err := kubeClient.CoreV1().Pods(ms.Namespace).List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			if tt.expectPods {
				assert.NotEmpty(t, pods.Items)
			} else {
				assert.Empty(t, pods.Items)
			}

			if tt.expectRequeued {
				require.Eventually(t, func() bool {
					return controller.workqueue.Len() > 0
				}, time.Second, 5*time.Millisecond, "expected ModelServing to be requeued")
				key, _ := controller.workqueue.Get()
				assert.Equal(t, ms.Namespace+"/"+ms.Name, key)
				controller.workqueue.Done(key)
			} else {
				assert.Never(t, func() bool {
					return controller.workqueue.Len() > 0
				}, 60*time.Millisecond, 10*time.Millisecond, "did not expect ModelServing to be requeued")
			}
		})
	}
}

func TestModelServingLevelServiceListerAndEventFilter(t *testing.T) {
	const (
		pluginName = "service-lister-test-plugin"
		msSvcName  = "svc-lister-ms-service"
	)

	ms := createStandardModelServing("svc-lister-ms", 1, 1)
	ms.UID = types.UID("svc-lister-ms-uid")
	ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{
		{Name: pluginName, Type: workloadv1alpha1.PluginTypeBuiltIn},
	}

	h := newTestController(t, ms)

	expectedReq, err := labels.NewRequirement(workloadv1alpha1.ModelServingNameLabelKey, selection.Exists, nil)
	require.NoError(t, err)
	var serviceListSelectors []string
	for _, action := range h.kubeClient.Actions() {
		listAction, ok := action.(kubetesting.ListAction)
		if !ok || listAction.GetResource().Resource != "services" {
			continue
		}
		serviceListSelectors = append(serviceListSelectors, listAction.GetListRestrictions().Labels.String())
	}
	require.NotEmpty(t, serviceListSelectors, "services informer must list services on startup")
	assert.Contains(t, serviceListSelectors, expectedReq.String(), "services informer must filter by ModelServingNameLabelKey")

	var (
		mu       sync.Mutex
		observed bool
	)
	registry := plugins.NewRegistry()
	registry.Register(pluginName, func(spec workloadv1alpha1.PluginSpec) (plugins.Plugin, error) {
		return &modelServingSyncTestPlugin{
			name: spec.Name,
			onSync: func(_ context.Context, req *plugins.HookRequest) plugins.HookResult {
				if req.ServiceLister != nil {
					svc, getErr := req.ServiceLister.Services(req.ModelServing.Namespace).Get(msSvcName)
					mu.Lock()
					observed = getErr == nil && svc != nil && svc.Name == msSvcName
					mu.Unlock()
				}
				return plugins.HookResult{}
			},
		}, nil
	})
	h.controller.pluginsRegistry = registry

	ownerRef := metav1.OwnerReference{
		APIVersion: workloadv1alpha1.SchemeGroupVersion.String(),
		Kind:       workloadv1alpha1.ModelServingKind.Kind,
		Name:       ms.Name,
		UID:        ms.UID,
		Controller: ptr.To(true),
	}

	// Create a ModelServing-level Service without GroupNameLabelKey.
	msSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      msSvcName,
			Namespace: ms.Namespace,
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "http", Port: 8000}},
		},
	}
	_, err = h.kubeClient.CoreV1().Services(ms.Namespace).Create(h.ctx, msSvc, metav1.CreateOptions{})
	require.NoError(t, err)

	// Verify servicesLister caches the ModelServing-level Service despite missing group-name.
	require.Eventually(t, func() bool {
		svc, getErr := h.controller.servicesLister.Services(ms.Namespace).Get(msSvcName)
		return getErr == nil && svc != nil && svc.Name == msSvcName
	}, 5*time.Second, 10*time.Millisecond, "servicesLister must cache ModelServing-level Services")

	drainWorkqueue(t, h.controller.workqueue)

	// Verify OnModelServingSync receives the ModelServing-level Service through req.ServiceLister.
	require.NoError(t, h.controller.syncModelServing(h.ctx, namespacedKey(ms.Namespace, ms.Name)))
	mu.Lock()
	gotObserved := observed
	mu.Unlock()
	assert.True(t, gotObserved, "OnModelServingSync should see ModelServing-level Service via ServiceLister")

	require.Eventually(t, func() bool {
		_, getErr := h.controller.podsLister.Pods(ms.Namespace).Get(fmt.Sprintf("%s-0-prefill-0-0", ms.Name))
		return getErr == nil
	}, 5*time.Second, 10*time.Millisecond)
	drainWorkqueue(t, h.controller.workqueue)

	// Updating and deleting the ModelServing-level Service (without group-name) must NOT enqueue ModelServing.
	updatedSvc := msSvc.DeepCopy()
	updatedSvc.Annotations = map[string]string{"updated": "true"}
	_, err = h.kubeClient.CoreV1().Services(ms.Namespace).Update(h.ctx, updatedSvc, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, h.kubeClient.CoreV1().Services(ms.Namespace).Delete(h.ctx, msSvcName, metav1.DeleteOptions{}))

	require.Eventually(t, func() bool {
		_, getErr := h.controller.servicesLister.Services(ms.Namespace).Get(msSvcName)
		return getErr != nil
	}, 5*time.Second, 10*time.Millisecond, "deleted ModelServing-level Service should be removed from cache")

	assert.Never(t, func() bool {
		return h.controller.workqueue.Len() > 0
	}, 100*time.Millisecond, 10*time.Millisecond, "ModelServing-level Service update/delete must not enqueue ModelServing")

	// Deleting a group-scoped Service (with group-name) must still enqueue ModelServing.
	groupSvcName := fmt.Sprintf("%s-0-prefill-0", ms.Name)
	groupSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      groupSvcName,
			Namespace: ms.Namespace,
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        fmt.Sprintf("%s-0", ms.Name),
				workloadv1alpha1.RoleLabelKey:             "prefill",
				workloadv1alpha1.RoleIDKey:                "prefill-0",
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
	}
	_, err = h.kubeClient.CoreV1().Services(ms.Namespace).Create(h.ctx, groupSvc, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, getErr := h.controller.servicesLister.Services(ms.Namespace).Get(groupSvcName)
		return getErr == nil
	}, 5*time.Second, 10*time.Millisecond)
	drainWorkqueue(t, h.controller.workqueue)

	require.NoError(t, h.kubeClient.CoreV1().Services(ms.Namespace).Delete(h.ctx, groupSvcName, metav1.DeleteOptions{}))
	h.expectQueuedKey(namespacedKey(ms.Namespace, ms.Name))
}

func zeroReplicaModelServing(name string) *workloadv1alpha1.ModelServing {
	return &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID(name + "-uid")},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas: ptr.To[int32](1),
			Template: workloadv1alpha1.ServingGroup{Roles: []workloadv1alpha1.Role{{
				Name:     "inference",
				Replicas: ptr.To[int32](0),
				EntryTemplate: workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "server", Image: "nginx"}},
				}},
			}}},
		},
	}
}

func TestCheckServingGroupReadyZeroReplicaRole(t *testing.T) {
	ms := zeroReplicaModelServing("zero-role")
	c := newRevisionTestController(t, ms)
	key, group, revision := utils.GetNamespaceName(ms), ms.Name+"-0", utils.ModelServingRevision(ms)
	c.store.AddServingGroup(key, 0, revision)

	ready, err := c.checkServingGroupReady(ms, group)
	require.NoError(t, err)
	require.False(t, ready, "a group with zero serving replicas must not be ready")
}

func TestSyncModelServingZeroReplicaRoleNotAvailable(t *testing.T) {
	ms := zeroReplicaModelServing("zero-serving")
	// Previously Running with no Pods: the state reported in #2193.
	ms.Status.Replicas, ms.Status.AvailableReplicas = 1, 1
	c := newRevisionTestController(t, ms)
	c.initialSync.Store(true)
	key, group, revision := utils.GetNamespaceName(ms), ms.Name+"-0", utils.ModelServingRevision(ms)
	c.store.AddServingGroup(key, 0, revision)
	require.NoError(t, c.store.UpdateServingGroupStatus(key, group, datastore.ServingGroupRunning))

	require.NoError(t, c.syncModelServing(context.Background(), ms.Namespace+"/"+ms.Name))

	actual, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(ms.Namespace).Get(context.Background(), ms.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Zero(t, actual.Status.AvailableReplicas, "no serving pods must not count as available")
	require.NotEqual(t, datastore.ServingGroupRunning, c.store.GetServingGroupStatus(key, group))
}

func newPodLabelTestFixture(t *testing.T, msName, roleName string, workerReplicas int32, entryLabels, workerLabels map[string]string) (*ModelServingController, *kubefake.Clientset, *workloadv1alpha1.ModelServing, string, string) {
	t.Helper()

	role := workloadv1alpha1.Role{
		Name:           roleName,
		Replicas:       ptr.To[int32](1),
		WorkerReplicas: workerReplicas,
		EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Metadata: &workloadv1alpha1.Metadata{Labels: entryLabels},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main", Image: "vllm:v1"}},
			},
		},
	}
	if workerReplicas > 0 {
		role.WorkerTemplate = &workloadv1alpha1.PodTemplateSpec{
			Metadata: &workloadv1alpha1.Metadata{Labels: workerLabels},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "worker", Image: "vllm:v1"}},
			},
		}
	}
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      msName,
			UID:       types.UID(msName + "-uid"),
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			Replicas:       ptr.To[int32](1),
			RecoveryPolicy: workloadv1alpha1.RoleRecreate,
			RolloutStrategy: &workloadv1alpha1.RolloutStrategy{
				Type:         workloadv1alpha1.RoleRollingUpdate,
				UpdateMethod: workloadv1alpha1.InPlaceUpdateMethod,
			},
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{role},
			},
		},
	}

	kubeClient := kubefake.NewSimpleClientset()
	kthenaClient := kthenafake.NewSimpleClientset(ms.DeepCopy())
	volcanoClient := volcanofake.NewSimpleClientset()
	apiextClient := apiextfake.NewSimpleClientset()

	c, err := NewModelServingController(kubeClient, kthenaClient, volcanoClient, apiextClient)
	require.NoError(t, err)
	t.Cleanup(c.workqueue.ShutDown)
	require.NoError(t, c.modelServingsInformer.GetIndexer().Add(ms))

	rev := utils.ModelServingRevision(ms)
	roleHash, err := utils.RoleRevisionHash(ms, roleName)
	require.NoError(t, err)
	return c, kubeClient, ms, rev, roleHash
}

func countPodPatchActions(kubeClient *kubefake.Clientset) []kubetesting.PatchAction {
	var patches []kubetesting.PatchAction
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "patch" && action.GetResource().Resource == "pods" {
			if pa, ok := action.(kubetesting.PatchAction); ok {
				patches = append(patches, pa)
			}
		}
	}
	return patches
}

func TestUpdatePodRestoresDriftedIdentityAndTemplateLabels(t *testing.T) {
	c, kubeClient, ms, rev, roleHash := newPodLabelTestFixture(
		t,
		"my-ms",
		"prefill-node",
		0,
		map[string]string{"app": "kthena", "tier": "inference"},
		nil,
	)
	role := ms.Spec.Template.Roles[0]
	pod := utils.GenerateEntryPod(role, ms, "my-ms-0", "prefill-node-0", rev, roleHash)
	pod.UID = types.UID("pod-uid-1")
	pod.ResourceVersion = "10"
	pod.Labels["sidecar.istio.io/inject"] = "true"
	pod.Status.Phase = corev1.PodRunning

	_, err := kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(pod.DeepCopy()))

	// Normal kubelet status update with unchanged valid labels makes zero API calls.
	kubeClient.ClearActions()
	statusUpdate := pod.DeepCopy()
	statusUpdate.ResourceVersion = "11"
	statusUpdate.Status.PodIP = "10.0.0.1"
	require.NoError(t, c.podsInformer.GetIndexer().Update(statusUpdate.DeepCopy()))
	c.updatePod(pod.DeepCopy(), statusUpdate.DeepCopy())
	assert.Empty(t, kubeClient.Actions(), "normal status updates must not trigger API calls")

	// Mutate/delete identity and template labels while keeping unrelated sidecar label.
	drifted := statusUpdate.DeepCopy()
	drifted.ResourceVersion = "12"
	delete(drifted.Labels, workloadv1alpha1.ModelServingNameLabelKey)
	drifted.Labels[workloadv1alpha1.RoleLabelKey] = "wrong-role"
	drifted.Labels[workloadv1alpha1.RoleIDKey] = "wrong-role-9"
	delete(drifted.Labels, workloadv1alpha1.EntryLabelKey)
	drifted.Labels["tier"] = "corrupted"
	_, err = kubeClient.CoreV1().Pods(ms.Namespace).Update(context.Background(), drifted.DeepCopy(), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Update(drifted.DeepCopy()))

	kubeClient.ClearActions()
	c.updatePod(statusUpdate.DeepCopy(), drifted.DeepCopy())

	patches := countPodPatchActions(kubeClient)
	require.Len(t, patches, 1)

	repaired, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, ms.Name, repaired.Labels[workloadv1alpha1.ModelServingNameLabelKey])
	assert.Equal(t, "my-ms-0", repaired.Labels[workloadv1alpha1.GroupNameLabelKey])
	assert.Equal(t, "prefill-node", repaired.Labels[workloadv1alpha1.RoleLabelKey])
	assert.Equal(t, "prefill-node-0", repaired.Labels[workloadv1alpha1.RoleIDKey])
	assert.Equal(t, utils.Entry, repaired.Labels[workloadv1alpha1.EntryLabelKey])
	assert.Equal(t, "inference", repaired.Labels["tier"])
	assert.Equal(t, "kthena", repaired.Labels["app"])
	assert.Equal(t, "true", repaired.Labels["sidecar.istio.io/inject"], "unrelated user/sidecar labels must be preserved")

	// Second updatePod with the repaired Pod must issue 0 patches (no infinite loop).
	require.NoError(t, c.podsInformer.GetIndexer().Update(repaired.DeepCopy()))
	kubeClient.ClearActions()
	c.updatePod(drifted.DeepCopy(), repaired.DeepCopy())
	assert.Empty(t, countPodPatchActions(kubeClient))
}

func TestUpdatePodRemovesBogusEntryLabelFromWorkerPod(t *testing.T) {
	c, kubeClient, ms, rev, roleHash := newPodLabelTestFixture(
		t,
		"ms-worker",
		"decode",
		1,
		map[string]string{"kind": "entry"},
		map[string]string{"kind": "worker"},
	)
	role := ms.Spec.Template.Roles[0]
	worker := utils.GenerateWorkerPod(role, ms, "ms-worker-0", "decode-0", 1, rev, roleHash)
	worker.UID = types.UID("worker-uid-1")
	worker.ResourceVersion = "5"

	_, err := kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), worker.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)

	drifted := worker.DeepCopy()
	drifted.ResourceVersion = "6"
	drifted.Labels[workloadv1alpha1.EntryLabelKey] = utils.Entry
	_, err = kubeClient.CoreV1().Pods(ms.Namespace).Update(context.Background(), drifted.DeepCopy(), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(drifted.DeepCopy()))

	kubeClient.ClearActions()
	c.updatePod(worker.DeepCopy(), drifted.DeepCopy())

	patches := countPodPatchActions(kubeClient)
	require.Len(t, patches, 1)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(patches[0].GetPatch(), &payload))
	metaMap := payload["metadata"].(map[string]any)
	labelsMap := metaMap["labels"].(map[string]any)
	val, exists := labelsMap[workloadv1alpha1.EntryLabelKey]
	require.True(t, exists, "patch must explicitly clear spurious entry label")
	assert.Nil(t, val, "StrategicMergePatch must encode removed label as JSON null")

	repaired, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), worker.Name, metav1.GetOptions{})
	require.NoError(t, err)
	_, hasEntry := repaired.Labels[workloadv1alpha1.EntryLabelKey]
	assert.False(t, hasEntry)
}

func TestUpdatePodMutatedGroupNameCleansStaleStoreAndRestores(t *testing.T) {
	c, kubeClient, ms, rev, roleHash := newPodLabelTestFixture(t, "ms-group", "prefill", 0, nil, nil)
	role := ms.Spec.Template.Roles[0]
	pod := utils.GenerateEntryPod(role, ms, "ms-group-0", "prefill-0", rev, roleHash)
	pod.UID = types.UID("pod-uid-group")
	pod.ResourceVersion = "1"
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}

	// Simulate the pod briefly tracked under wrong group "ms-group-1".
	c.store.AddServingGroup(utils.GetNamespaceName(ms), 0, rev)
	c.store.AddRunningPodToServingGroup(utils.GetNamespaceName(ms), "ms-group-1", pod.Name, rev, roleHash, "prefill", "prefill-0")

	oldWrong := pod.DeepCopy()
	oldWrong.Labels[workloadv1alpha1.GroupNameLabelKey] = "ms-group-1"
	newWrong := oldWrong.DeepCopy()
	newWrong.ResourceVersion = "2"
	newWrong.Labels[workloadv1alpha1.GroupNameLabelKey] = "ms-group-99"

	_, err := kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), newWrong.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(newWrong.DeepCopy()))

	c.updatePod(oldWrong, newWrong)

	runningInWrong, err := c.store.GetRunningPodNumByServingGroup(utils.GetNamespaceName(ms), "ms-group-1")
	require.NoError(t, err)
	assert.Equal(t, 0, runningInWrong, "stale runningPod entry in wrong group must be cleaned up")

	repaired, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "ms-group-0", repaired.Labels[workloadv1alpha1.GroupNameLabelKey])
}

func TestDeletePodSelectorExitRestoresLabelsWithConflictRetry(t *testing.T) {
	c, kubeClient, ms, rev, roleHash := newPodLabelTestFixture(t, "ms-exit", "prefill", 0, map[string]string{"app": "vllm"}, nil)
	role := ms.Spec.Template.Roles[0]
	pod := utils.GenerateEntryPod(role, ms, "ms-exit-0", "prefill-0", rev, roleHash)
	pod.UID = types.UID("pod-uid-exit")
	pod.ResourceVersion = "20"

	c.store.AddServingGroup(utils.GetNamespaceName(ms), 0, rev)
	c.store.AddRunningPodToServingGroup(utils.GetNamespaceName(ms), "ms-exit-0", pod.Name, rev, roleHash, "prefill", "prefill-0")

	// Live Pod in API server had GroupNameLabelKey stripped (selector-exit).
	liveStripped := pod.DeepCopy()
	delete(liveStripped.Labels, workloadv1alpha1.GroupNameLabelKey)
	_, err := kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), liveStripped.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)

	// Simulate one concurrent kubelet status conflict on the first Patch attempt.
	patchAttempts := 0
	kubeClient.PrependReactor("patch", "pods", func(action kubetesting.Action) (bool, runtime.Object, error) {
		patchAttempts++
		if patchAttempts == 1 {
			return true, nil, apierrors.NewConflict(corev1.Resource("pods"), pod.Name, fmt.Errorf("resourceVersion changed"))
		}
		return false, nil, nil
	})

	// Deliver via DeletedFinalStateUnknown tombstone as watch reconnects can emit.
	tombstone := cache.DeletedFinalStateUnknown{Key: ms.Namespace + "/" + pod.Name, Obj: liveStripped.DeepCopy()}
	c.deletePod(tombstone)

	assert.Equal(t, 2, patchAttempts, "selector-exit recovery must retry on Conflict")
	running, err := c.store.GetRunningPodNumByServingGroup(utils.GetNamespaceName(ms), "ms-exit-0")
	require.NoError(t, err)
	assert.Equal(t, 1, running, "live pod must remain in store on selector-exit")

	repaired, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "ms-exit-0", repaired.Labels[workloadv1alpha1.GroupNameLabelKey])
	assert.Equal(t, "vllm", repaired.Labels["app"])
}

func TestDeletePodGenuinelyDeletedWithStrippedLabelsCleansStore(t *testing.T) {
	c, kubeClient, ms, rev, roleHash := newPodLabelTestFixture(t, "ms-del", "prefill", 0, nil, nil)
	role := ms.Spec.Template.Roles[0]
	pod := utils.GenerateEntryPod(role, ms, "ms-del-0", "prefill-0", rev, roleHash)
	pod.UID = types.UID("pod-uid-del")

	c.store.AddServingGroup(utils.GetNamespaceName(ms), 0, rev)
	c.store.AddRole(utils.GetNamespaceName(ms), "ms-del-0", "prefill", "prefill-0", rev, roleHash)
	c.store.AddRunningPodToServingGroup(utils.GetNamespaceName(ms), "ms-del-0", pod.Name, rev, roleHash, "prefill", "prefill-0")

	// Pod was stripped of GroupNameLabelKey/ModelServingNameLabelKey and genuinely deleted (not in kubeClient).
	stripped := pod.DeepCopy()
	delete(stripped.Labels, workloadv1alpha1.GroupNameLabelKey)
	delete(stripped.Labels, workloadv1alpha1.ModelServingNameLabelKey)
	delete(stripped.Labels, workloadv1alpha1.RoleLabelKey)

	c.deletePod(stripped)

	running, err := c.store.GetRunningPodNumByServingGroup(utils.GetNamespaceName(ms), "ms-del-0")
	require.NoError(t, err)
	assert.Equal(t, 0, running, "genuinely deleted pod with stripped labels must still be removed from store")
	assert.Equal(t, datastore.RoleNotFound, c.store.GetRoleStatus(utils.GetNamespaceName(ms), "ms-del-0", "prefill", "prefill-0"))
	assert.Empty(t, countPodPatchActions(kubeClient))
}

func TestUpdatePodHistoricalRevisionAndInPlaceInProgressPreserved(t *testing.T) {
	c, kubeClient, ms, oldRev, oldRoleHash := newPodLabelTestFixture(
		t,
		"ms-hist",
		"prefill",
		0,
		map[string]string{"tpl": "old-v1"},
		nil,
	)
	// Persist old revision ControllerRevision.
	oldData, err := utils.BuildRevisionData(ms)
	require.NoError(t, err)
	_, _, err = utils.RecordModelServingRevision(context.Background(), kubeClient, ms, oldData)
	require.NoError(t, err)

	// Advance ModelServing spec to v2 in lister.
	msV2 := ms.DeepCopy()
	msV2.Generation = 2
	msV2.Spec.Template.Roles[0].EntryTemplate.Metadata.Labels["tpl"] = "new-v2"
	msV2.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "vllm:v2"
	require.NoError(t, c.modelServingsInformer.GetIndexer().Update(msV2))
	newRev := utils.ModelServingRevision(msV2)
	require.NotEqual(t, oldRev, newRev)

	// Pod is on oldRev with an in-place update InProgress toward newRev.
	oldPod := utils.GenerateEntryPod(ms.Spec.Template.Roles[0], ms, "ms-hist-0", "prefill-0", oldRev, oldRoleHash)
	oldPod.UID = types.UID("pod-uid-hist")
	oldPod.ResourceVersion = "30"
	stateRaw, err := json.Marshal(inplace.State{
		Revision:  newRev,
		StartedAt: metav1.Now(),
		Done:      false,
	})
	require.NoError(t, err)
	oldPod.Annotations = map[string]string{
		workloadv1alpha1.InPlaceUpdateStateAnnotationKey: string(stateRaw),
	}

	drifted := oldPod.DeepCopy()
	drifted.ResourceVersion = "31"
	drifted.Labels["tpl"] = "tampered"
	delete(drifted.Labels, workloadv1alpha1.EntryLabelKey)

	_, err = kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), drifted.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(drifted.DeepCopy()))

	c.updatePod(oldPod, drifted)

	repaired, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), oldPod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, oldRev, repaired.Labels[workloadv1alpha1.RevisionLabelKey], "in-progress pod must keep source revision")
	assert.Equal(t, oldRoleHash, repaired.Labels[workloadv1alpha1.RoleTemplateHashLabelKey])
	assert.Equal(t, "old-v1", repaired.Labels["tpl"], "must restore historical ControllerRevision template label, not v2")
	assert.Equal(t, utils.Entry, repaired.Labels[workloadv1alpha1.EntryLabelKey])
}

func TestUpdatePodTerminatingDoesNotPatch(t *testing.T) {
	c, kubeClient, ms, rev, roleHash := newPodLabelTestFixture(t, "ms-term", "prefill", 0, nil, nil)
	role := ms.Spec.Template.Roles[0]
	pod := utils.GenerateEntryPod(role, ms, "ms-term-0", "prefill-0", rev, roleHash)
	pod.UID = types.UID("pod-uid-term")
	pod.ResourceVersion = "40"
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	delete(pod.Labels, workloadv1alpha1.EntryLabelKey)

	_, err := kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), pod.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(pod.DeepCopy()))

	kubeClient.ClearActions()
	c.updatePod(nil, pod.DeepCopy())
	assert.Empty(t, countPodPatchActions(kubeClient))
}

func TestUpdatePodLWSLabelsPluginDriftAndFastPath(t *testing.T) {
	c, kubeClient, ms, _, _ := newPodLabelTestFixture(t, "lws-sample", "prefill", 1, map[string]string{"app": "lws-app"}, map[string]string{"role": "worker"})
	ms = ms.DeepCopy()
	ms.OwnerReferences = []metav1.OwnerReference{
		{Kind: "LeaderWorkerSet", Name: "lws-sample"},
	}
	ms.Spec.Plugins = []workloadv1alpha1.PluginSpec{
		{Name: plugins.LWSLabelsPluginName, Type: workloadv1alpha1.PluginTypeBuiltIn},
	}
	require.NoError(t, c.modelServingsInformer.GetIndexer().Update(ms))

	rev := utils.ModelServingRevision(ms)
	roleHash, err := utils.RoleRevisionHash(ms, "prefill")
	require.NoError(t, err)
	role := ms.Spec.Template.Roles[0]

	entryPod := utils.GenerateEntryPod(role, ms, "lws-sample-0", "prefill-0", rev, roleHash)
	entryPod.UID = types.UID("lws-entry-uid")
	entryPod.ResourceVersion = "1"
	entryPod.Labels["custom-sidecar"] = "keep"
	expectedEntryLWS, err := plugins.ExpectedLWSLabels(ms, "lws-sample-0", entryPod.Name, entryPod.Namespace, true)
	require.NoError(t, err)
	require.NotEmpty(t, expectedEntryLWS)
	maps.Copy(entryPod.Labels, expectedEntryLWS)

	_, err = kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), entryPod.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(entryPod.DeepCopy()))

	// 1. Clean Pod with LWS labels causes 0 API calls and 0 patches on status updates.
	kubeClient.ClearActions()
	cleanStatus := entryPod.DeepCopy()
	cleanStatus.ResourceVersion = "2"
	cleanStatus.Status.PodIP = "10.0.0.2"
	require.NoError(t, c.podsInformer.GetIndexer().Update(cleanStatus.DeepCopy()))
	c.updatePod(entryPod.DeepCopy(), cleanStatus.DeepCopy())
	assert.Empty(t, kubeClient.Actions(), "clean LWS pod status update must trigger zero API calls")

	// 2. Drifted/deleted LWS labels are detected and patched back without disturbing user labels.
	driftedEntry := cleanStatus.DeepCopy()
	driftedEntry.ResourceVersion = "3"
	delete(driftedEntry.Labels, lwsv1.SetNameLabelKey)
	driftedEntry.Labels[lwsv1.WorkerIndexLabelKey] = "9"
	driftedEntry.Labels[lwsv1.GroupUniqueHashLabelKey] = "bad-hash"
	_, err = kubeClient.CoreV1().Pods(ms.Namespace).Update(context.Background(), driftedEntry.DeepCopy(), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Update(driftedEntry.DeepCopy()))

	kubeClient.ClearActions()
	c.updatePod(cleanStatus.DeepCopy(), driftedEntry.DeepCopy())
	require.Len(t, countPodPatchActions(kubeClient), 1)

	repairedEntry, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), entryPod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	for k, want := range expectedEntryLWS {
		assert.Equal(t, want, repairedEntry.Labels[k], "LWS label %s must be restored", k)
	}
	assert.Equal(t, "keep", repairedEntry.Labels["custom-sidecar"])

	kubeClient.ClearActions()
	c.updatePod(driftedEntry.DeepCopy(), repairedEntry.DeepCopy())
	assert.Empty(t, countPodPatchActions(kubeClient))

	// 3. Already-drifted LWS label on status update (oldPod.Labels == newPod.Labels) must NOT be bypassed by fast path.
	workerPod := utils.GenerateWorkerPod(role, ms, "lws-sample-0", "prefill-0", 1, rev, roleHash)
	workerPod.UID = types.UID("lws-worker-uid")
	workerPod.ResourceVersion = "10"
	expectedWorkerLWS, err := plugins.ExpectedLWSLabels(ms, "lws-sample-0", workerPod.Name, workerPod.Namespace, false)
	require.NoError(t, err)
	maps.Copy(workerPod.Labels, expectedWorkerLWS)
	workerPod.Labels[lwsv1.WorkerIndexLabelKey] = "99"

	_, err = kubeClient.CoreV1().Pods(ms.Namespace).Create(context.Background(), workerPod.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.podsInformer.GetIndexer().Add(workerPod.DeepCopy()))

	workerStatus := workerPod.DeepCopy()
	workerStatus.ResourceVersion = "11"
	workerStatus.Status.PodIP = "10.0.0.3"
	require.NoError(t, c.podsInformer.GetIndexer().Update(workerStatus.DeepCopy()))

	kubeClient.ClearActions()
	c.updatePod(workerPod.DeepCopy(), workerStatus.DeepCopy())
	require.Len(t, countPodPatchActions(kubeClient), 1)

	repairedWorker, err := kubeClient.CoreV1().Pods(ms.Namespace).Get(context.Background(), workerPod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "1", repairedWorker.Labels[lwsv1.WorkerIndexLabelKey])
	assert.Equal(t, expectedWorkerLWS[lwsv1.GroupUniqueHashLabelKey], repairedWorker.Labels[lwsv1.GroupUniqueHashLabelKey])
}
