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

package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/pflag"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/configurator"
)

func main() {
	var (
		dryRun        bool
		once          bool
		strategyInput string
		interval      time.Duration
	)

	klog.InitFlags(nil)
	if err := flag.CommandLine.Set("legacy_stderr_threshold_behavior", "false"); err != nil {
		klog.Fatalf("Failed to set legacy_stderr_threshold_behavior: %v", err)
	}
	if err := flag.CommandLine.Set("stderrthreshold", "INFO"); err != nil {
		klog.Fatalf("Failed to set stderrthreshold: %v", err)
	}
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.BoolVar(&dryRun, "dry-run", false, "Preview strategy input without applying configuration")
	pflag.BoolVar(&once, "once", false, "Run one iteration and exit")
	pflag.StringVar(&strategyInput, "strategy-input", "", "Path to strategy input JSON file")
	pflag.DurationVar(&interval, "interval", 30*time.Second, "Loop interval when --once is false")
	defer klog.Flush()
	pflag.Parse()

	pflag.CommandLine.VisitAll(func(f *pflag.Flag) {
		klog.Infof("Flag: %s, Value: %s", f.Name, f.Value.String())
	})

	ctx, cancel := signalContext()
	defer cancel()

	svc := configurator.NewService(configurator.Config{
		DryRun:      dryRun,
		InputPath:   strategyInput,
		Interval:    interval,
		Loader:      configurator.NewFileLoader(),
		RunOnceOnly: once,
	})

	if once {
		klog.Info("Starting configurator in once mode")
		if err := svc.Run(ctx); err != nil {
			klog.Fatalf("Configurator once run failed: %v", err)
		}
		klog.Info("Configurator once run completed")
		return
	}

	klog.Infof("Starting configurator run loop (interval=%s)", interval)
	if err := svc.Run(ctx); err != nil {
		klog.Fatalf("Configurator run loop stopped with error: %v", err)
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer signal.Stop(ch)
		select {
		case <-ctx.Done():
			return
		case <-ch:
			klog.Info("Received termination signal, shutting down configurator")
			cancel()
		}
	}()
	return ctx, func() {
		signal.Stop(ch)
		cancel()
	}
}
