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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/volcano-sh/kthena/pkg/configurator"
)

const helperFailure = "loader failed after cancellation"

// processLoader signals entry before blocking synchronously until cancellation.
type processLoader struct {
	// ready is the inherited pipe used to notify the parent that Load is active.
	ready *os.File
	// fail controls whether cancellation is accompanied by a real loader error.
	fail bool
}

func (l *processLoader) Load(ctx context.Context, _ string) (*configurator.ProfileBundle, error) {
	if _, err := fmt.Fprintln(l.ready, "ready"); err != nil {
		return nil, fmt.Errorf("notify parent: %w", err)
	}
	<-ctx.Done()
	if l.fail {
		return nil, errors.Join(ctx.Err(), errors.New(helperFailure))
	}
	return nil, ctx.Err()
}

// TestConfiguratorProcessHelper runs only as a child of TestConfiguratorProcess.
func TestConfiguratorProcessHelper(t *testing.T) {
	mode := os.Getenv("KTHENA_CONFIGURATOR_PROCESS_HELPER")
	if mode == "" {
		return
	}

	ctx, cancel := signalContext()
	defer cancel()
	ready := os.NewFile(3, "ready")
	defer ready.Close()

	var loader configurator.Loader = &processLoader{ready: ready, fail: mode == "joined-failure"}
	if mode == "file-failure" {
		loader = configurator.NewFileLoader()
	}
	svc := configurator.NewService(configurator.Config{
		InputPath:   os.Getenv("KTHENA_CONFIGURATOR_INPUT"),
		Interval:    time.Hour,
		Loader:      loader,
		RunOnceOnly: os.Getenv("KTHENA_CONFIGURATOR_ONCE") == "true",
	})
	if err := svc.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func TestConfiguratorProcess(t *testing.T) {
	for _, once := range []bool{true, false} {
		mode := "loop"
		if once {
			mode = "once"
		}
		for _, tc := range []struct {
			name       string
			helperMode string
			signal     bool
			exitCode   int
			output     string
		}{
			{name: "sigterm", helperMode: "blocking", signal: true},
			{name: "sigterm with loader failure", helperMode: "joined-failure", signal: true, exitCode: 1, output: helperFailure},
			{name: "file loader failure", helperMode: "file-failure", exitCode: 1, output: "read strategy input"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				readReady, writeReady, err := os.Pipe()
				require.NoError(t, err)
				defer readReady.Close()
				defer writeReady.Close()

				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConfiguratorProcessHelper$")
				cmd.Env = append(os.Environ(),
					"KTHENA_CONFIGURATOR_PROCESS_HELPER="+tc.helperMode,
					fmt.Sprintf("KTHENA_CONFIGURATOR_ONCE=%t", once),
					"KTHENA_CONFIGURATOR_INPUT="+filepath.Join(t.TempDir(), "missing.json"),
				)
				cmd.ExtraFiles = []*os.File{writeReady}
				var output bytes.Buffer
				cmd.Stdout = &output
				cmd.Stderr = &output
				require.NoError(t, cmd.Start())
				require.NoError(t, writeReady.Close())
				var waitErr error
				done := make(chan struct{})
				go func() {
					waitErr = cmd.Wait()
					close(done)
				}()
				defer func() {
					cancel()
					<-done
				}()

				if tc.signal {
					ready := make(chan string, 1)
					go func() {
						line, _ := bufio.NewReader(readReady).ReadString('\n')
						ready <- line
					}()
					select {
					case line := <-ready:
						require.Equal(t, "ready\n", line, "loader did not report readiness")
					case <-done:
						t.Fatalf("child exited before loader readiness: %v; output: %s", waitErr, output.String())
					case <-ctx.Done():
						t.Fatal("timed out waiting for loader readiness")
					}
					require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
				}

				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("timed out waiting for child exit")
				}
				require.Equal(t, tc.exitCode, cmd.ProcessState.ExitCode(), "child error: %v; output: %s", waitErr, output.String())
				if tc.exitCode == 0 {
					require.NoError(t, waitErr, "output: %s", output.String())
				}
				if tc.output != "" {
					require.True(t, strings.Contains(output.String(), tc.output), "child output: %s", output.String())
				}
			})
		}
	}
}
