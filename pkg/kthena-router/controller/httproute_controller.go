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
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayclientset "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gatewayinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions"
	gatewaylisters "sigs.k8s.io/gateway-api/pkg/client/listers/apis/v1"

	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
)

type HTTPRouteController struct {
	httpRouteLister gatewaylisters.HTTPRouteLister
	gatewayLister   gatewaylisters.GatewayLister
	namespaceLister corelisters.NamespaceLister
	httpRouteSynced cache.InformerSynced
	gatewaySynced   cache.InformerSynced
	namespaceSynced cache.InformerSynced
	registration    cache.ResourceEventHandlerRegistration
	gatewayClient   gatewayclientset.Interface

	workqueue   workqueue.TypedRateLimitingInterface[any]
	initialSync *atomic.Bool
	store       datastore.Store
}

func NewHTTPRouteController(
	gatewayInformerFactory gatewayinformers.SharedInformerFactory,
	kubeInformerFactory informers.SharedInformerFactory,
	store datastore.Store,
	gatewayClient gatewayclientset.Interface,
) (*HTTPRouteController, error) {
	httpRouteInformer := gatewayInformerFactory.Gateway().V1().HTTPRoutes()
	gatewayInformer := gatewayInformerFactory.Gateway().V1().Gateways()
	namespaceInformer := kubeInformerFactory.Core().V1().Namespaces()

	controller := &HTTPRouteController{
		httpRouteLister: httpRouteInformer.Lister(),
		gatewayLister:   gatewayInformer.Lister(),
		namespaceLister: namespaceInformer.Lister(),
		httpRouteSynced: httpRouteInformer.Informer().HasSynced,
		gatewaySynced:   gatewayInformer.Informer().HasSynced,
		namespaceSynced: namespaceInformer.Informer().HasSynced,
		gatewayClient:   gatewayClient,
		workqueue:       workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]()),
		initialSync:     &atomic.Bool{},
		store:           store,
	}

	var err error
	controller.registration, err = httpRouteInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueHTTPRoute,
		UpdateFunc: func(old, new interface{}) { controller.enqueueHTTPRoute(new) },
		DeleteFunc: controller.enqueueHTTPRoute,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add event handler for httproute controller: %w", err)
	}

	gatewayFilter := &cache.FilteringResourceEventHandler{
		FilterFunc: isKthenaRouterGateway,
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc:    controller.enqueueHTTPRoutesForGateway,
			UpdateFunc: func(_, new interface{}) { controller.enqueueHTTPRoutesForGateway(new) },
			DeleteFunc: func(obj interface{}) {
				if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
					obj = d.Obj
				}
				controller.enqueueHTTPRoutesForGateway(obj)
			},
		},
	}
	if _, err = gatewayInformer.Informer().AddEventHandler(gatewayFilter); err != nil {
		return nil, fmt.Errorf("failed to add gateway event handler for httproute controller: %w", err)
	}

	if _, err = namespaceInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    controller.enqueueHTTPRoutesForNamespace,
		UpdateFunc: func(_, new interface{}) { controller.enqueueHTTPRoutesForNamespace(new) },
		DeleteFunc: controller.enqueueHTTPRoutesForNamespace,
	}); err != nil {
		return nil, fmt.Errorf("failed to add namespace event handler for httproute controller: %w", err)
	}

	return controller, nil
}

func (c *HTTPRouteController) Run(stopCh <-chan struct{}) error {
	defer utilruntime.HandleCrash()
	defer c.workqueue.ShutDown()

	if ok := cache.WaitForCacheSync(stopCh, c.httpRouteSynced, c.gatewaySynced, c.namespaceSynced); !ok {
		return fmt.Errorf("failed to wait for caches to sync")
	}
	c.workqueue.Add(initialSyncSignal)

	go wait.Until(c.runWorker, time.Second, stopCh)

	<-stopCh
	return nil
}

func (c *HTTPRouteController) HasSynced() bool {
	return c.initialSync.Load()
}

func (c *HTTPRouteController) runWorker() {
	for c.processNextWorkItem() {
	}
}

func (c *HTTPRouteController) processNextWorkItem() bool {
	obj, shutdown := c.workqueue.Get()
	if shutdown {
		return false
	}
	defer c.workqueue.Done(obj)

	if obj == initialSyncSignal {
		klog.V(2).Info("initial http routes have been synced")
		c.workqueue.Forget(obj)
		c.initialSync.Store(true)
		return true
	}

	var key string
	var ok bool
	if key, ok = obj.(string); !ok {
		c.workqueue.Forget(obj)
		utilruntime.HandleError(fmt.Errorf("expected string in workqueue but got %#v", obj))
		return true
	}

	err := c.syncHandler(key)
	retryOrForget(c.workqueue, "httproute", key, err, klog.Errorf)
	return true
}

func (c *HTTPRouteController) syncHandler(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	httpRoute, err := c.httpRouteLister.HTTPRoutes(namespace).Get(name)
	if apierrors.IsNotFound(err) {
		_ = c.store.DeleteHTTPRoute(key)
		return nil
	}
	if err != nil {
		return err
	}

	// Only process HTTPRoutes that reference kthena-router GatewayClass
	// Check all parentRefs and keep the listeners that accept the route
	var gatewayPending bool
	var acceptedParentRefs []gatewayv1.ParentReference
	var parentStatuses []gatewayv1.RouteParentStatus
	for _, parentRef := range httpRoute.Spec.ParentRefs {
		if !isGatewayParentRef(parentRef) {
			continue
		}
		gatewayNamespace := httpRoute.Namespace
		if parentRef.Namespace != nil {
			gatewayNamespace = string(*parentRef.Namespace)
		}
		// The store may still hold the old Gateway here, because another controller updates it.
		gw, err := c.gatewayLister.Gateways(gatewayNamespace).Get(string(parentRef.Name))
		if err != nil {
			gatewayPending = true
			continue
		}
		if string(gw.Spec.GatewayClassName) == DefaultGatewayClassName {
			parentRefs, err := c.acceptedGatewayParentRefs(gw, httpRoute, parentRef)
			if err != nil {
				return err
			}
			acceptedParentRefs = append(acceptedParentRefs, parentRefs...)
			parentStatuses = append(parentStatuses, routeParentStatus(gw, httpRoute, parentRef, len(parentRefs) > 0))
		}
	}
	if len(acceptedParentRefs) > 0 {
		storedRoute := httpRoute.DeepCopy()
		storedRoute.Spec.ParentRefs = acceptedParentRefs
		if err := c.store.AddOrUpdateHTTPRoute(storedRoute); err != nil {
			return err
		}
	} else {
		// No Gateway accepts the route now, so stop serving it. The route is queued
		// again when a kthena-router Gateway it references is created or updated.
		_ = c.store.DeleteHTTPRoute(key)
		klog.V(2).Infof("HTTPRoute %s/%s is not served: gatewayPending=%t, rejected parents=%d", namespace, name, gatewayPending, len(parentStatuses))
	}

	if err := c.updateHTTPRouteStatus(httpRoute, parentStatuses); err != nil {
		klog.Errorf("Failed to update HTTPRoute %s/%s status: %v", namespace, name, err)
	}
	return nil
}

func (c *HTTPRouteController) enqueueHTTPRoute(obj interface{}) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		utilruntime.HandleError(err)
		return
	}
	c.workqueue.Add(key)
}

func (c *HTTPRouteController) enqueueHTTPRoutesForGateway(obj interface{}) {
	gw, ok := obj.(*gatewayv1.Gateway)
	if !ok {
		return
	}
	gatewayKey := fmt.Sprintf("%s/%s", gw.Namespace, gw.Name)
	routes, err := c.httpRouteLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list HTTPRoutes for gateway %s: %v", gatewayKey, err)
		return
	}
	for _, route := range routes {
		for _, parentRef := range route.Spec.ParentRefs {
			if isGatewayParentRef(parentRef) {
				ns := route.Namespace
				if parentRef.Namespace != nil {
					ns = string(*parentRef.Namespace)
				}
				if fmt.Sprintf("%s/%s", ns, string(parentRef.Name)) == gatewayKey {
					c.workqueue.Add(fmt.Sprintf("%s/%s", route.Namespace, route.Name))
					break
				}
			}
		}
	}
}

func isGatewayParentRef(parentRef gatewayv1.ParentReference) bool {
	if parentRef.Group != nil && string(*parentRef.Group) != gatewayv1.GroupName {
		return false
	}
	return parentRef.Kind == nil || *parentRef.Kind == "Gateway"
}

func (c *HTTPRouteController) acceptedGatewayParentRefs(gw *gatewayv1.Gateway, httpRoute *gatewayv1.HTTPRoute, parentRef gatewayv1.ParentReference) ([]gatewayv1.ParentReference, error) {
	var acceptedParentRefs []gatewayv1.ParentReference
	for _, listener := range gw.Spec.Listeners {
		if !parentRefSelectsListener(parentRef, listener) {
			continue
		}
		if !listenerAllowsHTTPRouteKind(listener) {
			continue
		}
		allowed, err := c.listenerAllowsRouteNamespace(listener, gw.Namespace, httpRoute.Namespace)
		if err != nil {
			return nil, err
		}
		if allowed {
			acceptedParentRef := parentRef
			sectionName := listener.Name
			port := listener.Port
			acceptedParentRef.SectionName = &sectionName
			acceptedParentRef.Port = &port
			acceptedParentRefs = append(acceptedParentRefs, acceptedParentRef)
		}
	}
	return acceptedParentRefs, nil
}

func parentRefSelectsListener(parentRef gatewayv1.ParentReference, listener gatewayv1.Listener) bool {
	if parentRef.SectionName != nil && *parentRef.SectionName != listener.Name {
		return false
	}
	if parentRef.Port != nil && *parentRef.Port != listener.Port {
		return false
	}
	return true
}

func listenerAllowsHTTPRouteKind(listener gatewayv1.Listener) bool {
	if listener.AllowedRoutes == nil || len(listener.AllowedRoutes.Kinds) == 0 {
		return listener.Protocol == gatewayv1.HTTPProtocolType || listener.Protocol == gatewayv1.HTTPSProtocolType
	}

	for _, kind := range listener.AllowedRoutes.Kinds {
		if kind.Group != nil && string(*kind.Group) != gatewayv1.GroupName {
			continue
		}
		if kind.Kind == "HTTPRoute" {
			return true
		}
	}
	return false
}

func (c *HTTPRouteController) listenerAllowsRouteNamespace(listener gatewayv1.Listener, gatewayNamespace, routeNamespace string) (bool, error) {
	if listener.AllowedRoutes == nil || listener.AllowedRoutes.Namespaces == nil || listener.AllowedRoutes.Namespaces.From == nil {
		return gatewayNamespace == routeNamespace, nil
	}

	switch *listener.AllowedRoutes.Namespaces.From {
	case gatewayv1.NamespacesFromAll:
		return true, nil
	case gatewayv1.NamespacesFromSame:
		return gatewayNamespace == routeNamespace, nil
	case gatewayv1.NamespacesFromSelector:
		if listener.AllowedRoutes.Namespaces.Selector == nil {
			return false, nil
		}
		selector, err := metav1.LabelSelectorAsSelector(listener.AllowedRoutes.Namespaces.Selector)
		if err != nil {
			return false, err
		}
		namespace, err := c.namespaceLister.Get(routeNamespace)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return selector.Matches(labels.Set(namespace.Labels)), nil
	default:
		return false, nil
	}
}

func (c *HTTPRouteController) enqueueHTTPRoutesForNamespace(obj interface{}) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	ns, ok := obj.(metav1.Object)
	if !ok {
		return
	}
	routes, err := c.httpRouteLister.HTTPRoutes(ns.GetName()).List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list HTTPRoutes for namespace %s: %v", ns.GetName(), err)
		return
	}
	for _, route := range routes {
		c.workqueue.Add(fmt.Sprintf("%s/%s", route.Namespace, route.Name))
	}
}

func routeParentStatus(gw *gatewayv1.Gateway, httpRoute *gatewayv1.HTTPRoute, parentRef gatewayv1.ParentReference, accepted bool) gatewayv1.RouteParentStatus {
	now := metav1.Now()
	status := gatewayv1.RouteParentStatus{
		ParentRef:      parentRef,
		ControllerName: gatewayv1.GatewayController(ControllerName),
	}
	if !accepted {
		reason, message := gatewayv1.RouteReasonNoMatchingParent, "No listener of the Gateway matches the sectionName and port of the parentRef"
		for _, listener := range gw.Spec.Listeners {
			if parentRefSelectsListener(parentRef, listener) {
				reason, message = gatewayv1.RouteReasonNotAllowedByListeners, "The allowedRoutes of the Gateway listeners do not allow this route"
				break
			}
		}
		status.Conditions = []metav1.Condition{{
			Type:               string(gatewayv1.RouteConditionAccepted),
			Status:             metav1.ConditionFalse,
			ObservedGeneration: httpRoute.Generation,
			LastTransitionTime: now,
			Reason:             string(reason),
			Message:            message,
		}}
		return status
	}
	status.Conditions = []metav1.Condition{
		{
			Type:               string(gatewayv1.RouteConditionAccepted),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: httpRoute.Generation,
			LastTransitionTime: now,
			Reason:             string(gatewayv1.RouteReasonAccepted),
			Message:            "Route is accepted by kthena-router controller",
		},
		{
			Type:               string(gatewayv1.RouteConditionResolvedRefs),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: httpRoute.Generation,
			LastTransitionTime: now,
			Reason:             string(gatewayv1.RouteReasonResolvedRefs),
			Message:            "All backend references are resolved",
		},
	}
	return status
}

// updateHTTPRouteStatus writes the given parent statuses to the HTTPRoute and removes
// the other entries this controller wrote for it.
func (c *HTTPRouteController) updateHTTPRouteStatus(httpRoute *gatewayv1.HTTPRoute, parentStatuses []gatewayv1.RouteParentStatus) error {
	ctx := context.Background()
	controllerName := gatewayv1.GatewayController(ControllerName)

	if len(parentStatuses) == 0 && !slices.ContainsFunc(httpRoute.Status.Parents, func(parent gatewayv1.RouteParentStatus) bool {
		return parent.ControllerName == controllerName
	}) {
		return nil
	}

	current, err := c.gatewayClient.GatewayV1().HTTPRoutes(httpRoute.Namespace).Get(ctx, httpRoute.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get httproute for status update: %w", err)
	}

	desiredByParent := make(map[string]gatewayv1.RouteParentStatus)
	for _, parentStatus := range parentStatuses {
		desiredByParent[parentRefKey(parentStatus.ParentRef)] = parentStatus
	}

	// Merge: preserve foreign controller entries, update only our own.
	updated := current.DeepCopy()
	// status.parents is required, so an empty list must be sent as [] and not null.
	newParents := []gatewayv1.RouteParentStatus{}
	ourEntriesSet := make(map[string]bool)

	for _, existing := range updated.Status.Parents {
		if existing.ControllerName != controllerName {
			// Keep entries from other controllers untouched.
			newParents = append(newParents, existing)
			continue
		}
		// This is our entry — check if we still manage this parent.
		key := parentRefKey(existing.ParentRef)
		if desired, ok := desiredByParent[key]; ok {
			// Still ours and accepted — update conditions.
			newParents = append(newParents, desired)
			ourEntriesSet[key] = true
		}
		// If not in desiredByParent, we drop the entry (route no longer accepted
		// by this parent, or parent was removed).
	}

	// Add any desired entries we haven't already written.
	for key, desired := range desiredByParent {
		if !ourEntriesSet[key] {
			newParents = append(newParents, desired)
		}
	}

	// Check if anything actually changed.
	if routeStatusEqual(updated.Status.Parents, newParents) {
		return nil
	}

	updated.Status.Parents = newParents

	_, err = c.gatewayClient.GatewayV1().HTTPRoutes(httpRoute.Namespace).UpdateStatus(ctx, updated, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update httproute status: %w", err)
	}

	klog.V(2).Infof("Updated HTTPRoute %s/%s status: %d parents", httpRoute.Namespace, httpRoute.Name, len(newParents))
	return nil
}

// parentRefKey builds a string identity for a ParentReference so we can
// match our desired entries against existing ones.
func parentRefKey(ref gatewayv1.ParentReference) string {
	ns := ""
	if ref.Namespace != nil {
		ns = string(*ref.Namespace)
	}
	kind := ""
	if ref.Kind != nil {
		kind = string(*ref.Kind)
	}
	section := ""
	if ref.SectionName != nil {
		section = string(*ref.SectionName)
	}
	port := gatewayv1.PortNumber(0)
	if ref.Port != nil {
		port = *ref.Port
	}
	return fmt.Sprintf("%s/%s/%s/%s/%d", ns, ref.Name, kind, section, port)
}

// routeStatusEqual checks if two []RouteParentStatus slices are equivalent
// by comparing controller name, parent ref, and condition status.
func routeStatusEqual(a, b []gatewayv1.RouteParentStatus) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ControllerName != b[i].ControllerName {
			return false
		}
		if parentRefKey(a[i].ParentRef) != parentRefKey(b[i].ParentRef) {
			return false
		}
		for _, condType := range []string{
			string(gatewayv1.RouteConditionAccepted),
			string(gatewayv1.RouteConditionResolvedRefs),
		} {
			ac := apimeta.FindStatusCondition(a[i].Conditions, condType)
			bc := apimeta.FindStatusCondition(b[i].Conditions, condType)
			if (ac == nil) != (bc == nil) {
				return false
			}
			if ac != nil && (ac.Status != bc.Status || ac.Reason != bc.Reason) {
				return false
			}
		}
	}
	return true
}
