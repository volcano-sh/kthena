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
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/connectors"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
	routerpkg "github.com/volcano-sh/kthena/pkg/kthena-router/router"
)

// onFlightRedisKey is the hash the Redis on-flight counter writes to
// (datastore.redisOnFlightHashKey).
const onFlightRedisKey = "kthena:on-flight-requests"

// freeTCPPorts returns n distinct ports for the router's listeners, which bind
// ":<port>", and its debug server, which binds "localhost:<port>". The router
// binds them only later, so they come from below the default ephemeral port
// ranges of Linux (32768-60999) and macOS (49152-65535), where an outgoing
// connection does not take them in the meantime as it can with ports from
// ":0". Every probe stays open until all ports are chosen, so no port is
// returned twice.
func freeTCPPorts(t *testing.T, n int) []int {
	t.Helper()
	ports := make([]int, 0, n)
	for port := 20000 + rand.IntN(10000); len(ports) < n && port < 32768; port++ {
		if loopbackInUse(port) {
			continue
		}
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue // in use
		}
		defer l.Close()
		ports = append(ports, port)
	}
	require.Len(t, ports, n, "not enough free ports below the ephemeral port range")
	return ports
}

// loopbackInUse reports whether another socket already holds port on a
// loopback address. On macOS ":<port>" can still be bound in that case, but the
// test's requests to localhost would reach the other socket.
func loopbackInUse(port int) bool {
	for _, host := range []string{"127.0.0.1", "::1"} {
		if conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), time.Second); err == nil {
			conn.Close()
			return true
		}
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return true
	}
	l.Close()
	return false
}

// onFlightTotal sums the on-flight count of every pod in Redis.
func onFlightTotal(mr *miniredis.Miniredis) (int64, error) {
	if !mr.Exists(onFlightRedisKey) {
		return 0, nil
	}
	fields, err := mr.HKeys(onFlightRedisKey)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, field := range fields {
		n, err := strconv.ParseInt(mr.HGet(onFlightRedisKey, field), 10, 64)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func redisOnFlightTotal(t *testing.T, mr *miniredis.Miniredis) int64 {
	t.Helper()
	total, err := onFlightTotal(mr)
	require.NoError(t, err)
	return total
}

// streamingUpstream serves POST /v1/completions as an SSE stream of chunks
// events, interval apart, followed by [DONE]. Other requests (the store's
// /metrics and /v1/models polls) get an empty 200.
func streamingUpstream(t *testing.T, chunks int, interval time.Duration) *url.URL {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/completions" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Read the whole request, so that the server notices when the router
		// cancels it.
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 1; i <= chunks; i++ {
			fmt.Fprintf(w, "data: {\"id\":\"c\",\"object\":\"text_completion\",\"choices\":[{\"index\":0,\"text\":\"t%d\"}]}\n\n", i)
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(interval):
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	return u
}

// shutdownTestRouter is a Server.Run started with the file config source, one
// ModelServer pointing at upstream and the Redis on-flight counter.
type shutdownTestRouter struct {
	baseURL string
	redis   *miniredis.Miniredis
	cancel  context.CancelFunc
	// runReturned receives the Redis on-flight total read right after Run
	// returned, which is when main() exits.
	runReturned chan onFlightResult
}

type onFlightResult struct {
	total int64
	err   error
}

func startShutdownTestRouter(t *testing.T, drainTimeout string, shutdownDelay time.Duration, upstream *url.URL) *shutdownTestRouter {
	t.Helper()
	mr := miniredis.RunT(t)
	t.Setenv("REDIS_HOST", mr.Host())
	t.Setenv("REDIS_PORT", mr.Port())
	t.Setenv("DRAIN_TIMEOUT", drainTimeout)
	t.Setenv("SHUTDOWN_DELAY", shutdownDelay.String())

	dir := t.TempDir()
	resourceDir := filepath.Join(dir, "resources")
	require.NoError(t, os.MkdirAll(resourceDir, 0o755))
	manifests := fmt.Sprintf(`apiVersion: networking.serving.volcano.sh/v1alpha1
kind: ModelServer
metadata: {name: mock, namespace: default}
spec:
  endpoints: [{name: m0, address: 127.0.0.1, port: %s}]
  model: mock-model
  inferenceEngine: vLLM
---
apiVersion: networking.serving.volcano.sh/v1alpha1
kind: ModelRoute
metadata: {name: demo, namespace: default}
spec:
  modelName: demo
  rules: [{name: default, targetModels: [{modelServerName: mock}]}]
`, upstream.Port())
	require.NoError(t, os.WriteFile(filepath.Join(resourceDir, "demo.yaml"), []byte(manifests), 0o600))

	ports := freeTCPPorts(t, 3)
	port, metricsPort, debugPort := ports[0], ports[1], ports[2]
	s := NewServer(strconv.Itoa(port), false, "", "", false, false, debugPort, metricsPort, false, 0, 0)
	s.ConfigSource = ConfigSourceFile
	s.ConfigDir = resourceDir
	s.RouterConfigFile = writeRouterConfig(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	tr := &shutdownTestRouter{
		baseURL:     fmt.Sprintf("http://127.0.0.1:%d", port),
		redis:       mr,
		cancel:      cancel,
		runReturned: make(chan onFlightResult, 1),
	}
	go func() {
		s.Run(ctx)
		total, err := onFlightTotal(mr)
		tr.runReturned <- onFlightResult{total: total, err: err}
	}()
	t.Cleanup(cancel)

	require.Eventually(t, func() bool {
		resp, err := http.Get(tr.baseURL + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 15*time.Second, 50*time.Millisecond, "router never became ready")
	return tr
}

// writeRouterConfig writes a scheduler configuration that scores pods by
// their in-flight requests and returns its path.
func writeRouterConfig(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "routerConfiguration.yaml")
	require.NoError(t, os.WriteFile(path,
		[]byte("scheduler:\n  plugins:\n    Score:\n      enabled:\n        - name: least-request\n          weight: 1\n"), 0o600))
	return path
}

// startStream sends a streaming completion and returns once the first event
// arrived, so the request is in flight on the backend.
func (tr *shutdownTestRouter) startStream(t *testing.T) (*http.Response, *bufio.Reader) {
	t.Helper()
	resp, err := http.Post(tr.baseURL+"/v1/completions", "application/json",
		strings.NewReader(`{"model":"demo","prompt":"hi","stream":true}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	reader := bufio.NewReader(resp.Body)
	first := nextEvent(t, reader)
	require.True(t, strings.HasPrefix(first, "data: {"), "unexpected first event %q", first)
	require.Equal(t, int64(1), redisOnFlightTotal(t, tr.redis), "the stream should be counted in Redis")
	return resp, reader
}

// nextEvent reads the stream up to its next "data:" line and returns that line.
func nextEvent(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	for {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, "data: ") {
			return line
		}
	}
}

func (tr *shutdownTestRouter) waitForRun(t *testing.T, timeout time.Duration) int64 {
	t.Helper()
	select {
	case result := <-tr.runReturned:
		require.NoError(t, result.err)
		return result.total
	case <-time.After(timeout):
		t.Fatalf("Server.Run did not return within %v", timeout)
		return 0
	}
}

// goWait calls wait in a new goroutine and returns a channel that is closed
// once wait returns.
func goWait(wait func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait()
	}()
	return done
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestServerRunDrainsInFlightRequestsOnShutdown(t *testing.T) {
	const chunks = 5
	upstream := streamingUpstream(t, chunks, 200*time.Millisecond)
	tr := startShutdownTestRouter(t, "30s", 0, upstream)
	resp, reader := tr.startStream(t)
	defer resp.Body.Close()

	tr.cancel() // what main() does on SIGTERM
	onFlight := tr.waitForRun(t, 20*time.Second)
	require.Zero(t, onFlight, "Server.Run returned before the in-flight stream released its Redis on-flight count")

	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, chunks-1, strings.Count(string(body), "data: {"), "the client should receive every remaining chunk")
	require.Contains(t, string(body), "data: [DONE]")
}

func TestServerRunForceClosesRequestsAfterDrainTimeout(t *testing.T) {
	const drainTimeout = 300 * time.Millisecond
	// 50 chunks 100ms apart: the stream would last 5s, well past the drain timeout.
	upstream := streamingUpstream(t, 50, 100*time.Millisecond)
	tr := startShutdownTestRouter(t, drainTimeout.String(), 0, upstream)
	resp, reader := tr.startStream(t)
	defer resp.Body.Close()

	shutdownAt := time.Now()
	tr.cancel()
	onFlight := tr.waitForRun(t, 10*time.Second)
	elapsed := time.Since(shutdownAt)

	require.GreaterOrEqual(t, elapsed, drainTimeout, "Server.Run should wait for the drain timeout")
	require.Less(t, elapsed, drainTimeout+2*time.Second, "the handler should return right after the forced close, not when the stream would have ended")
	require.Zero(t, onFlight, "the Redis on-flight count must be released even when the request is force-closed")

	body, _ := io.ReadAll(reader)
	require.NotContains(t, string(body), "data: [DONE]", "the stream should be cut at the drain timeout")
}

func TestStartListenerPropagatesForcedDrainCause(t *testing.T) {
	port := freeTCPPorts(t, 1)[0]
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	ctx, cancel := context.WithCancel(context.Background())
	listeners := &drainGroup{}
	requests := &drainGroup{}

	handlerStarted := make(chan struct{})
	handlerResult := make(chan struct {
		err   error
		cause error
	}, 1)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(handlerStarted)
		<-r.Context().Done()

		handlerResult <- struct {
			err   error
			cause error
		}{
			err:   r.Context().Err(),
			cause: context.Cause(r.Context()),
		}
	})

	cfg := listenerConfig{
		addr:           addr,
		drainTimeout:   50 * time.Millisecond,
		listeners:      listeners,
		requests:       requests,
		logShutdownErr: func(error) {},
		logListenErr:   func(error) {},
	}

	startListenerWithHandler(ctx, cfg, handler)

	t.Cleanup(func() {
		cancel()
		listeners.closeAndWait()
		requests.closeAndWait()
	})

	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}, 5*time.Second, 10*time.Millisecond, "listener did not start")

	clientDone := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + addr)
		if resp != nil {
			resp.Body.Close()
		}
		clientDone <- err
	}()

	select {
	case <-handlerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("request handler did not start")
	}

	cancel()

	select {
	case result := <-handlerResult:
		require.ErrorIs(t, result.err, context.Canceled)
		require.ErrorIs(t, result.cause, routerpkg.ErrForcedDrain)
	case <-time.After(5 * time.Second):
		t.Fatal("request handler did not receive the forced-drain cancellation")
	}

	listeners.closeAndWait()
	requests.closeAndWait()

	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
		t.Fatal("client request did not finish after forced shutdown")
	}
}

// TestServerRunForceClosesPipelinedRequest checks that the forced close at the
// drain timeout also ends a request whose client has pipelined more bytes.
// net/http stops watching such a connection, so closing it does not cancel the
// request by itself.
func TestServerRunForceClosesPipelinedRequest(t *testing.T) {
	const drainTimeout = 300 * time.Millisecond
	// One chunk, then nothing for a minute: only cancelling the request ends it.
	upstream := streamingUpstream(t, 1, time.Minute)
	tr := startShutdownTestRouter(t, drainTimeout.String(), 0, upstream)
	conn, err := net.Dial("tcp", strings.TrimPrefix(tr.baseURL, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	body := `{"model":"demo","prompt":"hi","stream":true}`
	_, err = fmt.Fprintf(conn, "POST /v1/completions HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return redisOnFlightTotal(t, tr.redis) == 1 },
		5*time.Second, 10*time.Millisecond, "the request never reached the upstream")
	// The handler has read the body, so this byte starts a pipelined request.
	_, err = conn.Write([]byte("G"))
	require.NoError(t, err)

	tr.cancel()
	onFlight := tr.waitForRun(t, 10*time.Second)
	require.Zero(t, onFlight, "the Redis on-flight count must be released before Server.Run returns")
}

// TestServerRunAdmitsQueuedRequestsWhileDraining checks that a request still
// waiting for admission by the fairness or session-boost queue at shutdown is
// served once the in-flight request frees its slot.
func TestServerRunAdmitsQueuedRequestsWhileDraining(t *testing.T) {
	tests := []struct {
		name    string
		enabled *bool
		env     map[string]string
	}{
		{
			name:    "fairness scheduling",
			enabled: &routerpkg.EnableFairnessScheduling,
			env: map[string]string{
				"ENABLE_FAIRNESS_SCHEDULING": "true",
				"FAIRNESS_MAX_CONCURRENT":    "1",
				"FAIRNESS_QUEUE_TIMEOUT":     "10s",
			},
		},
		{
			name:    "session boost without a queue timeout",
			enabled: &routerpkg.EnableSessionBoost,
			env: map[string]string{
				"ENABLE_SESSION_BOOST":           "true",
				"SESSION_BOOST_INFLIGHT_PER_POD": "1",
				"SESSION_BOOST_TIMEOUT":          "0s",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The router reads its scheduling flags once at package init, and
			// Server.Run reads the env vars when it creates the store and the
			// router, so set both.
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			enabled := *tt.enabled
			*tt.enabled = true
			t.Cleanup(func() { *tt.enabled = enabled })

			upstream := streamingUpstream(t, 5, 200*time.Millisecond)
			tr := startShutdownTestRouter(t, "30s", 0, upstream)
			// The first stream holds the only slot, so the second request has to
			// wait in the queue until the stream ends.
			resp, _ := tr.startStream(t)
			defer resp.Body.Close()

			type response struct {
				status int
				body   string
				err    error
			}
			queued := make(chan response, 1)
			go func() {
				resp, err := http.Post(tr.baseURL+"/v1/completions", "application/json",
					strings.NewReader(`{"model":"demo","prompt":"hi","stream":true}`))
				if err != nil {
					queued <- response{err: err}
					return
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				queued <- response{status: resp.StatusCode, body: string(body), err: err}
			}()
			require.Eventually(t, func() bool {
				return metrics.DefaultMetrics.ActiveRequestsCount() == 2
			}, 5*time.Second, 10*time.Millisecond, "the second request never reached the router")

			tr.cancel()
			onFlight := tr.waitForRun(t, 20*time.Second)
			require.Zero(t, onFlight, "the Redis on-flight count must be released before Server.Run returns")

			select {
			case got := <-queued:
				require.NoError(t, got.err)
				require.Equal(t, http.StatusOK, got.status, "the queued request was not admitted during the drain: %s", got.body)
				require.Contains(t, got.body, "data: [DONE]")
			case <-time.After(5 * time.Second):
				t.Fatal("the queued request did not finish after Server.Run returned")
			}
		})
	}
}

// TestServerShutdownOrder checks that shutdown waits for the listeners to
// drain and then for the request handlers to return, and that requests are
// refused only once the listeners have stopped. It runs in a synctest bubble,
// so synctest.Wait returns once shutdown is blocked.
func TestServerShutdownOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s Server
		require.True(t, s.listeners.add()) // a listener that is still draining
		require.True(t, s.requests.add())  // the handler of a force-closed connection
		returned := goWait(s.shutdown)

		synctest.Wait()
		require.False(t, isClosed(returned), "shutdown returned while a listener was draining")
		require.True(t, s.requests.add(), "a request was refused while the listeners were draining")
		s.requests.done()

		s.listeners.done()
		synctest.Wait()
		require.False(t, isClosed(returned), "shutdown returned while a request handler was running")
		require.False(t, s.requests.add(), "a request that arrives once the listeners have stopped must not join the wait")

		s.requests.done()
		<-returned
	})
}

func TestGatewayListenerNotStartedWhileShuttingDown(t *testing.T) {
	s := &Server{Port: "8080"}
	s.listeners.closeAndWait()
	lm := NewListenerManager(context.Background(), &routerpkg.Router{}, nil, s)

	port := int32(freeTCPPorts(t, 1)[0])
	lm.StartListenersForGateway(&gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "late"},
		Spec: gatewayv1.GatewaySpec{
			Listeners: []gatewayv1.Listener{{Name: "http", Port: port, Protocol: gatewayv1.HTTPProtocolType}},
		},
	})

	require.NotContains(t, lm.portListeners, port, "a Gateway event during shutdown must not open a new port")
}

// slowModel is the model name for which blockingStore holds requests.
const slowModel = "slow"

// blockingStore holds HasModel calls for slowModel until release is closed, so
// a request stays in the router's handler for as long as a test needs.
type blockingStore struct {
	datastore.Store
	entered chan struct{}
	release chan struct{}
}

func (s *blockingStore) HasModel(name string) bool {
	if name == slowModel {
		s.entered <- struct{}{}
		<-s.release
	}
	return s.Store.HasModel(name)
}

// TestInferenceListenersJoinDrainGroups checks that the default listener and
// Gateway listeners close every connection and fail /readyz while draining,
// stay in Server.listeners until they have drained, keep each request they
// serve in Server.requests while its handler runs, and refuse requests once
// that group is closed.
func TestInferenceListenersJoinDrainGroups(t *testing.T) {
	tests := []struct {
		name    string
		gateway bool
		// servesReadyz is set for listeners on the router's own port.
		servesReadyz bool
	}{
		{name: "default listener", servesReadyz: true},
		{name: "Gateway listener", gateway: true},
		{name: "Gateway listener on the router port", gateway: true, servesReadyz: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ports := freeTCPPorts(t, 4)
			port, metricsPort, debugPort := ports[0], ports[1], ports[2]
			s := NewServer(strconv.Itoa(port), false, "", "", tt.gateway, false, debugPort, metricsPort, false, 0, 0)
			store := datastore.New()
			if tt.gateway {
				if !tt.servesReadyz {
					port = ports[3] // a Gateway listener serves /readyz only on the router's own port
				}
				require.NoError(t, store.AddOrUpdateGateway(&gatewayv1.Gateway{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gw"},
					Spec: gatewayv1.GatewaySpec{
						Listeners: []gatewayv1.Listener{{Name: "http", Port: gatewayv1.PortNumber(port), Protocol: gatewayv1.HTTPProtocolType}},
					},
				}))
			}
			s.store = store
			blocking := &blockingStore{Store: store, entered: make(chan struct{}, 1), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(blocking.release) })
			r := NewRouter(blocking, writeRouterConfig(t, t.TempDir()), common.NewTransportRegistry())

			ctx, cancel := context.WithCancel(context.Background())
			s.startRouter(ctx, r, store)
			t.Cleanup(func() {
				release()
				cancel()
				// The router's active-request count is shared by all tests, so
				// the handler must have returned before the next test starts.
				select {
				case <-goWait(s.shutdown):
				case <-time.After(10 * time.Second):
					t.Error("the router did not stop")
				}
			})

			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			require.Eventually(t, func() bool {
				conn, err := net.Dial("tcp", addr)
				if err != nil {
					return false
				}
				conn.Close()
				return true
			}, 5*time.Second, 10*time.Millisecond, "the listener never started")

			// The shutdown signal sets draining before the listener drains.
			s.draining.Store(true)
			path := "/v1/models"
			if tt.servesReadyz {
				path = "/readyz"
			}
			resp, err := http.Get("http://" + addr + path)
			require.NoError(t, err)
			resp.Body.Close()
			require.True(t, resp.Close, "responses while draining must close their connection")
			if tt.servesReadyz {
				require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "/readyz must fail while draining")
			}

			listenersDone := goWait(s.listeners.closeAndWait)
			require.Never(t, func() bool { return isClosed(listenersDone) }, 100*time.Millisecond, 10*time.Millisecond,
				"the listener is not tracked, so shutdown would not wait for it")

			slowDone := make(chan error, 1)
			go func() {
				resp, err := http.Post("http://"+addr+"/v1/completions", "application/json",
					strings.NewReader(`{"model":"`+slowModel+`","prompt":"hi"}`))
				if err == nil {
					resp.Body.Close()
				}
				slowDone <- err
			}()
			select {
			case <-blocking.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the request never reached the router's handler")
			}

			// The handler is held in HasModel, so a wait for the requests cannot finish.
			requestsDone := goWait(s.requests.closeAndWait)
			require.Never(t, func() bool { return isClosed(requestsDone) }, 100*time.Millisecond, 10*time.Millisecond,
				"the running request is not tracked, so shutdown would not wait for it")
			require.Eventually(t, func() bool {
				resp, err := http.Get("http://" + addr + "/v1/models")
				if err != nil {
					return false
				}
				resp.Body.Close()
				return resp.StatusCode == http.StatusServiceUnavailable
			}, 5*time.Second, 10*time.Millisecond, "a request that arrives once the group is closed must be refused")

			// On SIGTERM the listener starts to drain, but the running request
			// keeps its connection open.
			cancel()
			require.Never(t, func() bool { return isClosed(listenersDone) }, 100*time.Millisecond, 10*time.Millisecond,
				"the listener left the group before it had drained")

			release()
			select {
			case err := <-slowDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the request did not finish after its handler was released")
			}
			require.Eventually(t, func() bool { return isClosed(requestsDone) && isClosed(listenersDone) },
				5*time.Second, 10*time.Millisecond, "the waits did not finish once the request had returned and the listener had drained")
		})
	}
}

func TestParseShutdownDelay(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "unset", value: "", want: 0},
		{name: "duration", value: "5s", want: 5 * time.Second},
		{name: "zero", value: "0s", want: 0},
		{name: "negative", value: "-1s", want: 0},
		{name: "number without a unit", value: "5", want: 0},
		{name: "invalid", value: "soon", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SHUTDOWN_DELAY", tt.value)
			require.Equal(t, tt.want, parseShutdownDelay())
		})
	}
}

// TestServeDuringShutdownDelay checks that the serve context outlives the
// shutdown signal by exactly the shutdown delay, that draining starts with the
// signal, and that the delay is skipped before the router serves traffic.
func TestServeDuringShutdownDelay(t *testing.T) {
	tests := []struct {
		name     string
		serving  bool
		delay    time.Duration
		wantWait time.Duration
	}{
		{name: "serving with a delay", serving: true, delay: 10 * time.Second, wantWait: 10 * time.Second},
		{name: "serving without a delay", serving: true},
		{name: "not serving yet", delay: 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &Server{shutdownDelay: tt.delay}
				s.serving.Store(tt.serving)
				ctx, cancel := context.WithCancel(context.Background())
				serveCtx := s.serveDuringShutdownDelay(ctx)

				synctest.Wait()
				require.False(t, s.draining.Load(), "draining started before the shutdown signal")
				require.NoError(t, serveCtx.Err())

				start := time.Now()
				cancel()
				synctest.Wait()
				require.True(t, s.draining.Load(), "draining did not start with the shutdown signal")
				<-serveCtx.Done()
				require.Equal(t, tt.wantWait, time.Since(start))
			})
		})
	}
}

// TestCloseConnectionsWhileDraining checks that every response whose headers
// are written while the router is draining closes its connection, including a
// request that was already running when draining started and a response that
// copies a Connection header from its backend.
func TestCloseConnectionsWhileDraining(t *testing.T) {
	tests := []struct {
		name string
		// drainingAtStart is the draining state when the request arrives.
		drainingAtStart bool
		// handler writes the response. It gets the draining flag to start
		// draining while the request runs.
		handler   func(w http.ResponseWriter, draining *atomic.Bool)
		wantClose bool
	}{
		{
			name:    "not draining",
			handler: func(w http.ResponseWriter, _ *atomic.Bool) { w.WriteHeader(http.StatusOK) },
		},
		{
			name:            "draining",
			drainingAtStart: true,
			handler:         func(w http.ResponseWriter, _ *atomic.Bool) { w.WriteHeader(http.StatusOK) },
			wantClose:       true,
		},
		{
			name:            "draining with a Connection header from the backend",
			drainingAtStart: true,
			handler: func(w http.ResponseWriter, _ *atomic.Bool) {
				w.Header().Set("Connection", "keep-alive")
				w.WriteHeader(http.StatusOK)
			},
			wantClose: true,
		},
		{
			name: "draining starts while the request runs",
			handler: func(w http.ResponseWriter, draining *atomic.Bool) {
				draining.Store(true)
				w.WriteHeader(http.StatusOK)
			},
			wantClose: true,
		},
		{
			name: "draining starts before the first write",
			handler: func(w http.ResponseWriter, draining *atomic.Bool) {
				draining.Store(true)
				_, _ = w.Write([]byte("ok"))
			},
			wantClose: true,
		},
		{
			name: "draining starts before the first flush",
			handler: func(w http.ResponseWriter, draining *atomic.Bool) {
				draining.Store(true)
				w.(http.Flusher).Flush()
			},
			wantClose: true,
		},
		{
			name: "draining starts after the headers were written",
			handler: func(w http.ResponseWriter, draining *atomic.Bool) {
				w.WriteHeader(http.StatusOK)
				draining.Store(true)
				_, _ = w.Write([]byte("ok"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var draining atomic.Bool
			draining.Store(tt.drainingAtStart)
			handler := closeConnectionsWhile(draining.Load, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tt.handler(w, &draining)
			}))

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			// Result holds the headers as they were when they were written.
			got := rec.Result().Header.Get("Connection")
			if tt.wantClose {
				require.Equal(t, "close", got)
			} else {
				require.NotEqual(t, "close", got)
			}
		})
	}
}

// TestCloseConnectionsWhileDrainingKeepsWriterControls checks that handlers
// behind the draining wrapper still reach the connection: batch uploads set
// read deadlines through http.ResponseController, and gin forwards Hijack.
func TestCloseConnectionsWhileDrainingKeepsWriterControls(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/deadline", func(c *gin.Context) {
		if err := http.NewResponseController(c.Writer).SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			c.String(http.StatusInternalServerError, "SetReadDeadline: %v", err)
			return
		}
		c.String(http.StatusOK, "ok")
	})
	engine.GET("/hijack", func(c *gin.Context) {
		conn, buf, err := c.Writer.Hijack()
		if err != nil {
			c.String(http.StatusInternalServerError, "Hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 8\r\nConnection: close\r\n\r\nhijacked")
		_ = buf.Flush()
	})
	server := httptest.NewServer(closeConnectionsWhile(func() bool { return false }, engine))
	t.Cleanup(server.Close)

	tests := []struct {
		name, path, want string
	}{
		{name: "read deadline through ResponseController", path: "/deadline", want: "ok"},
		{name: "hijack through gin", path: "/hijack", want: "hijacked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := http.Get(server.URL + tt.path)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
			require.Equal(t, tt.want, string(body))
		})
	}
}

// TestDrainingClosesPDConnections checks that a draining router closes the
// connection of a prefill-decode response, which copies the decode backend's
// headers, for both plain and streamed responses.
func TestDrainingClosesPDConnections(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const completion = `{"id":"x","object":"text_completion","choices":[{"index":0,"text":"y","finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	tests := []struct {
		name        string
		backendConn string // the Connection header the decode backend sends
		stream      bool
	}{
		{name: "no Connection header from the backend"},
		{name: "Connection keep-alive from the backend", backendConn: "keep-alive"},
		{name: "streamed, Connection keep-alive from the backend", backendConn: "keep-alive", stream: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefill := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, completion)
			}))
			t.Cleanup(prefill.Close)
			decode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.backendConn != "" {
					w.Header().Set("Connection", tt.backendConn)
				}
				if tt.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+completion+"\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, completion)
			}))
			t.Cleanup(decode.Close)

			engine := gin.New()
			engine.POST("/v1/completions", func(c *gin.Context) {
				body := map[string]interface{}{"model": "m", "prompt": "hi", "max_tokens": 1, "stream": tt.stream}
				if _, err := connectors.NewHTTPConnector().Proxy(c, body,
					strings.TrimPrefix(prefill.URL, "http://"), strings.TrimPrefix(decode.URL, "http://"), 5*time.Second, nil); err != nil {
					c.String(http.StatusBadGateway, err.Error())
				}
			})
			router := httptest.NewServer(closeConnectionsWhile(func() bool { return true }, engine))
			t.Cleanup(router.Close)

			client := &http.Client{Transport: &http.Transport{}}
			t.Cleanup(client.CloseIdleConnections)
			post := func() (closed, reused bool) {
				t.Helper()
				trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
				req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
					http.MethodPost, router.URL+"/v1/completions", strings.NewReader(`{"model":"m","prompt":"hi"}`))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
				return resp.Close, reused
			}

			closed, _ := post()
			require.True(t, closed, "a response while draining must close its connection")
			_, reused := post()
			require.False(t, reused, "the client reused a connection the router asked it to close")
		})
	}
}

// TestDrainingRetiresHTTP2Connections checks that over HTTP/2 a response
// written while draining makes the server send GOAWAY: a stream already open
// on the connection still completes, and then the connection is closed, so
// the client's next request needs a new one.
func TestDrainingRetiresHTTP2Connections(t *testing.T) {
	var draining atomic.Bool
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "done")
	})
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewUnstartedServer(closeConnectionsWhile(draining.Load, mux))
	srv.EnableHTTP2 = true
	// After a GOAWAY the server closes the connection once its last stream
	// is done. Waiting for that close does not depend on when the client
	// reads the GOAWAY.
	connClosed := make(chan struct{})
	markClosed := sync.OnceFunc(func() { close(connClosed) })
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			markClosed()
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	// Runs before srv.Close, which waits for the stream handler to return.
	releaseStream := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseStream)
	client := srv.Client()
	t.Cleanup(client.CloseIdleConnections)

	get := func(path string) (*http.Response, net.Conn) {
		t.Helper()
		var conn net.Conn
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { conn = info.Conn }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
			http.MethodGet, srv.URL+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return resp, conn
	}
	readBody := func(resp *http.Response) string {
		t.Helper()
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return string(body)
	}

	// The stream's headers go out before the drain starts.
	stream, streamConn := get("/stream")
	require.Equal(t, 2, stream.ProtoMajor, "the test needs HTTP/2")

	draining.Store(true)
	resp, conn := get("/ok")
	require.Equal(t, "ok", readBody(resp))
	require.True(t, conn == streamConn, "the first request while draining should share the stream's connection")

	releaseStream()
	require.Equal(t, "done", readBody(stream), "the open stream must complete")

	select {
	case <-connClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("the router kept the HTTP/2 connection open after draining started")
	}
}

// TestServerRunServesDuringShutdownDelay checks the router through Server.Run:
// during the shutdown delay it fails /readyz but still serves new connections
// and kept-alive ones, and asks the client to close them. Once the delay has
// passed it stops accepting connections.
func TestServerRunServesDuringShutdownDelay(t *testing.T) {
	// Wide enough for the /readyz poll and two completions on a slow runner.
	const delay = 5 * time.Second
	upstream := streamingUpstream(t, 1, 10*time.Millisecond)
	tr := startShutdownTestRouter(t, "30s", delay, upstream)

	// A client that keeps its connection open between requests, as SDKs do.
	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	// complete reports whether the response closed its connection and whether
	// the request reused a kept-alive connection.
	complete := func() (closed, reused bool) {
		t.Helper()
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
			http.MethodPost, tr.baseURL+"/v1/completions", strings.NewReader(`{"model":"demo","prompt":"hi","stream":true}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", body)
		return resp.Close, reused
	}
	closed, _ := complete()
	require.False(t, closed, "the connection must stay open before shutdown")

	shutdownAt := time.Now()
	tr.cancel()
	require.Eventually(t, func() bool {
		resp, err := http.Get(tr.baseURL + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusServiceUnavailable
	}, delay/2, 10*time.Millisecond, "/readyz should fail as soon as the shutdown signal arrives")

	// The kept-alive connection from before the signal is still served, and
	// the response asks the client to open a new connection next time.
	closed, reused := complete()
	require.True(t, reused, "the request did not reuse the kept-alive connection")
	require.True(t, closed, "responses during the shutdown delay must close their connection")
	// So is a new connection.
	closed, reused = complete()
	require.False(t, reused, "the client reused a connection the router asked it to close")
	require.True(t, closed, "responses during the shutdown delay must close their connection")

	onFlight := tr.waitForRun(t, 20*time.Second)
	require.GreaterOrEqual(t, time.Since(shutdownAt), delay, "Server.Run returned before the shutdown delay had passed")
	require.Zero(t, onFlight)

	_, err := http.Get(tr.baseURL + "/readyz")
	require.Error(t, err, "the router should stop accepting connections after the shutdown delay")
}
