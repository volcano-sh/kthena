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
	id  string
	key string
}

type harnessProxy struct {
	url      string
	shutdown func()
	mu       sync.Mutex
	reqs     []harnessRequest
	key      func(http.Header) string
}

func (p *harnessProxy) close() {
	if p != nil && p.shutdown != nil {
		p.shutdown()
	}
}

func testNativeHarnessSessions(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace, chatURL, modelName string) {
	t.Helper()
	routerBase := strings.TrimSuffix(chatURL, "/v1/chat/completions")
	require.NotEqual(t, chatURL, routerBase)

	harnesses := []struct {
		name string
		bin  string
		key  func(http.Header) string
		run  func(*testing.T, string, string, string)
	}{
		{name: "codex", bin: "codex", key: headerKey("thread-id"), run: runCodexHarness},
		{name: "claude", bin: "claude", key: claudeSessionKey, run: runClaudeHarness},
		{name: "dsh", bin: "dsh", key: headerKey("x-deepseek-harness-session-id"), run: runDeepSeekHarness},
	}
	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			bin := harnessBinary(t, h.bin)
			proxy := startHarnessProxy(t, routerBase, h.key)
			defer proxy.close()
			h.run(t, bin, proxy.url, modelName)
			requireHarnessSticky(t, testCtx, kthenaNamespace, h.name, proxy.requests())
		})
	}
}

func headerKey(name string) func(http.Header) string {
	return func(h http.Header) string {
		return strings.TrimSpace(h.Get(name))
	}
}

func claudeSessionKey(h http.Header) string {
	if child := strings.TrimSpace(h.Get("x-claude-code-agent-id")); child != "" {
		return child
	}
	return strings.TrimSpace(h.Get("x-claude-code-session-id"))
}

func harnessBinary(t *testing.T, name string) string {
	t.Helper()
	if prefix := harnessPrefix(); prefix != "" {
		candidate := filepath.Join(prefix, "bin", name)
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	bin, err := exec.LookPath(name)
	require.NoError(t, err, "%s must be installed by test/e2e/install-harnesses.sh", name)
	return bin
}

func harnessPrefix() string {
	if prefix := strings.TrimSpace(os.Getenv("E2E_HARNESS_PREFIX")); prefix != "" {
		return prefix
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local")
}

func startHarnessProxy(t *testing.T, routerBase string, key func(http.Header) string) *harnessProxy {
	t.Helper()
	target, err := url.Parse(routerBase)
	require.NoError(t, err)

	p := &harnessProxy{key: key}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1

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
		if sessionKey := p.key(r.Header); sessionKey != "" {
			p.add(harnessRequest{id: r.Header.Get("x-request-id"), key: sessionKey})
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	p.url = "http://" + ln.Addr().String()
	p.shutdown = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return p
}

func (p *harnessProxy) add(req harnessRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, req)
}

func (p *harnessProxy) requests() []harnessRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]harnessRequest, len(p.reqs))
	copy(out, p.reqs)
	return out
}

func requireHarnessSticky(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace, harness string, reqs []harnessRequest) {
	t.Helper()
	require.GreaterOrEqual(t, len(reqs), 2, "%s must send at least two requests with its session header", harness)

	byKey := map[string][]harnessRequest{}
	for _, req := range reqs {
		byKey[req.key] = append(byKey[req.key], req)
	}
	pods := waitHarnessSelectedPods(t, testCtx, kthenaNamespace, reqs)
	for key, keyed := range byKey {
		require.GreaterOrEqual(t, len(keyed), 2, "%s session %s must send at least two requests", harness, key)
		first := pods[keyed[0].id]
		require.NotEmpty(t, first)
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

func runCodexHarness(t *testing.T, bin, proxyURL, modelName string) {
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

	cmd := exec.Command(bin, "exec", "--skip-git-repo-check", "--json",
		"-m", modelName, "-c", `model_reasoning_effort="low"`,
		"-C", work, "-s", "read-only", "-c", `approval_policy="never"`, harnessPrompt)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home, "KTHENA_API_KEY=e2e")
	runHarnessCommand(t, cmd, 2*time.Minute)
}

func runClaudeHarness(t *testing.T, bin, proxyURL, modelName string) {
	t.Helper()
	cmd := exec.Command(bin, "-p", harnessPrompt, "--model", modelName,
		"--output-format", "json", "--max-turns", "3",
		"--permission-mode", "acceptEdits", "--allowedTools", "")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(),
		"CLAUDE_CONFIG_DIR="+t.TempDir(),
		"ANTHROPIC_BASE_URL="+proxyURL,
		"ANTHROPIC_API_KEY=e2e",
		"ANTHROPIC_AUTH_TOKEN=e2e",
		"ANTHROPIC_MODEL="+modelName,
	)
	runHarnessCommand(t, cmd, 2*time.Minute)
}

func runDeepSeekHarness(t *testing.T, bin, proxyURL, modelName string) {
	t.Helper()
	home := t.TempDir()
	patch := filepath.Join(home, "model.yml")
	body := fmt.Sprintf("- id: agent-default-model\n  config:\n    provider: deepseek-official\n    model: %s\n", modelName)
	require.NoError(t, os.WriteFile(patch, []byte(body), 0o600))

	cmd := exec.Command(bin, "--profile", "headless", "--patch", patch, "--approval-policy", "never", harnessPrompt)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(),
		"DSH_HOME="+home,
		"DEEPSEEK_API_KEY=e2e",
		"DEEPSEEK_BASE_URL="+proxyURL,
	)
	runHarnessCommand(t, cmd, 3*time.Minute)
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
		require.NoError(t, err, "%s failed\nstdout:\n%s\nstderr:\n%s", cmd.Path, stdout.String(), stderr.String())
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("%s timed out after %s\nstdout:\n%s\nstderr:\n%s", cmd.Path, timeout, stdout.String(), stderr.String())
	}
}
