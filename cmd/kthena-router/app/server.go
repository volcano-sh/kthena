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
	"os"
	"time"

	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/filesource"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

const defaultDrainTimeout = 5 * time.Minute

// Configuration sources the router can read ModelRoute, ModelServer and
// ExternalModelProvider objects from.
const (
	// ConfigSourceKubernetes watches the Kubernetes API server.
	ConfigSourceKubernetes = "kubernetes"
	// ConfigSourceFile reads manifests from a local directory, allowing the
	// router to run without an API server.
	ConfigSourceFile = "file"
)

type Server struct {
	store                              datastore.Store
	controllers                        Controller
	listenerManager                    *ListenerManager
	EnableTLS                          bool
	TLSCertFile                        string
	TLSKeyFile                         string
	Port                               string
	EnableGatewayAPI                   bool
	EnableGatewayAPIInferenceExtension bool
	DebugPort                          int
	MetricsPort                        int
	ExposeMetricsOnRouterPort          bool
	KubeAPIQPS                         float32
	KubeAPIBurst                       int
	// ConfigSource selects where ModelRoute, ModelServer and
	// ExternalModelProvider objects are read from. Defaults to
	// ConfigSourceKubernetes.
	ConfigSource string
	// ConfigDir holds the manifests when ConfigSource is ConfigSourceFile.
	ConfigDir string
	// ConfigSyncPeriod is how often ConfigDir is re-read.
	ConfigSyncPeriod time.Duration
	// RouterConfigFile is the scheduler and authentication configuration. It
	// defaults to DefaultRouterConfigFile.
	RouterConfigFile string
	// drainTimeout is HTTP server shutdown grace; not datastore state.
	drainTimeout time.Duration
	// listeners tracks the inference listeners so Run can wait for them to drain.
	listeners drainGroup
	// requests tracks the requests the inference listeners serve, so Run can
	// wait for their handlers to return once the listeners have stopped.
	requests drainGroup
}

func NewServer(port string, enableTLS bool, cert, key string, enableGatewayAPI bool, enableGatewayAPIInferenceExtension bool, debugPort, metricsPort int, exposeMetricsOnRouterPort bool, kubeAPIQPS float32, kubeAPIBurst int) *Server {
	return &Server{
		store:                              nil,
		EnableTLS:                          enableTLS,
		TLSCertFile:                        cert,
		TLSKeyFile:                         key,
		Port:                               port,
		EnableGatewayAPI:                   enableGatewayAPI,
		EnableGatewayAPIInferenceExtension: enableGatewayAPIInferenceExtension,
		DebugPort:                          debugPort,
		MetricsPort:                        metricsPort,
		ExposeMetricsOnRouterPort:          exposeMetricsOnRouterPort,
		KubeAPIQPS:                         kubeAPIQPS,
		KubeAPIBurst:                       kubeAPIBurst,
		ConfigSource:                       ConfigSourceKubernetes,
		drainTimeout:                       parseDrainTimeout(),
	}
}

func parseDrainTimeout() time.Duration {
	if v := os.Getenv("DRAIN_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		klog.Warningf("Invalid DRAIN_TIMEOUT %q, using default %v", v, defaultDrainTimeout)
	}
	return defaultDrainTimeout
}

func (s *Server) Run(ctx context.Context) {
	// Build store options. When REDIS_HOST is set, use a Redis-backed on-flight
	// counter so that each router replica shares its in-flight request counts
	// with the others, enabling better cross-router scheduling.
	var storeOpts []datastore.Option
	var onFlightCounter datastore.OnFlightCounter
	if os.Getenv("REDIS_HOST") != "" {
		if redisClient := utils.TryGetRedisClient(); redisClient != nil {
			klog.Infof("Redis on-flight counter enabled: cross-router in-flight tracking active")
			onFlightCounter = datastore.NewRedisOnFlightCounter(redisClient)
			storeOpts = append(storeOpts, datastore.WithRedisOnFlightCounter(onFlightCounter))
		} else {
			klog.Warningf("REDIS_HOST is set but Redis connection failed; falling back to local on-flight counter")
		}
	}

	// create store
	store := datastore.New(storeOpts...)
	s.store = store

	// Per-ModelServer upstream transport registry, shared between the router
	// (hot-path lookups) and the ModelServer controller (lifecycle writes).
	transportRegistry := common.NewTransportRegistry()

	// must be run before the controller, because it will register callbacks
	r := NewRouter(store, s.RouterConfigFile, transportRegistry)
	watchScope := r.WatchScope()
	if err := validateWatchScope(watchScope, s.ConfigSource, s.EnableGatewayAPI); err != nil {
		klog.Fatalf("Invalid router configuration: %v", err)
	}
	// start the configured resource source
	if s.ConfigSource == ConfigSourceFile {
		// File source only builds chains; no consumer is wired for the
		// build-outcome notifications.
		r.PluginChainManager().DisableNotifications()
		s.controllers = s.startFileSource(store, transportRegistry, ctx.Done())
	} else {
		s.controllers = startControllers(store, ctx.Done(), s.EnableGatewayAPI, s.Port, s.EnableGatewayAPIInferenceExtension, s.KubeAPIQPS, s.KubeAPIBurst, transportRegistry, watchScope)
	}

	// Start store's periodic update loop after controllers have synced
	if !cache.WaitForCacheSync(ctx.Done(), s.controllers.HasSynced) {
		klog.Fatalf("Failed to sync controllers")
	}
	klog.Infof("Controllers have synced, starting store periodic update loop")
	// The store's loops, such as the dispatch of the fairness and session-boost
	// queues, run until Run returns, so that requests still queued at shutdown
	// are admitted while the listeners drain.
	storeCtx, stopStore := context.WithCancel(context.Background())
	defer stopStore()
	store.Run(storeCtx)
	// start the batch API before the listeners, so the first request already finds it
	batchDone := s.startBatch(ctx, r)
	// start router
	s.startRouter(ctx, r, store)

	// Block until context is cancelled to keep the process running
	klog.Info("Router server started, waiting for shutdown signal...")
	<-ctx.Done()
	klog.Info("Router server shutting down...")
	s.shutdown()
	// The batch worker stopped with ctx; its hand-back to the queue still needs Redis and the store's loops, which run until Run returns.
	waitForBatch(batchDone, batchShutdownWait)
	if onFlightCounter != nil {
		withdrawOnFlightCounts(onFlightCounter)
	}
}

// withdrawOnFlightCounts removes this router's on-flight counts from Redis once
// its requests have finished, so that the other routers stop counting them
// right away instead of when they expire.
func withdrawOnFlightCounts(counter datastore.OnFlightCounter) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := counter.Withdraw(ctx); err != nil {
		klog.Warningf("Failed to withdraw on-flight counts from Redis, other routers stop counting them once they expire: %v", err)
	}
}

// shutdown returns once the inference listeners have drained, or have been
// force-closed at the drain timeout, and every request handler has returned.
// main() exits as soon as Run returns.
func (s *Server) shutdown() {
	// A listener has drained once its connections are closed, which happens
	// only after their responses have been completely written.
	s.listeners.closeAndWait()
	// http.Server.Close does not wait for handlers to return. Handlers of
	// connections force-closed at the drain timeout still run their cleanup,
	// such as releasing the pod's on-flight count, which the store publishes
	// to Redis until Run returns.
	s.requests.closeAndWait()
	klog.Info("Router server stopped")
}

func (s *Server) HasSynced() bool {
	return s.controllers.HasSynced() && s.store.HasSynced()
}

// startFileSource loads resources from ConfigDir and keeps the store in sync
// with it, replacing the API server backed controllers.
func (s *Server) startFileSource(store datastore.Store, transportRegistry *common.TransportRegistry, stop <-chan struct{}) Controller {
	source, err := filesource.NewSource(s.ConfigDir, s.ConfigSyncPeriod, store, transportRegistry)
	if err != nil {
		klog.Fatalf("Failed to create file resource source: %v", err)
	}
	klog.Infof("Reading resources from directory %s", s.ConfigDir)
	go func() {
		if err := source.Run(stop); err != nil {
			klog.Fatalf("Error running file resource source: %v", err)
		}
	}()
	if !cache.WaitForCacheSync(stop, source.HasSynced) {
		klog.Fatalf("Failed to load resources from %s", s.ConfigDir)
	}
	return source
}
