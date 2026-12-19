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
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
)

func TestNewRequestPriorityQueue(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	if pq == nil {
		t.Fatal("NewRequestPriorityQueue(nil) returned nil")
	}
	if pq.Len() != 0 {
		t.Errorf("Expected empty queue, got length %d", pq.Len())
	}
	if pq.stopCh == nil {
		t.Error("stopCh should be initialized")
	}
	if pq.notifyCh == nil {
		t.Error("notifyCh should be initialized")
	}
}

func TestPushAndPopRequest(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	req := &Request{
		UserID:      "user-1",
		ModelName:   "model-1",
		Priority:    1.0,
		RequestTime: time.Now(),
	}

	// Test push
	err := pq.PushRequest(req)
	if err != nil {
		t.Fatalf("PushRequest failed: %v", err)
	}
	if pq.Len() != 1 {
		t.Errorf("Expected queue length 1, got %d", pq.Len())
	}

	// Test pop
	popped, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("PopRequest failed: %v", err)
	}
	if popped.UserID != req.UserID {
		t.Errorf("Expected UserID %s, got %s", req.UserID, popped.UserID)
	}
	if pq.Len() != 0 {
		t.Errorf("Expected queue length 0, got %d", pq.Len())
	}
}

func TestPriorityOrdering(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	now := time.Now()
	requests := []*Request{
		{UserID: "high", Priority: 1.0, RequestTime: now},
		{UserID: "medium", Priority: 2.0, RequestTime: now.Add(time.Second)},
		{UserID: "low", Priority: 3.0, RequestTime: now.Add(2 * time.Second)},
	}

	// Push in reverse priority order
	for i := len(requests) - 1; i >= 0; i-- {
		err := pq.PushRequest(requests[i])
		if err != nil {
			t.Fatalf("PushRequest failed: %v", err)
		}
	}

	// Pop should return in priority order (lower priority value = higher priority)
	expectedOrder := []string{"high", "medium", "low"}
	for i, expected := range expectedOrder {
		req, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("PopRequest failed at index %d: %v", i, err)
		}
		if req.UserID != expected {
			t.Errorf("Expected UserID %s at index %d, got %s", expected, i, req.UserID)
		}
	}
}

func TestFairnessSameUser(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	now := time.Now()
	requests := []*Request{
		{SessionID: "req1", UserID: "user1", Priority: 1.0, RequestTime: now},
		{SessionID: "req2", UserID: "user1", Priority: 1.0, RequestTime: now.Add(time.Second)},
		{SessionID: "req3", UserID: "user1", Priority: 1.0, RequestTime: now.Add(2 * time.Second)},
	}

	// Push in reverse time order
	for i := len(requests) - 1; i >= 0; i-- {
		err := pq.PushRequest(requests[i])
		if err != nil {
			t.Fatalf("PushRequest failed: %v", err)
		}
	}

	// Should return in FIFO order for same user
	expectedOrder := []string{"req1", "req2", "req3"}
	for i, expected := range expectedOrder {
		req, err := pq.popWhenAvailable(context.TODO())
		if err != nil {
			t.Fatalf("PopRequest failed at index %d: %v", i, err)
		}
		if req.SessionID != expected {
			t.Errorf("Expected SessionID %s at index %d, got %s", expected, i, req.SessionID)
		}
	}
}

func TestPopWhenAvailable(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	ctx := context.Background()
	req := &Request{
		SessionID:   "test-async",
		UserID:      "user1",
		Priority:    1.0,
		RequestTime: time.Now(),
	}

	// Start a goroutine to pop when available
	resultCh := make(chan *Request, 1)
	errorCh := make(chan error, 1)
	go func() {
		result, err := pq.popWhenAvailable(ctx)
		if err != nil {
			errorCh <- err
		} else {
			resultCh <- result
		}
	}()

	// Wait a bit to ensure the goroutine is waiting
	time.Sleep(10 * time.Millisecond)

	// Push a request
	err := pq.PushRequest(req)
	if err != nil {
		t.Fatalf("PushRequest failed: %v", err)
	}

	// Should receive the request
	select {
	case result := <-resultCh:
		if result.SessionID != req.SessionID {
			t.Errorf("Expected SessionID %s, got %s", req.SessionID, result.SessionID)
		}
	case err := <-errorCh:
		t.Fatalf("popWhenAvailable failed: %v", err)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("popWhenAvailable timed out")
	}
}

func TestPopWhenAvailableContextCancellation(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start popWhenAvailable
	errorCh := make(chan error, 1)
	go func() {
		_, err := pq.popWhenAvailable(ctx)
		errorCh <- err
	}()

	// Wait a bit, then cancel context
	time.Sleep(10 * time.Millisecond)
	cancel()

	// Should receive context cancellation error
	select {
	case err := <-errorCh:
		if err != context.Canceled {
			t.Errorf("Expected context.Canceled, got %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("popWhenAvailable should have returned with context cancellation")
	}
}

func TestPopWhenAvailableStopChannel(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)

	ctx := context.Background()

	// Start popWhenAvailable
	errorCh := make(chan error, 1)
	go func() {
		_, err := pq.popWhenAvailable(ctx)
		errorCh <- err
	}()

	// Wait a bit, then close the queue
	time.Sleep(10 * time.Millisecond)
	pq.Close()

	// Should receive queue stopped error
	select {
	case err := <-errorCh:
		if err.Error() != "queue stopped" {
			t.Errorf("Expected 'queue stopped', got %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("popWhenAvailable should have returned with stop signal")
	}
}

func TestRunMethod(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// Track processed requests
	processedCh := make(chan *Request, 10)

	// Add requests with notification channels
	for i := 0; i < 3; i++ {
		notifyCh := make(chan struct{})
		req := &Request{
			SessionID:   "req-" + string(rune('1'+i)),
			UserID:      "user1",
			Priority:    float64(i + 1),
			RequestTime: time.Now(),
			NotifyChan:  notifyCh,
		}

		err := pq.PushRequest(req)
		if err != nil {
			t.Fatalf("PushRequest failed: %v", err)
		}

		// Monitor for processing
		go func(r *Request) {
			select {
			case <-r.NotifyChan:
				processedCh <- r
			case <-time.After(time.Second):
				t.Errorf("Request %s was not processed", r.SessionID)
			}
		}(req)
	}

	// Run the queue with 20 QPS (faster processing)
	go pq.Run(ctx, 20)

	// Collect processed requests
	var processed []*Request
	timeout := time.After(400 * time.Millisecond)
	for len(processed) < 3 {
		select {
		case req := <-processedCh:
			processed = append(processed, req)
		case <-timeout:
			t.Fatalf("Timeout waiting for requests to be processed. Got %d requests", len(processed))
		}
	}

	if len(processed) != 3 {
		t.Errorf("Expected 3 processed requests, got %d", len(processed))
	}

	// Validate all expected requests were processed (order can vary due to concurrency)
	expectedSet := map[string]struct{}{"req-1": {}, "req-2": {}, "req-3": {}}
	for _, r := range processed {
		if _, ok := expectedSet[r.SessionID]; !ok {
			t.Errorf("Unexpected SessionID processed: %s", r.SessionID)
		}
	}
}

func TestConcurrentPushPop(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	numGoroutines := 10
	numRequests := 100
	var wg sync.WaitGroup

	// Concurrent pushers
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < numRequests; j++ {
				req := &Request{
					UserID:      fmt.Sprintf("user-%d", id),
					Priority:    float64(j),
					RequestTime: time.Now(),
				}
				err := pq.PushRequest(req)
				if err != nil {
					t.Errorf("PushRequest failed: %v", err)
				}
			}
		}(i)
	}

	// Concurrent poppers
	popped := make(chan *Request, numGoroutines*numRequests)
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < numRequests; j++ {
				req, err := pq.popWhenAvailable(context.Background())

				if err != nil {
					t.Errorf("PopRequest failed: %v", err)
					return
				}
				popped <- req
			}
		}()
	}

	wg.Wait()
	close(popped)

	// Count results
	count := 0
	for range popped {
		count++
	}

	expected := numGoroutines * numRequests
	if count != expected {
		t.Errorf("Expected %d requests, got %d", expected, count)
	}

	// Queue should be empty
	if pq.Len() != 0 {
		t.Errorf("Expected empty queue, got length %d", pq.Len())
	}
}

func TestClose(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)

	// Close should be idempotent
	pq.Close()
	pq.Close() // Should not panic

	// Verify stop channel is closed
	select {
	case <-pq.stopCh:
		// Expected
	default:
		t.Error("stopCh should be closed")
	}
}

func TestPopWhenAvailable_SkipsCancelledRequests(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	now := time.Now()

	// Create a cancelled context for the first request
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	requests := []*Request{
		{UserID: "user1", Priority: 0.5, RequestTime: now, CancelCh: cancelledCtx.Done()},
		{UserID: "user2", Priority: 1.0, RequestTime: now.Add(time.Second)},
	}

	for _, req := range requests {
		if err := pq.PushRequest(req); err != nil {
			t.Fatalf("PushRequest failed: %v", err)
		}
	}

	// Pop should skip cancelled request and return the valid one
	result, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}
	if result.UserID != "user2" {
		t.Errorf("Expected valid request (user2), got %s", result.UserID)
	}
}

func TestPopWhenAvailable_SkipsTimedOutRequests(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	now := time.Now()

	// Create an already-expired context
	expiredCtx, cancel := context.WithDeadline(context.Background(), now.Add(-time.Second))
	defer cancel()

	requests := []*Request{
		{UserID: "user1", Priority: 0.5, RequestTime: now, CancelCh: expiredCtx.Done()},
		{UserID: "user2", Priority: 1.0, RequestTime: now.Add(time.Second)},
	}

	for _, req := range requests {
		if err := pq.PushRequest(req); err != nil {
			t.Fatalf("PushRequest failed: %v", err)
		}
	}

	result, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}
	if result.UserID != "user2" {
		t.Errorf("Expected fresh request (user2), got %s", result.UserID)
	}
}

func TestClose_DrainsPendingWaiters(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)

	// Push requests that will remain in the queue
	for i := 0; i < 5; i++ {
		req := &Request{
			UserID:      "user1",
			ModelName:   "model-1",
			Priority:    float64(i),
			RequestTime: time.Now(),
			NotifyChan:  make(chan struct{}),
		}
		if err := pq.PushRequest(req); err != nil {
			t.Fatalf("PushRequest failed: %v", err)
		}
	}

	if pq.Len() != 5 {
		t.Errorf("Expected 5 items before close, got %d", pq.Len())
	}

	// Close should drain the heap
	pq.Close()

	if pq.Len() != 0 {
		t.Errorf("Expected 0 items after close, got %d", pq.Len())
	}
}

func TestClose_CancelsPendingWaiters(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)

	ctx, cancel := context.WithCancel(context.Background())
	req := &Request{
		ModelName:   "model-1",
		RequestTime: time.Now(),
		NotifyChan:  make(chan struct{}),
		CancelCh:    ctx.Done(),
		Cancel:      cancel,
	}
	if err := pq.PushRequest(req); err != nil {
		t.Fatalf("PushRequest failed: %v", err)
	}

	pq.Close()

	select {
	case <-ctx.Done():
		// Expected: queue shutdown cancels requests still waiting in the heap.
	default:
		t.Fatal("pending request was not cancelled when queue closed")
	}
}

func TestPushRequestAfterClose(t *testing.T) {
	pq := NewRequestPriorityQueue(nil)
	pq.Close()

	err := pq.PushRequest(&Request{ModelName: "model-1", RequestTime: time.Now()})
	if err != errRequestQueueClosed {
		t.Fatalf("expected %q, got %v", errRequestQueueClosed, err)
	}
	if pq.Len() != 0 {
		t.Fatalf("closed queue accepted a request; length=%d", pq.Len())
	}
}

func TestRequeueRequestRestoresQueueSizeMetric(t *testing.T) {
	const (
		model = "requeue-metric-test-model"
		user  = "requeue-metric-test-user"
	)

	pq := NewRequestPriorityQueue(nil)
	defer pq.Close()

	req := &Request{
		UserID:      user,
		ModelName:   model,
		RequestTime: time.Now(),
	}
	if err := pq.PushRequest(req); err != nil {
		t.Fatalf("PushRequest failed: %v", err)
	}

	if _, err := pq.popWhenAvailable(context.Background()); err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}

	pq.requeueRequest(req)

	var metric dto.Metric
	if err := pq.metrics.FairnessQueueSize.WithLabelValues(model, metrics.FairnessAggregateUserID).Write(&metric); err != nil {
		t.Fatalf("failed to read queue size metric: %v", err)
	}
	got := metric.GetGauge().GetValue()
	if got != 1 {
		t.Fatalf("expected queue size metric to be restored to 1 after requeue, got %v", got)
	}
}

func TestNewRequestPriorityQueueWithConfig(t *testing.T) {
	cfg := FairnessQueueConfig{
		MaxConcurrent:             5,
		MaxQPS:                    50,
		MaxPriorityRefreshRetries: 3,
		RebuildThreshold:          32,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, nil, nil)
	if pq == nil {
		t.Fatal("NewRequestPriorityQueueWithConfig returned nil")
	}
	if pq.sem == nil {
		t.Error("Expected semaphore to be initialized with MaxConcurrent > 0")
	}
	if cap(pq.sem) != 5 {
		t.Errorf("Expected sem capacity 5, got %d", cap(pq.sem))
	}
	if pq.config.MaxQPS != 50 {
		t.Errorf("Expected MaxQPS 50, got %d", pq.config.MaxQPS)
	}
}

func TestNewRequestPriorityQueueWithConfig_NoSemaphore(t *testing.T) {
	cfg := FairnessQueueConfig{
		MaxConcurrent: 0,
		MaxQPS:        100,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, nil, nil)
	if pq.sem != nil {
		t.Error("Expected nil semaphore with MaxConcurrent = 0")
	}
}

func TestRun_SemaphoreMode(t *testing.T) {
	cfg := FairnessQueueConfig{
		MaxConcurrent: 2,
		MaxQPS:        0, // no QPS cap
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, nil, nil)
	defer pq.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	requests := make([]*Request, 4)
	notifyChs := make([]chan struct{}, 4)
	for i := 0; i < 4; i++ {
		notifyCh := make(chan struct{})
		notifyChs[i] = notifyCh
		req := &Request{
			UserID:      fmt.Sprintf("user-%d", i),
			ModelName:   "test-model",
			Priority:    float64(i),
			RequestTime: time.Now(),
			NotifyChan:  notifyCh,
		}
		requests[i] = req
		if err := pq.PushRequest(req); err != nil {
			t.Fatalf("PushRequest failed: %v", err)
		}
	}

	go pq.Run(ctx, 0)

	// Wait for first 2 to be notified (semaphore capacity = 2)
	for i := 0; i < 2; i++ {
		select {
		case <-notifyChs[i]:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("Request %d was not dequeued in time", i)
		}
	}

	// Third request should NOT be dequeued yet (sem full)
	select {
	case <-notifyChs[2]:
		t.Error("Request 2 should not have been dequeued while semaphore is full")
	case <-time.After(100 * time.Millisecond):
		// expected
	}

	// Complete first request to release a permit
	requests[0].Release()

	// Third request should now be dequeued
	select {
	case <-notifyChs[2]:
		// expected
	case <-time.After(500 * time.Millisecond):
		t.Error("Request 2 should have been dequeued after permit release")
	}

	// Complete remaining
	requests[1].Release()
	requests[2].Release()

	select {
	case <-notifyChs[3]:
		// expected
	case <-time.After(500 * time.Millisecond):
		t.Error("Request 3 should have been dequeued")
	}
	requests[3].Release()
}

// mockTokenTracker implements TokenTracker for testing priority refresh.
type mockTokenTracker struct {
	mu            sync.Mutex
	counts        map[string]float64 // key: "user|model"
	requestCounts map[string]int
}

func newMockTokenTracker() *mockTokenTracker {
	return &mockTokenTracker{
		counts:        make(map[string]float64),
		requestCounts: make(map[string]int),
	}
}

func (m *mockTokenTracker) SetTokenCount(user, model string, count float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts[user+"|"+model] = count
}

func (m *mockTokenTracker) GetTokenCount(user, model string) (float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[user+"|"+model], nil
}

func (m *mockTokenTracker) SetRequestCount(user, model string, count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requestCounts[user+"|"+model] = count
}

func (m *mockTokenTracker) UpdateTokenCount(user, model string, inputTokens, outputTokens float64) error {
	return nil
}

func (m *mockTokenTracker) GetRequestCount(user, model string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requestCounts[user+"|"+model], nil
}

func TestPriorityRefresh_ReinsertOnDrift(t *testing.T) {
	tracker := newMockTokenTracker()
	tracker.SetTokenCount("user-low", "model-1", 1.0)
	tracker.SetTokenCount("user-high", "model-1", 10.0)

	cfg := FairnessQueueConfig{
		MaxConcurrent:             0,
		MaxQPS:                    100,
		MaxPriorityRefreshRetries: 3,
		RebuildThreshold:          64,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
	defer pq.Close()

	now := time.Now()
	// user-low has low initial priority (should be dequeued first)
	req1 := &Request{UserID: "user-low", ModelName: "model-1", Priority: 1.0, RequestTime: now}
	// user-high has high initial priority
	req2 := &Request{UserID: "user-high", ModelName: "model-1", Priority: 10.0, RequestTime: now.Add(time.Second)}

	pq.PushRequest(req1)
	pq.PushRequest(req2)

	// Now drift user-low to be high priority (more tokens used)
	tracker.SetTokenCount("user-low", "model-1", 20.0)
	// And user-high to be low priority
	tracker.SetTokenCount("user-high", "model-1", 2.0)

	// Pop should detect the drift and reinsert user-low, returning user-high instead
	result, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}
	if result.UserID != "user-high" {
		t.Errorf("Expected 'user-high' (now has lower token count), got %s", result.UserID)
	}

	// Pop again should get the reinserted request
	result2, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}
	if result2.UserID != "user-low" {
		t.Errorf("Expected 'user-low' on second pop, got %s", result2.UserID)
	}
}

func TestPriorityRefresh_HeapRebuild(t *testing.T) {
	tracker := newMockTokenTracker()
	cfg := FairnessQueueConfig{
		MaxConcurrent:             0,
		MaxQPS:                    100,
		MaxPriorityRefreshRetries: 1, // Will rebuild after 1 reinsert
		RebuildThreshold:          64,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
	defer pq.Close()

	now := time.Now()
	// Set initial priorities: user-a=1, user-b=5, user-c=10
	tracker.SetTokenCount("user-a", "model-1", 1.0)
	tracker.SetTokenCount("user-b", "model-1", 5.0)
	tracker.SetTokenCount("user-c", "model-1", 10.0)

	pq.PushRequest(&Request{UserID: "user-a", ModelName: "model-1", Priority: 1.0, RequestTime: now})
	pq.PushRequest(&Request{UserID: "user-b", ModelName: "model-1", Priority: 5.0, RequestTime: now.Add(time.Second)})
	pq.PushRequest(&Request{UserID: "user-c", ModelName: "model-1", Priority: 10.0, RequestTime: now.Add(2 * time.Second)})

	// Drift user-a to highest usage
	tracker.SetTokenCount("user-a", "model-1", 100.0)
	// user-b stays
	// user-c becomes lowest
	tracker.SetTokenCount("user-c", "model-1", 0.5)

	// Pop should eventually rebuild and return user-c (lowest after refresh)
	result, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}
	if result.UserID != "user-c" {
		t.Errorf("Expected 'user-c' (lowest after rebuild), got %s", result.UserID)
	}
}

func TestRelease_ReleasesPermit(t *testing.T) {
	cfg := FairnessQueueConfig{
		MaxConcurrent: 1,
		MaxQPS:        0,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, nil, nil)
	defer pq.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Push 2 requests
	notifyCh1 := make(chan struct{})
	req1 := &Request{
		UserID: "user1", ModelName: "m1",
		Priority: 1.0, RequestTime: time.Now(),
		NotifyChan: notifyCh1,
	}
	pq.PushRequest(req1)

	notifyCh2 := make(chan struct{})
	req2 := &Request{
		UserID: "user2", ModelName: "m1",
		Priority: 2.0, RequestTime: time.Now(),
		NotifyChan: notifyCh2,
	}
	pq.PushRequest(req2)

	go pq.Run(ctx, 0)

	// First request should be dequeued
	select {
	case <-notifyCh1:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("First request should have been dequeued")
	}

	// Second should be blocked (sem capacity = 1)
	select {
	case <-notifyCh2:
		t.Fatal("Second request should not be dequeued while first is in-flight")
	case <-time.After(100 * time.Millisecond):
	}

	// Release first permit from the handler side
	req1.Release()

	// Second should now be dequeued
	select {
	case <-notifyCh2:
		// expected
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Second request should have been dequeued after release")
	}
	req2.Release()
}

func TestPriorityRefresh_SkipsHeapRebuildAboveThreshold(t *testing.T) {
	tracker := newMockTokenTracker()
	cfg := FairnessQueueConfig{
		MaxConcurrent:             0,
		MaxQPS:                    100,
		MaxPriorityRefreshRetries: 1,
		RebuildThreshold:          1,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
	defer pq.Close()

	now := time.Now()
	tracker.SetTokenCount("user-a", "model-1", 1.0)
	tracker.SetTokenCount("user-b", "model-1", 2.0)

	pq.PushRequest(&Request{UserID: "user-a", ModelName: "model-1", Priority: 1.0, RequestTime: now})
	pq.PushRequest(&Request{UserID: "user-b", ModelName: "model-1", Priority: 2.0, RequestTime: now.Add(time.Second)})

	tracker.SetTokenCount("user-a", "model-1", 10.0)
	tracker.SetTokenCount("user-b", "model-1", 1.5)

	result, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}
	if result.UserID != "user-b" {
		t.Fatalf("Expected user-b to be dequeued after refresh, got %s", result.UserID)
	}
}

func TestPriorityRefresh_UsesCompositePriority(t *testing.T) {
	tracker := newMockTokenTracker()
	cfg := FairnessQueueConfig{
		MaxConcurrent:             0,
		MaxQPS:                    100,
		MaxPriorityRefreshRetries: 2,
		RebuildThreshold:          64,
		TokenWeight:               1.0,
		RequestNumWeight:          10.0,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
	defer pq.Close()

	now := time.Now()
	tracker.SetTokenCount("user-a", "model-1", 1.0)
	tracker.SetTokenCount("user-b", "model-1", 2.0)
	tracker.SetRequestCount("user-a", "model-1", 0)
	tracker.SetRequestCount("user-b", "model-1", 0)

	pq.PushRequest(&Request{UserID: "user-a", ModelName: "model-1", Priority: 1.0, RequestTime: now})
	pq.PushRequest(&Request{UserID: "user-b", ModelName: "model-1", Priority: 2.0, RequestTime: now.Add(time.Second)})

	tracker.SetRequestCount("user-a", "model-1", 5)
	tracker.SetRequestCount("user-b", "model-1", 0)

	result, err := pq.popWhenAvailable(context.Background())
	if err != nil {
		t.Fatalf("popWhenAvailable failed: %v", err)
	}
	if result.UserID != "user-b" {
		t.Fatalf("Expected user-b to be dequeued after composite refresh, got %s", result.UserID)
	}
}

func TestRun_SemaphoreMode_EmptyQueueDoesNotConsumePermit(t *testing.T) {
	cfg := FairnessQueueConfig{
		MaxConcurrent: 1,
		MaxQPS:        0,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, nil, nil)
	defer pq.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	go pq.Run(ctx, 0)
	time.Sleep(50 * time.Millisecond)

	notifyCh := make(chan struct{})
	req := &Request{
		UserID:      "user1",
		ModelName:   "m1",
		Priority:    1.0,
		RequestTime: time.Now(),
		NotifyChan:  notifyCh,
	}
	if err := pq.PushRequest(req); err != nil {
		t.Fatalf("PushRequest failed: %v", err)
	}

	select {
	case <-notifyCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Request should have been dequeued after queue starts empty")
	}
	req.Release()
}

func TestPriorityRefresh_PreservesPriorityOffset(t *testing.T) {
	t.Run("reorders dequeues using historical usage plus priority offset", func(t *testing.T) {
		tracker := newMockTokenTracker()
		tracker.SetTokenCount("user-a", "model-1", 1.0)
		tracker.SetTokenCount("user-b", "model-1", 22.0)

		cfg := FairnessQueueConfig{
			MaxConcurrent:             0,
			MaxQPS:                    100,
			MaxPriorityRefreshRetries: 3,
			RebuildThreshold:          64,
		}
		pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
		defer pq.Close()

		now := time.Now()
		// user-a initially leads (1 + 20 = 21 < 22 + 1 = 23) because of low historical usage.
		reqA := &Request{
			UserID:         "user-a",
			ModelName:      "model-1",
			Priority:       21.0,
			PriorityOffset: 20.0,
			RequestTime:    now,
		}
		reqB := &Request{
			UserID:         "user-b",
			ModelName:      "model-1",
			Priority:       23.0,
			PriorityOffset: 1.0,
			RequestTime:    now.Add(time.Second),
		}
		pq.PushRequest(reqA)
		pq.PushRequest(reqB)

		// user-a historical usage grows from 1 to 6. With PriorityOffset=20 preserved,
		// refreshed priority is 26 > 23 (user-b). Without PriorityOffset, it would drop to 6
		// and wrongly beat user-b.
		tracker.SetTokenCount("user-a", "model-1", 6.0)

		first, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("first popWhenAvailable failed: %v", err)
		}
		if first.UserID != "user-b" {
			t.Fatalf("expected user-b first when user-a refreshes to 26, got %s (priority=%v)", first.UserID, first.Priority)
		}

		second, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("second popWhenAvailable failed: %v", err)
		}
		if second.UserID != "user-a" {
			t.Fatalf("expected user-a second, got %s", second.UserID)
		}
		if second.Priority != 26.0 {
			t.Fatalf("expected refreshed Priority=26.0 with offset preserved, got %v", second.Priority)
		}
	})

	t.Run("unchanged final priority equality preserves offset without stripping request cost", func(t *testing.T) {
		tracker := newMockTokenTracker()
		// Composite historical usage: 5*1.0 + 1*2.0 = 7.0, plus PriorityOffset 8.0 = 15.0.
		tracker.SetTokenCount("user-eq", "model-1", 5.0)
		tracker.SetRequestCount("user-eq", "model-1", 1)
		tracker.SetTokenCount("user-other", "model-1", 16.0)

		cfg := FairnessQueueConfig{
			MaxConcurrent:             0,
			MaxQPS:                    100,
			TokenWeight:               1.0,
			RequestNumWeight:          2.0,
			MaxPriorityRefreshRetries: 3,
			RebuildThreshold:          64,
		}
		pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
		defer pq.Close()

		now := time.Now()
		reqEq := &Request{
			UserID:         "user-eq",
			ModelName:      "model-1",
			Priority:       15.0,
			PriorityOffset: 8.0,
			RequestTime:    now,
		}
		reqOther := &Request{
			UserID:         "user-other",
			ModelName:      "model-1",
			Priority:       16.0,
			PriorityOffset: 0.0,
			RequestTime:    now.Add(time.Second),
		}
		pq.PushRequest(reqEq)
		pq.PushRequest(reqOther)

		// Change underlying components while keeping final historical + offset == 15.0:
		// 3*1.0 + 2*2.0 = 7.0 historical, 7.0 + 8.0 = 15.0 == reqEq.Priority.
		tracker.SetTokenCount("user-eq", "model-1", 3.0)
		tracker.SetRequestCount("user-eq", "model-1", 2)

		popped, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("popWhenAvailable failed: %v", err)
		}
		if popped.UserID != "user-eq" {
			t.Fatalf("expected user-eq first, got %s", popped.UserID)
		}
		if popped.Priority != 15.0 {
			t.Fatalf("expected unchanged Priority=15.0, got %v", popped.Priority)
		}
	})

	t.Run("sanitizes invalid priority offsets and bounds +Inf during refresh", func(t *testing.T) {
		tracker := newMockTokenTracker()
		tracker.SetTokenCount("user-nan", "model-1", 4.0)
		tracker.SetTokenCount("user-inf", "model-1", 6.0)
		tracker.SetTokenCount("user-neg", "model-1", 8.0)

		cfg := FairnessQueueConfig{
			MaxConcurrent:             0,
			MaxQPS:                    100,
			MaxPriorityRefreshRetries: 3,
			RebuildThreshold:          64,
		}
		pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
		defer pq.Close()

		now := time.Now()
		pq.PushRequest(&Request{UserID: "user-nan", ModelName: "model-1", Priority: 1.0, PriorityOffset: math.NaN(), RequestTime: now})
		pq.PushRequest(&Request{UserID: "user-inf", ModelName: "model-1", Priority: 5.0, PriorityOffset: math.Inf(1), RequestTime: now})
		pq.PushRequest(&Request{UserID: "user-neg", ModelName: "model-1", Priority: 7.0, PriorityOffset: -5.0, RequestTime: now})

		pq.mu.Lock()
		pq.rebuildHeap()
		pq.mu.Unlock()

		want := []struct {
			userID   string
			priority float64
		}{
			{userID: "user-nan", priority: 4.0},
			{userID: "user-neg", priority: 8.0},
			{userID: "user-inf", priority: MaxAuthenticatedFairnessPriority},
		}
		for _, exp := range want {
			got, err := pq.popWhenAvailable(context.Background())
			if err != nil {
				t.Fatalf("popWhenAvailable failed: %v", err)
			}
			if got.UserID != exp.userID || got.Priority != exp.priority {
				t.Fatalf("expected (%s, %v), got (%s, %v)", exp.userID, exp.priority, got.UserID, got.Priority)
			}
		}
	})

	t.Run("preserves overflowing priority offset across popWhenAvailable and rebuildHeap", func(t *testing.T) {
		tracker := newMockTokenTracker()
		tracker.SetTokenCount("user-overflow", "model-1", 10.0)
		tracker.SetTokenCount("user-normal", "model-1", 100.0)

		cfg := FairnessQueueConfig{
			MaxConcurrent:             0,
			MaxQPS:                    100,
			MaxPriorityRefreshRetries: 1,
			RebuildThreshold:          64,
		}
		pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
		defer pq.Close()

		now := time.Now()
		// Push overflowing request at stale low priority 5 so it sits at root until popWhenAvailable refreshes it,
		// and verify its MaxAuthenticatedFairnessPriority offset keeps it ranked behind user-normal.
		pq.PushRequest(&Request{
			UserID:         "user-overflow",
			ModelName:      "model-1",
			Priority:       5.0,
			PriorityOffset: math.Inf(1),
			RequestTime:    now,
		})
		pq.PushRequest(&Request{
			UserID:         "user-normal",
			ModelName:      "model-1",
			Priority:       100.0,
			PriorityOffset: 0.0,
			RequestTime:    now.Add(time.Second),
		})

		first, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("first popWhenAvailable failed: %v", err)
		}
		if first.UserID != "user-normal" {
			t.Fatalf("expected user-normal first when overflowing offset is bounded, got %s (pri=%v)", first.UserID, first.Priority)
		}

		second, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("second popWhenAvailable failed: %v", err)
		}
		if second.UserID != "user-overflow" || second.Priority != MaxAuthenticatedFairnessPriority {
			t.Fatalf("expected (user-overflow, %v), got (%s, %v)", MaxAuthenticatedFairnessPriority, second.UserID, second.Priority)
		}
	})
}

func TestPriorityRefresh_HeapRebuild_PreservesPriorityOffset(t *testing.T) {
	tracker := newMockTokenTracker()
	cfg := FairnessQueueConfig{
		MaxConcurrent:             0,
		MaxQPS:                    100,
		MaxPriorityRefreshRetries: 1,
		RebuildThreshold:          64,
	}
	pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
	defer pq.Close()

	now := time.Now()
	// Initial priorities: user-a = 1 + 30 = 31, user-b = 28 + 5 = 33, user-c = 38 + 2 = 40.
	tracker.SetTokenCount("user-a", "model-1", 1.0)
	tracker.SetTokenCount("user-b", "model-1", 28.0)
	tracker.SetTokenCount("user-c", "model-1", 38.0)

	pq.PushRequest(&Request{UserID: "user-a", ModelName: "model-1", Priority: 31.0, PriorityOffset: 30.0, RequestTime: now})
	pq.PushRequest(&Request{UserID: "user-b", ModelName: "model-1", Priority: 33.0, PriorityOffset: 5.0, RequestTime: now.Add(time.Second)})
	pq.PushRequest(&Request{UserID: "user-c", ModelName: "model-1", Priority: 40.0, PriorityOffset: 2.0, RequestTime: now.Add(2 * time.Second)})

	// Drift historical usage so with PriorityOffset preserved:
	// user-c = 20 + 2 = 22, user-b = 30 + 5 = 35, user-a = 10 + 30 = 40.
	// (Without PriorityOffset, user-a=10 would falsely beat user-c=20 and user-b=30.)
	tracker.SetTokenCount("user-a", "model-1", 10.0)
	tracker.SetTokenCount("user-b", "model-1", 30.0)
	tracker.SetTokenCount("user-c", "model-1", 20.0)

	wantOrder := []struct {
		userID   string
		priority float64
	}{
		{userID: "user-c", priority: 22.0},
		{userID: "user-b", priority: 35.0},
		{userID: "user-a", priority: 40.0},
	}
	for _, want := range wantOrder {
		got, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("popWhenAvailable failed: %v", err)
		}
		if got.UserID != want.userID || got.Priority != want.priority {
			t.Fatalf("expected (%s, %.1f), got (%s, %.1f)", want.userID, want.priority, got.UserID, got.Priority)
		}
	}
}

func TestParseFairnessTokenWeights(t *testing.T) {
	tests := []struct {
		name       string
		inputEnv   string
		outputEnv  string
		wantInput  float64
		wantOutput float64
	}{
		{
			name:       "defaults when unset",
			wantInput:  defaultInputTokenWeight,
			wantOutput: defaultOutputTokenWeight,
		},
		{
			name:       "custom positive and zero weights",
			inputEnv:   "0",
			outputEnv:  "3.25",
			wantInput:  0,
			wantOutput: 3.25,
		},
		{
			name:       "invalid input weight falls back independently",
			inputEnv:   "-1.5",
			outputEnv:  "4.5",
			wantInput:  defaultInputTokenWeight,
			wantOutput: 4.5,
		},
		{
			name:       "invalid output weight falls back independently",
			inputEnv:   "0.75",
			outputEnv:  "NaN",
			wantInput:  0.75,
			wantOutput: defaultOutputTokenWeight,
		},
		{
			name:       "infinite and non-numeric env vars fall back to defaults",
			inputEnv:   strconv.FormatFloat(math.Inf(1), 'f', -1, 64),
			outputEnv:  "not-a-number",
			wantInput:  defaultInputTokenWeight,
			wantOutput: defaultOutputTokenWeight,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FAIRNESS_INPUT_TOKEN_WEIGHT", tt.inputEnv)
			t.Setenv("FAIRNESS_OUTPUT_TOKEN_WEIGHT", tt.outputEnv)

			gotInput, gotOutput := ParseFairnessTokenWeights()
			if gotInput != tt.wantInput || gotOutput != tt.wantOutput {
				t.Fatalf("ParseFairnessTokenWeights() = (%v, %v), want (%v, %v)", gotInput, gotOutput, tt.wantInput, tt.wantOutput)
			}
		})
	}
}

func TestFairnessPerUserFIFO_PreservesTransitiveHeapOrdering(t *testing.T) {
	t.Run("mixed-user cycle case keeps per-user FIFO order A1 before A2", func(t *testing.T) {
		pq := NewRequestPriorityQueue(nil)
		defer pq.Close()

		now := time.Now()
		// Previously non-transitive cycle: A1(100) -> B(50) -> A2(1) promoted A2 ahead of A1.
		if err := pq.PushRequest(&Request{SessionID: "A1", UserID: "user-A", ModelName: "m1", Priority: 100, RequestTime: now}); err != nil {
			t.Fatalf("push A1: %v", err)
		}
		if err := pq.PushRequest(&Request{SessionID: "B", UserID: "user-B", ModelName: "m1", Priority: 50, RequestTime: now.Add(time.Second)}); err != nil {
			t.Fatalf("push B: %v", err)
		}
		if err := pq.PushRequest(&Request{SessionID: "A2", UserID: "user-A", ModelName: "m1", Priority: 1, RequestTime: now.Add(2 * time.Second)}); err != nil {
			t.Fatalf("push A2: %v", err)
		}

		if pq.Len() != 3 {
			t.Fatalf("expected total queue Len()=3, got %d", pq.Len())
		}

		for _, wantSession := range []string{"B", "A1", "A2"} {
			got, err := pq.popWhenAvailable(context.Background())
			if err != nil {
				t.Fatalf("popWhenAvailable failed: %v", err)
			}
			if got.SessionID != wantSession {
				t.Fatalf("expected %s, got %s (user=%s, pri=%v)", wantSession, got.SessionID, got.UserID, got.Priority)
			}
		}
		if pq.Len() != 0 {
			t.Fatalf("expected empty queue, got Len()=%d", pq.Len())
		}
	})

	t.Run("cancelled head promotes next user request with refreshed priority", func(t *testing.T) {
		tracker := newMockTokenTracker()
		tracker.SetTokenCount("user-A", "m1", 10.0)
		tracker.SetTokenCount("user-B", "m1", 25.0)

		cfg := FairnessQueueConfig{
			MaxConcurrent:             0,
			MaxQPS:                    100,
			MaxPriorityRefreshRetries: 2,
			RebuildThreshold:          64,
		}
		pq := NewRequestPriorityQueueWithConfig(nil, cfg, tracker, nil)
		defer pq.Close()

		now := time.Now()
		cancelCtx, cancelHead := context.WithCancel(context.Background())
		pq.PushRequest(&Request{SessionID: "A1", UserID: "user-A", ModelName: "m1", Priority: 12.0, PriorityOffset: 2.0, RequestTime: now, CancelCh: cancelCtx.Done()})
		pq.PushRequest(&Request{SessionID: "A2", UserID: "user-A", ModelName: "m1", Priority: 15.0, PriorityOffset: 25.0, RequestTime: now.Add(time.Second)})
		pq.PushRequest(&Request{SessionID: "B1", UserID: "user-B", ModelName: "m1", Priority: 25.0, PriorityOffset: 0.0, RequestTime: now.Add(2 * time.Second)})

		// Cancel A1 and raise user-A historical usage to 20 so promoted A2 refreshes to 20 + 25 = 45 > B1(25).
		cancelHead()
		tracker.SetTokenCount("user-A", "m1", 20.0)

		first, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("first pop failed: %v", err)
		}
		if first.SessionID != "B1" {
			t.Fatalf("expected B1 before refreshed A2(45), got %s (pri=%v)", first.SessionID, first.Priority)
		}

		second, err := pq.popWhenAvailable(context.Background())
		if err != nil {
			t.Fatalf("second pop failed: %v", err)
		}
		if second.SessionID != "A2" || second.Priority != 45.0 {
			t.Fatalf("expected (A2, 45.0), got (%s, %v)", second.SessionID, second.Priority)
		}
	})

	t.Run("reverse arrival times across same user stay FIFO and Close cancels queued tails", func(t *testing.T) {
		pq := NewRequestPriorityQueue(nil)

		now := time.Now()
		// Push A3 (t+2s, pri=10), B1 (t+1s, pri=50), A1 (t, pri=100), A2 (t+1s, pri=5).
		pq.PushRequest(&Request{SessionID: "A3", UserID: "user-A", ModelName: "m1", Priority: 10, RequestTime: now.Add(2 * time.Second)})
		pq.PushRequest(&Request{SessionID: "B1", UserID: "user-B", ModelName: "m1", Priority: 50, RequestTime: now.Add(time.Second)})
		pq.PushRequest(&Request{SessionID: "A1", UserID: "user-A", ModelName: "m1", Priority: 100, RequestTime: now})
		pq.PushRequest(&Request{SessionID: "A2", UserID: "user-A", ModelName: "m1", Priority: 5, RequestTime: now.Add(time.Second)})

		for _, wantSession := range []string{"B1", "A1", "A2", "A3"} {
			got, err := pq.popWhenAvailable(context.Background())
			if err != nil {
				t.Fatalf("popWhenAvailable failed: %v", err)
			}
			if got.SessionID != wantSession {
				t.Fatalf("expected %s, got %s", wantSession, got.SessionID)
			}
		}

		// Push multiple tail waiters for the same user and verify Close cancels all of them.
		var cancels []context.Context
		for i := 0; i < 4; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			cancels = append(cancels, ctx)
			pq.PushRequest(&Request{
				UserID:      "user-drain",
				ModelName:   "m1",
				Priority:    float64(10 - i),
				RequestTime: now.Add(time.Duration(i) * time.Second),
				CancelCh:    ctx.Done(),
				Cancel:      cancel,
			})
		}
		if pq.Len() != 4 {
			t.Fatalf("expected Len()=4 before Close, got %d", pq.Len())
		}
		pq.Close()
		if pq.Len() != 0 {
			t.Fatalf("expected Len()=0 after Close, got %d", pq.Len())
		}
		for i, ctx := range cancels {
			select {
			case <-ctx.Done():
			default:
				t.Fatalf("request %d (head or tail) was not cancelled by Close", i)
			}
		}
	})
}
