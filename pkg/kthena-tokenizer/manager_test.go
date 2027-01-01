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

package tokenizer

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHelperRenderer is not a real test: it is re-executed as a fake
// `vllm launch render` subprocess that serves /health on the requested port.
func TestHelperRenderer(t *testing.T) {
	if os.Getenv("GO_TEST_HELPER_RENDERER") != "1" {
		return
	}
	port := 0
	model := ""
	args := os.Args
	for i, arg := range args[:len(args)-1] {
		switch arg {
		case "--port":
			port, _ = strconv.Atoi(args[i+1])
		case "--served-model-name":
			model = args[i+1]
		}
	}
	if model != "" && model == os.Getenv("GO_TEST_DRAINING_RENDERER") {
		// Keep serving until the test ends the graceful shutdown.
		signal.Ignore(syscall.SIGTERM)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{
		Addr:              net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		Handler:           mux,
		ReadHeaderTimeout: time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func testConfig(t *testing.T, basePort int, models map[string]string) Config {
	t.Setenv("GO_TEST_HELPER_RENDERER", "1")
	return Config{
		ModelTokenizers:        models,
		MaxTokenizers:          8,
		RendererBasePort:       basePort,
		RendererCommand:        []string{os.Args[0], "-test.run=TestHelperRenderer", "--"},
		RendererStartupTimeout: 30 * time.Second,
		RendererMaxRestarts:    3,
		RendererStableWindow:   time.Second,
		ProxyTimeout:           5 * time.Second,
	}
}

func waitForStatus(t *testing.T, m *RendererManager, model string, status RendererStatus) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, info := range m.Snapshot() {
			if info.Model == model && info.Status == string(status) {
				return true
			}
		}
		return false
	}, 20*time.Second, 100*time.Millisecond, "model %s did not reach status %s", model, status)
}

func TestRendererManagerLifecycle(t *testing.T) {
	m := NewRendererManager(testConfig(t, 18300, map[string]string{"served": "some/source"}))
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusReady)

	endpoint, ok := m.EndpointFor("served")
	require.True(t, ok)
	assert.Equal(t, "http://127.0.0.1:18300", endpoint)

	// Removing the model stops and forgets its renderer.
	m.SetModels(map[string]struct{}{})
	_, ok = m.EndpointFor("served")
	assert.False(t, ok)
	assert.Empty(t, m.Snapshot())
}

func TestRendererManagerReservesPortUntilRendererExits(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	basePort := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	cfg := testConfig(t, basePort, map[string]string{"a": "src/a", "b": "src/b", "c": "src/c"})
	cfg.MaxTokenizers = 1
	t.Setenv("GO_TEST_DRAINING_RENDERER", "a")
	m := NewRendererManager(cfg)
	t.Cleanup(m.shutdown)

	captureProcess := func(model string) (*os.Process, <-chan struct{}) {
		t.Helper()
		m.mu.Lock()
		r := m.renderers[model]
		process, done := r.cmd.Process, r.done
		m.mu.Unlock()
		t.Cleanup(func() {
			_ = process.Kill()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Errorf("renderer %s did not exit during cleanup", model)
			}
		})
		return process, done
	}

	m.SetModels(map[string]struct{}{"a": {}})
	waitForStatus(t, m, "a", StatusReady)
	process, done := captureProcess("a")

	m.SetModels(map[string]struct{}{"b": {}})
	infos := m.Snapshot()
	require.Len(t, infos, 1)
	require.Equal(t, "b", infos[0].Model)
	require.NotEqual(t, cfg.RendererBasePort, infos[0].Port, "renderer a is still listening")
	waitForStatus(t, m, "b", StatusReady)
	captureProcess("b")
	select {
	case <-done:
		t.Fatal("renderer a exited before its replacement was ready")
	default:
	}

	require.NoError(t, process.Kill())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("renderer a did not exit after kill")
	}

	m.SetModels(map[string]struct{}{"c": {}})
	waitForStatus(t, m, "c", StatusReady)
	captureProcess("c")
	infos = m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, cfg.RendererBasePort, infos[0].Port)
}

func TestRendererManagerSkipsUnmappedModels(t *testing.T) {
	m := NewRendererManager(testConfig(t, 18310, map[string]string{"served": "some/source"}))
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}, "unmapped": {}})
	waitForStatus(t, m, "served", StatusReady)

	assert.Len(t, m.Snapshot(), 1)
	_, ok := m.EndpointFor("unmapped")
	assert.False(t, ok)
}

func TestRendererManagerRespectsCap(t *testing.T) {
	cfg := testConfig(t, 18320, map[string]string{"a": "src/a", "b": "src/b"})
	cfg.MaxTokenizers = 1
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"a": {}, "b": {}})
	assert.Len(t, m.Snapshot(), 1)
}

func TestRendererManagerNotReadyWhileLoading(t *testing.T) {
	// A command that never serves /health stays loading and is not routable.
	cfg := testConfig(t, 18330, map[string]string{"served": "some/source"})
	cfg.RendererCommand = []string{"sleep", "60"}
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	_, ok := m.EndpointFor("served")
	assert.False(t, ok)
	infos := m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, string(StatusLoading), infos[0].Status)
}

func TestRendererManagerRestartsStartupFailures(t *testing.T) {
	// A renderer that crashes on its first start is retried and recovers.
	cfg := testConfig(t, 18340, map[string]string{"served": "some/source"})
	marker := filepath.Join(t.TempDir(), "started-once")
	// Run via `sh -c` (rather than a script file) to avoid ETXTBSY races on
	// freshly written executables: fail the first start, then serve health.
	cfg.RendererCommand = []string{"sh", "-c", fmt.Sprintf(
		`if [ ! -f %q ]; then touch %q; exit 1; fi; exec %q -test.run=TestHelperRenderer -- "$@"`,
		marker, marker, os.Args[0]), "renderer"}
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusFailed)

	// The monitor loop is not running in this test, so drive retries here
	// until the renderer recovers.
	require.Eventually(t, func() bool {
		m.restartCrashed()
		_, ok := m.EndpointFor("served")
		return ok
	}, 20*time.Second, 100*time.Millisecond, "renderer did not recover after startup failure")
	infos := m.Snapshot()
	require.Len(t, infos, 1)
	assert.GreaterOrEqual(t, infos[0].Restarts, 1)
}

func TestRendererManagerStartupRestartBudget(t *testing.T) {
	// A renderer that always fails to start stops being retried once the
	// restart budget is exhausted.
	cfg := testConfig(t, 18350, map[string]string{"served": "some/source"})
	cfg.RendererCommand = []string{filepath.Join(t.TempDir(), "no-such-renderer")}
	cfg.RendererMaxRestarts = 2
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusFailed)

	for i := 0; i < 4; i++ {
		m.restartCrashed()
		waitForStatus(t, m, "served", StatusFailed)
	}
	infos := m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, 2, infos[0].Restarts)
}

func TestRendererManagerUnloadsRendererThatNeverStarted(t *testing.T) {
	// Removing a model whose renderer failed to spawn must not panic: the
	// renderer has no process, so there is nothing to cancel.
	cfg := testConfig(t, 18360, map[string]string{"served": "some/source"})
	cfg.RendererCommand = []string{filepath.Join(t.TempDir(), "no-such-renderer")}
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusFailed)

	require.NotPanics(t, func() {
		m.SetModels(map[string]struct{}{})
	})
	assert.Empty(t, m.Snapshot())
	m.mu.Lock()
	nextPort := m.allocatePortLocked()
	m.mu.Unlock()
	assert.Equal(t, cfg.RendererBasePort, nextPort, "a failed spawn must release its port")
}

// crashRenderer kills a renderer's subprocess and waits for the manager to
// observe the exit.
func crashRenderer(t *testing.T, m *RendererManager, model string) {
	t.Helper()
	m.mu.Lock()
	r := m.renderers[model]
	require.NotNil(t, r, "no renderer for model %s", model)
	cmd, done := r.cmd, r.done
	m.mu.Unlock()
	require.NotNil(t, cmd, "renderer for model %s never spawned", model)
	require.NoError(t, cmd.Process.Kill())
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("renderer for model %s did not exit after kill", model)
	}
}

func TestRendererManagerRestartBudgetResetsAfterStableRun(t *testing.T) {
	// A renderer that crashes, recovers and serves for a while must still be
	// restarted the next time it dies.
	cfg := testConfig(t, 18370, map[string]string{"served": "some/source"})
	cfg.RendererMaxRestarts = 1
	cfg.RendererStableWindow = 200 * time.Millisecond
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusReady)

	for i := 1; i <= 2; i++ {
		time.Sleep(2 * cfg.RendererStableWindow)
		crashRenderer(t, m, "served")
		// The monitor loop is not running in this test, so drive retries here.
		require.Eventually(t, func() bool {
			m.restartCrashed()
			_, ok := m.EndpointFor("served")
			return ok
		}, 20*time.Second, 100*time.Millisecond, "renderer did not recover from crash %d", i)
	}

	infos := m.Snapshot()
	require.Len(t, infos, 1)
	// Restarts is the lifetime total, not the budget.
	assert.Equal(t, 2, infos[0].Restarts)
}

func TestRendererManagerRestartBudgetIsNotRestoredByFlapping(t *testing.T) {
	// A renderer that becomes ready and dies straight away is still crash
	// looping, so it must stop being restarted once the budget is spent.
	cfg := testConfig(t, 18380, map[string]string{"served": "some/source"})
	cfg.RendererMaxRestarts = 2
	// Short enough that the test can wait past it, well above the time each
	// flap spends ready (the status poll notices within ~100ms).
	cfg.RendererStableWindow = 2 * time.Second
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusReady)

	for i := 1; i <= cfg.RendererMaxRestarts; i++ {
		crashRenderer(t, m, "served")
		require.Eventually(t, func() bool {
			m.restartCrashed()
			_, ok := m.EndpointFor("served")
			return ok
		}, 20*time.Second, 100*time.Millisecond, "renderer did not recover from crash %d", i)
	}

	crashRenderer(t, m, "served")
	require.Eventually(t, func() bool {
		m.restartCrashed()
		for _, info := range m.Snapshot() {
			if info.Model == "served" {
				return info.Status == string(StatusFailed)
			}
		}
		return false
	}, 20*time.Second, 100*time.Millisecond, "renderer kept restarting past its budget")

	infos := m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, "restart budget exhausted", infos[0].LastError)
	assert.Equal(t, cfg.RendererMaxRestarts, infos[0].Restarts)

	// The budget is restored by a stable run, not by lying dead for the
	// window. Nothing is running now, so later ticks must leave it failed.
	time.Sleep(2 * cfg.RendererStableWindow)
	m.restartCrashed()
	infos = m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, string(StatusFailed), infos[0].Status,
		"an exhausted renderer was relaunched after the window passed with it dead")
	assert.Equal(t, cfg.RendererMaxRestarts, infos[0].Restarts)
}

func TestAllocatePortSkipsFrontendPort(t *testing.T) {
	m := NewRendererManager(Config{Port: 8200, RendererBasePort: 8200})
	first := m.allocatePortLocked()
	assert.Equal(t, 8201, first, "renderer must not reuse the frontend port")

	m.renderers["a"] = &renderer{model: "a", port: first}
	assert.Equal(t, 8202, m.allocatePortLocked())
}
