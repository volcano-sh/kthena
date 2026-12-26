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

package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/pkg/kthena-router/accesslog"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

type selectedBackend struct {
	pod         string
	modelServer string
}

// SelectedPodAfterChatURLHeaders sends a chat request and reads selected_pod from router logs.
func SelectedPodAfterChatURLHeaders(t *testing.T, kube kubernetes.Interface, kthenaNamespace, url, modelName string, messages []ChatMessage, extra map[string]string) string {
	t.Helper()
	return selectedBackendAfterChatURLHeaders(t, kube, kthenaNamespace, url, modelName, messages, extra, DefaultChatMaxTokens).pod
}

// SelectedPodAfterChatURLMaxTokens is SelectedPodAfterChatURLHeaders with the
// request's max_tokens. Echo-mode mocks reject prompts longer than max_tokens.
func SelectedPodAfterChatURLMaxTokens(t *testing.T, kube kubernetes.Interface, kthenaNamespace, url, modelName string, messages []ChatMessage, maxTokens int) string {
	t.Helper()
	return selectedBackendAfterChatURLHeaders(t, kube, kthenaNamespace, url, modelName, messages, nil, maxTokens).pod
}

func selectedBackendAfterChatURLHeaders(t *testing.T, kube kubernetes.Interface, kthenaNamespace, url, modelName string, messages []ChatMessage, extra map[string]string, maxTokens int) selectedBackend {
	t.Helper()
	requestID := "e2e-router-" + RandomString(16)
	headers := map[string]string{"x-request-id": requestID}
	for k, v := range extra {
		headers[k] = v
	}
	_ = checkChatCompletions(t, url, modelName, messages, headers, maxTokens)

	ctx := context.Background()
	deadline := time.Now().Add(45 * time.Second)
	tailLines := int64(4000)
	for time.Now().Before(deadline) {
		for _, pod := range GetReadyRouterPods(t, kube, kthenaNamespace) {
			tl := tailLines
			raw, err := kube.CoreV1().Pods(kthenaNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{TailLines: &tl}).Do(ctx).Raw()
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(raw), "\n") {
				if backend := selectedBackendFromAccessLogLine(line, requestID); backend.pod != "" {
					return backend
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	require.Failf(t, "selected_pod not found in router access logs", "request_id=%s", requestID)
	return selectedBackend{}
}

func selectedBackendFromAccessLogLine(line, requestID string) selectedBackend {
	entry, ok := ParseRouterAccessLogLine([]byte(line))
	// Only the router's top-level fields identify the request and backend.
	// Searching the raw line would also match names inside jwt_claims.
	if !ok || entry.RequestID != requestID || entry.SelectedPod == "" {
		return selectedBackend{}
	}
	return selectedBackend{pod: entry.SelectedPod, modelServer: entry.ModelServer}
}

// ParseRouterAccessLogLine parses either supported Router access-log format.
func ParseRouterAccessLogLine(line []byte) (accesslog.AccessLogEntry, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return accesslog.AccessLogEntry{}, false
	}
	if line[0] == '{' {
		var entry accesslog.AccessLogEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return accesslog.AccessLogEntry{}, false
		}
		return entry, isRouterAccessLogEntry(entry)
	}
	return parseTextRouterAccessLog(string(line))
}

func parseTextRouterAccessLog(line string) (accesslog.AccessLogEntry, bool) {
	closingBracket := strings.IndexByte(line, ']')
	firstQuote := strings.IndexByte(line, '"')
	if closingBracket < 1 || firstQuote < closingBracket {
		return accesslog.AccessLogEntry{}, false
	}
	secondQuoteOffset := strings.IndexByte(line[firstQuote+1:], '"')
	if secondQuoteOffset < 0 {
		return accesslog.AccessLogEntry{}, false
	}
	secondQuote := firstQuote + 1 + secondQuoteOffset

	requestFields := strings.Fields(line[firstQuote+1 : secondQuote])
	status, rest, _ := strings.Cut(strings.TrimSpace(line[secondQuote+1:]), " ")
	statusCode, err := strconv.Atoi(status)
	if err != nil || len(requestFields) != 3 {
		return accesslog.AccessLogEntry{}, false
	}
	fields, ok := parseTextAccessLogFields(rest)
	if !ok {
		return accesslog.AccessLogEntry{}, false
	}
	entry := accesslog.AccessLogEntry{
		Method:        requestFields[0],
		Path:          requestFields[1],
		Protocol:      requestFields[2],
		StatusCode:    statusCode,
		ModelName:     fields["model_name"],
		ModelRoute:    fields["model_route"],
		ModelServer:   fields["model_server"],
		SelectedPod:   fields["selected_pod"],
		RequestID:     fields["request_id"],
		BackendType:   fields["backend_type"],
		BackendName:   fields["backend_name"],
		UpstreamModel: fields["upstream_model"],
		ErrorOrigin:   fields["error_origin"],
		Gateway:       fields["gateway"],
		HTTPRoute:     fields["http_route"],
		InferencePool: fields["inference_pool"],
	}
	entry.Timestamp, _ = time.Parse(time.RFC3339Nano, line[1:closingBracket])
	entry.UpstreamStatusCode, _ = strconv.Atoi(fields["upstream_status_code"])
	entry.UpstreamAttempts, _ = strconv.Atoi(fields["upstream_attempts"])
	if value, ok := fields["tokens"]; ok {
		_, _ = fmt.Sscanf(value, "%d/%d", &entry.InputTokens, &entry.OutputTokens)
	}
	if value, ok := fields["timings"]; ok {
		_, _ = fmt.Sscanf(value, "%dms(%d+%d+%d)",
			&entry.DurationTotal,
			&entry.DurationRequestProcessing,
			&entry.DurationUpstreamProcessing,
			&entry.DurationResponseProcessing,
		)
	}
	if value, ok := fields["error"]; ok {
		errorType, message, _ := strings.Cut(value, ":")
		entry.Error = &accesslog.ErrorInfo{Type: errorType, Message: message}
	}
	return entry, isRouterAccessLogEntry(entry)
}

// Older logs have unquoted error messages with spaces. Only a new key ends
// such a value. A dotted name like jwt_claims.request_id is one complete key.
var nextTextAccessLogField = regexp.MustCompile(` [a-z][a-z0-9_.]*=`)

func parseTextAccessLogFields(rest string) (map[string]string, bool) {
	fields := make(map[string]string)
	for rest != "" {
		key, raw, ok := strings.Cut(rest, "=")
		if !ok {
			return nil, false
		}
		// Consume the full quoted value before looking for another field.
		// A claim may contain spaces, escaped quotes, and key=value text.
		if strings.HasPrefix(raw, `"`) {
			quoted, err := strconv.QuotedPrefix(raw)
			if err != nil {
				return nil, false
			}
			fields[key], err = strconv.Unquote(quoted)
			if err != nil {
				return nil, false
			}
			rest = strings.TrimLeft(raw[len(quoted):], " ")
			continue
		}
		end := len(raw)
		if next := nextTextAccessLogField.FindStringIndex(raw); next != nil {
			end = next[0]
		}
		fields[key] = raw[:end]
		rest = strings.TrimLeft(raw[end:], " ")
	}
	return fields, true
}

func isRouterAccessLogEntry(entry accesslog.AccessLogEntry) bool {
	return entry.Method != "" && entry.Path != "" && entry.Protocol != "" && entry.StatusCode > 0
}
