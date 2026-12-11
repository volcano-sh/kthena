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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRedisGC_GCStaleFields(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	kv := &redisGC{client: client}

	ctx := context.Background()
	hash := uint64(444)
	key := KVCacheAwareBlock{ModelName: "qwen", ChunkHash: hash}.String(kvCacheKeyPrefix)
	now := fmt.Sprintf("%d", time.Now().Unix())
	stale := fmt.Sprintf("%d", time.Now().Add(-25*time.Hour).Unix())
	if err := client.HSet(ctx, key,
		"pod-1", now,
		"pod-1.default", now,
		"pod-2.default", now,
		"pod-3.default", stale,
	).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	kv.gcStaleFields(ctx)

	exists, err := client.HExists(ctx, key, "pod-3.default").Result()
	if err != nil {
		t.Fatalf("failed to check pod-3.default: %v", err)
	}
	if exists {
		t.Errorf("expected pod-3.default to be removed")
	}
	for _, pod := range []string{"pod-1", "pod-1.default", "pod-2.default"} {
		exists, err := client.HExists(ctx, key, pod).Result()
		if err != nil {
			t.Fatalf("failed to check %s: %v", pod, err)
		}
		if !exists {
			t.Errorf("expected %s to remain", pod)
		}
	}
}

// TestRedisBreaker_OpensAndProbeRecovers verifies the breaker opens after the
// failure threshold, fails fast during the cooldown, then lets one probe
// through whose success closes it and resets the cooldown.
func TestRedisBreaker_OpensAndProbeRecovers(t *testing.T) {
	b := &redisBreaker{}
	b.cooldown = time.Millisecond // shorten the cooldown for the test

	if ok, probe := b.allowQuery(); !ok || probe {
		t.Fatal("a fresh breaker must allow a normal (non-probe) query")
	}

	for range redisFailThreshold {
		b.report(false, fmt.Errorf("boom"))
	}
	if !b.unavailable {
		t.Fatalf("breaker must be open after %d failures", redisFailThreshold)
	}
	if ok, _ := b.allowQuery(); ok {
		t.Fatal("breaker must fail fast during the cooldown")
	}

	time.Sleep(5 * time.Millisecond) // let the cooldown expire

	ok, probe := b.allowQuery()
	if !ok || !probe {
		t.Fatal("breaker must allow exactly one probe after the cooldown")
	}
	b.report(probe, nil)
	if b.unavailable {
		t.Fatal("a successful probe must close the breaker")
	}
	if b.cooldown != redisCooldownBase {
		t.Fatalf("cooldown must reset to %v after recovery, got %v", redisCooldownBase, b.cooldown)
	}
	if ok, _ := b.allowQuery(); !ok {
		t.Fatal("breaker must allow queries once closed")
	}
}

// TestRedisBreaker_FailedProbeBacksOff verifies a failed half-open probe keeps
// the breaker open, doubles the cooldown, and releases the probe slot.
func TestRedisBreaker_FailedProbeBacksOff(t *testing.T) {
	b := &redisBreaker{}
	b.unavailable = true
	b.cooldown = time.Millisecond
	b.cooldownUntil = time.Now() // already expired

	ok, probe := b.allowQuery()
	if !ok || !probe {
		t.Fatal("cooldown expired, a probe must be allowed")
	}
	if !b.probing {
		t.Fatal("the probe slot must be taken")
	}

	b.report(probe, fmt.Errorf("boom")) // the probe failed
	if !b.unavailable {
		t.Fatal("breaker must stay open after a failed probe")
	}
	if b.cooldown != 2*time.Millisecond {
		t.Fatalf("cooldown must double after a failed probe, got %v", b.cooldown)
	}
	if b.probing {
		t.Fatal("the probe slot must be released after the probe ends")
	}
	if ok, _ := b.allowQuery(); ok {
		t.Fatal("breaker must fail fast during the new cooldown")
	}
}

// TestRedisBreaker_OnlyOneProbe verifies that after the cooldown expires,
// exactly one concurrent request becomes the probe and the rest fail fast.
func TestRedisBreaker_OnlyOneProbe(t *testing.T) {
	b := &redisBreaker{}
	b.unavailable = true
	b.cooldownUntil = time.Now() // expired

	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := b.allowQuery(); ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != 1 {
		t.Fatalf("exactly one probe must be allowed, got %d", got)
	}
}

// TestRedisBreaker_InFlightQueryDoesNotCloseBreaker verifies that a query that
// started before the breaker opened does not close it (on success) or extend
// the cooldown (on failure) when it returns afterwards.
func TestRedisBreaker_InFlightQueryDoesNotCloseBreaker(t *testing.T) {
	b := &redisBreaker{}
	b.cooldown = redisCooldownBase

	// An in-flight normal query captured before the breaker opens.
	if ok, probe := b.allowQuery(); !ok || probe {
		t.Fatal("a normal query must be allowed while closed")
	}

	// Meanwhile the breaker opens from other failures.
	for range redisFailThreshold {
		b.report(false, fmt.Errorf("boom"))
	}
	if !b.unavailable {
		t.Fatal("breaker must be open")
	}
	base := b.cooldown

	// The in-flight query now returns successfully: it must NOT close the breaker.
	b.report(false, nil)
	if !b.unavailable {
		t.Fatal("a query started before the breaker opened must not close it on success")
	}
	if b.cooldown != base {
		t.Fatalf("cooldown must be unchanged, got %v want %v", b.cooldown, base)
	}

	// An in-flight query returning a failure must NOT extend the cooldown.
	b.report(false, fmt.Errorf("boom"))
	if b.cooldown != base {
		t.Fatalf("an in-flight failure must not back off the cooldown, got %v want %v", b.cooldown, base)
	}
}
