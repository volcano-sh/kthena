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

package plugins

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

var sharedRedisGCOnce sync.Once

// runSharedRedisGC starts the process-wide block-index GC on first call; later
// calls are no-ops, so the GC runs exactly once.
func runSharedRedisGC(store subscriberStore, keyPrefix string) {
	sharedRedisGCOnce.Do(func() {
		go (&redisGC{client: utils.NewRedisClient(), store: store, keyPrefix: keyPrefix}).runGC(context.Background())
	})
}

// redisGC holds the process-wide Redis client for the kvcache block index and
// runs its GC.
type redisGC struct {
	client *redis.Client
	// store is queried each sweep for the currently live cache owners.
	store subscriberStore
	// keyPrefix scopes the keys the GC scans.
	keyPrefix string
	// gcCursor is the SCAN cursor for the block-index GC. Only touched by runGC.
	gcCursor uint64
}

// runGC periodically removes block-index fields whose pod can no longer serve
// their blocks. It returns when ctx is done.
func (h *redisGC) runGC(ctx context.Context) {
	// A store that has not synced lists no pods, so every owner would look gone.
	if h.store != nil && !cache.WaitForCacheSync(ctx.Done(), h.store.HasSynced) {
		return
	}
	wait.Until(func() { h.gcStaleFields(ctx) }, kvCacheGCInterval, ctx.Done())
}

// gcStaleFields scans batches until the cursor wraps or the tick's time budget runs out.
func (h *redisGC) gcStaleFields(ctx context.Context) {
	scanCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	for {
		keys, nextCursor, err := h.client.Scan(scanCtx, h.gcCursor, h.keyPrefix+"*", kvCacheGCScanSize).Result()
		if err != nil {
			klog.V(4).Infof("KVCacheAware.gcStaleFields: scan failed: %v", err)
			return
		}
		h.gcBatch(ctx, scanCtx, keys)
		if scanCtx.Err() != nil {
			// The cursor stays put, so the next tick retries this batch.
			return
		}
		h.gcCursor = nextCursor
		if nextCursor == 0 {
			return
		}
	}
}

// gcBatch drops the stale fields of keys; only the reads count against scanCtx.
func (h *redisGC) gcBatch(ctx, scanCtx context.Context, keys []string) {
	owners := liveOwners(h.store)
	now := time.Now()
	staleFields := make(map[string][]string)
	for _, key := range keys {
		podTimes, err := h.client.HGetAll(scanCtx, key).Result()
		if scanCtx.Err() != nil {
			break
		}
		if err != nil {
			klog.V(4).Infof("KVCacheAware.gcStaleFields: failed to read %s: %v", key, err)
			continue
		}
		for pod, ts := range podTimes {
			updatedAt, err := strconv.ParseInt(ts, 10, 64)
			if err != nil {
				// An unparsable timestamp is kept, as freshOwners keeps it:
				// a future higher-precision format would otherwise drop every
				// owner at once.
				continue
			}
			if staleOwnership(pod, updatedAt, owners, now) {
				staleFields[key] = append(staleFields[key], pod)
			}
		}
	}
	if len(staleFields) > 0 {
		h.deleteStaleFields(ctx, staleFields)
	}
}

func (h *redisGC) deleteStaleFields(ctx context.Context, staleFields map[string][]string) {
	delCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	pipe := h.client.Pipeline()
	for key, pods := range staleFields {
		pipe.HDel(delCtx, key, pods...)
	}
	if _, err := pipe.Exec(delCtx); err != nil {
		klog.V(4).Infof("KVCacheAware.gcStaleFields: failed to delete stale fields: %v", err)
	}
}

// errRedisCircuitOpen is returned when a chain's redis circuit breaker is open:
// that chain skips querying redis and returns no scores until its half-open
// probe succeeds.
var errRedisCircuitOpen = errors.New("redis circuit open")

const (
	// redisFailThreshold opens a chain's breaker after this many consecutive
	// query failures.
	redisFailThreshold = 3
	// redisCooldownBase is the wait before a half-open probe once the breaker
	// opens; redisCooldownMax caps it as failed probes double it.
	redisCooldownBase = 5 * time.Second
	redisCooldownMax  = 60 * time.Second
)

// redisBreaker is a per-chain circuit breaker driven by the chain's own scoring
// requests (no background goroutine). Its state is guarded by mu: the transitions
// (open, half-open probe, close) read and write several fields together, so a
// mutex keeps them consistent instead of coordinating separate atomics.
type redisBreaker struct {
	mu sync.Mutex
	// unavailable is true while the breaker is open (requests fail fast).
	unavailable bool
	// failures counts consecutive query failures that open the breaker.
	failures int32
	// cooldownUntil is when the current cooldown ends; requests before it fail fast.
	cooldownUntil time.Time
	// cooldown is the current cooldown; a failed probe doubles it.
	cooldown time.Duration
	// probing is true while a half-open probe is in flight (only one at a time).
	probing bool
}

// allowQuery reports whether this request should query redis, and whether it
// is the half-open probe. While open, requests fail fast until the cooldown
// expires, then exactly one request becomes the probe.
func (b *redisBreaker) allowQuery() (ok, probe bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.unavailable {
		return true, false
	}
	if time.Now().Before(b.cooldownUntil) {
		return false, false
	}
	if b.probing {
		return false, false
	}
	b.probing = true
	return b.probing, b.probing
}

// report records the outcome of a query. probe is whether this query was the
// half-open probe (see allowQuery). Only the probe's success closes the breaker;
// a normal query (which may have started before the breaker opened) never closes
// it or backs off the cooldown.
func (b *redisBreaker) report(probe bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if probe {
		b.probing = false // the probe is done; release the slot
		if err != nil {
			// The probe failed: back off further and reopen the cooldown window.
			b.cooldown *= 2
			if b.cooldown <= 0 {
				b.cooldown = redisCooldownBase
			}
			if b.cooldown > redisCooldownMax {
				b.cooldown = redisCooldownMax
			}
			b.cooldownUntil = time.Now().Add(b.cooldown)
			return
		}
		// The probe succeeded: redis is back.
		b.failures = 0
		b.cooldown = redisCooldownBase
		if b.unavailable {
			b.unavailable = false
			klog.Infof("KVCacheAware: redis recovered, circuit closed")
		}
		return
	}

	// A normal query.
	if err == nil {
		b.failures = 0
		if !b.unavailable {
			b.cooldown = redisCooldownBase
		}
		return
	}
	// Ignore a failure that landed after the breaker already opened; only the
	// probe decides whether to keep it open or back off.
	if b.unavailable {
		return
	}
	b.failures++
	if b.failures >= redisFailThreshold {
		if b.cooldown <= 0 {
			b.cooldown = redisCooldownBase
		}
		b.cooldownUntil = time.Now().Add(b.cooldown)
		b.unavailable = true
		klog.Warningf("KVCacheAware: redis unavailable after %d failures, circuit open", redisFailThreshold)
	}
}
