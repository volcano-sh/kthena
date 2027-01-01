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

package common

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestCopyResponseHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name            string
		stream          bool
		upstreamHeaders http.Header
		wantHeaders     map[string][]string
		wantAbsent      []string
	}{
		{
			name:   "preserves repeated headers and skips hop-by-hop headers",
			stream: false,
			upstreamHeaders: http.Header{
				"Set-Cookie":         {"a=1", "b=2"},
				"Content-Length":     {"42"},
				"Connection":         {"keep-alive, x-custom-hop"},
				"Keep-Alive":         {"timeout=5"},
				"X-Custom-Hop":       {"drop-me"},
				"Transfer-Encoding":  {"chunked"},
				"Proxy-Authenticate": {"Basic"},
				"Upgrade":            {"websocket"},
			},
			wantHeaders: map[string][]string{
				"Set-Cookie":     {"a=1", "b=2"},
				"Content-Length": {"42"},
			},
			wantAbsent: []string{"Connection", "Keep-Alive", "X-Custom-Hop", "Transfer-Encoding", "Proxy-Authenticate", "Upgrade"},
		},
		{
			name:   "omits Content-Length when streaming",
			stream: true,
			upstreamHeaders: http.Header{
				"Content-Type":   {"text/event-stream"},
				"Content-Length": {"169"},
			},
			wantHeaders: map[string][]string{
				"Content-Type": {"text/event-stream"},
			},
			wantAbsent: []string{"Content-Length"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)

			CopyResponseHeaders(c, tt.upstreamHeaders, tt.stream)

			for k, want := range tt.wantHeaders {
				assert.Equal(t, want, w.Header().Values(k))
			}
			for _, k := range tt.wantAbsent {
				assert.Empty(t, w.Header().Values(k))
			}
		})
	}
}

func TestRestoreResponseHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Writer.Header().Add("X-Middleware", "one")
	c.Writer.Header().Add("X-Middleware", "two")
	c.Status(http.StatusAccepted)

	savedHeaders := c.Writer.Header().Clone()
	savedStatus := c.Writer.Status()

	c.Writer.Header().Set("Content-Length", "4096")
	c.Writer.Header().Set("X-Failed", "stale")
	c.Status(http.StatusInternalServerError)

	RestoreResponseHeaders(c, savedHeaders, savedStatus)

	assert.Equal(t, []string{"one", "two"}, c.Writer.Header().Values("X-Middleware"))
	assert.Empty(t, c.Writer.Header().Values("Content-Length"))
	assert.Empty(t, c.Writer.Header().Values("X-Failed"))
	assert.Equal(t, http.StatusAccepted, c.Writer.Status())
}
