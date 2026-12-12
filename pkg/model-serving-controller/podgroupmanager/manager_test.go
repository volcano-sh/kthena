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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testhelper "github.com/volcano-sh/kthena/pkg/model-serving-controller/utils/test"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	volcanofake "volcano.sh/apis/pkg/client/clientset/versioned/fake"
	volcanoschedulerlister "volcano.sh/apis/pkg/client/listers/scheduling/v1beta1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// client-go v0.35 enables the WatchListClient feature by default, and an informer only falls back to
// list and watch when its client implements IsWatchListSemanticsUnSupported. The volcano.sh/apis fake
// clientset was generated before client-gen added that method, so its informers never sync.
// Remove this once volcano.sh/apis ships a fake clientset generated with client-gen v0.35 or later.
func TestMain(m *testing.M) {
	os.Setenv("KUBE_FEATURE_WatchListClient", "false")
	os.Exit(m.Run())
}

func TestCalculateRequirements(t *testing.T) {
	// Helper function to create a pod template
	createPodTemplate := func(name, cpu, memory string) *workloadv1alpha1.PodTemplateSpec {
		return &workloadv1alpha1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  name,
						Image: "test-image",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse(cpu),
								corev1.ResourceMemory: resource.MustParse(memory),
							},
						},
					},
				},
			},
		}
	}

	// Helper function to create a basic ModelServing object
	createBasicModelServing := func() *workloadv1alpha1.ModelServing {
		return &workloadv1alpha1.ModelServing{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-model",
				Namespace: "default",
			},
			Spec: workloadv1alpha1.ModelServingSpec{
				Template: workloadv1alpha1.ServingGroup{
					Roles: []workloadv1alpha1.Role{
						{
							Name:           "prefill",
							Replicas:       ptr.To[int32](2),
							WorkerReplicas: 3,
							EntryTemplate:  *createPodTemplate("prefill-entry", "1", "2Gi"),
							WorkerTemplate: createPodTemplate("prefill-worker", "2", "4Gi"),
						},
						{
							Name:           "decode",
							Replicas:       ptr.To[int32](1),
							WorkerReplicas: 2,
							EntryTemplate:  *createPodTemplate("decode-entry", "1", "1Gi"),
							WorkerTemplate: createPodTemplate("decode-worker", "1", "2Gi"),
						},
					},
					GangPolicy: &workloadv1alpha1.GangPolicy{},
				},
			},
		}
	}

	t.Run("basic calculation", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		volcanofake := volcanofake.NewSimpleClientset()
		manager := NewManager(nil, volcanofake, apiextfake, nil)
		ms := createBasicModelServing()
		manager.hasPodGroupCRD.Store(true)
		manager.hasSubGroupPolicy.Store(true)

		minMember, minRoleMember, _ := manager.calculateRequirements(ms)

		// For 2 prefill roles (each with 1 entry + 3 workers) and 1 decode role (1 entry + 2 workers)
		// Total pods = (1+3)*2 + (1+2)*1 = 8 + 3 = 11
		assert.Equal(t, 11, minMember)

		// Check task members
		expectedRoleMembers := map[string]int32{
			"prefill": 4, // 1 entry + 3 workers
			"decode":  3, // 1 entry + 2 workers
		}
		assert.Equal(t, expectedRoleMembers, minRoleMember)

		manager.hasSubGroupPolicy.Store(false)
		_, _, minResources := manager.calculateRequirements(ms)

		// Check resources
		// Prefill roles: 2*(1cpu+2Gi) + 2*3*(2cpu+4Gi) = 2cpu+4Gi + 12cpu+24Gi = 14cpu+28Gi
		// Decode roles: 1*(1cpu+1Gi) + 1*2*(1cpu+2Gi) = 1cpu+1Gi + 2cpu+4Gi = 3cpu+5Gi
		// Total: 17cpu + 33Gi
		expectedCPU := resource.MustParse("17")
		expectedMemory := resource.MustParse("33Gi")

		assert.True(t, expectedCPU.Equal(minResources[corev1.ResourceCPU]),
			"Expected CPU %v, got %v", expectedCPU, minResources[corev1.ResourceCPU])
		assert.True(t, expectedMemory.Equal(minResources[corev1.ResourceMemory]),
			"Expected Memory %v, got %v", expectedMemory, minResources[corev1.ResourceMemory])
	})

	t.Run("with MinRoleReplicas constraint", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		volcanofake := volcanofake.NewSimpleClientset()
		manager := NewManager(nil, volcanofake, apiextfake, nil)
		ms := createBasicModelServing()
		manager.hasPodGroupCRD.Store(true)
		manager.hasSubGroupPolicy.Store(true)

		// Set MinRoleReplicas to limit the number of roles considered
		minRoleReplicas := map[string]int32{
			"prefill": 1, // Only consider 1 prefill role instead of 2
			"decode":  1, // Consider all decode roles (1)
		}
		ms.Spec.Template.GangPolicy.MinRoleReplicas = minRoleReplicas

		minMember, minRoleMember, _ := manager.calculateRequirements(ms)

		// For 1 prefill role (1 entry + 3 workers) and 1 decode role (1 entry + 2 workers)
		// Total pods = (1+3)*1 + (1+2)*1 = 4 + 3 = 7
		assert.Equal(t, 7, minMember)

		// Check task members - should only include prefill-0 and decode-0
		expectedRoleMembers := map[string]int32{
			"prefill": 4, // 1 entry + 3 workers
			"decode":  3, // 1 entry + 2 workers
		}
		assert.Equal(t, expectedRoleMembers, minRoleMember)

		manager.hasSubGroupPolicy.Store(false)
		_, _, minResources := manager.calculateRequirements(ms)

		// Check resources for limited roles
		// Prefill roles: 1*(1cpu+2Gi) + 1*3*(2cpu+4Gi) = 1cpu+2Gi + 6cpu+12Gi = 7cpu+14Gi
		// Decode roles: 1*(1cpu+1Gi) + 1*2*(1cpu+2Gi) = 1cpu+1Gi + 2cpu+4Gi = 3cpu+5Gi
		// Total: 10cpu + 19Gi
		expectedCPU := resource.MustParse("10")
		expectedMemory := resource.MustParse("19Gi")

		assert.True(t, expectedCPU.Equal(minResources[corev1.ResourceCPU]),
			"Expected CPU %v, got %v", expectedCPU, minResources[corev1.ResourceCPU])
		assert.True(t, expectedMemory.Equal(minResources[corev1.ResourceMemory]),
			"Expected Memory %v, got %v", expectedMemory, minResources[corev1.ResourceMemory])
	})

	t.Run("nil MinRoleReplicas", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		volcanofake := volcanofake.NewSimpleClientset()
		manager := NewManager(nil, volcanofake, apiextfake, nil)
		ms := createBasicModelServing()
		ms.Spec.Template.GangPolicy.MinRoleReplicas = nil
		manager.hasPodGroupCRD.Store(true)
		manager.hasSubGroupPolicy.Store(true)

		minMember, _, _ := manager.calculateRequirements(ms)

		// Should consider all roles without constraint
		// Same as basic calculation: 11 pods
		assert.Equal(t, 11, minMember)
	})

	t.Run("empty roles", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		volcanofake := volcanofake.NewSimpleClientset()
		manager := NewManager(nil, volcanofake, apiextfake, nil)
		ms := createBasicModelServing()
		ms.Spec.Template.Roles = []workloadv1alpha1.Role{} // Empty roles
		manager.hasPodGroupCRD.Store(true)
		manager.hasSubGroupPolicy.Store(true)

		minMember, minRoleMember, minResources := manager.calculateRequirements(ms)

		// Should have no requirements
		assert.Equal(t, 0, minMember)
		assert.Empty(t, minRoleMember)
		assert.Empty(t, minResources)
	})

	t.Run("role with no worker template", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		volcanofake := volcanofake.NewSimpleClientset()
		manager := NewManager(nil, volcanofake, apiextfake, nil)
		ms := createBasicModelServing()
		manager.hasPodGroupCRD.Store(true)
		manager.hasSubGroupPolicy.Store(true)

		// Modify one role to have no worker template
		ms.Spec.Template.Roles[1].WorkerTemplate = nil
		ms.Spec.Template.Roles[1].WorkerReplicas = 0
		minMember, minRoleMember, _ := manager.calculateRequirements(ms)

		// For 2 prefill roles (each with 1 entry + 3 workers) and 1 decode role (1 entry only)
		// Total pods = (1+3)*2 + (1+0)*1 = 8 + 1 = 9
		assert.Equal(t, 9, minMember)

		// Check task members
		expectedRoleMembers := map[string]int32{
			"prefill": 4, // 1 entry + 3 workers
			"decode":  1, // 1 entry only (no workers)
		}
		assert.Equal(t, expectedRoleMembers, minRoleMember)
	})

	t.Run("zero worker replicas", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		volcanofake := volcanofake.NewSimpleClientset()
		manager := NewManager(nil, volcanofake, apiextfake, nil)
		ms := createBasicModelServing()
		manager.hasPodGroupCRD.Store(true)
		manager.hasSubGroupPolicy.Store(true)

		// Set worker replicas to zero for one role
		ms.Spec.Template.Roles[0].WorkerReplicas = 0

		minMember, minRoleMember, _ := manager.calculateRequirements(ms)

		// For 2 prefill roles (each with 1 entry + 0 workers) and 1 decode role (1 entry + 2 workers)
		// Total pods = (1+0)*2 + (1+2)*1 = 2 + 3 = 5
		assert.Equal(t, 5, minMember)

		// Check task members
		expectedRoleMembers := map[string]int32{
			"prefill": 1, // 1 entry only (no workers)
			"decode":  3, // 1 entry + 2 workers
		}
		assert.Equal(t, expectedRoleMembers, minRoleMember)
	})
}

func TestAggregateResources(t *testing.T) {
	t.Run("basic aggregation", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{}

		podSpec := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
				{
					Name: "container2",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			},
		}

		total = manager.aggregateResources(total, podSpec, 1)

		expectedCPU := resource.MustParse("3")
		expectedMemory := resource.MustParse("3Gi")

		assert.True(t, expectedCPU.Equal(total[corev1.ResourceCPU]))
		assert.True(t, expectedMemory.Equal(total[corev1.ResourceMemory]))
	})

	t.Run("nil total resource list", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		var total corev1.ResourceList = nil

		podSpec := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					},
				},
			},
		}

		total = manager.aggregateResources(total, podSpec, 1)

		assert.NotNil(t, total)
		assert.Len(t, total, 1)
		assert.True(t, resource.MustParse("1").Equal(total[corev1.ResourceCPU]))
	})

	t.Run("empty containers", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{}

		podSpec := &corev1.PodSpec{
			Containers: []corev1.Container{}, // Empty containers
		}

		total = manager.aggregateResources(total, podSpec, 1)

		assert.Empty(t, total)
	})

	t.Run("nil containers", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{}

		podSpec := &corev1.PodSpec{
			Containers: nil, // Nil containers
		}

		total = manager.aggregateResources(total, podSpec, 1)

		assert.Empty(t, total)
	})

	t.Run("container with no resources", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{}

		podSpec := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					// No Resources field
				},
			},
		}

		total = manager.aggregateResources(total, podSpec, 1)

		assert.Empty(t, total)
	})

	t.Run("container with empty resources", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{}

		podSpec := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{}, // Empty requests
					},
				},
			},
		}

		total = manager.aggregateResources(total, podSpec, 1)

		assert.Empty(t, total)
	})

	t.Run("multiple calls to aggregate resources", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{}

		podSpec1 := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					},
				},
			},
		}

		podSpec2 := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container2",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					},
				},
			},
		}

		// First call
		total = manager.aggregateResources(total, podSpec1, 1)
		assert.True(t, resource.MustParse("1").Equal(total[corev1.ResourceCPU]))

		// Second call
		total = manager.aggregateResources(total, podSpec2, 1)
		assert.True(t, resource.MustParse("3").Equal(total[corev1.ResourceCPU]))
	})

	t.Run("different resource types", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{}

		podSpec := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:              resource.MustParse("1"),
							corev1.ResourceMemory:           resource.MustParse("2Gi"),
							corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
						},
					},
				},
			},
		}

		total = manager.aggregateResources(total, podSpec, 1)

		assert.Len(t, total, 3)
		assert.True(t, resource.MustParse("1").Equal(total[corev1.ResourceCPU]))
		assert.True(t, resource.MustParse("2Gi").Equal(total[corev1.ResourceMemory]))
		assert.True(t, resource.MustParse("10Gi").Equal(total[corev1.ResourceEphemeralStorage]))
	})

	t.Run("existing resources get updated", func(t *testing.T) {
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, nil, apiextfake, nil)
		total := corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"),
		}

		podSpec := &corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					},
				},
			},
		}

		total = manager.aggregateResources(total, podSpec, 1)

		// Should have 1+2=3 CPUs
		assert.True(t, resource.MustParse("3").Equal(total[corev1.ResourceCPU]))
	})
}

func TestGetExistingPodGroups(t *testing.T) {
	// Setup test objects
	modelServing := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model",
			Namespace: "default",
		},
	}

	podGroup1 := &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model-0",
			Namespace: "default",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: "test-model",
			},
		},
	}

	podGroup2 := &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model-1",
			Namespace: "default",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: "test-model",
			},
		},
	}

	podGroup3 := &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-model-0",
			Namespace: "default",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: "other-model",
			},
		},
	}

	podGroupDifferentNamespace := &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-model-0",
			Namespace: "other-namespace",
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: "test-model",
			},
		},
	}

	buildLister := func(podGroups ...*schedulingv1beta1.PodGroup) volcanoschedulerlister.PodGroupLister {
		indexer := cache.NewIndexer(
			cache.MetaNamespaceKeyFunc,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
		)
		for _, podGroup := range podGroups {
			err := indexer.Add(podGroup)
			assert.NoError(t, err)
		}
		return volcanoschedulerlister.NewPodGroupLister(indexer)
	}

	t.Run("successful retrieval of existing pod groups from cache", func(t *testing.T) {
		// Create fake volcano client with test data
		fakeVolcanoClient := volcanofake.NewSimpleClientset(podGroup1, podGroup2, podGroup3, podGroupDifferentNamespace)
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, fakeVolcanoClient, apiextfake, nil)
		manager.PodGroupLister = buildLister(podGroup1, podGroup2, podGroup3, podGroupDifferentNamespace)

		result, err := manager.getExistingPodGroups(context.Background(), modelServing)

		// Assertions
		assert.NoError(t, err)
		assert.NotNil(t, result)
		assert.Len(t, result, 2) // Should only contain pod groups for test-model in default namespace

		// Check if the correct pod groups are returned
		assert.Contains(t, result, "test-model-0")
		assert.Contains(t, result, "test-model-1")
		assert.NotContains(t, result, "other-model-0")

		// Check if the returned pod groups have correct data
		assert.Equal(t, "test-model-0", result["test-model-0"].Name)
		assert.Equal(t, "default", result["test-model-0"].Namespace)
		assert.Equal(t, "test-model-1", result["test-model-1"].Name)
		assert.Equal(t, "default", result["test-model-1"].Namespace)
	})

	t.Run("successful retrieval of existing pod groups from fallback live list", func(t *testing.T) {
		fakeVolcanoClient := volcanofake.NewSimpleClientset(podGroup1, podGroup2, podGroup3, podGroupDifferentNamespace)
		apiextfake := apiextfake.NewSimpleClientset()
		manager := NewManager(nil, fakeVolcanoClient, apiextfake, nil)
		manager.PodGroupInformer = nil
		manager.PodGroupLister = nil // Force fallback to live list

		assert.Nil(t, manager.GetPodGroupLister(), "fallback test requires PodGroup lister to be uninitialized")

		result, err := manager.getExistingPodGroups(context.Background(), modelServing)

		assert.NoError(t, err)
		assert.NotNil(t, result)
		assert.Len(t, result, 2)
		assert.Contains(t, result, "test-model-0")
		assert.Contains(t, result, "test-model-1")
		assert.NotContains(t, result, "other-model-0")
	})

	t.Run("no existing pod groups", func(t *testing.T) {
		// Create fake volcano client with only unrelated pod groups
		fakeVolcanoClient := volcanofake.NewSimpleClientset(podGroup3)
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, fakeVolcanoClient, apiextfake, nil)

		result, err := manager.getExistingPodGroups(context.Background(), modelServing)

		// Assertions
		assert.NoError(t, err)
		assert.NotNil(t, result)
		assert.Len(t, result, 0) // Should be empty
	})

	t.Run("empty pod group list", func(t *testing.T) {
		// Create fake volcano client with no pod groups
		fakeVolcanoClient := volcanofake.NewSimpleClientset()
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, fakeVolcanoClient, apiextfake, nil)

		result, err := manager.getExistingPodGroups(context.Background(), modelServing)

		// Assertions
		assert.NoError(t, err)
		assert.NotNil(t, result)
		assert.Len(t, result, 0) // Should be empty
	})

	t.Run("pod group with same name in different namespace", func(t *testing.T) {
		// Create fake volcano client with pod groups
		fakeVolcanoClient := volcanofake.NewSimpleClientset(podGroup1, podGroupDifferentNamespace)
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, fakeVolcanoClient, apiextfake, nil)
		manager.PodGroupLister = buildLister(podGroup1, podGroupDifferentNamespace)

		result, err := manager.getExistingPodGroups(context.Background(), modelServing)

		// Should only get pod groups from the same namespace
		assert.NoError(t, err)
		assert.Len(t, result, 1)
		assert.Contains(t, result, "test-model-0")
		assert.Equal(t, "default", result["test-model-0"].Namespace)
		assert.NotEqual(t, "other-namespace", result["test-model-0"].Namespace)
	})

	t.Run("nil model Serving parameter", func(t *testing.T) {
		fakeVolcanoClient := volcanofake.NewSimpleClientset(podGroup1)
		apiextfake := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		manager := NewManager(nil, fakeVolcanoClient, apiextfake, nil)

		// Test with nil ModelServing - this would cause a panic in the real code
		// but we're checking that our test handles it gracefully
		assert.Panics(t, func() {
			_, _ = manager.getExistingPodGroups(context.Background(), nil)
		})
	})
}

func TestHasPodGroupChanged(t *testing.T) {
	groupHighestTierAllowed := 3
	subgroupHighestTierAllowed := 2
	// Helper function to create basic PodGroup spec
	basePodGroup := func() *schedulingv1beta1.PodGroup {
		return &schedulingv1beta1.PodGroup{
			Spec: schedulingv1beta1.PodGroupSpec{
				MinMember:     2,
				MinTaskMember: map[string]int32{"task1": 1, "task2": 1},
				MinResources: &corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4Gi"),
				},
				NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{
					Mode:               "test-mode",
					HighestTierAllowed: &groupHighestTierAllowed,
				},
				SubGroupPolicy: []schedulingv1beta1.SubGroupPolicySpec{
					{
						Name: "test-subgroup",
						NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{
							Mode:               "sub-test-mode",
							HighestTierAllowed: &subgroupHighestTierAllowed,
						},
						MatchLabelKeys: []string{
							workloadv1alpha1.RoleLabelKey,
							workloadv1alpha1.RoleIDKey,
						},
					},
				},
			},
		}
	}

	t.Run("NoChange", func(t *testing.T) {
		current := basePodGroup()
		updated := basePodGroup()

		result := hasPodGroupChanged(current, updated)
		assert.False(t, result, "Expected no change when objects are identical")
	})

	t.Run("QueueValues", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			current string
			updated string
			changed bool
		}{
			{name: "both omitted"},
			{name: "both default", current: schedulingv1beta1.DefaultQueue, updated: schedulingv1beta1.DefaultQueue},
			{name: "stored default", current: schedulingv1beta1.DefaultQueue, changed: true},
			{name: "desired default", updated: schedulingv1beta1.DefaultQueue, changed: true},
			{name: "same custom", current: "custom-a", updated: "custom-a"},
			{name: "set custom from empty", updated: "custom-a", changed: true},
			{name: "set custom from default", current: schedulingv1beta1.DefaultQueue, updated: "custom-a", changed: true},
			{name: "remove custom", current: "custom-a", changed: true},
			{name: "custom to default", current: "custom-a", updated: schedulingv1beta1.DefaultQueue, changed: true},
			{name: "change custom", current: "custom-a", updated: "custom-b", changed: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				current, updated := basePodGroup(), basePodGroup()
				current.Spec.Queue, updated.Spec.Queue = tt.current, tt.updated
				beforeCurrent, beforeUpdated := current.DeepCopy(), updated.DeepCopy()
				assert.Equal(t, tt.changed, hasPodGroupChanged(current, updated))
				assert.Equal(t, beforeCurrent, current, "comparison must not modify the cached PodGroup")
				assert.Equal(t, beforeUpdated, updated, "comparison must not modify the desired PodGroup")
			})
		}
	})

	t.Run("MinMemberChanged", func(t *testing.T) {
		current := basePodGroup()
		current.Spec.Queue = schedulingv1beta1.DefaultQueue
		updated := basePodGroup()
		updated.Spec.Queue = current.Spec.Queue
		updated.Spec.MinMember = 3

		result := hasPodGroupChanged(current, updated)
		assert.True(t, result, "Expected change when MinMember differs")
	})

	t.Run("MinResourcesChanged", func(t *testing.T) {
		current := basePodGroup()
		updated := basePodGroup()
		(*updated.Spec.MinResources)[corev1.ResourceCPU] = resource.MustParse("3")

		result := hasPodGroupChanged(current, updated)
		assert.True(t, result, "Expected change when MinResources differs")
	})

	t.Run("NetworkTopologyNilVsNotNil", func(t *testing.T) {
		current := basePodGroup()
		updated := basePodGroup()
		updated.Spec.NetworkTopology = nil

		result := hasPodGroupChanged(current, updated)
		assert.True(t, result, "Expected change when NetworkTopology changes from nil to not nil")
	})

	t.Run("NetworkTopologyFieldChanged", func(t *testing.T) {
		current := basePodGroup()
		updated := basePodGroup()
		updated.Spec.NetworkTopology.Mode = "different-mode"

		result := hasPodGroupChanged(current, updated)
		assert.True(t, result, "Expected change when NetworkTopology field differs")
	})

	t.Run("SubGroupPolicyLengthDiffers", func(t *testing.T) {
		current := basePodGroup()
		updated := basePodGroup()
		updated.Spec.SubGroupPolicy = append(updated.Spec.SubGroupPolicy, schedulingv1beta1.SubGroupPolicySpec{})

		result := hasPodGroupChanged(current, updated)
		assert.True(t, result, "Expected change when SubGroupPolicy length differs")
	})

	t.Run("SubGroupPolicyContentChanged", func(t *testing.T) {
		current := basePodGroup()
		updated := basePodGroup()
		updated.Spec.SubGroupPolicy[0].Name = "different-name"

		result := hasPodGroupChanged(current, updated)
		assert.True(t, result, "Expected change when SubGroupPolicy content differs")
	})

	t.Run("AllFieldsNil", func(t *testing.T) {
		current := &schedulingv1beta1.PodGroup{
			Spec: schedulingv1beta1.PodGroupSpec{
				MinMember:       0,
				MinTaskMember:   nil,
				MinResources:    nil,
				NetworkTopology: nil,
				SubGroupPolicy:  nil,
			},
		}
		updated := &schedulingv1beta1.PodGroup{
			Spec: schedulingv1beta1.PodGroupSpec{
				MinMember:       0,
				MinTaskMember:   nil,
				MinResources:    nil,
				NetworkTopology: nil,
				SubGroupPolicy:  nil,
			},
		}

		result := hasPodGroupChanged(current, updated)
		assert.False(t, result, "Expected no change when all fields are nil/empty")
	})
}

func TestCalculateRequiredRoleNames(t *testing.T) {
	tests := []struct {
		name             string
		expectedReplicas int
		existRoleList    []datastore.Role
		roleName         string
		expectedResult   []datastore.Role
	}{
		{
			name:             "scale up from zero",
			expectedReplicas: 3,
			existRoleList:    []datastore.Role{},
			roleName:         "test-role",
			expectedResult: []datastore.Role{
				{Name: utils.GenerateRoleID("test-role", 0)},
				{Name: utils.GenerateRoleID("test-role", 1)},
				{Name: utils.GenerateRoleID("test-role", 2)},
			},
		},
		{
			name:             "scale up from existing roles",
			expectedReplicas: 5,
			existRoleList: []datastore.Role{
				{Name: utils.GenerateRoleID("test-role", 0)},
				{Name: utils.GenerateRoleID("test-role", 1)},
			},
			roleName: "test-role",
			expectedResult: []datastore.Role{
				{Name: utils.GenerateRoleID("test-role", 0)},
				{Name: utils.GenerateRoleID("test-role", 1)},
				{Name: utils.GenerateRoleID("test-role", 2)},
				{Name: utils.GenerateRoleID("test-role", 3)},
				{Name: utils.GenerateRoleID("test-role", 4)},
			},
		},
		{
			name:             "scale up with gap in indices",
			expectedReplicas: 4,
			existRoleList: []datastore.Role{
				{Name: utils.GenerateRoleID("test-role", 0)},
				{Name: utils.GenerateRoleID("test-role", 2)},
			},
			roleName: "test-role",
			expectedResult: []datastore.Role{
				{Name: utils.GenerateRoleID("test-role", 0)},
				{Name: utils.GenerateRoleID("test-role", 2)},
				{Name: utils.GenerateRoleID("test-role", 3)},
				{Name: utils.GenerateRoleID("test-role", 4)},
			},
		},
		{
			name:             "scale up, exist role index is larger than expectedReplicas",
			expectedReplicas: 3,
			existRoleList: []datastore.Role{
				{Name: utils.GenerateRoleID("test-role", 10)},
				{Name: utils.GenerateRoleID("test-role", 11)},
			},
			roleName: "test-role",
			expectedResult: []datastore.Role{
				{Name: utils.GenerateRoleID("test-role", 10)},
				{Name: utils.GenerateRoleID("test-role", 11)},
				{Name: utils.GenerateRoleID("test-role", 12)},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := calculateRequiredRoleNames(tt.expectedReplicas, tt.existRoleList, tt.roleName)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestAppendSubGroupPolicy(t *testing.T) {
	// Test cases for appendSubGroupPolicy function
	tests := []struct {
		name           string
		modelServing   *workloadv1alpha1.ModelServing
		podGroup       *schedulingv1beta1.PodGroup
		minRoleMember  map[string]int32
		expectedResult *schedulingv1beta1.PodGroup
	}{
		{
			name: "Basic sub group policy creation",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-model-serving",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "role1",
								Replicas: ptr.To(int32(3)),
							},
						},
						GangPolicy: &workloadv1alpha1.GangPolicy{
							MinRoleReplicas: map[string]int32{
								"role1": 2,
							},
						},
					},
				},
			},
			podGroup: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{},
			},
			minRoleMember: map[string]int32{
				"role1": 2,
			},
			expectedResult: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{
					SubGroupPolicy: []schedulingv1beta1.SubGroupPolicySpec{
						{
							Name: "role1",
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									workloadv1alpha1.ModelServingNameLabelKey: "test-model-serving",
									workloadv1alpha1.RoleLabelKey:             "role1",
								},
							},
							MatchLabelKeys: []string{workloadv1alpha1.RoleIDKey},
							SubGroupSize:   ptr.To(int32(2)),
							MinSubGroups:   ptr.To(int32(2)),
						},
					},
				},
			},
		},
		{
			name: "Multiple roles with network topology",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-model-serving",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "role1",
								Replicas: ptr.To(int32(3)),
							},
							{
								Name:     "role2",
								Replicas: ptr.To(int32(2)),
							},
						},
						GangPolicy: &workloadv1alpha1.GangPolicy{
							MinRoleReplicas: map[string]int32{
								"role1": 2,
								"role2": 1,
							},
						},
						NetworkTopology: &workloadv1alpha1.NetworkTopology{
							RolePolicy: &schedulingv1beta1.NetworkTopologySpec{
								Mode:               "soft",
								HighestTierAllowed: ptr.To(2),
							},
						},
					},
				},
			},
			podGroup: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{},
			},
			minRoleMember: map[string]int32{
				"role1": 2,
				"role2": 1,
			},
			expectedResult: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{
					SubGroupPolicy: []schedulingv1beta1.SubGroupPolicySpec{
						{
							Name: "role1",
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									workloadv1alpha1.ModelServingNameLabelKey: "test-model-serving",
									workloadv1alpha1.RoleLabelKey:             "role1",
								},
							},
							MatchLabelKeys: []string{workloadv1alpha1.RoleIDKey},
							SubGroupSize:   ptr.To(int32(2)),
							MinSubGroups:   ptr.To(int32(2)),
							NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{
								Mode:               "soft",
								HighestTierAllowed: ptr.To(2),
							},
						},
						{
							Name: "role2",
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									workloadv1alpha1.ModelServingNameLabelKey: "test-model-serving",
									workloadv1alpha1.RoleLabelKey:             "role2",
								},
							},
							MatchLabelKeys: []string{workloadv1alpha1.RoleIDKey},
							SubGroupSize:   ptr.To(int32(1)),
							MinSubGroups:   ptr.To(int32(1)),
							NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{
								Mode:               "soft",
								HighestTierAllowed: ptr.To(2),
							},
						},
					},
				},
			},
		},
		{
			name: "No network topology",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-model-serving",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "role1",
								Replicas: ptr.To(int32(3)),
							},
						},
						GangPolicy: &workloadv1alpha1.GangPolicy{
							MinRoleReplicas: map[string]int32{
								"role1": 2,
							},
						},
					},
				},
			},
			podGroup: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{},
			},
			minRoleMember: map[string]int32{
				"role1": 2,
			},
			expectedResult: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{
					SubGroupPolicy: []schedulingv1beta1.SubGroupPolicySpec{
						{
							Name: "role1",
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									workloadv1alpha1.ModelServingNameLabelKey: "test-model-serving",
									workloadv1alpha1.RoleLabelKey:             "role1",
								},
							},
							MatchLabelKeys: []string{workloadv1alpha1.RoleIDKey},
							SubGroupSize:   ptr.To(int32(2)),
							MinSubGroups:   ptr.To(int32(2)),
						},
					},
				},
			},
		},
		{
			name: "No GangPolicy MinRoleReplicas",
			modelServing: &workloadv1alpha1.ModelServing{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-model-serving",
				},
				Spec: workloadv1alpha1.ModelServingSpec{
					Template: workloadv1alpha1.ServingGroup{
						Roles: []workloadv1alpha1.Role{
							{
								Name:     "role1",
								Replicas: ptr.To(int32(3)),
							},
						},
						GangPolicy: &workloadv1alpha1.GangPolicy{
							MinRoleReplicas: map[string]int32{},
						},
					},
				},
			},
			podGroup: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{},
			},
			minRoleMember: map[string]int32{
				"role1": 2,
			},
			expectedResult: &schedulingv1beta1.PodGroup{
				Spec: schedulingv1beta1.PodGroupSpec{
					SubGroupPolicy: []schedulingv1beta1.SubGroupPolicySpec{
						{
							Name: "role1",
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									workloadv1alpha1.ModelServingNameLabelKey: "test-model-serving",
									workloadv1alpha1.RoleLabelKey:             "role1",
								},
							},
							MatchLabelKeys: []string{workloadv1alpha1.RoleIDKey},
							SubGroupSize:   ptr.To(int32(2)),
							MinSubGroups:   ptr.To(int32(3)),
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := appendSubGroupPolicy(tt.modelServing, tt.podGroup, tt.minRoleMember)

			// Compare the result with expected result
			assert.Equal(t, len(tt.expectedResult.Spec.SubGroupPolicy), len(result.Spec.SubGroupPolicy))

			for i, expectedSubGroup := range tt.expectedResult.Spec.SubGroupPolicy {
				actualSubGroup := result.Spec.SubGroupPolicy[i]

				assert.Equal(t, expectedSubGroup.Name, actualSubGroup.Name)
				assert.Equal(t, expectedSubGroup.LabelSelector, actualSubGroup.LabelSelector)
				assert.Equal(t, expectedSubGroup.MatchLabelKeys, actualSubGroup.MatchLabelKeys)
				assert.Equal(t, expectedSubGroup.SubGroupSize, actualSubGroup.SubGroupSize)
				assert.Equal(t, expectedSubGroup.MinSubGroups, actualSubGroup.MinSubGroups)
				assert.Equal(t, expectedSubGroup.NetworkTopology, actualSubGroup.NetworkTopology)
			}
		})
	}
}

func TestHandlePodGroupCRDChange(t *testing.T) {
	t.Run("CRD added - should send true to channel", func(t *testing.T) {
		// Create a manager with a buffered channel to capture the change
		manager := &Manager{
			volcanoClient: volcanofake.NewSimpleClientset(),
		}

		// Initially set hasPodGroupCRD to false
		manager.hasPodGroupCRD.Store(false)

		// Create a mock CRD
		crd := &apiextv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{
				Name: "podgroups.scheduling.volcano.sh",
			},
			Spec: apiextv1.CustomResourceDefinitionSpec{
				Versions: []apiextv1.CustomResourceDefinitionVersion{
					{
						Name:    "v1beta1",
						Served:  true,
						Storage: true,
						Schema: &apiextv1.CustomResourceValidation{
							OpenAPIV3Schema: &apiextv1.JSONSchemaProps{
								Type: "object",
								Properties: map[string]apiextv1.JSONSchemaProps{
									"spec": {
										Type: "object",
										Properties: map[string]apiextv1.JSONSchemaProps{
											"subGroupPolicy": {
												Type: "object",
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

		// Call handlePodGroupCRDChange with isDeleted = false (CRD added)
		manager.handlePodGroupCRDChange(crd, false)

		// Verify that hasPodGroupCRD is now true
		assert.True(t, manager.hasPodGroupCRD.Load(), "hasPodGroupCRD should be true after CRD addition")

		// Channel notification is no longer used; we only validate state change.
	})

	t.Run("CRD deleted - should send false to channel", func(t *testing.T) {
		// Create a manager with a buffered channel to capture the change
		manager := &Manager{
			volcanoClient: volcanofake.NewSimpleClientset(),
		}

		// Initially set hasPodGroupCRD to true
		manager.hasPodGroupCRD.Store(true)

		// Create a mock CRD (will be deleted)
		crd := &apiextv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{
				Name: "podgroups.scheduling.volcano.sh",
			},
		}

		// Call handlePodGroupCRDChange with isDeleted = true (CRD deleted)
		manager.handlePodGroupCRDChange(crd, true)

		// Verify that hasPodGroupCRD is now false
		assert.False(t, manager.hasPodGroupCRD.Load(), "hasPodGroupCRD should be false after CRD deletion")

		// Channel notification is no longer used; we only validate state change.
	})

	t.Run("CRD unchanged - should not send to channel", func(t *testing.T) {
		// Create a manager with an unbuffered channel (to detect if anything is sent)
		manager := &Manager{
			volcanoClient: volcanofake.NewSimpleClientset(),
		}

		// Initially set hasPodGroupCRD to true
		manager.hasPodGroupCRD.Store(true)

		// Create a mock CRD
		crd := &apiextv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{
				Name: "podgroups.scheduling.volcano.sh",
			},
			Spec: apiextv1.CustomResourceDefinitionSpec{
				Versions: []apiextv1.CustomResourceDefinitionVersion{
					{
						Name:    "v1beta1",
						Served:  true,
						Storage: true,
						Schema: &apiextv1.CustomResourceValidation{
							OpenAPIV3Schema: &apiextv1.JSONSchemaProps{
								Type: "object",
								Properties: map[string]apiextv1.JSONSchemaProps{
									"spec": {
										Type: "object",
										Properties: map[string]apiextv1.JSONSchemaProps{
											"subGroupPolicy": {
												Type: "object",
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

		// Call handlePodGroupCRDChange with isDeleted = false (CRD added)
		// But hasPodGroupCRD is already true, so no change should occur
		manager.handlePodGroupCRDChange(crd, false)

		// Verify that hasPodGroupCRD is still true
		assert.True(t, manager.hasPodGroupCRD.Load(), "hasPodGroupCRD should remain true")

		// Channel notification is no longer used; we only validate state change.
	})

	t.Run("CRD unchanged after deletion - should not send to channel", func(t *testing.T) {
		// Create a manager with an unbuffered channel (to detect if anything is sent)
		manager := &Manager{
			volcanoClient: volcanofake.NewSimpleClientset(),
		}

		// Initially set hasPodGroupCRD to false
		manager.hasPodGroupCRD.Store(false)

		// Create a mock CRD (will be deleted)
		crd := &apiextv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{
				Name: "podgroups.scheduling.volcano.sh",
			},
		}

		// Call handlePodGroupCRDChange with isDeleted = true (CRD deleted)
		// But hasPodGroupCRD is already false, so no change should occur
		manager.handlePodGroupCRDChange(crd, true)

		// Verify that hasPodGroupCRD is still false
		assert.False(t, manager.hasPodGroupCRD.Load(), "hasPodGroupCRD should remain false")

		// Channel notification is no longer used; we only validate state change.
	})
}

func TestHandlePodGroupCRDDelete(t *testing.T) {
	crd := &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: podGroupCRDName},
	}

	tests := []struct {
		name        string
		obj         interface{}
		wantDeleted bool
	}{
		{
			name:        "direct CRD",
			obj:         crd,
			wantDeleted: true,
		},
		{
			name: "tombstone CRD",
			obj: cache.DeletedFinalStateUnknown{
				Key: podGroupCRDName,
				Obj: crd,
			},
			wantDeleted: true,
		},
		{
			name:        "unexpected object",
			obj:         &corev1.Pod{},
			wantDeleted: false,
		},
		{
			name: "unexpected tombstone object",
			obj: cache.DeletedFinalStateUnknown{
				Key: podGroupCRDName,
				Obj: &corev1.Pod{},
			},
			wantDeleted: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &Manager{}
			manager.hasPodGroupCRD.Store(true)
			manager.hasSubGroupPolicy.Store(true)

			assert.NotPanics(t, func() {
				manager.handlePodGroupCRDDelete(tt.obj)
			})
			assert.Equal(t, !tt.wantDeleted, manager.hasPodGroupCRD.Load())
			assert.Equal(t, !tt.wantDeleted, manager.hasSubGroupPolicy.Load())
		})
	}
}

// TestExtractQueueName verifies the extractQueueName helper directly.
func TestExtractQueueName(t *testing.T) {
	t.Run("nil ModelServing returns empty string", func(t *testing.T) {
		assert.Equal(t, "", extractQueueName(nil))
	})

	t.Run("no annotation returns empty string", func(t *testing.T) {
		ms := &workloadv1alpha1.ModelServing{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		}
		assert.Equal(t, "", extractQueueName(ms))
	})

	t.Run("annotation present returns queue name", func(t *testing.T) {
		ms := &workloadv1alpha1.ModelServing{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "default",
				Annotations: map[string]string{
					schedulingv1beta1.QueueNameAnnotationKey: "my-queue",
				},
			},
		}
		assert.Equal(t, "my-queue", extractQueueName(ms))
	})
}

// newMinimalMS builds a ModelServing with one role and no resource requests.
// If queueName is non-empty the scheduling.volcano.sh/queue-name annotation is set.
func newMinimalMS(queueName string) *workloadv1alpha1.ModelServing {
	ms := &workloadv1alpha1.ModelServing{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ms",
			Namespace: "default",
			UID:       types.UID("uid-1"),
		},
		Spec: workloadv1alpha1.ModelServingSpec{
			SchedulerName: "volcano",
			Template: workloadv1alpha1.ServingGroup{
				Roles: []workloadv1alpha1.Role{
					{
						Name:     "role0",
						Replicas: ptr.To[int32](1),
						EntryTemplate: workloadv1alpha1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "c", Image: "img"},
								},
							},
						},
					},
				},
			},
		},
	}
	if queueName != "" {
		ms.Annotations = map[string]string{
			schedulingv1beta1.QueueNameAnnotationKey: queueName,
		}
	}
	return ms
}

// TestCreatePodGroupQueueBehavior verifies that createPodGroup sets Spec.Queue
// from the ModelServing queue-name annotation.
func TestCreatePodGroupQueueBehavior(t *testing.T) {
	newManager := func() (*Manager, *volcanofake.Clientset) {
		fakeVolcano := volcanofake.NewSimpleClientset()
		fakeApiext := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		mgr := NewManager(nil, fakeVolcano, fakeApiext, nil)
		mgr.hasPodGroupCRD.Store(true)
		mgr.hasSubGroupPolicy.Store(false)
		return mgr, fakeVolcano
	}

	t.Run("annotation present sets Spec.Queue", func(t *testing.T) {
		mgr, fakeVolcano := newManager()
		ms := newMinimalMS("high-priority-queue")

		err := mgr.createPodGroup(context.Background(), ms, "test-pg")
		assert.NoError(t, err)

		pg, err := fakeVolcano.SchedulingV1beta1().PodGroups("default").Get(
			context.Background(), "test-pg", metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, "high-priority-queue", pg.Spec.Queue)
	})

	for _, emptyAnnotation := range []bool{false, true} {
		t.Run(map[bool]string{false: "absent annotation", true: "empty annotation"}[emptyAnnotation], func(t *testing.T) {
			mgr, fakeVolcano := newManager()
			ms := newMinimalMS("")
			if emptyAnnotation {
				ms.Annotations = map[string]string{schedulingv1beta1.QueueNameAnnotationKey: ""}
			}
			require.NoError(t, mgr.createPodGroup(context.Background(), ms, "test-pg"))
			pg, err := fakeVolcano.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), "test-pg", metav1.GetOptions{})
			require.NoError(t, err)
			require.Empty(t, pg.Spec.Queue, "creation must leave queue assignment to the server")
		})
	}
}

// TestUpdatePodGroupQueueBehavior verifies that updatePodGroupIfNeeded syncs
// Spec.Queue from the ModelServing queue-name annotation.
func TestUpdatePodGroupQueueBehavior(t *testing.T) {
	// buildExistingPG returns a PodGroup that already exists with a given queue.
	buildExistingPG := func(queue string) *schedulingv1beta1.PodGroup {
		return &schedulingv1beta1.PodGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pg",
				Namespace: "default",
			},
			Spec: schedulingv1beta1.PodGroupSpec{
				MinMember:    1,
				MinResources: &corev1.ResourceList{},
				Queue:        queue,
			},
		}
	}

	// setupManager creates a Manager with the given PodGroup pre-loaded in both
	// the fake volcano client (for Create/Update calls) and the in-memory lister
	// (for Get calls inside updatePodGroupIfNeeded).
	setupManager := func(existingPG *schedulingv1beta1.PodGroup) (*Manager, *volcanofake.Clientset) {
		fakeVolcano := volcanofake.NewSimpleClientset(existingPG)
		mgr := &Manager{volcanoClient: fakeVolcano}
		mgr.hasPodGroupCRD.Store(true)
		mgr.hasSubGroupPolicy.Store(false)

		indexer := cache.NewIndexer(
			cache.MetaNamespaceKeyFunc,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
		)
		err := indexer.Add(existingPG)
		assert.NoError(t, err)
		mgr.PodGroupLister = volcanoschedulerlister.NewPodGroupLister(indexer)
		return mgr, fakeVolcano
	}

	t.Run("annotation changes updates Spec.Queue", func(t *testing.T) {
		pg := buildExistingPG("old-queue")
		mgr, fakeVolcano := setupManager(pg)
		ms := newMinimalMS("new-queue")

		err := mgr.updatePodGroupIfNeeded(context.Background(), pg, ms)
		assert.NoError(t, err)

		updated, err := fakeVolcano.SchedulingV1beta1().PodGroups("default").Get(
			context.Background(), "test-pg", metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, "new-queue", updated.Spec.Queue)
	})

	t.Run("annotation removed preserves Spec.Queue", func(t *testing.T) {
		pg := buildExistingPG("some-queue")
		mgr, fakeVolcano := setupManager(pg)
		ms := newMinimalMS("") // annotation removed

		err := mgr.updatePodGroupIfNeeded(context.Background(), pg, ms)
		assert.NoError(t, err)
		assert.Empty(t, fakeVolcano.Actions())

		updated, err := fakeVolcano.SchedulingV1beta1().PodGroups("default").Get(
			context.Background(), "test-pg", metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, "some-queue", updated.Spec.Queue)
	})

	t.Run("explicit default overrides the server queue", func(t *testing.T) {
		pg := buildExistingPG("namespace-queue")
		mgr, client := setupManager(pg)
		require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), pg, newMinimalMS(schedulingv1beta1.DefaultQueue)))
		require.Len(t, client.Actions(), 1)
		updated, err := client.SchedulingV1beta1().PodGroups(pg.Namespace).Get(context.Background(), pg.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, schedulingv1beta1.DefaultQueue, updated.Spec.Queue)
		require.Equal(t, "namespace-queue", pg.Spec.Queue)
	})
}

func TestUpdatePodGroupPreservesServerQueue(t *testing.T) {
	for _, tt := range []struct {
		name       string
		queue      string
		annotation *string
	}{
		{name: "default without annotation", queue: schedulingv1beta1.DefaultQueue},
		{name: "namespace queue without annotation", queue: "namespace-queue"},
		{name: "custom queue after annotation removal", queue: "custom-queue"},
		{name: "empty server queue"},
		{name: "default with empty annotation", queue: schedulingv1beta1.DefaultQueue, annotation: ptr.To("")},
		{name: "namespace queue with empty annotation", queue: "namespace-queue", annotation: ptr.To("")},
		{name: "custom queue with empty annotation", queue: "custom-queue", annotation: ptr.To("")},
		{name: "empty queue with empty annotation", annotation: ptr.To("")},
		{name: "explicit matching default", queue: schedulingv1beta1.DefaultQueue, annotation: ptr.To(schedulingv1beta1.DefaultQueue)},
		{name: "explicit matching custom", queue: "custom-queue", annotation: ptr.To("custom-queue")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ms := newMinimalMS("")
			if tt.annotation != nil {
				ms.Annotations = map[string]string{schedulingv1beta1.QueueNameAnnotationKey: *tt.annotation}
			}
			mgr := &Manager{}
			minMember, _, minResources := mgr.calculateRequirements(ms)
			pg := &schedulingv1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pg", Namespace: ms.Namespace},
				Spec:       schedulingv1beta1.PodGroupSpec{MinMember: int32(minMember), MinResources: &minResources, Queue: tt.queue},
			}
			beforePG, beforeMS := pg.DeepCopy(), ms.DeepCopy()
			client := volcanofake.NewSimpleClientset(pg)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, indexer.Add(pg))
			mgr.volcanoClient = client
			mgr.PodGroupLister = volcanoschedulerlister.NewPodGroupLister(indexer)
			for i := 0; i < 3; i++ {
				require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), pg, ms))
			}
			require.Empty(t, client.Actions(), "the effective server queue must not trigger redundant writes")
			require.Equal(t, beforePG, pg)
			require.Equal(t, beforeMS, ms)

			*ms.Spec.Template.Roles[0].Replicas = 2
			require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), pg, ms))
			require.Len(t, client.Actions(), 1)
			require.Equal(t, "update", client.Actions()[0].GetVerb())
			updated, err := client.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), pg.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, int32(2), updated.Spec.MinMember)
			require.Equal(t, tt.queue, updated.Spec.Queue, "a real requirement change must preserve the server queue")
			require.Equal(t, beforePG, pg, "the cached PodGroup must remain unchanged")

			require.NoError(t, indexer.Update(updated))
			client.ClearActions()
			ms.Annotations = map[string]string{schedulingv1beta1.QueueNameAnnotationKey: "override-queue"}
			require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), updated, ms))
			require.Len(t, client.Actions(), 1, "an explicit override must still issue an UPDATE")
			actual, err := client.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), pg.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, "override-queue", actual.Spec.Queue)
			require.Equal(t, tt.queue, updated.Spec.Queue)
		})
	}
}

func newMinimalMSWithGroupTopology(mode string) *workloadv1alpha1.ModelServing {
	ms := newMinimalMS("")
	if mode == "" {
		return ms
	}
	tier := 3
	ms.Spec.Template.NetworkTopology = &workloadv1alpha1.NetworkTopology{
		GroupPolicy: &schedulingv1beta1.NetworkTopologySpec{
			Mode:               schedulingv1beta1.NetworkTopologyMode(mode),
			HighestTierAllowed: &tier,
		},
	}
	return ms
}

// TestUpdatePodGroupNetworkTopologyBehavior verifies that updatePodGroupIfNeeded syncs
// Spec.NetworkTopology from ModelServing spec.template.networkTopology.groupPolicy.
func TestUpdatePodGroupNetworkTopologyBehavior(t *testing.T) {
	const (
		oldMode = schedulingv1beta1.NetworkTopologyMode("old-mode")
		newMode = schedulingv1beta1.NetworkTopologyMode("new-mode")
	)

	buildExistingPG := func(topology *schedulingv1beta1.NetworkTopologySpec) *schedulingv1beta1.PodGroup {
		return &schedulingv1beta1.PodGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pg",
				Namespace: "default",
			},
			Spec: schedulingv1beta1.PodGroupSpec{
				MinMember:       1,
				NetworkTopology: topology,
			},
		}
	}

	setupManager := func(existingPG *schedulingv1beta1.PodGroup) (*Manager, *volcanofake.Clientset) {
		fakeVolcano := volcanofake.NewSimpleClientset(existingPG)
		fakeApiext := apiextfake.NewSimpleClientset(testhelper.CreatePodGroupCRD())
		mgr := NewManager(nil, fakeVolcano, fakeApiext, nil)
		mgr.hasPodGroupCRD.Store(true)
		mgr.hasSubGroupPolicy.Store(false)

		indexer := cache.NewIndexer(
			cache.MetaNamespaceKeyFunc,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
		)
		err := indexer.Add(existingPG)
		assert.NoError(t, err)
		mgr.PodGroupLister = volcanoschedulerlister.NewPodGroupLister(indexer)
		return mgr, fakeVolcano
	}

	tests := []struct {
		name              string
		existingTopology  *schedulingv1beta1.NetworkTopologySpec
		groupTopologyMode string
		wantTopologyNil   bool
		wantTopologyMode  schedulingv1beta1.NetworkTopologyMode
	}{
		{
			name: "groupPolicy change updates Spec.NetworkTopology",
			existingTopology: &schedulingv1beta1.NetworkTopologySpec{
				Mode: oldMode,
			},
			groupTopologyMode: "new-mode",
			wantTopologyMode:  newMode,
		},
		{
			name: "topology removed clears Spec.NetworkTopology",
			existingTopology: &schedulingv1beta1.NetworkTopologySpec{
				Mode: oldMode,
			},
			groupTopologyMode: "",
			wantTopologyNil:   true,
		},
		{
			name:              "topology added when absent sets Spec.NetworkTopology",
			existingTopology:  nil,
			groupTopologyMode: "new-mode",
			wantTopologyMode:  newMode,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var existingTopology *schedulingv1beta1.NetworkTopologySpec
			if tt.existingTopology != nil {
				existingTopology = tt.existingTopology.DeepCopy()
			}
			pg := buildExistingPG(existingTopology)
			mgr, fakeVolcano := setupManager(pg)

			var ms *workloadv1alpha1.ModelServing
			if tt.groupTopologyMode == "" {
				ms = newMinimalMS("")
			} else {
				ms = newMinimalMSWithGroupTopology(tt.groupTopologyMode)
			}

			err := mgr.updatePodGroupIfNeeded(context.Background(), pg, ms)
			assert.NoError(t, err)

			updated, err := fakeVolcano.SchedulingV1beta1().PodGroups("default").Get(
				context.Background(), "test-pg", metav1.GetOptions{})
			assert.NoError(t, err)

			if tt.wantTopologyNil {
				assert.Nil(t, updated.Spec.NetworkTopology)
				return
			}
			if assert.NotNil(t, updated.Spec.NetworkTopology) {
				assert.Equal(t, tt.wantTopologyMode, updated.Spec.NetworkTopology.Mode)
			}
		})
	}
}

// TestUpdatePodGroupIfNeededListerAccess verifies that updatePodGroupIfNeeded reads
// the PodGroup lister under the manager lock and handles a lister cleared by
// PodGroup CRD deletion.
func TestUpdatePodGroupIfNeededListerAccess(t *testing.T) {
	pg := &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pg",
			Namespace: "default",
		},
		Spec: schedulingv1beta1.PodGroupSpec{MinMember: 1},
	}
	ms := newMinimalMS("")
	crd := testhelper.CreatePodGroupCRD()

	// newManager starts the PodGroup informer, as the PodGroup CRD exists.
	newManager := func(t *testing.T) *Manager {
		fakeVolcano := volcanofake.NewSimpleClientset(pg.DeepCopy())
		fakeApiext := apiextfake.NewSimpleClientset(crd)
		mgr := NewManager(nil, fakeVolcano, fakeApiext, nil)
		t.Cleanup(mgr.stopPodGroupInformer)
		assert.NotNil(t, mgr.GetPodGroupLister())
		return mgr
	}

	t.Run("lister cleared by CRD delete returns error", func(t *testing.T) {
		mgr := newManager(t)
		mgr.handlePodGroupCRDDelete(crd)

		var err error
		assert.NotPanics(t, func() {
			err = mgr.updatePodGroupIfNeeded(context.Background(), pg, ms)
		})
		assert.ErrorIs(t, err, errPodGroupInformerNotInitialized)
	})

	// Run with -race: the CRD delete clears the lister under the lock while
	// updatePodGroupIfNeeded reads it in another goroutine.
	t.Run("CRD delete during update", func(t *testing.T) {
		mgr := newManager(t)

		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			assert.NotPanics(t, func() {
				err = mgr.updatePodGroupIfNeeded(context.Background(), pg, ms)
			})
		}()
		mgr.handlePodGroupCRDDelete(crd)
		<-done

		// The update either read the lister before the delete or saw it cleared.
		if err != nil {
			assert.ErrorIs(t, err, errPodGroupInformerNotInitialized)
		}
	})
}

func TestPodGroupComparisonUsesEffectiveValues(t *testing.T) {
	current := &schedulingv1beta1.PodGroup{Spec: schedulingv1beta1.PodGroupSpec{Queue: schedulingv1beta1.DefaultQueue, MinMember: 1, MinResources: &corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi"), "example.com/device": resource.MustParse("2"),
	}}}
	desired := current.DeepCopy()
	*desired.Spec.MinResources = corev1.ResourceList{
		corev1.ResourceCPU: *resource.NewMilliQuantity(1000, resource.DecimalSI), corev1.ResourceMemory: resource.MustParse("1024Mi"), "example.com/device": resource.MustParse("2000m"),
	}
	beforeCurrent, beforeDesired := current.DeepCopy(), desired.DeepCopy()
	require.False(t, hasPodGroupChanged(current, desired))
	require.False(t, hasPodGroupChanged(desired, current))
	require.Equal(t, beforeCurrent, current)
	require.Equal(t, beforeDesired, desired)
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, "example.com/device"} {
		changed := desired.DeepCopy()
		q := (*changed.Spec.MinResources)[name]
		q.Add(resource.MustParse("1"))
		(*changed.Spec.MinResources)[name] = q
		require.True(t, hasPodGroupChanged(current, changed), "%s must still be updated", name)
	}
	removed := desired.DeepCopy()
	delete(*removed.Spec.MinResources, "example.com/device")
	require.True(t, hasPodGroupChanged(current, removed))
	for _, pair := range [][2]string{{"custom", ""}, {"", "custom"}, {"first", "second"}} {
		current.Spec.Queue, desired.Spec.Queue = pair[0], pair[1]
		require.True(t, hasPodGroupChanged(current, desired))
	}
}

func TestUpdatePodGroupSkipsEquivalentStoredSpec(t *testing.T) {
	for _, queue := range []string{"", schedulingv1beta1.DefaultQueue, "custom"} {
		t.Run("queue="+queue, func(t *testing.T) {
			ms := newMinimalMS(queue)
			ms.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1000m"), corev1.ResourceMemory: resource.MustParse("1024Mi"),
				"example.com/device": resource.MustParse("2"),
			}
			manager := &Manager{}
			manager.hasSubGroupPolicy.Store(true)
			ms.Spec.Template.NetworkTopology = &workloadv1alpha1.NetworkTopology{
				GroupPolicy: &schedulingv1beta1.NetworkTopologySpec{Mode: schedulingv1beta1.HardNetworkTopologyMode, HighestTierAllowed: ptr.To(2)},
				RolePolicy:  &schedulingv1beta1.NetworkTopologySpec{Mode: schedulingv1beta1.SoftNetworkTopologyMode, HighestTierAllowed: ptr.To(1)},
			}
			minMember, minRoleMember, resources := manager.calculateRequirements(ms)
			pg := &schedulingv1beta1.PodGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pg", Namespace: ms.Namespace},
				Spec:       schedulingv1beta1.PodGroupSpec{MinMember: int32(minMember), MinResources: &resources, Queue: queue},
			}
			if queue == "" {
				pg.Spec.Queue = schedulingv1beta1.DefaultQueue
			}
			// Preserve fields managed by other writers when a real update is needed.
			pg.Spec.MinTaskMember = map[string]int32{"external": 1}
			pg.Spec.PriorityClassName = "external-priority"
			syncPodGroupNetworkTopology(ms, &pg.Spec)
			pg = appendSubGroupPolicy(ms, pg, minRoleMember)
			// Informers observe serialized quantities and the server's default queue.
			encoded, err := json.Marshal(pg)
			require.NoError(t, err)
			stored := &schedulingv1beta1.PodGroup{}
			require.NoError(t, json.Unmarshal(encoded, stored))
			client := volcanofake.NewSimpleClientset(stored)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(stored))
			manager.volcanoClient = client
			manager.PodGroupLister = volcanoschedulerlister.NewPodGroupLister(indexer)
			for i := 0; i < 3; i++ {
				require.NoError(t, manager.updatePodGroupIfNeeded(context.Background(), stored, ms))
			}
			require.Empty(t, client.Actions(), "equivalent requirements must not issue an UPDATE")

			*ms.Spec.Template.Roles[0].Replicas = 2
			require.NoError(t, manager.updatePodGroupIfNeeded(context.Background(), stored, ms))
			require.Len(t, client.Actions(), 1)
			require.Equal(t, "update", client.Actions()[0].GetVerb())
			updated, err := client.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), stored.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, int32(2), updated.Spec.MinMember)
			require.Equal(t, pg.Spec.MinTaskMember, updated.Spec.MinTaskMember)
			require.Equal(t, pg.Spec.PriorityClassName, updated.Spec.PriorityClassName)
			require.Equal(t, int32(2), *updated.Spec.SubGroupPolicy[0].MinSubGroups)
			for name, quantity := range resources {
				quantity.Mul(2)
				actual := (*updated.Spec.MinResources)[name]
				require.Zero(t, actual.Cmp(quantity), "%s must reflect the new replica count", name)
			}
		})
	}
}

func TestPodGroupComparisonIncludesPolicies(t *testing.T) {
	base := &schedulingv1beta1.PodGroup{Spec: schedulingv1beta1.PodGroupSpec{
		MinMember: 2, Queue: schedulingv1beta1.DefaultQueue,
		MinTaskMember: map[string]int32{"task": 1}, PriorityClassName: "priority",
		NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{Mode: schedulingv1beta1.HardNetworkTopologyMode, HighestTierAllowed: ptr.To(2)},
		SubGroupPolicy: []schedulingv1beta1.SubGroupPolicySpec{{
			Name: "role", SubGroupSize: ptr.To[int32](1), MinSubGroups: ptr.To[int32](1),
			LabelSelector:   &metav1.LabelSelector{MatchLabels: map[string]string{"role": "a"}},
			MatchLabelKeys:  []string{"role", "index"},
			NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{Mode: schedulingv1beta1.SoftNetworkTopologyMode},
		}},
	}}
	changes := map[string]func(*schedulingv1beta1.PodGroupSpec){
		"task minimum": func(s *schedulingv1beta1.PodGroupSpec) { s.MinTaskMember["task"]++ },
		"priority":     func(s *schedulingv1beta1.PodGroupSpec) { s.PriorityClassName = "different" },
		"group mode": func(s *schedulingv1beta1.PodGroupSpec) {
			s.NetworkTopology.Mode = schedulingv1beta1.SoftNetworkTopologyMode
		},
		"group tier":           func(s *schedulingv1beta1.PodGroupSpec) { *s.NetworkTopology.HighestTierAllowed++ },
		"group policy removed": func(s *schedulingv1beta1.PodGroupSpec) { s.NetworkTopology = nil },
		"role name":            func(s *schedulingv1beta1.PodGroupSpec) { s.SubGroupPolicy[0].Name = "different" },
		"role size":            func(s *schedulingv1beta1.PodGroupSpec) { *s.SubGroupPolicy[0].SubGroupSize++ },
		"role minimum":         func(s *schedulingv1beta1.PodGroupSpec) { *s.SubGroupPolicy[0].MinSubGroups++ },
		"role selector":        func(s *schedulingv1beta1.PodGroupSpec) { s.SubGroupPolicy[0].LabelSelector.MatchLabels["role"] = "b" },
		"role selector absent": func(s *schedulingv1beta1.PodGroupSpec) { s.SubGroupPolicy[0].LabelSelector = nil },
		"role mode": func(s *schedulingv1beta1.PodGroupSpec) {
			s.SubGroupPolicy[0].NetworkTopology.Mode = schedulingv1beta1.HardNetworkTopologyMode
		},
		"role grouping key": func(s *schedulingv1beta1.PodGroupSpec) { s.SubGroupPolicy[0].MatchLabelKeys[1] = "other" },
		"grouping key order": func(s *schedulingv1beta1.PodGroupSpec) {
			s.SubGroupPolicy[0].MatchLabelKeys = []string{"index", "role"}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			updated := base.DeepCopy()
			change(&updated.Spec)
			require.True(t, hasPodGroupChanged(base, updated))
		})
	}

	t.Run("empty collections", func(t *testing.T) {
		current := &schedulingv1beta1.PodGroup{Spec: schedulingv1beta1.PodGroupSpec{MinResources: new(corev1.ResourceList)}}
		updated := &schedulingv1beta1.PodGroup{Spec: schedulingv1beta1.PodGroupSpec{
			MinTaskMember: map[string]int32{}, MinResources: &corev1.ResourceList{}, SubGroupPolicy: []schedulingv1beta1.SubGroupPolicySpec{},
		}}
		require.False(t, hasPodGroupChanged(current, updated))
		require.False(t, hasPodGroupChanged(updated, current))
	})
	t.Run("subgroup order", func(t *testing.T) {
		current := base.DeepCopy()
		current.Spec.SubGroupPolicy = append(current.Spec.SubGroupPolicy, schedulingv1beta1.SubGroupPolicySpec{Name: "other"})
		updated := current.DeepCopy()
		updated.Spec.SubGroupPolicy[0], updated.Spec.SubGroupPolicy[1] = updated.Spec.SubGroupPolicy[1], updated.Spec.SubGroupPolicy[0]
		require.True(t, hasPodGroupChanged(current, updated))
	})

	t.Run("empty collections and metadata do not cause a write", func(t *testing.T) {
		updated := base.DeepCopy()
		updated.Spec.SubGroupPolicy[0].LabelSelector.MatchExpressions = []metav1.LabelSelectorRequirement{}
		updated.ResourceVersion = "new-version"
		updated.Annotations = map[string]string{"other": "writer"}
		updated.Status.Phase = schedulingv1beta1.PodGroupRunning
		beforeCurrent, beforeUpdated := base.DeepCopy(), updated.DeepCopy()
		require.False(t, hasPodGroupChanged(base, updated))
		require.Equal(t, beforeCurrent, base)
		require.Equal(t, beforeUpdated, updated, "comparison must not mutate caller-owned inputs")
	})
	for _, field := range []string{"selector", "network policy", "minimum", "resources"} {
		t.Run("absent differs from explicit "+field, func(t *testing.T) {
			current, updated := base.DeepCopy(), base.DeepCopy()
			switch field {
			case "selector":
				current.Spec.SubGroupPolicy[0].LabelSelector = nil
				updated.Spec.SubGroupPolicy[0].LabelSelector = &metav1.LabelSelector{}
			case "network policy":
				current.Spec.NetworkTopology = nil
				updated.Spec.NetworkTopology = &schedulingv1beta1.NetworkTopologySpec{}
			case "minimum":
				current.Spec.SubGroupPolicy[0].MinSubGroups = nil
				updated.Spec.SubGroupPolicy[0].MinSubGroups = ptr.To[int32](0)
			case "resources":
				current.Spec.MinResources = nil
				updated.Spec.MinResources = &corev1.ResourceList{}
			}
			require.True(t, hasPodGroupChanged(current, updated))
		})
	}
}

// newMSWithPriorityClasses builds a ModelServing whose roles use the given
// entry and worker priority class names. A nil worker entry means the role has
// no worker template.
func newMSWithPriorityClasses(roles ...[2]*string) *workloadv1alpha1.ModelServing {
	ms := newMinimalMS("")
	ms.Spec.Template.Roles = nil
	for i, classes := range roles {
		role := workloadv1alpha1.Role{
			Name:     fmt.Sprintf("role%d", i),
			Replicas: ptr.To[int32](1),
			EntryTemplate: workloadv1alpha1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					PriorityClassName: ptr.Deref(classes[0], ""),
					Containers:        []corev1.Container{{Name: "c", Image: "img"}},
				},
			},
		}
		if classes[1] != nil {
			role.WorkerReplicas = 2
			role.WorkerTemplate = &workloadv1alpha1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					PriorityClassName: *classes[1],
					Containers:        []corev1.Container{{Name: "c", Image: "img"}},
				},
			}
		}
		ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, role)
	}
	return ms
}

// TestCreatePodGroupPriorityClassName verifies that the PodGroup created for a
// ServingGroup carries the priority class of the pods in that gang. Volcano
// derives a job's priority from PodGroup.Spec.PriorityClassName, not from the
// pods, so without it every serving gang is scheduled and preempted as
// priority 0.
func TestCreatePodGroupPriorityClassName(t *testing.T) {
	high, low := ptr.To("high-priority"), ptr.To("low-priority")
	empty := ptr.To("")

	tests := []struct {
		name     string
		ms       *workloadv1alpha1.ModelServing
		expected string
	}{
		{
			name:     "entry-only role propagates its priority class",
			ms:       newMSWithPriorityClasses([2]*string{high, nil}),
			expected: "high-priority",
		},
		{
			name:     "entry and worker with the same priority class",
			ms:       newMSWithPriorityClasses([2]*string{high, high}),
			expected: "high-priority",
		},
		{
			name:     "multiple roles with the same priority class",
			ms:       newMSWithPriorityClasses([2]*string{high, high}, [2]*string{high, nil}),
			expected: "high-priority",
		},
		{
			name:     "no priority class leaves the field empty",
			ms:       newMSWithPriorityClasses([2]*string{nil, nil}),
			expected: "",
		},
		{
			name:     "entry and worker disagree leaves the field empty",
			ms:       newMSWithPriorityClasses([2]*string{high, low}),
			expected: "",
		},
		{
			name:     "roles disagree leaves the field empty",
			ms:       newMSWithPriorityClasses([2]*string{high, nil}, [2]*string{low, nil}),
			expected: "",
		},
		{
			name:     "worker without priority class disagrees with entry",
			ms:       newMSWithPriorityClasses([2]*string{high, empty}),
			expected: "",
		},
		{
			name: "role scaled to zero replicas is ignored",
			ms: func() *workloadv1alpha1.ModelServing {
				ms := newMSWithPriorityClasses([2]*string{high, nil}, [2]*string{low, nil})
				ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](0)
				return ms
			}(),
			expected: "high-priority",
		},
		{
			name: "worker template with zero worker replicas is ignored",
			ms: func() *workloadv1alpha1.ModelServing {
				ms := newMSWithPriorityClasses([2]*string{high, low})
				ms.Spec.Template.Roles[0].WorkerReplicas = 0
				return ms
			}(),
			expected: "high-priority",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeVolcano := volcanofake.NewSimpleClientset()
			mgr := &Manager{volcanoClient: fakeVolcano}
			mgr.hasPodGroupCRD.Store(true)

			require.NoError(t, mgr.createPodGroup(context.Background(), tt.ms, "test-pg"))

			pg, err := fakeVolcano.SchedulingV1beta1().PodGroups(tt.ms.Namespace).Get(context.Background(), "test-pg", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.expected, pg.Spec.PriorityClassName)
			assertManagedPriorityClassName(t, pg, false)
		})
	}
}

// newGroupPod returns a running pod of the given ServingGroup role with the given priority.
func newGroupPod(ms *workloadv1alpha1.ModelServing, name, role, priorityClassName string, priority int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ms.Namespace,
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        "test-pg",
				workloadv1alpha1.RoleLabelKey:             role,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadv1alpha1.GroupVersion.String(),
				Kind:       workloadv1alpha1.ModelServingKind.Kind,
				Name:       ms.Name,
				UID:        ms.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{PriorityClassName: priorityClassName, Priority: ptr.To(priority)},
	}
}

// newPriorityTestManager returns a Manager whose lister and fake client hold the given
// PodGroup (if any), and whose pod lister returns pods.
func newPriorityTestManager(t *testing.T, existing *schedulingv1beta1.PodGroup, pods []*corev1.Pod, listErr error) (*Manager, *volcanofake.Clientset) {
	t.Helper()
	var client *volcanofake.Clientset
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if existing != nil {
		client = volcanofake.NewSimpleClientset(existing)
		require.NoError(t, indexer.Add(existing))
	} else {
		client = volcanofake.NewSimpleClientset()
	}
	mgr := &Manager{volcanoClient: client, PodGroupLister: volcanoschedulerlister.NewPodGroupLister(indexer)}
	mgr.hasPodGroupCRD.Store(true)
	mgr.SetGroupPodsLister(func(namespace, groupName string) ([]*corev1.Pod, error) {
		require.Equal(t, "default", namespace)
		require.Equal(t, "test-pg", groupName)
		return pods, listErr
	})
	return mgr, client
}

// existingPodGroupFor returns a PodGroup whose spec already matches ms, apart from the
// given priority class, which is recorded as set by Kthena.
func existingPodGroupFor(ms *workloadv1alpha1.ModelServing, priorityClassName string) *schedulingv1beta1.PodGroup {
	pg := externalPodGroupFor(ms, priorityClassName)
	if priorityClassName != "" {
		pg.Annotations = map[string]string{managedPriorityClassNameAnnotationKey: priorityClassName}
	}
	return pg
}

// externalPodGroupFor is existingPodGroupFor with the priority class set by someone else.
func externalPodGroupFor(ms *workloadv1alpha1.ModelServing, priorityClassName string) *schedulingv1beta1.PodGroup {
	minMember, _, minResources := (&Manager{}).calculateRequirements(ms)
	return &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-pg",
			Namespace:       ms.Namespace,
			OwnerReferences: (&Manager{}).buildOwnerReference(ms),
		},
		Spec: schedulingv1beta1.PodGroupSpec{
			MinMember:         int32(minMember),
			MinResources:      &minResources,
			PriorityClassName: priorityClassName,
		},
	}
}

// TestUpdatePodGroupPriorityClassName verifies that an existing PodGroup follows the pod
// templates once the group's pods match them: it is backfilled (PodGroups created before the
// field was propagated), changed, and cleared when the templates no longer set one.
func TestUpdatePodGroupPriorityClassName(t *testing.T) {
	high, low := ptr.To("high-priority"), ptr.To("low-priority")

	tests := []struct {
		name     string
		existing string
		// external marks the existing priority class as set by someone other than Kthena.
		external     bool
		ms           *workloadv1alpha1.ModelServing
		pods         func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod
		expected     string
		expectUpdate bool
	}{
		{
			name:         "existing PodGroup without priority class is backfilled",
			existing:     "",
			ms:           newMSWithPriorityClasses([2]*string{high, high}),
			expected:     "high-priority",
			expectUpdate: true,
		},
		{
			name:         "changed priority class is synced",
			existing:     "low-priority",
			ms:           newMSWithPriorityClasses([2]*string{high, nil}),
			expected:     "high-priority",
			expectUpdate: true,
		},
		{
			name:         "matching priority class issues no update",
			existing:     "high-priority",
			ms:           newMSWithPriorityClasses([2]*string{high, nil}),
			expected:     "high-priority",
			expectUpdate: false,
		},
		{
			name:         "removed priority class is cleared",
			existing:     "high-priority",
			ms:           newMSWithPriorityClasses([2]*string{nil, nil}),
			expected:     "",
			expectUpdate: true,
		},
		{
			name:         "priority class is cleared when templates come to disagree",
			existing:     "high-priority",
			ms:           newMSWithPriorityClasses([2]*string{high, nil}, [2]*string{low, nil}),
			expected:     "",
			expectUpdate: true,
		},
		{
			name:         "priority class set by someone else is kept when templates set none",
			existing:     "external-priority",
			external:     true,
			ms:           newMSWithPriorityClasses([2]*string{nil, nil}),
			expected:     "external-priority",
			expectUpdate: false,
		},
		{
			name:         "priority class set by someone else is kept when templates disagree",
			existing:     "external-priority",
			external:     true,
			ms:           newMSWithPriorityClasses([2]*string{high, nil}, [2]*string{low, nil}),
			expected:     "external-priority",
			expectUpdate: false,
		},
		{
			name:         "templates that set a priority class override one set by someone else",
			existing:     "external-priority",
			external:     true,
			ms:           newMSWithPriorityClasses([2]*string{high, nil}),
			expected:     "high-priority",
			expectUpdate: true,
		},
		{
			name:     "removed priority class is cleared once every pod runs without it",
			existing: "high-priority",
			ms:       newMSWithPriorityClasses([2]*string{nil, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{newGroupPod(ms, "p0", "role0", "", 0)}
			},
			expected:     "",
			expectUpdate: true,
		},
		{
			name:     "disagreeing roles clear the priority class once their pods match them",
			existing: "high-priority",
			ms:       newMSWithPriorityClasses([2]*string{high, nil}, [2]*string{low, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					newGroupPod(ms, "p0", "role0", "high-priority", 10000),
					newGroupPod(ms, "p1", "role1", "low-priority", 100),
				}
			},
			expected:     "",
			expectUpdate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pods []*corev1.Pod
			if tt.pods != nil {
				pods = tt.pods(tt.ms)
			}
			existing := existingPodGroupFor(tt.ms, tt.existing)
			if tt.external {
				existing = externalPodGroupFor(tt.ms, tt.existing)
			}
			mgr, client := newPriorityTestManager(t, existing, pods, nil)

			require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), existing, tt.ms))
			if tt.expectUpdate {
				require.Len(t, client.Actions(), 1)
			} else {
				require.Empty(t, client.Actions())
			}

			pg, err := client.SchedulingV1beta1().PodGroups(tt.ms.Namespace).Get(context.Background(), "test-pg", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.expected, pg.Spec.PriorityClassName)
			assertManagedPriorityClassName(t, pg, tt.external && tt.expected == tt.existing)
		})
	}
}

// assertManagedPriorityClassName checks that the PodGroup records its priority class as set by
// Kthena exactly when it has one that Kthena set.
func assertManagedPriorityClassName(t *testing.T, pg *schedulingv1beta1.PodGroup, external bool) {
	t.Helper()
	managed, ok := pg.Annotations[managedPriorityClassNameAnnotationKey]
	if external || pg.Spec.PriorityClassName == "" {
		assert.False(t, ok, "unexpected %s annotation %q", managedPriorityClassNameAnnotationKey, managed)
		return
	}
	assert.Equal(t, pg.Spec.PriorityClassName, managed)
}

// TestManagedPriorityClassNameLifecycle verifies that Kthena clears only a priority class it set:
// a value someone else wrote over Kthena's is kept, and the record of Kthena's value is backfilled
// when the PodGroup already carries the templates' priority class.
func TestManagedPriorityClassNameLifecycle(t *testing.T) {
	high := ptr.To("high-priority")

	t.Run("value written over Kthena's is kept when templates drop theirs", func(t *testing.T) {
		ms := newMSWithPriorityClasses([2]*string{nil, nil})
		existing := existingPodGroupFor(ms, "high-priority")
		existing.Spec.PriorityClassName = "operator-priority"
		mgr, client := newPriorityTestManager(t, existing, nil, nil)

		require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), existing, ms))
		pg, err := client.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), "test-pg", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "operator-priority", pg.Spec.PriorityClassName)
		assertManagedPriorityClassName(t, pg, true)
	})

	t.Run("matching value without a record is adopted, then cleared on removal", func(t *testing.T) {
		ms := newMSWithPriorityClasses([2]*string{high, nil})
		existing := externalPodGroupFor(ms, "high-priority")
		mgr, client := newPriorityTestManager(t, existing, nil, nil)

		require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), existing, ms))
		require.Len(t, client.Actions(), 1, "recording the managed value must issue an UPDATE")
		pg, err := client.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), "test-pg", metav1.GetOptions{})
		require.NoError(t, err)
		assertManagedPriorityClassName(t, pg, false)

		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		require.NoError(t, indexer.Add(pg))
		mgr.PodGroupLister = volcanoschedulerlister.NewPodGroupLister(indexer)
		require.NoError(t, mgr.updatePodGroupIfNeeded(context.Background(), pg, newMSWithPriorityClasses([2]*string{nil, nil})))
		cleared, err := client.SchedulingV1beta1().PodGroups(ms.Namespace).Get(context.Background(), "test-pg", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Empty(t, cleared.Spec.PriorityClassName)
		assertManagedPriorityClassName(t, cleared, false)
	})
}

// TestPodGroupPriorityClassNameDuringRollout verifies that while a ServingGroup still runs pods of
// an older template, its PodGroup carries the priority class of its highest-priority running pod.
// Lowering a priority therefore never exposes pods that are still serving at the old priority, and
// raising one protects the new pods as soon as they run.
func TestPodGroupPriorityClassNameDuringRollout(t *testing.T) {
	high, low := ptr.To("high-priority"), ptr.To("low-priority")
	otherMS := newMinimalMS("")
	otherMS.UID = types.UID("uid-other")

	terminating := func(pod *corev1.Pod) *corev1.Pod {
		pod.DeletionTimestamp = ptr.To(metav1.Now())
		return pod
	}

	tests := []struct {
		name     string
		existing *string
		ms       *workloadv1alpha1.ModelServing
		pods     func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod
		expected string
	}{
		{
			name:     "lowering keeps the old priority while old pods still run",
			existing: high,
			ms:       newMSWithPriorityClasses([2]*string{low, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					newGroupPod(ms, "old", "role0", "high-priority", 10000),
					newGroupPod(ms, "new", "role0", "low-priority", 100),
				}
			},
			expected: "high-priority",
		},
		{
			name:     "lowering applies once the old pods are gone",
			existing: high,
			ms:       newMSWithPriorityClasses([2]*string{low, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{newGroupPod(ms, "new", "role0", "low-priority", 100)}
			},
			expected: "low-priority",
		},
		{
			name:     "terminating old pods do not hold the old priority",
			existing: high,
			ms:       newMSWithPriorityClasses([2]*string{low, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					terminating(newGroupPod(ms, "old", "role0", "high-priority", 10000)),
					newGroupPod(ms, "new", "role0", "low-priority", 100),
				}
			},
			expected: "low-priority",
		},
		{
			name:     "removing keeps the old priority while old pods still run",
			existing: high,
			ms:       newMSWithPriorityClasses([2]*string{nil, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					newGroupPod(ms, "old", "role0", "high-priority", 10000),
					newGroupPod(ms, "new", "role0", "", 0),
				}
			},
			expected: "high-priority",
		},
		{
			name:     "raising protects the new pods as soon as they run",
			existing: low,
			ms:       newMSWithPriorityClasses([2]*string{high, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					newGroupPod(ms, "old", "role0", "low-priority", 100),
					newGroupPod(ms, "new", "role0", "high-priority", 10000),
				}
			},
			expected: "high-priority",
		},
		{
			name:     "role-by-role rollout with an old template still projected for the role",
			existing: high,
			// The controller may project the old template while the role has both revisions.
			ms: newMSWithPriorityClasses([2]*string{high, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					newGroupPod(ms, "old", "role0", "high-priority", 10000),
					newGroupPod(ms, "new", "role0", "low-priority", 100),
				}
			},
			expected: "high-priority",
		},
		{
			name:     "pods owned by another ModelServing are ignored",
			existing: high,
			ms:       newMSWithPriorityClasses([2]*string{low, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					newGroupPod(otherMS, "foreign", "role0", "high-priority", 10000),
					newGroupPod(ms, "new", "role0", "low-priority", 100),
				}
			},
			expected: "low-priority",
		},
		{
			name:     "pods of a role no longer in the template hold their priority",
			existing: high,
			ms:       newMSWithPriorityClasses([2]*string{low, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{
					newGroupPod(ms, "removed-role", "gone", "high-priority", 10000),
					newGroupPod(ms, "new", "role0", "low-priority", 100),
				}
			},
			expected: "high-priority",
		},
		{
			name: "a new PodGroup for a group with old pods carries their priority",
			ms:   newMSWithPriorityClasses([2]*string{low, nil}),
			pods: func(ms *workloadv1alpha1.ModelServing) []*corev1.Pod {
				return []*corev1.Pod{newGroupPod(ms, "old", "role0", "high-priority", 10000)}
			},
			expected: "high-priority",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var existing *schedulingv1beta1.PodGroup
			if tt.existing != nil {
				existing = existingPodGroupFor(tt.ms, *tt.existing)
			}
			mgr, client := newPriorityTestManager(t, existing, tt.pods(tt.ms), nil)

			err, _ := mgr.CreateOrUpdatePodGroup(context.Background(), tt.ms, "test-pg")
			require.NoError(t, err)

			pg, err := client.SchedulingV1beta1().PodGroups(tt.ms.Namespace).Get(context.Background(), "test-pg", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.expected, pg.Spec.PriorityClassName)
		})
	}
}

// TestPodGroupPriorityClassNamePodListError verifies that a failure to list the group's pods
// fails the sync instead of guessing a priority.
func TestPodGroupPriorityClassNamePodListError(t *testing.T) {
	ms := newMSWithPriorityClasses([2]*string{ptr.To("low-priority"), nil})
	listErr := errors.New("informer not synced")

	t.Run("create", func(t *testing.T) {
		mgr, client := newPriorityTestManager(t, nil, nil, listErr)
		require.ErrorIs(t, mgr.createPodGroup(context.Background(), ms, "test-pg"), listErr)
		require.Empty(t, client.Actions())
	})

	t.Run("update", func(t *testing.T) {
		existing := existingPodGroupFor(ms, "high-priority")
		mgr, client := newPriorityTestManager(t, existing, nil, listErr)
		require.ErrorIs(t, mgr.updatePodGroupIfNeeded(context.Background(), existing, ms), listErr)
		require.Empty(t, client.Actions())
	})
}
