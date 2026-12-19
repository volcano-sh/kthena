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

package app

import (
	"context"
	"fmt"
	"os"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	inferencev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayclientset "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gatewayinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions"

	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	kthenaInformers "github.com/volcano-sh/kthena/client-go/informers/externalversions"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/controller"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kube"
)

const maxConflictRetries = 5

type Controller interface {
	HasSynced() bool
}

type aggregatedController struct {
	controllers []Controller
}

var _ Controller = &aggregatedController{}

func startControllers(store datastore.Store, stop <-chan struct{}, enableGatewayAPI bool, defaultPort string, enableGatewayAPIInferenceExtension bool, kubeAPIQPS float32, kubeAPIBurst int, transportRegistry *common.TransportRegistry, buildStatus controller.ProfileBuildStatusReader) Controller {
	cfg, err := kube.BuildConfig("", "")
	if err != nil {
		klog.Fatalf("Error building kubeconfig: %s", err.Error())
	}
	// Set QPS and Burst if provided
	if kubeAPIQPS > 0 {
		cfg.QPS = kubeAPIQPS
	}
	if kubeAPIBurst > 0 {
		cfg.Burst = kubeAPIBurst
	}

	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		klog.Fatalf("Error building kubernetes clientset: %s", err.Error())
	}

	kthenaClient, err := clientset.NewForConfig(cfg)
	if err != nil {
		klog.Fatalf("Error building kthena clientset: %s", err.Error())
	}

	kubeInformerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	externalProviderSecretInformerFactory := controller.NewExternalModelProviderSecretInformerFactory(kubeClient)
	kthenaInformerFactory := kthenaInformers.NewSharedInformerFactory(kthenaClient, 0)
	modelRouteController, err := controller.NewModelRouteController(kthenaInformerFactory, store)
	if err != nil {
		klog.Fatalf("Error creating model route controller: %s", err.Error())
	}
	externalModelProviderController, err := controller.NewExternalModelProviderController(kthenaClient, kthenaInformerFactory, externalProviderSecretInformerFactory, store)
	if err != nil {
		klog.Fatalf("Error creating external model provider controller: %s", err.Error())
	}
	modelServerController, err := controller.NewModelServerController(kthenaInformerFactory, kubeInformerFactory, store, transportRegistry)
	if err != nil {
		klog.Fatalf("Error creating model server controller: %s", err.Error())
	}
	schedulerProfileController, err := controller.NewSchedulerProfileController(kthenaInformerFactory, store)
	if err != nil {
		klog.Fatalf("Error creating scheduler profile controller: %s", err.Error())
	}

	cacheSyncs := []cache.InformerSynced{
		kthenaInformerFactory.Networking().V1alpha1().ModelRoutes().Informer().HasSynced,
		kthenaInformerFactory.Networking().V1alpha1().ExternalModelProviders().Informer().HasSynced,
		kthenaInformerFactory.Networking().V1alpha1().ModelServers().Informer().HasSynced,
		kthenaInformerFactory.Networking().V1alpha1().SchedulerProfiles().Informer().HasSynced,
		kubeInformerFactory.Core().V1().Pods().Informer().HasSynced,
	}

	var gatewayInformerFactory gatewayinformers.SharedInformerFactory
	var gatewayController *controller.GatewayController
	var httpRouteController *controller.HTTPRouteController
	var inferencePoolController *controller.InferencePoolController

	if enableGatewayAPI {
		gatewayClient, err := gatewayclientset.NewForConfig(cfg)
		if err != nil {
			klog.Fatalf("Error building gateway clientset: %s", err.Error())
		}

		// Ensure default GatewayClass exists before starting controllers
		if err := ensureDefaultGatewayClass(gatewayClient); err != nil {
			klog.Fatalf("Failed to ensure default GatewayClass: %s", err.Error())
		}

		// Ensure default Gateway exists before starting controllers
		if err := ensureDefaultGateway(gatewayClient, defaultPort); err != nil {
			klog.Fatalf("Failed to ensure default Gateway: %s", err.Error())
		}
		gatewayInformerFactory = gatewayinformers.NewSharedInformerFactory(gatewayClient, 0)
		gatewayController, err = controller.NewGatewayController(gatewayInformerFactory, store, gatewayClient)
		if err != nil {
			klog.Fatalf("Error creating gateway controller: %s", err.Error())
		}
		cacheSyncs = append(cacheSyncs,
			gatewayInformerFactory.Gateway().V1().Gateways().Informer().HasSynced,
			gatewayInformerFactory.Gateway().V1().HTTPRoutes().Informer().HasSynced,
		)
		if enableGatewayAPIInferenceExtension {
			httpRouteController, err = controller.NewHTTPRouteController(gatewayInformerFactory, kubeInformerFactory, store, gatewayClient)
			if err != nil {
				klog.Fatalf("Error creating httproute controller: %s", err.Error())
			}
			dynamicClient, err := dynamic.NewForConfig(cfg)
			if err != nil {
				klog.Fatalf("Error building dynamic client: %s", err.Error())
			}
			dynamicInformerFactory := dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 0)
			inferencePoolController, err = controller.NewInferencePoolController(dynamicInformerFactory, store)
			if err != nil {
				klog.Fatalf("Error creating inferencepool controller: %s", err.Error())
			}
			cacheSyncs = append(cacheSyncs,
				kubeInformerFactory.Core().V1().Namespaces().Informer().HasSynced,
				dynamicInformerFactory.ForResource(schema.GroupVersion(inferencev1.GroupVersion).WithResource("inferencepools")).Informer().HasSynced,
			)
			dynamicInformerFactory.Start(stop)
		}
		gatewayInformerFactory.Start(stop)
	} else {
		klog.Info("Gateway API controllers are disabled")
	}

	kubeInformerFactory.Start(stop)
	externalProviderSecretInformerFactory.Start(stop)
	kthenaInformerFactory.Start(stop)

	if !cache.WaitForCacheSync(stop, cacheSyncs...) {
		klog.Fatalf("Failed to sync informer caches")
	}

	controllers := []Controller{modelRouteController, externalModelProviderController, modelServerController, schedulerProfileController}

	go func() {
		if err := modelRouteController.Run(stop); err != nil {
			klog.Fatalf("Error running model route controller: %s", err.Error())
		}
	}()
	go func() {
		if err := externalModelProviderController.Run(stop); err != nil {
			klog.Fatalf("Error running external model provider controller: %s", err.Error())
		}
	}()
	go func() {
		if err := modelServerController.Run(stop); err != nil {
			klog.Fatalf("Error running model server controller: %s", err.Error())
		}
	}()
	go func() {
		// Single authority for the SchedulerProfileResolved condition: only
		// the lease holder reports status. A fresh controller per term —
		// the previous term's workqueue was shut down with its lease.
		controller.RunWithLeaderElection(kubeClient, controller.RouterLeaderLeaseName,
			func(reporterCtx context.Context) {
				reporter, err := controller.NewProfileStatusController(kthenaInformerFactory, buildStatus, kthenaClient)
				if err != nil {
					klog.Fatalf("Error creating profile status controller: %s", err.Error())
				}
				if err := reporter.Run(reporterCtx); err != nil {
					klog.Fatalf("Error running profile status controller: %s", err.Error())
				}
			}, stop)
	}()
	go func() {
		if err := schedulerProfileController.Run(stop); err != nil {
			klog.Fatalf("Error running scheduler profile controller: %s", err.Error())
		}
	}()

	if enableGatewayAPI {
		go func() {
			if err := gatewayController.Run(stop); err != nil {
				klog.Fatalf("Error running gateway controller: %s", err.Error())
			}
		}()

		controllers = append(controllers, gatewayController)

		// Gateway API Inference Extension controllers are optional
		if enableGatewayAPIInferenceExtension {
			go func() {
				if err := httpRouteController.Run(stop); err != nil {
					klog.Fatalf("Error running httproute controller: %s", err.Error())
				}
			}()
			go func() {
				if err := inferencePoolController.Run(stop); err != nil {
					klog.Fatalf("Error running inferencepool controller: %s", err.Error())
				}
			}()
			controllers = append(controllers, httpRouteController, inferencePoolController)
		} else {
			klog.Info("Gateway API Inference Extension controllers are disabled")
		}
	}

	return &aggregatedController{
		controllers: controllers,
	}
}

func (c *aggregatedController) HasSynced() bool {
	for _, controller := range c.controllers {
		if !controller.HasSynced() {
			return false
		}
	}
	return true
}

// ensureDefaultGatewayClass creates the default GatewayClass if it doesn't exist
// and updates its status to Accepted=True.
func ensureDefaultGatewayClass(gatewayClient gatewayclientset.Interface) error {
	ctx := context.Background()

	// Check if GatewayClass already exists
	existing, err := gatewayClient.GatewayV1().GatewayClasses().Get(ctx, controller.DefaultGatewayClassName, metav1.GetOptions{})
	if err == nil {
		klog.V(2).Infof("Default GatewayClass %s already exists", controller.DefaultGatewayClassName)
		return updateGatewayClassStatus(gatewayClient, existing)
	}

	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check GatewayClass %s: %w", controller.DefaultGatewayClassName, err)
	}

	// Create the default GatewayClass
	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: controller.DefaultGatewayClassName,
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: gatewayv1.GatewayController(controller.ControllerName),
		},
	}

	created, err := gatewayClient.GatewayV1().GatewayClasses().Create(ctx, gatewayClass, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			klog.V(2).Infof("GatewayClass %s was created by another process", controller.DefaultGatewayClassName)
			existing, err := gatewayClient.GatewayV1().GatewayClasses().Get(ctx, controller.DefaultGatewayClassName, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("failed to get GatewayClass %s after create race: %w", controller.DefaultGatewayClassName, err)
			}
			return updateGatewayClassStatus(gatewayClient, existing)
		}
		return fmt.Errorf("failed to create GatewayClass %s: %w", controller.DefaultGatewayClassName, err)
	}

	klog.Infof("Created default GatewayClass %s", controller.DefaultGatewayClassName)
	return updateGatewayClassStatus(gatewayClient, created)
}

// updateGatewayClassStatus patches the GatewayClass status with Accepted=True condition.
func updateGatewayClassStatus(gatewayClient gatewayclientset.Interface, gatewayClass *gatewayv1.GatewayClass) error {
	// Verify controller ownership before writing status. A pre-existing class
	// named "kthena-router" could specify a different controller; writing our
	// Accepted=True onto it would override that controller's rejection.
	if string(gatewayClass.Spec.ControllerName) != controller.ControllerName {
		return fmt.Errorf("GatewayClass %s is not owned by kthena-router controller (controllerName=%s)",
			controller.DefaultGatewayClassName, gatewayClass.Spec.ControllerName)
	}

	// Use a conflict-retrying read-modify-write loop: multiple router replicas
	// starting concurrently can read the same resourceVersion, and one update
	// will receive a 409 Conflict. Retrying with the latest version prevents
	// the Conflict from propagating to klog.Fatalf.
	return retryOnConflict(func() error {
		ctx := context.Background()

		current, err := gatewayClient.GatewayV1().GatewayClasses().Get(ctx, controller.DefaultGatewayClassName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get GatewayClass for status update: %w", err)
		}

		// Re-check ownership after re-reading.
		if string(current.Spec.ControllerName) != controller.ControllerName {
			return fmt.Errorf("GatewayClass %s is not owned by kthena-router controller",
				controller.DefaultGatewayClassName)
		}

		existingAccepted := apimeta.FindStatusCondition(current.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted))
		if existingAccepted != nil && existingAccepted.Status == metav1.ConditionTrue {
			return nil
		}

		updated := current.DeepCopy()
		now := metav1.Now()
		apimeta.SetStatusCondition(&updated.Status.Conditions, metav1.Condition{
			Type:               string(gatewayv1.GatewayClassConditionStatusAccepted),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: updated.Generation,
			LastTransitionTime: now,
			Reason:             string(gatewayv1.GatewayClassReasonAccepted),
			Message:            "GatewayClass is accepted by kthena-router controller",
		})

		_, err = gatewayClient.GatewayV1().GatewayClasses().UpdateStatus(ctx, updated, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("failed to update GatewayClass %s status: %w", controller.DefaultGatewayClassName, err)
		}

		klog.Infof("Updated GatewayClass %s status: Accepted=True", controller.DefaultGatewayClassName)
		return nil
	})
}

// retryOnConflict retries the given function on HTTP 409 Conflict errors,
// up to maxRetries times. This handles concurrent status updates safely.
func retryOnConflict(fn func() error) error {
	var lastErr error
	for i := 0; i < maxConflictRetries; i++ {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !apierrors.IsConflict(lastErr) {
			return lastErr
		}
		klog.V(2).Infof("Conflict during status update, retrying (attempt %d/%d)", i+1, maxConflictRetries)
	}
	return lastErr
}

// ensureDefaultGateway creates the default Gateway if it doesn't exist
func ensureDefaultGateway(gatewayClient gatewayclientset.Interface, defaultPort string) error {
	ctx := context.Background()
	namespace := "default"
	name := "default"

	// Get namespace from environment variable if available, otherwise use "default"
	if podNamespace := os.Getenv("POD_NAMESPACE"); podNamespace != "" {
		namespace = podNamespace
	}

	// Parse port
	port, err := strconv.Atoi(defaultPort)
	if err != nil {
		return fmt.Errorf("invalid default port %s: %w", defaultPort, err)
	}

	// Check if Gateway already exists
	_, err = gatewayClient.GatewayV1().Gateways(namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		klog.V(2).Infof("Default Gateway %s/%s already exists", namespace, name)
		return nil
	}

	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check Gateway %s/%s: %w", namespace, name, err)
	}

	namespacesFromAll := gatewayv1.NamespacesFromAll

	// Create the default Gateway
	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(controller.DefaultGatewayClassName),
			Listeners: []gatewayv1.Listener{
				{
					Name:     gatewayv1.SectionName("default"),
					Port:     gatewayv1.PortNumber(port),
					Protocol: gatewayv1.HTTPProtocolType,
					AllowedRoutes: &gatewayv1.AllowedRoutes{
						Namespaces: &gatewayv1.RouteNamespaces{From: &namespacesFromAll},
					},
					// Hostname is nil, meaning match all hostnames
				},
			},
		},
	}

	_, err = gatewayClient.GatewayV1().Gateways(namespace).Create(ctx, gateway, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			klog.V(2).Infof("Gateway %s/%s was created by another process", namespace, name)
			return nil
		}
		return fmt.Errorf("failed to create Gateway %s/%s: %w", namespace, name, err)
	}

	klog.Infof("Created default Gateway %s/%s", namespace, name)
	return nil
}
