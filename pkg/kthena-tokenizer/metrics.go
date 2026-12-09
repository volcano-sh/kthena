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

package tokenizer

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// otherModel is the model label for requests whose model is not one of the
// configured MODEL_TOKENIZERS entries (including unreadable bodies), so
// arbitrary model names in requests cannot create new label values.
const otherModel = "other"

var (
	requestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kthena_tokenizer_requests_total",
		Help: "Number of proxied tokenizer requests by path, model and HTTP status code.",
	}, []string{"path", "model", "code"})

	requestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kthena_tokenizer_request_duration_seconds",
		Help:    "Time to serve a proxied tokenizer request by path, model and HTTP status code.",
		Buckets: prometheus.ExponentialBuckets(0.001, 2, 14), // 1 ms to about 8 s
	}, []string{"path", "model", "code"})

	rendererStatus = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kthena_tokenizer_renderer_status",
		Help: "Current status of each model's renderer: 1 for the status it is in, 0 for the others.",
	}, []string{"model", "status"})

	rendererRestarts = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kthena_tokenizer_renderer_restarts_total",
		Help: "Number of times a model's renderer was relaunched after it crashed or failed to start.",
	}, []string{"model"})

	rendererStartupDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kthena_tokenizer_renderer_startup_duration_seconds",
		Help:    "Time from launching a renderer process until it reports healthy.",
		Buckets: prometheus.ExponentialBuckets(1, 2, 11), // 1 s to about 17 min
	}, []string{"model"})
)

// rendererStatuses are the statuses reported by kthena_tokenizer_renderer_status.
var rendererStatuses = []RendererStatus{StatusLoading, StatusReady, StatusFailed}

// recordRendererStatus sets the status gauge of a model to its current status.
func recordRendererStatus(model string, status RendererStatus) {
	for _, s := range rendererStatuses {
		value := 0.0
		if s == status {
			value = 1
		}
		rendererStatus.WithLabelValues(model, string(s)).Set(value)
	}
}

// forgetRenderer removes the renderer series of a model that is no longer served.
func forgetRenderer(model string) {
	for _, s := range rendererStatuses {
		rendererStatus.DeleteLabelValues(model, string(s))
	}
	rendererRestarts.DeleteLabelValues(model)
	rendererStartupDuration.DeleteLabelValues(model)
}

// metricsRecorder captures the status code and model of one proxied request.
type metricsRecorder struct {
	http.ResponseWriter
	code  int
	model string
}

func (m *metricsRecorder) WriteHeader(code int) {
	if m.code == 0 {
		m.code = code
	}
	m.ResponseWriter.WriteHeader(code)
}

func (m *metricsRecorder) Write(b []byte) (int, error) {
	if m.code == 0 {
		m.code = http.StatusOK
	}
	return m.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the server's writer, for example
// to set write deadlines.
func (m *metricsRecorder) Unwrap() http.ResponseWriter {
	return m.ResponseWriter
}

// setRequestModel records the model of the current request for its metrics.
func setRequestModel(w http.ResponseWriter, model string) {
	if rec, ok := w.(*metricsRecorder); ok {
		rec.model = model
	}
}

// unwrapWriter returns the original ResponseWriter, so helpers that check for
// the server's own writer (such as http.MaxBytesReader) keep their behaviour.
func unwrapWriter(w http.ResponseWriter) http.ResponseWriter {
	if rec, ok := w.(*metricsRecorder); ok {
		return rec.ResponseWriter
	}
	return w
}

// instrument records the count and latency of requests served by next.
func (s *Server) instrument(path string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &metricsRecorder{ResponseWriter: w}
		next(rec, r)

		model := otherModel
		if _, configured := s.config.ModelTokenizers[rec.model]; configured {
			model = rec.model
		}
		code := rec.code
		if code == 0 {
			code = http.StatusOK
		}
		codeLabel := strconv.Itoa(code)
		requestsTotal.WithLabelValues(path, model, codeLabel).Inc()
		requestDuration.WithLabelValues(path, model, codeLabel).Observe(time.Since(start).Seconds())
	}
}
