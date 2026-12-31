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
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"
)

type loaderFunc func(context.Context, string) (*ProfileBundle, error)

func (f loaderFunc) Load(ctx context.Context, path string) (*ProfileBundle, error) {
	return f(ctx, path)
}

func TestServiceRunOnce(t *testing.T) {
	loadErr := errors.New("load failed")
	bundle := &ProfileBundle{Name: "example", Version: "v1", Hints: []Hint{{Key: "replicas", Value: "2"}}}
	tests := []struct {
		name         string
		dryRun       bool
		bundle       *ProfileBundle
		loadErr      error
		cancelBefore bool
		cancelInLoad bool
		wantCalls    int
		wantErr      error
		wantErrText  string
		wantLog      string
	}{
		{name: "dry run", dryRun: true, bundle: bundle, wantCalls: 1, wantLog: "[dry-run]"},
		{name: "non dry run", bundle: bundle, wantCalls: 1, wantLog: "not published"},
		{name: "dry run loader error", dryRun: true, loadErr: loadErr, wantCalls: 1, wantErr: loadErr},
		{name: "non dry run loader error", loadErr: loadErr, wantCalls: 1, wantErr: loadErr},
		{name: "dry run nil bundle", dryRun: true, wantCalls: 1, wantErrText: "nil profile bundle"},
		{name: "non dry run nil bundle", wantCalls: 1, wantErrText: "nil profile bundle"},
		{name: "cancelled before load", cancelBefore: true, wantErr: context.Canceled},
		{name: "cancelled during load", bundle: bundle, cancelInLoad: true, wantCalls: 1, wantErr: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs strings.Builder
			klog.SetLogger(funcr.New(func(_, args string) { logs.WriteString(args) }, funcr.Options{}))
			t.Cleanup(klog.ClearLogger)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelBefore {
				cancel()
			}
			calls := 0
			loader := loaderFunc(func(gotCtx context.Context, path string) (*ProfileBundle, error) {
				calls++
				assert.Same(t, ctx, gotCtx)
				assert.Equal(t, "input.json", path)
				if tt.cancelInLoad {
					cancel()
				}
				return tt.bundle, tt.loadErr
			})
			svc := NewService(Config{DryRun: tt.dryRun, InputPath: "input.json", Loader: loader})

			err := svc.RunOnce(ctx)
			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantErr != nil || tt.wantErrText != "" {
				require.Error(t, err)
				if tt.wantErr != nil {
					assert.ErrorIs(t, err, tt.wantErr)
				}
				if tt.wantErrText != "" {
					assert.ErrorContains(t, err, tt.wantErrText)
				}
				assert.Empty(t, logs.String())
				return
			}
			require.NoError(t, err)
			assert.Contains(t, logs.String(), tt.wantLog)
			assert.Contains(t, logs.String(), "example")
			assert.Contains(t, logs.String(), "v1")
			assert.NotContains(t, logs.String(), "Applied")
		})
	}
}

func TestNewServiceDefaults(t *testing.T) {
	tests := []struct {
		name         string
		interval     time.Duration
		wantInterval time.Duration
	}{
		{name: "zero interval", wantInterval: 30 * time.Second},
		{name: "negative interval", interval: -time.Second, wantInterval: 30 * time.Second},
		{name: "explicit interval", interval: time.Second, wantInterval: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewService(Config{Interval: tt.interval})
			assert.Equal(t, tt.wantInterval, svc.config.Interval)
			require.NotNil(t, svc.config.Loader)
			assert.ErrorContains(t, svc.RunOnce(context.Background()), "path is empty")
		})
	}
}

func TestServiceRunLoop(t *testing.T) {
	loadErr := errors.New("load failed")
	tests := []struct {
		name        string
		onceOnly    bool
		cancelled   bool
		loadErr     error
		wantCalls   int
		wantErr     error
		wantErrText string
	}{
		{name: "run once mode rejected", onceOnly: true, wantErrText: "run-once mode"},
		{name: "loader error propagated", loadErr: loadErr, wantCalls: 1, wantErr: loadErr},
		{name: "already cancelled", cancelled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			calls := 0
			svc := NewService(Config{RunOnceOnly: tt.onceOnly, Loader: loaderFunc(func(context.Context, string) (*ProfileBundle, error) {
				calls++
				return nil, tt.loadErr
			})})
			err := svc.RunLoop(ctx)
			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantErr == nil && tt.wantErrText == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			if tt.wantErrText != "" {
				assert.ErrorContains(t, err, tt.wantErrText)
			}
		})
	}
}

func TestServiceRunCancellationDuringLoad(t *testing.T) {
	loadErr := errors.New("load failed")
	tests := []struct {
		name         string
		cancelParent bool
		loadErr      error
		returnBundle bool
		contextError bool
		wantErr      error
	}{
		{name: "wrapped parent cancellation", cancelParent: true, contextError: true},
		{name: "successful load after cancellation", cancelParent: true, returnBundle: true},
		{name: "independent cancellation", loadErr: fmt.Errorf("child: %w", context.Canceled), wantErr: context.Canceled},
		{name: "independent deadline", loadErr: fmt.Errorf("child: %w", context.DeadlineExceeded), wantErr: context.DeadlineExceeded},
		{name: "loader failure", loadErr: loadErr, wantErr: loadErr},
		{name: "loader failure concurrent with cancellation", cancelParent: true, loadErr: loadErr, wantErr: loadErr},
		{name: "deadline concurrent with cancellation", cancelParent: true, loadErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
		{name: "joined failure and cancellation", cancelParent: true, loadErr: fmt.Errorf("load: %w", errors.Join(context.Canceled, loadErr)), wantErr: loadErr},
		{name: "joined deadline and cancellation", cancelParent: true, loadErr: errors.Join(context.Canceled, context.DeadlineExceeded), wantErr: context.DeadlineExceeded},
		{name: "joined cancellations", cancelParent: true, loadErr: errors.Join(context.Canceled, fmt.Errorf("load: %w", context.Canceled))},
	}
	for _, once := range []bool{false, true} {
		mode := "loop"
		if once {
			mode = "once"
		}
		for _, tt := range tests {
			t.Run(mode+"/"+tt.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				started := make(chan struct{})
				release := make(chan struct{})
				result := make(chan error, 1)
				svc := NewService(Config{RunOnceOnly: once, Loader: loaderFunc(func(ctx context.Context, _ string) (*ProfileBundle, error) {
					close(started)
					<-release
					if tt.contextError {
						<-ctx.Done()
						return nil, fmt.Errorf("load: %w", ctx.Err())
					}
					if tt.returnBundle {
						return &ProfileBundle{}, nil
					}
					return nil, tt.loadErr
				})})
				go func() { result <- svc.Run(ctx) }()
				<-started
				if tt.cancelParent {
					cancel()
				}
				close(release)
				err := <-result
				if tt.wantErr != nil {
					assert.ErrorIs(t, err, tt.wantErr)
					assert.True(t, err == tt.loadErr, "loader error must be returned unchanged")
				} else {
					assert.NoError(t, err)
				}
			})
		}
	}
}

func TestServiceRunAlreadyDone(t *testing.T) {
	for _, once := range []bool{false, true} {
		for _, deadline := range []bool{false, true} {
			name := fmt.Sprintf("once=%t/deadline=%t", once, deadline)
			t.Run(name, func(t *testing.T) {
				var ctx context.Context
				var cancel context.CancelFunc
				if deadline {
					ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				} else {
					ctx, cancel = context.WithCancel(context.Background())
					cancel()
				}
				defer cancel()
				calls := 0
				svc := NewService(Config{RunOnceOnly: once, Loader: loaderFunc(func(context.Context, string) (*ProfileBundle, error) {
					calls++
					return &ProfileBundle{}, nil
				})})
				err := svc.Run(ctx)
				if deadline {
					assert.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					assert.NoError(t, err)
				}
				assert.Zero(t, calls)
			})
		}
	}
}

// testDeadlineContext lets tests signal a deadline without relying on timers.
type testDeadlineContext struct {
	context.Context
	done chan struct{}
}

func (c *testDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *testDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestServiceRunDeadlineDuringLoad(t *testing.T) {
	for _, once := range []bool{false, true} {
		t.Run(fmt.Sprintf("once=%t", once), func(t *testing.T) {
			ctx := &testDeadlineContext{Context: context.Background(), done: make(chan struct{})}
			started := make(chan struct{})
			result := make(chan error, 1)
			svc := NewService(Config{RunOnceOnly: once, Loader: loaderFunc(func(ctx context.Context, _ string) (*ProfileBundle, error) {
				close(started)
				<-ctx.Done()
				return nil, fmt.Errorf("load: %w", ctx.Err())
			})})
			go func() { result <- svc.Run(ctx) }()
			<-started
			close(ctx.done)
			assert.ErrorIs(t, <-result, context.DeadlineExceeded)
		})
	}
}

func TestServiceRunOncePreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	result := make(chan error, 1)
	svc := NewService(Config{Loader: loaderFunc(func(ctx context.Context, _ string) (*ProfileBundle, error) {
		close(started)
		<-ctx.Done()
		return nil, fmt.Errorf("load: %w", ctx.Err())
	})})
	go func() { result <- svc.RunOnce(ctx) }()
	<-started
	cancel()
	assert.ErrorIs(t, <-result, context.Canceled)
}

func TestServiceRunOnceModeSuccess(t *testing.T) {
	calls := 0
	svc := NewService(Config{RunOnceOnly: true, Loader: loaderFunc(func(context.Context, string) (*ProfileBundle, error) {
		calls++
		return &ProfileBundle{}, nil
	})})
	assert.NoError(t, svc.Run(context.Background()))
	assert.Equal(t, 1, calls)
}

func TestServiceRunLoopDeadlineAfterPass(t *testing.T) {
	ctx := &testDeadlineContext{Context: context.Background(), done: make(chan struct{})}
	klog.SetLogger(funcr.New(func(_, args string) {
		if strings.Contains(args, "[dry-run]") {
			close(ctx.done)
		}
	}, funcr.Options{}))
	t.Cleanup(klog.ClearLogger)
	svc := NewService(Config{DryRun: true, Interval: time.Hour, Loader: loaderFunc(func(context.Context, string) (*ProfileBundle, error) {
		return &ProfileBundle{}, nil
	})})
	assert.ErrorIs(t, svc.RunLoop(ctx), context.DeadlineExceeded)
}

func TestServiceRunLoopStopsAfterPass(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	calls := 0
	klog.SetLogger(funcr.New(func(_, args string) {
		if strings.Contains(args, "[dry-run]") {
			cancel()
		}
	}, funcr.Options{}))
	t.Cleanup(klog.ClearLogger)
	svc := NewService(Config{DryRun: true, Interval: time.Hour, Loader: loaderFunc(func(context.Context, string) (*ProfileBundle, error) {
		calls++
		return &ProfileBundle{}, nil
	})})

	require.NoError(t, svc.RunLoop(ctx))
	assert.Equal(t, 1, calls)
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestServiceRunLoopRepeats(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	loadErr := errors.New("second pass failed")
	calls := 0
	svc := NewService(Config{Interval: time.Nanosecond, Loader: loaderFunc(func(context.Context, string) (*ProfileBundle, error) {
		calls++
		if calls == 2 {
			return nil, loadErr
		}
		return &ProfileBundle{}, nil
	})})

	assert.ErrorIs(t, svc.RunLoop(ctx), loadErr)
	assert.Equal(t, 2, calls)
}
