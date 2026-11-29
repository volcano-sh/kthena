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
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	"k8s.io/klog/v2"
)

const (
	healthPollInterval = 2 * time.Second
	monitorInterval    = 5 * time.Second
	// stopGracePeriod is how long a renderer gets to exit after SIGTERM
	// before it is killed.
	stopGracePeriod = 10 * time.Second
)

// RendererStatus is the lifecycle state of one renderer subprocess.
type RendererStatus string

const (
	StatusLoading RendererStatus = "loading"
	StatusReady   RendererStatus = "ready"
	StatusFailed  RendererStatus = "failed"
)

// RendererInfo is the /models view of a renderer.
type RendererInfo struct {
	Model     string `json:"model"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	Port      int    `json:"port"`
	Restarts  int    `json:"restarts"`
	LastError string `json:"lastError"`
}

// renderer tracks one `vllm launch render` subprocess serving one model.
type renderer struct {
	model    string
	source   string
	port     int
	status   RendererStatus
	restarts int
	lastErr  string
	// budgetUsed counts restarts since the budget was last restored; restarts
	// stays the lifetime total reported by /models.
	budgetUsed int
	// readyAt is when the current subprocess became ready and exitedAt is when
	// it was seen to exit; both zero otherwise. Their difference is how long
	// the renderer actually ran, which is what restores the budget. Time since
	// readyAt would not do: it keeps growing while the process is dead.
	readyAt  time.Time
	exitedAt time.Time

	// nextRetryAfter is the earliest time restartCrashed may relaunch this
	// renderer. Zero means "retry immediately". It is set when the renderer
	// is observed to fail (in setFailed) and cleared on a successful ready
	// transition.
	nextRetryAfter time.Time
	// consecutiveFailures counts how many times this renderer has failed since
	// it last became ready. It drives the exponential backoff exponent and is
	// reset to zero on each successful StatusReady transition. Unlike budgetUsed
	// it is not capped by RendererMaxRestarts.
	consecutiveFailures int

	cmd    *exec.Cmd
	cancel context.CancelFunc
	// done is closed when the current subprocess exits.
	done chan struct{}
}

func (r *renderer) endpoint() string {
	return "http://127.0.0.1:" + strconv.Itoa(r.port)
}

// RendererManager reconciles desired models against running renderer
// subprocesses: it launches one `vllm launch render` per served model with a
// configured tokenizer source, waits for it to become healthy, and restarts
// crashed renderers within a bounded budget.
type RendererManager struct {
	config Config
	client *http.Client

	mu        sync.Mutex
	renderers map[string]*renderer
	closed    bool
}

func NewRendererManager(config Config) *RendererManager {
	return &RendererManager{
		config:    config,
		client:    &http.Client{Timeout: 5 * time.Second},
		renderers: make(map[string]*renderer),
	}
}

// Start runs the monitor loop until ctx is cancelled, then stops all
// renderers.
func (m *RendererManager) Start(ctx context.Context) {
	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			m.shutdown()
			return
		case <-ticker.C:
			m.restartCrashed()
		}
	}
}

// SetModels reconciles the set of served model names the service should hold
// tokenizers for (called by the ModelServer watcher).
func (m *RendererManager) SetModels(models map[string]struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}

	// Stop renderers whose model is no longer desired.
	for model, r := range m.renderers {
		if _, ok := models[model]; !ok {
			klog.Infof("Unloading tokenizer for model %s", model)
			// cancel is unset when the renderer never spawned.
			if r.cancel != nil {
				r.cancel()
			}
			delete(m.renderers, model)
		}
	}

	// Start renderers for newly desired models with a configured source.
	desired := make([]string, 0, len(models))
	for model := range models {
		desired = append(desired, model)
	}
	sort.Strings(desired)
	for _, model := range desired {
		if _, ok := m.renderers[model]; ok {
			continue
		}
		source, ok := m.config.ModelTokenizers[model]
		if !ok {
			klog.Warningf("No tokenizer source configured for served model %s "+
				"(set MODEL_TOKENIZERS); the router will fall back to engine-side "+
				"tokenization for it", model)
			continue
		}
		if len(m.renderers) >= m.config.MaxTokenizers {
			klog.Warningf("Max tokenizers (%d) reached, not loading model %s",
				m.config.MaxTokenizers, model)
			continue
		}
		r := &renderer{
			model:  model,
			source: source,
			port:   m.allocatePortLocked(),
			status: StatusLoading,
		}
		m.renderers[model] = r
		go m.launch(r)
	}
}

// EndpointFor returns the local endpoint of the ready renderer for a model.
func (m *RendererManager) EndpointFor(model string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.renderers[model]
	if !ok || r.status != StatusReady {
		return "", false
	}
	return r.endpoint(), true
}

// Snapshot returns the state of all renderers for the /models endpoint.
func (m *RendererManager) Snapshot() []RendererInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	infos := make([]RendererInfo, 0, len(m.renderers))
	for _, r := range m.renderers {
		infos = append(infos, RendererInfo{
			Model:     r.model,
			Source:    r.source,
			Status:    string(r.status),
			Port:      r.port,
			Restarts:  r.restarts,
			LastError: r.lastErr,
		})
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Model < infos[j].Model })
	return infos
}

func (m *RendererManager) shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for _, r := range m.renderers {
		if r.cancel != nil {
			r.cancel()
		}
	}
	m.renderers = make(map[string]*renderer)
}

func (m *RendererManager) allocatePortLocked() int {
	used := make(map[int]struct{}, len(m.renderers)+1)
	for _, r := range m.renderers {
		used[r.port] = struct{}{}
	}
	// The frontend listens on config.Port on all interfaces; a renderer given
	// the same port could never bind and would crash loop.
	if m.config.Port > 0 {
		used[m.config.Port] = struct{}{}
	}
	port := m.config.RendererBasePort
	for {
		if _, ok := used[port]; !ok {
			return port
		}
		port++
	}
}

// launch starts the renderer subprocess and waits for it to become healthy.
func (m *RendererManager) launch(r *renderer) {
	args := append([]string{}, m.config.RendererCommand...)
	// The model source is what the renderer loads; the served name is only
	// advertised, since it is an alias that may not be a loadable model id.
	args = append(args, r.source,
		"--served-model-name", r.model,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(r.port))
	args = append(args, m.config.RendererExtraArgs...)

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Terminate gracefully on cancel; kill if the renderer lingers.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = stopGracePeriod
	done := make(chan struct{})

	klog.Infof("Starting renderer for model %s: %v", r.model, args)
	if err := cmd.Start(); err != nil {
		cancel()
		close(done)
		m.setFailed(r, fmt.Sprintf("failed to spawn renderer: %v", err))
		return
	}

	m.mu.Lock()
	if m.closed || m.renderers[r.model] != r {
		// The model was removed (or the service stopped) while starting.
		m.mu.Unlock()
		cancel()
		_ = cmd.Wait()
		close(done)
		return
	}
	r.cmd = cmd
	r.cancel = cancel
	r.done = done
	m.mu.Unlock()

	go func() {
		err := cmd.Wait()
		if err != nil && ctx.Err() == nil {
			klog.Warningf("Renderer for model %s exited: %v", r.model, err)
		}
		m.mu.Lock()
		if m.renderers[r.model] == r {
			r.exitedAt = time.Now()
		}
		m.mu.Unlock()
		// Recorded before the close so restartCrashed, which only acts once
		// done is closed, never reads a zero exit time.
		close(done)
	}()

	m.waitReady(r)
}

// waitReady polls the renderer health endpoint until it responds, the process
// exits, or the startup timeout elapses.
func (m *RendererManager) waitReady(r *renderer) {
	deadline := time.Now().Add(m.config.RendererStartupTimeout)
	url := r.endpoint() + "/health"
	ticker := time.NewTicker(healthPollInterval)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		select {
		case <-r.done:
			m.setFailed(r, "renderer exited during startup")
			return
		case <-ticker.C:
		}
		resp, err := m.client.Get(url)
		if err != nil {
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			m.mu.Lock()
			if m.renderers[r.model] == r {
				r.status = StatusReady
				r.lastErr = ""
				r.readyAt = time.Now()
				r.nextRetryAfter = time.Time{} // reset backoff on success
				r.consecutiveFailures = 0      // reset backoff exponent on success
				klog.Infof("Tokenizer for model %s ready at %s", r.model, r.endpoint())
			}
			m.mu.Unlock()
			return
		}
	}
	m.setFailed(r, "renderer did not become healthy before timeout")
	r.cancel()
}

func (m *RendererManager) setFailed(r *renderer, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.renderers[r.model] != r {
		return
	}
	r.status = StatusFailed
	r.lastErr = msg
	r.consecutiveFailures++
	// Set the backoff window at failure-observation time, not at restart-schedule
	// time, so that a slow startup failure (e.g. health-check timeout after 25s)
	// doesn't consume the window before we ever get to restartCrashed.
	if m.config.RendererBackoffBase > 0 {
		r.nextRetryAfter = time.Now().Add(rendererBackoffDelay(m.config, r.consecutiveFailures))
	}
	klog.Errorf("Renderer for model %s failed: %s", r.model, msg)
}

// restartCrashed relaunches renderers whose subprocess exited — whether they
// crashed after becoming ready or failed during startup — within the restart
// budget.
func (m *RendererManager) restartCrashed() {
	m.mu.Lock()
	var toRestart []*renderer
	for _, r := range m.renderers {
		switch r.status {
		case StatusReady:
			if r.done == nil {
				continue
			}
			select {
			case <-r.done:
			default:
				// Still running.
				continue
			}
		case StatusFailed:
			// Startup failures (spawn error, crash before healthy, or health
			// timeout) are retried once the previous subprocess, if any, has
			// fully exited.
			if r.done != nil {
				select {
				case <-r.done:
				default:
					// The old process is still terminating; retry next tick.
					continue
				}
			}
		default:
			continue
		}
		// Serving for the whole window means it recovered rather than crash
		// looped, so give the budget back. The run is measured to the exit:
		// time since readyAt keeps growing while the process is dead.
		if !r.readyAt.IsZero() && !r.exitedAt.IsZero() &&
			r.exitedAt.Sub(r.readyAt) >= m.config.RendererStableWindow {
			r.budgetUsed = 0
		}
		// This exit is accounted for either way. Keeping the timestamps would
		// let a later tick credit the downtime of an exhausted renderer as a
		// stable run and relaunch it.
		r.readyAt, r.exitedAt = time.Time{}, time.Time{}
		if r.budgetUsed >= m.config.RendererMaxRestarts {
			// Only log the transition once; already-failed renderers keep
			// their original error message.
			if r.status == StatusReady {
				r.status = StatusFailed
				r.lastErr = "restart budget exhausted"
				klog.Errorf("Renderer for model %s failed: restart budget exhausted", r.model)
			}
			continue
		}
		// Respect exponential backoff: skip this tick if the delay has not
		// elapsed since the last restart attempt.
		if !r.nextRetryAfter.IsZero() && time.Now().Before(r.nextRetryAfter) {
			continue
		}
		// A ready renderer that crashes exits without going through setFailed,
		// so we set the backoff window on the first crash tick and defer the
		// actual restart to the next tick (after the window elapses). Renderers
		// that went through setFailed (startup failures) have their window set
		// already, so they fall through to the restart path immediately.
		if r.status == StatusReady && m.config.RendererBackoffBase > 0 {
			r.consecutiveFailures++
			r.nextRetryAfter = time.Now().Add(rendererBackoffDelay(m.config, r.consecutiveFailures))
			r.status = StatusFailed
			r.lastErr = "renderer exited unexpectedly"
			continue // wait for the backoff window; next tick will restart
		}
		r.restarts++
		r.budgetUsed++
		r.status = StatusLoading
		toRestart = append(toRestart, r)
	}
	m.mu.Unlock()

	for _, r := range toRestart {
		klog.Warningf("Restarting renderer for model %s (budget %d/%d, consecutive failures %d), next backoff window ends at %s",
			r.model, r.budgetUsed, m.config.RendererMaxRestarts, r.consecutiveFailures,
			func() string {
				if r.nextRetryAfter.IsZero() {
					return "none"
				}
				return r.nextRetryAfter.Format(time.RFC3339)
			}())
		go m.launch(r)
	}
}

// rendererBackoffDelay returns the restart delay for the given attempt number
// (1-indexed, already incremented before this call) using exponential backoff.
// The delay is cfg.RendererBackoffBase * 2^(attempt-1), capped at
// cfg.RendererBackoffMax. When RendererBackoffMax is zero, the delay is
// uncapped.
func rendererBackoffDelay(cfg Config, attempt int) time.Duration {
	if cfg.RendererBackoffBase <= 0 {
		return 0
	}
	delay := cfg.RendererBackoffBase
	for i := 1; i < attempt; i++ {
		next := delay * 2
		// Guard against int64 overflow and enforce the cap.
		if next <= delay {
			// Overflow: pin at the maximum representable delay.
			if cfg.RendererBackoffMax > 0 {
				return cfg.RendererBackoffMax
			}
			return delay
		}
		delay = next
		if cfg.RendererBackoffMax > 0 && delay >= cfg.RendererBackoffMax {
			return cfg.RendererBackoffMax
		}
	}
	if cfg.RendererBackoffMax > 0 && delay > cfg.RendererBackoffMax {
		return cfg.RendererBackoffMax
	}
	return delay
}
