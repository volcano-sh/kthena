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
	"path/filepath"
	"strconv"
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
	args := os.Args
	for i, arg := range args {
		if arg == "--port" && i+1 < len(args) {
			port, _ = strconv.Atoi(args[i+1])
		}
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
		RendererMaxRestarts:    -1,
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

func TestRendererManagerStartupRestartLimit(t *testing.T) {
	// A renderer that always fails to start keeps being retried unless
	// RendererMaxRestarts caps it.
	tests := []struct {
		name         string
		maxRestarts  int
		wantRestarts int
	}{
		{name: "no limit keeps retrying", maxRestarts: -1, wantRestarts: 5},
		{name: "limit stops retries", maxRestarts: 2, wantRestarts: 2},
		{name: "zero disables restarts", maxRestarts: 0, wantRestarts: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t, 18350, map[string]string{"served": "some/source"})
			cfg.RendererCommand = []string{filepath.Join(t.TempDir(), "no-such-renderer")}
			cfg.RendererMaxRestarts = tt.maxRestarts
			m := NewRendererManager(cfg)
			defer m.shutdown()

			m.SetModels(map[string]struct{}{"served": {}})
			waitForStatus(t, m, "served", StatusFailed)

			for i := 0; i < 5; i++ {
				m.restartCrashed()
				waitForStatus(t, m, "served", StatusFailed)
			}
			infos := m.Snapshot()
			require.Len(t, infos, 1)
			assert.Equal(t, tt.wantRestarts, infos[0].Restarts)
			if tt.maxRestarts >= 0 {
				assert.Contains(t, infos[0].LastError, "restart limit reached")
			} else {
				assert.NotContains(t, infos[0].LastError, "restart limit reached")
			}
		})
	}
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

// backoffState returns a renderer's consecutive failures and how long after
// its last exit it may be restarted.
func backoffState(t *testing.T, m *RendererManager, model string) (int, time.Duration) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.renderers[model]
	require.NotNil(t, r, "no renderer for model %s", model)
	return r.failures, r.retryAt.Sub(r.exitedAt)
}

func TestRendererManagerBackoffResetsAfterStableRun(t *testing.T) {
	// A renderer that failed, then recovered and served for a while, starts
	// over from the base delay the next time it dies.
	cfg := testConfig(t, 18370, map[string]string{"served": "some/source"})
	marker := filepath.Join(t.TempDir(), "started-once")
	cfg.RendererCommand = []string{"sh", "-c", fmt.Sprintf(
		`if [ ! -f %q ]; then touch %q; exit 1; fi; exec %q -test.run=TestHelperRenderer -- "$@"`,
		marker, marker, os.Args[0]), "renderer"}
	cfg.RendererStableWindow = 200 * time.Millisecond
	cfg.RendererBackoffBase = 100 * time.Millisecond
	cfg.RendererBackoffMax = time.Minute
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusFailed)
	// The monitor loop is not running in this test, so drive retries here.
	require.Eventually(t, func() bool {
		m.restartCrashed()
		_, ok := m.EndpointFor("served")
		return ok
	}, 20*time.Second, 100*time.Millisecond, "renderer did not recover after startup failure")

	time.Sleep(2 * cfg.RendererStableWindow)
	crashRenderer(t, m, "served")
	m.restartCrashed()

	failures, delay := backoffState(t, m, "served")
	assert.Equal(t, 1, failures)
	assert.Equal(t, cfg.RendererBackoffBase, delay)
}

func TestRendererManagerBackoffGrowsWhileFlapping(t *testing.T) {
	// A renderer that becomes ready and dies straight away is still crash
	// looping: the crash is recorded without relaunching it, and each crash
	// waits twice as long as the one before.
	cfg := testConfig(t, 18380, map[string]string{"served": "some/source"})
	// Well above the time each flap spends ready (the status poll notices
	// within ~100ms).
	cfg.RendererStableWindow = 2 * time.Second
	cfg.RendererBackoffBase = 500 * time.Millisecond
	cfg.RendererBackoffMax = time.Minute
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusReady)

	for i := 1; i <= 3; i++ {
		if i > 1 {
			// The monitor loop is not running in this test, so drive retries here.
			require.Eventually(t, func() bool {
				m.restartCrashed()
				_, ok := m.EndpointFor("served")
				return ok
			}, 20*time.Second, 100*time.Millisecond, "renderer did not recover from crash %d", i-1)
		}
		crashRenderer(t, m, "served")
		m.restartCrashed()

		infos := m.Snapshot()
		require.Len(t, infos, 1)
		assert.Equal(t, string(StatusFailed), infos[0].Status, "crash %d was relaunched before its backoff", i)
		assert.Equal(t, i-1, infos[0].Restarts)
		failures, delay := backoffState(t, m, "served")
		assert.Equal(t, i, failures)
		assert.Equal(t, time.Duration(1<<(i-1))*cfg.RendererBackoffBase, delay)
	}
}

func TestRendererManagerBackoffStartsAtFailure(t *testing.T) {
	// A renderer that takes longer than the backoff to fail still waits the
	// full backoff after failing instead of being relaunched straight away.
	cfg := testConfig(t, 18450, map[string]string{"served": "some/source"})
	cfg.RendererCommand = []string{"sh", "-c", "sleep 2; exit 1"}
	cfg.RendererBackoffBase = time.Second
	cfg.RendererBackoffMax = time.Minute
	m := NewRendererManager(cfg)
	defer m.shutdown()

	m.SetModels(map[string]struct{}{"served": {}})
	waitForStatus(t, m, "served", StatusFailed)

	m.restartCrashed()
	infos := m.Snapshot()
	require.Len(t, infos, 1)
	assert.Equal(t, 0, infos[0].Restarts, "relaunched before the backoff elapsed")

	require.Eventually(t, func() bool {
		m.restartCrashed()
		infos := m.Snapshot()
		return len(infos) == 1 && infos[0].Restarts == 1
	}, 20*time.Second, 100*time.Millisecond, "renderer was not relaunched after the backoff")
}

func TestRendererBackoffDelay(t *testing.T) {
	cfg := Config{RendererBackoffBase: 10 * time.Second, RendererBackoffMax: 300 * time.Second}
	tests := []struct {
		failures int
		want     time.Duration
	}{
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{4, 80 * time.Second},
		{5, 160 * time.Second},
		{6, 300 * time.Second},
		{7, 300 * time.Second},
		{1000, 300 * time.Second},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, rendererBackoffDelay(cfg, tt.failures), "failure %d", tt.failures)
	}

	// A max below the base caps the first delay too.
	cfg.RendererBackoffMax = 5 * time.Second
	assert.Equal(t, 5*time.Second, rendererBackoffDelay(cfg, 1))
}

func TestAllocatePortSkipsFrontendPort(t *testing.T) {
	m := NewRendererManager(Config{Port: 8200, RendererBasePort: 8200})
	first := m.allocatePortLocked()
	assert.Equal(t, 8201, first, "renderer must not reuse the frontend port")

	m.renderers["a"] = &renderer{model: "a", port: first}
	assert.Equal(t, 8202, m.allocatePortLocked())
}
