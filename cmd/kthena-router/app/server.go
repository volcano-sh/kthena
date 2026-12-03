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
	"sync/atomic"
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
	// shutdownDelay is how long the router keeps accepting requests after the
	// shutdown signal, before the drain starts. Kubernetes removes a
	// terminating Pod from its Services while it signals it, and kube-proxy and
	// load balancers keep sending new connections to the Pod until the removal
	// reaches them.
	shutdownDelay time.Duration
	// serving is set once the inference listeners have started.
	serving atomic.Bool
	// draining is set when the shutdown signal arrives. While it is set,
	// /readyz fails and every response closes its connection, so that clients
	// open their next connection to another router.
	draining atomic.Bool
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
		shutdownDelay:                      parseShutdownDelay(),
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

// parseShutdownDelay reads SHUTDOWN_DELAY, a duration such as "5s". It defaults
// to zero, which starts the drain as soon as the shutdown signal arrives.
func parseShutdownDelay() time.Duration {
	if v := os.Getenv("SHUTDOWN_DELAY"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			return d
		}
		klog.Warningf("Invalid SHUTDOWN_DELAY %q, using 0", v)
	}
	return 0
}

func (s *Server) Run(ctx context.Context) {
	// Build store options. When REDIS_HOST is set, use a Redis-backed on-flight
	// counter so that multiple router replicas share a globally consistent view
	// of in-flight request counts, enabling better cross-router scheduling.
	var storeOpts []datastore.Option
	if os.Getenv("REDIS_HOST") != "" {
		if redisClient := utils.TryGetRedisClient(); redisClient != nil {
			klog.Infof("Redis on-flight counter enabled: cross-router in-flight tracking active")
			storeOpts = append(storeOpts, datastore.WithRedisOnFlightCounter(datastore.NewRedisOnFlightCounter(redisClient)))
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

	// Everything keeps running until the shutdown delay has passed, so that
	// requests that still arrive are served with up-to-date routing state.
	serveCtx := s.serveDuringShutdownDelay(ctx)

	// must be run before the controller, because it will register callbacks
	r := NewRouter(store, s.RouterConfigFile, transportRegistry)
	// start the configured resource source
	if s.ConfigSource == ConfigSourceFile {
		s.controllers = s.startFileSource(store, transportRegistry, serveCtx.Done())
	} else {
		s.controllers = startControllers(store, serveCtx.Done(), s.EnableGatewayAPI, s.Port, s.EnableGatewayAPIInferenceExtension, s.KubeAPIQPS, s.KubeAPIBurst, transportRegistry)
	}

	// Start store's periodic update loop after controllers have synced
	if !cache.WaitForCacheSync(serveCtx.Done(), s.controllers.HasSynced) {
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
	startBatch(serveCtx, r)
	// start router
	s.startRouter(serveCtx, r, store)
	s.serving.Store(true)

	// Block until context is cancelled to keep the process running
	klog.Info("Router server started, waiting for shutdown signal...")
	<-serveCtx.Done()
	klog.Info("Router server shutting down...")
	s.shutdown()
}

// serveDuringShutdownDelay returns a context that is cancelled shutdownDelay
// after ctx. When ctx is cancelled, the router starts draining: /readyz fails
// and responses close their connections. The delay is skipped if the router
// has not started serving yet, because then no traffic is routed to it.
func (s *Server) serveDuringShutdownDelay(ctx context.Context) context.Context {
	serveCtx, stopServing := context.WithCancel(context.Background())
	go func() {
		defer stopServing()
		<-ctx.Done()
		s.draining.Store(true)
		if s.shutdownDelay <= 0 || !s.serving.Load() {
			return
		}
		klog.Infof("Shutdown signal received, still accepting requests for %v before draining", s.shutdownDelay)
		time.Sleep(s.shutdownDelay)
	}()
	return serveCtx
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
	// such as releasing the pod's on-flight count in Redis.
	s.requests.closeAndWait()
	klog.Info("Router server stopped")
}

func (s *Server) HasSynced() bool {
	return s.controllers.HasSynced() && s.store.HasSynced()
}

// ready reports whether the router should receive traffic: it has synced and
// is not shutting down.
func (s *Server) ready() bool {
	return !s.draining.Load() && s.HasSynced()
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
