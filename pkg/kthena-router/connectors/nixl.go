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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
)

// NIXLConnector implements high-performance distributed in-memory KV cache using NIXL
type NIXLConnector struct {
	name              string
	prefillRequest    *http.Request
	decodeRequestBody map[string]interface{}
}

// NewNIXLConnector creates a new NIXL connector
func NewNIXLConnector() KVConnector {
	return &NIXLConnector{
		name: "nixl",
	}
}

// Name returns the connector type name
func (n *NIXLConnector) Name() string {
	return n.name
}

// Proxy executes the complete prefill-decode flow using NIXL for high-performance KV transfer
func (n *NIXLConnector) Proxy(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, timeout time.Duration, hooks *OnFlightHooks) (int, error) {
	rt := upstreamRoundTripper(c)
	// Get metrics recorder from context
	var metricsRecorder *metrics.RequestMetricsRecorder
	if recorder, exists := c.Get("metricsRecorder"); exists {
		if rec, ok := recorder.(*metrics.RequestMetricsRecorder); ok {
			metricsRecorder = rec
		}
	}

	req := c.Request
	prefillBody := cloneReqBody(reqBody)
	var buildErr error
	n.prefillRequest, buildErr = n.buildPrefillRequest(c, req, prefillBody)
	if buildErr != nil {
		return 0, &NonRetryableError{Err: fmt.Errorf("failed to build prefill request: %w", buildErr)}
	}
	decodeBody := cloneReqBody(reqBody)
	n.decodeRequestBody = AddTokenUsage(c, decodeBody)

	// --- Prefill phase ---
	if metricsRecorder != nil {
		metricsRecorder.StartPrefillPhase()
		metricsRecorder.IncActiveUpstreamRequests()
	}
	if hooks != nil && hooks.IncrPrefill != nil {
		hooks.IncrPrefill()
	}

	// 1. send prefill request
	kvTransferParams, err := n.prefill(n.prefillRequest, prefillAddr, timeout, rt)

	if hooks != nil && hooks.DecrPrefill != nil {
		hooks.DecrPrefill()
	}
	if metricsRecorder != nil {
		statusCode := "200"
		if err != nil {
			statusCode = "500"
		}
		metricsRecorder.FinishPrefillPhase(statusCode)
		metricsRecorder.DecActiveUpstreamRequests()
	}

	if err != nil {
		return 0, err
	}

	// 2. send decode request
	decodeReq, buildErr := n.buildDecodeRequest(c, n.decodeRequestBody, kvTransferParams)
	if buildErr != nil {
		return 0, &NonRetryableError{Err: fmt.Errorf("failed to build decode request: %w", buildErr)}
	}

	// --- Decode phase ---
	if metricsRecorder != nil {
		metricsRecorder.StartDecodePhase()
		metricsRecorder.IncActiveUpstreamRequests()
	}
	if hooks != nil && hooks.IncrDecode != nil {
		hooks.IncrDecode()
	}

	result, decodeErr := n.decode(c, decodeReq, decodeAddr, timeout, rt)

	if hooks != nil && hooks.DecrDecode != nil {
		hooks.DecrDecode()
	}
	if metricsRecorder != nil {
		statusCode := "200"
		if decodeErr != nil {
			statusCode = "500"
		}
		metricsRecorder.FinishDecodePhase(statusCode)
		metricsRecorder.DecActiveUpstreamRequests()
	}

	return result, decodeErr
}

// prefill send prefill request, returns kv_transfer_params
func (n *NIXLConnector) prefill(req *http.Request, prefillAddr string, timeout time.Duration, rt http.RoundTripper) (interface{}, error) {
	req.URL.Host = prefillAddr
	req.URL.Scheme = "http"
	klog.V(4).Infof("%s prefill: sending to %s", n.name, req.URL.String())

	// NIXL returns connector setup metadata in the response body, so the timeout
	// covers the body read. Decode response bodies remain unbounded.
	if timeout > 0 {
		ctx, cancel := context.WithTimeout(req.Context(), timeout)
		defer cancel()
		req = req.WithContext(ctx)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("prefill request failed with status %d", resp.StatusCode)
	}

	// Parse prefill response
	var buf strings.Builder
	_, err = io.Copy(&buf, resp.Body)
	if err != nil {
		return nil, err
	}
	var prefillerResponse map[string]interface{}
	if err := json.Unmarshal([]byte(buf.String()), &prefillerResponse); err != nil {
		return nil, err
	}
	kvTransferParams, ok := prefillerResponse["kv_transfer_params"]
	if !ok {
		klog.Warning("NIXL: missing 'kv_transfer_params' in prefill response")
	}
	return kvTransferParams, nil
}

func (n *NIXLConnector) buildDecodeRequest(c *gin.Context, reqBody map[string]interface{}, kvTransferParams interface{}) (*http.Request, error) {
	reqBody["kv_transfer_params"] = kvTransferParams
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal decode request body: %w", err)
	}

	reqCopy := c.Request.Clone(c.Request.Context())
	reqCopy.URL.Scheme = "http"
	reqCopy.Body = io.NopCloser(bytes.NewBuffer(body))
	reqCopy.ContentLength = int64(len(body))

	return reqCopy, nil
}

// decode send decode request with streaming response
func (n *NIXLConnector) decode(c *gin.Context, req *http.Request, decodeAddr string, timeout time.Duration, rt http.RoundTripper) (int, error) {
	// Set kv_transfer_params from prefill response
	req.URL.Host = decodeAddr
	req.URL.Scheme = "http"

	klog.V(4).Infof("%s decode: sending to %s", n.name, req.URL.String())

	// Use decoderProxy to handle the decode response with proper streaming
	return decoderProxy(c, req, timeout, rt)
}

func cloneReqBody(reqBody map[string]interface{}) map[string]interface{} {
	clone := make(map[string]interface{}, len(reqBody))
	maps.Copy(clone, reqBody)
	return clone
}

func (n *NIXLConnector) buildPrefillRequest(c *gin.Context, req *http.Request, reqBody map[string]interface{}) (*http.Request, error) {
	// Prepare the body for a generic prefill request.
	preparePrefillBody(reqBody, responsesPrefillPath(c, req))

	// Add NIXL-specific parameters for KV cache transfer.
	reqBody["kv_transfer_params"] = &KVTransferParams{
		DoRemoteDecode:  true,
		DoRemotePrefill: false,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal prefill request body: %w", err)
	}

	prefillReq := req.Clone(req.Context())
	prefillReq.URL.Scheme = "http"
	prefillReq.Body = io.NopCloser(bytes.NewBuffer(body))
	prefillReq.ContentLength = int64(len(body))

	return prefillReq, nil
}
