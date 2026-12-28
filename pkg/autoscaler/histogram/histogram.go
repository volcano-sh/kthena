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

package histogram

import (
	"fmt"
	"math"
	"sort"

	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
)

type Snapshot struct {
	sum     float64
	count   int64
	buckets []Bucket
}

// Series holds one scrape of a histogram family, keyed by its Prometheus labels.
type Series map[string]*Snapshot

type Bucket struct {
	leValue float64
	count   int64
}

func NewDefaultSnapshot() *Snapshot {
	return &Snapshot{
		sum:     0,
		count:   0,
		buckets: []Bucket{},
	}
}

func NewSnapshotOfHistogram(histogram *io_prometheus_client.Histogram) *Snapshot {
	buckets := make([]Bucket, 0, len(histogram.GetBucket()))
	for _, bucket := range histogram.GetBucket() {
		buckets = append(buckets, Bucket{bucket.GetUpperBound(), int64(bucket.GetCumulativeCount())})
	}
	sort.Slice(buckets, func(i, j int) bool {
		return buckets[i].leValue < buckets[j].leValue
	})
	return &Snapshot{
		sum:     histogram.GetSampleSum(),
		count:   int64(histogram.GetSampleCount()),
		buckets: buckets,
	}
}

func (s *Snapshot) sameBounds(other *Snapshot) bool {
	if len(s.buckets) != len(other.buckets) {
		return false
	}
	for i, bucket := range other.buckets {
		if s.buckets[i].leValue != bucket.leValue {
			return false
		}
	}
	return true
}

// continues reports whether the differences form a valid cumulative histogram.
func (s *Snapshot) continues(past *Snapshot) bool {
	if !s.sameBounds(past) || s.count < past.count {
		return false
	}
	var last int64
	for i, bucket := range s.buckets {
		delta := bucket.count - past.buckets[i].count
		if delta < last || delta > s.count-past.count {
			return false
		}
		last = delta
	}
	return true
}

// baseline returns the oldest comparable reading since the series last appeared or reset.
func (now *Snapshot) baseline(key string, history []Series) *Snapshot {
	var first *Snapshot
	newer := now
	for i := len(history) - 1; i >= 0; i-- {
		previous := history[i][key]
		if previous == nil || !newer.continues(previous) {
			break
		}
		first = previous
		newer = previous
	}
	return first
}

func (total *Snapshot) addDelta(now, baseline *Snapshot) {
	count, sum := now.count, now.sum
	if baseline != nil {
		count -= baseline.count
		sum -= baseline.sum
	}
	total.count += count
	total.sum += sum
	for i, bucket := range now.buckets {
		delta := bucket.count
		if baseline != nil {
			delta -= baseline.buckets[i].count
		}
		total.buckets[i].leValue = bucket.leValue
		total.buckets[i].count += delta
	}
}

// QuantileForSeries combines the observations each label set gained in the window.
// On the first scrape the cumulative counts are the only observations available.
func QuantileForSeries(percentile int32, metrics []*io_prometheus_client.Metric, history []Series) (float64, Series, bool, error) {
	current := make(Series, len(metrics))
	var layout *Snapshot
	var total *Snapshot
	for _, metric := range metrics {
		if metric.GetHistogram() == nil {
			return 0, nil, false, nil
		}
		now := NewSnapshotOfHistogram(metric.GetHistogram())
		if layout != nil && !now.sameBounds(layout) {
			return 0, nil, false, nil
		}
		layout = now
		labels := make(model.LabelSet, len(metric.GetLabel()))
		for _, label := range metric.GetLabel() {
			labels[model.LabelName(label.GetName())] = model.LabelValue(label.GetValue())
		}
		key := labels.String()
		current[key] = now

		baseline := now.baseline(key, history)
		if len(history) > 0 && baseline == nil {
			continue
		}
		if total == nil {
			total = &Snapshot{buckets: make([]Bucket, len(now.buckets))}
		}
		total.addDelta(now, baseline)
	}
	if total == nil {
		return 0, current, false, nil
	}
	value, err := QuantileInDiff(percentile, total, NewDefaultSnapshot())
	return value, current, err == nil, err
}

func QuantileInDiff(percentile int32, now *Snapshot, past *Snapshot) (float64, error) {
	if percentile < 1 || percentile > 100 {
		return 0, fmt.Errorf("invalid percentile (%v invalid out of [1,100])", percentile)
	}
	if now == nil {
		return 0, fmt.Errorf("now is nil")
	}
	if past == nil {
		return 0, fmt.Errorf("past is nil")
	}
	if now.buckets == nil {
		return 0, fmt.Errorf("now.buckets is nil")
	}
	if past.buckets == nil {
		return 0, fmt.Errorf("past.buckets is nil")
	}

	totalCountDiff := now.count - past.count
	if totalCountDiff < 0 {
		return 0, fmt.Errorf("invalid totalCountDiff (%v invalid out of [0, +Inf))", totalCountDiff)
	}
	if totalCountDiff == 0 {
		return 0, nil
	}

	length := len(now.buckets)
	pastBucketsIsDefault := len(past.buckets) == 0
	if !pastBucketsIsDefault && length != len(past.buckets) {
		return 0, fmt.Errorf("unmatched buckets lengths (len(now.buckets): %v, len(past.buckets): %v)", length, len(past.buckets))
	}
	rankFracMolecular := totalCountDiff * int64(percentile)
	rankCeil := rankFracMolecular / 100
	if rankFracMolecular%100 > 0 {
		rankCeil++
	}
	lowValue := 0.0
	lastHighRank := int64(0)
	for i := range length {
		nowBucket := now.buckets[i]
		lowRank := lastHighRank + 1
		highRank := nowBucket.count
		if !pastBucketsIsDefault {
			pastBucket := past.buckets[i]
			highRank -= pastBucket.count
		}
		if highRank < lastHighRank {
			return 0, fmt.Errorf("non-decreasing is broken")
		}
		countBucket := highRank - lowRank + 1
		highValue := nowBucket.leValue
		if math.IsInf(highValue, 1) {
			highValue = lowValue * 2.0
		}
		if countBucket > 0 && rankCeil <= highRank {
			result := highValue - float64(highRank-rankCeil)*(highValue-lowValue)/float64(countBucket)
			return result, nil
		}
		lowValue = highValue
		lastHighRank = highRank
	}
	return 0, fmt.Errorf("percentile %v not found", percentile)
}
