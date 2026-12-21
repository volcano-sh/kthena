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

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	routercontext "github.com/volcano-sh/kthena/test/e2e/router/context"
	"github.com/volcano-sh/kthena/test/e2e/utils"
	corev1 "k8s.io/api/core/v1"
)

const harnessPrompt = "Reply with OK only. Do not use tools."

type harnessRequest struct {
	id   string
	key  string
	path string
}

type harnessCapture struct {
	mu   sync.Mutex
	reqs []harnessRequest
}

func testNativeHarnessSessions(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace, chatURL, modelName string) {
	t.Helper()
	routerBase := strings.TrimSuffix(chatURL, "/v1/chat/completions")
	require.NotEqual(t, chatURL, routerBase, "router URL must be the chat completions endpoint")

	capture, proxyURL, stop := startHarnessCaptureProxy(t, routerBase)
	defer stop()

	launchers := []struct {
		name string
		bin  string
		run  func(*testing.T, string, string)
	}{
		{name: "codex", bin: "codex", run: runCodexHarness},
		{name: "claude", bin: "claude", run: runClaudeHarness},
		{name: "dsh", bin: "dsh", run: runDeepSeekHarness},
	}
	for _, launcher := range launchers {
		t.Run(launcher.name, func(t *testing.T) {
			_, err := exec.LookPath(launcher.bin)
			require.NoError(t, err, "%s must be installed to run the real harness e2e", launcher.bin)
			before := capture.len()
			launcher.run(t, proxyURL, modelName)
			reqs := capture.since(before)
			requireHarnessSticky(t, testCtx, kthenaNamespace, launcher.name, reqs)
		})
	}
}

func startHarnessCaptureProxy(t *testing.T, routerBase string) (*harnessCapture, string, func()) {
	t.Helper()
	target, err := url.Parse(routerBase)
	require.NoError(t, err)

	capture := &harnessCapture{}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		http.Error(w, err.Error(), http.StatusBadGateway)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		if r.Header.Get("x-request-id") == "" {
			r.Header.Set("x-request-id", "e2e-harness-"+utils.RandomString(16))
		}
		if key := nativeHarnessSessionKey(r.URL.Path, r.Header, body); key != "" {
			capture.add(harnessRequest{id: r.Header.Get("x-request-id"), key: key, path: r.URL.Path})
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	return capture, "http://" + ln.Addr().String(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

func (c *harnessCapture) add(req harnessRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reqs = append(c.reqs, req)
}

func (c *harnessCapture) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs)
}

func (c *harnessCapture) since(n int) []harnessRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]harnessRequest, len(c.reqs)-n)
	copy(out, c.reqs[n:])
	return out
}

func requireHarnessSticky(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace, harness string, reqs []harnessRequest) {
	t.Helper()
	require.GreaterOrEqual(t, len(reqs), 2, "%s must send at least two requests with a native session key", harness)

	byKey := map[string][]harnessRequest{}
	for _, req := range reqs {
		byKey[req.key] = append(byKey[req.key], req)
	}
	pods := waitHarnessSelectedPods(t, testCtx, kthenaNamespace, reqs)
	for key, keyed := range byKey {
		require.GreaterOrEqual(t, len(keyed), 2, "%s session %s must send at least two requests", harness, key)
		first := pods[keyed[0].id]
		require.NotEmpty(t, first, "%s request %s has no selected_pod", harness, keyed[0].id)
		for _, req := range keyed[1:] {
			require.Equal(t, first, pods[req.id], "%s session %s must stay on one pod", harness, key)
		}
	}
}

func waitHarnessSelectedPods(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace string, reqs []harnessRequest) map[string]string {
	t.Helper()
	want := make(map[string]struct{}, len(reqs))
	for _, req := range reqs {
		want[req.id] = struct{}{}
	}
	found := map[string]string{}
	require.Eventually(t, func() bool {
		for _, pod := range utils.GetReadyRouterPods(t, testCtx.KubeClient, kthenaNamespace) {
			tail := int64(4000)
			raw, err := testCtx.KubeClient.CoreV1().Pods(kthenaNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{TailLines: &tail}).Do(context.Background()).Raw()
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(raw), "\n") {
				entry, ok := utils.ParseRouterAccessLogLine([]byte(line))
				if !ok || entry.RequestID == "" || entry.SelectedPod == "" {
					continue
				}
				if _, needed := want[entry.RequestID]; needed {
					found[entry.RequestID] = entry.SelectedPod
				}
			}
		}
		return len(found) == len(want)
	}, 45*time.Second, 300*time.Millisecond, "selected_pod missing for harness requests")
	return found
}

func runCodexHarness(t *testing.T, proxyURL, modelName string) {
	t.Helper()
	home := t.TempDir()
	work := t.TempDir()
	cfg := fmt.Sprintf(`model = %q
model_provider = "kthena"
model_reasoning_effort = "low"
[model_providers.kthena]
name = "kthena"
base_url = %q
wire_api = "responses"
env_key = "KTHENA_API_KEY"
requires_openai_auth = false
supports_websockets = false
`, modelName, proxyURL+"/v1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600))

	cmd := exec.Command("codex", "exec", "--skip-git-repo-check", "--json",
		"-m", modelName, "-c", `model_reasoning_effort="low"`,
		"-C", work, "-s", "read-only", "-c", `approval_policy="never"`, harnessPrompt)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home, "KTHENA_API_KEY=e2e")
	runHarnessCommand(t, cmd, 2*time.Minute)
}

func runClaudeHarness(t *testing.T, proxyURL, modelName string) {
	t.Helper()
	work := t.TempDir()
	cmd := exec.Command("claude", "-p", harnessPrompt, "--model", modelName,
		"--output-format", "json", "--max-turns", "3",
		"--permission-mode", "acceptEdits", "--allowedTools", "")
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"CLAUDE_CONFIG_DIR="+t.TempDir(),
		"ANTHROPIC_BASE_URL="+proxyURL,
		"ANTHROPIC_API_KEY=e2e",
		"ANTHROPIC_AUTH_TOKEN=e2e",
		"ANTHROPIC_MODEL="+modelName,
		"CLAUDE_CODE_GATEWAY_HINT_HEADERS=1",
	)
	runHarnessCommand(t, cmd, 2*time.Minute)
}

func runDeepSeekHarness(t *testing.T, proxyURL, modelName string) {
	t.Helper()
	home := t.TempDir()
	work := t.TempDir()
	patch := filepath.Join(home, "model.yml")
	body := fmt.Sprintf("- id: agent-default-model\n  config:\n    provider: deepseek-official\n    model: %s\n", modelName)
	require.NoError(t, os.WriteFile(patch, []byte(body), 0o600))

	cmd := deepSeekHarnessCommand(t,
		"--profile", "headless", "--patch", patch,
		"--approval-policy", "never", harnessPrompt)
	cmd.Dir = work
	baseEnv := cmd.Env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	cmd.Env = append(baseEnv,
		"DSH_HOME="+home,
		"DEEPSEEK_API_KEY=e2e",
		"DEEPSEEK_BASE_URL="+proxyURL,
	)
	runHarnessCommand(t, cmd, 3*time.Minute)
}

func deepSeekHarnessCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	bin, err := exec.LookPath("dsh")
	require.NoError(t, err)
	help, _ := exec.Command(bin, "--help").CombinedOutput()
	if strings.Contains(string(help), "Usage:") {
		return exec.Command(bin, args...)
	}
	resolved, err := filepath.EvalSymlinks(bin)
	require.NoError(t, err)
	_, err = exec.LookPath("node")
	require.NoError(t, err, "node is required to start dsh when the CLI entry does not run")
	script := `
import { pathToFileURL } from "node:url";
process.argv = [process.argv[0], "dsh", ...process.argv.slice(1)];
const mod = await import(pathToFileURL(process.env.DSH_BIN).href);
await mod.runCli();
`
	cmd := exec.Command("node", append([]string{"--input-type=module", "-e", script, "--"}, args...)...)
	cmd.Env = append(os.Environ(), "DSH_BIN="+resolved)
	return cmd
}

func runHarnessCommand(t *testing.T, cmd *exec.Cmd, timeout time.Duration) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Logf("%s exited: %v\nstdout:\n%s\nstderr:\n%s", cmd.Path, err, stdout.String(), stderr.String())
		}
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("%s timed out after %s\nstdout:\n%s\nstderr:\n%s", cmd.Path, timeout, stdout.String(), stderr.String())
	}
}

func nativeHarnessSessionKey(path string, header http.Header, body []byte) string {
	parsed := map[string]interface{}{}
	_ = json.Unmarshal(body, &parsed)
	if path == "/v1/responses" {
		if v := nestedJSONString(parsed, "conversation_params", "conversation_id"); v != "" {
			return v
		}
	}
	if root := strings.TrimSpace(header.Get("x-claude-code-session-id")); root != "" {
		if child := strings.TrimSpace(header.Get("x-claude-code-agent-id")); child != "" {
			return child
		}
		return root
	}
	for _, name := range []string{"thread-id", "x-session-id", "x-deepseek-harness-session-id"} {
		if v := strings.TrimSpace(header.Get(name)); v != "" {
			return v
		}
	}
	if v := nestedJSONString(parsed, "client_metadata", "thread_id"); v != "" {
		return v
	}
	return nestedJSONString(parsed, "client_metadata", "session_id")
}

func nestedJSONString(m map[string]interface{}, keys ...string) string {
	var cur interface{} = m
	for _, key := range keys {
		obj, ok := cur.(map[string]interface{})
		if !ok {
			return ""
		}
		cur = obj[key]
	}
	s, _ := cur.(string)
	return strings.TrimSpace(s)
}
