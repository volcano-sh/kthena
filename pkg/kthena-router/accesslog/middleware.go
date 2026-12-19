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
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
)

const (
	// AccessLogContextKey is the key used to store AccessLogContext in gin.Context
	AccessLogContextKey = "access_log_context"
)

// AccessLogMiddleware returns a Gin middleware that tracks request timing and
// metadata. claimFields may be nil; otherwise it reads the claim fields from
// the JWT the auth middleware validated, once per request after the request
// completes, so requests without a validated JWT carry no claim fields.
func AccessLogMiddleware(logger AccessLogger, claimFields *ClaimFieldExtractor) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Generate request ID if not present
		requestID := c.Request.Header.Get("x-request-id")
		if requestID == "" {
			requestID = uuid.New().String()
			c.Request.Header.Set("x-request-id", requestID)
		}

		// Create access log context
		ctx := NewAccessLogContext(
			requestID,
			c.Request.Method,
			c.Request.URL.Path,
			c.Request.Proto,
			"", // ModelName will be set later when parsed from request body
		)

		// Store context in gin.Context for other handlers to access
		c.Set(AccessLogContextKey, ctx)

		// Process request
		c.Next()

		if claimFields != nil {
			if token, ok := c.Get(common.JWTTokenKey); ok {
				if token, ok := token.(jwt.Token); ok {
					ctx.ClaimFields = claimFields.Extract(token)
				}
			}
		}

		// Log the access entry after request completion
		statusCode := c.Writer.Status()
		entry := ctx.ToAccessLogEntry(statusCode)

		if err := logger.Log(entry); err != nil {
			klog.Errorf("Failed to write access log: %v", err)
		}
	}
}

// GetAccessLogContext retrieves the AccessLogContext from gin.Context
func GetAccessLogContext(c *gin.Context) *AccessLogContext {
	if ctx, exists := c.Get(AccessLogContextKey); exists {
		if accessCtx, ok := ctx.(*AccessLogContext); ok {
			return accessCtx
		}
	}
	return nil
}

// SetModelName sets the model name in the access log context
func SetModelName(c *gin.Context, modelName string) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.ModelName = modelName
	}
}

// SetRequestRouting sets request routing information in the access log context
func SetRequestRouting(c *gin.Context, modelRoute, modelServer, selectedPod string) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		// modelRoute and modelServer are already in namespace/name format
		ctx.SetModelRouting(modelRoute, modelServer, selectedPod)
	}
}

// StartUpstreamAttempt records a new upstream attempt and its pod(s) in the
// access log context. prefillPod is empty for aggregated backends.
func StartUpstreamAttempt(c *gin.Context, attempt int, pod, prefillPod string) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.StartUpstreamAttempt(attempt, pod, prefillPod)
	}
}

// SetBackendInfo sets destination-neutral backend information in the access log context.
func SetBackendInfo(c *gin.Context, backendType, backendName, upstreamModel string) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.SetBackendInfo(backendType, backendName, upstreamModel)
	}
}

// SetUpstreamInfo sets upstream attempt outcome information in the access log context.
func SetUpstreamInfo(c *gin.Context, statusCode, attempts int) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.SetUpstreamInfo(statusCode, attempts)
	}
}

// SetErrorOrigin sets the bounded error origin in the access log context.
func SetErrorOrigin(c *gin.Context, origin string) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.SetErrorOrigin(origin)
	}
}

// SetGatewayAPIInfo sets Gateway API / inference extension routing information in the access log context.
func SetGatewayAPIInfo(c *gin.Context, gateway, httpRoute, inferencePool string) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.SetGatewayAPIInfo(gateway, httpRoute, inferencePool)
	}
}

// SetTokenCounts sets token counts in the access log context
func SetTokenCounts(c *gin.Context, inputTokens, outputTokens int) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.SetTokenCounts(inputTokens, outputTokens)
	}
}

// SetUpstreamUsage sets the upstream-reported input and cached-input token
// counts in the access log context.
func SetUpstreamUsage(c *gin.Context, inputTokens, cachedInputTokens *int) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.SetUpstreamUsage(inputTokens, cachedInputTokens)
	}
}

// SetError sets error information in the access log context
func SetError(c *gin.Context, errorType, message string) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.SetError(errorType, message)
	}
}

// MarkRequestProcessingEnd marks the end of request processing phase
func MarkRequestProcessingEnd(c *gin.Context) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.MarkRequestProcessingEnd()
	}
}

// MarkUpstreamStart marks the start of upstream processing
func MarkUpstreamStart(c *gin.Context) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.MarkUpstreamStart()
	}
}

// MarkUpstreamEnd marks the end of upstream processing
func MarkUpstreamEnd(c *gin.Context) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.MarkUpstreamEnd()
	}
}

// MarkResponseProcessingEnd marks the end of response processing
func MarkResponseProcessingEnd(c *gin.Context) {
	if ctx := GetAccessLogContext(c); ctx != nil {
		ctx.MarkResponseProcessingEnd()
	}
}
