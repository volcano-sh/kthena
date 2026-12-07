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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	volcanoclient "volcano.sh/apis/pkg/client/clientset/versioned"
	volcanoinformers "volcano.sh/apis/pkg/client/informers/externalversions"
	volcanoschedulerlister "volcano.sh/apis/pkg/client/listers/scheduling/v1beta1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const (
	// enqueueAfter is the time duration to wait to re-enqueue.
	enqueueAfter = 1 * time.Second

	podGroupCRDName = "podgroups.scheduling.volcano.sh"
	groupNameKey    = "GroupName"

	// managedPriorityClassNameAnnotationKey records the priority class Kthena last set on a
	// PodGroup, so Kthena only clears a priority class it set itself and keeps one set by
	// someone else.
	managedPriorityClassNameAnnotationKey = "modelserving.volcano.sh/managed-priority-class-name"
)

var errPodGroupInformerNotInitialized = errors.New("PodGroup informer is not initialized")

// Manager manages PodGroups for gang scheduling
type Manager struct {
	kubeClient                   kubernetes.Interface
	volcanoClient                volcanoclient.Interface
	hasPodGroupCRD               atomic.Bool
	hasSubGroupPolicy            atomic.Bool
	podGroupInformerInitCallback func(cache.SharedIndexInformer)

	CrdInformer cache.SharedIndexInformer

	lock                   sync.Mutex
	PodGroupInformer       cache.SharedIndexInformer
	PodGroupLister         volcanoschedulerlister.PodGroupLister
	podGroupInformerCancel context.CancelFunc

	// groupPodsLister lists the pods of a ServingGroup by namespace and group name.
	groupPodsLister func(namespace, groupName string) ([]*corev1.Pod, error)
}

// NewManager creates a new gang scheduling manager
func NewManager(kubeClient kubernetes.Interface, volcanoClient volcanoclient.Interface, apiextClient apiextclient.Interface, podGroupInformerInitCallback func(cache.SharedIndexInformer)) *Manager {
	newManager := Manager{
		kubeClient:                   kubeClient,
		volcanoClient:                volcanoClient,
		podGroupInformerInitCallback: podGroupInformerInitCallback,
	}

	newManager.hasPodGroupCRD.Store(false)
	newManager.hasSubGroupPolicy.Store(false)

	crd, err := apiextClient.ApiextensionsV1().CustomResourceDefinitions().Get(
		context.TODO(),
		podGroupCRDName,
		metav1.GetOptions{},
	)

	if err != nil {
		if apierrors.IsNotFound(err) {
			newManager.hasPodGroupCRD.Store(false)
			// If PodGroup CRD is not found, we can safely assume that
			// gang scheduling is not supported.
			newManager.hasSubGroupPolicy.Store(false)
		} else {
			klog.Errorf("failed to get PodGroup CRD: %v", err)
		}
	} else {
		newManager.handlePodGroupCRDChange(crd, false)
	}

	// Set up a shared informer factory for CustomResourceDefinitions,
	// configured to watch only the PodGroup CRD by name
	factory := apiextinformers.NewSharedInformerFactoryWithOptions(
		apiextClient,
		0,
		apiextinformers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.FieldSelector = "metadata.name=" + podGroupCRDName
		}),
	)
	crdInformer := factory.Apiextensions().V1().CustomResourceDefinitions().Informer()
	_, _ = crdInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			crd := obj.(*apiextv1.CustomResourceDefinition)
			newManager.handlePodGroupCRDChange(crd, false)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			newCrd, ok := newObj.(*apiextv1.CustomResourceDefinition)
			if !ok {
				klog.Error("failed to parse newCrd type when update CustomResourceDefinition")
				return
			}
			_, ok = oldObj.(*apiextv1.CustomResourceDefinition)
			if !ok {
				klog.Error("failed to parse curCrd type when update CustomResourceDefinition")
				return
			}

			newManager.handlePodGroupCRDChange(newCrd, false)
		},
		DeleteFunc: newManager.handlePodGroupCRDDelete,
	})

	newManager.CrdInformer = crdInformer

	return &newManager
}

func (m *Manager) handlePodGroupCRDDelete(obj interface{}) {
	crd, ok := obj.(*apiextv1.CustomResourceDefinition)
	if !ok {
		tombstone, tombstoneOK := obj.(cache.DeletedFinalStateUnknown)
		if !tombstoneOK {
			klog.Errorf("failed to parse CustomResourceDefinition type when deleting: %#v", obj)
			return
		}

		crd, ok = tombstone.Obj.(*apiextv1.CustomResourceDefinition)
		if !ok {
			klog.Errorf("failed to parse CustomResourceDefinition from tombstone: %#v", tombstone.Obj)
			return
		}
	}

	m.handlePodGroupCRDChange(crd, true)
}

func (m *Manager) HasPodGroupCRD() bool {
	return m.hasPodGroupCRD.Load()
}

func (m *Manager) GetPodGroupInformer() cache.SharedIndexInformer {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.PodGroupInformer
}

func (m *Manager) GetPodGroupLister() volcanoschedulerlister.PodGroupLister {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.PodGroupLister
}

func (m *Manager) Run(parentCtx context.Context) error {
	if m.CrdInformer == nil {
		return fmt.Errorf("CRD informer is not initialized")
	}
	go m.CrdInformer.RunWithContext(parentCtx)
	if !cache.WaitForCacheSync(parentCtx.Done(), m.CrdInformer.HasSynced) {
		return fmt.Errorf("failed to sync PodGroup CRD informer cache")
	}
	if !m.hasPodGroupCRD.Load() {
		klog.Info("PodGroup CRD is not found, skipping PodGroup informer initialization")
		return nil
	}

	return m.initPodGroupInformer()
}

func (m *Manager) initPodGroupInformer() error {
	m.lock.Lock()
	defer m.lock.Unlock()

	if m.PodGroupInformer != nil {
		return nil
	}

	if m.volcanoClient == nil {
		return fmt.Errorf("volcano client is not initialized")
	}

	factory := volcanoinformers.NewSharedInformerFactory(m.volcanoClient, 0)
	pgInformer := factory.Scheduling().V1beta1().PodGroups()
	if err := pgInformer.Informer().AddIndexers(cache.Indexers{
		groupNameKey: utils.GroupNameIndexFunc,
	}); err != nil {
		return fmt.Errorf("cannot create podGroup Informer Index, err: %v", err)
	}
	m.PodGroupInformer = pgInformer.Informer()
	m.PodGroupLister = pgInformer.Lister()

	if m.podGroupInformerInitCallback != nil {
		m.podGroupInformerInitCallback(m.PodGroupInformer)
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.podGroupInformerCancel = cancel

	go m.PodGroupInformer.RunWithContext(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), m.PodGroupInformer.HasSynced) {
		return fmt.Errorf("failed to sync PodGroup informer cache")
	}
	return nil
}

func (m *Manager) stopPodGroupInformer() {
	m.lock.Lock()
	defer m.lock.Unlock()

	if m.podGroupInformerCancel != nil {
		m.podGroupInformerCancel()
		m.podGroupInformerCancel = nil
		m.PodGroupInformer = nil
		m.PodGroupLister = nil
	}
}

// CreateOrUpdatePodGroup creates a PodGroup for the given ServingGroup if it doesn't exist,
// or updates it if it does.
// Returns an error and a requeue duration if there is an error.
func (m *Manager) CreateOrUpdatePodGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, pgName string) (error, time.Duration) {
	if !m.shouldCreatePodGroup(ms) {
		return nil, 0
	}

	podGroupLister := m.GetPodGroupLister()
	if podGroupLister == nil {
		return errPodGroupInformerNotInitialized, enqueueAfter
	}
	podGroup, err := podGroupLister.PodGroups(ms.Namespace).Get(pgName)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get PodGroup %s: %v", pgName, err), 0
		}
		return m.createPodGroup(ctx, ms, pgName), 0
	}

	if !utils.IsOwnedByModelServingWithUID(podGroup, ms.UID) {
		return fmt.Errorf("PodGroup %s is not owned by ModelServing %s", pgName, ms.Name), enqueueAfter
	}

	return m.updatePodGroupIfNeeded(ctx, podGroup, ms), 0
}

// shouldCreatePodGroup checks if gang scheduling or networkTopology scheduling is enabled for the ModelServing.
// These advanced scheduling features are only effective when used with the "volcano" scheduler.
func (m *Manager) shouldCreatePodGroup(ms *workloadv1alpha1.ModelServing) bool {
	// If PodGroup CRD is not present, gang scheduling is not supported.
	if !m.hasPodGroupCRD.Load() {
		return false
	}

	// Check if scheduler is volcano
	return ms.Spec.SchedulerName == "volcano"
}

// extractQueueName extracts the volcano queue name from the ModelServing's own annotations.
// Returns the queue name if the annotation scheduling.volcano.sh/queue-name is set, otherwise returns an empty string.
func extractQueueName(ms *workloadv1alpha1.ModelServing) string {
	if ms == nil {
		return ""
	}

	return ms.Annotations[schedulingv1beta1.QueueNameAnnotationKey]
}

// rolePriorityClassNames returns, for each role that has pods, the priority classes its pod
// templates use: the entry template's, and the worker template's when the role has workers.
func rolePriorityClassNames(ms *workloadv1alpha1.ModelServing) map[string]sets.Set[string] {
	classNames := make(map[string]sets.Set[string], len(ms.Spec.Template.Roles))
	for _, role := range ms.Spec.Template.Roles {
		// A role scaled to zero has no pods in the gang.
		if role.Replicas != nil && *role.Replicas == 0 {
			continue
		}
		names := sets.New(role.EntryTemplate.Spec.PriorityClassName)
		if role.WorkerTemplate != nil && role.WorkerReplicas > 0 {
			names.Insert(role.WorkerTemplate.Spec.PriorityClassName)
		}
		classNames[role.Name] = names
	}
	return classNames
}

// extractPriorityClassName returns the priority class shared by every pod template of the
// ServingGroup. Volcano takes a gang's priority from PodGroup.Spec.PriorityClassName rather than
// from its pods, so the PodGroup must carry the pods' priority class for priority-based
// preemption to protect it. Returns an empty string, which Volcano treats as the cluster's
// default priority, when no template sets one or when the templates disagree, since a single
// PodGroup priority cannot represent pods of different priorities.
func extractPriorityClassName(ms *workloadv1alpha1.ModelServing) string {
	if ms == nil {
		return ""
	}

	all := sets.New[string]()
	for _, names := range rolePriorityClassNames(ms) {
		all = all.Union(names)
	}
	if all.Len() != 1 {
		if all.Len() > 1 {
			klog.V(2).Infof("ModelServing %s/%s pod templates use different priority classes, leaving PodGroup priorityClassName unset", ms.Namespace, ms.Name)
		}
		return ""
	}
	name, _ := all.PopAny()
	return name
}

// podGroupPriorityClassName returns the priority class the ServingGroup's PodGroup should carry.
// Once every running pod of the group matches the pod templates, that is extractPriorityClassName.
// While a rollout still runs pods of an older template, it is instead the priority class of the
// highest-priority running pod, so the PodGroup's priority never drops below a pod that is still
// serving, and pods that already carry a higher priority are protected as soon as they run.
func (m *Manager) podGroupPriorityClassName(ms *workloadv1alpha1.ModelServing, podGroupName string) (string, error) {
	desired := extractPriorityClassName(ms)
	if m.groupPodsLister == nil {
		return desired, nil
	}

	pods, err := m.groupPodsLister(ms.Namespace, podGroupName)
	if err != nil {
		return "", fmt.Errorf("failed to list pods of PodGroup %s: %w", podGroupName, err)
	}

	templateClassNames := rolePriorityClassNames(ms)
	var highest *corev1.Pod
	converged := true
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil || !utils.IsOwnedByModelServingWithUID(pod, ms.UID) {
			continue
		}
		if names, ok := templateClassNames[pod.Labels[workloadv1alpha1.RoleLabelKey]]; !ok || !names.Has(pod.Spec.PriorityClassName) {
			converged = false
		}
		if highest == nil || ptr.Deref(pod.Spec.Priority, 0) > ptr.Deref(highest.Spec.Priority, 0) {
			highest = pod
		}
	}
	if converged {
		return desired, nil
	}

	klog.V(2).Infof("PodGroup %s/%s has pods from an older template, using priority class %q of its highest-priority pod %s until they are replaced",
		ms.Namespace, podGroupName, highest.Spec.PriorityClassName, highest.Name)
	return highest.Spec.PriorityClassName, nil
}

// setPodGroupPriorityClassName sets the PodGroup's priority class to priorityClassName and records
// it as set by Kthena. An empty priorityClassName clears the priority class only when Kthena set
// the current one; a priority class set by someone else is kept.
func setPodGroupPriorityClassName(podGroup *schedulingv1beta1.PodGroup, priorityClassName string) {
	if priorityClassName != "" {
		podGroup.Spec.PriorityClassName = priorityClassName
		if podGroup.Annotations == nil {
			podGroup.Annotations = map[string]string{}
		}
		podGroup.Annotations[managedPriorityClassNameAnnotationKey] = priorityClassName
		return
	}

	managed, ok := podGroup.Annotations[managedPriorityClassNameAnnotationKey]
	if !ok {
		return
	}
	if podGroup.Spec.PriorityClassName == managed {
		podGroup.Spec.PriorityClassName = ""
	}
	delete(podGroup.Annotations, managedPriorityClassNameAnnotationKey)
}

// SetGroupPodsLister sets how the Manager lists the pods of a ServingGroup, given the namespace
// and the ServingGroup (PodGroup) name. It must be set before the Manager is used. Without it,
// PodGroups take their priority class from the pod templates alone.
func (m *Manager) SetGroupPodsLister(lister func(namespace, groupName string) ([]*corev1.Pod, error)) {
	m.groupPodsLister = lister
}

// createPodGroup creates a PodGroup for group-level gang scheduling
func (m *Manager) createPodGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, podGroupName string) error {
	// Calculate total pods and resources for this ServingGroup
	// minMember: total pods across all roles
	// minRoleMember: map of roleName to number of pods in that role
	// minResources: aggregated resource requirements of all pods in the ServingGroup
	minMember, minRoleMember, minResources := m.calculateRequirements(ms)

	podGroup := &schedulingv1beta1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podGroupName,
			Namespace: ms.Namespace,
			Labels: map[string]string{
				workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
				workloadv1alpha1.GroupNameLabelKey:        podGroupName,
			},
			Annotations: map[string]string{
				schedulingv1beta1.KubeGroupNameAnnotationKey: podGroupName,
			},
			OwnerReferences: m.buildOwnerReference(ms),
		},
		Spec: schedulingv1beta1.PodGroupSpec{
			MinMember:    int32(minMember),
			MinResources: &minResources,
		},
	}

	// Inherit queue name from ModelServing annotations if configured.
	if queue := extractQueueName(ms); queue != "" {
		podGroup.Spec.Queue = queue
	}

	// Inherit the pods' priority class so Volcano schedules and preempts the gang at their priority.
	priorityClassName, err := m.podGroupPriorityClassName(ms, podGroupName)
	if err != nil {
		return err
	}
	setPodGroupPriorityClassName(podGroup, priorityClassName)

	syncPodGroupNetworkTopology(ms, &podGroup.Spec)

	if m.hasSubGroupPolicy.Load() {
		podGroup = appendSubGroupPolicy(ms, podGroup, minRoleMember)
	}

	_, err = m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace).Create(ctx, podGroup, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	klog.V(2).Infof("Created PodGroup %s for group-level gang scheduling", podGroupName)
	return nil
}

// To build ownerReferences of PodGroup
func (m *Manager) buildOwnerReference(ms *workloadv1alpha1.ModelServing) []metav1.OwnerReference {
	return []metav1.OwnerReference{
		{
			APIVersion: workloadv1alpha1.GroupVersion.String(),
			Kind:       workloadv1alpha1.ModelServingKind.Kind,
			Name:       ms.Name,
			UID:        ms.UID,
			Controller: ptr.To(true),
		},
	}
}

// calculateRequirements calculates requirements for role-level gang scheduling
func (m *Manager) calculateRequirements(ms *workloadv1alpha1.ModelServing) (int, map[string]int32, corev1.ResourceList) {
	minMember := 0
	minRoleMember := make(map[string]int32)
	minResources := corev1.ResourceList{}

	// For role-level, only include roles up to MinRoleReplicas limit
	for _, role := range ms.Spec.Template.Roles {
		roleReplicas := int(*role.Replicas)
		minRoleReplicas := roleReplicas // Default to all replicas

		if ms.Spec.Template.GangPolicy != nil && ms.Spec.Template.GangPolicy.MinRoleReplicas != nil {
			if minReplicas, exists := ms.Spec.Template.GangPolicy.MinRoleReplicas[role.Name]; exists {
				minRoleReplicas = min(int(minReplicas), minRoleReplicas)
			}
		}

		// Only include role replicas up to the minimum required
		podsPerRole := 1 + int(role.WorkerReplicas) // entry + workers
		minMember = minMember + (podsPerRole * minRoleReplicas)

		if m.hasSubGroupPolicy.Load() {
			minRoleMember[role.Name] = int32(podsPerRole)
		}

		// Aggregate resources
		minResources = m.aggregateResources(minResources, &role.EntryTemplate.Spec, minRoleReplicas)
		if role.WorkerTemplate != nil {
			for i := 0; i < int(role.WorkerReplicas); i++ {
				minResources = m.aggregateResources(minResources, &role.WorkerTemplate.Spec, minRoleReplicas)
			}
		}
	}
	return minMember, minRoleMember, minResources
}

// aggregateResources aggregates resource requirements from a pod spec
func (m *Manager) aggregateResources(total corev1.ResourceList, podSpec *corev1.PodSpec, replicas int) corev1.ResourceList {
	if total == nil {
		total = corev1.ResourceList{}
	}

	for _, container := range podSpec.Containers {
		for resourceName, quantity := range container.Resources.Requests {
			quantityCopy := quantity.DeepCopy()
			quantityCopy.Mul(int64(replicas))

			if existing, exists := total[resourceName]; exists {
				existing.Add(quantityCopy)
				total[resourceName] = existing
			} else {
				total[resourceName] = quantityCopy
			}
		}
	}

	return total
}

// GenerateTaskName generates task name
func (m *Manager) GenerateTaskName(roleName string, roleIndex int) string {
	return fmt.Sprintf("%s-%d", roleName, roleIndex)
}

// getExistingPodGroups gets existing PodGroups for a ModelServing
func (m *Manager) getExistingPodGroups(ctx context.Context, ms *workloadv1alpha1.ModelServing) (map[string]*schedulingv1beta1.PodGroup, error) {
	selector := labels.SelectorFromSet(map[string]string{
		workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
	})

	if podGroupLister := m.GetPodGroupLister(); podGroupLister != nil {
		podGroups, err := podGroupLister.PodGroups(ms.Namespace).List(selector)
		if err != nil {
			return nil, err
		}

		result := make(map[string]*schedulingv1beta1.PodGroup, len(podGroups))
		for _, pg := range podGroups {
			result[pg.Name] = pg
		}

		return result, nil
	}

	podGroupList, err := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector.String(),
	})
	if err != nil {
		return nil, err
	}

	result := make(map[string]*schedulingv1beta1.PodGroup, len(podGroupList.Items))
	for i := range podGroupList.Items {
		pg := &podGroupList.Items[i]
		result[pg.Name] = pg
	}

	return result, nil
}

// updatePodGroupIfNeeded updates a PodGroup if needed for group-level scheduling
func (m *Manager) updatePodGroupIfNeeded(ctx context.Context, existing *schedulingv1beta1.PodGroup, ms *workloadv1alpha1.ModelServing) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Get latest podgroup from informer store
		podGroupLister := m.GetPodGroupLister()
		if podGroupLister == nil {
			return errPodGroupInformerNotInitialized
		}
		currentPodGroup, getErr := podGroupLister.PodGroups(existing.GetNamespace()).Get(existing.GetName())
		if getErr != nil {
			return getErr
		}

		// Calculate current requirements
		minMember, minRoleMember, minResources := m.calculateRequirements(ms)

		updated := currentPodGroup.DeepCopy()
		updated.Spec.MinMember = int32(minMember)
		updated.Spec.MinResources = &minResources

		// Preserve the server-assigned queue unless ModelServing explicitly overrides it.
		if queue := extractQueueName(ms); queue != "" {
			updated.Spec.Queue = queue
		}

		// Sync the pods' priority class. This also fixes PodGroups created without one, and
		// clears one Kthena set when the templates no longer set one.
		priorityClassName, err := m.podGroupPriorityClassName(ms, currentPodGroup.Name)
		if err != nil {
			return err
		}
		setPodGroupPriorityClassName(updated, priorityClassName)

		syncPodGroupNetworkTopology(ms, &updated.Spec)

		// Apply network topology policy
		if m.hasSubGroupPolicy.Load() {
			updated = appendSubGroupPolicy(ms, updated, minRoleMember)
		}

		if hasPodGroupChanged(currentPodGroup, updated) ||
			currentPodGroup.Annotations[managedPriorityClassNameAnnotationKey] != updated.Annotations[managedPriorityClassNameAnnotationKey] {
			_, err := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace).Update(ctx, updated, metav1.UpdateOptions{})
			if err != nil {
				return err
			}
			klog.V(2).Infof("Updated PodGroup %s for group-level gang scheduling", currentPodGroup.Name)
		}

		return nil
	})
}

func (m *Manager) DeletePodGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName string) error {
	if !m.hasPodGroupCRD.Load() {
		return nil
	}

	if err := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace).Delete(ctx, servingGroupName, metav1.DeleteOptions{}); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// cleanupPodGroups cleans up all PodGroups for a ModelServing
func (m *Manager) CleanupPodGroups(ctx context.Context, ms *workloadv1alpha1.ModelServing) error {
	existingPodGroups, err := m.getExistingPodGroups(ctx, ms)
	if err != nil {
		return fmt.Errorf("failed to get existing PodGroups for cleanup: %v", err)
	}

	for _, podGroup := range existingPodGroups {
		err := m.volcanoClient.SchedulingV1beta1().PodGroups(ms.Namespace).Delete(ctx, podGroup.Name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete PodGroup %s: %v", podGroup.Name, err)
		}
		klog.V(2).Infof("Deleted PodGroup %s (gang scheduling disabled)", podGroup.Name)
	}

	return nil
}

// calculateRequiredRoleNames is used in Role scale up scenario to get the roleName list that need scale up.
// Therefore, the default value for `expectedReplicas` is greater than `length(RoleList)`.
// Or the Role update scenario. (This scenario is This scenario is relatively rare. Since it is not permitted to modify an already configured gangPolicy,
// and in practical applications, the workerReplicas within a deployed role are rarely altered.)
func calculateRequiredRoleNames(expectedReplicas int, existRoleList []datastore.Role, roleName string) []datastore.Role {
	maxIndex := -1
	if len(existRoleList) > 0 {
		// As the existRoleList is already sorted in ascending order by index, the maxIndex represents the index of the last role.
		_, maxIndex = utils.GetParentNameAndOrdinal(existRoleList[len(existRoleList)-1].Name)
	}

	toCreate := expectedReplicas - len(existRoleList)
	if toCreate <= 0 {
		return existRoleList
	}

	for i := 0; i < toCreate; i++ {
		newIndex := maxIndex + 1 + i
		existRoleList = append(existRoleList, datastore.Role{
			Name: utils.GenerateRoleID(roleName, newIndex),
		})
	}
	return existRoleList
}

// AnnotatePodWithPodGroup annotates a pod with the appropriate PodGroup information
func (m *Manager) AnnotatePodWithPodGroup(pod *corev1.Pod, ms *workloadv1alpha1.ModelServing, groupName, taskName string) {
	if !m.shouldCreatePodGroup(ms) {
		return
	}

	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}

	// Add volcano annotation
	pod.Annotations[schedulingv1beta1.KubeGroupNameAnnotationKey] = groupName
	pod.Annotations[batchv1alpha1.TaskSpecKey] = taskName
}

// Helper function to handle PodGroup CRD changes
func (m *Manager) handlePodGroupCRDChange(crd *apiextv1.CustomResourceDefinition, isDeleted bool) {
	if isDeleted {
		klog.Info("[CRD Deleted] PodGroup CRD removed")
		m.hasPodGroupCRD.Store(false)
		m.hasSubGroupPolicy.Store(false)
		m.stopPodGroupInformer()
		return
	}

	if m.volcanoClient == nil {
		klog.Warning("PodGroup CRD detected but volcano client is not initialized; disabling PodGroup support")
		m.hasPodGroupCRD.Store(false)
		m.hasSubGroupPolicy.Store(false)
		return
	}

	klog.Info("PodGroup CRD detected")
	m.hasPodGroupCRD.Store(true)
	if podGroupCRDHasSubGroup(crd) {
		klog.Info("PodGroup CRD has subGroupPolicy feature")
		m.hasSubGroupPolicy.Store(true)
	} else {
		klog.Info("PodGroup CRD does not have subGroupPolicy feature")
		m.hasSubGroupPolicy.Store(false)
	}

	if initErr := m.initPodGroupInformer(); initErr != nil {
		klog.Errorf("failed to initialize PodGroup informer: %v", initErr)
		m.stopPodGroupInformer()
	}
}

func podGroupCRDHasSubGroup(crd *apiextv1.CustomResourceDefinition) bool {
	if crd == nil {
		return false
	}

	for _, version := range crd.Spec.Versions {
		schema := version.Schema
		if schema == nil || schema.OpenAPIV3Schema == nil {
			continue
		}

		specProps, ok := schema.OpenAPIV3Schema.Properties["spec"]
		if !ok {
			continue
		}

		if _, ok := specProps.Properties["subGroupPolicy"]; ok {
			return true
		}
	}
	return false
}

// syncPodGroupNetworkTopology sets or clears PodGroup group-level NetworkTopology
// from ModelServing spec.template.networkTopology.groupPolicy.
func syncPodGroupNetworkTopology(ms *workloadv1alpha1.ModelServing, spec *schedulingv1beta1.PodGroupSpec) {
	if ms.Spec.Template.NetworkTopology != nil && ms.Spec.Template.NetworkTopology.GroupPolicy != nil {
		spec.NetworkTopology = ms.Spec.Template.NetworkTopology.GroupPolicy
		return
	}
	spec.NetworkTopology = nil
}

func hasPodGroupChanged(current, updated *schedulingv1beta1.PodGroup) bool {
	return !apiequality.Semantic.DeepEqual(current.Spec, updated.Spec)
}

func appendSubGroupPolicy(ms *workloadv1alpha1.ModelServing, podGroup *schedulingv1beta1.PodGroup, minRoleMember map[string]int32) *schedulingv1beta1.PodGroup {
	subGroupPolicy := make([]schedulingv1beta1.SubGroupPolicySpec, 0, len(minRoleMember))
	for _, role := range ms.Spec.Template.Roles {
		roleReplicas := int(*role.Replicas)
		minRoleReplicas := roleReplicas

		if ms.Spec.Template.GangPolicy != nil && ms.Spec.Template.GangPolicy.MinRoleReplicas != nil {
			if minReplicas, exists := ms.Spec.Template.GangPolicy.MinRoleReplicas[role.Name]; exists {
				minRoleReplicas = int(minReplicas)
			}
		}

		minReplicas := min(minRoleReplicas, roleReplicas)
		minSubgroupSize := minRoleMember[role.Name]
		subGroupPolicy = append(subGroupPolicy, schedulingv1beta1.SubGroupPolicySpec{
			Name: role.Name,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
					workloadv1alpha1.RoleLabelKey:             role.Name,
				},
			},
			MatchLabelKeys: []string{workloadv1alpha1.RoleIDKey},
			SubGroupSize:   &minSubgroupSize,
			MinSubGroups:   ptr.To(int32(minReplicas)),
		})
	}

	if ms.Spec.Template.NetworkTopology != nil {
		// set SubGroupPolicy if configured in ModelServing
		if ms.Spec.Template.NetworkTopology.RolePolicy != nil {
			for i := range subGroupPolicy {
				subGroupPolicy[i].NetworkTopology = ms.Spec.Template.NetworkTopology.RolePolicy
			}
		}
	}
	podGroup.Spec.SubGroupPolicy = subGroupPolicy
	return podGroup
}
