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
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

var (
	onFlightPodA = OnFlightPod{Name: types.NamespacedName{Namespace: "ns", Name: "pod-a"}, UID: "uid-a"}
	onFlightPodB = OnFlightPod{Name: types.NamespacedName{Namespace: "ns", Name: "pod-b"}, UID: "uid-b"}
	onFlightPods = []OnFlightPod{onFlightPodA, onFlightPodB}
)

func newTestRedis(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return client, mr
}

// testClock is the clock the counters of one test share.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// newTestOnFlightCounters returns one counter per router ID, all on the same
// Redis and the same clock.
func newTestOnFlightCounters(t *testing.T, routerIDs ...string) ([]*RedisOnFlightCounter, *miniredis.Miniredis, *testClock) {
	t.Helper()
	client, mr := newTestRedis(t)
	clock := &testClock{now: time.Now()}
	counters := make([]*RedisOnFlightCounter, len(routerIDs))
	for i, id := range routerIDs {
		counters[i] = newRedisOnFlightCounter(client, id, onFlightTTL)
		counters[i].now = clock.Now
	}
	return counters, mr, clock
}

func routerIDsInRedis(t *testing.T, mr *miniredis.Miniredis) []string {
	t.Helper()
	if !mr.Exists(onFlightRoutersKey) {
		return nil
	}
	ids, err := mr.ZMembers(onFlightRoutersKey)
	require.NoError(t, err)
	return ids
}

func TestRedisOnFlightCounterFetchOthersSumsOtherRouters(t *testing.T) {
	counters, _, _ := newTestOnFlightCounters(t, "r1", "r2", "r3")
	r1, r2, r3 := counters[0], counters[1], counters[2]
	ctx := context.Background()

	require.NoError(t, r1.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 2, onFlightPodB: 1}))
	require.NoError(t, r2.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 3}))

	got, err := r3.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 5, onFlightPodB: 1}, got)

	got, err = r1.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 3}, got,
		"a router must not count its own published counts")

	got, err = r3.FetchOthers(ctx, []OnFlightPod{onFlightPodB})
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodB: 1}, got,
		"only the requested pods must be read")
}

func TestRedisOnFlightCounterFetchOthersWithoutPodsReadsNothing(t *testing.T) {
	counters, mr, _ := newTestOnFlightCounters(t, "r1")
	before := mr.CommandCount()
	got, err := counters[0].FetchOthers(context.Background(), nil)
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.Equal(t, before, mr.CommandCount())
}

func TestRedisOnFlightCounterPublishReplacesPreviousCounts(t *testing.T) {
	counters, mr, _ := newTestOnFlightCounters(t, "r1", "r2")
	r1, r2 := counters[0], counters[1]
	ctx := context.Background()

	require.NoError(t, r1.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 2, onFlightPodB: 1}))
	require.NoError(t, r1.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	got, err := r2.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 1}, got,
		"a pod whose requests all finished must drop out")
	assert.Equal(t, onFlightTTL, mr.TTL(onFlightRouterKey("r1")), "a publish must set the expiry")
	assert.Equal(t, []string{"r1"}, routerIDsInRedis(t, mr))

	require.NoError(t, r1.Publish(ctx, nil))
	assert.False(t, mr.Exists(onFlightRouterKey("r1")))
	assert.Empty(t, routerIDsInRedis(t, mr), "a router without requests in flight must not stay listed")
	got, err = r2.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestRedisOnFlightCounterCountsOfDeadRouterExpire(t *testing.T) {
	counters, mr, clock := newTestOnFlightCounters(t, "dead", "live", "reader")
	dead, live, reader := counters[0], counters[1], counters[2]
	ctx := context.Background()

	require.NoError(t, dead.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 10}))
	require.NoError(t, live.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	got, err := reader.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 11}, got)

	// "dead" stops publishing; "live" keeps refreshing its counts.
	mr.FastForward(onFlightTTL / 2)
	require.NoError(t, live.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	mr.FastForward(onFlightTTL / 2)

	got, err = reader.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 1}, got,
		"the counts of a router that stopped publishing must expire")
	assert.ElementsMatch(t, []string{"dead", "live"}, routerIDsInRedis(t, mr),
		"an ID must not be removed only because its hash is missing")

	// Long after its last publish, the ID of "dead" is removed; "live" stays.
	clock.Advance(onFlightRouterIdleTimeout + time.Second)
	require.NoError(t, live.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	_, err = reader.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"live"}, routerIDsInRedis(t, mr))

	// A router whose ID was removed while it was alive lists itself again.
	require.NoError(t, dead.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 2}))
	got, err = reader.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 3}, got)
}

func TestRedisOnFlightCounterPublishRemovesIdleRouters(t *testing.T) {
	counters, mr, clock := newTestOnFlightCounters(t, "dead", "live")
	dead, live := counters[0], counters[1]
	ctx := context.Background()

	require.NoError(t, dead.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	clock.Advance(onFlightRouterIdleTimeout + time.Second)
	require.NoError(t, live.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	assert.Equal(t, []string{"live"}, routerIDsInRedis(t, mr))
}

func TestRedisOnFlightCounterWithdraw(t *testing.T) {
	counters, mr, _ := newTestOnFlightCounters(t, "r1", "r2")
	r1, r2 := counters[0], counters[1]
	ctx := context.Background()

	require.NoError(t, r1.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 2}))
	require.NoError(t, r1.Withdraw(ctx))
	assert.False(t, mr.Exists(onFlightRouterKey("r1")))
	assert.Empty(t, routerIDsInRedis(t, mr))

	require.NoError(t, r1.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	assert.False(t, mr.Exists(onFlightRouterKey("r1")), "Publish must do nothing after Withdraw")
	got, err := r2.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestRedisOnFlightCounterFetchOthersSkipsInvalidCounts(t *testing.T) {
	counters, mr, clock := newTestOnFlightCounters(t, "reader")
	reader := counters[0]
	key := onFlightRouterKey("other")
	_, err := mr.ZAdd(onFlightRoutersKey, float64(clock.Now().UnixMilli()), "other")
	require.NoError(t, err)
	mr.HSet(key, podOnFlightField(onFlightPodA), "4")
	mr.HSet(key, podOnFlightField(onFlightPodB), "not-a-number")

	got, err := reader.FetchOthers(context.Background(), onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 4}, got)
}

func TestRedisOnFlightCounterSeparatesPods(t *testing.T) {
	counters, _, _ := newTestOnFlightCounters(t, "r1", "r2")
	ctx := context.Background()
	a := OnFlightPod{Name: types.NamespacedName{Namespace: "ns1", Name: "pod"}, UID: "uid"}
	b := OnFlightPod{Name: types.NamespacedName{Namespace: "ns2", Name: "pod"}, UID: "uid"}
	recreated := OnFlightPod{Name: a.Name, UID: "new-uid"}

	require.NoError(t, counters[0].Publish(ctx, map[OnFlightPod]int64{a: 1, b: 2}))
	got, err := counters[1].FetchOthers(ctx, []OnFlightPod{a, b, recreated})
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{a: 1, b: 2}, got)
}

func TestRedisOnFlightCounterReturnsRedisErrors(t *testing.T) {
	counters, mr, _ := newTestOnFlightCounters(t, "r1")
	c := counters[0]
	ctx := context.Background()
	mr.Close()

	assert.Error(t, c.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	_, err := c.FetchOthers(ctx, onFlightPods)
	assert.Error(t, err)
	assert.Error(t, c.Withdraw(ctx))
}

// newStalledOnFlightCounter returns a counter on a Redis that reads commands
// but never replies.
func newStalledOnFlightCounter(t *testing.T) (*RedisOnFlightCounter, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	received := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
			go func() {
				buf := make([]byte, 4096)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
					select {
					case received <- struct{}{}:
					default:
					}
				}
			}()
		}
	}()
	client := redis.NewClient(&redis.Options{
		Addr:                  ln.Addr().String(),
		ContextTimeoutEnabled: true, // as utils.TryGetRedisClient sets it
		ReadTimeout:           time.Minute,
		WriteTimeout:          time.Minute,
	})
	t.Cleanup(func() { _ = client.Close() })
	return newRedisOnFlightCounter(client, "r1", onFlightTTL), received
}

func TestRedisOnFlightCounterStopsAtDeadlineWhenRedisDoesNotReply(t *testing.T) {
	counts := map[OnFlightPod]int64{onFlightPodA: 1}
	tests := []struct {
		name string
		call func(context.Context, *RedisOnFlightCounter) error
	}{
		{name: "publish", call: func(ctx context.Context, c *RedisOnFlightCounter) error {
			return c.Publish(ctx, counts)
		}},
		{name: "fetch others", call: func(ctx context.Context, c *RedisOnFlightCounter) error {
			_, err := c.FetchOthers(ctx, onFlightPods)
			return err
		}},
		{name: "withdraw", call: func(ctx context.Context, c *RedisOnFlightCounter) error {
			return c.Withdraw(ctx)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newStalledOnFlightCounter(t)
			ctx, cancel := context.WithTimeout(context.Background(), onFlightRedisTimeout)
			defer cancel()

			start := time.Now()
			assert.Error(t, tt.call(ctx, c))
			assert.Less(t, time.Since(start), time.Second)
		})
	}
}

func TestRedisOnFlightCounterWithdrawDuringStalledPublish(t *testing.T) {
	c, received := newStalledOnFlightCounter(t)
	publishDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), onFlightRedisTimeout)
		defer cancel()
		publishDone <- c.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1})
	}()
	<-received

	const withdrawBudget = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), withdrawBudget)
	defer cancel()
	start := time.Now()
	assert.Error(t, c.Withdraw(ctx))
	assert.Less(t, time.Since(start), withdrawBudget+500*time.Millisecond)
	assert.Error(t, <-publishDone)
}

func TestRedisOnFlightCounterNextPublishCorrectsFailedPublish(t *testing.T) {
	counters, mr, _ := newTestOnFlightCounters(t, "writer", "reader")
	writer, reader := counters[0], counters[1]
	ctx := context.Background()

	require.NoError(t, writer.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 2, onFlightPodB: 1}))

	// One request to each pod finishes while Redis is unreachable.
	mr.Close()
	require.Error(t, writer.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	require.NoError(t, mr.Restart())
	got, err := reader.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 2, onFlightPodB: 1}, got,
		"a failed publish must leave the previous counts in place")

	require.NoError(t, writer.Publish(ctx, map[OnFlightPod]int64{onFlightPodA: 1}))
	got, err = reader.FetchOthers(ctx, onFlightPods)
	require.NoError(t, err)
	assert.Equal(t, map[OnFlightPod]int64{onFlightPodA: 1}, got,
		"the next publish must replace the counts the failed one left behind")
	assert.Equal(t, onFlightTTL, mr.TTL(onFlightRouterKey("writer")))
}

func TestNewOnFlightRouterIDIsUniquePerProcess(t *testing.T) {
	host, err := os.Hostname()
	require.NoError(t, err)

	a, b := newOnFlightRouterID(), newOnFlightRouterID()
	assert.NotEqual(t, a, b)
	assert.True(t, strings.HasPrefix(a, host+"/"), "the ID %q should start with the host name", a)
}
