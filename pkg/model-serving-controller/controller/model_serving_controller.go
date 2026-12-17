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
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextClientSet "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	volcano "volcano.sh/apis/pkg/client/clientset/versioned"

	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	informersv1alpha1 "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	listerv1alpha1 "github.com/volcano-sh/kthena/client-go/listers/workload/v1alpha1"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/bootstrap"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/datastore"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/podgroupmanager"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

const (
	// enqueueAfter is the time duration to wait to re-enqueue:
	enqueueAfter = 1 * time.Second

	GroupNameKey = "GroupName"
	RoleIDKey    = "RoleID"
)

// PodGroupManager is the interface for managing PodGroups.
// This interface allows for dependency injection in tests.
type PodGroupManager interface {
	CreateOrUpdatePodGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, pgName string) (error, time.Duration)
	DeletePodGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName string) error
	CleanupPodGroups(ctx context.Context, ms *workloadv1alpha1.ModelServing) error
	HasPodGroupCRD() bool
	GetPodGroupInformer() cache.SharedIndexInformer
	Run(parentCtx context.Context) error
	GenerateTaskName(roleName string, roleIndex int) string
	AnnotatePodWithPodGroup(pod *corev1.Pod, ms *workloadv1alpha1.ModelServing, groupName, taskName string)
}

type podGracePeriodKey struct {
	types.NamespacedName
	UID types.UID
}

func getPodGracePeriodKey(pod *corev1.Pod) podGracePeriodKey {
	return podGracePeriodKey{
		NamespacedName: utils.GetNamespaceName(pod),
		UID:            pod.UID,
	}
}

type ModelServingController struct {
	kubeClientSet      kubernetes.Interface
	modelServingClient clientset.Interface

	syncHandler           func(ctx context.Context, msKey string) error
	podGroupManager       PodGroupManager
	podsLister            listerv1.PodLister
	podsInformer          cache.SharedIndexInformer
	servicesLister        listerv1.ServiceLister
	servicesInformer      cache.SharedIndexInformer
	modelServingLister    listerv1alpha1.ModelServingLister
	modelServingsInformer cache.SharedIndexInformer

	// nolint
	workqueue       workqueue.RateLimitingInterface
	store           datastore.Store
	graceMap        sync.Map    // key: podGracePeriodKey, value:time
	initialSync     atomic.Bool // indicates whether the initial sync has been completed
	pluginsRegistry *plugins.Registry
	recorder        record.EventRecorder
	podDeletions    sync.Map // key: auxiliaryCleanupKey; value: *podDeletionTargets
	roleCleanups    sync.Map // key: auxiliaryCleanupKey; value: *plugins.RoleCleanup
	// modelExpressServerAddress is injected as MX_SERVER_ADDRESS into engine
	// containers of ModelServings that enable bootstrapAccelerateStrategy.
	modelExpressServerAddress string
}

// Option customizes a ModelServingController.
type Option func(*ModelServingController)

// WithModelExpressServerAddress sets the ModelExpress server host:port that
// bootstrap-accelerated engine containers receive as MX_SERVER_ADDRESS.
func WithModelExpressServerAddress(address string) Option {
	return func(c *ModelServingController) {
		c.modelExpressServerAddress = address
	}
}

func ownedResourceFilter(requireGroup bool) func(any) bool {
	return func(obj any) bool {
		metaObj := getMetaObject(obj)
		if metaObj == nil {
			return false
		}
		if requireGroup {
			if _, ok := metaObj.GetLabels()[workloadv1alpha1.GroupNameLabelKey]; !ok {
				return false
			}
		}
		return isOwnedByModelServing(metaObj)
	}
}

func NewModelServingController(kubeClientSet kubernetes.Interface, modelServingClient clientset.Interface, volcanoClient volcano.Interface, apiextClient apiextClientSet.Interface, options ...Option) (*ModelServingController, error) {
	selector, err := labels.NewRequirement(workloadv1alpha1.ModelServingNameLabelKey, selection.Exists, nil)
	if err != nil {
		return nil, fmt.Errorf("cannot create label selector, err: %v", err)
	}
	if err := workloadv1alpha1.Install(scheme.Scheme); err != nil {
		return nil, fmt.Errorf("failed to register ModelServing API scheme: %v", err)
	}

	kubeInformerFactory := informers.NewSharedInformerFactoryWithOptions(
		kubeClientSet, 0,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) { opts.LabelSelector = selector.String() }),
	)
	podsInformer := kubeInformerFactory.Core().V1().Pods()
	servicesInformer := kubeInformerFactory.Core().V1().Services()
	modelServingInformer := informersv1alpha1.NewSharedInformerFactory(modelServingClient, 0).Workload().V1alpha1().ModelServings()

	indexers := cache.Indexers{GroupNameKey: utils.GroupNameIndexFunc, RoleIDKey: utils.RoleIDIndexFunc}
	if err := podsInformer.Informer().AddIndexers(indexers); err != nil {
		return nil, fmt.Errorf("cannot create pod Informer Index, err: %v", err)
	}
	if err := servicesInformer.Informer().AddIndexers(indexers); err != nil {
		return nil, fmt.Errorf("cannot create service Informer Index, err: %v", err)
	}

	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartStructuredLogging(0)
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kubeClientSet.CoreV1().Events("")})

	c := &ModelServingController{
		kubeClientSet:         kubeClientSet,
		modelServingClient:    modelServingClient,
		podsLister:            podsInformer.Lister(),
		podsInformer:          podsInformer.Informer(),
		servicesLister:        servicesInformer.Lister(),
		servicesInformer:      servicesInformer.Informer(),
		modelServingLister:    modelServingInformer.Lister(),
		modelServingsInformer: modelServingInformer.Informer(),
		// nolint
		workqueue:       workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "ModelServings"),
		store:           datastore.New(),
		pluginsRegistry: plugins.DefaultRegistry,
		recorder:        eventBroadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "modelserving-controller"}),
	}
	for _, option := range options {
		option(c)
	}

	c.podGroupManager = podgroupmanager.NewManager(kubeClientSet, volcanoClient, apiextClient, func(pgInformer cache.SharedIndexInformer) {
		if pgInformer == nil {
			return
		}
		_, _ = pgInformer.AddEventHandler(cache.FilteringResourceEventHandler{
			FilterFunc: ownedResourceFilter(false),
			Handler:    cache.ResourceEventHandlerFuncs{DeleteFunc: c.deletePodGroup},
		})
	})

	klog.Info("Set the ModelServing event handler")
	_, _ = c.modelServingsInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: c.addModelServing, UpdateFunc: c.updateModelServing, DeleteFunc: c.deleteModelServing,
	})
	_, _ = c.podsInformer.AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: ownedResourceFilter(true),
		Handler:    cache.ResourceEventHandlerFuncs{AddFunc: c.addPod, UpdateFunc: c.updatePod, DeleteFunc: c.deletePod},
	})
	_, _ = c.servicesInformer.AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: ownedResourceFilter(true),
		Handler:    cache.ResourceEventHandlerFuncs{DeleteFunc: c.deleteService},
	})

	c.syncHandler = c.syncModelServing
	return c, nil
}

func (c *ModelServingController) addModelServing(obj any) {
	if ms, ok := obj.(*workloadv1alpha1.ModelServing); ok {
		klog.V(4).InfoS("Adding", "modelServing", klog.KObj(ms))
		c.enqueueModelServing(ms)
	} else {
		klog.Errorf("failed to parse ModelServing %#v", obj)
	}
}

func (c *ModelServingController) updateModelServing(old, cur any) {
	curms, ok1 := cur.(*workloadv1alpha1.ModelServing)
	oldms, ok2 := old.(*workloadv1alpha1.ModelServing)
	if !ok1 || !ok2 {
		klog.Errorf("failed to parse ModelServing when update old=%#v cur=%#v", old, cur)
		return
	}
	// The Volcano queue comes from an annotation, not the spec, but it is
	// still copied to the PodGroups, so a queue change needs a reconcile too.
	if reflect.DeepEqual(oldms.Spec, curms.Spec) &&
		oldms.Annotations[schedulingv1beta1.QueueNameAnnotationKey] == curms.Annotations[schedulingv1beta1.QueueNameAnnotationKey] {
		klog.V(4).InfoS("Spec and queue have not changed, skipping update", "modelServing", klog.KObj(curms))
		return
	}
	// Clean up PodGroups when network topology is removed without gang minRoleReplicas.
	if oldms.Spec.Template.NetworkTopology != nil && curms.Spec.Template.NetworkTopology == nil &&
		(curms.Spec.Template.GangPolicy == nil || len(curms.Spec.Template.GangPolicy.MinRoleReplicas) == 0) {
		if err := c.podGroupManager.CleanupPodGroups(context.TODO(), curms); err != nil {
			klog.Errorf("failed to clean up PodGroups for ModelServing %s/%s: %v", curms.Namespace, curms.Name, err)
		}
	}
	c.enqueueModelServing(curms)
}

func unwrapObject[T metav1.Object](obj any) (T, bool) {
	v, ok := getMetaObject(obj).(T)
	return v, ok
}

func (c *ModelServingController) deleteModelServing(obj any) {
	ms, ok := unwrapObject[*workloadv1alpha1.ModelServing](obj)
	if !ok {
		klog.Errorf("failed to parse ModelServing when delete %#v", obj)
		return
	}
	c.forgetGroupCleanup(ms.UID, "")
	c.store.DeleteModelServing(utils.GetNamespaceName(ms))
}

func (c *ModelServingController) addPod(obj any) { c.updatePod(nil, obj) }

func (c *ModelServingController) updatePod(oldObj, newObj any) {
	newPod, ok := newObj.(*corev1.Pod)
	if !ok {
		klog.Error("failed to parse newPod type when updatePod")
		return
	}
	oldPod, _ := oldObj.(*corev1.Pod)
	oldSince, oldUnschedulable := utils.PodUnschedulableSince(oldPod)
	if newPod.DeletionTimestamp != nil {
		// Terminating Pods stop counting toward UnschedulableReplicas before deletePod runs.
		if !oldUnschedulable || utils.IsPodTerminating(oldPod) {
			return
		}
		if ms, group, err := c.getModelServingByChildResource(newPod); err == nil && !c.shouldSkipHandling(ms, group, newPod) {
			c.enqueueModelServing(ms)
		}
		return
	}
	// Ignore lagging events for Pods already gone, replaced, or terminating in cache.
	if current, err := c.podsLister.Pods(newPod.Namespace).Get(newPod.Name); err != nil || current.UID != newPod.UID || current.DeletionTimestamp != nil {
		return
	}
	ms, servingGroupName, err := c.getModelServingByChildResource(newPod)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("get model Serving failed when update pod %s/%s: %v", newPod.Namespace, newPod.Name, err)
		}
		return
	}
	if c.shouldSkipHandling(ms, servingGroupName, newPod) {
		return
	}

	newSince, newUnschedulable := utils.PodUnschedulableSince(newPod)
	if oldUnschedulable != newUnschedulable || !oldSince.Equal(newSince) {
		c.enqueueModelServing(ms)
	}

	state := inplace.GetState(newPod)
	ready := utils.IsPodRunningAndReady(newPod)
	// During an in-place update, Ready can be stale, so unexpected restarts take precedence.
	switch {
	case (state.InProgress() || !ready) && (utils.IsPodFailed(newPod) || state.HasUnexpectedRestart(newPod)):
		if err := c.handleErrorPod(ms, servingGroupName, newPod); err != nil {
			klog.Errorf("handle error pod %s/%s failed: %v", newPod.Namespace, newPod.Name, err)
		}
	case state.Updating(newPod):
		c.handleInPlaceUpdatingPod(ms, servingGroupName, newPod)
	case ready:
		if err := c.handleReadyPod(ms, servingGroupName, newPod); err != nil {
			klog.Errorf("handle running pod %s/%s failed: %v", newPod.Namespace, newPod.Name, err)
		}
		if state.InProgress() {
			c.enqueueModelServing(ms)
		}
	default:
		if roleCoordination(ms) != nil {
			c.enqueueModelServing(ms)
		}
		c.restorePodMembershipOnStartup(ms, servingGroupName, newPod)
	}
}

func (c *ModelServingController) restorePodMembershipOnStartup(ms *workloadv1alpha1.ModelServing, servingGroupName string, pod *corev1.Pod) {
	if c.initialSync.Load() {
		return
	}
	roleName := utils.GetRoleName(pod)
	c.store.AddServingGroupAndRole(utils.GetNamespaceName(ms), servingGroupName, utils.ObjectRevision(pod), c.resolveRoleTemplateHash(ms, roleName, pod), roleName, utils.GetRoleID(pod))
}

func (c *ModelServingController) handleInPlaceUpdatingPod(ms *workloadv1alpha1.ModelServing, servingGroupName string, pod *corev1.Pod) {
	c.restorePodMembershipOnStartup(ms, servingGroupName, pod)
	if err := c.markPodUnavailable(ms, servingGroupName, pod); err != nil {
		klog.Warningf("mark in-place updating pod %s/%s unavailable: %v", pod.Namespace, pod.Name, err)
	}
	c.enqueueModelServing(ms)
}

func (c *ModelServingController) deletePod(obj any) {
	pod, ok := unwrapObject[*corev1.Pod](obj)
	if !ok {
		klog.Error("failed to parse pod type when deletePod")
		return
	}
	ms, servingGroupName, roleName, roleID := c.getModelServingAndResourceDetails(pod)
	if ms == nil {
		return
	}
	if c.recreatedSinceDeletion(ms, servingGroupName, pod) {
		c.enqueueModelServing(ms)
		return
	}
	c.store.DeleteRunningPodFromServingGroup(utils.GetNamespaceName(ms), servingGroupName, pod.Name)
	if c.shouldSkipHandling(ms, servingGroupName, pod) || c.handleDeletionInProgress(ms, servingGroupName, roleName, roleID) {
		return
	}
	if err := c.handleDeletedPod(ms, servingGroupName, pod); err != nil {
		klog.Errorf("handle deleted pod %s/%s failed: %v", pod.Namespace, pod.Name, err)
	}
}

// recreatedSinceDeletion reports whether every cached Pod in the recovery unit was
// created after this deleted Pod's deletion time, filtering lagging delete events.
func (c *ModelServingController) recreatedSinceDeletion(ms *workloadv1alpha1.ModelServing, servingGroupName string, deleted *corev1.Pod) bool {
	if deleted.DeletionTimestamp == nil {
		return false
	}
	deletedAt := deleted.DeletionTimestamp.Time
	if grace := deleted.DeletionGracePeriodSeconds; grace != nil {
		deletedAt = deletedAt.Add(-time.Duration(*grace) * time.Second)
	}
	index, key := RoleIDKey, rolePodKey(ms, servingGroupName, utils.GetRoleName(deleted), utils.GetRoleID(deleted))
	if ms.Spec.RecoveryPolicy == workloadv1alpha1.ServingGroupRecreate {
		index, key = GroupNameKey, servingGroupPodKey(ms, servingGroupName)
	}
	pods, err := c.getPodsByIndex(index, key)
	if err != nil || len(pods) == 0 {
		return false
	}
	for _, pod := range pods {
		if !utils.IsOwnedByModelServingWithUID(pod, ms.UID) || pod.CreationTimestamp.Time.Before(deletedAt) {
			return false
		}
	}
	return true
}

func (c *ModelServingController) deleteChildResource(obj metav1.Object, kind string, groupOnly bool) {
	ms, servingGroupName, roleName, roleID := c.getModelServingAndResourceDetails(obj)
	if ms == nil {
		klog.Warningf("ModelServing of deleted %s: %s not found, might be already deleted", kind, obj.GetName())
		return
	}
	if groupOnly {
		roleName, roleID = "", ""
	}
	if c.shouldSkipHandling(ms, servingGroupName, obj) || c.handleDeletionInProgress(ms, servingGroupName, roleName, roleID) {
		return
	}
	klog.V(4).Infof("%s %s/%s deleted, enqueuing ModelServing %s for reconcile", kind, obj.GetNamespace(), obj.GetName(), ms.Name)
	c.enqueueModelServing(ms)
}

func (c *ModelServingController) deleteService(obj any) {
	if svc, ok := unwrapObject[*corev1.Service](obj); ok {
		c.deleteChildResource(svc, "service", false)
	} else {
		klog.Error("failed to parse service type when deleteService")
	}
}

func (c *ModelServingController) deletePodGroup(obj any) {
	if pg, ok := unwrapObject[*schedulingv1beta1.PodGroup](obj); ok {
		c.deleteChildResource(pg, "podGroup", true)
	} else {
		klog.Error("failed to parse podgroup type when deletePodGroup")
	}
}

func (c *ModelServingController) enqueueModelServing(ms *workloadv1alpha1.ModelServing) {
	c.enqueueModelServingAfter(ms, 0)
}

func (c *ModelServingController) enqueueModelServingAfter(ms *workloadv1alpha1.ModelServing, duration time.Duration) {
	key, err := cache.MetaNamespaceKeyFunc(ms)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}
	if duration > 0 {
		c.workqueue.AddAfter(key, duration)
		return
	}
	c.workqueue.Add(key)
}

func (c *ModelServingController) worker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *ModelServingController) processNextWorkItem(ctx context.Context) bool {
	key, quit := c.workqueue.Get()
	if quit {
		return false
	}
	defer c.workqueue.Done(key)

	err := c.syncHandler(ctx, key.(string))
	if err == nil {
		c.workqueue.Forget(key)
		return true
	}

	utilruntime.HandleError(fmt.Errorf("sync %q failed with %v", key, err))
	c.workqueue.AddRateLimited(key)

	return true
}

func (c *ModelServingController) syncModelServing(ctx context.Context, key string) error {
	klog.V(4).InfoS("Started syncing ModelServing", "key", key)
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return fmt.Errorf("invalid resource key: %w", err)
	}

	ms, err := c.modelServingLister.ModelServings(namespace).Get(name)
	if apierrors.IsNotFound(err) {
		klog.V(4).Infof("%v has been deleted", key)
		return nil
	}
	if err != nil {
		return err
	}

	// Recover orphan cleanup independently of migration errors in surviving Roles.
	orphanErr := c.cleanupOrphanServices(ctx, ms)
	return errors.Join(c.reconcileModelServing(ctx, ms), orphanErr)
}

func (c *ModelServingController) reconcileModelServing(ctx context.Context, ms *workloadv1alpha1.ModelServing) error {
	if err := c.finishPendingDeletions(ctx, ms); err != nil {
		return err
	}

	ctx = withCoordinatedRound(c.withRevisionHistory(ctx, ms), ms)
	history := c.revisionHistory(ctx, ms)
	revision, err := history.desiredRevision(ctx)
	if err != nil {
		// An explicit decrease is safe without a target template. Retry everything else.
		return errors.Join(fmt.Errorf("resolve desired revision: %w", err), c.scaleDownOnRevisionError(ctx, ms))
	}
	if err := c.prepareRoleCoordination(ctx, ms, revision); err != nil {
		return err
	}
	if err := c.runModelServingSyncPlugins(ctx, ms); err != nil {
		return err
	}

	admitter, err := c.newBootstrapAdmitter(ctx, ms)
	if err != nil {
		return fmt.Errorf("failed to build bootstrap admitter: %w", err)
	}
	ctx = bootstrap.WithAdmitter(ctx, admitter)
	if err := c.syncServingGroupReplicas(ctx, ms, revision); err != nil {
		return fmt.Errorf("failed to sync ServingGroup replicas: %w", err)
	}

	policy, err := c.resolveRoleRolloutPolicy(ctx, ms, revision)
	if err != nil {
		return fmt.Errorf("failed to resolve Role rollout policy: %w", err)
	}
	// Missing history blocks only the affected units. Retry it after independent work.
	roleSyncErr := c.syncRoleReplicas(ctx, ms, revision, policy)
	if !onlyRevisionErrors(roleSyncErr) {
		return fmt.Errorf("failed to sync role replicas: %w", roleSyncErr)
	}
	c.emitBootstrapEvents(ms, admitter)

	if err := c.manageRollingUpdateWithPolicy(ctx, ms, revision, policy); err != nil {
		return fmt.Errorf("failed to handle rollingUpdate: %w", err)
	}

	// A rollout can finish in this round. Report its condition from the post-update state.
	if roleCoordination(ms) != nil {
		ctx, policy, err = c.refreshCoordinatedPolicy(ctx, ms, revision)
		if err != nil {
			return fmt.Errorf("failed to resolve Role rollout policy: %w", err)
		}
	}
	if err := c.updateModelServingStatusInRound(ctx, ms, revision, policy); err != nil {
		return fmt.Errorf("failed to update status of ms %s/%s: %w", ms.Namespace, ms.Name, err)
	}
	return errors.Join(roleSyncErr, history.errors())
}

func (c *ModelServingController) Run(ctx context.Context, workers int) {
	defer utilruntime.HandleCrash()
	defer c.workqueue.ShutDown()

	go c.podsInformer.RunWithContext(ctx)
	go c.servicesInformer.RunWithContext(ctx)
	go c.modelServingsInformer.RunWithContext(ctx)
	if err := c.podGroupManager.Run(ctx); err != nil {
		klog.Errorf("failed to start PodGroup informer: %v", err)
	}
	if !cache.WaitForCacheSync(ctx.Done(), c.podsInformer.HasSynced, c.servicesInformer.HasSynced, c.modelServingsInformer.HasSynced) {
		klog.Error("failed to wait for caches to sync")
		return
	}
	c.syncAll()
	klog.Info("start modelServing controller")
	for i := 0; i < workers; i++ {
		go c.worker(ctx)
	}
	<-ctx.Done()
}

func (c *ModelServingController) syncAll() {
	pods, err := c.podsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list pods: %v", err)
	}
	for _, pod := range pods {
		c.addPod(pod)
	}
	modelServings, err := c.modelServingLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list model servings: %v", err)
	}
	for _, ms := range modelServings {
		c.addModelServing(ms)
	}
	c.initialSync.Store(true)
}

func (c *ModelServingController) syncServingGroupReplicas(ctx context.Context, ms *workloadv1alpha1.ModelServing, newRevision string) error {
	key := utils.GetNamespaceName(ms)
	groups, err := c.store.GetServingGroupByModelServing(key)
	if err != nil && !errors.Is(err, datastore.ErrServingGroupNotFound) {
		return fmt.Errorf("cannot get ServingGroups of ModelServing %s: %w", key, err)
	}
	desired, err := c.reconcileServingGroupSurge(ctx, ms, groups, newRevision)
	if err != nil {
		return err
	}
	switch {
	case len(groups) < desired:
		klog.V(2).Infof("Scaling up ServingGroups for %s (%d -> %d)", key, len(groups), desired)
		if err := c.scaleUpServingGroups(ctx, ms, groups, desired, newRevision); err != nil {
			return fmt.Errorf("failed to scale up ServingGroups: %w", err)
		}
	case len(groups) > desired:
		klog.V(2).Infof("Scaling down ServingGroups for %s (%d -> %d)", key, len(groups), desired)
		if err := c.scaleDownServingGroups(ctx, ms, groups, desired); err != nil {
			return fmt.Errorf("failed to scale down ServingGroups: %w", err)
		}
	}

	// Re-read after scaling so PodGroup repair only touches surviving groups.
	groups, err = c.store.GetServingGroupByModelServing(key)
	if err != nil && !errors.Is(err, datastore.ErrServingGroupNotFound) {
		return fmt.Errorf("cannot refresh ServingGroups of ModelServing %s: %w", key, err)
	}
	for _, group := range groups {
		if group.Status == datastore.ServingGroupDeleting {
			continue
		}
		workload := ms
		if c.podGroupManager.HasPodGroupCRD() && roleCoordination(ms) == nil {
			workload, err = c.workloadForPodGroup(ctx, ms, group)
			if err != nil {
				// Preserve applied gang requirements until the cached history error clears.
				continue
			}
		}
		if err := c.createOrUpdatePodGroupByServingGroup(ctx, workload, group.Name); err != nil {
			return fmt.Errorf("failed to update PodGroup for ServingGroup %s: %w", group.Name, err)
		}
	}
	return nil
}

// reconcileServingGroupSurge adopts existing surge and returns the total group count to maintain.
func (c *ModelServingController) reconcileServingGroupSurge(ctx context.Context, ms *workloadv1alpha1.ModelServing, groups []datastore.ServingGroup, revision string) (int, error) {
	replicas := modelServingReplicas(ms)
	if !servingGroupRollout(ms) {
		return replicas, nil
	}
	maxSurge, err := utils.GetMaxSurge(ms)
	if err != nil {
		return 0, fmt.Errorf("failed to calculate maxSurge: %w", err)
	}
	partition, _, err := c.getPartition(modelServingPartition(ms), replicas)
	if err != nil {
		return 0, fmt.Errorf("failed to calculate partition: %w", err)
	}
	if err := c.adoptServingGroupSurge(ctx, ms, groups); err != nil {
		return 0, fmt.Errorf("failed to adopt surge ServingGroups: %w", err)
	}
	surge, err := c.surgeServingGroups(ms, groups)
	if err != nil {
		return 0, fmt.Errorf("failed to list surge ServingGroups: %w", err)
	}
	if maxSurge <= 0 && surge.Len() == 0 {
		return replicas, nil
	}
	if !c.hasUpdateableOutdatedServingGroup(ctx, ms, groups, revision, partition) {
		return expectedWithSurge(replicas, maxSurge, len(groups), surge.Len()), nil
	}
	if c.outdatedGroupsUseInPlaceUpdate(ctx, ms, groups, revision, partition) {
		return replicas, nil
	}
	return replicas + maxSurge, nil
}

// hasUpdateableOutdatedServingGroup derives the temporary capacity requirement
// from observed ServingGroups. Ordinals identify ServingGroups but do not
// determine whether a group is surge capacity: binpack scale-down can leave
// sparse or high ordinals in the normal replica set.
func (c *ModelServingController) hasUpdateableOutdatedServingGroup(
	ctx context.Context,
	ms *workloadv1alpha1.ModelServing,
	groups []datastore.ServingGroup,
	revision string,
	partition int,
) bool {
	for _, group := range groups {
		if !partitionProtected(group.Name, partition) && c.compareServingGroupTemplate(ctx, ms, group, revision) == templateDifferent {
			return true
		}
	}
	return false
}

// servingGroupSurgeToKeep returns how many ServingGroups above replicas a scale-down
// keeps while the target revision is unresolved. Without the target it cannot prove
// that rollout surge is obsolete, so it keeps maxSurge when the rollout may recreate
// ServingGroups or marked surge ServingGroups remain, and none otherwise.
func (c *ModelServingController) servingGroupSurgeToKeep(ms *workloadv1alpha1.ModelServing, groups []datastore.ServingGroup) (int, error) {
	if !c.rolloutRecreatesUnit(ms, nil, "") {
		surge, err := c.surgeServingGroups(ms, groups)
		if err != nil || surge.Len() == 0 {
			return 0, err
		}
	}
	maxSurge, err := utils.GetMaxSurge(ms)
	if err != nil {
		return 0, err
	}
	if maxSurge < 0 {
		return 0, fmt.Errorf("maxSurge must not be negative")
	}
	return maxSurge, nil
}

// roleSurgeToKeep is servingGroupSurgeToKeep for the instances of a Role with RoleRollingUpdate.
func (c *ModelServingController) roleSurgeToKeep(ms *workloadv1alpha1.ModelServing, groupName string, role workloadv1alpha1.Role, instances []datastore.Role) (int, error) {
	if !c.rolloutRecreatesUnit(ms, nil, role.Name) {
		surge, err := c.surgeRoles(ms, groupName, role, instances)
		if err != nil || surge.Len() == 0 {
			return 0, err
		}
	}
	maxSurge, err := utils.GetMaxSurgeForRole(role)
	if err != nil {
		return 0, err
	}
	if maxSurge < 0 {
		return 0, fmt.Errorf("maxSurge for Role %s must not be negative", role.Name)
	}
	return maxSurge, nil
}

// scaleDownOnRevisionError performs only replica-count decreases while history
// is unresolved, keeping possible rollout surge unless scaling to zero.
func (c *ModelServingController) scaleDownOnRevisionError(ctx context.Context, ms *workloadv1alpha1.ModelServing) error {
	key := utils.GetNamespaceName(ms)
	groups, err := c.store.GetServingGroupByModelServing(key)
	if errors.Is(err, datastore.ErrServingGroupNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	var errs []error
	expectedGroups := modelServingReplicas(ms)
	if expectedGroups > 0 && servingGroupRollout(ms) {
		keep, err := c.servingGroupSurgeToKeep(ms, groups)
		if err != nil {
			errs = append(errs, err)
			expectedGroups = len(groups)
		} else {
			expectedGroups += keep
		}
	}
	if len(groups) > expectedGroups {
		errs = append(errs, c.scaleDownServingGroups(ctx, ms, groups, expectedGroups))
	}
	// An excess coordinated Role may be healthy surge capacity rather than a replica
	// decrease; without a target, leave it to the coordinator's retirement checks.
	if roleCoordination(ms) != nil {
		return errors.Join(errs...)
	}
	partition, _, partitionErr := c.getPartition(modelServingPartition(ms), modelServingReplicas(ms))
	if partitionErr != nil {
		errs = append(errs, partitionErr)
		partition = 0
	}
	for _, group := range groups {
		status := c.store.GetServingGroupStatus(key, group.Name)
		if status == datastore.ServingGroupDeleting || status == datastore.ServingGroupNotFound {
			continue
		}
		rolesToScale := ms.Spec.Template.Roles
		if partitionProtected(group.Name, partition) {
			historical, historyErr := c.revisionHistory(ctx, ms).roles(ctx, group.Revision)
			if historyErr != nil {
				errs = append(errs, fmt.Errorf("resolve protected ServingGroup %s: %w", group.Name, historyErr))
				continue
			}
			rolesToScale = historical
		}
		for _, role := range rolesToScale {
			instances, err := c.store.GetRoleList(key, group.Name, role.Name)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			expected := roleReplicas(role)
			if expected > 0 && !servingGroupRollout(ms) {
				keep, err := c.roleSurgeToKeep(ms, group.Name, role, instances)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				expected += keep
			}
			if len(instances) > expected {
				errs = append(errs, c.scaleDownRoles(ctx, ms, group.Name, role, instances, expected))
			}
		}
	}
	return errors.Join(errs...)
}

// scaleUpServingGroups fills missing ordinals in [0, expectedCount).
// Missing ordinals below partition use CurrentRevision; the rest use newRevision.
func (c *ModelServingController) scaleUpServingGroups(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupList []datastore.ServingGroup, expectedCount int, newRevision string) error {
	partition, _, err := c.getPartition(modelServingPartition(ms), modelServingReplicas(ms))
	if err != nil {
		return err
	}
	existingOrdinals := make([]int, 0, len(servingGroupList))
	for _, group := range servingGroupList {
		_, ordinal := utils.GetParentNameAndOrdinal(group.Name)
		if ordinal >= 0 {
			existingOrdinals = append(existingOrdinals, ordinal)
		}
	}
	var scaleUpErr error
	forEachMissingOrdinal(expectedCount, existingOrdinals, max(0, expectedCount-len(servingGroupList)), func(ordinal int) bool {
		revision := newRevision
		if ordinal < partition && ms.Status.CurrentRevision != "" {
			revision = ms.Status.CurrentRevision
		}
		// Persistence happens before reconciliation. Both desired and protected
		// workloads must resolve their immutable snapshot before creating Pods.
		workload, err := c.revisionHistory(ctx, ms).workload(ctx, revision)
		if err != nil {
			scaleUpErr = fmt.Errorf("resolve revision %s for ServingGroup ordinal %d: %w", revision, ordinal, err)
			return false
		}
		groupName := utils.GenerateServingGroupName(ms.Name, ordinal)
		if !bootstrap.AdmitterFrom(ctx).AdmitGroup(workload) {
			klog.V(4).Infof("scaleUpServingGroups: deferring ServingGroup %s until a p2p source is ready", groupName)
			return true
		}
		if err := c.createOrUpdatePodGroupByServingGroup(ctx, workload, groupName); err != nil {
			scaleUpErr = err
			return false
		}
		createCtx := ctx
		if servingGroupRollout(ms) && ordinal >= modelServingReplicas(ms) {
			createCtx = withSurgeScope(ctx, surgeServingGroup)
		}
		if err := c.CreatePodsForServingGroup(createCtx, workload, ordinal, revision, workload.Spec.Template.Roles); err != nil {
			scaleUpErr = err
			return false
		}
		c.store.AddServingGroup(utils.GetNamespaceName(ms), ordinal, revision)
		return true
	})
	return scaleUpErr
}

func (c *ModelServingController) syncRoleReplicas(ctx context.Context, ms *workloadv1alpha1.ModelServing, newRevision string, rolloutPolicy *roleRolloutPolicy) error {
	ctx = c.withRevisionHistory(ctx, ms)
	if _, err := c.buildPluginChain(ms); err != nil {
		return err
	}
	groups, err := c.store.GetServingGroupByModelServing(utils.GetNamespaceName(ms))
	if err != nil && !errors.Is(err, datastore.ErrServingGroupNotFound) {
		return err
	}
	var errs []error
	for _, group := range groups {
		if group.Status != datastore.ServingGroupDeleting {
			errs = append(errs, c.syncRolesForGroup(ctx, ms, group, newRevision, rolloutPolicy))
		}
	}
	return errors.Join(errs...)
}

func (c *ModelServingController) syncRolesForGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, group datastore.ServingGroup, target string, policy *roleRolloutPolicy) error {
	_, ordinal := utils.GetParentNameAndOrdinal(group.Name)
	roles, revision := ms.Spec.Template.Roles, target
	if !isRoleRollingUpdate(ms) {
		revision = group.Revision
		var err error
		roles, err = c.revisionHistory(ctx, ms).roles(ctx, revision)
		if err != nil {
			return errors.Join(err, c.shrinkGroupWithoutHistory(ctx, ms, group, ordinal))
		}
		present, err := c.unitHasPods(ctx, ms, group.Name, "")
		if err != nil {
			return err
		}
		if !present {
			partition, _, err := c.getPartition(modelServingPartition(ms), modelServingReplicas(ms))
			if err != nil {
				return err
			}
			if ordinal < partition {
				target = ms.Status.CurrentRevision
			}
			if target != revision {
				return c.recreateEmptyServingGroup(ctx, ms, group.Name, ordinal, target)
			}
		}
	}

	var errs []error
	for _, role := range roles {
		errs = append(errs, c.manageRoleReplicasPerGroup(ctx, ms, group.Name, role, ordinal, revision, policy.allowTargetStart(group.Name, role.Name), nil))
	}
	ready, err := c.checkServingGroupReadyWithContext(ctx, ms, group.Name)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	key := utils.GetNamespaceName(ms)
	status := c.store.GetServingGroupStatus(key, group.Name)
	if status == datastore.ServingGroupDeleting {
		return errors.Join(errs...)
	}
	if ready {
		errs = append(errs, c.store.UpdateServingGroupStatus(key, group.Name, datastore.ServingGroupRunning))
	} else if status == datastore.ServingGroupRunning {
		errs = append(errs, c.store.UpdateServingGroupStatus(key, group.Name, datastore.ServingGroupCreating))
	}
	return errors.Join(errs...)
}

func (c *ModelServingController) shrinkGroupWithoutHistory(ctx context.Context, ms *workloadv1alpha1.ModelServing, group datastore.ServingGroup, ordinal int) error {
	key := utils.GetNamespaceName(ms)
	var errs []error
	if group.Status == datastore.ServingGroupRunning {
		errs = append(errs, c.store.UpdateServingGroupStatus(key, group.Name, datastore.ServingGroupCreating))
	}
	partition, _, err := c.getPartition(modelServingPartition(ms), modelServingReplicas(ms))
	if err != nil || ordinal < partition {
		return errors.Join(errs...)
	}
	for _, role := range ms.Spec.Template.Roles {
		if instances, err := c.store.GetRoleList(key, group.Name, role.Name); err == nil && len(instances) > roleReplicas(role) {
			errs = append(errs, c.scaleDownRoles(ctx, ms, group.Name, role, instances, roleReplicas(role)))
		}
	}
	return errors.Join(errs...)
}

func (c *ModelServingController) recreateEmptyServingGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, name string, ordinal int, revision string) error {
	workload, err := c.revisionHistory(ctx, ms).workload(ctx, revision)
	if err != nil {
		return err
	}
	if !bootstrap.AdmitterFrom(ctx).AdmitGroup(workload) {
		klog.V(4).Infof("Deferring ServingGroup %s until a p2p source is ready", name)
		return nil
	}
	// Align gang requirements and record the new revision before any partial CREATE.
	if err := c.createOrUpdatePodGroupByServingGroup(ctx, workload, name); err != nil {
		return err
	}
	key := utils.GetNamespaceName(ms)
	c.store.DeleteServingGroup(key, name)
	c.store.AddServingGroup(key, ordinal, revision)
	return c.CreatePodsForServingGroup(ctx, workload, ordinal, revision, workload.Spec.Template.Roles)
}

func (c *ModelServingController) scaleDownRoles(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName string, targetRole workloadv1alpha1.Role, roleList []datastore.Role, expectedCount int) error {
	scores := make([]deletionScore, 0, len(roleList))
	for _, role := range roleList {
		if role.Status != datastore.RoleDeleting {
			scores = append(scores, c.calculateRoleScore(ms, groupName, targetRole.Name, role.Name))
		}
	}
	if len(scores) <= expectedCount {
		return nil
	}
	sortByDeletionPriority(scores)
	if err := c.store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, datastore.ServingGroupScaling); err != nil {
		return err
	}
	for _, target := range scores[:len(scores)-expectedCount] {
		klog.V(2).Infof("Scaling down role %s (priority: %d, deletion cost: %d, index: %d)", target.Name, target.Priority, target.DeletionCost, target.Index)
		if err := c.DeleteRole(ctx, ms, groupName, targetRole.Name, target.Name); err != nil {
			return err
		}
	}
	return nil
}

func (c *ModelServingController) scaleUpRoles(
	ctx context.Context,
	ms *workloadv1alpha1.ModelServing,
	groupName string,
	targetRole workloadv1alpha1.Role,
	roleList []datastore.Role,
	expectedCount int,
	servingGroupOrdinal int,
	newRevision string,
	allowTargetStart bool,
) error {
	partition, partitionConfigured, partitionErr := c.getPartition(rolePartition(ms, targetRole), roleReplicas(targetRole))
	if partitionErr != nil {
		klog.Errorf("scaleUpRoles: failed to parse partition for role %s: %v", targetRole.Name, partitionErr)
	}

	occupied := sets.New[int]()
	for _, role := range roleList {
		if _, ordinal := utils.GetParentNameAndOrdinal(role.Name); ordinal >= 0 {
			occupied.Insert(ordinal)
		}
	}
	coordinated := roleCoordination(ms) != nil
	stableSlots := 0
	if coordinated {
		physical, err := c.getPodsByIndex(GroupNameKey, servingGroupPodKey(ms, groupName))
		if err != nil {
			c.enqueueModelServingAfter(ms, enqueueAfter)
			return err
		}
		for _, pod := range physical {
			if utils.IsOwnedByModelServingWithUID(pod, ms.UID) && utils.GetRoleName(pod) == targetRole.Name {
				if _, ordinal := utils.GetParentNameAndOrdinal(utils.GetRoleID(pod)); ordinal >= 0 {
					occupied.Insert(ordinal)
				}
			}
		}
		marked, err := c.surgePodsInRound(ctx, ms, surgeRole, groupName, targetRole.Name)
		if err != nil {
			c.enqueueModelServingAfter(ms, enqueueAfter)
			return err
		}
		stableSlots = max(0, roleReplicas(targetRole)-(len(roleList)-markedSurgeNames(marked, surgeRole, roleReplicas(targetRole)).Len()))
	}
	existingOrdinals := sets.List(occupied)
	toCreate := max(0, expectedCount-len(existingOrdinals))

	if err := c.store.UpdateServingGroupStatus(utils.GetNamespaceName(ms), groupName, datastore.ServingGroupScaling); err != nil {
		return err
	}

	createRole := func(ordinal int, revision string) error {
		workload, err := c.revisionHistory(ctx, ms).workload(ctx, revision)
		if err != nil {
			return err
		}
		roleToApply, err := historicalRole(workload, targetRole.Name, revision)
		if err != nil {
			return err
		}
		createCtx, err := c.coordinatedCreationContext(ctx, ms, groupName, targetRole, roleToApply, ordinal, revision)
		if err != nil {
			return err
		}
		if ordinal >= roleReplicas(targetRole) {
			if coordinated {
				createCtx = context.WithValue(createCtx, coordinatedSurgeKey{}, true)
			} else if independentRoleRollout(ms) {
				createCtx = withSurgeScope(createCtx, surgeRole)
			}
		}
		roleID := utils.GenerateRoleID(targetRole.Name, ordinal)
		appliedHash, err := c.createPodsByRole(createCtx, *roleToApply.DeepCopy(), ms, ordinal, servingGroupOrdinal, revision)
		if err != nil {
			return fmt.Errorf("create role %s for ServingGroup %s failed: %w", roleID, groupName, err)
		}
		c.recordCreatedRole(ms, groupName, targetRole.Name, roleID, revision, appliedHash)
		if coordinated {
			c.enqueueModelServingAfter(ms, enqueueAfter)
		}
		c.enqueueModelServing(ms)
		return nil
	}

	var scaleUpErr error
	createMissing := func(ordinal int) bool {
		revisionToUse := newRevision
		if partitionConfigured && partition > 0 && ordinal < partition {
			if ms.Status.CurrentRevision != "" {
				revisionToUse = ms.Status.CurrentRevision
			}
			if coordinated {
				old, err := c.roleSpecsFromRevisionInRound(ctx, ms, revisionToUse)
				if err != nil {
					scaleUpErr = err
					c.enqueueModelServingAfter(ms, enqueueAfter)
					return false
				}
				if _, ok := old[targetRole.Name]; !ok {
					scaleUpErr = fmt.Errorf("historical ControllerRevision %s has no Role %s", revisionToUse, targetRole.Name)
					c.enqueueModelServingAfter(ms, enqueueAfter)
					return false
				}
			} else if revisionToUse == newRevision {
				// Observed protected replicas can still pin an older revision.
				for _, observed := range roleList {
					if partitionProtected(observed.Name, partition) && observed.Revision != "" && observed.Revision != newRevision {
						if revisionToUse != newRevision && revisionToUse != observed.Revision {
							c.revisionHistory(ctx, ms).recordComparisonError(groupName+"/"+targetRole.Name,
								fmt.Errorf("ambiguous historical revision for missing protected Role ordinal %d", ordinal))
							return false
						}
						revisionToUse = observed.Revision
					}
				}
			}
		} else if !allowTargetStart {
			return false
		}
		if err := createRole(ordinal, revisionToUse); err != nil {
			scaleUpErr = fmt.Errorf("scaleUpRoles: failed to create role %s at ordinal %d in ServingGroup %s of ModelServing %s/%s: %w",
				targetRole.Name, ordinal, groupName, ms.Namespace, ms.Name, err)
			if coordinated {
				c.enqueueModelServingAfter(ms, enqueueAfter)
			}
			return false
		}
		return true
	}
	if coordinated {
		forEachCoordinatedOrdinal(roleReplicas(targetRole), stableSlots, existingOrdinals, toCreate, createMissing)
	} else {
		forEachMissingOrdinal(expectedCount, existingOrdinals, toCreate, createMissing)
	}
	return scaleUpErr
}

func (c *ModelServingController) rolePodsInRound(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID string) ([]*corev1.Pod, error) {
	if roleCoordination(ms) != nil && ms.ResourceVersion != "" {
		return c.coordinatedPods(ctx, ms, labels.Set{
			workloadv1alpha1.GroupNameLabelKey: groupName,
			workloadv1alpha1.RoleLabelKey:      roleName,
			workloadv1alpha1.RoleIDKey:         roleID,
		}.AsSelector())
	}
	return c.getPodsByIndex(RoleIDKey, rolePodKey(ms, groupName, roleName, roleID))
}

func (c *ModelServingController) reconcileRoleSurge(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName string, targetRole workloadv1alpha1.Role, roleList []datastore.Role) (int, error) {
	if roleCoordination(ms) != nil {
		if err := c.adoptCoordinatedSurge(ctx, ms, groupName, targetRole); err != nil {
			c.enqueueModelServingAfter(ms, enqueueAfter)
			return 0, err
		}
	} else if independentRoleRollout(ms) {
		if err := c.adoptRoleSurge(ctx, ms, groupName, targetRole, roleList); err != nil {
			return 0, err
		}
	}
	expected := roleReplicas(targetRole)
	outdated := isRoleRollingUpdate(ms) && c.hasUpdateableOutdatedRoleInRound(ctx, ms, groupName, targetRole, roleList)
	if outdated && c.rolloutRecreatesUnit(ms, nil, targetRole.Name) {
		maxSurge, err := utils.GetMaxSurgeForRole(targetRole)
		if err != nil {
			klog.Errorf("manageRoleReplicasPerGroup: failed to calculate maxSurge for role %s in ServingGroup %s: %v", targetRole.Name, groupName, err)
		} else {
			expected += maxSurge
		}
		return expected, nil
	}
	if independentRoleRollout(ms) && !outdated {
		surge, err := c.surgeRoles(ms, groupName, targetRole, roleList)
		if err != nil || surge.Len() == 0 {
			return expected, err
		}
		maxSurge, err := utils.GetMaxSurgeForRole(targetRole)
		if err != nil {
			return 0, err
		}
		return expectedWithSurge(expected, maxSurge, len(roleList), surge.Len()), nil
	}
	return expected, nil
}

func (c *ModelServingController) manageRoleReplicasPerGroup(
	ctx context.Context,
	ms *workloadv1alpha1.ModelServing,
	groupName string,
	targetRole workloadv1alpha1.Role,
	servingGroupOrdinal int,
	newRevision string,
	allowTargetStart bool,
	_ *plugins.Chain,
) (syncErr error) {
	ctx = c.withRevisionHistory(ctx, ms)
	var historyErrors []error
	defer func() { syncErr = errors.Join(append(historyErrors, syncErr)...) }()

	key := utils.GetNamespaceName(ms)
	roleList, err := c.store.GetRoleList(key, groupName, targetRole.Name)
	if err != nil {
		return fmt.Errorf("manageRoleReplicasPerGroup: cannot get role %s in ServingGroup %s: %w", targetRole.Name, groupName, err)
	}
	expectedCount, err := c.reconcileRoleSurge(ctx, ms, groupName, targetRole, roleList)
	if err != nil {
		return err
	}
	if len(roleList) > expectedCount {
		retired := false
		if roleCoordination(ms) != nil {
			if retired, err = c.retireCoordinatedSurge(ctx, ms, groupName, targetRole, roleList, expectedCount); err != nil {
				return err
			}
		}
		if !retired {
			if err := c.scaleDownRoles(ctx, ms, groupName, targetRole, roleList, expectedCount); err != nil {
				return err
			}
		}
		if roleList, err = c.store.GetRoleList(key, groupName, targetRole.Name); err != nil {
			return err
		}
	}

	for _, roleObj := range roleList {
		if roleCoordination(ms) != nil {
			if roleObj, _, err = c.coordinatedLiveRole(ctx, ms, groupName, targetRole.Name, roleObj); err != nil {
				return err
			}
		}
		if roleObj.Status == datastore.RoleDeleting {
			continue
		}
		pods, err := c.rolePodsInRound(ctx, ms, groupName, targetRole.Name, roleObj.Name)
		if err != nil {
			if roleCoordination(ms) != nil && ms.ResourceVersion != "" {
				return err
			}
			klog.Warningf("manageRoleReplicasPerGroup: failed to list pods for role %s/%s in ServingGroup %s: %v", targetRole.Name, roleObj.Name, groupName, err)
			continue
		}
		roleToApply, revisionToUse, hashToUse, err := c.appliedRoleTemplate(ctx, ms, groupName, targetRole.Name, roleObj)
		if err != nil {
			klog.Warningf("manageRoleReplicasPerGroup: cannot resolve template for role %s/%s: %v", targetRole.Name, roleObj.Name, err)
			c.revisionHistory(ctx, ms).recordComparisonError(groupName+"/"+roleObj.Name, err)
			historyErrors = append(historyErrors, err)
			if roleObj.Status == datastore.RoleRunning {
				_ = c.updateRoleStatus(ms, groupName, targetRole.Name, roleObj.Name, datastore.RoleCreating)
			}
			continue
		}
		if isRoleRollingUpdate(ms) {
			present, err := c.unitHasPods(ctx, ms, groupName, roleObj.Name)
			if err != nil {
				c.revisionHistory(ctx, ms).recordComparisonError(groupName+"/"+roleObj.Name, err)
				continue
			}
			if !present {
				partition, _, err := c.getPartition(rolePartition(ms, targetRole), roleReplicas(targetRole))
				if err != nil {
					c.revisionHistory(ctx, ms).recordComparisonError(roleObj.Name, err)
					continue
				}
				recreated := roleObj
				recreated.Revision = newRevision
				if partitionProtected(roleObj.Name, partition) {
					recreated.Revision = ms.Status.CurrentRevision
				}
				if recreated.Revision == newRevision && !allowTargetStart {
					continue
				}
				if roleToApply, revisionToUse, hashToUse, err = c.appliedRoleTemplate(ctx, ms, groupName, targetRole.Name, recreated); err != nil {
					continue
				}
				if revisionToUse != roleObj.Revision {
					c.store.DeleteRole(key, groupName, targetRole.Name, roleObj.Name)
					c.store.AddRole(key, groupName, targetRole.Name, roleObj.Name, revisionToUse, hashToUse)
					c.enqueueModelServing(ms)
				}
			}
		}
		applicable, err := c.modelServingForRevision(ctx, ms, revisionToUse)
		if err != nil {
			return err
		}
		applicableChain, err := c.buildPluginChain(applicable)
		if err != nil {
			return err
		}
		status := datastore.RoleCreating
		if rolePodsComplete(ms, groupName, roleObj.Name, roleToApply, revisionToUse, pods, true) {
			status = datastore.RoleRunning
		}
		if roleObj.Status != status {
			if err := c.updateRoleStatus(ms, groupName, targetRole.Name, roleObj.Name, status); err != nil {
				klog.Warningf("cannot update readiness of Role %s/%s: %v", targetRole.Name, roleObj.Name, err)
				continue
			}
		}
		if err := c.runRoleSyncPlugins(ctx, applicableChain, applicable, groupName, &roleToApply, roleObj.Name); err != nil {
			return fmt.Errorf("sync plugins for Role %s/%s in ServingGroup %s: %w", targetRole.Name, roleObj.Name, groupName, err)
		}
		if !rolePodsComplete(ms, groupName, roleObj.Name, roleToApply, revisionToUse, pods, false) {
			klog.V(2).Infof("manageRoleReplicasPerGroup: role %s/%s in ServingGroup %s is missing pods (%d/%d), recreating",
				targetRole.Name, roleObj.Name, groupName, len(pods), 1+int(roleToApply.WorkerReplicas))
			_, roleIndex := utils.GetParentNameAndOrdinal(roleObj.Name)
			if err := c.createPodsByRoleWithContext(ctx, roleToApply, applicable, roleIndex, servingGroupOrdinal, revisionToUse, hashToUse, applicableChain); err != nil {
				return fmt.Errorf("manageRoleReplicasPerGroup: failed to recreate pods for role %s/%s in ServingGroup %s: %w", targetRole.Name, roleObj.Name, groupName, err)
			}
		}
	}

	if roleCoordination(ms) != nil && !c.hasUpdateableOutdatedRoleInRound(ctx, ms, groupName, targetRole, roleList) {
		if handled, err := c.finishCoordinatedSurge(ctx, ms, groupName, targetRole, roleList, servingGroupOrdinal, newRevision, allowTargetStart); handled || err != nil {
			return err
		}
	}
	if len(roleList) < expectedCount {
		klog.V(2).Infof("manageRoleReplicasPerGroup: scaling UP role %s in ServingGroup %s: current=%d, expected=%d", targetRole.Name, groupName, len(roleList), expectedCount)
		return c.scaleUpRoles(ctx, ms, groupName, targetRole, roleList, expectedCount, servingGroupOrdinal, newRevision, allowTargetStart)
	}
	return nil
}

func (c *ModelServingController) hasUpdateableOutdatedRoleInRound(ctx context.Context,
	ms *workloadv1alpha1.ModelServing,
	groupName string,
	targetRole workloadv1alpha1.Role,
	roleList []datastore.Role,
) bool {
	partition, _, err := c.getPartition(rolePartition(ms, targetRole), roleReplicas(targetRole))
	if err != nil {
		klog.Errorf("hasUpdateableOutdatedRole: failed to calculate partition for role %s in ServingGroup %s: %v", targetRole.Name, groupName, err)
		return false
	}
	coordinated := roleCoordination(ms) != nil
	for _, role := range roleList {
		if partitionProtected(role.Name, partition) || role.Status == datastore.RoleDeleting {
			continue
		}
		sg := datastore.ServingGroup{Name: groupName}
		if !coordinated {
			sg.Revision = role.Revision
		}
		if c.compareRoleTemplate(ctx, ms, sg, targetRole.Name, role) == templateDifferent {
			return true
		}
	}
	return false
}

func (c *ModelServingController) emitRoleStatusEvent(ms *workloadv1alpha1.ModelServing, eventType, reason, message string) {
	if c != nil && c.recorder != nil && ms != nil {
		c.recorder.Event(ms, eventType, reason, message)
	}
}

func (c *ModelServingController) updateRoleStatus(ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID string, status datastore.RoleStatus) error {
	key := utils.GetNamespaceName(ms)
	previous := c.store.GetRoleStatus(key, groupName, roleName, roleID)
	if err := c.store.UpdateRoleStatus(key, groupName, roleName, roleID, status); err != nil {
		return err
	}
	if previous != status {
		c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "Role"+string(status),
			fmt.Sprintf("Role %s/%s in ServingGroup %s is now %s", roleName, roleID, groupName, status))
	}
	return nil
}

func (c *ModelServingController) getModelServingAndResourceDetails(resource metav1.Object) (*workloadv1alpha1.ModelServing, string, string, string) {
	ms, servingGroupName, err := c.getModelServingByChildResource(resource)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.V(4).Infof("modelServing of %s/%s has been deleted", resource.GetNamespace(), resource.GetName())
		} else {
			klog.Errorf("failed to get modelServing of %s/%s: %v", resource.GetNamespace(), resource.GetName(), err)
		}
		return nil, "", "", ""
	}
	return ms, servingGroupName, utils.GetRoleName(resource), utils.GetRoleID(resource)
}

func (c *ModelServingController) deleteTrackedPods(ctx context.Context, ms *workloadv1alpha1.ModelServing, key auxiliaryCleanupKey, selector labels.Selector, unitKind string) (bool, error) {
	podTargets, _ := c.podDeletions.LoadOrStore(key, &podDeletionTargets{})
	targets := podTargets.(*podDeletionTargets)
	if err := targets.Delete(ctx, c.kubeClientSet, ms, selector); err != nil {
		return false, err
	}
	names, err := targets.replacements(ctx, c.kubeClientSet, ms.Namespace, selector)
	if err != nil {
		return false, err
	}
	if len(names) > 0 {
		c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "DeletionIdentityChanged",
			fmt.Sprintf("Preserving replacement Pods %v; waiting for %s identity reconciliation", names, unitKind))
		return true, nil
	}
	return false, nil
}

func (c *ModelServingController) DeleteRole(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID string) (deleteErr error) {
	if err := c.store.UpdateRoleStatus(utils.GetNamespaceName(ms), groupName, roleName, roleID, datastore.RoleDeleting); err != nil {
		return err
	}
	c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "RoleDeleting",
		fmt.Sprintf("Role %s/%s in ServingGroup %s is now Deleting", roleName, roleID, groupName))
	defer func() {
		if deleteErr != nil {
			c.enqueueModelServing(ms)
		}
	}()

	if deleteErr = c.prepareRoleCleanup(ctx, ms, groupName, roleName, roleID); deleteErr != nil {
		return deleteErr
	}
	key := auxiliaryCleanupKey{ms.UID, groupName, roleName, roleID}
	selector := labels.SelectorFromSet(map[string]string{
		workloadv1alpha1.GroupNameLabelKey: groupName,
		workloadv1alpha1.RoleLabelKey:      roleName,
		workloadv1alpha1.RoleIDKey:         roleID,
	})
	replaced, err := c.deleteTrackedPods(ctx, ms, key, selector, "Role")
	if err != nil {
		deleteErr = err
		return fmt.Errorf("failed to delete pods of role %s/%s: %w", groupName, roleID, err)
	}
	if replaced {
		return nil
	}
	if deleteErr = c.runRoleDeletePlugins(ctx, ms, groupName, roleName, roleID); deleteErr != nil {
		return deleteErr
	}
	if c.isRoleDeleted(ms, groupName, roleName, roleID) {
		klog.V(2).Infof("Role %s of ServingGroup %s has been deleted", roleID, groupName)
		c.store.DeleteRole(utils.GetNamespaceName(ms), groupName, roleName, roleID)
		c.roleCleanups.Delete(key)
		c.podDeletions.Delete(key)
		c.enqueueModelServing(ms)
	}
	return nil
}

func (c *ModelServingController) handleReadyPod(ms *workloadv1alpha1.ModelServing, servingGroupName string, newPod *corev1.Pod) error {
	workload := ms
	var revisionErr error
	if len(ms.Spec.Plugins) > 0 || utils.ObjectRevision(newPod) != "" {
		var err error
		if workload, err = c.revisionHistory(context.Background(), ms).workload(context.Background(), utils.ObjectRevision(newPod)); err != nil {
			revisionErr = fmt.Errorf("resolve ready Pod revision: %w", err)
			c.enqueueModelServingAfter(ms, enqueueAfter)
		}
	}
	if revisionErr == nil {
		chain, err := c.buildPluginChain(workload)
		if err != nil {
			return fmt.Errorf("build plugin chain: %w", err)
		}
		if chain != nil {
			if err := chain.OnPodReady(context.Background(), &plugins.HookRequest{
				ModelServing:  workload,
				ServingGroup:  servingGroupName,
				RoleName:      utils.GetRoleName(newPod),
				RoleID:        utils.GetRoleID(newPod),
				IsEntry:       newPod.Labels[workloadv1alpha1.EntryLabelKey] == utils.Entry,
				Pod:           newPod,
				KubeClient:    c.kubeClientSet,
				ServiceLister: c.servicesLister,
			}); err != nil {
				return err
			}
		}
	}

	key := utils.GetNamespaceName(ms)
	roleName, roleID := utils.GetRoleName(newPod), utils.GetRoleID(newPod)
	roleTemplateHash := c.resolveRoleTemplateHash(ms, roleName, newPod)
	c.store.AddRunningPodToServingGroup(key, servingGroupName, newPod.Name, utils.ObjectRevision(newPod), roleTemplateHash, roleName, roleID)

	roleBecameRunning := false
	if roleReady, err := c.checkRoleReady(ms, servingGroupName, roleName, roleID); err != nil {
		klog.Warningf("failed to check role %s/%s readiness, skipping role status update: %v", roleName, roleID, err)
	} else if roleReady {
		if cur := c.store.GetRoleStatus(key, servingGroupName, roleName, roleID); cur != datastore.RoleRunning && cur != datastore.RoleDeleting {
			if err := c.updateRoleStatus(ms, servingGroupName, roleName, roleID, datastore.RoleRunning); err != nil {
				klog.Warningf("failed to update role %s/%s status to Running: %v", roleName, roleID, err)
			} else {
				roleBecameRunning = true
				if isCoordinatedRole(ms, roleName) {
					c.enqueueModelServing(ms)
				}
			}
		}
	}

	ready, err := c.checkServingGroupReady(ms, servingGroupName)
	if err != nil {
		return errors.Join(revisionErr, fmt.Errorf("failed to check ServingGroup status: %w", err))
	}
	if ready && c.store.GetServingGroupStatus(key, servingGroupName) == datastore.ServingGroupDeleting {
		return revisionErr
	}
	if ready {
		if err := c.store.UpdateServingGroupStatus(key, servingGroupName, datastore.ServingGroupRunning); err != nil {
			return fmt.Errorf("failed to set ServingGroup %s status: %w", servingGroupName, err)
		}
		c.enqueueModelServing(ms)
	} else if roleBecameRunning {
		c.enqueueModelServing(ms)
	}
	return revisionErr
}

func recoveryDisabled(ms *workloadv1alpha1.ModelServing) bool {
	grace := ms.Spec.Template.RestartGracePeriodSeconds
	return ms.Spec.RecoveryPolicy == workloadv1alpha1.NoneRestartPolicy || (grace != nil && *grace == -1)
}

func (c *ModelServingController) handleErrorPod(ms *workloadv1alpha1.ModelServing, servingGroupName string, errPod *corev1.Pod) error {
	// Recovery disabled: leave the pod to the kubelet (do not delete it), but mark it unavailable.
	if recoveryDisabled(ms) {
		if err := c.markPodUnavailable(ms, servingGroupName, errPod); err != nil {
			klog.Warningf("mark pod %s unavailable: %v", errPod.Name, err)
		}
		c.enqueueModelServing(ms)
		return nil
	}
	key := getPodGracePeriodKey(errPod)
	if _, loaded := c.graceMap.LoadOrStore(key, time.Now()); loaded {
		return nil
	}
	if err := c.markPodUnavailable(ms, servingGroupName, errPod); err != nil {
		c.graceMap.Delete(key)
		return err
	}
	go c.handlePodAfterGraceTime(ms, errPod)
	c.enqueueModelServing(ms)
	return nil
}

func (c *ModelServingController) markPodUnavailable(ms *workloadv1alpha1.ModelServing, servingGroupName string, errPod *corev1.Pod) error {
	key := utils.GetNamespaceName(ms)
	c.store.DeleteRunningPodFromServingGroup(key, servingGroupName, errPod.Name)

	roleName, roleID := utils.GetRoleName(errPod), utils.GetRoleID(errPod)
	if c.store.GetRoleStatus(key, servingGroupName, roleName, roleID) == datastore.RoleRunning {
		if err := c.updateRoleStatus(ms, servingGroupName, roleName, roleID, datastore.RoleCreating); err != nil {
			klog.Warningf("failed to update role %s/%s status to Creating: %v", roleName, roleID, err)
		}
	}
	if c.store.GetServingGroupStatus(key, servingGroupName) == datastore.ServingGroupRunning {
		if err := c.store.UpdateServingGroupStatus(key, servingGroupName, datastore.ServingGroupCreating); err != nil {
			return fmt.Errorf("update ServingGroup status failed: %w", err)
		}
	}
	return nil
}

func (c *ModelServingController) handlePodAfterGraceTime(ms *workloadv1alpha1.ModelServing, errPod *corev1.Pod) {
	defer c.graceMap.Delete(getPodGracePeriodKey(errPod))
	if grace := ms.Spec.Template.RestartGracePeriodSeconds; grace != nil && *grace > 0 {
		time.Sleep(time.Duration(*grace) * time.Second)
		newPod, err := c.podsLister.Pods(ms.Namespace).Get(errPod.Name)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				klog.Errorf("cannot get pod %s after grace time: %v", errPod.Name, err)
			}
			return
		}
		if newPod.UID != errPod.UID {
			return
		}
		// An unfinished in-place update counts as not recovered, unless the Pod finished
		// the update it failed in and started another, which has its own progress deadline.
		if inplace.StartedAnotherUpdate(errPod, newPod) {
			return
		}
		if utils.IsPodRunningAndReady(newPod) && !inplace.IsUpdating(newPod) {
			return
		}
	}
	if err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Delete(context.TODO(), errPod.Name, *metav1.NewPreconditionDeleteOptions(string(errPod.UID))); err != nil {
		klog.Errorf("cannot delete pod %s for recovery: %v", errPod.Name, err)
		return
	}
	klog.V(2).Infof("%s deleted for recovery", errPod.Name)
}

func (c *ModelServingController) handleDeletedPod(ms *workloadv1alpha1.ModelServing, servingGroupName string, pod *corev1.Pod) error {
	switch ms.Spec.RecoveryPolicy {
	case workloadv1alpha1.ServingGroupRecreate:
		if err := c.deleteServingGroup(context.TODO(), ms, servingGroupName); err != nil {
			klog.Errorf("failed to delete ServingGroup %s: %v", servingGroupName, err)
		}
	case workloadv1alpha1.RoleRecreate:
		key := utils.GetNamespaceName(ms)
		switch c.store.GetServingGroupStatus(key, servingGroupName) {
		case datastore.ServingGroupDeleting:
			if err := c.deleteServingGroup(context.TODO(), ms, servingGroupName); err != nil {
				klog.Errorf("failed to delete ServingGroup %s: %v", servingGroupName, err)
			}
			return nil
		case datastore.ServingGroupRunning:
			if err := c.store.UpdateServingGroupStatus(key, servingGroupName, datastore.ServingGroupCreating); err != nil {
				return fmt.Errorf("failed to set ServingGroup %s status: %w", servingGroupName, err)
			}
		}
		return c.DeleteRole(context.Background(), ms, servingGroupName, utils.GetRoleName(pod), utils.GetRoleID(pod))
	case workloadv1alpha1.NoneRestartPolicy:
		if err := c.markPodUnavailable(ms, servingGroupName, pod); err != nil {
			klog.Warningf("mark pod %s unavailable: %v", pod.Name, err)
		}
		c.enqueueModelServing(ms)
	}
	return nil
}

func (c *ModelServingController) checkServingGroupReady(ms *workloadv1alpha1.ModelServing, servingGroupName string) (bool, error) {
	return c.checkServingGroupReadyWithContext(c.withRevisionHistory(context.Background(), ms), ms, servingGroupName)
}

func (c *ModelServingController) checkServingGroupReadyWithContext(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName string) (bool, error) {
	roles, err := c.rolesForServingGroupReadinessWithContext(ctx, ms, servingGroupName)
	if err != nil {
		return false, err
	}
	expectedPods := 0
	for _, role := range roles {
		replicas := roleReplicas(role)
		if replicas == 0 {
			continue
		}
		expectedPods += replicas
		roleList, err := c.store.GetRoleList(utils.GetNamespaceName(ms), servingGroupName, role.Name)
		if err != nil {
			return false, err
		}
		if len(roleList) != replicas {
			return false, nil
		}
		for _, r := range roleList {
			if r.Status != datastore.RoleRunning {
				return false, nil
			}
			if ready, err := c.checkRoleReadyInRound(ctx, ms, servingGroupName, role.Name, r.Name); err != nil || !ready {
				return false, err
			}
		}
	}
	return expectedPods > 0, nil
}

func (c *ModelServingController) checkRoleReadyInRound(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID string) (bool, error) {
	pods, err := c.rolePodsInRound(ctx, ms, groupName, roleName, roleID)
	if err != nil {
		return false, err
	}
	instances, err := c.store.GetRoleList(utils.GetNamespaceName(ms), groupName, roleName)
	if err != nil {
		return false, err
	}
	for _, instance := range instances {
		if instance.Name != roleID {
			continue
		}
		if instance.Status == datastore.RoleDeleting {
			return false, nil
		}
		if roleCoordination(ms) != nil && ms.ResourceVersion != "" {
			live, pod, err := c.coordinatedLiveRole(ctx, ms, groupName, roleName, instance)
			if err != nil || pod == nil {
				return false, err
			}
			instance = live
		}
		role, revision, _, err := c.appliedRoleTemplate(ctx, ms, groupName, roleName, instance)
		if err != nil {
			return false, err
		}
		return rolePodsComplete(ms, groupName, roleID, role, revision, pods, true), nil
	}
	return false, nil
}

// Role mode uses current instance counts; each instance's worker layout is
// resolved separately. SG mode uses its applied snapshot with current counts.
func (c *ModelServingController) rolesForServingGroupReadinessWithContext(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName string) ([]workloadv1alpha1.Role, error) {
	if isRoleRollingUpdate(ms) {
		return ms.Spec.Template.Roles, nil
	}
	revision, _ := c.store.GetServingGroupRevision(utils.GetNamespaceName(ms), groupName)
	return c.revisionHistory(ctx, ms).roles(ctx, revision)
}

func (c *ModelServingController) getModelServingByChildResource(resource metav1.Object) (*workloadv1alpha1.ModelServing, string, error) {
	modelServingName, servingGroupName, ok := utils.GetModelServingAndGroupByLabel(resource.GetLabels())
	if !ok {
		return nil, "", fmt.Errorf("cannot get modelServing name and ServingGroup name from resource %s/%s", resource.GetNamespace(), resource.GetName())
	}
	ms, err := c.modelServingLister.ModelServings(resource.GetNamespace()).Get(modelServingName)
	if err != nil {
		return nil, "", err
	}
	return ms, servingGroupName, nil
}

func (c *ModelServingController) shouldSkipHandling(ms *workloadv1alpha1.ModelServing, servingGroupName string, obj metav1.Object) bool {
	if !utils.IsOwnedByModelServingWithUID(obj, ms.UID) {
		klog.V(4).Infof("object %s/%s not owned by ModelServing %s/%s, skip handling", obj.GetNamespace(), obj.GetName(), ms.Namespace, ms.Name)
		return true
	}
	if !hasGeneratedIdentity(ms, servingGroupName, obj.GetLabels()) {
		klog.Warningf("object %s/%s has non-generated identity for ModelServing %s/%s, skip handling", obj.GetNamespace(), obj.GetName(), ms.Namespace, ms.Name)
		return true
	}
	return false
}

func hasGeneratedIdentity(ms *workloadv1alpha1.ModelServing, servingGroupName string, labels map[string]string) bool {
	if parent, ordinal := utils.GetParentNameAndOrdinal(servingGroupName); parent != ms.Name || ordinal < 0 {
		return false
	}
	roleID, ok := labels[workloadv1alpha1.RoleIDKey]
	if !ok {
		return true
	}
	parent, ordinal := utils.GetParentNameAndOrdinal(roleID)
	return parent == labels[workloadv1alpha1.RoleLabelKey] && ordinal >= 0
}

func getMetaObject(obj any) metav1.Object {
	if metaObj, ok := obj.(metav1.Object); ok {
		return metaObj
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if metaObj, ok := tombstone.Obj.(metav1.Object); ok {
			return metaObj
		}
	}
	return nil
}

func isOwnedByModelServing(metaObj metav1.Object) bool {
	for _, ownerRef := range metaObj.GetOwnerReferences() {
		if ownerRef.APIVersion == workloadv1alpha1.SchemeGroupVersion.String() && ownerRef.Kind == "ModelServing" {
			return true
		}
	}
	return false
}

// Informer callbacks must not finalize deletion; workqueue retries cleanup first.
func (c *ModelServingController) handleDeletionInProgress(ms *workloadv1alpha1.ModelServing, servingGroupName, roleName, roleID string) bool {
	key := utils.GetNamespaceName(ms)
	if c.store.GetServingGroupStatus(key, servingGroupName) == datastore.ServingGroupDeleting ||
		(roleName != "" && roleID != "" && c.store.GetRoleStatus(key, servingGroupName, roleName, roleID) == datastore.RoleDeleting) {
		c.enqueueModelServing(ms)
		return true
	}
	return false
}

func (c *ModelServingController) isServingGroupDeleted(ms *workloadv1alpha1.ModelServing, servingGroupName string) bool {
	if c.store.GetServingGroupStatus(utils.GetNamespaceName(ms), servingGroupName) != datastore.ServingGroupDeleting {
		return false
	}
	groupKey := servingGroupPodKey(ms, servingGroupName)
	pods, err := c.getPodsByIndex(GroupNameKey, groupKey)
	if err != nil || len(pods) != 0 {
		if err != nil {
			klog.Errorf("failed to get pods for ServingGroup %s: %v", servingGroupName, err)
		}
		return false
	}
	if c.podGroupManager.HasPodGroupCRD() {
		pgs, err := c.getPodGroupsByIndex(GroupNameKey, groupKey)
		if err != nil || len(pgs) != 0 {
			if err != nil {
				klog.Errorf("failed to get podGroups for ServingGroup %s: %v", servingGroupName, err)
			}
			return false
		}
	}
	return true
}

func (c *ModelServingController) isRoleDeleted(ms *workloadv1alpha1.ModelServing, servingGroupName, roleName, roleID string) bool {
	if c.store.GetRoleStatus(utils.GetNamespaceName(ms), servingGroupName, roleName, roleID) != datastore.RoleDeleting {
		return false
	}
	pods, err := c.getPodsByIndex(RoleIDKey, rolePodKey(ms, servingGroupName, roleName, roleID))
	if err != nil {
		klog.Errorf("failed to get pods for role %s/%s in ServingGroup %s: %v", roleName, roleID, servingGroupName, err)
		return false
	}
	return len(pods) == 0
}

func objectsByIndex[T any](indexer cache.Indexer, indexName, indexValue, kind string) ([]T, error) {
	if _, exists := indexer.GetIndexers()[indexName]; !exists {
		return nil, fmt.Errorf("%s indexer %s not found", kind, indexName)
	}
	objs, err := indexer.ByIndex(indexName, indexValue)
	if err != nil {
		return nil, err
	}
	res := make([]T, 0, len(objs))
	for _, obj := range objs {
		typed, ok := obj.(T)
		if !ok {
			klog.Errorf("unexpected object type in %s indexer: %T", kind, obj)
			continue
		}
		res = append(res, typed)
	}
	return res, nil
}

func (c *ModelServingController) getPodsByIndex(indexName, indexValue string) ([]*corev1.Pod, error) {
	return objectsByIndex[*corev1.Pod](c.podsInformer.GetIndexer(), indexName, indexValue, "pod")
}

func (c *ModelServingController) getPodGroupsByIndex(indexName, indexValue string) ([]*schedulingv1beta1.PodGroup, error) {
	if c.podGroupManager == nil || !c.podGroupManager.HasPodGroupCRD() {
		return nil, nil
	}
	pgInformer := c.podGroupManager.GetPodGroupInformer()
	if pgInformer == nil || pgInformer.GetIndexer() == nil {
		return nil, fmt.Errorf("podGroup informer is not initialized")
	}
	return objectsByIndex[*schedulingv1beta1.PodGroup](pgInformer.GetIndexer(), indexName, indexValue, "podGroup")
}

// entryPodLabelSelector matches one entry pod per ServingGroup so HPA/KEDA scale
// subresource metrics count ServingGroups rather than total pods.
func entryPodLabelSelector(ms *workloadv1alpha1.ModelServing) string {
	selector := labels.Set{
		workloadv1alpha1.ModelServingNameLabelKey: ms.Name,
		workloadv1alpha1.EntryLabelKey:            utils.Entry,
	}
	if len(ms.Spec.Template.Roles) > 0 {
		roleName := ms.Spec.Template.Roles[0].Name
		selector[workloadv1alpha1.RoleLabelKey] = roleName
		selector[workloadv1alpha1.RoleIDKey] = utils.GenerateRoleID(roleName, 0)
	}
	return selector.String()
}

func resolveCurrentRevision(existing, updateRevision string, rolloutComplete bool, revisionCount map[string]int) string {
	if existing != "" {
		if rolloutComplete {
			return updateRevision
		}
		return existing
	}
	if rolloutComplete || len(revisionCount) == 0 {
		return updateRevision
	}
	bestRev, maxCount := updateRevision, 0
	for rev, count := range revisionCount {
		if count > maxCount {
			bestRev, maxCount = rev, count
		}
	}
	return bestRev
}

func (c *ModelServingController) updateModelServingStatusInRound(ctx context.Context,
	ms *workloadv1alpha1.ModelServing,
	revision string,
	rolloutPolicy *roleRolloutPolicy,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestMS, err := c.modelServingLister.ModelServings(ms.Namespace).Get(ms.Name)
		if err != nil {
			return err
		}
		key := utils.GetNamespaceName(latestMS)
		groups, err := c.store.GetServingGroupByModelServing(key)
		coordinatedZero := roleCoordination(latestMS) != nil && modelServingReplicas(latestMS) == 0
		if err != nil || (len(groups) == 0 && coordinatedZero) {
			if err != nil && !errors.Is(err, datastore.ErrServingGroupNotFound) {
				return err
			}
			copy := latestMS.DeepCopy()
			rolloutPolicy.setCondition(copy)
			c.revisionHistory(ctx, ms).copyCollisionCount(copy)
			copy.Status.UnschedulableReplicas, copy.Status.UnschedulableSince = 0, nil
			copy.Status.UpdateRevision = revision
			copy.Status.LabelSelector = entryPodLabelSelector(latestMS)
			if coordinatedZero {
				// Removing all groups does not prove an unfinished target completed; keep baseline.
				copy.Status.Replicas, copy.Status.AvailableReplicas = 0, 0
				copy.Status.CurrentReplicas, copy.Status.UpdatedReplicas = 0, 0
				copy.Status.ObservedGeneration = latestMS.Generation
			} else {
				copy.Status.CurrentRevision = revision
			}
			if reflect.DeepEqual(latestMS.Status, copy.Status) {
				return nil
			}
			_, err = c.modelServingClient.WorkloadV1alpha1().ModelServings(copy.Namespace).UpdateStatus(context.TODO(), copy, metav1.UpdateOptions{})
			return err
		}

		replicas := modelServingReplicas(latestMS)
		partition, _, err := c.getPartition(modelServingPartition(latestMS), replicas)
		if err != nil {
			return fmt.Errorf("failed to resolve rollout partition: %w", err)
		}
		pendingSurge, err := c.hasPendingSurge(ctx, latestMS, groups)
		if err != nil {
			return fmt.Errorf("observe surge of %s: %w", key, err)
		}

		var available, updated, unschedulable int
		var oldestUnschedulable *metav1.Time
		var progressingGroups, updatedGroups, currentGroups []int
		revisionCount := make(map[string]int)
		referencedRevisions := make([]string, 0, len(groups))
		roleCountsComplete := true
		rolloutActive := pendingSurge || c.hasUpdateableOutdatedServingGroup(ctx, latestMS, groups, revision, partition)

		for _, group := range groups {
			_, ordinal := utils.GetParentNameAndOrdinal(group.Name)
			if group.Revision != "" {
				referencedRevisions = append(referencedRevisions, group.Revision)
			}
			roles, err := c.store.GetRolesByGroup(key, group.Name)
			if err != nil {
				return fmt.Errorf("collect Role revision references for %s: %w", group.Name, err)
			}
			for _, desired := range latestMS.Spec.Template.Roles {
				if len(roles[desired.Name]) != roleReplicas(desired) {
					roleCountsComplete = false
				}
			}
			for _, instances := range roles {
				for _, role := range instances {
					if role != nil && role.Revision != "" {
						referencedRevisions = append(referencedRevisions, role.Revision)
					}
				}
			}
			if group.Status == datastore.ServingGroupDeleting {
				progressingGroups = append(progressingGroups, ordinal)
				continue
			}

			if group.Status == datastore.ServingGroupRunning && roleCoordination(latestMS) == nil {
				available++
			} else if ok, err := c.checkServingGroupReadyWithContext(ctx, latestMS, group.Name); ok && err == nil {
				if err := c.store.UpdateServingGroupStatus(key, group.Name, datastore.ServingGroupRunning); err != nil {
					return fmt.Errorf("failed to set servingGroup %s status: %w", group.Name, err)
				}
				available++
				klog.V(2).Infof("Update servingGroup %s status to Running", group.Name)
			} else {
				if roleCoordination(latestMS) != nil && group.Status == datastore.ServingGroupRunning {
					if err := c.store.UpdateServingGroupStatus(key, group.Name, datastore.ServingGroupCreating); err != nil {
						return err
					}
				}
				progressingGroups = append(progressingGroups, ordinal)
				since, isUnschedulable, err := c.servingGroupUnschedulableSince(latestMS, group.Name)
				if err != nil {
					return fmt.Errorf("failed to check whether servingGroup %s is unschedulable: %w", group.Name, err)
				}
				if isUnschedulable {
					unschedulable++
					if since != nil && (oldestUnschedulable == nil || since.Before(oldestUnschedulable)) {
						oldestUnschedulable = since
					}
				}
			}

			if c.compareServingGroupTemplate(ctx, latestMS, group, revision) == templateEquivalent {
				updated++
				updatedGroups = append(updatedGroups, ordinal)
			} else {
				currentGroups = append(currentGroups, ordinal)
				revisionCount[group.Revision]++
			}
		}

		progressActive := pendingSurge || len(progressingGroups) > 0 || len(groups) != replicas || available != replicas
		rolloutComplete := !pendingSurge && roleCountsComplete && updated == replicas && available == replicas && len(groups) == replicas
		currentRevision := resolveCurrentRevision(latestMS.Status.CurrentRevision, revision, rolloutComplete, revisionCount)

		current := 0
		for _, group := range groups {
			if (currentRevision == revision && c.compareServingGroupTemplate(ctx, latestMS, group, revision) == templateEquivalent) ||
				(currentRevision != revision && group.Revision == currentRevision) {
				current++
			}
		}

		copy := latestMS.DeepCopy()
		conditionChanged := utils.SetConditionWithRolloutAndProgressState(
			copy, progressingGroups, updatedGroups, currentGroups, rolloutActive, progressActive,
		)
		c.revisionHistory(ctx, ms).copyCollisionCount(copy)
		coordinationChanged, coordinationCond := rolloutPolicy.setCondition(copy)

		copy.Status.Replicas = int32(len(groups))
		copy.Status.AvailableReplicas = int32(available)
		copy.Status.UpdatedReplicas = int32(updated)
		copy.Status.CurrentReplicas = int32(current)
		copy.Status.UnschedulableReplicas = int32(unschedulable)
		if !oldestUnschedulable.Equal(copy.Status.UnschedulableSince) {
			copy.Status.UnschedulableSince = oldestUnschedulable
		}
		revisionUpdated := copy.Status.CurrentRevision != currentRevision || copy.Status.UpdateRevision != revision
		copy.Status.CurrentRevision = currentRevision
		copy.Status.UpdateRevision = revision
		if modelServingPartition(copy) == nil && copy.Spec.Replicas != nil &&
			copy.Status.UpdatedReplicas == *copy.Spec.Replicas &&
			copy.Status.AvailableReplicas == *copy.Spec.Replicas &&
			copy.Status.Replicas == *copy.Spec.Replicas {
			copy.Status.CurrentReplicas = copy.Status.UpdatedReplicas
		}
		copy.Status.ObservedGeneration = latestMS.Generation
		copy.Status.LabelSelector = entryPodLabelSelector(latestMS)

		if !conditionChanged && !coordinationChanged && reflect.DeepEqual(latestMS.Status, copy.Status) {
			return nil
		}
		if _, err := c.modelServingClient.WorkloadV1alpha1().ModelServings(copy.Namespace).UpdateStatus(context.TODO(), copy, metav1.UpdateOptions{}); err != nil {
			return err
		}
		if coordinationChanged && coordinationCond != nil {
			eventType := corev1.EventTypeNormal
			if coordinationCond.Status == metav1.ConditionTrue {
				eventType = corev1.EventTypeWarning
			}
			c.emitRoleStatusEvent(latestMS, eventType, coordinationCond.Reason, coordinationCond.Message)
		}
		if revisionUpdated && !progressActive && !rolloutActive && !hasProtectedReplicas(latestMS) && c.revisionHistory(ctx, ms).errors() == nil {
			if cleanupErr := utils.CleanupOldControllerRevisions(context.TODO(), c.kubeClientSet, copy, referencedRevisions...); cleanupErr != nil {
				klog.Warningf("Failed to cleanup old ControllerRevisions after updating revision status for ModelServing %s/%s: %v", copy.Namespace, copy.Name, cleanupErr)
			}
		}
		return nil
	})
}

func isNonZeroPartition(p *intstr.IntOrString) bool {
	return p != nil && p.String() != "0" && p.String() != "0%"
}

func hasProtectedReplicas(ms *workloadv1alpha1.ModelServing) bool {
	if isNonZeroPartition(modelServingPartition(ms)) {
		return true
	}
	for _, role := range ms.Spec.Template.Roles {
		if isNonZeroPartition(rolePartition(ms, role)) {
			return true
		}
	}
	return false
}

func (c *ModelServingController) getPartition(partitionConfig *intstr.IntOrString, replicas int) (int, bool, error) {
	if partitionConfig == nil {
		return 0, false, nil
	}
	partition, err := intstr.GetScaledValueFromIntOrPercent(partitionConfig, replicas, true)
	return partition, true, err
}

func partitionProtected(name string, partition int) bool {
	_, ordinal := utils.GetParentNameAndOrdinal(name)
	return ordinal < partition
}

func modelServingPartition(ms *workloadv1alpha1.ModelServing) *intstr.IntOrString {
	if isRoleRollingUpdate(ms) || ms.Spec.RolloutStrategy == nil || ms.Spec.RolloutStrategy.RollingUpdateConfiguration == nil {
		return nil
	}
	return ms.Spec.RolloutStrategy.RollingUpdateConfiguration.Partition
}

func rolePartition(ms *workloadv1alpha1.ModelServing, role workloadv1alpha1.Role) *intstr.IntOrString {
	if !isRoleRollingUpdate(ms) {
		return nil
	}
	return role.Partition
}

func modelServingReplicas(ms *workloadv1alpha1.ModelServing) int {
	if ms.Spec.Replicas == nil {
		return 0
	}
	return int(*ms.Spec.Replicas)
}

func roleReplicas(role workloadv1alpha1.Role) int {
	if role.Replicas == nil {
		return 1
	}
	return int(*role.Replicas)
}

// forEachMissingOrdinal visits at most limit missing ordinals in [0, expectedCount).
func forEachMissingOrdinal(expectedCount int, existingOrdinals []int, limit int, handler func(int) bool) {
	if expectedCount <= 0 || limit <= 0 {
		return
	}
	existing := sets.New[int]()
	for _, ordinal := range existingOrdinals {
		if ordinal >= 0 && ordinal < expectedCount {
			existing.Insert(ordinal)
		}
	}
	for ordinal, visited := 0, 0; ordinal < expectedCount && visited < limit; ordinal++ {
		if existing.Has(ordinal) {
			continue
		}
		visited++
		if !handler(ordinal) {
			return
		}
	}
}

func (c *ModelServingController) scaleDownServingGroups(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupList []datastore.ServingGroup, expectedCount int) error {
	scores := make([]deletionScore, 0, len(servingGroupList))
	for _, group := range servingGroupList {
		if group.Status != datastore.ServingGroupDeleting {
			scores = append(scores, c.calculateServingGroupScore(ms, group.Name))
		}
	}
	if len(scores) <= expectedCount {
		return nil
	}
	sortByDeletionPriority(scores)
	var errs []error
	for _, target := range scores[:len(scores)-expectedCount] {
		klog.V(2).Infof("Scaling down serving group %s (priority: %d, deletion cost: %d, index: %d)", target.Name, target.Priority, target.DeletionCost, target.Index)
		errs = append(errs, c.deleteServingGroup(ctx, ms, target.Name))
	}
	return errors.Join(errs...)
}

func (c *ModelServingController) buildPluginChain(ms *workloadv1alpha1.ModelServing) (*plugins.Chain, error) {
	if ms == nil {
		return nil, nil
	}
	var chain *plugins.Chain
	if len(ms.Spec.Plugins) > 0 {
		if c.pluginsRegistry == nil {
			return nil, fmt.Errorf("plugin registry is not initialized")
		}
		var err error
		chain, err = plugins.NewChain(c.pluginsRegistry, ms.Spec.Plugins)
		if err != nil {
			return nil, err
		}
	}
	// Managed plugins run after the configured ones so they observe user plugin output.
	if drainPlugin := plugins.NewDrainPlugin(ms); drainPlugin != nil {
		chain = chain.WithManagedPlugin(drainPlugin, nil)
	}
	// The managed ModelExpress plugin runs last.
	if mxPlugin := plugins.NewModelExpressPlugin(ms, c.modelExpressServerAddress); mxPlugin != nil {
		chain = chain.WithManagedPlugin(mxPlugin, plugins.ModelExpressPluginScope(ms))
	}
	return chain, nil
}

func (c *ModelServingController) runModelServingSyncPlugins(ctx context.Context, ms *workloadv1alpha1.ModelServing) error {
	chain, err := c.buildPluginChain(ms)
	if err != nil {
		return fmt.Errorf("build plugin chain: %w", err)
	}
	if chain == nil {
		return nil
	}
	res := chain.OnModelServingSync(ctx, &plugins.HookRequest{
		ModelServing: ms, KubeClient: c.kubeClientSet, ServiceLister: c.servicesLister,
	})
	if res.Err != nil {
		if !res.Continue {
			return fmt.Errorf("run OnModelServingSync for ModelServing %s/%s: %w", ms.Namespace, ms.Name, res.Err)
		}
		klog.Errorf("ModelServing %s/%s OnModelServingSync failed (continuing reconcile): %v", ms.Namespace, ms.Name, res.Err)
	}
	if res.RequeueAfter > 0 {
		c.enqueueModelServingAfter(ms, res.RequeueAfter)
	}
	return nil
}

func (c *ModelServingController) runRoleDeletePlugins(ctx context.Context, ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID string) error {
	chain, err := c.buildPluginChain(ms)
	if err != nil {
		return fmt.Errorf("build Role delete plugin chain: %w", err)
	}
	if chain == nil {
		return nil
	}
	_, roleIndex := utils.GetParentNameAndOrdinal(roleID)
	var role *workloadv1alpha1.Role
	for i := range ms.Spec.Template.Roles {
		if ms.Spec.Template.Roles[i].Name == roleName {
			role = ms.Spec.Template.Roles[i].DeepCopy()
			break
		}
	}
	cleanup, _ := c.roleCleanups.LoadOrStore(auxiliaryCleanupKey{ms.UID, groupName, roleName, roleID}, &plugins.RoleCleanup{})
	return chain.OnRoleDelete(ctx, &plugins.HookRequest{
		Cleanup: cleanup.(*plugins.RoleCleanup), ModelServing: ms, ServingGroup: groupName,
		RoleName: roleName, RoleID: roleID, RoleIndex: roleIndex, Role: role,
		KubeClient: c.kubeClientSet, ServiceLister: c.servicesLister,
	})
}

func (c *ModelServingController) recordCreatedRole(ms *workloadv1alpha1.ModelServing, groupName, roleName, roleID, revision, appliedHash string) {
	c.store.AddRole(utils.GetNamespaceName(ms), groupName, roleName, roleID, revision, appliedHash)
	c.emitRoleStatusEvent(ms, corev1.EventTypeNormal, "RoleCreating",
		fmt.Sprintf("Role %s/%s in ServingGroup %s is now Creating", roleName, roleID, groupName))
}

func (c *ModelServingController) CreatePodsForServingGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupIndex int, revision string, roles []workloadv1alpha1.Role) error {
	servingGroupName := utils.GenerateServingGroupName(ms.Name, servingGroupIndex)
	if cfg := utils.ParseDrainConfig(ms); cfg.Invalid {
		c.recorder.Event(ms, corev1.EventTypeWarning, "InvalidDrainTimeout", cfg.Reason)
	}
	for _, role := range roles {
		for i := 0; i < int(*role.Replicas); i++ {
			appliedHash, err := c.createPodsByRole(ctx, *role.DeepCopy(), ms, i, servingGroupIndex, revision)
			if err != nil {
				return err
			}
			c.recordCreatedRole(ms, servingGroupName, role.Name, utils.GenerateRoleID(role.Name, i), revision, appliedHash)
		}
	}
	return nil
}

// Return the rendered hash so store records and Pod identity agree after normalization.
func (c *ModelServingController) createPodsByRole(ctx context.Context, role workloadv1alpha1.Role, ms *workloadv1alpha1.ModelServing, roleIndex int, servingGroupOrdinal int, revision string) (string, error) {
	if revision == c.revisionTarget(ctx, ms) {
		if err := c.ensureTargetRevision(ctx, ms, revision); err != nil {
			return "", err
		}
	}
	applicable, err := c.modelServingForRevision(ctx, ms, revision)
	if err != nil {
		return "", err
	}
	role, err = historicalRole(applicable, role.Name, revision)
	if err != nil {
		return "", err
	}
	hash, err := utils.RoleRevisionHash(applicable, role.Name)
	if err != nil {
		return "", err
	}
	chain, err := c.buildPluginChain(applicable)
	if err != nil {
		return "", err
	}
	servingGroupName := utils.GenerateServingGroupName(applicable.Name, servingGroupOrdinal)
	roleID := utils.GenerateRoleID(role.Name, roleIndex)
	if err := c.runRoleSyncPlugins(ctx, chain, applicable, servingGroupName, &role, roleID); err != nil {
		return "", fmt.Errorf("sync plugins for Role %s/%s in ServingGroup %s: %w", role.Name, roleID, servingGroupName, err)
	}
	return hash, c.createPodsByRoleWithContext(ctx, role, applicable, roleIndex, servingGroupOrdinal, revision, hash, chain)
}

func (c *ModelServingController) runRoleSyncPlugins(ctx context.Context, chain *plugins.Chain, ms *workloadv1alpha1.ModelServing, servingGroupName string, role *workloadv1alpha1.Role, roleID string) error {
	if chain == nil {
		return nil
	}
	_, roleIndex := utils.GetParentNameAndOrdinal(roleID)
	if err := chain.OnRoleSync(ctx, &plugins.HookRequest{
		ModelServing: ms, ServingGroup: servingGroupName, RoleName: role.Name, RoleID: roleID,
		RoleIndex: roleIndex, Role: role.DeepCopy(), KubeClient: c.kubeClientSet, ServiceLister: c.servicesLister,
	}); err != nil {
		c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "PluginError", err.Error())
		return err
	}
	return nil
}

func (c *ModelServingController) createPodsByRoleWithContext(ctx context.Context, role workloadv1alpha1.Role, ms *workloadv1alpha1.ModelServing, roleIndex, servingGroupOrdinal int, revision, roleTemplateHash string, chain *plugins.Chain) error {
	// Pod rendering mutates nested container fields; never alter revision inputs.
	role = *role.DeepCopy()
	servingGroupName := utils.GenerateServingGroupName(ms.Name, servingGroupOrdinal)
	roleID := utils.GenerateRoleID(role.Name, roleIndex)
	entryPod := utils.GenerateEntryPod(role, ms, servingGroupName, roleID, revision, roleTemplateHash)
	taskName := c.podGroupManager.GenerateTaskName(role.Name, roleIndex)
	c.podGroupManager.AnnotatePodWithPodGroup(entryPod, ms, servingGroupName, taskName)
	if err := c.createPod(ctx, ms, servingGroupName, role.Name, roleID, role.DeepCopy(), entryPod, true, chain, "entry"); err != nil {
		return err
	}
	if roleCoordination(ms) != nil {
		// The accepted entry has already started this Role, even if a worker
		// creation fails. Keep it in the rollout ledger and retry its missing
		// members rather than issuing another start or skipping its ordinal.
		c.store.AddRole(utils.GetNamespaceName(ms), servingGroupName, role.Name, roleID, revision, roleTemplateHash)
	}
	if role.WorkerReplicas > 0 && role.WorkerTemplate == nil {
		klog.Errorf("WorkerTemplate is required when workerReplicas > 0 for role %s. This should have been caught by webhook validation.", role.Name)
		return nil
	}

	for i := 1; i <= int(role.WorkerReplicas); i++ {
		workerPod := utils.GenerateWorkerPod(role, ms, servingGroupName, roleID, i, revision, roleTemplateHash)
		c.podGroupManager.AnnotatePodWithPodGroup(workerPod, ms, servingGroupName, taskName)
		if err := c.createPod(ctx, ms, servingGroupName, role.Name, roleID, role.DeepCopy(), workerPod, false, chain, "worker"); err != nil {
			return err
		}
	}
	return nil
}

func (c *ModelServingController) createPod(
	ctx context.Context,
	ms *workloadv1alpha1.ModelServing,
	servingGroupName, roleName, roleID string,
	role *workloadv1alpha1.Role,
	pod *corev1.Pod,
	isEntry bool,
	chain *plugins.Chain,
	roleKind string,
) error {
	if chain != nil {
		req := &plugins.HookRequest{
			ModelServing: ms, ServingGroup: servingGroupName, RoleName: roleName, RoleID: roleID,
			Role: role, IsEntry: isEntry, Pod: pod, KubeClient: c.kubeClientSet, ServiceLister: c.servicesLister,
		}
		if err := chain.OnPodCreate(ctx, req); err != nil {
			c.emitRoleStatusEvent(ms, corev1.EventTypeWarning, "PluginError", err.Error())
			return fmt.Errorf("execute OnPodCreate failed for %s pod %s: %w", roleKind, pod.Name, err)
		}
	}

	if roleCoordination(ms) != nil {
		delete(pod.Annotations, surgeAnnotation)
		temporary, _ := ctx.Value(coordinatedSurgeKey{}).(bool)
		if !temporary {
			marked, err := c.markedPods(ms, surgeRole, RoleIDKey, rolePodKey(ms, servingGroupName, roleName, roleID))
			if err != nil {
				return err
			}
			temporary = len(marked) > 0
		}
		if temporary {
			setSurgeScope(pod, surgeRole)
		}
	} else if scope, ok := ctx.Value(surgeScopeKey{}).(string); ok {
		setSurgeScope(pod, scope)
	}

	_, err := c.kubeClientSet.CoreV1().Pods(ms.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create %s pod %s: %w", roleKind, pod.Name, err)
	}

	return c.verifyExistingPod(ctx, ms, servingGroupName, roleName, roleID, roleKind, pod)
}

func (c *ModelServingController) verifyExistingPod(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName, roleName, roleID, roleKind string, expected *corev1.Pod) error {
	existing, err := c.podsLister.Pods(ms.Namespace).Get(expected.Name)
	if err != nil || (roleCoordination(ms) != nil && ms.ResourceVersion != "") {
		existing, err = c.kubeClientSet.CoreV1().Pods(ms.Namespace).Get(ctx, expected.Name, metav1.GetOptions{})
	}
	if err != nil {
		return fmt.Errorf("failed to verify existing %s pod %s: %w", roleKind, expected.Name, err)
	}
	existingHash, expectedHash := utils.ObjectRoleTemplateHash(existing), utils.ObjectRoleTemplateHash(expected)
	hashMatches := existingHash == "" || expectedHash == "" || existingHash == expectedHash
	if !hashMatches {
		if historical, historyErr := c.revisionHistory(ctx, ms).workload(ctx, utils.ObjectRevision(existing)); historyErr == nil {
			equal, compareErr := utils.EqualRoleRevisions(existingHash, expectedHash, historical, ms, roleName)
			hashMatches = compareErr == nil && equal
		}
	}
	expectedRev := utils.ObjectRevision(expected)
	identityMatches := utils.IsOwnedByModelServingWithUID(existing, ms.UID) &&
		existing.Labels[workloadv1alpha1.GroupNameLabelKey] == servingGroupName &&
		existing.Labels[workloadv1alpha1.RoleLabelKey] == roleName &&
		existing.Labels[workloadv1alpha1.RoleIDKey] == roleID &&
		((utils.ObjectRevision(existing) == expectedRev && hashMatches) ||
			c.isInPlaceUnitMember(ms, servingGroupName, roleName, roleID, existing, expectedRev))
	if !identityMatches {
		c.enqueueModelServingAfter(ms, enqueueAfter)
		return fmt.Errorf("existing %s pod %s does not match expected identity: owner=%t group=%q/%q role=%q/%q roleID=%q/%q revision=%q/%q roleTemplateHash=%q/%q",
			roleKind, expected.Name,
			utils.IsOwnedByModelServingWithUID(existing, ms.UID),
			existing.Labels[workloadv1alpha1.GroupNameLabelKey], servingGroupName,
			existing.Labels[workloadv1alpha1.RoleLabelKey], roleName,
			existing.Labels[workloadv1alpha1.RoleIDKey], roleID,
			utils.ObjectRevision(existing), expectedRev,
			existingHash, expectedHash)
	}
	return nil
}

func (c *ModelServingController) deleteServingGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName string) (err error) {
	key := utils.GetNamespaceName(ms)
	if c.store.GetServingGroupStatus(key, servingGroupName) == datastore.ServingGroupNotFound {
		return nil
	}
	rolesByName, err := c.store.GetRolesByGroup(key, servingGroupName)
	if err != nil {
		return fmt.Errorf("get Roles for ServingGroup %s during deletion: %w", servingGroupName, err)
	}
	// Mark Deleting before tearing down Role resources so syncRoleReplicas cannot recreate them.
	if err = c.store.UpdateServingGroupStatus(key, servingGroupName, datastore.ServingGroupDeleting); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			c.enqueueModelServing(ms)
		}
	}()

	for roleName, roles := range rolesByName {
		for roleID := range roles {
			if err = c.prepareRoleCleanup(ctx, ms, servingGroupName, roleName, roleID); err != nil {
				return err
			}
		}
	}
	if err = c.podGroupManager.DeletePodGroup(ctx, ms, servingGroupName); err != nil {
		return fmt.Errorf("failed to delete PodGroup for ServingGroup %s: %w", servingGroupName, err)
	}
	delKey := auxiliaryCleanupKey{uid: ms.UID, group: servingGroupName}
	selector := labels.SelectorFromSet(map[string]string{workloadv1alpha1.GroupNameLabelKey: servingGroupName})
	replaced, delErr := c.deleteTrackedPods(ctx, ms, delKey, selector, "ServingGroup")
	if delErr != nil {
		err = delErr
		return fmt.Errorf("failed to delete pods of ServingGroup %s: %w", servingGroupName, delErr)
	}
	if replaced {
		return nil
	}
	for roleName, roles := range rolesByName {
		for roleID := range roles {
			if err = c.runRoleDeletePlugins(ctx, ms, servingGroupName, roleName, roleID); err != nil {
				return err
			}
		}
	}
	if c.isServingGroupDeleted(ms, servingGroupName) {
		klog.V(2).Infof("ServingGroup %s has been deleted", servingGroupName)
		c.forgetGroupCleanup(ms.UID, servingGroupName)
		c.store.DeleteServingGroup(key, servingGroupName)
		c.enqueueModelServing(ms)
	}
	return nil
}

func (c *ModelServingController) createOrUpdatePodGroupByServingGroup(ctx context.Context, ms *workloadv1alpha1.ModelServing, servingGroupName string) error {
	podGroupMS := ms
	if roleCoordination(ms) != nil {
		var err error
		podGroupMS, err = c.coordinatedPodGroupLayoutInRound(ctx, ms, servingGroupName)
		if err != nil {
			return err
		}
		if err := c.stageCoordinatedExpansionGang(ctx, ms, podGroupMS, servingGroupName); err != nil {
			return err
		}
	}
	if err, retryAfter := c.podGroupManager.CreateOrUpdatePodGroup(ctx, podGroupMS, servingGroupName); err != nil {
		if retryAfter > 0 {
			klog.V(2).Infof("Retry syncing modelserving %s after %v: %v", servingGroupName, retryAfter, err)
			c.enqueueModelServingAfter(ms, retryAfter)
			return nil
		}
		return fmt.Errorf("failed to update PodGroup for ServingGroup %s: %v", servingGroupName, err)
	}
	return nil
}

func (c *ModelServingController) resolveRoleTemplateHash(ms *workloadv1alpha1.ModelServing, roleName string, obj metav1.Object) string {
	if hash := utils.ObjectRoleTemplateHash(obj); hash != "" {
		return hash
	}
	hash, _ := c.resolveRoleTemplateHashFromRevision(ms, utils.ObjectRevision(obj), roleName)
	return hash
}

func (c *ModelServingController) resolveRoleTemplateHashFromRevision(ms *workloadv1alpha1.ModelServing, revision, roleName string) (string, bool) {
	if c == nil || c.kubeClientSet == nil || revision == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cr, err := utils.GetControllerRevision(ctx, c.kubeClientSet, ms, revision)
	if err != nil || cr == nil {
		if err != nil {
			klog.Warningf("failed to get ControllerRevision %s for ModelServing %s/%s: %v", revision, ms.Namespace, ms.Name, err)
		}
		return "", false
	}
	workload, err := utils.ModelServingForControllerRevision(ms, cr)
	if err != nil {
		klog.Warningf("failed to parse roles from ControllerRevision %s for ModelServing %s/%s: %v", revision, ms.Namespace, ms.Name, err)
		return "", false
	}
	hash, err := utils.RoleRevisionHash(workload, roleName)
	return hash, err == nil
}

// handleModelServingDatastoreCacheDump handles requests to dump the ServingGroup and role in dataStore cache.
func (c *ModelServingController) handleModelServingDatastoreCacheDump(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	data, err := c.store.DumpCache()
	if err != nil {
		klog.Errorf("failed to dump model serving datastore cache: %v", err)
		http.Error(w, "Failed to dump datastore cache", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(data); err != nil {
		klog.Errorf("failed to write cache dump response: %v", err)
	}
}

// RegisterModelServingDebugEndpoints registers debug endpoints for the ModelServingController
func (c *ModelServingController) RegisterModelServingDebugEndpoints(mux *http.ServeMux) {
	mux.HandleFunc("/debug/modelserving/cache", c.handleModelServingDatastoreCacheDump)
}

func (c *ModelServingController) checkRoleReady(ms *workloadv1alpha1.ModelServing, servingGroupName, roleName, roleID string) (bool, error) {
	return c.checkRoleReadyInRound(context.Background(), ms, servingGroupName, roleName, roleID)
}
