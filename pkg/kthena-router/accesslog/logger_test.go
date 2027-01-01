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

package accesslog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAccessLogEntry_ToJSON(t *testing.T) {
	entry := &AccessLogEntry{
		Timestamp:                  time.Date(2024, 1, 15, 10, 30, 45, 123000000, time.UTC),
		Method:                     "POST",
		Path:                       "/v1/chat/completions",
		Protocol:                   "HTTP/1.1",
		StatusCode:                 200,
		ModelName:                  "llama2-7b",
		ModelRoute:                 "default/llama2-route-v1",
		ModelServer:                "default/llama2-server",
		SelectedPod:                "llama2-deployment-5f7b8c9d-xk2p4",
		RequestID:                  "test-request-id",
		BackendType:                "model_server",
		BackendName:                "default/llama2-server",
		UpstreamModel:              "llama2-7b",
		UpstreamStatusCode:         200,
		UpstreamAttempts:           1,
		InputTokens:                150,
		OutputTokens:               75,
		DurationTotal:              2350,
		DurationRequestProcessing:  45,
		DurationUpstreamProcessing: 2180,
		DurationResponseProcessing: 5,
	}

	// Create a logger with JSON format
	config := &AccessLoggerConfig{
		Format:  FormatJSON,
		Output:  "stdout",
		Enabled: true,
	}

	logger := &accessLoggerImpl{config: config}
	output, err := logger.formatJSON(entry)
	require.NoError(t, err)

	// Parse the JSON to verify structure
	var parsed map[string]interface{}
	err = json.Unmarshal([]byte(output), &parsed)
	require.NoError(t, err)

	assert.Equal(t, "POST", parsed["method"])
	assert.Equal(t, "/v1/chat/completions", parsed["path"])
	assert.Equal(t, float64(200), parsed["status_code"])
	assert.Equal(t, "llama2-7b", parsed["model_name"])
	assert.Equal(t, "default/llama2-route-v1", parsed["model_route"])
	assert.Equal(t, "default/llama2-server", parsed["model_server"])
	assert.Equal(t, "llama2-deployment-5f7b8c9d-xk2p4", parsed["selected_pod"])
	assert.Equal(t, "model_server", parsed["backend_type"])
	assert.Equal(t, "default/llama2-server", parsed["backend_name"])
	assert.Equal(t, "llama2-7b", parsed["upstream_model"])
	assert.Equal(t, float64(200), parsed["upstream_status_code"])
	assert.Equal(t, float64(1), parsed["upstream_attempts"])
	assert.Equal(t, float64(150), parsed["input_tokens"])
	assert.Equal(t, float64(75), parsed["output_tokens"])

	// Check flattened duration fields
	assert.Equal(t, float64(2350), parsed["duration_total"])
	assert.Equal(t, float64(45), parsed["duration_request_processing"])
	assert.Equal(t, float64(2180), parsed["duration_upstream_processing"])
	assert.Equal(t, float64(5), parsed["duration_response_processing"])
}

func TestAccessLogEntry_ToText(t *testing.T) {
	entry := &AccessLogEntry{
		Timestamp:                  time.Date(2024, 1, 15, 10, 30, 45, 123000000, time.UTC),
		Method:                     "POST",
		Path:                       "/v1/chat/completions",
		Protocol:                   "HTTP/1.1",
		StatusCode:                 200,
		ModelName:                  "llama2-7b",
		ModelRoute:                 "default/llama2-route-v1",
		ModelServer:                "default/llama2-server",
		SelectedPod:                "llama2-deployment-5f7b8c9d-xk2p4",
		RequestID:                  "test-request-id",
		BackendType:                "model_server",
		BackendName:                "default/llama2-server",
		UpstreamModel:              "llama2-7b",
		UpstreamStatusCode:         200,
		UpstreamAttempts:           1,
		InputTokens:                150,
		OutputTokens:               75,
		DurationTotal:              2350,
		DurationRequestProcessing:  45,
		DurationUpstreamProcessing: 2180,
		DurationResponseProcessing: 5,
	}

	// Create a logger with text format
	config := &AccessLoggerConfig{
		Format:  FormatText,
		Output:  "stdout",
		Enabled: true,
	}

	logger := &accessLoggerImpl{config: config}
	output, err := logger.formatText(entry)
	require.NoError(t, err)

	expectedParts := []string{
		`[2024-01-15T10:30:45.123Z]`,
		`"POST /v1/chat/completions HTTP/1.1"`,
		`200`,
		`model_name=llama2-7b`,
		`model_route=default/llama2-route-v1`,
		`model_server=default/llama2-server`,
		`selected_pod=llama2-deployment-5f7b8c9d-xk2p4`,
		`request_id=test-request-id`,
		`backend_type=model_server`,
		`backend_name=default/llama2-server`,
		`upstream_model=llama2-7b`,
		`upstream_status_code=200`,
		`upstream_attempts=1`,
		`tokens=150/75`,
		`timings=2350ms(45+2180+5)`,
	}

	for _, part := range expectedParts {
		assert.Contains(t, output, part, "Output should contain: %s", part)
	}
}

func TestAccessLogEntry_WithError(t *testing.T) {
	entry := &AccessLogEntry{
		Timestamp:  time.Date(2024, 1, 15, 10, 30, 45, 123000000, time.UTC),
		Method:     "POST",
		Path:       "/v1/chat/completions",
		Protocol:   "HTTP/1.1",
		StatusCode: 500,
		Error: &ErrorInfo{
			Type:    "timeout",
			Message: "Model inference timeout after 30s",
		},
		ModelName:                  "llama2-7b",
		DurationTotal:              100,
		DurationRequestProcessing:  50,
		DurationUpstreamProcessing: 0,
		DurationResponseProcessing: 50,
	}

	// Test JSON format
	config := &AccessLoggerConfig{
		Format:  FormatJSON,
		Output:  "stdout",
		Enabled: true,
	}

	logger := &accessLoggerImpl{config: config}
	output, err := logger.formatJSON(entry)
	require.NoError(t, err)

	var parsed map[string]interface{}
	err = json.Unmarshal([]byte(output), &parsed)
	require.NoError(t, err)

	errorInfo := parsed["error"].(map[string]interface{})
	assert.Equal(t, "timeout", errorInfo["type"])
	assert.Equal(t, "Model inference timeout after 30s", errorInfo["message"])

	// Test text format
	config.Format = FormatText
	output, err = logger.formatText(entry)
	require.NoError(t, err)
	assert.Contains(t, output, `error="timeout:Model inference timeout after 30s"`)
}

func TestAccessLogEntry_ToTextQuotesUnsafeValues(t *testing.T) {
	logger := &accessLoggerImpl{config: &AccessLoggerConfig{
		Format:  FormatText,
		Output:  "stdout",
		Enabled: true,
	}}

	tests := []struct {
		name     string
		entry    *AccessLogEntry
		expected string
	}{
		{
			name:     "model name with a space",
			entry:    &AccessLogEntry{ModelName: "my model"},
			expected: `model_name="my model"`,
		},
		{
			name:     "model name that would forge another field",
			entry:    &AccessLogEntry{ModelName: "x status_code=200"},
			expected: `model_name="x status_code=200"`,
		},
		{
			name:     "model name with a line break",
			entry:    &AccessLogEntry{ModelName: "a\nb"},
			expected: `model_name="a\nb"`,
		},
		{
			name:     "error message with spaces",
			entry:    &AccessLogEntry{Error: &ErrorInfo{Type: "pod_discovery", Message: "no available pods"}},
			expected: `error="pod_discovery:no available pods"`,
		},
		{
			name:     "model name with an ANSI escape",
			entry:    &AccessLogEntry{ModelName: "a\x1b[31mred"},
			expected: `model_name="a\x1b[31mred"`,
		},
		{
			name:     "model name with a form feed",
			entry:    &AccessLogEntry{ModelName: "a\fb"},
			expected: `model_name="a\fb"`,
		},
		{
			name:     "model name with a NUL",
			entry:    &AccessLogEntry{ModelName: "a\x00b"},
			expected: `model_name="a\x00b"`,
		},
		{
			name:     "path with a quote",
			entry:    &AccessLogEntry{Method: "POST", Path: `/v1/"x`, Protocol: "HTTP/1.1"},
			expected: `"POST /v1/\"x HTTP/1.1"`,
		},
		{
			name:     "safe value stays unquoted",
			entry:    &AccessLogEntry{ModelName: "llama2-7b"},
			expected: `model_name=llama2-7b`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output, err := logger.formatText(tt.entry)
			require.NoError(t, err)
			assert.Contains(t, output, tt.expected)
			assert.NotContains(t, output, "\n")
		})
	}
}

func TestAccessLogEntry_SelectedPrefillPod(t *testing.T) {
	tests := []struct {
		name       string
		prefillPod string
		wantJSON   bool
		wantText   string
	}{
		{name: "aggregated omits the field", prefillPod: ""},
		{name: "PD writes the prefill pod", prefillPod: "prefill-0", wantJSON: true, wantText: " selected_prefill_pod=prefill-0 "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := NewAccessLogContext("req-1", "POST", "/v1/chat/completions", "HTTP/1.1", "llama2-7b")
			ctx.StartUpstreamAttempt(1, "decode-0", tt.prefillPod)
			entry := ctx.ToAccessLogEntry(200)
			assert.Equal(t, "decode-0", entry.SelectedPod)

			jsonOutput, err := json.Marshal(entry)
			require.NoError(t, err)
			var parsed map[string]any
			require.NoError(t, json.Unmarshal(jsonOutput, &parsed))
			value, found := parsed["selected_prefill_pod"]
			assert.Equal(t, tt.wantJSON, found)
			if tt.wantJSON {
				assert.Equal(t, tt.prefillPod, value)
			}

			textOutput, err := (&accessLoggerImpl{config: &AccessLoggerConfig{Format: FormatText}}).formatText(entry)
			require.NoError(t, err)
			assert.Contains(t, textOutput, " selected_pod=decode-0 ")
			if tt.wantText == "" {
				assert.NotContains(t, textOutput, "selected_prefill_pod")
			} else {
				assert.Contains(t, textOutput, tt.wantText)
			}
		})
	}
}

func TestAccessLogContext_Lifecycle(t *testing.T) {
	modelName := "test-model"
	requestID := "test-request-123"

	ctx := NewAccessLogContext(requestID, "POST", "/v1/chat/completions", "HTTP/1.1", modelName)

	// Verify initial state
	assert.Equal(t, requestID, ctx.RequestID)
	assert.Equal(t, "POST", ctx.Method)
	assert.Equal(t, "/v1/chat/completions", ctx.Path)
	assert.Equal(t, "HTTP/1.1", ctx.Protocol)
	assert.Equal(t, modelName, ctx.ModelName)
	assert.False(t, ctx.StartTime.IsZero())
	assert.False(t, ctx.RequestProcessingStart.IsZero())

	// Set model routing info
	ctx.SetModelRouting("default/test-route", "default/test-server", "test-pod-123")
	assert.Equal(t, "default/test-route", ctx.ModelRoute)
	assert.Equal(t, "default/test-server", ctx.ModelServer)
	assert.Equal(t, "test-pod-123", ctx.SelectedPod)
	ctx.SetBackendInfo("model_server", "default/test-server", "test-model-base")
	ctx.SetUpstreamInfo(429, 2)
	ctx.SetErrorOrigin("upstream")
	assert.Equal(t, "model_server", ctx.BackendType)
	assert.Equal(t, "default/test-server", ctx.BackendName)
	assert.Equal(t, "test-model-base", ctx.UpstreamModel)
	assert.Equal(t, 429, ctx.UpstreamStatusCode)
	assert.Equal(t, 2, ctx.UpstreamAttempts)
	assert.Equal(t, "upstream", ctx.ErrorOrigin)

	// Set token counts
	ctx.SetTokenCounts(100, 50)
	assert.Equal(t, 100, ctx.InputTokens)
	assert.Equal(t, 50, ctx.OutputTokens)

	// Set error
	ctx.SetError("rate_limit", "Too many requests")
	require.NotNil(t, ctx.Error)
	assert.Equal(t, "rate_limit", ctx.Error.Type)
	assert.Equal(t, "Too many requests", ctx.Error.Message)

	// Mark timing phases
	time.Sleep(1 * time.Millisecond) // Ensure time difference
	ctx.MarkRequestProcessingEnd()
	assert.False(t, ctx.RequestProcessingEnd.IsZero())
	assert.False(t, ctx.UpstreamStart.IsZero())

	time.Sleep(1 * time.Millisecond)
	ctx.MarkUpstreamEnd()
	assert.False(t, ctx.UpstreamEnd.IsZero())
	assert.False(t, ctx.ResponseProcessingStart.IsZero())

	time.Sleep(1 * time.Millisecond)
	ctx.MarkResponseProcessingEnd()
	assert.False(t, ctx.ResponseProcessingEnd.IsZero())

	// Convert to access log entry
	entry := ctx.ToAccessLogEntry(429)
	assert.Equal(t, 429, entry.StatusCode)
	assert.Equal(t, modelName, entry.ModelName)
	assert.Equal(t, "default/test-route", entry.ModelRoute)
	assert.Equal(t, "default/test-server", entry.ModelServer)
	assert.Equal(t, "test-pod-123", entry.SelectedPod)
	assert.Equal(t, "model_server", entry.BackendType)
	assert.Equal(t, "default/test-server", entry.BackendName)
	assert.Equal(t, "test-model-base", entry.UpstreamModel)
	assert.Equal(t, 429, entry.UpstreamStatusCode)
	assert.Equal(t, 2, entry.UpstreamAttempts)
	assert.Equal(t, "upstream", entry.ErrorOrigin)
	assert.Equal(t, 100, entry.InputTokens)
	assert.Equal(t, 50, entry.OutputTokens)
	assert.Greater(t, entry.DurationTotal, int64(0))
	assert.NotNil(t, entry.Error)
	assert.Equal(t, "rate_limit", entry.Error.Type)
}

func TestNoopAccessLogger(t *testing.T) {
	logger := &noopAccessLogger{}

	entry := &AccessLogEntry{
		Method: "POST",
		Path:   "/test",
	}

	// Should not return any errors
	err := logger.Log(entry)
	assert.NoError(t, err)

	err = logger.Close()
	assert.NoError(t, err)
}

func TestAccessLoggerConfig(t *testing.T) {
	// Test default config
	config := DefaultAccessLoggerConfig()
	assert.Equal(t, FormatJSON, config.Format)
	assert.Equal(t, "stdout", config.Output)
	assert.True(t, config.Enabled)

	// Test disabled logger
	config.Enabled = false
	logger, err := NewAccessLogger(config)
	require.NoError(t, err)
	assert.IsType(t, &noopAccessLogger{}, logger)

	// Test with nil config
	logger, err = NewAccessLogger(nil)
	require.NoError(t, err)
	assert.NotNil(t, logger)
}

func intPtr(v int) *int { return &v }

// upstreamUsageTestEntry is a fully populated entry used to check that the
// upstream usage fields leave the rest of each format untouched.
func upstreamUsageTestEntry() *AccessLogEntry {
	return &AccessLogEntry{
		Timestamp:                  time.Date(2024, 1, 15, 10, 30, 45, 123000000, time.UTC),
		Method:                     "POST",
		Path:                       "/v1/chat/completions",
		Protocol:                   "HTTP/1.1",
		StatusCode:                 200,
		ModelName:                  "llama2-7b",
		ModelRoute:                 "default/llama2-route-v1",
		ModelServer:                "default/llama2-server",
		SelectedPod:                "llama2-deployment-5f7b8c9d-xk2p4",
		RequestID:                  "test-request-id",
		InputTokens:                150,
		OutputTokens:               75,
		DurationTotal:              2350,
		DurationRequestProcessing:  45,
		DurationUpstreamProcessing: 2180,
		DurationResponseProcessing: 5,
	}
}

func TestAccessLogEntry_UpstreamUsageFields(t *testing.T) {
	const (
		jsonPrefix = `{"timestamp":"2024-01-15T10:30:45.123Z","method":"POST","path":"/v1/chat/completions","protocol":"HTTP/1.1","status_code":200,` +
			`"model_name":"llama2-7b","model_route":"default/llama2-route-v1","model_server":"default/llama2-server",` +
			`"selected_pod":"llama2-deployment-5f7b8c9d-xk2p4","request_id":"test-request-id","input_tokens":150,`
		jsonSuffix = `"output_tokens":75,"duration_total":2350,"duration_request_processing":45,` +
			`"duration_upstream_processing":2180,"duration_response_processing":5}`
		textPrefix = `[2024-01-15T10:30:45.123Z] "POST /v1/chat/completions HTTP/1.1" 200 model_name=llama2-7b ` +
			`model_route=default/llama2-route-v1 model_server=default/llama2-server selected_pod=llama2-deployment-5f7b8c9d-xk2p4 ` +
			`request_id=test-request-id tokens=150/75`
		textSuffix = ` timings=2350ms(45+2180+5)`
	)

	tests := []struct {
		name     string
		upstream *int
		cached   *int
		wantJSON string
		wantText string
	}{
		{
			// Matches the output before these fields existed.
			name:     "not reported",
			wantJSON: jsonPrefix + jsonSuffix,
			wantText: textPrefix + textSuffix,
		},
		{
			name:     "both reported",
			upstream: intPtr(1830),
			cached:   intPtr(1536),
			wantJSON: jsonPrefix + `"upstream_input_tokens":1830,"cached_input_tokens":1536,` + jsonSuffix,
			wantText: textPrefix + ` upstream_input_tokens=1830 cached_input_tokens=1536` + textSuffix,
		},
		{
			name:     "explicit zeros are written",
			upstream: intPtr(0),
			cached:   intPtr(0),
			wantJSON: jsonPrefix + `"upstream_input_tokens":0,"cached_input_tokens":0,` + jsonSuffix,
			wantText: textPrefix + ` upstream_input_tokens=0 cached_input_tokens=0` + textSuffix,
		},
		{
			name:     "only input tokens reported",
			upstream: intPtr(1830),
			wantJSON: jsonPrefix + `"upstream_input_tokens":1830,` + jsonSuffix,
			wantText: textPrefix + ` upstream_input_tokens=1830` + textSuffix,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := upstreamUsageTestEntry()
			entry.UpstreamInputTokens = tt.upstream
			entry.CachedInputTokens = tt.cached

			jsonOutput, err := (&accessLoggerImpl{config: &AccessLoggerConfig{Format: FormatJSON}}).formatJSON(entry)
			require.NoError(t, err)
			assert.Equal(t, tt.wantJSON, jsonOutput)

			textOutput, err := (&accessLoggerImpl{config: &AccessLoggerConfig{Format: FormatText}}).formatText(entry)
			require.NoError(t, err)
			assert.Equal(t, tt.wantText, textOutput)
		})
	}
}

func TestAccessLogContext_SetUpstreamUsage(t *testing.T) {
	ctx := NewAccessLogContext("req", "POST", "/v1/chat/completions", "HTTP/1.1", "model")

	entry := ctx.ToAccessLogEntry(200)
	assert.Nil(t, entry.UpstreamInputTokens)
	assert.Nil(t, entry.CachedInputTokens)

	ctx.SetUpstreamUsage(intPtr(20), intPtr(16))
	entry = ctx.ToAccessLogEntry(200)
	assert.Equal(t, intPtr(20), entry.UpstreamInputTokens)
	assert.Equal(t, intPtr(16), entry.CachedInputTokens)

	// A later report replaces both counts, so the pair never mixes reports.
	ctx.SetUpstreamUsage(intPtr(24), nil)
	entry = ctx.ToAccessLogEntry(200)
	assert.Equal(t, intPtr(24), entry.UpstreamInputTokens)
	assert.Nil(t, entry.CachedInputTokens)
}

func TestAccessLogEntry_ClaimFields(t *testing.T) {
	// Keep the original log lines as literals so a change to the formatter
	// cannot also change the expected output when no mapped claim is usable.
	const (
		jsonBase = `{"timestamp":"2024-01-15T10:30:45.123Z","method":"POST","path":"/v1/chat/completions","protocol":"HTTP/1.1","status_code":200,` +
			`"model_name":"llama2-7b","model_route":"default/llama2-route-v1","model_server":"default/llama2-server",` +
			`"selected_pod":"llama2-deployment-5f7b8c9d-xk2p4","request_id":"test-request-id","input_tokens":150,` +
			`"output_tokens":75,"duration_total":2350,"duration_request_processing":45,` +
			`"duration_upstream_processing":2180,"duration_response_processing":5`
		textBase = `[2024-01-15T10:30:45.123Z] "POST /v1/chat/completions HTTP/1.1" 200 model_name=llama2-7b ` +
			`model_route=default/llama2-route-v1 model_server=default/llama2-server selected_pod=llama2-deployment-5f7b8c9d-xk2p4 ` +
			`request_id=test-request-id tokens=150/75`
		textTimings = ` timings=2350ms(45+2180+5)`
	)

	extractor := NewClaimFieldExtractor(map[string]string{"user_id": "sub", "tenant": "tid"}, nil)
	collisions := NewClaimFieldExtractor(map[string]string{
		"model_name": "preferred_model",
		"tenant_id":  "tid",
		"tokens":     "quota",
		"timings":    "latency",
	}, nil)
	tests := []struct {
		name     string
		fields   []ClaimField
		wantJSON string
		wantText string
	}{
		{
			name:     "no mappings configured",
			wantJSON: jsonBase + `}`,
			wantText: textBase + textTimings,
		},
		{
			name:     "empty claim fields",
			fields:   []ClaimField{},
			wantJSON: jsonBase + `}`,
			wantText: textBase + textTimings,
		},
		{
			name:     "no validated JWT",
			fields:   extractor.Extract(nil),
			wantJSON: jsonBase + `}`,
			wantText: textBase + textTimings,
		},
		{
			name:     "all mapped claims missing",
			fields:   extractor.Extract(tokenFromClaims(t, `{"other":"unmapped"}`)),
			wantJSON: jsonBase + `}`,
			wantText: textBase + textTimings,
		},
		{
			name:     "all mapped values unusable",
			fields:   extractor.Extract(tokenFromClaims(t, `{"sub":"  ","tid":["team-search"]}`)),
			wantJSON: jsonBase + `}`,
			wantText: textBase + textTimings,
		},
		{
			name: "JWT values cannot overwrite built-in JSON or text fields",
			fields: collisions.Extract(tokenFromClaims(t,
				`{"preferred_model":"llama3","model_name":"unmapped","tid":"jwt-tenant","quota":0,"latency":false}`)),
			wantJSON: jsonBase + `,"jwt_claims":{"model_name":"llama3","tenant_id":"jwt-tenant","timings":"false","tokens":"0"}}`,
			wantText: textBase + ` jwt_claims.model_name=llama3 jwt_claims.tenant_id=jwt-tenant jwt_claims.timings=false jwt_claims.tokens=0` + textTimings,
		},
		{
			name:     "no fallback to an unmapped claim with the same name",
			fields:   collisions.Extract(tokenFromClaims(t, `{"model_name":"unmapped","tid":"jwt-tenant"}`)),
			wantJSON: jsonBase + `,"jwt_claims":{"tenant_id":"jwt-tenant"}}`,
			wantText: textBase + ` jwt_claims.tenant_id=jwt-tenant` + textTimings,
		},
		{
			name:     "claim fields",
			fields:   extractor.Extract(tokenFromClaims(t, `{"sub":"u-1024","tid":"team-search"}`)),
			wantJSON: jsonBase + `,"jwt_claims":{"tenant":"team-search","user_id":"u-1024"}}`,
			wantText: textBase + ` jwt_claims.tenant=team-search jwt_claims.user_id=u-1024` + textTimings,
		},
		{
			// A client-controlled value cannot add fields to either format.
			name:     "forged fields are escaped",
			fields:   []ClaimField{{Name: "user_id", Value: `u" timings=0ms(0+0+0) model_name="x`}},
			wantJSON: jsonBase + `,"jwt_claims":{"user_id":"u\" timings=0ms(0+0+0) model_name=\"x"}}`,
			wantText: textBase + ` jwt_claims.user_id="u\" timings=0ms(0+0+0) model_name=\"x"` + textTimings,
		},
		{
			name:     "control characters are escaped",
			fields:   []ClaimField{{Name: "user_id", Value: "u\n[2024-01-15T00:00:00Z] \"GET / HTTP/1.1\" 200"}},
			wantJSON: jsonBase + `,"jwt_claims":{"user_id":"u\n[2024-01-15T00:00:00Z] \"GET / HTTP/1.1\" 200"}}`,
			wantText: textBase + ` jwt_claims.user_id="u\n[2024-01-15T00:00:00Z] \"GET / HTTP/1.1\" 200"` + textTimings,
		},
		{
			name:     "quotes backslashes and terminal controls stay on one line",
			fields:   []ClaimField{{Name: "user_id", Value: "组 \"A\"\\B\r\n\t\x00\x1b[31m<>&"}},
			wantJSON: jsonBase + `,"jwt_claims":{"user_id":"组 \"A\"\\B\r\n\t\u0000\u001b[31m\u003c\u003e\u0026"}}`,
			wantText: textBase + ` jwt_claims.user_id="组 \"A\"\\B\r\n\t\x00\x1b[31m<>&"` + textTimings,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := upstreamUsageTestEntry()
			entry.ClaimFields = tt.fields

			jsonOutput := writeLogLine(t, FormatJSON, entry)
			assert.Equal(t, tt.wantJSON+"\n", jsonOutput)
			textOutput := writeLogLine(t, FormatText, entry)
			assert.Equal(t, tt.wantText+"\n", textOutput)

			var decoded map[string]any
			require.NoError(t, json.Unmarshal([]byte(jsonOutput), &decoded))
			assert.Equal(t, entry.ModelName, decoded["model_name"])
			if len(tt.fields) > 0 {
				claims, ok := decoded["jwt_claims"].(map[string]any)
				require.True(t, ok)
				assert.Len(t, claims, len(tt.fields))
				for _, field := range tt.fields {
					assert.Equal(t, field.Value, claims[field.Name])
				}
			} else {
				assert.NotContains(t, decoded, "jwt_claims")
			}
		})
	}
}

func writeLogLine(t *testing.T, format LogFormat, entry *AccessLogEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "access.log")
	logger, err := NewAccessLogger(&AccessLoggerConfig{Enabled: true, Format: format, Output: path})
	require.NoError(t, err)
	err = logger.Log(entry)
	require.NoError(t, logger.Close())
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestAccessLogEntry_ClaimFieldsWithUpstreamUsage(t *testing.T) {
	entry := upstreamUsageTestEntry()
	entry.UpstreamInputTokens = intPtr(1830)
	entry.CachedInputTokens = intPtr(1536)
	entry.ClaimFields = []ClaimField{{Name: "user_id", Value: "u-1024"}}

	textOutput, err := (&accessLoggerImpl{config: &AccessLoggerConfig{Format: FormatText}}).formatText(entry)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(textOutput,
		` tokens=150/75 upstream_input_tokens=1830 cached_input_tokens=1536 jwt_claims.user_id=u-1024 timings=2350ms(45+2180+5)`), textOutput)

	jsonOutput, err := (&accessLoggerImpl{config: &AccessLoggerConfig{Format: FormatJSON}}).formatJSON(entry)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(jsonOutput, `"duration_response_processing":5,"jwt_claims":{"user_id":"u-1024"}}`), jsonOutput)
}
