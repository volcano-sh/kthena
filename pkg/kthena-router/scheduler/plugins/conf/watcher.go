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
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

// ReloadFunc consumes a reloaded router configuration
type ReloadFunc func(cfg *RouterConfiguration)

// Watcher re-reads the router config file and notifies registered functions
// when it changes.
type Watcher struct {
	path    string
	period  time.Duration
	mu      sync.RWMutex
	funcs   []ReloadFunc
	lastMod time.Time
}

// NewWatcher creates a Watcher for path polled every period.
func NewWatcher(path string, period time.Duration) *Watcher {
	return &Watcher{path: path, period: period}
}

// Register adds a function invoked on every reload. Register must be called
// before Run.
func (w *Watcher) Register(fn ReloadFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.funcs = append(w.funcs, fn)
}

// Run polls the config file until ctx is done.
func (w *Watcher) Run(ctx context.Context) {
	wait.Until(w.reload, w.period, ctx.Done())
}

func (w *Watcher) reload() {
	info, err := os.Stat(w.path)
	if err != nil {
		klog.Errorf("config watcher stat %s: %v", w.path, err)
		return
	}
	if !info.ModTime().After(w.lastMod) {
		return
	}
	w.lastMod = info.ModTime()

	cfg, err := ParseRouterConfig(w.path)
	if err != nil {
		klog.Errorf("config watcher parse %s: %v (subscribers keep current config)", w.path, err)
		return
	}
	w.mu.RLock()
	funcs := slices.Clone(w.funcs)
	w.mu.RUnlock()
	for _, fn := range funcs {
		fn(cfg)
	}
	klog.V(2).Infof("config watcher reloaded %s", w.path)
}
