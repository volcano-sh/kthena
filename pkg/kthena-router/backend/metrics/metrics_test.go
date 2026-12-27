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

package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
)

func TestPodEndpointURL(t *testing.T) {
	tests := []struct {
		name string
		ip   string
		port uint32
		path string
		want string
	}{
		{
			name: "ipv4",
			ip:   "10.244.0.12",
			port: 8000,
			path: "/metrics",
			want: "http://10.244.0.12:8000/metrics",
		},
		{
			name: "ipv6",
			ip:   "fd00:10:244::12",
			port: 8000,
			path: "/v1/models",
			want: "http://[fd00:10:244::12]:8000/v1/models",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PodEndpointURL(tt.ip, tt.port, tt.path)
			if got != tt.want {
				t.Fatalf("PodEndpointURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLastPeriodAvg(t *testing.T) {
	histogram := func(sum float64, count uint64) *dto.Histogram {
		return &dto.Histogram{SampleSum: &sum, SampleCount: &count}
	}

	tests := []struct {
		name     string
		previous *dto.Histogram
		current  *dto.Histogram
		want     float64
	}{
		{
			name:     "new observations",
			previous: histogram(10, 5),
			current:  histogram(18, 9),
			want:     2,
		},
		{
			name:     "no new observations",
			previous: histogram(10, 5),
			current:  histogram(10, 5),
			want:     0,
		},
		{
			name:     "count reset",
			previous: histogram(10, 5),
			current:  histogram(9, 2),
			want:     4.5,
		},
		{
			name:     "sum reveals reset after count catches up",
			previous: histogram(100, 10),
			current:  histogram(15, 15),
			want:     1,
		},
		{
			name:     "reset without new observations",
			previous: histogram(10, 5),
			current:  histogram(0, 0),
			want:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LastPeriodAvg(tt.previous, tt.current); got != tt.want {
				t.Fatalf("LastPeriodAvg() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseMetricsURL(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantErr    string
		wantFamily string
	}{
		{
			name:   "valid metrics",
			status: http.StatusOK,
			body: "# TYPE vllm:num_requests_waiting gauge\n" +
				"vllm:num_requests_waiting{model_name=\"m\"} 3\n",
			wantFamily: "vllm:num_requests_waiting",
		},
		{
			name:    "non 200 status",
			status:  http.StatusInternalServerError,
			body:    "internal error",
			wantErr: "HTTP 500",
		},
		{
			name:    "invalid metrics text",
			status:  http.StatusOK,
			body:    "this is not { valid\n",
			wantErr: "error parsing metric families",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			got, err := ParseMetricsURL(server.URL + "/metrics")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseMetricsURL() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMetricsURL() unexpected error: %v", err)
			}
			family, ok := got[tt.wantFamily]
			if !ok {
				t.Fatalf("ParseMetricsURL() missing family %q", tt.wantFamily)
			}
			if value := family.GetMetric()[0].GetGauge().GetValue(); value != 3 {
				t.Fatalf("%s = %v, want 3", tt.wantFamily, value)
			}
		})
	}

	t.Run("unreachable server", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		url := server.URL + "/metrics"
		server.Close()

		if _, err := ParseMetricsURL(url); err == nil || !strings.Contains(err.Error(), "failed to fetch metrics") {
			t.Fatalf("ParseMetricsURL() error = %v, want a fetch error", err)
		}
	})
}

func histogramSeries(sum float64, count uint64, labels ...string) *dto.Metric {
	metric := &dto.Metric{Histogram: &dto.Histogram{SampleSum: &sum, SampleCount: &count}}
	for i := 0; i+1 < len(labels); i += 2 {
		name, value := labels[i], labels[i+1]
		metric.Label = append(metric.Label, &dto.LabelPair{Name: &name, Value: &value})
	}
	return metric
}

func TestMergeHistograms(t *testing.T) {
	tests := []struct {
		name      string
		series    []*dto.Metric
		wantSum   float64
		wantCount uint64
	}{
		{
			name:      "no series",
			series:    nil,
			wantSum:   0,
			wantCount: 0,
		},
		{
			name:      "one series",
			series:    []*dto.Metric{histogramSeries(4, 2, "engine", "0")},
			wantSum:   4,
			wantCount: 2,
		},
		{
			name: "series of every engine are added up",
			series: []*dto.Metric{
				histogramSeries(4, 2, "engine", "0"),
				histogramSeries(6, 3, "engine", "1"),
			},
			wantSum:   10,
			wantCount: 5,
		},
		{
			name: "series without a histogram count as zero",
			series: []*dto.Metric{
				histogramSeries(4, 2, "engine", "0"),
				{},
			},
			wantSum:   4,
			wantCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MergeHistograms(tt.series)
			if got.GetSampleSum() != tt.wantSum || got.GetSampleCount() != tt.wantCount {
				t.Fatalf("MergeHistograms() = sum %v count %v, want sum %v count %v",
					got.GetSampleSum(), got.GetSampleCount(), tt.wantSum, tt.wantCount)
			}
		})
	}
}

func TestSeriesKey(t *testing.T) {
	tests := []struct {
		name   string
		metric *dto.Metric
		want   string
	}{
		{
			name:   "no labels",
			metric: histogramSeries(0, 0),
			want:   "TTFT{}",
		},
		{
			name:   "labels are sorted",
			metric: histogramSeries(0, 0, "model_name", "m", "engine", "1"),
			want:   `TTFT{engine="1",model_name="m"}`,
		},
		{
			name:   "label values are quoted",
			metric: histogramSeries(0, 0, "model_name", `a",b="c`),
			want:   `TTFT{model_name="a\",b=\"c"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SeriesKey("TTFT", tt.metric); got != tt.want {
				t.Fatalf("SeriesKey() = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("label order does not change the key", func(t *testing.T) {
		a := SeriesKey("TTFT", histogramSeries(0, 0, "engine", "1", "model_name", "m"))
		b := SeriesKey("TTFT", histogramSeries(0, 0, "model_name", "m", "engine", "1"))
		if a != b {
			t.Fatalf("SeriesKey() = %q and %q, want the same key", a, b)
		}
	})
}

func TestSeriesPeriodAvg(t *testing.T) {
	engine0 := func(sum float64, count uint64) *dto.Metric { return histogramSeries(sum, count, "engine", "0") }
	engine1 := func(sum float64, count uint64) *dto.Metric { return histogramSeries(sum, count, "engine", "1") }
	previous := func(series ...*dto.Metric) map[string]*dto.Histogram {
		histograms := make(map[string]*dto.Histogram)
		for _, metric := range series {
			histograms[SeriesKey("TTFT", metric)] = metric.GetHistogram()
		}
		return histograms
	}

	tests := []struct {
		name     string
		series   []*dto.Metric
		previous map[string]*dto.Histogram
		want     float64
	}{
		{
			name:     "new observations on every series",
			series:   []*dto.Metric{engine0(18, 9), engine1(26, 7)},
			previous: previous(engine0(10, 5), engine1(20, 5)),
			// (8 + 6) / (4 + 2)
			want: 14.0 / 6.0,
		},
		{
			name:     "no new observations",
			series:   []*dto.Metric{engine0(10, 5), engine1(20, 5)},
			previous: previous(engine0(10, 5), engine1(20, 5)),
			want:     0,
		},
		{
			name:     "only the restarted series uses its totals",
			series:   []*dto.Metric{engine0(18, 9), engine1(3, 1)},
			previous: previous(engine0(10, 5), engine1(20, 5)),
			// (8 + 3) / (4 + 1)
			want: 11.0 / 5.0,
		},
		{
			name:     "sum reveals a restart after the count caught up",
			series:   []*dto.Metric{engine0(12, 12)},
			previous: previous(engine0(100, 10)),
			want:     1,
		},
		{
			name:     "a new series uses its totals",
			series:   []*dto.Metric{engine0(18, 9), engine1(6, 2)},
			previous: previous(engine0(10, 5)),
			// (8 + 6) / (4 + 2)
			want: 14.0 / 6.0,
		},
		{
			name:     "no previous scrape",
			series:   []*dto.Metric{engine0(10, 5)},
			previous: nil,
			want:     2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SeriesPeriodAvg("TTFT", tt.series, tt.previous); got != tt.want {
				t.Fatalf("SeriesPeriodAvg() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseMetricsURLRejectsOversizedBody(t *testing.T) {
	// Valid Prometheus text exposition padded past 10 MiB with a comment line.
	const limit = 10 << 20
	payload := "# " + strings.Repeat("a", limit) + "\nmetric_a 1\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()

	_, err := ParseMetricsURL(server.URL)
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("ParseMetricsURL() err = %v, want error containing %q", err, "exceeds limit")
	}
}
