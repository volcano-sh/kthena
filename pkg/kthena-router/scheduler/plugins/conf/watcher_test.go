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

package conf

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeConfig writes content to path and returns its new mtime, which on
// some filesystems has a coarse resolution; the tests sleep briefly to make
// consecutive writes distinguishable by mtime.
func writeConfig(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	time.Sleep(10 * time.Millisecond)
}

// waitForReload waits until the watcher reports exactly want reloads.
func waitForReload(t *testing.T, count *int, mu *sync.Mutex, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := *count
		mu.Unlock()
		if got >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d reloads, got %d", want, *count)
}

func TestWatcher_ReloadsOnChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router-config.yaml")
	writeConfig(t, path, "scheduler:\n  plugins:\n    Filter:\n      enabled:\n        - least-request\n")

	var mu sync.Mutex
	reloads := 0
	var lastCfg *RouterConfiguration
	w := NewWatcher(path, 10*time.Millisecond)
	w.Register(func(cfg *RouterConfiguration) {
		mu.Lock()
		defer mu.Unlock()
		reloads++
		lastCfg = cfg
	})
	ctx := t.Context()
	go w.Run(ctx)

	// Wait for the first reload of the initial content.
	waitForReload(t, &reloads, &mu, 1)
	mu.Lock()
	assert.Equal(t, "least-request", lastCfg.Scheduler.Plugins.Filter.Enabled[0])
	mu.Unlock()

	// Changing the scheduler section triggers another reload.
	writeConfig(t, path, "scheduler:\n  plugins:\n    Filter:\n      enabled:\n        - least-latency\n")
	waitForReload(t, &reloads, &mu, 2)
	mu.Lock()
	assert.Equal(t, "least-latency", lastCfg.Scheduler.Plugins.Filter.Enabled[0])
	mu.Unlock()
}

func TestWatcher_SkipsUnchangedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router-config.yaml")
	writeConfig(t, path, "scheduler: {}\n")

	var mu sync.Mutex
	reloads := 0
	w := NewWatcher(path, 20*time.Millisecond)
	w.Register(func(*RouterConfiguration) {
		mu.Lock()
		defer mu.Unlock()
		reloads++
	})
	ctx := t.Context()
	go w.Run(ctx)

	// The first poll sees the initial file; afterwards nothing changes.
	waitForReload(t, &reloads, &mu, 1)
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	assert.Equal(t, 1, reloads, "unchanged file must not trigger more reloads")
	mu.Unlock()
}

func TestWatcher_KeepsServingOnParseError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router-config.yaml")
	writeConfig(t, path, "scheduler:\n  plugins:\n    Filter:\n      enabled:\n        - least-request\n")

	var mu sync.Mutex
	reloads := 0
	w := NewWatcher(path, 10*time.Millisecond)
	w.Register(func(*RouterConfiguration) {
		mu.Lock()
		defer mu.Unlock()
		reloads++
	})
	ctx := t.Context()
	go w.Run(ctx)
	waitForReload(t, &reloads, &mu, 1)

	// An invalid file advances mtime but must not invoke subscribers again.
	writeConfig(t, path, "scheduler: [broken")
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	assert.Equal(t, 1, reloads, "a parse failure must not reload subscribers")
	mu.Unlock()

	// Fixing the file reloads again.
	writeConfig(t, path, "scheduler:\n  plugins:\n    Filter:\n      enabled:\n        - prefix-cache\n")
	waitForReload(t, &reloads, &mu, 2)
}

func TestWatcher_AllSubscribersInvoked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router-config.yaml")
	writeConfig(t, path, "scheduler: {}\n")

	var mu sync.Mutex
	first, second := 0, 0
	w := NewWatcher(path, 10*time.Millisecond)
	w.Register(func(*RouterConfiguration) {
		mu.Lock()
		defer mu.Unlock()
		first++
	})
	w.Register(func(*RouterConfiguration) {
		mu.Lock()
		defer mu.Unlock()
		second++
	})
	ctx := t.Context()
	go w.Run(ctx)

	waitForReload(t, &second, &mu, 1)
	mu.Lock()
	assert.Equal(t, 1, first, "every registered subscriber must be invoked")
	mu.Unlock()
}

func TestWatcher_RunStopsOnContextCancel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router-config.yaml")
	writeConfig(t, path, "scheduler: {}\n")

	w := NewWatcher(path, 10*time.Millisecond)
	w.Register(func(*RouterConfiguration) {})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
}

func TestWatcher_MissingFileDoesNotPanic(t *testing.T) {
	w := NewWatcher(filepath.Join(t.TempDir(), "absent.yaml"), 10*time.Millisecond)
	w.Register(func(*RouterConfiguration) {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	// A few polls against the missing file must be survived.
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}
