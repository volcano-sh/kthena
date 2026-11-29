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
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/klog/v2"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/debug"
	"github.com/volcano-sh/kthena/pkg/kthena-router/router"
)

const (
	// DefaultRouterConfigFile is the router configuration mounted from the
	// kthena-router ConfigMap.
	DefaultRouterConfigFile = "/etc/config/routerConfiguration.yaml"
)

func NewRouter(store datastore.Store, configFile string, transportRegistry *common.TransportRegistry) *router.Router {
	if configFile == "" {
		configFile = DefaultRouterConfigFile
	}
	return router.NewRouter(store, configFile, transportRegistry)
}

// Starts router
func (s *Server) startRouter(ctx context.Context, router *router.Router, store datastore.Store) {
	gin.SetMode(gin.ReleaseMode)

	// Metrics are served separately so the public inference listener does not
	// expose operational data unless compatibility mode is explicitly enabled.
	s.startMetricsServer(ctx)

	// Start debug server on localhost
	s.startDebugServer(ctx, store)

	// Gateway API features are optional
	if s.EnableGatewayAPI {
		// Create listener manager for dynamic Gateway listener management
		listenerManager := NewListenerManager(ctx, router, store, s)
		s.listenerManager = listenerManager

		// Default gateway is created in startControllers, so it will be handled by the callback

		// Register callback to handle Gateway events dynamically
		store.RegisterCallback("Gateway", func(data datastore.EventData) {
			key := fmt.Sprintf("%s/%s", data.Gateway.Namespace, data.Gateway.Name)
			switch data.EventType {
			case datastore.EventAdd, datastore.EventUpdate:
				if gw := store.GetGateway(key); gw != nil {
					listenerManager.StartListenersForGateway(gw)
				}
			case datastore.EventDelete:
				listenerManager.StopListenersForGateway(key)
			}
		})

		// Initialize listeners for existing Gateways that were added before callback registration
		// This ensures we don't lose Gateway events that occurred during controller startup
		existingGateways := store.GetAllGateways()
		for _, gw := range existingGateways {
			klog.V(4).Infof("Initializing listeners for existing Gateway %s/%s", gw.Namespace, gw.Name)
			listenerManager.StartListenersForGateway(gw)
		}
	} else {
		// No Gateway API: default HTTP server.
		startListener(ctx, listenerConfig{
			addr:             ":" + s.Port,
			enableTLS:        s.EnableTLS,
			tlsCertFile:      s.TLSCertFile,
			tlsKeyFile:       s.TLSKeyFile,
			tlsMissingMsg:    "",
			defaultRouter:    router,
			readyCheck:       s.ready,
			exposeMetrics:    s.ExposeMetricsOnRouterPort,
			activeRequests:   router.ActiveRequestCount,
			drainTimeout:     s.drainTimeout,
			draining:         s.draining.Load,
			listeners:        &s.listeners,
			requests:         &s.requests,
			startLog:         fmt.Sprintf("Starting default server on port %s", s.Port),
			shutdownStartLog: "Shutting down default HTTP server ...",
			shutdownDoneLog:  "Default HTTP server exited",
			logShutdownErr: func(err error) {
				klog.Errorf("Default server shutdown failed: %v", err)
			},
			logListenErr: func(err error) {
				klog.Fatalf("listen failed: %v", err)
			},
		})
		klog.Info("Gateway API features are disabled")
	}
}

// startDebugServer starts a separate debug server on localhost
// This server only handles debug endpoints and is not accessible from outside
func (s *Server) startDebugServer(ctx context.Context, store datastore.Store) {
	server := newDebugServer(s.DebugPort, store)

	go func() {
		klog.Infof("Starting debug server on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			klog.Fatalf("Debug server listen failed: %v", err)
		}
	}()

	go func() {
		<-ctx.Done()
		// graceful shutdown with timeout to allow ongoing debug requests to complete
		klog.Info("Shutting down debug HTTP server ...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			klog.Errorf("Debug server shutdown failed: %v", err)
		}
		klog.Info("Debug HTTP server exited")
	}()
}

func newDebugServer(port int, store datastore.Store) *http.Server {
	engine := gin.New()
	engine.Use(gin.Recovery())

	// Debug endpoints
	debugHandler := debug.NewDebugHandler(store)
	debugGroup := engine.Group("/debug/config_dump")
	{
		// List resources
		debugGroup.GET("/modelroutes", debugHandler.ListModelRoutes)
		debugGroup.GET("/modelservers", debugHandler.ListModelServers)
		debugGroup.GET("/pods", debugHandler.ListPods)
		debugGroup.GET("/gateways", debugHandler.ListGateways)
		debugGroup.GET("/httproutes", debugHandler.ListHTTPRoutes)
		debugGroup.GET("/inferencepools", debugHandler.ListInferencePools)

		// Get specific resources
		debugGroup.GET("/namespaces/:namespace/modelroutes/:name", debugHandler.GetModelRoute)
		debugGroup.GET("/namespaces/:namespace/modelservers/:name", debugHandler.GetModelServer)
		debugGroup.GET("/namespaces/:namespace/pods/:name", debugHandler.GetPod)
		debugGroup.GET("/namespaces/:namespace/gateways/:name", debugHandler.GetGateway)
		debugGroup.GET("/namespaces/:namespace/httproutes/:name", debugHandler.GetHTTPRoute)
		debugGroup.GET("/namespaces/:namespace/inferencepools/:name", debugHandler.GetInferencePool)
	}

	// Pprof endpoints for performance profiling
	pprofGroup := engine.Group("/debug/pprof")
	{
		pprofGroup.GET("/", gin.WrapF(pprof.Index))
		pprofGroup.GET("/profile", gin.WrapF(pprof.Profile))
		pprofGroup.GET("/goroutine", gin.WrapF(pprof.Handler("goroutine").ServeHTTP))
		pprofGroup.GET("/heap", gin.WrapF(pprof.Handler("heap").ServeHTTP))
		pprofGroup.GET("/allocs", gin.WrapF(pprof.Handler("allocs").ServeHTTP))
		pprofGroup.GET("/block", gin.WrapF(pprof.Handler("block").ServeHTTP))
		pprofGroup.GET("/mutex", gin.WrapF(pprof.Handler("mutex").ServeHTTP))
	}

	return &http.Server{
		Addr:    fmt.Sprintf("localhost:%d", port),
		Handler: engine.Handler(),
	}
}

func writeHealthzJSON(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"message": "ok",
	})
}

func writeReadyzJSON(c *gin.Context, synced bool) {
	if synced {
		c.JSON(http.StatusOK, gin.H{
			"message": "router is ready",
		})
	} else {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"message": "router is not ready",
		})
	}
}

// listenerGatewayConfig: Gateway listener mode for startListener (host match + mgmt paths on main port).
type listenerGatewayConfig struct {
	lm   *ListenerManager
	port int32
}

// listenerConfig: options for startListener (default server or Gateway port).
type listenerConfig struct {
	addr          string
	enableTLS     bool
	tlsCertFile   string
	tlsKeyFile    string
	tlsMissingMsg string
	// Default-server mode: health, metrics, /v1.
	defaultRouter  *router.Router
	readyCheck     func() bool
	exposeMetrics  bool
	activeRequests func() int64
	drainTimeout   time.Duration
	// draining reports whether the router is shutting down.
	draining func() bool
	// listeners tracks the listener until it has drained.
	listeners *drainGroup
	// requests tracks each request the listener serves until its handler has
	// returned.
	requests *drainGroup
	// Gateway mode (non-nil => use gateway branch).
	gateway          *listenerGatewayConfig
	startLog         string
	shutdownStartLog string
	shutdownDoneLog  string
	logShutdownErr   func(err error)
	logListenErr     func(err error)
}

func newListenerHandler(cfg listenerConfig) http.Handler {
	engine := gin.New()
	if g := cfg.gateway; g != nil {
		lm := g.lm
		port := g.port
		engine.Use(gin.Recovery())
		engine.Use(func(c *gin.Context) {
			if strconv.Itoa(int(port)) == lm.server.Port {
				path := c.Request.URL.Path
				if path == "/healthz" {
					writeHealthzJSON(c)
					c.Abort()
					return
				}
				if path == "/readyz" {
					writeReadyzJSON(c, lm.server.ready())
					c.Abort()
					return
				}
				if cfg.exposeMetrics && path == "/metrics" {
					promhttp.Handler().ServeHTTP(c.Writer, c.Request)
					c.Abort()
					return
				}
			}

			hostname := c.Request.Host
			if idx := strings.Index(hostname, ":"); idx != -1 {
				hostname = hostname[:idx]
			}

			matched, found := lm.findBestMatchingListener(port, hostname)
			if !found {
				c.JSON(http.StatusNotFound, gin.H{
					"message": "No matching listener found",
				})
				c.Abort()
				return
			}

			c.Set(router.GatewayKey, matched.GatewayKey)
			c.Set(router.GatewayListenerNameKey, matched.ListenerName)
			c.Set(router.GatewayListenerPortKey, int(matched.Port))
			c.Next()
		})
		engine.Use(AccessLogMiddleware(lm.router))
		engine.Use(AuthMiddleware(lm.router))
		engine.Any("/*path", lm.router.HandlerFunc())
	} else if cfg.defaultRouter != nil && cfg.readyCheck != nil {
		engine.Use(gin.LoggerWithWriter(gin.DefaultWriter, "/healthz", "/readyz", "/metrics"), gin.Recovery())
		engine.GET("/healthz", func(c *gin.Context) {
			writeHealthzJSON(c)
		})
		engine.GET("/readyz", func(c *gin.Context) {
			writeReadyzJSON(c, cfg.readyCheck())
		})
		if cfg.exposeMetrics {
			engine.GET("/metrics", gin.WrapH(promhttp.Handler()))
		}
		v1Group := engine.Group("/v1")
		v1Group.Use(AccessLogMiddleware(cfg.defaultRouter))
		v1Group.Use(AuthMiddleware(cfg.defaultRouter))
		v1Group.Any("/*path", cfg.defaultRouter.HandlerFunc())
	} else {
		klog.Fatal("startListener: invalid listenerConfig (need gateway or defaultRouter+readyCheck)")
	}
	return engine.Handler()
}

// startListener builds the HTTP handler, listens, and gracefully shuts down on ctx.
// It returns nil without listening once the router is shutting down.
func startListener(ctx context.Context, cfg listenerConfig) *http.Server {
	return startListenerWithHandler(ctx, cfg, newListenerHandler(cfg))
}

func startListenerWithHandler(
	ctx context.Context,
	cfg listenerConfig,
	handler http.Handler,
) *http.Server {
	if !cfg.listeners.add() {
		klog.Infof("Not starting listener on %s: the router is shutting down", cfg.addr)
		return nil
	}

	// Closing a connection does not always cancel its request's context: once
	// a client has pipelined another request, net/http stops watching the
	// connection. Requests therefore use a context that the drain cancels.
	requestCtx, cancelRequests := context.WithCancelCause(context.Background())
	srv := &http.Server{
		Addr:        cfg.addr,
		Handler:     cfg.requests.track(closeConnectionsWhile(cfg.draining, handler)),
		BaseContext: func(net.Listener) context.Context { return requestCtx },
	}

	go func() {
		klog.Info(cfg.startLog)
		if cfg.enableTLS {
			if cfg.tlsCertFile == "" || cfg.tlsKeyFile == "" {
				msg := cfg.tlsMissingMsg
				if msg == "" {
					msg = "TLS enabled but cert or key file not specified"
				}
				klog.Fatal(msg)
			}
			if err := srv.ListenAndServeTLS(cfg.tlsCertFile, cfg.tlsKeyFile); err != nil && err != http.ErrServerClosed {
				cfg.logListenErr(err)
			}
			return
		}
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			cfg.logListenErr(err)
		}
	}()

	go func() {
		defer cfg.listeners.done()
		defer cancelRequests(context.Canceled)
		<-ctx.Done()
		klog.Info(cfg.shutdownStartLog)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.drainTimeout)
		defer cancel()

		if err := srv.Shutdown(shutdownCtx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				var remaining int64
				if cfg.activeRequests != nil {
					remaining = cfg.activeRequests()
				}
				klog.Warningf("Drain timeout exceeded after %vs: %d requests still inflight, force-closing",
					cfg.drainTimeout.Seconds(), remaining)

				cancelRequests(router.ErrForcedDrain)
				srv.Close()
			} else {
				cfg.logShutdownErr(err)
			}
		}

		if cfg.shutdownDoneLog != "" {
			klog.Info(cfg.shutdownDoneLog)
		}
	}()
	return srv
}

// drainGroup is a sync.WaitGroup that can be closed. Shutdown uses one to wait
// for the inference listeners to drain and one to wait for request handlers to
// return. Members can join at any time: Gateway events start listeners and
// connections deliver requests, also while the router shuts down. Once
// closeAndWait has been called, add refuses new members, so no Add can race
// with the Wait.
type drainGroup struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// add registers a member. It returns false once the group is closed.
func (g *drainGroup) add() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	return true
}

// done marks a registered member as finished.
func (g *drainGroup) done() {
	g.wg.Done()
}

// closeAndWait stops further registrations and waits until every registered
// member has finished.
func (g *drainGroup) closeAndWait() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.wg.Wait()
}

// track returns a handler that serves each request as a member of g. A
// request that arrives once g is closed gets 503 Service Unavailable.
func (g *drainGroup) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.add() {
			http.Error(w, "the router is shutting down", http.StatusServiceUnavailable)
			return
		}
		defer g.done()
		next.ServeHTTP(w, r)
	})
}

// closeConnectionsWhile returns a handler that, while draining reports true,
// asks for each connection to be closed once its response has been written.
// The client then opens its next connection, which kube-proxy or the load
// balancer sends to another router. For HTTP/2, net/http sends a GOAWAY
// instead.
//
// Draining is checked when the response headers are written, not when the
// request arrives. That covers requests that were already running when
// draining started, and overrides a Connection header copied from a backend.
func closeConnectionsWhile(draining func() bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&closeWhileDrainingWriter{ResponseWriter: w, draining: draining}, r)
	})
}

// closeWhileDrainingWriter sets Connection: close on a response whose headers
// are written while the router is draining.
type closeWhileDrainingWriter struct {
	http.ResponseWriter
	draining    func() bool
	wroteHeader bool
}

// beforeHeader runs once, just before the final response headers are written.
func (w *closeWhileDrainingWriter) beforeHeader() {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if w.draining() {
		w.Header().Set("Connection", "close")
	}
}

func (w *closeWhileDrainingWriter) WriteHeader(code int) {
	// Informational (1xx) headers are not the final ones.
	if code >= http.StatusOK {
		w.beforeHeader()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *closeWhileDrainingWriter) Write(b []byte) (int, error) {
	w.beforeHeader()
	return w.ResponseWriter.Write(b)
}

// gin calls Flush, CloseNotify and Hijack on the writer directly, so the
// wrapper forwards them. Unwrap serves http.ResponseController.

func (w *closeWhileDrainingWriter) Flush() {
	w.beforeHeader()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// CloseNotify is used by gin's Context.Stream.
func (w *closeWhileDrainingWriter) CloseNotify() <-chan bool {
	//nolint:staticcheck // gin still relies on http.CloseNotifier.
	if cn, ok := w.ResponseWriter.(http.CloseNotifier); ok {
		return cn.CloseNotify()
	}
	return nil
}

func (w *closeWhileDrainingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *closeWhileDrainingWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// ListenerConfig represents a single listener configuration
type ListenerConfig struct {
	GatewayKey   string
	ListenerName string
	Port         int32
	Hostname     *string // nil means match all hostnames
	Protocol     string
}

// PortListenerInfo contains all listeners for a specific port
type PortListenerInfo struct {
	mu           sync.RWMutex
	Server       *http.Server
	ShutdownFunc context.CancelFunc
	Listeners    []ListenerConfig
}

// ListenerManager manages Gateway listeners dynamically
// Uses port as the key, allowing multiple listeners per port
type ListenerManager struct {
	ctx              context.Context
	router           *router.Router
	store            datastore.Store
	server           *Server
	mu               sync.RWMutex
	portListeners    map[int32]*PortListenerInfo // key: port
	gatewayListeners map[string][]ListenerConfig // key: gatewayKey, tracks listeners per gateway
}

// NewListenerManager creates a new listener manager
func NewListenerManager(ctx context.Context, router *router.Router, store datastore.Store, server *Server) *ListenerManager {
	return &ListenerManager{
		ctx:              ctx,
		router:           router,
		store:            store,
		server:           server,
		portListeners:    make(map[int32]*PortListenerInfo),
		gatewayListeners: make(map[string][]ListenerConfig),
	}
}

// findBestMatchingListener finds the best matching listener for a request
// Returns the listener config and true if found, nil and false otherwise
// NOTE: Caller must hold lm.mu lock
func (lm *ListenerManager) findBestMatchingListener(port int32, hostname string) (*ListenerConfig, bool) {
	lm.mu.RLock()
	portInfo, exists := lm.portListeners[port]
	if !exists {
		lm.mu.RUnlock()
		return nil, false
	}
	lm.mu.RUnlock()

	portInfo.mu.RLock()
	defer portInfo.mu.RUnlock()

	if len(portInfo.Listeners) == 0 {
		return nil, false
	}

	// First, try to find an exact hostname match
	for i := range portInfo.Listeners {
		listener := &portInfo.Listeners[i]
		if listener.Hostname != nil && strings.EqualFold(*listener.Hostname, hostname) {
			matched := *listener
			return &matched, true
		}
	}

	// Then, try wildcard hostname matches and prefer the most specific suffix.
	var wildcardMatch *ListenerConfig
	longestPattern := -1
	for i := range portInfo.Listeners {
		listener := &portInfo.Listeners[i]
		if listener.Hostname != nil && wildcardHostnameMatch(*listener.Hostname, hostname) {
			if l := len(*listener.Hostname); l > longestPattern {
				wildcardMatch = listener
				longestPattern = l
			}
		}
	}
	if wildcardMatch != nil {
		matched := *wildcardMatch
		return &matched, true
	}

	// If no exact/wildcard match, try a listener without hostname restriction.
	for i := range portInfo.Listeners {
		listener := &portInfo.Listeners[i]
		if listener.Hostname == nil {
			matched := *listener
			return &matched, true
		}
	}

	// No match found
	return nil, false
}

func wildcardHostnameMatch(pattern, hostname string) bool {
	if !strings.HasPrefix(pattern, "*.") {
		return false
	}

	patternLower := strings.ToLower(pattern)
	hostnameLower := strings.ToLower(hostname)
	suffix := patternLower[1:] // ".example.com"
	if !strings.HasSuffix(hostnameLower, suffix) {
		return false
	}

	prefix := hostnameLower[:len(hostnameLower)-len(suffix)]
	// Gateway wildcard hostnames use suffix matching.
	return prefix != ""
}

// listenerConfigKey creates a unique key for a listener config for comparison
func (c *ListenerConfig) listenerConfigKey() string {
	hostnameStr := ""
	if c.Hostname != nil {
		hostnameStr = *c.Hostname
	}
	return fmt.Sprintf("%s:%s:%d:%s:%s", c.GatewayKey, c.ListenerName, c.Port, hostnameStr, c.Protocol)
}

// buildListenerConfigsFromGateway builds listener configs from a Gateway spec
func buildListenerConfigsFromGateway(gateway *gatewayv1.Gateway) []ListenerConfig {
	gatewayKey := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)
	var configs []ListenerConfig

	for _, listener := range gateway.Spec.Listeners {
		protocol := string(listener.Protocol)

		// Only support HTTP for now
		if protocol != string(gatewayv1.HTTPProtocolType) {
			klog.Errorf("Unsupported protocol %s for listener %s/%s, only HTTP is supported", protocol, gatewayKey, listener.Name)
			continue
		}

		var hostname *string
		if listener.Hostname != nil && *listener.Hostname != "" {
			hostnameStr := string(*listener.Hostname)
			hostname = &hostnameStr
		}

		config := ListenerConfig{
			GatewayKey:   gatewayKey,
			ListenerName: string(listener.Name),
			Port:         int32(listener.Port),
			Hostname:     hostname,
			Protocol:     protocol,
		}

		configs = append(configs, config)
	}

	return configs
}

// removeListenerFromPort removes a specific listener config from a port
// NOTE: Caller must hold lm.mu lock
func (lm *ListenerManager) removeListenerFromPort(port int32, configToRemove ListenerConfig) {
	portInfo, exists := lm.portListeners[port]
	if !exists {
		return
	}

	portInfo.mu.Lock()
	filtered := portInfo.Listeners[:0]
	for i := range portInfo.Listeners {
		existing := &portInfo.Listeners[i]
		if existing.GatewayKey != configToRemove.GatewayKey || existing.ListenerName != configToRemove.ListenerName {
			filtered = append(filtered, portInfo.Listeners[i])
		}
	}
	portInfo.Listeners = filtered
	portInfo.mu.Unlock()
}

// addListenerToPort adds a listener config to a port
// NOTE: Caller must hold lm.mu lock
func (lm *ListenerManager) addListenerToPort(port int32, config ListenerConfig, enableTLS bool, tlsCertFile, tlsKeyFile string) {
	portInfo, exists := lm.portListeners[port]
	if !exists {
		// New port: middleware order matches default server (access log wraps handler).
		listenerCtx, cancel := context.WithCancel(lm.ctx)

		server := startListener(listenerCtx, listenerConfig{
			addr:             ":" + strconv.Itoa(int(port)),
			enableTLS:        enableTLS,
			tlsCertFile:      tlsCertFile,
			tlsKeyFile:       tlsKeyFile,
			tlsMissingMsg:    fmt.Sprintf("TLS enabled but cert or key file not specified for port %d", port),
			gateway:          &listenerGatewayConfig{lm: lm, port: port},
			exposeMetrics:    lm.server.ExposeMetricsOnRouterPort,
			activeRequests:   lm.router.ActiveRequestCount,
			drainTimeout:     lm.server.drainTimeout,
			draining:         lm.server.draining.Load,
			listeners:        &lm.server.listeners,
			requests:         &lm.server.requests,
			startLog:         fmt.Sprintf("Starting Gateway listener server on port %d", port),
			shutdownStartLog: fmt.Sprintf("Shutting down Gateway listener server on port %d ...", port),
			shutdownDoneLog:  "",
			logShutdownErr: func(err error) {
				klog.Errorf("Gateway listener server on port %d shutdown failed: %v", port, err)
			},
			logListenErr: func(err error) {
				klog.Errorf("listen failed for port %d: %v", port, err)
			},
		})
		if server == nil {
			// The router is shutting down, so no new port is opened.
			cancel()
			return
		}

		portInfo = &PortListenerInfo{
			Server:    server,
			Listeners: []ListenerConfig{config},
		}
		lm.portListeners[port] = portInfo
		portInfo.ShutdownFunc = cancel
	} else {
		// Add listener to existing port
		portInfo.mu.Lock()
		portInfo.Listeners = append(portInfo.Listeners, config)
		portInfo.mu.Unlock()
		klog.V(4).Infof("Added listener %s/%s to existing port %d", config.GatewayKey, config.ListenerName, port)
	}
}

// StartListenersForGateway starts listeners for a Gateway, only processing delta changes
func (lm *ListenerManager) StartListenersForGateway(gateway *gatewayv1.Gateway) {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	gatewayKey := fmt.Sprintf("%s/%s", gateway.Namespace, gateway.Name)

	// Get old listener configs
	oldConfigs := lm.gatewayListeners[gatewayKey]

	newConfigs := buildListenerConfigsFromGateway(gateway)
	// Build maps for efficient comparison
	oldConfigMap := make(map[string]ListenerConfig)
	for _, config := range oldConfigs {
		key := config.listenerConfigKey()
		oldConfigMap[key] = config
	}
	newConfigMap := make(map[string]ListenerConfig)
	for _, config := range newConfigs {
		key := config.listenerConfigKey()
		newConfigMap[key] = config
	}

	// Find listeners to remove (in old but not in new)
	for key, config := range oldConfigMap {
		if _, exists := newConfigMap[key]; !exists {
			lm.removeListenerFromPort(config.Port, config)
			lm.checkAndClosePortIfEmpty(config.Port)
		}
	}

	// Find listeners to add (in new but not in old)
	for key, config := range newConfigMap {
		if _, exists := oldConfigMap[key]; !exists {
			// Check if this is the default port to determine TLS settings
			defaultPort, _ := strconv.Atoi(lm.server.Port)
			enableTLS := false
			tlsCertFile := ""
			tlsKeyFile := ""
			if int32(defaultPort) == config.Port {
				enableTLS = lm.server.EnableTLS
				tlsCertFile = lm.server.TLSCertFile
				tlsKeyFile = lm.server.TLSKeyFile
			}
			lm.addListenerToPort(config.Port, config, enableTLS, tlsCertFile, tlsKeyFile)
		}
	}

	// Update gateway listeners map
	lm.gatewayListeners[gatewayKey] = newConfigs
}

// StopListenersForGateway stops all listeners for a Gateway
// Only closes the port server if no listeners remain on that port
func (lm *ListenerManager) StopListenersForGateway(gatewayKey string) {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	_, exists := lm.gatewayListeners[gatewayKey]
	if !exists {
		return
	}
	delete(lm.gatewayListeners, gatewayKey)

	// Build map of ports that might need checking
	portsToCheck := make(map[int32]bool)

	// Remove listeners for this gateway from all ports
	portInfos := make(map[int32]*PortListenerInfo)
	for port, portInfo := range lm.portListeners {
		portInfos[port] = portInfo
	}

	for port, portInfo := range portInfos {
		portInfo.mu.Lock()
		originalCount := len(portInfo.Listeners)
		// Filter out listeners belonging to this gateway
		filtered := portInfo.Listeners[:0]
		for i := range portInfo.Listeners {
			if portInfo.Listeners[i].GatewayKey != gatewayKey {
				filtered = append(filtered, portInfo.Listeners[i])
			}
		}
		portInfo.Listeners = filtered
		newCount := len(portInfo.Listeners)
		portInfo.mu.Unlock()

		// If listeners were removed, mark port for checking
		if newCount < originalCount {
			portsToCheck[port] = true
		}
	}

	// Check if any ports need to be closed (no listeners remaining)
	for port := range portsToCheck {
		lm.checkAndClosePortIfEmpty(port)
	}
}

// checkAndClosePortIfEmpty checks if a port has no listeners and closes it if empty
// NOTE: Caller must hold lm.mu lock
func (lm *ListenerManager) checkAndClosePortIfEmpty(port int32) {
	portInfo, exists := lm.portListeners[port]
	if !exists {
		return
	}

	portInfo.mu.RLock()
	defer portInfo.mu.RUnlock()

	if len(portInfo.Listeners) == 0 {
		// No listeners left on this port, close the server
		delete(lm.portListeners, port)
		klog.Infof("No listeners remaining on port %d, shutting down server", port)
		portInfo.ShutdownFunc()
	}
}

func AccessLogMiddleware(gwRouter *router.Router) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Access log for "/v1/" only
		if !strings.HasPrefix(c.Request.URL.Path, "/v1/") {
			c.Next()
			return
		}

		// Calling Middleware
		gwRouter.AccessLog()(c)
	}
}

// AuthMiddleware authenticates every request that reaches it. In Gateway API
// mode the router serves any path (HTTPRoute rewrites, /models, ...), so
// exempting paths here would let requests bypass authentication.
func AuthMiddleware(gwRouter *router.Router) gin.HandlerFunc {
	return gwRouter.Auth()
}
