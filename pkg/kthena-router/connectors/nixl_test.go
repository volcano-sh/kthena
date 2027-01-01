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

package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/volcano-sh/kthena/pkg/kthena-router/accesslog"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
)

func TestNIXLConnectorProxy(t *testing.T) {
	// Test non-streaming request
	t.Run("NonStreamingRequest", func(t *testing.T) {
		connector := NewNIXLConnector()

		// Create a proper test context with a valid HTTP request
		req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req

		reqBody := map[string]interface{}{
			"model":      "test-model",
			"max_tokens": 100,
			"messages": []interface{}{
				map[string]interface{}{
					"role":    "user",
					"content": "test message",
				},
			},
		}

		// The NIXL connector will fail due to network issues (prefill request)
		_, err := connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, nil)
		if err == nil {
			t.Error("Expected NIXL connector Proxy to return error due to network/connection issues")
		}

		// Verify that prefill request was built
		nixlConn := connector.(*NIXLConnector)
		if nixlConn.prefillRequest == nil {
			t.Error("Expected prefill request to be built")
		}

		// Verify prefill request body
		if nixlConn.prefillRequest != nil {
			prefillBody, err := parseRequestBody(nixlConn.prefillRequest)
			if err != nil {
				t.Errorf("Failed to parse prefill request body: %v", err)
			} else {
				// Prefill request should have max_tokens set to 1
				if maxTokens, ok := prefillBody["max_tokens"]; !ok {
					t.Error("Expected prefill request to have max_tokens field")
				} else if maxTokensFloat, ok := maxTokens.(float64); !ok || maxTokensFloat != 1.0 {
					t.Errorf("Expected prefill request max_tokens to be 1, got %v", maxTokens)
				}

				// Prefill request should not have stream field
				if _, hasStream := prefillBody["stream"]; hasStream {
					t.Error("Expected prefill request to not have stream field")
				}

				// Prefill request should not have stream_options field
				if _, hasStreamOptions := prefillBody["stream_options"]; hasStreamOptions {
					t.Error("Expected prefill request to not have stream_options field")
				}

				// Should have kv_transfer_params for NIXL
				if kvTransferParams, ok := prefillBody["kv_transfer_params"]; !ok {
					t.Error("Expected prefill request to have kv_transfer_params field")
				} else if params, isMap := kvTransferParams.(map[string]interface{}); !isMap {
					t.Error("Expected kv_transfer_params to be a map")
				} else {
					// Verify NIXL-specific kv_transfer_params
					if doRemoteDecode, ok := params["do_remote_decode"]; !ok || doRemoteDecode != true {
						t.Errorf("Expected do_remote_decode to be true, got %v", doRemoteDecode)
					}
					if doRemotePrefill, ok := params["do_remote_prefill"]; !ok || doRemotePrefill != false {
						t.Errorf("Expected do_remote_prefill to be false, got %v", doRemotePrefill)
					}
				}

				// Should still have model and messages
				if model, ok := prefillBody["model"]; !ok || model != "test-model" {
					t.Errorf("Expected prefill request to have model 'test-model', got %v", model)
				}
			}
		}

		// Verify decode request body was prepared (but not executed due to prefill failure)
		if nixlConn.decodeRequestBody == nil {
			t.Error("Expected decode request body to be prepared")
		} else {
			fmt.Println("Decode request body:", nixlConn.decodeRequestBody)
			// Non-streaming must not inject top-level include_usage.
			if _, ok := nixlConn.decodeRequestBody["include_usage"]; ok {
				t.Errorf("Expected decode request body to omit include_usage, got %v", nixlConn.decodeRequestBody["include_usage"])
			}
			// Should preserve original max_tokens
			if maxTokens, ok := nixlConn.decodeRequestBody["max_tokens"]; !ok {
				t.Error("Expected decode request body to have max_tokens field")
			} else if maxTokens, ok := maxTokens.(int); !ok || maxTokens != 100 {
				t.Errorf("Expected decode request body max_tokens to be 100, got %v", maxTokens)
			}
		}
	})

	// Test streaming request
	t.Run("StreamingRequest", func(t *testing.T) {
		connector := NewNIXLConnector()

		// Create a proper test context with a valid HTTP request
		req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req

		reqBody := map[string]interface{}{
			"model":      "test-model",
			"stream":     true,
			"max_tokens": 100,
			"messages": []interface{}{
				map[string]interface{}{
					"role":    "user",
					"content": "test message",
				},
			},
		}

		// The NIXL connector will fail due to network issues
		_, err := connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, nil)
		if err == nil {
			t.Error("Expected NIXL connector Proxy to return error due to network/connection issues")
		}

		// Verify that prefill request was built
		nixlConn := connector.(*NIXLConnector)
		if nixlConn.prefillRequest == nil {
			t.Error("Expected prefill request to be built")
		}

		// For streaming requests, verify that token usage context was set
		if val, exists := c.Get(common.TokenUsageKey); !exists || val != true {
			t.Error("Expected token usage to be set in context for streaming request")
		}

		// Verify prefill request body for streaming request
		if nixlConn.prefillRequest != nil {
			prefillBody, err := parseRequestBody(nixlConn.prefillRequest)
			if err != nil {
				t.Errorf("Failed to parse prefill request body: %v", err)
			} else {
				// Prefill request should have max_tokens set to 1
				if maxTokens, ok := prefillBody["max_tokens"]; !ok {
					t.Error("Expected prefill request to have max_tokens field")
				} else if maxTokensFloat, ok := maxTokens.(float64); !ok || maxTokensFloat != 1.0 {
					t.Errorf("Expected prefill request max_tokens to be 1, got %v", maxTokens)
				}

				// Prefill request should not have stream field (removed for prefill)
				if _, hasStream := prefillBody["stream"]; hasStream {
					t.Error("Expected prefill request to not have stream field")
				}

				// Prefill request should not have stream_options field (removed for prefill)
				if _, hasStreamOptions := prefillBody["stream_options"]; hasStreamOptions {
					t.Error("Expected prefill request to not have stream_options field")
				}

				// Should have NIXL-specific kv_transfer_params
				if kvTransferParams, ok := prefillBody["kv_transfer_params"]; !ok {
					t.Error("Expected prefill request to have kv_transfer_params field")
				} else if params, isMap := kvTransferParams.(map[string]interface{}); !isMap {
					t.Error("Expected kv_transfer_params to be a map")
				} else {
					if doRemoteDecode, ok := params["do_remote_decode"]; !ok || doRemoteDecode != true {
						t.Errorf("Expected do_remote_decode to be true, got %v", doRemoteDecode)
					}
				}
			}
		}

		// Verify decode request body
		if nixlConn.decodeRequestBody != nil {
			// Decode request should preserve stream field
			if stream, ok := nixlConn.decodeRequestBody["stream"]; !ok || stream != true {
				t.Errorf("Expected decode request body stream to be true, got %v", stream)
			}
			// Decode request should have stream_options with include_usage added
			if streamOptions, ok := nixlConn.decodeRequestBody["stream_options"]; !ok {
				t.Error("Expected decode request body to have stream_options")
			} else if opts, isMap := streamOptions.(map[string]interface{}); !isMap {
				t.Error("Expected stream_options to be a map")
			} else if includeUsage, ok := opts["include_usage"]; !ok || includeUsage != true {
				t.Errorf("Expected stream_options include_usage to be true, got %v", includeUsage)
			}
		}
	})

	// Test streaming request with existing stream_options
	t.Run("StreamingRequestWithStreamOptions", func(t *testing.T) {
		connector := NewNIXLConnector()

		// Create a proper test context with a valid HTTP request
		req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req

		reqBody := map[string]interface{}{
			"model":  "test-model",
			"stream": true,
			"stream_options": map[string]interface{}{
				"include_usage": true,
			},
			"max_tokens": 100,
			"messages": []interface{}{
				map[string]interface{}{
					"role":    "user",
					"content": "test message",
				},
			},
		}

		// The NIXL connector will fail due to network issues
		_, err := connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, nil)
		if err == nil {
			t.Error("Expected NIXL connector Proxy to return error due to network/connection issues")
		}

		// For streaming requests with existing stream_options, token usage should not be added to context
		if val, exists := c.Get(common.TokenUsageKey); exists && val == true {
			t.Error("Did not expect token usage to be set in context when stream_options already exists")
		}

		// Verify decode request body preserves existing stream_options
		nixlConn := connector.(*NIXLConnector)
		if nixlConn.decodeRequestBody != nil {
			if streamOptions, ok := nixlConn.decodeRequestBody["stream_options"]; !ok {
				t.Error("Expected decode request body to preserve existing stream_options")
			} else if opts, isMap := streamOptions.(map[string]interface{}); !isMap {
				t.Error("Expected stream_options to be a map")
			} else if includeUsage, ok := opts["include_usage"]; !ok || includeUsage != true {
				t.Errorf("Expected existing stream_options include_usage to be preserved as true, got %v", includeUsage)
			}
		}
	})

	// Test max_completion_tokens handling
	t.Run("MaxCompletionTokensHandling", func(t *testing.T) {
		connector := NewNIXLConnector()

		// Create a proper test context with a valid HTTP request
		req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req

		reqBody := map[string]interface{}{
			"model":                 "test-model",
			"max_completion_tokens": 50,
			"messages": []interface{}{
				map[string]interface{}{
					"role":    "user",
					"content": "test message",
				},
			},
		}

		// The NIXL connector will fail due to network issues
		_, err := connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, nil)
		if err == nil {
			t.Error("Expected NIXL connector Proxy to return error due to network/connection issues")
		}

		// Verify prefill request handling of max_completion_tokens
		nixlConn := connector.(*NIXLConnector)
		if nixlConn.prefillRequest != nil {
			prefillBody, err := parseRequestBody(nixlConn.prefillRequest)
			if err != nil {
				t.Errorf("Failed to parse prefill request body: %v", err)
			} else {
				// Prefill request should have max_tokens set to 1
				if maxTokens, ok := prefillBody["max_tokens"]; !ok {
					t.Error("Expected prefill request to have max_tokens field")
				} else if maxTokensFloat, ok := maxTokens.(float64); !ok || maxTokensFloat != 1.0 {
					t.Errorf("Expected prefill request max_tokens to be 1, got %v", maxTokens)
				}
				// Prefill request should have max_completion_tokens set to 1
				if maxCompletionTokens, ok := prefillBody["max_completion_tokens"]; !ok {
					t.Error("Expected prefill request to have max_completion_tokens field")
				} else if maxCompletionTokensFloat, ok := maxCompletionTokens.(float64); !ok || maxCompletionTokensFloat != 1.0 {
					t.Errorf("Expected prefill request max_completion_tokens to be 1, got %v", maxCompletionTokens)
				}
			}
		}

		// Verify decode request preserves original max_completion_tokens
		if nixlConn.decodeRequestBody != nil {
			if maxCompletionTokens, ok := nixlConn.decodeRequestBody["max_completion_tokens"]; !ok {
				t.Error("Expected decode request body to have max_completion_tokens field")
			} else if maxCompletionTokens, ok := maxCompletionTokens.(int); !ok || maxCompletionTokens != 50 {
				t.Errorf("Expected decode request body max_completion_tokens to be 50, got %v", maxCompletionTokens)
			}
		}
	})

	// Test NIXL-specific kv_transfer_params structure
	t.Run("KVTransferParamsStructure", func(t *testing.T) {
		connector := NewNIXLConnector()

		// Create a proper test context with a valid HTTP request
		req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req

		reqBody := map[string]interface{}{
			"model": "test-model",
			"messages": []interface{}{
				map[string]interface{}{
					"role":    "user",
					"content": "test message",
				},
			},
		}

		// The NIXL connector will fail due to network issues
		_, err := connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, nil)
		if err == nil {
			t.Error("Expected NIXL connector Proxy to return error due to network/connection issues")
		}

		// Verify detailed kv_transfer_params structure in prefill request
		nixlConn := connector.(*NIXLConnector)
		if nixlConn.prefillRequest != nil {
			prefillBody, err := parseRequestBody(nixlConn.prefillRequest)
			if err != nil {
				t.Errorf("Failed to parse prefill request body: %v", err)
			} else {
				if kvTransferParams, ok := prefillBody["kv_transfer_params"]; !ok {
					t.Error("Expected prefill request to have kv_transfer_params field")
				} else if params, isMap := kvTransferParams.(map[string]interface{}); !isMap {
					t.Error("Expected kv_transfer_params to be a map")
				} else {
					// Verify all expected NIXL kv_transfer_params fields
					expectedFields := map[string]interface{}{
						"do_remote_decode":  true,
						"do_remote_prefill": false,
					}

					for field, expectedValue := range expectedFields {
						if actualValue, ok := params[field]; !ok {
							t.Errorf("Expected kv_transfer_params to have field '%s'", field)
						} else if actualValue != expectedValue {
							t.Errorf("Expected kv_transfer_params['%s'] to be %v, got %v", field, expectedValue, actualValue)
						}
					}
				}
			}
		}
	})
}

// TestNIXLBuildPrefillRequestResponsesAPIURLRewrite covers both HTTPRoute
// URLRewrite directions for NIXL's own prefill-body preparation: the canonical
// public path rewritten to a custom upstream path, and a custom public path
// rewritten to the canonical upstream path. Either way the prefill body must be
// shaped for the Responses API (max_output_tokens), not Chat Completions
// (max_tokens).
func TestNIXLBuildPrefillRequestResponsesAPIURLRewrite(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name         string
		originalPath string
		currentPath  string
		isResponses  bool
	}{
		{
			name:         "canonical public path rewritten to custom upstream path",
			originalPath: "/v1/responses",
			currentPath:  "/backend/rewritten-path",
			isResponses:  true,
		},
		{
			name:         "custom public path rewritten to canonical upstream path",
			originalPath: "/llm/v1/responses",
			currentPath:  "/v1/responses",
			isResponses:  true,
		},
		{
			name:         "chat completions unaffected",
			originalPath: "/v1/chat/completions",
			currentPath:  "/v1/chat/completions",
			isResponses:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", tt.originalPath, nil)
			accessCtx := accesslog.NewAccessLogContext("req-1", http.MethodPost, tt.originalPath, "HTTP/1.1", "")
			c.Set(accesslog.AccessLogContextKey, accessCtx)

			// req.URL.Path reflects the HTTPRoute URLRewrite result.
			req := httptest.NewRequest("POST", tt.currentPath, nil)
			reqBody := map[string]interface{}{"model": "m", "stream": true}

			connector := NewNIXLConnector().(*NIXLConnector)
			result, err := connector.buildPrefillRequest(c, req, reqBody)
			if err != nil {
				t.Fatalf("buildPrefillRequest returned error: %v", err)
			}
			if result == nil {
				t.Fatal("buildPrefillRequest returned nil")
			}

			body, err := io.ReadAll(result.Body)
			if err != nil {
				t.Fatalf("failed to read prefill request body: %v", err)
			}
			var parsed map[string]interface{}
			if err := json.Unmarshal(body, &parsed); err != nil {
				t.Fatalf("failed to unmarshal prefill request body: %v", err)
			}

			_, hasMaxOutputTokens := parsed["max_output_tokens"]
			_, hasMaxTokens := parsed["max_tokens"]
			if hasMaxOutputTokens != tt.isResponses {
				t.Errorf("max_output_tokens present = %v, want %v (body=%v)", hasMaxOutputTokens, tt.isResponses, parsed)
			}
			if hasMaxTokens == tt.isResponses {
				t.Errorf("max_tokens present = %v, want %v (body=%v)", hasMaxTokens, !tt.isResponses, parsed)
			}
		})
	}
}

func TestNIXLPrefillTimeoutIncludesResponseBody(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"kv_transfer_params":`))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	requestCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	connector := NewNIXLConnector().(*NIXLConnector)
	start := time.Now()
	_, err = connector.prefill(req, server.Listener.Addr().String(), 100*time.Millisecond, upstreamTransport)
	if err == nil {
		t.Fatal("prefill succeeded after response body stalled")
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("prefill took %v after response body stalled", elapsed)
	}
}

// TestNIXLConnectorRetryBodyNotDrained checks that calling Proxy() twice on the
// same connector instance (as proxyToPDDisaggregated does during retries) sends
// a non-empty body to the prefill backend on both attempts.
func TestNIXLConnectorRetryBodyNotDrained(t *testing.T) {
	var callCount int32
	var bodyLengths [2]int64

	// prefill server records body size for each call and returns valid kv_transfer_params
	prefillServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := atomic.AddInt32(&callCount, 1) - 1
		body, _ := io.ReadAll(r.Body)
		if idx < 2 {
			bodyLengths[idx] = int64(len(body))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"kv_transfer_params": nil})
	}))
	defer prefillServer.Close()

	connector := NewNIXLConnector()

	reqBody := map[string]interface{}{
		"model":      "test-model",
		"max_tokens": 100,
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "hello"},
		},
	}

	makeCtx := func() *gin.Context {
		req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req
		return c
	}

	prefillAddr := prefillServer.Listener.Addr().String()
	decodeAddr := "127.0.0.1:1" // nothing listening here; decode will fail

	// First call — simulates retry iteration 0
	connector.Proxy(makeCtx(), reqBody, prefillAddr, decodeAddr, 0, nil)
	// Second call — simulates retry iteration 1 on the same connector instance
	connector.Proxy(makeCtx(), reqBody, prefillAddr, decodeAddr, 0, nil)

	if bodyLengths[0] == 0 {
		t.Error("first Proxy call sent empty body to prefill backend")
	}
	if bodyLengths[1] == 0 {
		t.Error("second Proxy call sent empty body to prefill backend — request body was drained and reused")
	}
}

// TestNIXLConnectorReqBodyNotMutated checks that Proxy() does not mutate the
// caller's reqBody map. proxyToPDDisaggregated passes the same modelRequest
// across all retry iterations, so mutations would bleed between retries.
func TestNIXLConnectorReqBodyNotMutated(t *testing.T) {
	connector := NewNIXLConnector()

	req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req

	reqBody := map[string]interface{}{
		"model":      "test-model",
		"max_tokens": 100,
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "hello"},
		},
	}

	// snapshot keys present before
	keysBefore := make(map[string]struct{})
	for k := range reqBody {
		keysBefore[k] = struct{}{}
	}

	connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, nil)

	for k := range reqBody {
		if _, existed := keysBefore[k]; !existed {
			t.Errorf("Proxy() mutated caller reqBody by adding key %q", k)
		}
	}
}

func TestNIXLBuildDecodeRequestMarshalError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	connector := NewNIXLConnector().(*NIXLConnector)
	result, err := connector.buildDecodeRequest(c, map[string]interface{}{"model": marshalFailer{}}, nil)

	if err == nil {
		t.Fatal("expected error from buildDecodeRequest on marshal failure, got nil")
	}
	if result != nil {
		t.Errorf("expected nil request on error, got %v", result)
	}
}

func TestNIXLProxyPrefillBuildErrorIsNonRetryable(t *testing.T) {
	gin.SetMode(gin.TestMode)

	req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	connector := NewNIXLConnector()
	reqBody := map[string]interface{}{"model": marshalFailer{}}

	_, err := connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, nil)
	if err == nil {
		t.Fatal("expected error from Proxy when prefill request build fails")
	}
	var nonRetryable *NonRetryableError
	if !errors.As(err, &nonRetryable) {
		t.Errorf("expected NonRetryableError, got %T: %v", err, err)
	}
}

func TestNIXLProxyPrefillBuildErrorDoesNotLeakHooks(t *testing.T) {
	gin.SetMode(gin.TestMode)

	req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	var prefillIncr, prefillDecr, decodeIncr, decodeDecr int
	hooks := &OnFlightHooks{
		IncrPrefill: func() { prefillIncr++ },
		DecrPrefill: func() { prefillDecr++ },
		IncrDecode:  func() { decodeIncr++ },
		DecrDecode:  func() { decodeDecr++ },
	}

	connector := NewNIXLConnector()
	reqBody := map[string]interface{}{"model": marshalFailer{}}

	_, err := connector.Proxy(c, reqBody, "127.0.0.1:1", "127.0.0.1:2", 0, hooks)
	if err == nil {
		t.Fatal("expected error")
	}
	if prefillIncr != 0 {
		t.Errorf("IncrPrefill called %d times, want 0", prefillIncr)
	}
	if prefillDecr != 0 {
		t.Errorf("DecrPrefill called %d times, want 0", prefillDecr)
	}
	if decodeIncr != 0 {
		t.Errorf("IncrDecode called %d times, want 0", decodeIncr)
	}
	if decodeDecr != 0 {
		t.Errorf("DecrDecode called %d times, want 0", decodeDecr)
	}
}

func TestNIXLProxyDecodePhaseHooksAreCalledAndBalanced(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prefillServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"kv_transfer_params": nil})
	}))
	defer prefillServer.Close()

	req, _ := http.NewRequest("POST", "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	var prefillIncr, prefillDecr, decodeIncr, decodeDecr int
	hooks := &OnFlightHooks{
		IncrPrefill: func() { prefillIncr++ },
		DecrPrefill: func() { prefillDecr++ },
		IncrDecode:  func() { decodeIncr++ },
		DecrDecode:  func() { decodeDecr++ },
	}

	connector := NewNIXLConnector()
	reqBody := map[string]interface{}{"model": "test-model"}

	_, err := connector.Proxy(c, reqBody, prefillServer.Listener.Addr().String(), "127.0.0.1:1", 0, hooks)
	if err == nil {
		t.Fatal("expected error (decode addr unreachable)")
	}
	if prefillIncr != 1 {
		t.Errorf("IncrPrefill called %d times, want 1", prefillIncr)
	}
	if prefillDecr != 1 {
		t.Errorf("DecrPrefill called %d times, want 1", prefillDecr)
	}
	if decodeIncr != 1 {
		t.Errorf("IncrDecode called %d times, want 1 (decode phase must be entered)", decodeIncr)
	}
	if decodeDecr != 1 {
		t.Errorf("DecrDecode called %d times, want 1 (decode cleanup must run)", decodeDecr)
	}
}

func TestCloneReqBody(t *testing.T) {
	t.Run("nil input returns empty non-nil map", func(t *testing.T) {
		cloned := cloneReqBody(nil)
		if cloned == nil || len(cloned) != 0 {
			t.Fatalf("expected empty non-nil map, got %v", cloned)
		}
	})

	t.Run("clones entries independently", func(t *testing.T) {
		orig := map[string]interface{}{
			"model":       "qwen",
			"max_tokens":  128,
			"temperature": 0.7,
			"stream":      true,
		}
		cloned := cloneReqBody(orig)
		cloned["stream"] = false
		if orig["stream"] != true {
			t.Fatalf("mutating clone affected original map")
		}
		if len(cloned) != len(orig) {
			t.Fatalf("got len %d, want %d", len(cloned), len(orig))
		}
	})
}

func BenchmarkCloneReqBody(b *testing.B) {
	reqBody := map[string]interface{}{
		"model":       "deepseek-ai/DeepSeek-R1-Distill-Qwen-7B",
		"messages":    []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
		"max_tokens":  256,
		"temperature": 0.7,
		"top_p":       0.9,
		"stream":      true,
		"user":        "bench-user",
		"n":           1,
		"stop":        []string{"\n"},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = cloneReqBody(reqBody)
	}
}
