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
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	v1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
)

// ConnectorTypeSGLang is the KVConnectorType value for SGLang disaggregated prefill-decode.
// It is intentionally defined here (not in the API types) so that it does not appear in
// generated CRD docs or schema enums — SGLang routing is selected automatically based on
// InferenceEngine, not by the user.
const ConnectorTypeSGLang v1alpha1.KVConnectorType = "sglang"

// SGLangConnector implements PD disaggregated inference for SGLang.
//
// SGLang requires a bootstrap_room (unique integer) in both the prefill and
// decode requests to coordinate the KV-cache handoff, and bootstrap_host
// (prefill pod IP) in the decode request so the decode server knows where to
// pull the KV cache.  See:
//
//	https://github.com/sgl-project/sglang/blob/main/python/sglang/srt/managers/scheduler.py
type SGLangConnector struct {
	// newBootstrapRoom is injectable for deterministic tests; production
	// connectors always use rand.Int63.
	newBootstrapRoom func() int64
}

// NewSGLangConnector creates a new SGLang connector.
func NewSGLangConnector() KVConnector {
	return &SGLangConnector{
		newBootstrapRoom: rand.Int63,
	}
}

// Name returns the connector type name.
func (s *SGLangConnector) Name() string {
	return "sglang"
}

// Proxy executes the complete prefill-decode flow for SGLang disaggregated inference.
//
// SGLang bootstrap protocol:
//   - The prefill pod runs an HTTP bootstrap server on its disaggregation_bootstrap_port (default 8998).
//   - The decode receiver (upon receiving its request) connects to that server
//     (bootstrap_host = prefill pod IP) to exchange ZMQ endpoint metadata keyed by bootstrap_room.
//   - Only after that exchange does the prefill sender know where to push the KV cache.
//
// CRITICAL: Both the prefill and decode requests MUST be in-flight simultaneously.
// If the prefill request is dispatched first and the decode request has not yet been
// sent, no receiver will connect to the prefill's bootstrap HTTP server, causing the
// prefill to time out and abort with "KVTransferError: Aborted by AbortReq".
// The decode request carries bootstrap_host = prefillHost so the decode receiver can
// locate the prefill's bootstrap server; both requests carry the same bootstrap_room.
func (s *SGLangConnector) Proxy(c *gin.Context, reqBody map[string]interface{}, prefillAddr, decodeAddr string, timeout time.Duration, hooks *OnFlightHooks) (int, error) {
	rt := upstreamRoundTripper(c)
	// A bootstrap room identifies one prefill/decode attempt. Generate it here
	// so retries cannot observe state left behind by an earlier worker pair.
	bootstrapRoom := s.newBootstrapRoom()

	// Retrieve optional metrics recorder from context.
	var metricsRecorder *metrics.RequestMetricsRecorder
	if recorder, exists := c.Get("metricsRecorder"); exists {
		if rec, ok := recorder.(*metrics.RequestMetricsRecorder); ok {
			metricsRecorder = rec
		}
	}

	// hooks carries per-phase on-flight counter callbacks for the prefill and
	// decode pods. For SGLang both phases are concurrent, so both pods are
	// incr'd before launch and each decr'd individually as their phase finishes.

	// Extract prefill pod IP from "IP:PORT" — the decode receiver uses this to
	// query the prefill's bootstrap HTTP server.
	prefillHost, _, err := net.SplitHostPort(prefillAddr)
	if err != nil {
		// Fallback: use the whole address string (e.g. if port is absent).
		prefillHost = prefillAddr
	}

	req := c.Request

	// Build the decode request first (before preparePrefillBody mutates reqBody).
	// bootstrap_host = prefillHost so the decode receiver can find the prefill's
	// bootstrap server and exchange ZMQ metadata.
	//
	// Both requests are rebuilt on every Proxy call: the request body is a
	// one-shot bytes.Buffer wrapped in io.NopCloser, so it cannot be retried
	// against a different upstream pod by the router's PD retry loop.
	decodeBody := cloneReqBody(reqBody)
	decodeBody = AddTokenUsage(c, decodeBody)
	decodeBody["bootstrap_room"] = bootstrapRoom
	decodeBody["bootstrap_host"] = prefillHost
	decodeRequest, err := buildRequest(c.Request, decodeBody)
	if err != nil {
		return 0, &NonRetryableError{Err: fmt.Errorf("failed to build decode request: %w", err)}
	}

	// Build the prefill request: strip streaming, cap max_tokens, add bootstrap_room.
	// The prefill sender uses bootstrap_room to track the ZMQ metadata sent by the
	// decode receiver; it does not need bootstrap_host.
	prefillBody := cloneReqBody(reqBody)
	preparePrefillBody(prefillBody, responsesPrefillPath(c, req))
	prefillBody["bootstrap_room"] = bootstrapRoom
	prefillRequest, err := buildRequest(req, prefillBody)
	if err != nil {
		return 0, &NonRetryableError{Err: fmt.Errorf("failed to build prefill request: %w", err)}
	}

	// --- Launch prefill and decode concurrently ---
	// Both phases must be in-flight at the same time so that the decode receiver
	// can connect to the prefill's bootstrap HTTP server and complete the ZMQ
	// metadata exchange before the prefill tries to push the KV cache.
	if metricsRecorder != nil {
		metricsRecorder.StartPrefillPhase()
		metricsRecorder.StartDecodePhase()
		metricsRecorder.IncActiveUpstreamRequests()
		metricsRecorder.IncActiveUpstreamRequests()
	}
	if hooks != nil && hooks.IncrPrefill != nil {
		hooks.IncrPrefill()
	}
	if hooks != nil && hooks.IncrDecode != nil {
		hooks.IncrDecode()
	}

	// Cancel either phase if the other fails so neither request is left waiting
	// for a peer that is already gone.
	prefillCtx, cancelPrefill := context.WithCancel(c.Request.Context())
	defer cancelPrefill()
	decodeCtx, cancelDecode := context.WithCancel(c.Request.Context())
	defer cancelDecode()

	type prefillOutcome struct{ err error }
	prefillCh := make(chan prefillOutcome, 1)

	go func() {
		err := s.prefill(prefillRequest.WithContext(prefillCtx), prefillAddr, bootstrapRoom, timeout, rt)
		if err != nil {
			cancelDecode()
		}
		// Decrement the prefill pod's on-flight counter as soon as prefill finishes,
		// so the scheduler gets an accurate view even while decode is still running.
		if hooks != nil && hooks.DecrPrefill != nil {
			hooks.DecrPrefill()
		}
		prefillCh <- prefillOutcome{err: err}
	}()

	// Run decode in the current goroutine so that streaming writes reach the
	// gin.Context from the request-handling goroutine.
	result, decodeErr := s.decode(c, decodeRequest.WithContext(decodeCtx), decodeAddr, bootstrapRoom, timeout, rt)

	if hooks != nil && hooks.DecrDecode != nil {
		hooks.DecrDecode()
	}

	if decodeErr != nil {
		// Decode failed: cancel the prefill context so the prefill goroutine is
		// unblocked rather than hanging until a server-side timeout fires.
		cancelPrefill()
	}

	// Wait for the prefill goroutine to finish before returning.
	prefillResult := <-prefillCh

	if metricsRecorder != nil {
		decodeStatus := "200"
		if decodeErr != nil {
			decodeStatus = "500"
		}
		metricsRecorder.FinishDecodePhase(decodeStatus)
		metricsRecorder.DecActiveUpstreamRequests()

		prefillStatus := "200"
		if prefillResult.err != nil {
			prefillStatus = "500"
		}
		metricsRecorder.FinishPrefillPhase(prefillStatus)
		metricsRecorder.DecActiveUpstreamRequests()
	}

	// A decode error response cancels the prefill above, so the prefill error is
	// then only that cancellation. Return the decode response instead, so the
	// retry loop can forward it to the client.
	var decodeResp *DecodeUpstreamError
	if prefillResult.err != nil && !errors.As(decodeErr, &decodeResp) {
		klog.Errorf("sglang prefill error (bootstrap_room=%d): %v", bootstrapRoom, prefillResult.err)
		return 0, prefillResult.err
	}

	return result, decodeErr
}

func (s *SGLangConnector) prefill(req *http.Request, prefillAddr string, bootstrapRoom int64, timeout time.Duration, rt http.RoundTripper) error {
	req.URL.Host = prefillAddr
	req.URL.Scheme = "http"
	klog.V(4).Infof("sglang prefill: sending to %s (bootstrap_room=%d)", req.URL.String(), bootstrapRoom)
	return prefillerProxy(req, timeout, rt)
}

func (s *SGLangConnector) decode(c *gin.Context, req *http.Request, decodeAddr string, bootstrapRoom int64, timeout time.Duration, rt http.RoundTripper) (int, error) {
	req.URL.Host = decodeAddr
	req.URL.Scheme = "http"
	klog.V(4).Infof("sglang decode: sending to %s (bootstrap_room=%d)", req.URL.String(), bootstrapRoom)
	return decoderProxy(c, req, timeout, rt)
}

func buildRequest(req *http.Request, reqBody map[string]interface{}) (*http.Request, error) {
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("sglang: failed to marshal request body: %w", err)
	}
	reqCopy := req.Clone(req.Context())
	reqCopy.URL.Scheme = "http"
	reqCopy.Body = io.NopCloser(bytes.NewBuffer(body))
	reqCopy.ContentLength = int64(len(body))
	return reqCopy, nil
}
