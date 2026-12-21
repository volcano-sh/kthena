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

package datastore

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeOnFlightCounter records what the store publishes and returns others, or
// fetchErr, as the other routers' counts, after fetchDelay.
type fakeOnFlightCounter struct {
	mu         sync.Mutex
	published  []map[OnFlightPod]int64
	others     map[OnFlightPod]int64
	fetchErr   error
	fetchDelay time.Duration
	fetched    [][]OnFlightPod
}

func (f *fakeOnFlightCounter) Publish(_ context.Context, counts map[OnFlightPod]int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.published = append(f.published, maps.Clone(counts))
	return nil
}

func (f *fakeOnFlightCounter) FetchOthers(_ context.Context, podNames []OnFlightPod) (map[OnFlightPod]int64, error) {
	time.Sleep(f.fetchDelay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, podNames)
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return maps.Clone(f.others), nil
}

func (f *fakeOnFlightCounter) fetchedPods() [][]OnFlightPod {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fetched)
}

func (f *fakeOnFlightCounter) Withdraw(context.Context) error { return nil }

func (f *fakeOnFlightCounter) setOthers(others map[OnFlightPod]int64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.others, f.fetchErr = others, err
}

func (f *fakeOnFlightCounter) lastPublished() (map[OnFlightPod]int64, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.published) == 0 {
		return nil, 0
	}
	return f.published[len(f.published)-1], len(f.published)
}

func newOnFlightTestStore(counter OnFlightCounter) *store {
	s := newStore(&fakePodRuntimeInspector{})
	if counter != nil {
		WithRedisOnFlightCounter(counter)(s)
	}
	return s
}

func onFlightTestPod(pod OnFlightPod) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Name.Namespace, Name: pod.Name.Name, UID: pod.UID}}
}

func addOnFlightTestPod(t *testing.T, s *store, pod OnFlightPod) *PodInfo {
	t.Helper()
	require.NoError(t, s.AddOrUpdatePod(onFlightTestPod(pod), nil))
	value, ok := s.pods.Load(pod.Name)
	require.True(t, ok)
	return value.(*PodInfo)
}

// syncOnFlightNow reads the other routers' counts as the periodic background
// read does.
func syncOnFlightNow(s *store) {
	s.refreshOnFlightCountsOnce(context.Background())
}

func TestStoreOnFlightCountsSurvivePodFlap(t *testing.T) {
	s := newOnFlightTestStore(nil)
	podInfo := addOnFlightTestPod(t, s, onFlightPodA)

	for range 3 {
		s.IncrPodOnFlightRequests(onFlightPodA)
	}
	assert.Equal(t, int64(3), podInfo.GetOnFlightRequestNum())

	// The pod is NotReady for a moment; one request finishes meanwhile.
	require.NoError(t, s.DeletePod(onFlightPodA.Name))
	s.DecrPodOnFlightRequests(onFlightPodA)
	podInfo = addOnFlightTestPod(t, s, onFlightPodA)
	assert.Equal(t, int64(2), podInfo.GetOnFlightRequestNum(),
		"the pod's requests still in flight must be counted when it comes back")

	s.DecrPodOnFlightRequests(onFlightPodA)
	s.DecrPodOnFlightRequests(onFlightPodA)
	assert.Equal(t, int64(0), podInfo.GetOnFlightRequestNum())
	assert.Empty(t, s.localOnFlight, "a pod without requests in flight must not keep an entry")
}

func TestStoreOnFlightCountsOfOtherRoutersSurvivePodFlap(t *testing.T) {
	counter := &fakeOnFlightCounter{}
	s := newOnFlightTestStore(counter)
	podInfo := addOnFlightTestPod(t, s, onFlightPodA)
	s.IncrPodOnFlightRequests(onFlightPodA)
	counter.setOthers(map[OnFlightPod]int64{onFlightPodA: 5}, nil)
	syncOnFlightNow(s)
	require.Equal(t, int64(6), podInfo.GetOnFlightRequestNum())

	// The pod is NotReady for a moment and comes back before the next read.
	require.NoError(t, s.DeletePod(onFlightPodA.Name))
	podInfo = addOnFlightTestPod(t, s, onFlightPodA)
	assert.Equal(t, int64(6), podInfo.GetOnFlightRequestNum(),
		"a pod that comes back must count the other routers' requests read last, not only this router's")
}

func TestStoreOnFlightCountsOfRecreatedPod(t *testing.T) {
	counter := &fakeOnFlightCounter{}
	s := newOnFlightTestStore(counter)
	addOnFlightTestPod(t, s, onFlightPodA)
	s.IncrPodOnFlightRequests(onFlightPodA)
	s.IncrPodOnFlightRequests(onFlightPodA)
	counter.setOthers(map[OnFlightPod]int64{onFlightPodA: 5}, nil)
	syncOnFlightNow(s)

	require.NoError(t, s.DeletePod(onFlightPodA.Name))
	recreated := OnFlightPod{Name: onFlightPodA.Name, UID: "uid-a2"}
	podInfo := addOnFlightTestPod(t, s, recreated)
	assert.Equal(t, int64(0), podInfo.GetOnFlightRequestNum())

	s.IncrPodOnFlightRequests(recreated)
	s.DecrPodOnFlightRequests(onFlightPodA)
	assert.Equal(t, int64(1), podInfo.GetOnFlightRequestNum())

	require.NoError(t, s.publishOnFlightCountsOnce(context.Background()))
	published, _ := counter.lastPublished()
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 1, recreated: 1}, published)
}

func TestStoreOnFlightCountsOfPodRecreatedInPlace(t *testing.T) {
	counter := &fakeOnFlightCounter{}
	s := newOnFlightTestStore(counter)
	podInfo := addOnFlightTestPod(t, s, onFlightPodA)
	s.IncrPodOnFlightRequests(onFlightPodA)
	s.IncrPodOnFlightRequests(onFlightPodA)
	counter.setOthers(map[OnFlightPod]int64{onFlightPodA: 5}, nil)
	syncOnFlightNow(s)
	require.Equal(t, int64(7), podInfo.GetOnFlightRequestNum())

	// The pod is recreated under the same name and updated without being
	// deleted from the store first.
	recreated := OnFlightPod{Name: onFlightPodA.Name, UID: "uid-a2"}
	require.NoError(t, s.AddOrUpdatePod(onFlightTestPod(recreated), nil))
	assert.Equal(t, int64(0), podInfo.GetOnFlightRequestNum(),
		"a recreated pod must not count the old pod's requests")

	s.IncrPodOnFlightRequests(recreated)
	s.DecrPodOnFlightRequests(onFlightPodA)
	assert.Equal(t, int64(1), podInfo.GetOnFlightRequestNum())
}

func TestStoreOnFlightCountNeverBelowZero(t *testing.T) {
	s := newOnFlightTestStore(nil)
	podInfo := addOnFlightTestPod(t, s, onFlightPodA)

	s.DecrPodOnFlightRequests(onFlightPodA)
	assert.Equal(t, int64(0), podInfo.GetOnFlightRequestNum())
	assert.Empty(t, s.localOnFlight)

	s.IncrPodOnFlightRequests(onFlightPodA)
	assert.Equal(t, int64(1), podInfo.GetOnFlightRequestNum())
}

func TestStoreOnFlightCountsAddOtherRouters(t *testing.T) {
	counter := &fakeOnFlightCounter{}
	s := newOnFlightTestStore(counter)
	podA := addOnFlightTestPod(t, s, onFlightPodA)
	podB := addOnFlightTestPod(t, s, onFlightPodB)

	s.IncrPodOnFlightRequests(onFlightPodA)
	s.IncrPodOnFlightRequests(onFlightPodA)
	counter.setOthers(map[OnFlightPod]int64{onFlightPodA: 5, onFlightPodB: 1}, nil)
	syncOnFlightNow(s)
	assert.Equal(t, int64(7), podA.GetOnFlightRequestNum())
	assert.Equal(t, int64(1), podB.GetOnFlightRequestNum())

	s.IncrPodOnFlightRequests(onFlightPodA)
	assert.Equal(t, int64(8), podA.GetOnFlightRequestNum(), "the other routers' counts must be kept")
	for range 3 {
		s.DecrPodOnFlightRequests(onFlightPodA)
	}
	assert.Equal(t, int64(5), podA.GetOnFlightRequestNum())

	counter.setOthers(nil, nil)
	syncOnFlightNow(s)
	assert.Equal(t, int64(0), podA.GetOnFlightRequestNum())
	assert.Equal(t, int64(0), podB.GetOnFlightRequestNum())
}

func TestStoreOnFlightCountsOfOtherRoutersExpire(t *testing.T) {
	tests := []struct {
		name        string
		everySecond func(*store, *fakeOnFlightCounter)
		want        int64
	}{
		{
			name:        "no reads",
			everySecond: func(*store, *fakeOnFlightCounter) {},
			want:        1,
		},
		{
			name: "failed reads",
			everySecond: func(s *store, c *fakeOnFlightCounter) {
				c.setOthers(nil, errors.New("redis down"))
				syncOnFlightNow(s)
			},
			want: 1,
		},
		{
			name:        "successful reads",
			everySecond: func(s *store, _ *fakeOnFlightCounter) { syncOnFlightNow(s) },
			want:        6,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				counter := &fakeOnFlightCounter{others: map[OnFlightPod]int64{onFlightPodA: 5}}
				s := newOnFlightTestStore(counter)
				podInfo := addOnFlightTestPod(t, s, onFlightPodA)
				s.IncrPodOnFlightRequests(onFlightPodA)
				syncOnFlightNow(s)
				require.Equal(t, int64(6), podInfo.GetOnFlightRequestNum())

				time.Sleep(time.Second)
				tt.everySecond(s, counter)
				synctest.Wait()
				assert.Equal(t, int64(6), podInfo.GetOnFlightRequestNum())

				for range 4 {
					time.Sleep(time.Second)
					tt.everySecond(s, counter)
					synctest.Wait()
				}
				assert.Equal(t, tt.want, podInfo.GetOnFlightRequestNum())
			})
		})
	}
}

// TestStoreOnFlightCountsOfCrashedRouterExpire runs two routers on one Redis.
// The counts of the one that stops without withdrawing them, as after a crash,
// leave the other's view once they expire.
func TestStoreOnFlightCountsOfCrashedRouterExpire(t *testing.T) {
	client, mr := newTestRedis(t)
	crashed := newOnFlightTestStore(newRedisOnFlightCounter(client, "crashed", onFlightTTL))
	live := newOnFlightTestStore(newRedisOnFlightCounter(client, "live", onFlightTTL))
	addOnFlightTestPod(t, crashed, onFlightPodA)
	podInfo := addOnFlightTestPod(t, live, onFlightPodA)
	ctx := context.Background()

	crashed.IncrPodOnFlightRequests(onFlightPodA)
	crashed.IncrPodOnFlightRequests(onFlightPodA)
	live.IncrPodOnFlightRequests(onFlightPodA)
	require.NoError(t, crashed.publishOnFlightCountsOnce(ctx))
	require.NoError(t, live.publishOnFlightCountsOnce(ctx))
	syncOnFlightNow(live)
	assert.Equal(t, int64(3), podInfo.GetOnFlightRequestNum())

	// "crashed" stops publishing; "live" keeps going.
	mr.FastForward(onFlightTTL / 2)
	require.NoError(t, live.publishOnFlightCountsOnce(ctx))
	mr.FastForward(onFlightTTL / 2)
	syncOnFlightNow(live)
	assert.Equal(t, int64(1), podInfo.GetOnFlightRequestNum())
}

func TestStorePublishesOnFlightCountsPeriodically(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &fakeOnFlightCounter{}
		s := &store{
			initialSynced:         &atomic.Bool{},
			metricsScrapeInterval: time.Hour,
			podRuntimeInspector:   &fakePodRuntimeInspector{},
		}
		WithRedisOnFlightCounter(counter)(s)
		ctx, cancel := context.WithCancel(context.Background())
		s.Run(ctx)

		s.IncrPodOnFlightRequests(onFlightPodA)
		time.Sleep(onFlightPublishInterval)
		synctest.Wait()
		published, n := counter.lastPublished()
		assert.Equal(t, 1, n)
		assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 1}, published)

		s.DecrPodOnFlightRequests(onFlightPodA)
		time.Sleep(onFlightPublishInterval)
		synctest.Wait()
		published, n = counter.lastPublished()
		assert.Equal(t, 2, n)
		assert.Empty(t, published, "a publish without requests in flight must clear this router's counts")

		cancel()
		synctest.Wait()
		time.Sleep(onFlightPublishInterval)
		_, n = counter.lastPublished()
		assert.Equal(t, 2, n, "publishing must stop with the store's context")
	})
}

// TestStoreReadsOnFlightCountsOfOtherRoutersPeriodically checks that an idle
// router keeps reading the other routers' counts, so that its first request
// after a quiet period sees the pods they keep busy.
func TestStoreReadsOnFlightCountsOfOtherRoutersPeriodically(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := &fakeOnFlightCounter{
			others:     map[OnFlightPod]int64{onFlightPodA: 5},
			fetchDelay: 10 * time.Millisecond,
		}
		s := newOnFlightTestStore(counter)
		s.metricsScrapeInterval = time.Hour
		podInfo := addOnFlightTestPod(t, s, onFlightPodA)
		ctx, cancel := context.WithCancel(context.Background())
		s.Run(ctx)

		time.Sleep(onFlightPublishInterval + counter.fetchDelay)
		synctest.Wait()
		assert.Equal(t, int64(5), podInfo.GetOnFlightRequestNum())
		assert.Equal(t, [][]OnFlightPod{{onFlightPodA}}, counter.fetchedPods(),
			"only the pods in the store must be read")

		// The other routers get busier while this one gets no requests.
		counter.setOthers(map[OnFlightPod]int64{onFlightPodA: 50}, nil)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Equal(t, int64(50), podInfo.GetOnFlightRequestNum(),
			"an idle router must still see the other routers' counts")

		cancel()
		synctest.Wait()
		n := len(counter.fetchedPods())
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Len(t, counter.fetchedPods(), n, "reads must stop with the store's context")
	})
}

// TestStoreOnFlightCountsConcurrentUpdates runs request accounting, reads of
// the other routers' counts, publishes and pod flaps at the same time. Run it
// with -race. Every write of a pod's count must hold the current sum, so a
// request in flight is always counted, and the counts must settle once the
// requests finish.
func TestStoreOnFlightCountsConcurrentUpdates(t *testing.T) {
	counter := &fakeOnFlightCounter{}
	counter.setOthers(map[OnFlightPod]int64{onFlightPodA: 5, onFlightPodB: 3}, nil)
	s := newOnFlightTestStore(counter)
	addOnFlightTestPod(t, s, onFlightPodA)
	addOnFlightTestPod(t, s, onFlightPodB)
	podB := onFlightTestPod(onFlightPodB)
	ctx := context.Background()

	const workers, iterations = 8, 500
	stop := make(chan struct{})
	var background sync.WaitGroup
	loop := func(f func()) {
		background.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					f()
				}
			}
		})
	}
	loop(func() { s.refreshOnFlightCountsOnce(ctx) })
	loop(func() { _ = s.publishOnFlightCountsOnce(ctx) })
	// Pod B goes NotReady and comes back over and over.
	loop(func() {
		_ = s.DeletePod(onFlightPodB.Name)
		_ = s.AddOrUpdatePod(podB, nil)
	})

	var requests sync.WaitGroup
	for range workers {
		requests.Go(func() {
			for range iterations {
				s.IncrPodOnFlightRequests(onFlightPodA)
				// Pod A never leaves the store, so its count must include
				// at least this request, whatever runs at the same time.
				if n := s.GetPodInfo(onFlightPodA.Name).GetOnFlightRequestNum(); n < 1 {
					t.Errorf("pod A counts %d requests while one is in flight", n)
				}
				s.IncrPodOnFlightRequests(onFlightPodB)
				s.DecrPodOnFlightRequests(onFlightPodB)
				s.DecrPodOnFlightRequests(onFlightPodA)
			}
		})
	}
	requests.Wait()
	close(stop)
	background.Wait()

	require.NoError(t, s.AddOrUpdatePod(podB, nil))
	syncOnFlightNow(s)
	require.NoError(t, s.publishOnFlightCountsOnce(ctx))
	assert.Empty(t, s.localOnFlight, "all of this router's requests finished")
	assert.Equal(t, int64(5), s.GetPodInfo(onFlightPodA.Name).GetOnFlightRequestNum())
	assert.Equal(t, int64(3), s.GetPodInfo(onFlightPodB.Name).GetOnFlightRequestNum())
	published, _ := counter.lastPublished()
	assert.Empty(t, published, "the last publish must show no requests of this router in flight")
}
