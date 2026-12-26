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

package batch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const eventually = 10 * time.Second

func newWorkerService(store Store, files FileStore, model Dispatcher, holder string) *Service {
	service := NewService(store, files, Config{Dispatcher: model, Holder: holder})
	service.retryEvery = 5 * time.Millisecond
	if service.worker != nil {
		service.worker.poll = 5 * time.Millisecond
		service.worker.takeoverEvery = 5 * time.Millisecond
	}
	return service
}

// startService runs the service for the rest of the test and checks that it stops when told.
func startService(t *testing.T, service *Service) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := service.Start(ctx)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(eventually):
			t.Error("the batch service did not stop")
		}
	})
	return cancel, done
}

// queueBatch stores input as alice's file and queues batch_<name> on it, with any changes applied.
func queueBatch(t *testing.T, store *RedisStore, files *FSStore, name, input string, changes ...func(*Job)) string {
	t.Helper()
	ctx := context.Background()
	tenant := tenantID("", "alice")
	fileID := "file-in-" + name
	written, err := files.Create(ctx, tenant, fileID, strings.NewReader(input), 0)
	require.NoError(t, err)
	require.NoError(t, store.CreateFile(ctx, &File{ID: fileID, Tenant: tenant, Purpose: PurposeBatch, Status: FileProcessed, Bytes: written, CreatedAt: 1000}))
	job := newJob("batch_"+name, tenant, fileID)
	for _, change := range changes {
		change(job)
	}
	require.NoError(t, store.CreateJob(ctx, job))
	return job.ID
}

func statusOf(t *testing.T, store *RedisStore, id string) Status {
	t.Helper()
	job, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	return job.Status
}

func TestWorkerRunsAQueuedBatch(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	model := &fakeModel{}
	id := queueBatch(t, store, files, "1", chat("a")+chat("b"))
	startService(t, newWorkerService(store, files, model, "pod-a"))

	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond)
	job, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, int64(2), job.Completed)
	assert.Equal(t, "pod-a", job.Holder, "the record names the replica that ran it")
	assert.Len(t, model.sent(), 2)
}

// countedClaims counts how often the worker looks at the queue.
type countedClaims struct {
	Store
	claims atomic.Int32
}

func (s *countedClaims) Claim(ctx context.Context, holder, fence string, ttl time.Duration) (*Lease, error) {
	s.claims.Add(1)
	return s.Store.Claim(ctx, holder, fence, ttl)
}

func TestWorkerWaitsUntilTheStorageIsReady(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	id := queueBatch(t, store, files, "1", chat("a"))
	counted := &countedClaims{Store: store}
	service := newWorkerService(counted, files, &fakeModel{}, "pod-a")
	var checks atomic.Int32
	var mounted atomic.Bool
	service.gate.check = func(ctx context.Context) error {
		checks.Add(1)
		if !mounted.Load() {
			return errors.New("the volume is not mounted yet")
		}
		return service.checkStorage(ctx)
	}
	startService(t, service)

	require.Eventually(t, func() bool { return checks.Load() >= 3 }, eventually, time.Millisecond)
	assert.Zero(t, counted.claims.Load(), "no batch is taken while its files cannot be read or written")
	mounted.Store(true)
	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond)
}

func TestShutdownHandsTheRunningBatchBack(t *testing.T) {
	mini, store := newTestStore(t)
	files, root := newTestFileStore(t)
	reached := make(chan struct{})
	var once sync.Once
	model := &fakeModel{answer: func(ctx context.Context, _ *Request) *Response {
		once.Do(func() { close(reached) })
		<-ctx.Done()
		return &Response{Err: ctx.Err()}
	}}
	id := queueBatch(t, store, files, "1", chat("a")+chat("b"))
	stop, done := startService(t, newWorkerService(store, files, model, "pod-a"))
	<-reached
	stop()
	select {
	case <-done:
	case <-time.After(eventually):
		t.Fatal("the worker did not stop")
	}

	job, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, StatusInProgress, job.Status)
	assert.Empty(t, job.Holder, "nobody owns the batch any more")
	score, err := mini.ZScore(store.queueKey(), id)
	require.NoError(t, err, "the batch is back in the queue")
	assert.Equal(t, float64(job.CreatedAt), score, "at its original place")
	entries, err := os.ReadDir(filepath.Join(root, tenantID("", "alice")))
	require.NoError(t, err)
	assert.Len(t, entries, 3, "the input and the stopped run's two segments: no result and no temporary file")
}

func TestABatchStoppedByAShutdownGoesOnOnAnotherReplica(t *testing.T) {
	_, store := newTestStore(t)
	files, root := newTestFileStore(t)
	// The first replica gets answers for a and b only, and is shut down while c and d are in flight.
	first := &fakeModel{answer: func(ctx context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"a"`) || strings.Contains(string(request.Body), `"b"`) {
			return &Response{StatusCode: 200, Body: []byte(`{}`)}
		}
		return hang(ctx, request)
	}}
	id := queueBatch(t, store, files, "1", chat("a")+chat("b")+chat("c")+chat("d"))
	stop, done := startService(t, newWorkerService(store, files, first, "pod-a"))
	require.Eventually(t, func() bool { return segmentLines(root, id) == 2 }, eventually, time.Millisecond)
	stop()
	select {
	case <-done:
	case <-time.After(eventually):
		t.Fatal("the worker did not stop")
	}
	stopped, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, []int64{4, 2, 0}, []int64{stopped.Total, stopped.Completed, stopped.Failed}, "the counts do not go back to zero")

	second := &fakeModel{}
	startService(t, newWorkerService(store, files, second, "pod-b"))
	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond)
	job, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, []int64{4, 4, 0}, []int64{job.Total, job.Completed, job.Failed}, "no line failed because of the shutdown")
	assert.ElementsMatch(t, []any{"a", "b", "c", "d"}, customIDs(resultLinesOf(t, files, job.OutputFileID)))
	assert.Equal(t, map[string]int{"c": 1, "d": 1}, second.prompts(), "the second replica asks only for what is left")
}

func TestTwoReplicasRunEachBatchOnce(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	var mu sync.Mutex
	seen := map[string]int{}
	model := &fakeModel{answer: func(_ context.Context, request *Request) *Response {
		mu.Lock()
		seen[request.JobID+" "+string(request.Body)]++
		mu.Unlock()
		return &Response{StatusCode: 200, Body: []byte(`{}`)}
	}}
	var ids []string
	for i := 0; i < 6; i++ {
		ids = append(ids, queueBatch(t, store, files, fmt.Sprint(i), chat("a")+chat("b")+chat("c")))
	}
	startService(t, newWorkerService(store, files, model, "pod-a"))
	startService(t, newWorkerService(store, files, model, "pod-b"))

	require.Eventually(t, func() bool {
		for _, id := range ids {
			if statusOf(t, store, id) != StatusCompleted {
				return false
			}
		}
		return true
	}, eventually, 5*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, seen, 18)
	for line, n := range seen {
		assert.Equal(t, 1, n, "%s was sent %d times", line, n)
	}
}

// lostBatch says every run lost its batch to another replica, and counts the hand-backs.
type lostBatch struct {
	countedClaims
	releases atomic.Int32
}

func (s *lostBatch) Checkpoint(context.Context, *Lease, *Checkpoint) (Status, error) {
	return "", ErrNotOwner
}

func (s *lostBatch) Release(ctx context.Context, lease *Lease) error {
	s.releases.Add(1)
	return s.Store.Release(ctx, lease)
}

func TestAWorkerThatLostTheBatchDoesNotHandItBack(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	queueBatch(t, store, files, "1", chat("a"))
	lost := &lostBatch{countedClaims: countedClaims{Store: store}}
	service := newWorkerService(lost, files, &fakeModel{}, "pod-a")
	service.worker.runners = 1
	startService(t, service)

	// A second claim means the first run is over, hand-back included.
	require.Eventually(t, func() bool { return lost.claims.Load() >= 2 }, eventually, time.Millisecond)
	assert.Zero(t, lost.releases.Load(), "a batch another replica owns is left to that replica")
}

// flakyVolume cannot start a segment while broken is set.
type flakyVolume struct {
	FileStore
	broken atomic.Bool
	tries  atomic.Int32
}

func (v *flakyVolume) Append(ctx context.Context, tenant, id string) (AppendFile, error) {
	if v.broken.Load() {
		v.tries.Add(1)
		return nil, errors.New("no space left on device")
	}
	return v.FileStore.Append(ctx, tenant, id)
}

func TestABatchWhoseRunsKeepFailingIsGivenUp(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	id := queueBatch(t, store, files, "1", chat("a"))
	volume := &flakyVolume{FileStore: files}
	volume.broken.Store(true)
	service := NewService(store, volume, Config{Dispatcher: &fakeModel{}, Holder: "pod-a", MaxAttempts: 2, LeaseTTL: 100 * time.Millisecond})
	service.retryEvery = 5 * time.Millisecond
	service.worker.poll = 5 * time.Millisecond
	service.worker.takeoverEvery = 5 * time.Millisecond
	startService(t, service)

	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusFailed }, eventually, 5*time.Millisecond)
	job, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, job.Attempts, int64(5), "two runs try, and two more try to publish what there is")
	require.Len(t, job.Errors, 1)
	assert.Equal(t, "The batch reached its attempt limit of 2 without progress.", job.Errors[0].Message)
}

func TestAFailedRunLeavesItsBatchToTheTakeover(t *testing.T) {
	mini, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	id := queueBatch(t, store, files, "1", chat("a"))
	volume := &flakyVolume{FileStore: files}
	volume.broken.Store(true)
	startService(t, newWorkerService(store, volume, &fakeModel{}, "pod-a"))

	require.Eventually(t, func() bool { return volume.tries.Load() >= 1 }, eventually, time.Millisecond)
	assert.Never(t, func() bool { return volume.tries.Load() > 1 }, 100*time.Millisecond, 5*time.Millisecond, "an outage of seconds must not use up the attempts")
	assert.Equal(t, StatusInProgress, statusOf(t, store, id))

	volume.broken.Store(false)
	mini.SetTime(time.Now().Add(time.Minute))
	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond, "the batch runs again once its lease is over")
}

func TestARunnerWaitsAfterAFailedRun(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	queueBatch(t, store, files, "1", chat("a"))
	queueBatch(t, store, files, "2", chat("b"))
	volume := &flakyVolume{FileStore: files}
	volume.broken.Store(true)
	service := newWorkerService(store, volume, &fakeModel{}, "pod-a")
	service.worker.runners = 1
	service.worker.poll = time.Hour
	service.gate.ready.Store(true)
	startService(t, service)

	require.Eventually(t, func() bool { return volume.tries.Load() >= 1 }, eventually, time.Millisecond)
	assert.Never(t, func() bool { return volume.tries.Load() > 1 }, 50*time.Millisecond, 5*time.Millisecond, "an outage must not fail every queued batch in a tight loop")
}

func TestABatchThatKeepsFailingDoesNotHoldUpTheQueue(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	broken := queueBatch(t, store, files, "1", chat("a"))
	// Without its input every run of the older batch fails at once.
	require.NoError(t, files.Remove(context.Background(), tenantID("", "alice"), "file-in-1"))
	good := queueBatch(t, store, files, "2", chat("b"))
	service := newWorkerService(store, files, &fakeModel{}, "pod-a")
	service.worker.runners = 1
	startService(t, service)

	require.Eventually(t, func() bool { return statusOf(t, store, good) == StatusCompleted }, eventually, 5*time.Millisecond, "a newer batch still runs")
	assert.Equal(t, StatusInProgress, statusOf(t, store, broken))
}

func TestAServiceWithoutADispatcherRunsNoBatches(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	id := queueBatch(t, store, files, "1", chat("a"))
	counted := &countedClaims{Store: store}
	service := NewService(counted, files, Config{})
	assert.Nil(t, service.worker)
	var checks atomic.Int32
	service.retryEvery = time.Millisecond
	service.recheckEvery = time.Millisecond
	service.gate.check = func(ctx context.Context) error {
		checks.Add(1)
		return service.checkStorage(ctx)
	}
	startService(t, service)
	require.Eventually(t, func() bool { return checks.Load() >= 3 }, eventually, time.Millisecond)
	assert.Zero(t, counted.claims.Load())
	assert.Equal(t, StatusValidating, statusOf(t, store, id))
}

// lostClaimReply runs the first claim and then loses its answer, and remembers every fence it is given.
type lostClaimReply struct {
	Store
	mu     sync.Mutex
	fences []string
}

func (s *lostClaimReply) Claim(ctx context.Context, holder, fence string, ttl time.Duration) (*Lease, error) {
	s.mu.Lock()
	s.fences = append(s.fences, fence)
	first := len(s.fences) == 1
	s.mu.Unlock()
	lease, err := s.Store.Claim(ctx, holder, fence, ttl)
	if first {
		return nil, errors.New("i/o timeout")
	}
	return lease, err
}

func TestARunnerKeepsItsFenceAfterAClaimWithoutAnAnswer(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	id := queueBatch(t, store, files, "1", chat("a"))
	lost := &lostClaimReply{Store: store}
	service := newWorkerService(lost, files, &fakeModel{}, "pod-a")
	service.worker.runners = 1
	startService(t, service)

	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond, "the batch the lost answer took still runs")
	lost.mu.Lock()
	defer lost.mu.Unlock()
	assert.Equal(t, lost.fences[0], lost.fences[1], "the retry asks with the same fence")
}

// shutdownOnLostClaim starts the shutdown when a claim loses its answer, before the runner can ask again.
type shutdownOnLostClaim struct {
	lostClaimReply
	stop context.CancelFunc
}

func (s *shutdownOnLostClaim) Claim(ctx context.Context, holder, fence string, ttl time.Duration) (*Lease, error) {
	lease, err := s.lostClaimReply.Claim(ctx, holder, fence, ttl)
	if err != nil {
		s.stop()
	}
	return lease, err
}

func TestShutdownHandsBackABatchWhoseClaimGotNoAnswer(t *testing.T) {
	mini, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	id := queueBatch(t, store, files, "1", chat("a"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lost := &shutdownOnLostClaim{lostClaimReply: lostClaimReply{Store: store}, stop: cancel}
	service := newWorkerService(lost, files, &fakeModel{}, "pod-a")
	service.worker.runners = 1
	select {
	case <-service.Start(ctx):
	case <-time.After(eventually):
		t.Fatal("the batch service did not stop")
	}

	job, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.Empty(t, job.Fence, "no run holds the batch after the shutdown")
	score, err := mini.ZScore(store.queueKey(), id)
	require.NoError(t, err, "the batch waits in the queue")
	assert.Equal(t, float64(job.CreatedAt), score, "at its old place")
	require.Len(t, lost.fences, 2)
	assert.Equal(t, lost.fences[0], lost.fences[1], "the runner asks once more with the same fence")
}

// volumeFailsOnLostClaim takes the storage down when a claim loses its answer, and leaves the next unanswered claims without one.
type volumeFailsOnLostClaim struct {
	lostClaimReply
	down       *atomic.Bool
	gate       *readiness
	unanswered atomic.Int32
}

func (s *volumeFailsOnLostClaim) Claim(ctx context.Context, holder, fence string, ttl time.Duration) (*Lease, error) {
	if s.down.Load() && s.unanswered.Add(-1) >= 0 {
		s.mu.Lock()
		s.fences = append(s.fences, fence)
		s.mu.Unlock()
		return nil, errors.New("i/o timeout")
	}
	lease, err := s.lostClaimReply.Claim(ctx, holder, fence, ttl)
	if err != nil {
		s.down.Store(true)
		s.gate.ready.Store(false)
	}
	return lease, err
}

// The note that answers a retried claim expires, so the runner settles the claim while the storage is down instead of waiting.
func TestARunnerHandsBackALostClaimWhileTheStorageIsDown(t *testing.T) {
	cases := []struct {
		name       string
		unanswered int32
		uses       int
	}{
		{"the settling is answered", 0, 2},
		{"the first settling gets no answer", 1, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			files, _ := newTestFileStore(t)
			id := queueBatch(t, store, files, "1", chat("a"))
			var down atomic.Bool
			lost := &volumeFailsOnLostClaim{lostClaimReply: lostClaimReply{Store: store}, down: &down}
			lost.unanswered.Store(tc.unanswered)
			service := newWorkerService(lost, files, &fakeModel{}, "pod-a")
			lost.gate = service.gate
			service.recheckEvery = 5 * time.Millisecond
			service.gate.check = func(context.Context) error {
				if down.Load() {
					return errors.New("the volume is gone")
				}
				return nil
			}
			service.worker.runners = 1
			startService(t, service)

			require.Eventually(t, down.Load, eventually, time.Millisecond, "the claim took the batch and lost its answer")
			require.Eventually(t, func() bool {
				job, err := store.GetJob(context.Background(), id)
				return err == nil && job.Fence == ""
			}, eventually, 5*time.Millisecond, "the batch is handed back")
			_, err := mini.ZScore(store.queueKey(), id)
			assert.NoError(t, err, "it waits in the queue")
			assert.False(t, service.gate.ready.Load(), "while the storage is still down")

			down.Store(false)
			require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond, "it runs once the storage is back")
			lost.mu.Lock()
			defer lost.mu.Unlock()
			used := 0
			for _, fence := range lost.fences {
				if fence == lost.fences[0] {
					used++
				}
			}
			assert.Equal(t, tc.uses, used, "the fence is used by the claim and each try to settle it, never again")
		})
	}
}

func TestALostClaimThatAnotherReplicaTookOverIsSettled(t *testing.T) {
	mini, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	ctx := context.Background()
	id := queueBatch(t, store, files, "1", chat("a"))
	fence := newFence()
	_, err := store.Claim(ctx, "pod-a", fence, time.Minute)
	require.NoError(t, err)
	mini.SetTime(time.Now().Add(2 * time.Minute))
	_, err = store.Takeover(ctx)
	require.NoError(t, err)
	other, err := store.Claim(ctx, "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, other)

	worker := newWorkerService(store, files, &fakeModel{}, "pod-a").worker
	assert.True(t, worker.settleClaim(ctx, fence), "nothing is left to hand back, so the runner does not ask again")
	job, err := store.GetJob(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, other.Fence, job.Fence, "the new owner keeps the batch")
}

func TestShutdownHandsBackACancellingBatchForTheNextRunnerToEnd(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	stuck := &fakeModel{answer: hang}
	first := newWorkerService(store, files, stuck, "pod-a")
	// This run never looks again, so the batch is still cancelling when the pod stops.
	first.worker.exec.progressAfter = time.Hour
	id := queueBatch(t, store, files, "1", chat("a")+chat("b"))
	stop, done := startService(t, first)
	require.Eventually(t, func() bool { return len(stuck.sent()) > 0 }, eventually, 5*time.Millisecond)
	_, err := store.CancelJob(context.Background(), tenantID("", "alice"), id)
	require.NoError(t, err)
	stop()
	<-done
	assert.Equal(t, StatusCancelling, statusOf(t, store, id), "handed back, not left owned")

	fresh := &fakeModel{}
	startService(t, newWorkerService(store, files, fresh, "pod-b"))
	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCancelled }, eventually, 10*time.Millisecond, "the next runner ends it")
	assert.Empty(t, fresh.sent(), "without sending a line")
}

func TestAnotherReplicaFinishesTheBatchOfAReplicaThatDied(t *testing.T) {
	mini, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	model := &fakeModel{}
	id := queueBatch(t, store, files, "1", chat("a")+chat("b")+chat("c"))
	// pod-dead takes the batch and is never heard of again.
	dead, err := store.Claim(context.Background(), "pod-dead", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, dead)
	startService(t, newWorkerService(store, files, model, "pod-b"))
	assert.Never(t, func() bool { return len(model.sent()) > 0 }, 50*time.Millisecond, 5*time.Millisecond, "a batch whose lease is alive stays with its run")

	mini.SetTime(time.Now().Add(2 * time.Minute))
	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond)
	job, err := store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "pod-b", job.Holder)
	assert.ElementsMatch(t, []any{"a", "b", "c"}, customIDs(resultLinesOf(t, files, job.OutputFileID)), "every line is answered once")
	assert.ErrorIs(t, store.Release(context.Background(), dead), ErrNotOwner, "the dead replica can change nothing if it comes back")
}

func TestAWorkerRenewsTheLeaseWhileItsBatchRuns(t *testing.T) {
	mini, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	start := time.Now().Truncate(time.Second)
	mini.SetTime(start)
	release := make(chan struct{})
	model := &fakeModel{answer: func(ctx context.Context, _ *Request) *Response {
		select {
		case <-release:
			return &Response{StatusCode: 200, Body: []byte(`{}`)}
		case <-ctx.Done():
			return &Response{Err: ctx.Err()}
		}
	}}
	id := queueBatch(t, store, files, "1", chat("a"))
	service := newWorkerService(store, files, model, "pod-a")
	// Long enough that a busy machine does not miss a renew, which would stop the run.
	service.worker.leaseTTL = time.Second
	startService(t, service)

	// Redis's clock moves on by less than a lease, and only a renew moves the end of the lease with it.
	for step := 1; step <= 5; step++ {
		now := start.Add(time.Duration(step) * 500 * time.Millisecond)
		mini.SetTime(now)
		want := float64(now.Add(time.Second).UnixMilli())
		require.Eventually(t, func() bool {
			end, err := mini.ZScore(store.activeKey(), id)
			return err == nil && end == want
		}, eventually, 5*time.Millisecond, "the run renews its lease without being asked")
	}
	close(release)
	require.Eventually(t, func() bool { return statusOf(t, store, id) == StatusCompleted }, eventually, 5*time.Millisecond)
	assert.Len(t, model.sent(), 1, "the run outlived its first lease and was never stopped")
}

func TestARunRenewsItsLeaseAtOnce(t *testing.T) {
	mini, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	id := queueBatch(t, store, files, "1", chat("a"))
	start := time.Now().Truncate(time.Second)
	mini.SetTime(start)
	lease, err := store.Claim(context.Background(), "pod-a", newFence(), time.Hour)
	require.NoError(t, err)
	// The answer was lost and asked for again, so most of the lease is gone when the run starts.
	mini.SetTime(start.Add(50 * time.Minute))
	worker := newWorkerService(store, files, &fakeModel{}, "pod-a").worker
	worker.leaseTTL = time.Hour
	ctx, stop := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.keepLease(ctx, lease, stop)
	}()
	defer func() {
		stop(nil)
		<-done
	}()

	want := float64(start.Add(110 * time.Minute).UnixMilli())
	require.Eventually(t, func() bool {
		end, err := mini.ZScore(store.activeKey(), id)
		return err == nil && end == want
	}, eventually, time.Millisecond, "the run has the whole lease that it counts on")
}

// brokenRenew answers renews with err once broken is set, and counts the claims and the hand-backs.
type brokenRenew struct {
	countedClaims
	err       error
	broken    atomic.Bool
	handBacks atomic.Int32
}

func (s *brokenRenew) Renew(ctx context.Context, lease *Lease, ttl time.Duration) error {
	if s.broken.Load() {
		return s.err
	}
	return s.Store.Renew(ctx, lease, ttl)
}

func (s *brokenRenew) Release(ctx context.Context, lease *Lease) error {
	s.handBacks.Add(1)
	return s.Store.Release(ctx, lease)
}

func TestARunStopsWhenItCannotRenewForAWholeLease(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	queueBatch(t, store, files, "1", chat("a"))
	var stopped time.Time
	model := &fakeModel{answer: func(ctx context.Context, _ *Request) *Response {
		<-ctx.Done()
		stopped = time.Now()
		return &Response{Err: ctx.Err()}
	}}
	broken := &brokenRenew{countedClaims: countedClaims{Store: store}, err: errors.New("redis is out of reach")}
	broken.broken.Store(true)
	service := newWorkerService(broken, files, model, "pod-a")
	service.worker.leaseTTL = 200 * time.Millisecond
	service.worker.takeoverEvery = time.Hour
	service.worker.runners = 1
	service.gate.ready.Store(true)
	start := time.Now()
	startService(t, service)

	// The only runner claims again once the run is over.
	require.Eventually(t, func() bool { return broken.claims.Load() >= 2 }, eventually, time.Millisecond, "the line in flight is stopped")
	assert.GreaterOrEqual(t, stopped.Sub(start), 200*time.Millisecond, "one failed renew is not enough, only a whole lease without one")
	assert.Zero(t, broken.handBacks.Load(), "a run that cannot reach Redis cannot hand back either")
	taken, err := store.Takeover(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, taken, "the takeover puts the batch back")
}

// timedRenews answers each renew by the time since start.
type timedRenews struct {
	Store
	start time.Time
	renew func(ctx context.Context, at time.Duration) error
}

func (s timedRenews) Renew(ctx context.Context, _ *Lease, _ time.Duration) error {
	return s.renew(ctx, time.Since(s.start))
}

func TestALeaseIsLostOnlyWhenNoRenewGetsThroughInTime(t *testing.T) {
	refused := errors.New("connection refused")
	cases := []struct {
		name  string
		renew func(ctx context.Context, at time.Duration) error
		// stopped is when the run is told to stop, zero when it never is.
		stopped time.Duration
	}{
		{"redis is away for less than half a lease", func(_ context.Context, at time.Duration) error {
			if at > 9*time.Second && at < 21*time.Second {
				return refused
			}
			return nil
		}, 0},
		{"redis is back just before the lease ends", func(_ context.Context, at time.Duration) error {
			if at > 0 && at < 28*time.Second {
				return refused
			}
			return nil
		}, 0},
		{"a renew hangs", func(ctx context.Context, at time.Duration) error {
			if at > 0 && at < 15*time.Second {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}, 0},
		{"redis does not come back", func(_ context.Context, at time.Duration) error {
			if at > 0 {
				return refused
			}
			return nil
		}, defaultLeaseTTL},
		{"redis goes away after a slow answer", func(_ context.Context, at time.Duration) error {
			if at > 0 {
				return refused
			}
			time.Sleep(8 * time.Second)
			return nil
		}, defaultLeaseTTL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var stopped time.Duration
				running, stop := context.WithCancelCause(context.Background())
				context.AfterFunc(running, func() { stopped = time.Since(start) })
				kept := &worker{store: timedRenews{start: start, renew: tc.renew}, leaseTTL: defaultLeaseTTL}
				go kept.keepLease(running, &Lease{JobID: "batch_1"}, stop)

				time.Sleep(10 * time.Minute)
				synctest.Wait()
				assert.Equal(t, tc.stopped, stopped)
				stop(nil)
			})
		})
	}
}

// slowToStop is the store of a run that needs 12 seconds to end once it is told to stop.
type slowToStop struct {
	Store
	start time.Time
	// Redis is away between these two moments.
	awayFrom, awayTo  time.Duration
	renewed, released time.Duration
}

func (s *slowToStop) GetJob(ctx context.Context, _ string) (*Job, error) {
	<-ctx.Done()
	time.Sleep(12 * time.Second)
	return nil, ctx.Err()
}

func (s *slowToStop) Renew(context.Context, *Lease, time.Duration) error {
	at := time.Since(s.start)
	if at >= s.awayFrom && at < s.awayTo {
		return errors.New("connection refused")
	}
	s.renewed = at
	return nil
}

func (s *slowToStop) Release(context.Context, *Lease) error {
	s.released = time.Since(s.start)
	return nil
}

func TestAShutdownKeepsTheLeaseUntilTheRunHasEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowToStop{start: time.Now()}
		w := &worker{store: store, exec: newExecutor(store, nil, nil), leaseTTL: 3 * time.Second}
		ctx, shutdown := context.WithTimeout(context.Background(), time.Minute)
		defer shutdown()
		require.Error(t, w.runOne(ctx, &Lease{JobID: "batch_1"}))
		assert.Equal(t, 72*time.Second, store.released)
		assert.Less(t, store.released-store.renewed, w.leaseTTL, "no other replica may take the batch before it is handed back")
	})
}

func TestARunThatLostItsLeaseAsksForNoNewOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowToStop{start: time.Now(), awayFrom: 20 * time.Second, awayTo: 35 * time.Second}
		w := &worker{store: store, exec: newExecutor(store, nil, nil), leaseTTL: 9 * time.Second}
		require.Error(t, w.runOne(context.Background(), &Lease{JobID: "batch_1"}))
		assert.Equal(t, 39*time.Second, time.Since(store.start), "it stops when its lease is over, and then needs 12 seconds")
		assert.Less(t, store.renewed, store.awayFrom, "a new lease would keep the batch from the next run")
		assert.Zero(t, store.released)
	})
}

func TestARunStopsWhenItsRenewFindsAnotherOwner(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	queueBatch(t, store, files, "1", chat("a"))
	stopped := make(chan struct{})
	broken := &brokenRenew{countedClaims: countedClaims{Store: store}, err: ErrNotOwner}
	model := &fakeModel{answer: func(ctx context.Context, _ *Request) *Response {
		broken.broken.Store(true)
		<-ctx.Done()
		close(stopped)
		return &Response{Err: ctx.Err()}
	}}
	service := newWorkerService(broken, files, model, "pod-a")
	// Long enough that a busy machine does not run out of the lease before the next renew.
	service.worker.leaseTTL = time.Second
	// With no takeover, only the renew can tell the run that it lost the batch.
	service.worker.takeoverEvery = time.Hour
	stop, done := startService(t, service)

	select {
	case <-stopped:
	case <-time.After(eventually):
		t.Fatal("the line in flight was not stopped")
	}
	stop()
	<-done
	assert.Zero(t, broken.handBacks.Load(), "a batch another replica owns is left to that replica")
}

// countedTakeovers counts how often the worker looks for batches to take over.
type countedTakeovers struct {
	Store
	takeovers atomic.Int32
}

func (s *countedTakeovers) Takeover(ctx context.Context) (int, error) {
	s.takeovers.Add(1)
	return s.Store.Takeover(ctx)
}

func TestAQueuedBatchExpiresWhileEveryRunnerIsBusy(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	busy := []string{queueBatch(t, store, files, "1", chat("a")), queueBatch(t, store, files, "2", chat("b"))}
	startService(t, newWorkerService(store, files, &fakeModel{answer: hang}, "pod-a"))
	running := func() bool {
		return statusOf(t, store, busy[0]) == StatusInProgress && statusOf(t, store, busy[1]) == StatusInProgress
	}
	require.Eventually(t, running, eventually, time.Millisecond)
	waiting := queueBatch(t, store, files, "3", chat("c"), func(job *Job) { job.ExpiresAt = 1 })

	require.Eventually(t, func() bool { return statusOf(t, store, waiting) == StatusExpired }, eventually, 5*time.Millisecond, "no runner is free to reach it")
	assert.True(t, running(), "both runners are still on their batches")
}

func TestNoTakeoverWhileTheStorageIsNotReady(t *testing.T) {
	_, store := newTestStore(t)
	files, _ := newTestFileStore(t)
	counted := &countedTakeovers{Store: store}
	service := newWorkerService(counted, files, &fakeModel{}, "pod-a")
	var checks atomic.Int32
	var mounted atomic.Bool
	service.gate.check = func(ctx context.Context) error {
		checks.Add(1)
		if !mounted.Load() {
			return errors.New("the volume is not mounted yet")
		}
		return service.checkStorage(ctx)
	}
	startService(t, service)

	require.Eventually(t, func() bool { return checks.Load() >= 10 }, eventually, time.Millisecond)
	assert.Zero(t, counted.takeovers.Load(), "a replica that could not run a batch does not requeue any")
	mounted.Store(true)
	require.Eventually(t, func() bool { return counted.takeovers.Load() > 0 }, eventually, time.Millisecond)
}
