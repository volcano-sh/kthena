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
	"strings"

	"github.com/gin-gonic/gin"
)

// CopyResponseHeaders copies end-to-end upstream response headers onto c,
// preserving repeated header values while skipping hop-by-hop headers, headers
// nominated in Connection, and Content-Length on streaming responses.
func CopyResponseHeaders(c *gin.Context, headers http.Header, stream bool) {
	dynamicHopByHopHeaders := connectionHeaderTokens(headers)
	for key, values := range headers {
		if shouldSkipResponseHeader(key, stream, dynamicHopByHopHeaders) {
			continue
		}
		for _, value := range values {
			c.Writer.Header().Add(key, value)
		}
	}
}

func shouldSkipResponseHeader(header string, stream bool, dynamicHopByHopHeaders map[string]struct{}) bool {
	if stream && strings.EqualFold(header, "Content-Length") {
		return true
	}
	if _, ok := dynamicHopByHopHeaders[http.CanonicalHeaderKey(header)]; ok {
		return true
	}
	for _, reserved := range hopByHopResponseHeaders {
		if strings.EqualFold(header, reserved) {
			return true
		}
	}
	return false
}

func connectionHeaderTokens(headers http.Header) map[string]struct{} {
	tokens := map[string]struct{}{}
	for _, value := range headers.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			tokens[http.CanonicalHeaderKey(token)] = struct{}{}
		}
	}
	return tokens
}

var hopByHopResponseHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"TE",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// RestoreResponseHeaders restores response headers and status saved before an
// uncommitted attempt so middleware headers and status survive without leaking
// or accumulating failed-attempt headers across retries.
func RestoreResponseHeaders(c *gin.Context, savedHeaders http.Header, savedStatus int) {
	if c == nil || c.Writer == nil {
		return
	}
	headers := c.Writer.Header()
	for k := range headers {
		delete(headers, k)
	}
	for k, v := range savedHeaders {
		headers[k] = append([]string(nil), v...)
	}
	if savedStatus > 0 {
		c.Status(savedStatus)
	}
}
