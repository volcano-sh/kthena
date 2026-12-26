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

package sessionsticky

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

// Store persists session key → ModelServer backend binding with TTL.
type Store interface {
	Get(ctx context.Context, key string) (Binding, bool)
	Delete(ctx context.Context, key string)
	// Commit sets or refreshes binding; returns the canonical binding
	// (may differ when another replica wins under Redis).
	Commit(ctx context.Context, key string, binding Binding, ttl time.Duration) (Binding, error)
	// Rebind replaces expected with next when the stored binding is still
	// expected, or writes next when the key is missing. A newer binding
	// written by another request is left unchanged and returned.
	Rebind(ctx context.Context, key string, expected, next Binding, ttl time.Duration) (Binding, error)
	Close() error
}

const (
	backendMemory       = "memory"
	backendRedis        = "redis"
	memorySweepInterval = time.Minute
)

// NewStore builds a sticky store from router configuration.
// A nil cfg means session sticky storage is disabled.
func NewStore(cfg *conf.SessionStickyConfig) (Store, error) {
	if cfg == nil {
		return nil, nil
	}
	if strings.EqualFold(cfg.Backend, "") || strings.EqualFold(cfg.Backend, backendMemory) {
		return NewMemoryStore(), nil
	}
	if strings.EqualFold(cfg.Backend, backendRedis) {
		addr := ""
		if cfg.Redis != nil {
			addr = strings.TrimSpace(cfg.Redis.Address)
		}
		if addr == "" {
			return nil, fmt.Errorf("sessionSticky.redis.address is required when backend is redis")
		}
		return NewRedisStore(addr)
	}
	return nil, fmt.Errorf("sessionSticky.backend %q is invalid (use memory or redis)", cfg.Backend)
}

type memoryEntry struct {
	binding Binding
	until   time.Time
}

// MemoryStore is a process-local TTL map with a background sweeper.
type MemoryStore struct {
	mu       sync.RWMutex
	m        map[string]memoryEntry
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func NewMemoryStore() *MemoryStore {
	s := &MemoryStore{
		m:      make(map[string]memoryEntry),
		stopCh: make(chan struct{}),
	}
	s.wg.Add(1)
	go s.sweepLoop()
	return s
}

func (s *MemoryStore) sweepLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(memorySweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.sweepExpired()
		}
	}
}

func (s *MemoryStore) sweepExpired() {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.m {
		if !e.until.After(now) {
			klog.InfoS("session sticky: binding expired", "key", k)
			delete(s.m, k)
		}
	}
}

func (s *MemoryStore) Get(_ context.Context, key string) (Binding, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.m[key]
	if !ok || !e.until.After(time.Now()) || !e.binding.Valid() {
		return Binding{}, false
	}
	return e.binding, true
}

func (s *MemoryStore) Delete(_ context.Context, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
}

func (s *MemoryStore) Commit(_ context.Context, key string, binding Binding, ttl time.Duration) (Binding, error) {
	if !binding.Valid() {
		return Binding{}, fmt.Errorf("invalid session sticky binding")
	}
	if ttl <= 0 {
		ttl = time.Second
	}
	now := time.Now()
	until := now.Add(ttl)

	s.mu.Lock()
	defer s.mu.Unlock()

	cur, ok := s.m[key]
	if ok && cur.until.After(now) && cur.binding.Valid() {
		if !cur.binding.Equal(binding) {
			return cur.binding, nil
		}
		s.m[key] = memoryEntry{binding: binding, until: until}
		return binding, nil
	}
	s.m[key] = memoryEntry{binding: binding, until: until}
	return binding, nil
}

func (s *MemoryStore) Rebind(_ context.Context, key string, expected, next Binding, ttl time.Duration) (Binding, error) {
	if !next.Valid() {
		return Binding{}, fmt.Errorf("invalid session sticky binding")
	}
	if ttl <= 0 {
		ttl = time.Second
	}
	now := time.Now()
	until := now.Add(ttl)

	s.mu.Lock()
	defer s.mu.Unlock()

	cur, ok := s.m[key]
	if ok && cur.until.After(now) && cur.binding.Valid() && !cur.binding.Equal(expected) {
		return cur.binding, nil
	}
	s.m[key] = memoryEntry{binding: next, until: until}
	return next, nil
}

func (s *MemoryStore) Close() error {
	s.stopOnce.Do(func() { close(s.stopCh) })
	s.wg.Wait()
	return nil
}

// RedisStore uses a Redis hash with compare-and-refresh semantics.
type RedisStore struct {
	rdb *redis.Client
}

// stickyCommitScript: create hash if missing; refresh TTL if same binding; otherwise return existing fields.
// Returns {modelServer, pod, prefillPod}.
const stickyCommitScript = `
local ms = redis.call('HGET', KEYS[1], 'modelServer')
local pod = redis.call('HGET', KEYS[1], 'pod')
local prefill = redis.call('HGET', KEYS[1], 'prefillPod')
if (not ms) or (not pod) then
  redis.call('HSET', KEYS[1], 'modelServer', ARGV[1], 'pod', ARGV[2], 'prefillPod', ARGV[3])
  redis.call('EXPIRE', KEYS[1], tonumber(ARGV[4]))
  return {ARGV[1], ARGV[2], ARGV[3]}
elseif ms == ARGV[1] and pod == ARGV[2] and (prefill or '') == ARGV[3] then
  redis.call('EXPIRE', KEYS[1], tonumber(ARGV[4]))
  return {ARGV[1], ARGV[2], ARGV[3]}
else
  return {ms, pod, prefill or ''}
end
`

// stickyRebindScript: write next if the key is missing or still holds expected;
// otherwise return the newer stored binding.
const stickyRebindScript = `
local ms = redis.call('HGET', KEYS[1], 'modelServer')
local pod = redis.call('HGET', KEYS[1], 'pod')
local prefill = redis.call('HGET', KEYS[1], 'prefillPod')
if (not ms) or (not pod) or (ms == ARGV[1] and pod == ARGV[2] and (prefill or '') == ARGV[3]) then
  redis.call('HSET', KEYS[1], 'modelServer', ARGV[4], 'pod', ARGV[5], 'prefillPod', ARGV[6])
  redis.call('EXPIRE', KEYS[1], tonumber(ARGV[7]))
  return {ARGV[4], ARGV[5], ARGV[6]}
end
return {ms, pod, prefill or ''}
`

func NewRedisStore(addr string) (*RedisStore, error) {
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("redis ping for session sticky: %w", err)
	}
	klog.InfoS("session sticky store using Redis", "address", addr)
	return &RedisStore{rdb: rdb}, nil
}

func (s *RedisStore) Get(ctx context.Context, key string) (Binding, bool) {
	vals, err := s.rdb.HMGet(ctx, key, redisFieldModelServer, redisFieldPod, redisFieldPrefillPod).Result()
	if err == redis.Nil {
		return Binding{}, false
	}
	if err != nil {
		klog.Errorf("session sticky redis HMGET: %v", err)
		return Binding{}, false
	}
	b, ok := bindingFromRedisFields(vals)
	if !ok {
		return Binding{}, false
	}
	return b, true
}

func (s *RedisStore) Delete(ctx context.Context, key string) {
	if err := s.rdb.Del(ctx, key).Err(); err != nil {
		klog.Errorf("session sticky redis DEL: %v", err)
	}
}

func (s *RedisStore) Commit(ctx context.Context, key string, binding Binding, ttl time.Duration) (Binding, error) {
	if !binding.Valid() {
		return Binding{}, fmt.Errorf("invalid session sticky binding")
	}
	sec := int(ttl / time.Second)
	if sec < 1 {
		sec = 1
	}
	res, err := s.rdb.Eval(ctx, stickyCommitScript, []string{key},
		binding.ModelServer, binding.Pod, binding.PrefillPod, sec).Result()
	if err != nil {
		return binding, err
	}
	out, ok := bindingFromLuaResult(res)
	if !ok {
		return binding, nil
	}
	return out, nil
}

func (s *RedisStore) Rebind(ctx context.Context, key string, expected, next Binding, ttl time.Duration) (Binding, error) {
	if !next.Valid() {
		return Binding{}, fmt.Errorf("invalid session sticky binding")
	}
	sec := int(ttl / time.Second)
	if sec < 1 {
		sec = 1
	}
	res, err := s.rdb.Eval(ctx, stickyRebindScript, []string{key},
		expected.ModelServer, expected.Pod, expected.PrefillPod,
		next.ModelServer, next.Pod, next.PrefillPod, sec).Result()
	if err != nil {
		return next, err
	}
	out, ok := bindingFromLuaResult(res)
	if !ok {
		return next, nil
	}
	return out, nil
}

func (s *RedisStore) Close() error {
	return s.rdb.Close()
}

func bindingFromRedisFields(vals []interface{}) (Binding, bool) {
	if len(vals) < 3 {
		return Binding{}, false
	}
	ms, _ := vals[0].(string)
	pod, _ := vals[1].(string)
	prefill, _ := vals[2].(string)
	b := Binding{ModelServer: ms, Pod: pod, PrefillPod: prefill}
	if !b.Valid() {
		return Binding{}, false
	}
	return b, true
}

func bindingFromLuaResult(res interface{}) (Binding, bool) {
	arr, ok := res.([]interface{})
	if !ok {
		return Binding{}, false
	}
	return bindingFromRedisFields(arr)
}
