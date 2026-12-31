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

package configurator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/klog/v2"
)

// Config defines the minimal runtime settings for the Configurator skeleton.
type Config struct {
	DryRun      bool
	InputPath   string
	Interval    time.Duration
	Loader      Loader
	RunOnceOnly bool
}

// Service is a standalone skeleton that can evolve into the full Configurator.
type Service struct {
	config Config
}

// NewService creates a skeleton service with basic defaults.
func NewService(cfg Config) *Service {
	if cfg.Loader == nil {
		cfg.Loader = NewFileLoader()
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 30 * time.Second
	}
	return &Service{config: cfg}
}

// RunOnce performs one placeholder reconciliation pass.
func (s *Service) RunOnce(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	bundle, err := s.config.Loader.Load(ctx, s.config.InputPath)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if bundle == nil {
		return fmt.Errorf("loader returned nil profile bundle")
	}

	if s.config.DryRun {
		klog.Infof("[dry-run] profile bundle %q/%q loaded; not validated or published (placeholder); hints=%d", bundle.Name, bundle.Version, len(bundle.Hints))
		return nil
	}

	// Placeholder for future write-back to policy artifacts.
	klog.Infof("Profile bundle %q/%q loaded; not published (placeholder); hints=%d", bundle.Name, bundle.Version, len(bundle.Hints))
	return nil
}

// Run executes the configured mode, treating cancellation of ctx as shutdown.
func (s *Service) Run(ctx context.Context) error {
	if s.config.RunOnceOnly {
		return shutdownError(ctx, s.RunOnce(ctx))
	}
	return s.RunLoop(ctx)
}

// RunLoop repeats RunOnce on an interval until shutdown.
func (s *Service) RunLoop(ctx context.Context) error {
	if s.config.RunOnceOnly {
		return fmt.Errorf("RunLoop called while run-once mode is enabled")
	}

	ticker := time.NewTicker(s.config.Interval)
	defer ticker.Stop()

	for {
		if err := s.RunOnce(ctx); err != nil {
			return shutdownError(ctx, err)
		}

		select {
		case <-ctx.Done():
			klog.Info("Configurator loop stopped")
			return shutdownError(ctx, ctx.Err())
		case <-ticker.C:
		}
	}
}

// shutdownError suppresses only cancellation attributable to the parent context.
func shutdownError(ctx context.Context, err error) error {
	if ctx.Err() == context.Canceled && cancellationOnly(err) {
		return nil
	}
	return err
}

// cancellationOnly also checks every branch of a joined error so that a real
// failure cannot be hidden by an accompanying cancellation.
func cancellationOnly(err error) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !cancellationOnly(child) {
				return false
			}
		}
		return true
	}
	if unwrapped := errors.Unwrap(err); unwrapped != nil {
		return cancellationOnly(unwrapped)
	}
	return errors.Is(err, context.Canceled)
}
