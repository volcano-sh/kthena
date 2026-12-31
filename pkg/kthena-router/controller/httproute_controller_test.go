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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
	gatewayinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions"

	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
)

func ptr[T any](v T) *T { return &v }

func TestHTTPRouteController_EnqueueHTTPRoutesForGateway(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
	gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
	store := datastore.New()

	ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)

	ctx := context.Background()
	ns := "default"
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gateway-1"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(DefaultGatewayClassName),
		},
	}
	_, err = gatewayClient.GatewayV1().Gateways(ns).Create(ctx, gw, metav1.CreateOptions{})
	assert.NoError(t, err)

	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "route-1"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-1")},
				},
			},
		},
	}
	_, err = gatewayClient.GatewayV1().HTTPRoutes(ns).Create(ctx, httpRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	httpRoute2 := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "route-2"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("other-gateway")},
				},
			},
		},
	}
	_, err = gatewayClient.GatewayV1().HTTPRoutes(ns).Create(ctx, httpRoute2, metav1.CreateOptions{})
	assert.NoError(t, err)

	httpRoute3 := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "other-ns", Name: "route-3"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-1"), Namespace: ptr(gatewayv1.Namespace(ns))},
				},
			},
		},
	}
	_, err = gatewayClient.GatewayV1().HTTPRoutes("other-ns").Create(ctx, httpRoute3, metav1.CreateOptions{})
	assert.NoError(t, err)

	gatewayInformerFactory.Start(stop)

	gatewayInformer := gatewayInformerFactory.Gateway().V1().Gateways()
	if !cache.WaitForCacheSync(stop, gatewayInformer.Informer().HasSynced) {
		t.Fatal("gateway cache sync timeout")
	}
	httpRouteInformer := gatewayInformerFactory.Gateway().V1().HTTPRoutes()
	if !cache.WaitForCacheSync(stop, httpRouteInformer.Informer().HasSynced) {
		t.Fatal("httproute cache sync timeout")
	}

	found := waitForObjectInCache(t, 5*time.Second, func() bool {
		_, err1 := ctrl.httpRouteLister.HTTPRoutes(ns).Get("route-1")
		_, err2 := ctrl.httpRouteLister.HTTPRoutes("other-ns").Get("route-3")
		return err1 == nil && err2 == nil
	})
	require.True(t, found, "HTTPRoutes should be in cache")

	for ctrl.workqueue.Len() > 0 {
		obj, _ := ctrl.workqueue.Get()
		ctrl.workqueue.Done(obj)
	}

	ctrl.enqueueHTTPRoutesForGateway(gw)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 2, ctrl.workqueue.Len(), "route-1 and route-3 reference gateway-1, route-2 does not")
}

func TestHTTPRouteController_EnqueueHTTPRoutesForGateway_NoMatchingRoutes(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
	gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
	store := datastore.New()

	ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)

	ctx := context.Background()
	ns := "default"
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gateway-1"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(DefaultGatewayClassName),
		},
	}
	_, err = gatewayClient.GatewayV1().Gateways(ns).Create(ctx, gw, metav1.CreateOptions{})
	assert.NoError(t, err)

	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "route-1"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("other-gateway")},
				},
			},
		},
	}
	_, err = gatewayClient.GatewayV1().HTTPRoutes(ns).Create(ctx, httpRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	gatewayInformerFactory.Start(stop)

	if !cache.WaitForCacheSync(stop, gatewayInformerFactory.Gateway().V1().HTTPRoutes().Informer().HasSynced) {
		t.Fatal("cache sync timeout")
	}

	found := waitForObjectInCache(t, 5*time.Second, func() bool {
		_, err := ctrl.httpRouteLister.HTTPRoutes(ns).Get("route-1")
		return err == nil
	})
	require.True(t, found, "HTTPRoute should be in cache")

	for ctrl.workqueue.Len() > 0 {
		obj, _ := ctrl.workqueue.Get()
		ctrl.workqueue.Done(obj)
	}

	ctrl.enqueueHTTPRoutesForGateway(gw)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, ctrl.workqueue.Len(), "no HTTPRoutes reference gateway-1")
}

func TestHTTPRouteController_AllowedRoutesNamespaces(t *testing.T) {
	nsFromAll := gatewayv1.NamespacesFromAll
	nsFromSame := gatewayv1.NamespacesFromSame
	nsFromSelector := gatewayv1.NamespacesFromSelector

	tests := []struct {
		name          string
		routeNS       string
		routeLabels   map[string]string
		allowedRoutes *gatewayv1.AllowedRoutes
		listeners     []gatewayv1.Listener
		defaultParent bool
		wantStored    bool
		wantListener  gatewayv1.SectionName
	}{
		{
			name:          "default same namespace allows same namespace",
			routeNS:       "default",
			defaultParent: true,
			wantStored:    true,
		},
		{
			name:       "default same namespace blocks cross namespace",
			routeNS:    "other",
			wantStored: false,
		},
		{
			name:    "all allows cross namespace",
			routeNS: "other",
			allowedRoutes: &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{From: &nsFromAll},
			},
			wantStored: true,
		},
		{
			name:        "selector allows matching namespace",
			routeNS:     "selected",
			routeLabels: map[string]string{"team": "inference"},
			allowedRoutes: &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{
					From:     &nsFromSelector,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "inference"}},
				},
			},
			wantStored: true,
		},
		{
			name:        "selector blocks non matching namespace",
			routeNS:     "blocked",
			routeLabels: map[string]string{"team": "other"},
			allowedRoutes: &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{
					From:     &nsFromSelector,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "inference"}},
				},
			},
			wantStored: false,
		},
		{
			name:    "explicit same namespace blocks cross namespace",
			routeNS: "other",
			allowedRoutes: &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{From: &nsFromSame},
			},
			wantStored: false,
		},
		{
			name:    "unscoped parent stores only accepting listener",
			routeNS: "default",
			listeners: []gatewayv1.Listener{
				{
					Name:     gatewayv1.SectionName("public"),
					Port:     gatewayv1.PortNumber(8080),
					Protocol: gatewayv1.HTTPProtocolType,
				},
				{
					Name:     gatewayv1.SectionName("private"),
					Port:     gatewayv1.PortNumber(8081),
					Protocol: gatewayv1.HTTPProtocolType,
					AllowedRoutes: &gatewayv1.AllowedRoutes{
						Namespaces: &gatewayv1.RouteNamespaces{
							From:     &nsFromSelector,
							Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"access": "private"}},
						},
					},
				},
			},
			wantStored:   true,
			wantListener: gatewayv1.SectionName("public"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespaces := []runtime.Object{
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
			}
			if tt.routeNS != "default" {
				namespaces = append(namespaces, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tt.routeNS, Labels: tt.routeLabels}})
			}
			kubeClient := kubefake.NewSimpleClientset(namespaces...)
			kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
			gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
			gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
			store := datastore.New()

			listeners := tt.listeners
			if len(listeners) == 0 {
				listeners = []gatewayv1.Listener{
					{
						Name:          gatewayv1.SectionName("http"),
						Port:          gatewayv1.PortNumber(80),
						Protocol:      gatewayv1.HTTPProtocolType,
						AllowedRoutes: tt.allowedRoutes,
					},
				}
			}
			gw := &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gateway"},
				Spec: gatewayv1.GatewaySpec{
					GatewayClassName: gatewayv1.ObjectName(DefaultGatewayClassName),
					Listeners:        listeners,
				},
			}
			_, err := gatewayClient.GatewayV1().Gateways("default").Create(context.Background(), gw, metav1.CreateOptions{})
			assert.NoError(t, err)

			parentRef := gatewayv1.ParentReference{
				Namespace: ptr(gatewayv1.Namespace("default")),
				Name:      gatewayv1.ObjectName("gateway"),
			}
			if !tt.defaultParent {
				parentRef.Kind = ptr(gatewayv1.Kind("Gateway"))
			}
			httpRoute := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: tt.routeNS, Name: "route"},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{parentRef},
					},
				},
			}
			_, err = gatewayClient.GatewayV1().HTTPRoutes(tt.routeNS).Create(context.Background(), httpRoute, metav1.CreateOptions{})
			assert.NoError(t, err)

			ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
			require.NoError(t, err)
			stop := make(chan struct{})
			defer close(stop)
			kubeInformerFactory.Start(stop)
			gatewayInformerFactory.Start(stop)

			if !cache.WaitForCacheSync(stop,
				kubeInformerFactory.Core().V1().Namespaces().Informer().HasSynced,
				gatewayInformerFactory.Gateway().V1().HTTPRoutes().Informer().HasSynced,
				gatewayInformerFactory.Gateway().V1().Gateways().Informer().HasSynced,
			) {
				t.Fatal("cache sync timeout")
			}

			err = ctrl.syncHandler(tt.routeNS + "/route")
			assert.NoError(t, err)
			assert.Equal(t, tt.wantStored, store.GetHTTPRoute(tt.routeNS+"/route") != nil)
			assert.Equal(t, tt.wantStored, len(store.GetHTTPRoutesByGateway("default/gateway")) > 0)
			if tt.wantListener != "" {
				storedRoute := store.GetHTTPRoute(tt.routeNS + "/route")
				require.Len(t, storedRoute.Spec.ParentRefs, 1)
				require.NotNil(t, storedRoute.Spec.ParentRefs[0].SectionName)
				require.NotNil(t, storedRoute.Spec.ParentRefs[0].Port)
				assert.Equal(t, tt.wantListener, *storedRoute.Spec.ParentRefs[0].SectionName)
				assert.Equal(t, gatewayv1.PortNumber(8080), *storedRoute.Spec.ParentRefs[0].Port)
			}
		})
	}
}

// TestHTTPRouteController_MultipleParentRefs_FirstPending verifies that when the first parentRef
// references a Gateway not in store, we still process if a later parentRef matches.
func TestHTTPRouteController_MultipleParentRefs_FirstPending(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
	gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
	store := datastore.New()

	ctx := context.Background()
	ns := "default"
	gw2 := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gateway-2"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(DefaultGatewayClassName),
			Listeners: []gatewayv1.Listener{
				{
					Name:     gatewayv1.SectionName("http"),
					Port:     gatewayv1.PortNumber(80),
					Protocol: gatewayv1.HTTPProtocolType,
				},
			},
		},
	}
	_, err := gatewayClient.GatewayV1().Gateways(ns).Create(ctx, gw2, metav1.CreateOptions{})
	assert.NoError(t, err)

	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "route-multi"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-1")},
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-2")},
				},
			},
		},
	}
	_, err = gatewayClient.GatewayV1().HTTPRoutes(ns).Create(ctx, httpRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	gatewayInformerFactory.Start(stop)

	if !cache.WaitForCacheSync(stop, gatewayInformerFactory.Gateway().V1().HTTPRoutes().Informer().HasSynced, gatewayInformerFactory.Gateway().V1().Gateways().Informer().HasSynced) {
		t.Fatal("cache sync timeout")
	}

	err = ctrl.syncHandler(ns + "/route-multi")
	assert.NoError(t, err)
	assert.NotNil(t, store.GetHTTPRoute(ns+"/route-multi"))
}

func TestHTTPRouteController_SyncHandler_MovesRouteWithGatewayOnlyInInformer(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
	gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
	store := datastore.New()

	ctx := context.Background()
	ns := "default"

	oldRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "route"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-a")},
				},
			},
		},
	}
	assert.NoError(t, store.AddOrUpdateHTTPRoute(oldRoute))

	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gateway-b"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(DefaultGatewayClassName),
			Listeners: []gatewayv1.Listener{
				{
					Name:     gatewayv1.SectionName("http"),
					Port:     gatewayv1.PortNumber(80),
					Protocol: gatewayv1.HTTPProtocolType,
				},
			},
		},
	}
	_, err := gatewayClient.GatewayV1().Gateways(ns).Create(ctx, gw, metav1.CreateOptions{})
	assert.NoError(t, err)

	httpRoute := oldRoute.DeepCopy()
	httpRoute.Spec.ParentRefs = []gatewayv1.ParentReference{
		{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-b")},
	}
	_, err = gatewayClient.GatewayV1().HTTPRoutes(ns).Create(ctx, httpRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	gatewayInformerFactory.Start(stop)

	if !cache.WaitForCacheSync(stop, gatewayInformerFactory.Gateway().V1().HTTPRoutes().Informer().HasSynced, gatewayInformerFactory.Gateway().V1().Gateways().Informer().HasSynced) {
		t.Fatal("cache sync timeout")
	}

	err = ctrl.syncHandler(ns + "/route")
	assert.NoError(t, err)
	assert.Empty(t, store.GetHTTPRoutesByGateway(ns+"/gateway-a"))
	assert.Len(t, store.GetHTTPRoutesByGateway(ns+"/gateway-b"), 1)
}

func TestHTTPRouteController_SyncHandler_RemovesRouteMovedToMissingGateway(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
	gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
	store := datastore.New()

	ctx := context.Background()
	ns := "default"

	oldRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "route"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-a")},
				},
			},
		},
	}
	assert.NoError(t, store.AddOrUpdateHTTPRoute(oldRoute))
	require.Len(t, store.GetHTTPRoutesByGateway(ns+"/gateway-a"), 1)

	// gateway-b does not exist yet. The status still reports the route as
	// accepted by gateway-a.
	httpRoute := oldRoute.DeepCopy()
	httpRoute.Spec.ParentRefs = []gatewayv1.ParentReference{
		{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway-b")},
	}
	httpRoute.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef:      oldRoute.Spec.ParentRefs[0],
		ControllerName: gatewayv1.GatewayController(ControllerName),
		Conditions: []metav1.Condition{{
			Type:   string(gatewayv1.RouteConditionAccepted),
			Status: metav1.ConditionTrue,
			Reason: string(gatewayv1.RouteReasonAccepted),
		}},
	}}
	_, err := gatewayClient.GatewayV1().HTTPRoutes(ns).Create(ctx, httpRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	gatewayInformerFactory.Start(stop)

	if !cache.WaitForCacheSync(stop, gatewayInformerFactory.Gateway().V1().HTTPRoutes().Informer().HasSynced, gatewayInformerFactory.Gateway().V1().Gateways().Informer().HasSynced) {
		t.Fatal("cache sync timeout")
	}

	err = ctrl.syncHandler(ns + "/route")
	assert.NoError(t, err)
	assert.Empty(t, store.GetHTTPRoutesByGateway(ns+"/gateway-a"))
	assert.Nil(t, store.GetHTTPRoute(ns+"/route"))

	updated, err := gatewayClient.GatewayV1().HTTPRoutes(ns).Get(ctx, "route", metav1.GetOptions{})
	require.NoError(t, err)
	// The CRD rejects a null status.parents, which the fake client does not check.
	assert.NotNil(t, updated.Status.Parents)
	assert.Empty(t, updated.Status.Parents)
}

func TestHTTPRouteController_SyncHandler_WaitsForGatewayCreatedLater(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()
	kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
	gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
	store := datastore.New()

	ctx := context.Background()
	ns := "default"
	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "route"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{Kind: ptr(gatewayv1.Kind("Gateway")), Name: gatewayv1.ObjectName("gateway")},
				},
			},
		},
	}
	_, err := gatewayClient.GatewayV1().HTTPRoutes(ns).Create(ctx, httpRoute, metav1.CreateOptions{})
	assert.NoError(t, err)

	ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	gatewayInformerFactory.Start(stop)

	if !cache.WaitForCacheSync(stop, gatewayInformerFactory.Gateway().V1().HTTPRoutes().Informer().HasSynced, gatewayInformerFactory.Gateway().V1().Gateways().Informer().HasSynced) {
		t.Fatal("cache sync timeout")
	}

	err = ctrl.syncHandler(ns + "/route")
	assert.NoError(t, err)
	assert.Nil(t, store.GetHTTPRoute(ns+"/route"))

	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gateway"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(DefaultGatewayClassName),
			Listeners: []gatewayv1.Listener{
				{
					Name:     gatewayv1.SectionName("http"),
					Port:     gatewayv1.PortNumber(80),
					Protocol: gatewayv1.HTTPProtocolType,
				},
			},
		},
	}
	_, err = gatewayClient.GatewayV1().Gateways(ns).Create(ctx, gw, metav1.CreateOptions{})
	assert.NoError(t, err)

	found := waitForObjectInCache(t, 5*time.Second, func() bool {
		_, err := ctrl.gatewayLister.Gateways(ns).Get("gateway")
		return err == nil
	})
	require.True(t, found, "Gateway should be in cache")

	err = ctrl.syncHandler(ns + "/route")
	assert.NoError(t, err)
	assert.Len(t, store.GetHTTPRoutesByGateway(ns+"/gateway"), 1)
}

func TestHTTPRouteController_SyncHandler_IgnoresStaleGatewayInStore(t *testing.T) {
	ctx := context.Background()
	fromSame := gatewayv1.NamespacesFromSame
	fromAll := gatewayv1.NamespacesFromAll
	gatewayAllowing := func(from *gatewayv1.FromNamespaces) *gatewayv1.Gateway {
		gw := newTestGateway("gateway", "default", DefaultGatewayClassName)
		gw.Spec.Listeners[0].AllowedRoutes = &gatewayv1.AllowedRoutes{
			Namespaces: &gatewayv1.RouteNamespaces{From: from},
		}
		return gw
	}

	tests := []struct {
		name    string
		current *gatewayv1.Gateway
	}{
		{name: "Gateway was deleted"},
		{name: "Gateway no longer allows the namespace of the route", current: gatewayAllowing(&fromSame)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubefake.NewSimpleClientset(), 0)
			gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
			gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
			store := datastore.New()

			httpRoute := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "route"},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{
							{Namespace: ptr(gatewayv1.Namespace("default")), Name: "gateway"},
						},
					},
				},
			}
			_, err := gatewayClient.GatewayV1().HTTPRoutes("team-a").Create(ctx, httpRoute, metav1.CreateOptions{})
			require.NoError(t, err)
			require.NoError(t, store.AddOrUpdateHTTPRoute(httpRoute))
			require.NoError(t, store.AddOrUpdateGateway(gatewayAllowing(&fromAll)))
			if tt.current != nil {
				_, err = gatewayClient.GatewayV1().Gateways("default").Create(ctx, tt.current, metav1.CreateOptions{})
				require.NoError(t, err)
			}

			ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
			require.NoError(t, err)
			stop := make(chan struct{})
			defer close(stop)
			gatewayInformerFactory.Start(stop)
			require.True(t, cache.WaitForCacheSync(stop, ctrl.httpRouteSynced, ctrl.gatewaySynced))

			require.NoError(t, ctrl.syncHandler("team-a/route"))
			assert.Nil(t, store.GetHTTPRoute("team-a/route"))
		})
	}
}

func TestHTTPRouteController_SyncHandler_ReportsRejectedParents(t *testing.T) {
	ctx := context.Background()
	toGateway := func(section string) gatewayv1.ParentReference {
		return gatewayv1.ParentReference{
			Namespace:   ptr(gatewayv1.Namespace("default")),
			Name:        "gateway",
			SectionName: ptr(gatewayv1.SectionName(section)),
		}
	}

	tests := []struct {
		name       string
		parentRefs []gatewayv1.ParentReference
		reasons    []string
		served     bool
	}{
		{
			name:       "listener does not allow the namespace of the route",
			parentRefs: []gatewayv1.ParentReference{toGateway("same")},
			reasons:    []string{"NotAllowedByListeners"},
		},
		{
			name:       "Gateway has no such listener",
			parentRefs: []gatewayv1.ParentReference{toGateway("missing")},
			reasons:    []string{"NoMatchingParent"},
		},
		{
			name:       "one listener accepts the route and the other does not",
			parentRefs: []gatewayv1.ParentReference{toGateway("all"), toGateway("same")},
			reasons:    []string{"Accepted", "NotAllowedByListeners"},
			served:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := newTestGateway("gateway", "default", DefaultGatewayClassName)
			gw.Spec.Listeners = nil
			for name, from := range map[string]gatewayv1.FromNamespaces{"all": gatewayv1.NamespacesFromAll, "same": gatewayv1.NamespacesFromSame} {
				gw.Spec.Listeners = append(gw.Spec.Listeners, gatewayv1.Listener{
					Name: gatewayv1.SectionName(name), Port: 80, Protocol: gatewayv1.HTTPProtocolType,
					AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: ptr(from)}},
				})
			}
			httpRoute := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "route"},
				Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: tt.parentRefs}},
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
					ParentRef:      tt.parentRefs[0],
					ControllerName: gatewayv1.GatewayController(ControllerName),
					Conditions: []metav1.Condition{{
						Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, Reason: string(gatewayv1.RouteReasonAccepted),
					}},
				}}}},
			}
			gatewayClient := gatewayfake.NewSimpleClientset() //nolint:staticcheck
			_, err := gatewayClient.GatewayV1().Gateways("default").Create(ctx, gw, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = gatewayClient.GatewayV1().HTTPRoutes("team-a").Create(ctx, httpRoute, metav1.CreateOptions{})
			require.NoError(t, err)

			gatewayInformerFactory := gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
			store := datastore.New()
			ctrl, err := NewHTTPRouteController(gatewayInformerFactory, kubeinformers.NewSharedInformerFactory(kubefake.NewSimpleClientset(), 0), store, gatewayClient)
			require.NoError(t, err)
			stop := make(chan struct{})
			defer close(stop)
			gatewayInformerFactory.Start(stop)
			require.True(t, cache.WaitForCacheSync(stop, ctrl.httpRouteSynced, ctrl.gatewaySynced))

			require.NoError(t, ctrl.syncHandler("team-a/route"))
			assert.Equal(t, tt.served, store.GetHTTPRoute("team-a/route") != nil)

			updated, err := gatewayClient.GatewayV1().HTTPRoutes("team-a").Get(ctx, "route", metav1.GetOptions{})
			require.NoError(t, err)
			require.Len(t, updated.Status.Parents, len(tt.parentRefs))
			got := map[string]string{}
			for _, parent := range updated.Status.Parents {
				got[string(*parent.ParentRef.SectionName)] = parent.Conditions[0].Reason
			}
			for i, parentRef := range tt.parentRefs {
				assert.Equal(t, tt.reasons[i], got[string(*parentRef.SectionName)])
			}
		})
	}
}
