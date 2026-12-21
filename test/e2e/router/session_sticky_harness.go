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
	"strconv"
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
	id      string
	session string
}

type harnessProxy struct {
	url      string
	shutdown func()
	mu       sync.Mutex
	reqs     []harnessRequest
}

func testNativeHarnessSessions(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace, chatURL, modelName string) {
	t.Helper()
	routerBase := strings.TrimSuffix(chatURL, "/v1/chat/completions")
	require.NotEqual(t, chatURL, routerBase)

	harnesses := []struct {
		name string
		run  func(*testing.T, string, string)
	}{
		{name: "codex", run: runCodexHarness},
		{name: "claude", run: runClaudeHarness},
		{name: "dsh", run: runDeepSeekHarness},
	}
	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			proxy := startHarnessProxy(t, routerBase)
			defer proxy.close()
			h.run(t, proxy.url, modelName)
			requireSameSelectedPod(t, testCtx, kthenaNamespace, h.name, proxy.sessionRequestIDs(t))
		})
	}
}

func startHarnessProxy(t *testing.T, routerBase string) *harnessProxy {
	t.Helper()
	target, err := url.Parse(routerBase)
	require.NoError(t, err)

	p := &harnessProxy{}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-request-id") == "" {
			r.Header.Set("x-request-id", "e2e-harness-"+utils.RandomString(16))
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/") {
			stripHarnessTools(r)
			if session := harnessSessionHeader(r); session != "" {
				p.add(r.Header.Get("x-request-id"), session)
			}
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

func (p *harnessProxy) close() {
	if p != nil && p.shutdown != nil {
		p.shutdown()
	}
}

func (p *harnessProxy) add(id, session string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, harnessRequest{id: id, session: session})
}

func (p *harnessProxy) sessionRequestIDs(t *testing.T) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	session := ""
	for _, req := range p.reqs {
		if session == "" {
			session = req.session
		}
		require.Equal(t, session, req.session)
		ids = append(ids, req.id)
	}
	return ids
}

func stripHarnessTools(r *http.Request) {
	if r.Body == nil {
		return
	}
	raw, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		r.Body = io.NopCloser(bytes.NewReader(nil))
		return
	}
	body := raw
	var payload map[string]json.RawMessage
	if json.Unmarshal(raw, &payload) == nil {
		delete(payload, "tools")
		delete(payload, "tool_choice")
		if rewritten, marshalErr := json.Marshal(payload); marshalErr == nil {
			body = rewritten
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.Header.Del("Transfer-Encoding")
}

func harnessSessionHeader(r *http.Request) string {
	for _, name := range []string{"thread-id", "x-claude-code-session-id", "x-deepseek-harness-session-id"} {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

func requireSameSelectedPod(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace, harness string, ids []string) {
	t.Helper()
	require.GreaterOrEqual(t, len(ids), 2, "%s must send at least two requests with the same session id", harness)

	var pods map[string]string
	require.Eventually(t, func() bool {
		pods = selectedPodsByRequestID(t, testCtx, kthenaNamespace, ids)
		return len(pods) == len(ids)
	}, 45*time.Second, 300*time.Millisecond, "selected_pod missing for %s requests", harness)

	first := pods[ids[0]]
	require.NotEmpty(t, first)
	for _, id := range ids[1:] {
		require.Equal(t, first, pods[id], "%s requests must stick to one pod", harness)
	}
}

func selectedPodsByRequestID(t *testing.T, testCtx *routercontext.RouterTestContext, kthenaNamespace string, ids []string) map[string]string {
	t.Helper()
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	found := map[string]string{}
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
	return found
}

func harnessBinary(t *testing.T, name string) string {
	t.Helper()
	prefix := strings.TrimSpace(os.Getenv("E2E_HARNESS_PREFIX"))
	if prefix == "" {
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		prefix = filepath.Join(home, ".local")
	}
	bin := filepath.Join(prefix, "bin", name)
	_, err := os.Stat(bin)
	require.NoError(t, err, "%s must be installed by test/e2e/install-harnesses.sh", name)
	return bin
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

	env := append(os.Environ(), "CODEX_HOME="+home, "KTHENA_API_KEY=e2e")
	cmd := exec.Command(harnessBinary(t, "codex"), "exec", "--skip-git-repo-check", "--json",
		"-m", modelName, "-c", `model_reasoning_effort="low"`, "-c", "agents.enabled=false",
		"-C", work, "-s", "read-only", "-c", `approval_policy="never"`, harnessPrompt)
	cmd.Dir = work
	cmd.Env = env
	runHarnessCommand(t, cmd, 2*time.Minute)

	resume := exec.Command(harnessBinary(t, "codex"), "exec", "resume", "--last", "--skip-git-repo-check", "--json",
		"-m", modelName, "-c", `model_reasoning_effort="low"`, "-c", "agents.enabled=false",
		"-c", `approval_policy="never"`, harnessPrompt)
	resume.Dir = work
	resume.Env = env
	runHarnessCommand(t, resume, 2*time.Minute)
}

func runClaudeHarness(t *testing.T, proxyURL, modelName string) {
	t.Helper()
	configDir := t.TempDir()
	work := t.TempDir()
	for i := 0; i < 2; i++ {
		args := []string{"-p", harnessPrompt, "--model", modelName, "--output-format", "json",
			"--max-turns", "3", "--permission-mode", "acceptEdits", "--allowedTools", ""}
		if i == 1 {
			args = append([]string{"--continue"}, args...)
		}
		cmd := exec.Command(harnessBinary(t, "claude"), args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(),
			"CLAUDE_CONFIG_DIR="+configDir,
			"ANTHROPIC_BASE_URL="+proxyURL,
			"ANTHROPIC_API_KEY=e2e",
			"ANTHROPIC_AUTH_TOKEN=e2e",
			"ANTHROPIC_MODEL="+modelName,
		)
		runHarnessCommand(t, cmd, 2*time.Minute)
	}
}

func runDeepSeekHarness(t *testing.T, proxyURL, modelName string) {
	t.Helper()
	home := t.TempDir()
	patch := filepath.Join(home, "model.yml")
	body := fmt.Sprintf("- id: agent-default-model\n  config:\n    provider: deepseek-official\n    model: %s\n", modelName)
	require.NoError(t, os.WriteFile(patch, []byte(body), 0o600))

	cmd := exec.Command(harnessBinary(t, "dsh"), "--profile", "headless", "--patch", patch, "--approval-policy", "never", harnessPrompt)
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
		waitErr := <-done
		t.Fatalf("%s timed out after %s: %v\nstdout:\n%s\nstderr:\n%s", cmd.Path, timeout, waitErr, stdout.String(), stderr.String())
	}
}
