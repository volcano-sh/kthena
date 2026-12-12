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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPDConnectorsReturnUpstreamResponse checks that every PD connector reports a
// non-2xx prefill or decode response as an UpstreamResponseError carrying the
// upstream status, headers, and body, without writing anything to the client.
func TestPDConnectorsReturnUpstreamResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const errBody = `{"error":{"message":"maximum context length exceeded","type":"BadRequestError"}}`

	respond := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	// NIXL reads kv_transfer_params from the prefill response; the others ignore it.
	prefillOK := respond(http.StatusOK, `{"kv_transfer_params":{}}`)
	// SGLang runs both phases at once and each waits for its peer, so the side that
	// doesn't fail blocks until the connector cancels it. The server only notices the
	// client going away once the request body has been read, so drain it first.
	waitForCancel := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusGatewayTimeout)
		}
	}

	connectorsUnderTest := []struct {
		name       string
		newFn      func() KVConnector
		concurrent bool
	}{
		{name: "http", newFn: NewHTTPConnector},
		{name: "nixl", newFn: NewNIXLConnector},
		{name: "sglang", newFn: NewSGLangConnector, concurrent: true},
	}

	tests := []struct {
		name          string
		prefillStatus int // 0: prefill succeeds (or, for SGLang, waits for its peer)
		decodeStatus  int // 0: decode isn't reached (or, for SGLang, waits for its peer)
		wantPrefill   bool
	}{
		{name: "prefill 400", prefillStatus: http.StatusBadRequest, wantPrefill: true},
		{name: "prefill 503", prefillStatus: http.StatusServiceUnavailable, wantPrefill: true},
		{name: "decode 400", decodeStatus: http.StatusBadRequest},
		{name: "decode 503", decodeStatus: http.StatusServiceUnavailable},
	}

	for _, conn := range connectorsUnderTest {
		for _, tt := range tests {
			t.Run(conn.name+"/"+tt.name, func(t *testing.T) {
				prefillHandler := prefillOK
				switch {
				case tt.prefillStatus != 0:
					prefillHandler = respond(tt.prefillStatus, errBody)
				case conn.concurrent:
					prefillHandler = waitForCancel
				}
				decodeHandler := http.HandlerFunc(waitForCancel)
				if tt.decodeStatus != 0 {
					decodeHandler = respond(tt.decodeStatus, errBody)
				}

				prefillServer := httptest.NewServer(prefillHandler)
				defer prefillServer.Close()
				decodeServer := httptest.NewServer(decodeHandler)
				defer decodeServer.Close()

				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request, _ = http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				reqBody := map[string]interface{}{
					"model":    "test-model",
					"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
				}

				_, err := conn.newFn().Proxy(c, reqBody,
					prefillServer.Listener.Addr().String(), decodeServer.Listener.Addr().String(), 0, nil)
				require.Error(t, err)
				assert.False(t, c.Writer.Written(), "the connector must leave the response to the retry loop")

				wantStatus := tt.decodeStatus
				var status int
				var body []byte
				var header http.Header
				if tt.wantPrefill {
					wantStatus = tt.prefillStatus
					var prefillErr *PrefillUpstreamError
					require.ErrorAs(t, err, &prefillErr, "got %T: %v", err, err)
					status, body, header = prefillErr.StatusCode, prefillErr.Body, prefillErr.Header
				} else {
					var decodeErr *DecodeUpstreamError
					require.ErrorAs(t, err, &decodeErr, "got %T: %v", err, err)
					status, body, header = decodeErr.StatusCode, decodeErr.Body, decodeErr.Header
				}
				assert.Equal(t, wantStatus, status)
				assert.JSONEq(t, errBody, string(body))
				assert.Equal(t, "application/json", header.Get("Content-Type"))

				var upstreamErr UpstreamResponseError
				assert.ErrorAs(t, err, &upstreamErr, "the PD retry loop matches on UpstreamResponseError")
			})
		}
	}
}

func TestPrefillUpstreamErrorWriteTo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	err := &PrefillUpstreamError{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       []byte(`{"error":"bad"}`),
	}

	err.WriteTo(c)

	assert.Equal(t, "prefill request failed with status 400", err.Error())
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.Equal(t, `{"error":"bad"}`, w.Body.String())
}

// TestPDConnectorsTimeOutStalledPrefillErrorBody checks that the timeout still
// applies while a prefill error body is being read: a pod that sends error headers
// and then stalls must not block the retry loop until the client gives up.
func TestPDConnectorsTimeOutStalledPrefillErrorBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for name, newFn := range map[string]func() KVConnector{
		"http":   NewHTTPConnector,
		"nixl":   NewNIXLConnector,
		"sglang": NewSGLangConnector,
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			prefillServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.(http.Flusher).Flush()
				<-release
			}))
			defer prefillServer.Close()
			// SGLang runs decode at the same time. Its response has started, so only
			// the prefill failure can end it.
			decodeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.(http.Flusher).Flush()
				<-release
			}))
			defer decodeServer.Close()
			defer close(release)

			// Stands in for the client giving up, so the test fails instead of hanging.
			clientCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request, _ = http.NewRequestWithContext(clientCtx, http.MethodPost, "/v1/chat/completions", nil)

			_, err := newFn().Proxy(c, map[string]interface{}{"model": "test-model"},
				prefillServer.Listener.Addr().String(), decodeServer.Listener.Addr().String(), 200*time.Millisecond, nil)

			require.Error(t, err)
			assert.NoError(t, clientCtx.Err(), "the connector only returned once the client gave up")
			assert.False(t, c.Writer.Written(), "the connector must leave the response to the retry loop")
		})
	}
}
