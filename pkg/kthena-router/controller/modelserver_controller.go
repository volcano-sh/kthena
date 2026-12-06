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
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	informersv1alpha1 "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	listerv1alpha1 "github.com/volcano-sh/kthena/client-go/listers/networking/v1alpha1"
	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

type ModelServerController struct {
	modelServerLister listerv1alpha1.ModelServerLister
	podLister         corelisters.PodLister

	modelServerSynced cache.InformerSynced
	podSynced         cache.InformerSynced

	// Event handler registrations
	modelServerRegistration cache.ResourceEventHandlerRegistration
	podRegistration         cache.ResourceEventHandlerRegistration

	workqueue   workqueue.TypedRateLimitingInterface[QueueItem]
	initialSync *atomic.Bool
	store       datastore.Store

	// transportRegistry holds per-ModelServer upstream transports driven by
	// this controller's single worker, so writes are serialized.
	transportRegistry *common.TransportRegistry
}

func NewModelServerController(
	kthenaInformerFactory informersv1alpha1.SharedInformerFactory,
	kubeInformerFactory informers.SharedInformerFactory,
	store datastore.Store,
	transportRegistry *common.TransportRegistry,
) (*ModelServerController, error) {
	modelServerInformer := kthenaInformerFactory.Networking().V1alpha1().ModelServers()
	podInformer := kubeInformerFactory.Core().V1().Pods()

	controller := &ModelServerController{
		modelServerLister: modelServerInformer.Lister(),
		podLister:         podInformer.Lister(),
		modelServerSynced: modelServerInformer.Informer().HasSynced,
		podSynced:         podInformer.Informer().HasSynced,
		workqueue:         workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[QueueItem]()),
		initialSync:       &atomic.Bool{},
		store:             store,
		transportRegistry: transportRegistry,
	}

	var err error
	// Register ModelServer event handlers
	controller.modelServerRegistration, err = modelServerInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: controller.enqueueModelServer,
		UpdateFunc: func(old, new interface{}) {
			controller.enqueueModelServer(new)
		},
		DeleteFunc: controller.enqueueModelServer,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add event handler for modelserver controller: %w", err)
	}

	// Register Pod event handlers
	controller.podRegistration, err = podInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: controller.enqueuePod,
		UpdateFunc: func(old, new interface{}) {
			controller.enqueuePod(new)
		},
		DeleteFunc: controller.enqueuePod,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add pod event handler for modelserver controller: %w", err)
	}
	return controller, nil
}

func (c *ModelServerController) Run(stopCh <-chan struct{}) error {
	defer utilruntime.HandleCrash()
	defer c.workqueue.ShutDown()

	if ok := cache.WaitForCacheSync(stopCh, c.modelServerSynced, c.podSynced); !ok {
		return fmt.Errorf("failed to wait for caches to sync")
	}
	// add initialSync signal
	c.workqueue.Add(QueueItem{})

	go wait.Until(c.runWorker, time.Second, stopCh)

	<-stopCh
	return nil
}

func (c *ModelServerController) HasSynced() bool {
	return c.initialSync.Load()
}

func (c *ModelServerController) runWorker() {
	for c.processNextWorkItem() {
	}
}

func (c *ModelServerController) processNextWorkItem() bool {
	obj, shutdown := c.workqueue.Get()
	if shutdown {
		return false
	}
	defer c.workqueue.Done(obj)

	// Handle initial sync signal
	if obj.ResourceType == "" && obj.Key == "" {
		klog.V(2).Info("initial modelServer and pod resources have been synced")
		c.workqueue.Forget(obj)
		c.initialSync.Store(true)
		return true
	}

	var err error
	switch obj.ResourceType {
	case ResourceTypeModelServer:
		err = c.syncModelServerHandler(obj.Key)
	case ResourceTypePod:
		err = c.syncPodHandler(obj.Key)
	default:
		c.workqueue.Forget(obj)
		utilruntime.HandleError(fmt.Errorf("unexpected resource type in workqueue: %s", obj.ResourceType))
		return true
	}

	if err != nil {
		if c.workqueue.NumRequeues(obj) < maxRetries {
			klog.V(2).Infof("error syncing %s %q: %v, requeuing", obj.ResourceType, obj.Key, err)
			c.workqueue.AddRateLimited(obj)
			return true
		}
		klog.V(2).Infof("giving up on syncing %s %q after %d retries: %v", obj.ResourceType, obj.Key, maxRetries, err)
	}
	c.workqueue.Forget(obj)
	return true
}

func (c *ModelServerController) syncModelServerHandler(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	ms, err := c.modelServerLister.ModelServers(namespace).Get(name)
	if errors.IsNotFound(err) {
		msName := types.NamespacedName{Namespace: namespace, Name: name}
		_ = c.store.DeleteModelServer(msName)
		c.transportRegistry.Delete(msName)
		return nil
	}
	if err != nil {
		return err
	}

	// Refresh the per-ModelServer upstream transport to match the current
	// connectionPool config. Update is a no-op when the config is unchanged.
	var cp *aiv1alpha1.ConnectionPool
	if ms.Spec.TrafficPolicy != nil {
		cp = ms.Spec.TrafficPolicy.ConnectionPool
	}
	c.transportRegistry.Update(utils.GetNamespaceName(ms), cp)

	if len(ms.Spec.Endpoints) > 0 {
		return SyncStaticEndpoints(c.store, ms)
	}

	if ms.Spec.WorkloadSelector == nil {
		klog.Warningf("model server %s specifies neither workloadSelector nor endpoints, skipping", key)
		return nil
	}

	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: ms.Spec.WorkloadSelector.MatchLabels})
	if err != nil {
		return fmt.Errorf("invalid selector: %v", err)
	}

	podList, err := c.podLister.Pods(ms.Namespace).List(selector)
	if err != nil {
		return err
	}

	msName := utils.GetNamespaceName(ms)
	previous := sets.New[types.NamespacedName]()
	podInfos, err := c.store.GetPodsByModelServer(msName)
	if err != nil {
		// The lookup only fails when the model server is not in the store yet,
		// so there are no previous pods to unbind.
		klog.V(4).Infof("no previous pods for model server %s: %v", msName, err)
	}
	for _, podInfo := range podInfos {
		if pod := podInfo.GetPod(); pod != nil {
			previous.Insert(utils.GetNamespaceName(pod))
		}
	}

	pods := make(sets.Set[types.NamespacedName], len(podList))
	for _, pod := range podList {
		if isPodReady(pod) || pod.DeletionTimestamp != nil {
			pods.Insert(utils.GetNamespaceName(pod))
		}
	}

	_ = c.store.AddOrUpdateModelServer(ms, pods)

	// Bind every ready (or draining) pod selected by this ModelServer. Pods that already have
	// an entry in the store get the binding appended so their runtime metrics and
	// bindings to other ModelServers are preserved; brand-new pods are created
	// with the binding. We check each pod against the store directly instead of
	// re-reading GetPodsByModelServer, which would only echo back the pod set that
	// AddOrUpdateModelServer just wrote and cannot distinguish existing pods from
	// new ones.
	for _, pod := range podList {
		if !isPodReady(pod) && pod.DeletionTimestamp == nil {
			continue
		}

		podName := utils.GetNamespaceName(pod)
		if c.store.GetPodInfo(podName) != nil {
			if err := c.store.AppendModelServerToPod(pod, []*aiv1alpha1.ModelServer{ms}); err != nil {
				klog.Warningf("failed to append modelserver %s to pod %s: %v", msName, podName, err)
			}
			continue
		}

		if err := c.store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{ms}); err != nil {
			klog.Warningf("failed to add new pod %s to data store: %v", podName, err)
		}
	}

	for podName := range previous.Difference(pods) {
		podInfo := c.store.GetPodInfo(podName)
		if podInfo == nil {
			continue
		}
		podInfo.RemoveModelServer(msName)
		if podInfo.GetModelServerCount() == 0 {
			if err := c.store.DeletePod(podName); err != nil {
				klog.Warningf("failed to delete unselected pod %s of model server %s: %v", podName, msName, err)
			}
		}
	}

	return nil
}

func (c *ModelServerController) syncPodHandler(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	pod, err := c.podLister.Pods(namespace).Get(name)
	if errors.IsNotFound(err) {
		_ = c.store.DeletePod(types.NamespacedName{Namespace: namespace, Name: name})
		return nil
	}
	if err != nil {
		return err
	}

	// Terminating Pods stay tracked (in-flight metrics keep being scraped) and
	// are excluded from candidates by the store queries; the store is cleared
	// by the object-delete event above.
	if pod.DeletionTimestamp != nil {
		return c.addOrUpdatePod(pod)
	}

	if !isPodReady(pod) {
		_ = c.store.DeletePod(types.NamespacedName{Namespace: namespace, Name: name})
		return nil
	}

	return c.addOrUpdatePod(pod)
}

// addOrUpdatePod finds all ModelServers that match the given pod
// and adds or updates the pod-server binding in the data store
func (c *ModelServerController) addOrUpdatePod(pod *corev1.Pod) error {
	modelServers, err := c.modelServerLister.ModelServers(pod.Namespace).List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list ModelServers for pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}

	servers := []*aiv1alpha1.ModelServer{}
	for _, item := range modelServers {
		// ModelServers backed by static endpoints do not select cluster pods.
		if item.Spec.WorkloadSelector == nil || len(item.Spec.Endpoints) > 0 {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: item.Spec.WorkloadSelector.MatchLabels})
		if err != nil || !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		servers = append(servers, item)
	}

	if len(servers) > 0 {
		if err := c.store.AddOrUpdatePod(pod, servers); err != nil {
			return fmt.Errorf("failed to add or update pod %s/%s in data store: %v", pod.Namespace, pod.Name, err)
		}
	} else {
		podName := utils.GetNamespaceName(pod)
		if c.store.GetPodInfo(podName) != nil {
			if err := c.store.DeletePod(podName); err != nil {
				return fmt.Errorf("failed to delete unselected pod %s/%s from data store: %v", pod.Namespace, pod.Name, err)
			}
		}
	}

	return nil
}

func (c *ModelServerController) enqueueModelServer(obj interface{}) {
	var key string
	var err error
	if key, err = cache.DeletionHandlingMetaNamespaceKeyFunc(obj); err != nil {
		utilruntime.HandleError(err)
		return
	}
	c.workqueue.Add(QueueItem{
		ResourceType: ResourceTypeModelServer,
		Key:          key,
	})
}

func (c *ModelServerController) enqueuePod(obj interface{}) {
	var key string
	var err error
	if key, err = cache.DeletionHandlingMetaNamespaceKeyFunc(obj); err != nil {
		utilruntime.HandleError(err)
		return
	}
	c.workqueue.Add(QueueItem{
		ResourceType: ResourceTypePod,
		Key:          key,
	})
}

// isPodReady checks if the pod is in a running state and has a PodReady condition set to true.
func isPodReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
