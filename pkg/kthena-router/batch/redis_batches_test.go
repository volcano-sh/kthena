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
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// addInput stores a batch input file for tenant and returns its ID.
func addInput(t *testing.T, store *RedisStore, tenant string) string {
	t.Helper()
	id := "file-input-" + tenant
	require.NoError(t, store.CreateFile(context.Background(), &File{ID: id, Tenant: tenant, Purpose: PurposeBatch, CreatedAt: 1000}))
	return id
}

func newJob(id, tenant, input string) *Job {
	return &Job{
		ID:               id,
		Tenant:           tenant,
		Subject:          "user-" + tenant,
		Status:           StatusValidating,
		Endpoint:         "/v1/chat/completions",
		InputFileID:      input,
		CompletionWindow: "24h",
		CreatedAt:        2000,
		// Redis judges the window on its clock, which follows the real one unless a test sets it.
		ExpiresAt: time.Now().Add(batchWindow).Unix(),
	}
}

func TestJobRecordRoundTrip(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	input := addInput(t, store, "alice")
	job := newJob("batch_1", "alice", input)
	job.Metadata = map[string]string{"team": "search", "名前": "値"}
	require.NoError(t, store.CreateJob(ctx, job))

	got, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, job, got)
	assert.Equal(t, recordVersion, mini.HGet(store.jobKey("batch_1"), "v"))
	members, err := mini.ZMembers(store.queueKey())
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_1"}, members)
	score, err := mini.ZScore(store.queueKey(), "batch_1")
	require.NoError(t, err)
	assert.Equal(t, float64(2000), score, "the queue is ordered by created_at")
	holders, err := mini.Members(store.fileRefsKey(input))
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_1"}, holders, "the batch holds its input file")
}

func TestGetJobOfAMissingBatch(t *testing.T) {
	_, store := newTestStore(t)
	_, err := store.GetJob(context.Background(), "batch_none")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestCreateJobRefusesAnUnusableInput(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore) string
		want  error
	}{
		{"missing", func(*testing.T, *miniredis.Miniredis, *RedisStore) string { return "file-none" }, ErrNoInputFile},
		{"another tenant's", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) string {
			return addInput(t, store, "bob")
		}, ErrNoInputFile},
		{"deleted", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) string {
			id := addInput(t, store, "alice")
			_, err := store.DeleteFile(context.Background(), id)
			require.NoError(t, err)
			return id
		}, ErrNoInputFile},
		{"expired", func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore) string {
			require.NoError(t, store.CreateFile(context.Background(), &File{ID: "file-old", Tenant: "alice", Purpose: PurposeBatch, CreatedAt: 1000, ExpiresAt: 5000}))
			mini.SetTime(time.Unix(5000, 0))
			return "file-old"
		}, ErrNoInputFile},
		{"a result file", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) string {
			require.NoError(t, store.CreateFile(context.Background(), &File{ID: "file-out", Tenant: "alice", Purpose: PurposeBatchOutput, CreatedAt: 1000}))
			return "file-out"
		}, ErrNotBatchFile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			input := tc.setup(t, mini, store)
			err := store.CreateJob(context.Background(), newJob("batch_1", "alice", input))
			require.ErrorIs(t, err, tc.want)
			assert.False(t, mini.Exists(store.jobKey("batch_1")), "a refused batch leaves no record")
			assert.False(t, mini.Exists(store.queueKey()), "a refused batch is not queued")
			assert.False(t, mini.Exists(store.fileRefsKey(input)), "a refused batch holds nothing")
			assert.False(t, mini.Exists(store.batchIndexKey("alice")), "a refused batch is not listed")
		})
	}
}

func TestCreateJobStillTakesAFileJustBeforeItExpires(t *testing.T) {
	mini, store := newTestStore(t)
	require.NoError(t, store.CreateFile(context.Background(), &File{ID: "file-soon", Tenant: "alice", Purpose: PurposeBatch, CreatedAt: 1000, ExpiresAt: 5000}))
	mini.SetTime(time.Unix(4999, 0))
	assert.NoError(t, store.CreateJob(context.Background(), newJob("batch_1", "alice", "file-soon")))
}

func TestCreateJobTwiceChangesNothing(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	input := addInput(t, store, "alice")
	require.NoError(t, store.CreateJob(ctx, newJob("batch_1", "alice", input)))
	// A retry after a lost reply runs the script again with the same batch ID.
	again := newJob("batch_1", "alice", input)
	again.Endpoint = "/v1/changed"
	again.CreatedAt = 9000
	require.NoError(t, store.CreateJob(ctx, again))

	got, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, "/v1/chat/completions", got.Endpoint, "the first write stays")
	score, err := mini.ZScore(store.queueKey(), "batch_1")
	require.NoError(t, err)
	assert.Equal(t, float64(2000), score, "the batch keeps its place in the queue")
	holders, err := mini.Members(store.fileRefsKey(input))
	require.NoError(t, err)
	assert.Len(t, holders, 1)
	listed, err := mini.ZMembers(store.batchIndexKey("alice"))
	require.NoError(t, err)
	assert.Len(t, listed, 1, "a retry is listed once")
}

func TestCreateJobIndexesTheBatchForItsTenant(t *testing.T) {
	mini, store := newTestStore(t)
	store.now = func() time.Time { return time.Unix(2000, 500_000_000) }
	require.NoError(t, store.CreateJob(context.Background(), newJob("batch_1", "alice", addInput(t, store, "alice"))))

	listed, err := mini.ZMembers(store.batchIndexKey("alice"))
	require.NoError(t, err)
	assert.Equal(t, []string{"00000000002000500000:batch_1"}, listed)
	got, err := store.GetJob(context.Background(), "batch_1")
	require.NoError(t, err)
	assert.Equal(t, int64(2_000_500_000), got.IndexedAt, "the record keeps its place in the index")
}

func TestDeleteRacingCreateKeepsTheInputConsistent(t *testing.T) {
	t.Run("delete first", func(t *testing.T) {
		mini, store := newTestStore(t)
		ctx := context.Background()
		input := addInput(t, store, "alice")
		removable, err := store.DeleteFile(ctx, input)
		require.NoError(t, err)
		assert.True(t, removable)
		assert.ErrorIs(t, store.CreateJob(ctx, newJob("batch_1", "alice", input)), ErrNoInputFile)
		assert.False(t, mini.Exists(store.jobKey("batch_1")))
	})
	t.Run("create first", func(t *testing.T) {
		_, store := newTestStore(t)
		ctx := context.Background()
		input := addInput(t, store, "alice")
		require.NoError(t, store.CreateJob(ctx, newJob("batch_1", "alice", input)))
		removable, err := store.DeleteFile(ctx, input)
		require.NoError(t, err)
		assert.False(t, removable, "the batch still needs the bytes")
		_, err = store.GetJob(ctx, "batch_1")
		assert.NoError(t, err)
	})
}

func TestCreateJobNeedsAnID(t *testing.T) {
	_, store := newTestStore(t)
	assert.Error(t, store.CreateJob(context.Background(), nil))
	assert.Error(t, store.CreateJob(context.Background(), &Job{Tenant: "alice", InputFileID: "file-1"}))
}

// queueJob creates a batch of tenant alice created at createdAt and returns its ID.
func queueJob(t *testing.T, store *RedisStore, id string, createdAt int64) string {
	t.Helper()
	job := newJob(id, "alice", addInput(t, store, "alice"))
	job.CreatedAt = createdAt
	require.NoError(t, store.CreateJob(context.Background(), job))
	return id
}

// queueJobEnding queues alice's batch id, whose window ends at expiresAt on Redis's clock.
func queueJobEnding(t *testing.T, store *RedisStore, id string, createdAt, expiresAt int64) string {
	t.Helper()
	job := newJob(id, "alice", addInput(t, store, "alice"))
	job.CreatedAt, job.ExpiresAt = createdAt, expiresAt
	require.NoError(t, store.CreateJob(context.Background(), job))
	return id
}

func TestClaimTakesTheOldestQueuedBatch(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_new", 2000)
	queueJob(t, store, "batch_old", 1000)
	mini.SetTime(time.Unix(3000, 0))

	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	assert.Equal(t, "batch_old", lease.JobID)
	assert.Equal(t, "pod-a", lease.Holder)
	assert.Regexp(t, `^[0-9a-f]{32}$`, lease.Fence, "the fence is random, so it is never handed out twice")

	job, err := store.GetJob(ctx, "batch_old")
	require.NoError(t, err)
	assert.Equal(t, StatusInProgress, job.Status)
	assert.Equal(t, int64(3000), job.InProgressAt, "the start time comes from Redis")
	assert.Equal(t, "pod-a", job.Holder)
	assert.Equal(t, lease.Fence, job.Fence)
	members, err := mini.ZMembers(store.queueKey())
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_new"}, members)
}

func TestClaimWithNothingQueued(t *testing.T) {
	_, store := newTestStore(t)
	lease, err := store.Claim(context.Background(), "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	assert.Nil(t, lease)
}

func TestTwoClaimsNeverTakeTheSameBatch(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	first, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, first)
	second, err := store.Claim(ctx, "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	assert.Nil(t, second, "one batch has one owner")
}

func TestClaimSkipsBatchesThatCannotRun(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_done", 1000)
	mini.HSet(store.jobKey("batch_done"), "status", string(StatusCompleted))
	_, err := mini.ZAdd(store.queueKey(), 1500, "batch_gone")
	require.NoError(t, err)
	queueJob(t, store, "batch_next", 2000)

	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	assert.Equal(t, "batch_next", lease.JobID)
	assert.False(t, mini.Exists(store.queueKey()), "the entries that cannot run are taken out of the queue")
}

func TestARetriedClaimReturnsTheSameBatch(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	queueJob(t, store, "batch_2", 2000)
	claim := func() any {
		res, err := claimJobScript.Run(ctx, store.client, []string{store.queueKey(), store.claimedKey("f00d"), store.activeKey(), store.unstartedKey()}, store.prefix, "pod-a", "f00d", claimScan, testLease.Milliseconds()).Result()
		require.NoError(t, err)
		return res
	}
	// A reply lost on the way back makes go-redis run the same script again with the same fence.
	assert.Equal(t, "batch_1", claim())
	assert.Equal(t, "batch_1", claim())
	members, err := mini.ZMembers(store.queueKey())
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_2"}, members, "the retry did not take a second batch")
	assert.Positive(t, mini.TTL(store.claimedKey("f00d")), "the note of a claim goes away by itself")
}

// olderQueue is the queue of builds from before leases and checkpoints, the only one their workers read.
const olderQueue = DefaultKeyPrefix + "queue"

func TestNoBatchIsQueuedWhereOlderWorkersLook(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name  string
		queue func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore)
	}{
		{name: "created", queue: func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) {
			queueJob(t, store, "batch_1", 1000)
		}},
		{name: "handed back", queue: func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore) {
			require.NoError(t, store.Release(ctx, claimAt(t, mini, store, time.Unix(3000, 0))))
		}},
		{name: "taken over", queue: func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore) {
			claimAt(t, mini, store, time.Unix(3000, 0))
			mini.SetTime(time.Unix(3031, 0))
			_, err := store.Takeover(ctx)
			require.NoError(t, err)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			tt.queue(t, mini, store)

			assert.False(t, mini.Exists(olderQueue), "an older worker reads no checkpoint and drops a finalizing batch")
			lease, err := store.Claim(ctx, "pod-b", newFence(), testLease)
			require.NoError(t, err)
			require.NotNil(t, lease, "a worker of this build finds it")
			assert.Equal(t, "batch_1", lease.JobID)
		})
	}
}

// queueByAnOlderBuild queues alice's batch id as a build before leases did, without an expiry entry.
func queueByAnOlderBuild(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, id string, createdAt, expiresAt int64) string {
	t.Helper()
	ctx := context.Background()
	queueJobEnding(t, store, id, createdAt, expiresAt)
	require.NoError(t, store.client.ZRem(ctx, store.queueKey(), id).Err())
	require.NoError(t, store.client.ZRem(ctx, store.unstartedKey(), id).Err())
	_, err := mini.ZAdd(olderQueue, float64(createdAt), id)
	require.NoError(t, err)
	return id
}

func TestClaimAlsoTakesWhatAnOlderBuildQueued(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_2", 2000)
	for id, createdAt := range map[string]int64{"batch_0": 500, "batch_1": 1000, "batch_3": 3000} {
		queueByAnOlderBuild(t, mini, store, id, createdAt, time.Now().Add(batchWindow).Unix())
	}
	_, err := store.CancelJob(ctx, "alice", "batch_0")
	require.NoError(t, err)

	var claimed []string
	for range 5 {
		lease, err := store.Claim(ctx, "pod-a", newFence(), testLease)
		require.NoError(t, err)
		if lease != nil {
			claimed = append(claimed, lease.JobID)
		}
	}
	assert.Equal(t, []string{"batch_1", "batch_2", "batch_3"}, claimed, "each once, oldest first, without the cancelled one")
	assert.False(t, mini.Exists(olderQueue), "nothing is left for an older worker to run a second time")
}

func TestABatchAnOlderBuildQueuedExpiresWhileNoRunnerIsFree(t *testing.T) {
	tests := []struct {
		name string
		// claims is how many batches the runners of this build take before all of them are busy.
		claims int
		first  Status
	}{
		{name: "the runners took the batches before it", claims: 2, first: StatusInProgress},
		{name: "no runner was free since the update", claims: 0, first: StatusExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			ctx := context.Background()
			mini.SetTime(time.Unix(4990, 0))
			for i := range 3 {
				queueByAnOlderBuild(t, mini, store, "batch_"+strconv.Itoa(i+1), int64(1000+i), 5000)
			}
			for range tt.claims {
				lease, err := store.Claim(ctx, "pod-a", newFence(), testLease)
				require.NoError(t, err)
				require.NotNil(t, lease)
			}

			mini.SetTime(time.Unix(4999, 0))
			_, err := store.Takeover(ctx)
			require.NoError(t, err)
			assert.Equal(t, StatusValidating, statusOf(t, store, "batch_3"), "one second is left of its window")
			mini.SetTime(time.Unix(5000, 0))
			_, err = store.Takeover(ctx)
			require.NoError(t, err)

			assert.Equal(t, StatusExpired, statusOf(t, store, "batch_3"), "the scan ends it, as no runner reaches it")
			assert.Equal(t, tt.first, statusOf(t, store, "batch_1"))
			queued, err := store.client.ZRange(ctx, store.queueKey(), 0, -1).Result()
			require.NoError(t, err)
			assert.NotContains(t, queued, "batch_3", "it left the queue")
			held, err := store.client.SIsMember(ctx, store.fileRefsKey("file-input-alice"), "batch_3").Result()
			require.NoError(t, err)
			assert.False(t, held, "and lets go of its input")
		})
	}
}

func TestOnlyABatchOfAnOlderBuildThatStillWaitsCanExpire(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	mini.SetTime(time.Unix(4000, 0))
	queueByAnOlderBuild(t, mini, store, "batch_waits", 1000, 5000)
	queueByAnOlderBuild(t, mini, store, "batch_no_window", 1001, 0)
	// An older worker ran this one and handed it back at its shutdown.
	queueByAnOlderBuild(t, mini, store, "batch_ran", 1002, 5000)
	mini.HSet(store.jobKey("batch_ran"), "status", string(StatusInProgress))

	_, err := store.Takeover(ctx)
	require.NoError(t, err)
	unstarted, err := store.client.ZRangeWithScores(ctx, store.unstartedKey(), 0, -1).Result()
	require.NoError(t, err)
	require.Len(t, unstarted, 1, "only a batch that never ran and has a window is left to scan")
	assert.Equal(t, "batch_waits", unstarted[0].Member)
	assert.Equal(t, float64(5000), unstarted[0].Score, "by the end of its window")

	mini.SetTime(time.Unix(9000, 0))
	_, err = store.Takeover(ctx)
	require.NoError(t, err)
	want := map[string]Status{
		"batch_waits":     StatusExpired,
		"batch_no_window": StatusValidating,
		"batch_ran":       StatusInProgress,
	}
	for id, status := range want {
		assert.Equal(t, status, statusOf(t, store, id), id)
	}
}

func TestAnOlderBuildsQueueMovesOverAHundredBatchesAtATime(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	var want []string
	for i := range 205 {
		want = append(want, queueByAnOlderBuild(t, mini, store, "batch_"+strconv.Itoa(i), int64(1000+2*i), 0))
		// A batch of this build was created between two of them.
		if i == 50 {
			want = append(want, queueJob(t, store, "batch_new", 1101))
		}
	}

	_, err := store.Takeover(ctx)
	require.NoError(t, err)
	left, err := store.client.ZCard(ctx, olderQueue).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(105), left, "one call moves a hundred, however long that queue is")

	var claimed []string
	for range len(want) + 1 {
		lease, err := store.Claim(ctx, "pod-a", newFence(), testLease)
		require.NoError(t, err)
		if lease != nil {
			claimed = append(claimed, lease.JobID)
		}
	}
	assert.Equal(t, want, claimed, "each once and oldest first, from both queues")
	assert.False(t, mini.Exists(olderQueue), "nothing is left for an older worker to run a second time")
}

func TestCheckpointIsWrittenOnlyByTheOwner(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)

	end, err := store.Checkpoint(ctx, lease, &Checkpoint{Total: 10, Completed: 4, Failed: 1})
	require.NoError(t, err)
	assert.Empty(t, end, "a running batch goes on")
	_, err = store.Checkpoint(ctx, lease, &Checkpoint{Total: 10, Completed: 4, Failed: 1})
	require.NoError(t, err, "a retry writes the same counts")
	stale := &Lease{JobID: "batch_1", Holder: "pod-b", Fence: "0123"}
	_, err = store.Checkpoint(ctx, stale, &Checkpoint{Total: 10, Completed: 9, Failed: 0})
	assert.ErrorIs(t, err, ErrNotOwner)

	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 4, 1}, []int64{job.Total, job.Completed, job.Failed})
	saved, err := store.GetCheckpoint(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, &Checkpoint{Total: 10, Completed: 4, Failed: 1}, saved, "the next run goes on from the owner's checkpoint")
}

func TestCheckpointKeepsWhatTheRunsDidForTheNextRun(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	saved := &Checkpoint{
		Total: 20, Completed: 9, Failed: 2,
		Segments: []Segment{{ID: "batch_1-out-aa", Bytes: 512}, {ID: "batch_1-err-aa", Failed: true, Bytes: 64}},
		// Every byte value comes back as it went in.
		Done: []byte{0xff, 0x00, 0x0a, 0x80},
	}

	end, err := store.Checkpoint(ctx, lease, saved)
	require.NoError(t, err)
	assert.Empty(t, end)
	got, err := store.GetCheckpoint(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, saved, got)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{20, 9, 2}, []int64{job.Total, job.Completed, job.Failed}, "the client sees the same counts")
}

func TestABatchThatNeverSavedHasAnEmptyCheckpoint(t *testing.T) {
	_, store := newTestStore(t)
	got, err := store.GetCheckpoint(context.Background(), "batch_1")
	require.NoError(t, err)
	assert.Equal(t, &Checkpoint{}, got, "its run starts at the first line")
}

func TestACheckpointThatCannotBeReadIsNotGuessedAt(t *testing.T) {
	cases := []struct {
		name   string
		fields []string
	}{
		{"another format", []string{"v", "2", "total", "1", "segments", "[]", "done", "x"}},
		{"segments that are not JSON", []string{"v", recordVersion, "total", "1", "segments", "{"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			mini.HSet(store.checkpointKey("batch_1"), tc.fields...)
			_, err := store.GetCheckpoint(context.Background(), "batch_1")
			assert.Error(t, err, "a line read as done by mistake would never be answered")
		})
	}
}

func TestALateProgressWriteKeepsTheFinalCounts(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, map[string]string{"total": "10", "completed": "9", "failed": "1"}, nil))

	_, err = store.Checkpoint(ctx, lease, &Checkpoint{Total: 10, Completed: 4, Failed: 1})
	assert.ErrorIs(t, err, ErrStatusChanged, "counts sent while running that arrive after the end are refused")
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 9, 1}, []int64{job.Total, job.Completed, job.Failed})
}

func TestTransitionMovesOnlyTheOwnersBatchOnward(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	mini.SetTime(time.Unix(5000, 0))

	stale := &Lease{JobID: "batch_1", Holder: "pod-b", Fence: "0123"}
	assert.ErrorIs(t, store.Transition(ctx, stale, StatusInProgress, StatusFinalizing, nil, nil), ErrNotOwner)
	assert.ErrorIs(t, store.Transition(ctx, lease, StatusValidating, StatusFinalizing, nil, nil), ErrStatusChanged)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil))
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil), "a retry finds the step done")

	holders, err := mini.Members(store.fileRefsKey(job.InputFileID))
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_1"}, holders, "the input is held until the batch ends")
	finishing, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []string{string(StatusFinalizing), lease.Fence}, []string{string(finishing.Status), finishing.Fence}, "its run still has it")
	assert.True(t, mini.Exists(store.activeKey()), "a batch that is finishing keeps its lease")
	mini.SetTime(time.Unix(5007, 0))
	require.NoError(t, store.Transition(ctx, lease, StatusFinalizing, StatusCompleted, map[string]string{"output_file_id": "file-out", "completed": "3"}, nil))

	got, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCompleted, got.Status)
	assert.Equal(t, int64(5000), got.FinalizingAt)
	assert.Equal(t, int64(5007), got.CompletedAt)
	assert.Equal(t, "file-out", got.OutputFileID)
	assert.Equal(t, int64(3), got.Completed)
	assert.False(t, mini.Exists(store.fileRefsKey(job.InputFileID)), "a finished batch lets go of its input")
}

func TestTransitionRecordsTheResultFilesInTheSameStep(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	result := func(id string) *File {
		return &File{ID: id, Tenant: "alice", Filename: "batch_1_output.jsonl", Purpose: PurposeBatchOutput, Status: FileProcessed, Bytes: 42, CreatedAt: 3000, ExpiresAt: 4000}
	}
	listed := func() []string {
		files, _, err := store.ListFiles(ctx, FileQuery{Tenant: "alice", Purpose: PurposeBatchOutput, Limit: 10})
		require.NoError(t, err)
		return idsOf(files)
	}
	record := func(id string) map[string]string {
		fields, err := store.client.HGetAll(ctx, store.fileKey(id)).Result()
		require.NoError(t, err)
		delete(fields, "id")
		return fields
	}

	stale := &Lease{JobID: "batch_1", Holder: "pod-b", Fence: "0123"}
	assert.ErrorIs(t, store.Transition(ctx, stale, StatusInProgress, StatusCompleted, nil, []*File{result("file-stale")}), ErrNotOwner)
	assert.False(t, mini.Exists(store.fileKey("file-stale")), "a refused step records nothing")
	assert.Empty(t, listed())

	fields := map[string]string{"output_file_id": "file-out", "error_file_id": "file-err"}
	results := []*File{result("file-out"), result("file-err")}
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, fields, results))
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, fields, results), "a retry finds the step done")
	assert.ElementsMatch(t, []string{"file-out", "file-err"}, listed())
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCompleted, job.Status)
	assert.Equal(t, "file-out", job.OutputFileID)

	require.NoError(t, store.CreateFile(ctx, result("file-uploaded")))
	assert.Equal(t, record("file-uploaded"), record("file-out"), "a result record is stored as any other file record")
}

func TestReleaseHandsTheBatchBackAtItsPlace(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)

	require.NoError(t, store.Release(ctx, lease))
	require.NoError(t, store.Release(ctx, lease), "a retry finds the batch queued")
	score, err := mini.ZScore(store.queueKey(), "batch_1")
	require.NoError(t, err)
	assert.Equal(t, float64(1000), score, "a released batch keeps its place in the queue")
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Empty(t, job.Holder)
	assert.Empty(t, job.Fence)
	_, err = store.Checkpoint(ctx, lease, &Checkpoint{Total: 1, Completed: 1, Failed: 0})
	assert.ErrorIs(t, err, ErrNotOwner, "the old run can no longer write")

	next, err := store.Claim(ctx, "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, "batch_1", next.JobID)
	assert.ErrorIs(t, store.Release(ctx, lease), ErrNotOwner, "the old run cannot hand back a batch it lost")
}

func TestAFinishingBatchIsHandedBackAndClaimedAsItIs(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	first, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, first, StatusInProgress, StatusFinalizing, nil, nil))
	before, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)

	require.NoError(t, store.Release(ctx, first))
	place, err := mini.ZScore(store.queueKey(), "batch_1")
	require.NoError(t, err)
	assert.Equal(t, float64(1000), place, "the next run only has to build its result files")
	fence := newFence()
	lease, err := store.Claim(ctx, "pod-b", fence, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	after, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusFinalizing, after.Status)
	assert.Equal(t, []string{"pod-b", fence}, []string{after.Holder, after.Fence})
	assert.Equal(t, []int64{before.InProgressAt, before.FinalizingAt}, []int64{after.InProgressAt, after.FinalizingAt})
}

func TestABatchThatEndedIsNotHandedBack(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	// The last step landed, but its answer was lost, so the run does not know that the batch ended.
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, nil, nil))

	assert.ErrorIs(t, store.Release(ctx, lease), ErrStatusChanged)
	assert.False(t, mini.Exists(store.queueKey()), "a batch that ended is not run again")
}

func jobIDsOf(jobs []*Job) []string {
	ids := make([]string, 0, len(jobs))
	for _, job := range jobs {
		ids = append(ids, job.ID)
	}
	return ids
}

// queueThreeAndOneOfBob queues alice's batch_1..3 a second apart, with bob's batch_b among them.
func queueThreeAndOneOfBob(t *testing.T, store *RedisStore) {
	t.Helper()
	queueJob(t, store, "batch_1", 1000)
	queueJob(t, store, "batch_2", 2000)
	queueJob(t, store, "batch_3", 3000)
	bobs := newJob("batch_b", "bob", addInput(t, store, "bob"))
	bobs.CreatedAt = 2500
	require.NoError(t, store.CreateJob(context.Background(), bobs))
}

func TestListJobsNewestFirst(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueThreeAndOneOfBob(t, store)

	jobs, more, err := store.ListJobs(ctx, "alice", "", 20)
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_3", "batch_2", "batch_1"}, jobIDsOf(jobs))
	assert.False(t, more)

	jobs, more, err = store.ListJobs(ctx, "alice", "", 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_3", "batch_2"}, jobIDsOf(jobs))
	assert.True(t, more)

	jobs, more, err = store.ListJobs(ctx, "alice", "batch_2", 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_1"}, jobIDsOf(jobs))
	assert.False(t, more)

	jobs, _, err = store.ListJobs(ctx, "bob", "", 20)
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_b"}, jobIDsOf(jobs), "a tenant lists only its own batches")
}

func TestListJobsCursorMustBeTheTenantsOwnBatch(t *testing.T) {
	_, store := newTestStore(t)
	queueThreeAndOneOfBob(t, store)
	for _, after := range []string{"batch_b", "batch_none"} {
		_, _, err := store.ListJobs(context.Background(), "alice", after, 20)
		assert.ErrorIs(t, err, ErrNotFound, after)
	}
}

func TestListJobsSkipsIndexEntriesWithoutARecord(t *testing.T) {
	mini, store := newTestStore(t)
	queueThreeAndOneOfBob(t, store)
	// A create cut short after indexing leaves an entry without a record.
	_, err := mini.ZAdd(store.batchIndexKey("alice"), 0, indexMember(2_500_000_000, "batch_gone"))
	require.NoError(t, err)

	jobs, more, err := store.ListJobs(context.Background(), "alice", "", 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_3", "batch_2"}, jobIDsOf(jobs), "the page is still full")
	assert.True(t, more)
}

func TestCancelJob(t *testing.T) {
	ctx := context.Background()
	input := "file-input-alice"
	claim := func(t *testing.T, store *RedisStore) *Lease {
		lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, lease)
		return lease
	}
	cancelAt := func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, at int64) {
		mini.SetTime(time.Unix(at, 0))
		_, err := store.CancelJob(ctx, "alice", "batch_1")
		require.NoError(t, err)
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore)
		want  Status
		check func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, job *Job)
	}{
		{"never ran", func(*testing.T, *miniredis.Miniredis, *RedisStore) {}, StatusCancelled, func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, job *Job) {
			assert.False(t, mini.Exists(store.queueKey()), "it leaves the queue")
			assert.False(t, mini.Exists(store.fileRefsKey(input)), "it lets go of its input")
			assert.Equal(t, []int64{3000, 3000}, []int64{job.CancellingAt, job.CancelledAt})
		}},
		{"running", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) { claim(t, store) }, StatusCancelling, func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, job *Job) {
			assert.Equal(t, []int64{3000, 0}, []int64{job.CancellingAt, job.CancelledAt})
			assert.NotEmpty(t, job.Fence, "its run keeps it and ends it")
			assert.True(t, mini.Exists(store.fileRefsKey(input)), "its run still reads the input")
		}},
		{"handed back after it ran", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) {
			require.NoError(t, store.Release(ctx, claim(t, store)))
		}, StatusCancelling, func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, job *Job) {
			score, err := mini.ZScore(store.queueKey(), "batch_1")
			require.NoError(t, err)
			assert.Equal(t, float64(1000), score, "the next run ends it")
			assert.Equal(t, int64(3000), job.CancellingAt)
		}},
		{"already cancelling", func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore) {
			claim(t, store)
			cancelAt(t, mini, store, 2500)
		}, StatusCancelling, func(t *testing.T, _ *miniredis.Miniredis, _ *RedisStore, job *Job) {
			assert.Equal(t, int64(2500), job.CancellingAt, "the first cancel keeps its time")
		}},
		{"already cancelled", func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore) {
			cancelAt(t, mini, store, 2500)
		}, StatusCancelled, func(t *testing.T, _ *miniredis.Miniredis, _ *RedisStore, job *Job) {
			assert.Equal(t, int64(2500), job.CancelledAt)
		}},
		{"completed", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) {
			require.NoError(t, store.Transition(ctx, claim(t, store), StatusInProgress, StatusCompleted, nil, nil))
		}, StatusCompleted, func(t *testing.T, _ *miniredis.Miniredis, _ *RedisStore, job *Job) {
			assert.Equal(t, []int64{0, 0}, []int64{job.CancellingAt, job.CancelledAt})
		}},
		{"every line done", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) {
			require.NoError(t, store.Transition(ctx, claim(t, store), StatusInProgress, StatusFinalizing, nil, nil))
		}, StatusFinalizing, func(t *testing.T, _ *miniredis.Miniredis, _ *RedisStore, job *Job) {
			assert.Equal(t, []int64{0, 0}, []int64{job.CancellingAt, job.CancelledAt}, "it is too late to cancel")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			queueJob(t, store, "batch_1", 1000)
			tc.setup(t, mini, store)
			mini.SetTime(time.Unix(3000, 0))

			first, err := store.CancelJob(ctx, "alice", "batch_1")
			require.NoError(t, err)
			before, err := store.GetJob(ctx, "batch_1")
			require.NoError(t, err)
			// A retry after a lost reply runs the script again.
			again, err := store.CancelJob(ctx, "alice", "batch_1")
			require.NoError(t, err)
			after, err := store.GetJob(ctx, "batch_1")
			require.NoError(t, err)

			assert.Equal(t, tc.want, first)
			assert.Equal(t, tc.want, again, "a retry answers the same")
			assert.Equal(t, before, after, "a retry changes nothing")
			assert.Equal(t, tc.want, after.Status)
			tc.check(t, mini, store, after)
		})
	}
}

func TestCancelJobOfAMissingOrOtherTenantsBatch(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	for _, who := range [][2]string{{"alice", "batch_none"}, {"bob", "batch_1"}} {
		_, err := store.CancelJob(ctx, who[0], who[1])
		assert.ErrorIs(t, err, ErrNotFound, who[0]+" "+who[1])
	}
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusValidating, job.Status)
	assert.True(t, mini.Exists(store.queueKey()), "alice's batch stays queued")
}

func TestClaimTakesACancellingBatchAsItIs(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	first, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Release(ctx, first))
	_, err = store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)
	before, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)

	fence := newFence()
	lease, err := store.Claim(ctx, "pod-b", fence, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease, "a run must end a cancelling batch")
	assert.Equal(t, "batch_1", lease.JobID)
	after, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCancelling, after.Status)
	assert.Equal(t, []string{"pod-b", fence}, []string{after.Holder, after.Fence})
	assert.Equal(t, before.InProgressAt, after.InProgressAt)
}

func TestReleaseHandsBackACancellingBatch(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	_, err = store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)

	require.NoError(t, store.Release(ctx, lease), "a run that stops hands a cancelling batch back")
	require.NoError(t, store.Release(ctx, lease), "a retry finds the batch queued")
	score, err := mini.ZScore(store.queueKey(), "batch_1")
	require.NoError(t, err)
	assert.Equal(t, float64(1000), score)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCancelling, job.Status)
	assert.Empty(t, job.Fence)
}

func TestCheckpointTellsARunItWasCancelled(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	_, err = store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)

	end, err := store.Checkpoint(ctx, lease, &Checkpoint{Total: 10, Completed: 4, Failed: 1})
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, end, "the run must end the batch cancelled")
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 4, 1}, []int64{job.Total, job.Completed, job.Failed}, "the counts are still written")
	stale := &Lease{JobID: "batch_1", Holder: "pod-b", Fence: "0123"}
	_, err = store.Checkpoint(ctx, stale, &Checkpoint{Total: 10, Completed: 9, Failed: 0})
	assert.ErrorIs(t, err, ErrNotOwner)
}

func TestClaimExpiresAQueuedBatchPastItsWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offset  int64
		claimed bool
	}{
		{"a second before its window ends", -1, true},
		{"when its window ends", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			ctx := context.Background()
			queueJob(t, store, "batch_1", 1000)
			queued, err := store.GetJob(ctx, "batch_1")
			require.NoError(t, err)
			mini.SetTime(time.Unix(queued.ExpiresAt+tc.offset, 0))

			lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
			require.NoError(t, err)
			job, err := store.GetJob(ctx, "batch_1")
			require.NoError(t, err)
			if tc.claimed {
				require.NotNil(t, lease)
				assert.Equal(t, StatusInProgress, job.Status)
				return
			}
			assert.Nil(t, lease, "a batch past its window never runs")
			assert.Equal(t, StatusExpired, job.Status)
			assert.Equal(t, queued.ExpiresAt, job.ExpiredAt)
			assert.Empty(t, job.Fence)
			assert.Zero(t, job.InProgressAt)
			assert.False(t, mini.Exists(store.queueKey()))
			assert.False(t, mini.Exists(store.fileRefsKey("file-input-alice")), "it lets go of its input")
		})
	}
}

func TestClaimTakesTheNextBatchAfterAnExpiredOne(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_old", 1000)
	old, err := store.GetJob(ctx, "batch_old")
	require.NoError(t, err)
	next := newJob("batch_new", "alice", addInput(t, store, "alice"))
	next.ExpiresAt = old.ExpiresAt + 1000
	require.NoError(t, store.CreateJob(ctx, next))
	mini.SetTime(time.Unix(old.ExpiresAt, 0))

	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	assert.Equal(t, "batch_new", lease.JobID, "one claim passes over the expired batch")
	assert.Equal(t, StatusExpired, statusOf(t, store, "batch_old"))
}

func TestClaimTakesABatchThatRanEvenPastItsWindow(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	first, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Release(ctx, first))
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	mini.SetTime(time.Unix(job.ExpiresAt, 0))

	lease, err := store.Claim(ctx, "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease, "a batch that started is ended by a run, with a line for each of its lines")
	assert.Equal(t, StatusInProgress, statusOf(t, store, "batch_1"))
}

func TestCheckpointTellsARunItsWindowEnded(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)

	mini.SetTime(time.Unix(job.ExpiresAt-1, 0))
	end, err := store.Checkpoint(ctx, lease, &Checkpoint{Total: 10, Completed: 4, Failed: 1})
	require.NoError(t, err)
	assert.Empty(t, end, "inside its window the run goes on")

	mini.SetTime(time.Unix(job.ExpiresAt, 0))
	end, err = store.Checkpoint(ctx, lease, &Checkpoint{Total: 10, Completed: 5, Failed: 1})
	require.NoError(t, err)
	assert.Equal(t, StatusExpired, end)
	stored, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 5, 1}, []int64{stored.Total, stored.Completed, stored.Failed}, "the counts are still written")
	assert.Equal(t, StatusInProgress, stored.Status, "the run ends it once its files are built")

	_, err = store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)
	end, err = store.Checkpoint(ctx, lease, &Checkpoint{Total: 10, Completed: 5, Failed: 1})
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, end, "a cancel wins over the window")
}

func TestTransitionStampsFinalizingOnlyWhenTheBatchCompletes(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	queueJob(t, store, "batch_2", 2000)
	mini.SetTime(time.Unix(5000, 0))
	expiring, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, expiring, StatusInProgress, StatusExpired, nil, nil))
	completing, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, completing, StatusInProgress, StatusFinalizing, nil, nil))
	mini.SetTime(time.Unix(5007, 0))
	require.NoError(t, store.Transition(ctx, completing, StatusFinalizing, StatusCompleted, nil, nil))

	expired, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, int64(5000), expired.ExpiredAt)
	assert.Zero(t, expired.FinalizingAt, "finalizing means the batch ran to its end")
	completed, err := store.GetJob(ctx, "batch_2")
	require.NoError(t, err)
	assert.Equal(t, []int64{5000, 5007}, []int64{completed.FinalizingAt, completed.CompletedAt})
}

func TestTransitionWillNotFinishABatchPastItsWindow(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	mini.SetTime(time.Unix(job.ExpiresAt, 0))
	result := &File{ID: "file-out", Tenant: "alice", Filename: "batch_1_output.jsonl", Purpose: PurposeBatchOutput, Status: FileProcessed, Bytes: 42, CreatedAt: 3000, ExpiresAt: 4000}

	assert.ErrorIs(t, store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil), ErrExpired)
	unchanged, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusInProgress, unchanged.Status)
	assert.Zero(t, unchanged.FinalizingAt)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusExpired, nil, []*File{result}), "the run can still end it expired")
}

func TestTransitionCompletesABatchWhoseLinesWereDoneInTime(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	mini.SetTime(time.Unix(job.ExpiresAt-1, 0))
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil))

	// Building the result files took the batch past its window.
	mini.SetTime(time.Unix(job.ExpiresAt+60, 0))
	require.NoError(t, store.Transition(ctx, lease, StatusFinalizing, StatusCompleted, nil, nil))
	done, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Zero(t, done.ExpiredAt)
}

func TestTransitionRetriedAfterTheWindowKeepsAStepThatLanded(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	mini.SetTime(time.Unix(job.ExpiresAt-1, 0))
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil))

	// go-redis retries a script whose answer was lost, here after the window closed.
	mini.SetTime(time.Unix(job.ExpiresAt+1, 0))
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil), "the retry of a step that landed answers OK")
	done, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusFinalizing, done.Status)
	assert.Equal(t, job.ExpiresAt-1, done.FinalizingAt)
	assert.Zero(t, done.ExpiredAt)
}

// testLease is how long the leases of these tests last.
const testLease = 30 * time.Second

// leaseEnd is when the lease of a claimed batch runs out, in milliseconds.
func leaseEnd(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, id string) float64 {
	t.Helper()
	end, err := mini.ZScore(store.activeKey(), id)
	require.NoError(t, err, "the batch has a lease")
	return end
}

// claimAt queues batch_1, created at 1000, and claims it for pod-a when Redis's clock reads at.
func claimAt(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, at time.Time) *Lease {
	t.Helper()
	queueJob(t, store, "batch_1", 1000)
	mini.SetTime(at)
	lease, err := store.Claim(context.Background(), "pod-a", newFence(), testLease)
	require.NoError(t, err)
	require.NotNil(t, lease)
	return lease
}

func TestClaimStartsALease(t *testing.T) {
	mini, store := newTestStore(t)
	claimAt(t, mini, store, time.Unix(3000, 0))
	assert.Equal(t, float64(3_030_000), leaseEnd(t, mini, store, "batch_1"), "one lease length after the claim, on Redis's clock")
}

func TestRenewExtendsTheLease(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	mini.SetTime(time.Unix(3010, 250_000_000))

	require.NoError(t, store.Renew(ctx, lease, testLease))
	require.NoError(t, store.Renew(ctx, lease, testLease), "a retry changes nothing")
	assert.Equal(t, float64(3_040_250), leaseEnd(t, mini, store, "batch_1"), "one lease length after the renew, to the millisecond")
}

func TestRenewBringsBackALeaseNobodyTook(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	mini.SetTime(time.Unix(3100, 0))

	require.NoError(t, store.Renew(ctx, lease, testLease), "the lease ran out, but the batch is still this run's")
	assert.Equal(t, float64(3_130_000), leaseEnd(t, mini, store, "batch_1"))

	_, err := mini.ZRem(store.activeKey(), "batch_1")
	require.NoError(t, err)
	require.NoError(t, store.Renew(ctx, lease, testLease), "a lease Redis lost comes back too")
	assert.Equal(t, float64(3_130_000), leaseEnd(t, mini, store, "batch_1"))
}

func TestRenewByARunThatLostTheBatch(t *testing.T) {
	tests := []struct {
		name string
		lose func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore, lease *Lease)
	}{
		{name: "another run took the batch", lose: func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore, lease *Lease) {
			require.NoError(t, store.Release(context.Background(), lease))
			next, err := store.Claim(context.Background(), "pod-b", newFence(), testLease)
			require.NoError(t, err)
			require.NotNil(t, next)
		}},
		{name: "Redis lost the batch", lose: func(_ *testing.T, mini *miniredis.Miniredis, store *RedisStore, _ *Lease) {
			mini.Del(store.jobKey("batch_1"))
			mini.Del(store.activeKey())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			lease := claimAt(t, mini, store, time.Unix(3000, 0))
			tt.lose(t, mini, store, lease)
			before, _ := mini.ZScore(store.activeKey(), "batch_1")
			mini.SetTime(time.Unix(3010, 0))

			assert.ErrorIs(t, store.Renew(context.Background(), lease, testLease), ErrNotOwner)
			after, _ := mini.ZScore(store.activeKey(), "batch_1")
			assert.Equal(t, before, after, "a renew that is refused changes no lease")
		})
	}
}

// ending puts a claimed batch into each status in which its run still has to end it.
var ending = []struct {
	status Status
	move   func(t *testing.T, store *RedisStore, lease *Lease)
}{
	{StatusCancelling, func(t *testing.T, store *RedisStore, _ *Lease) {
		_, err := store.CancelJob(context.Background(), "alice", "batch_1")
		require.NoError(t, err)
	}},
	{StatusFinalizing, func(t *testing.T, store *RedisStore, lease *Lease) {
		require.NoError(t, store.Transition(context.Background(), lease, StatusInProgress, StatusFinalizing, nil, nil))
	}},
}

func TestRenewKeepsTheLeaseOfABatchItsRunIsEnding(t *testing.T) {
	for _, tc := range ending {
		t.Run(string(tc.status), func(t *testing.T) {
			mini, store := newTestStore(t)
			lease := claimAt(t, mini, store, time.Unix(3000, 0))
			tc.move(t, store, lease)
			mini.SetTime(time.Unix(3020, 0))

			require.NoError(t, store.Renew(context.Background(), lease, testLease), "the run still has to end the batch")
			assert.Equal(t, float64(3_050_000), leaseEnd(t, mini, store, "batch_1"))
		})
	}
}

func TestRenewOfAFinishedBatchDoesNotBringItsLeaseBack(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCancelled, nil, nil))

	assert.ErrorIs(t, store.Renew(ctx, lease, testLease), ErrStatusChanged)
	assert.False(t, mini.Exists(store.activeKey()), "a batch that ended has no lease")
}

func TestTakeoverRequeuesABatchWhoseLeaseRanOut(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	mini.SetTime(time.Unix(3030, 0))

	taken, err := store.Takeover(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, taken)
	again, err := store.Takeover(ctx)
	require.NoError(t, err)
	assert.Zero(t, again, "a retry finds nothing left to take over")

	place, err := mini.ZScore(store.queueKey(), "batch_1")
	require.NoError(t, err, "the batch is back in the queue")
	assert.Equal(t, float64(1000), place, "at its original place")
	assert.False(t, mini.Exists(store.activeKey()), "its lease is gone")
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusInProgress, job.Status, "the next run continues it")
	assert.Empty(t, job.Holder)
	assert.Empty(t, job.Fence)
	assert.ErrorIs(t, store.Renew(ctx, lease, testLease), ErrNotOwner, "the old run learns it at its next renew")
	_, err = store.Checkpoint(ctx, lease, &Checkpoint{Total: 1, Completed: 1, Failed: 0})
	assert.ErrorIs(t, err, ErrNotOwner, "and can no longer write")
}

func TestTakeoverLeavesALiveLeaseAlone(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	claimAt(t, mini, store, time.Unix(3000, 0))
	mini.SetTime(time.Unix(3029, 999_000_000))

	taken, err := store.Takeover(ctx)
	require.NoError(t, err)
	assert.Zero(t, taken)
	assert.False(t, mini.Exists(store.queueKey()), "the batch stays with its run")
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, "pod-a", job.Holder)
}

func TestTakeoverKeepsTheStatusOfABatchItsRunWasEnding(t *testing.T) {
	for _, tc := range ending {
		t.Run(string(tc.status), func(t *testing.T) {
			mini, store := newTestStore(t)
			ctx := context.Background()
			tc.move(t, store, claimAt(t, mini, store, time.Unix(3000, 0)))
			mini.SetTime(time.Unix(3031, 0))

			taken, err := store.Takeover(ctx)
			require.NoError(t, err)
			assert.Equal(t, 1, taken)
			job, err := store.GetJob(ctx, "batch_1")
			require.NoError(t, err)
			assert.Equal(t, tc.status, job.Status, "the next run ends it")
		})
	}
}

func TestTakeoverForgetsBatchesThatNoLongerRun(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	claimAt(t, mini, store, time.Unix(3000, 0))
	mini.HSet(store.jobKey("batch_1"), "status", string(StatusCompleted))
	_, err := mini.ZAdd(store.activeKey(), 1, "batch_gone")
	require.NoError(t, err)
	mini.SetTime(time.Unix(3031, 0))

	taken, err := store.Takeover(ctx)
	require.NoError(t, err)
	assert.Zero(t, taken)
	assert.False(t, mini.Exists(store.activeKey()), "a lease of a batch that cannot run is dropped")
	assert.False(t, mini.Exists(store.queueKey()), "and nothing is queued for it")
}

func TestABatchThatIsHandedBackOrEndsHasNoLease(t *testing.T) {
	tests := []struct {
		name string
		end  func(store *RedisStore, lease *Lease) error
	}{
		{name: "handed back", end: func(store *RedisStore, lease *Lease) error {
			return store.Release(context.Background(), lease)
		}},
		{name: "ended", end: func(store *RedisStore, lease *Lease) error {
			return store.Transition(context.Background(), lease, StatusInProgress, StatusCompleted, nil, nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			lease := claimAt(t, mini, store, time.Unix(3000, 0))
			require.True(t, mini.Exists(store.activeKey()), "a claimed batch has a lease")
			require.NoError(t, tt.end(store, lease))
			assert.False(t, mini.Exists(store.activeKey()), "so a takeover never queues it a second time")
		})
	}
}

func attemptsOf(t *testing.T, store *RedisStore) int64 {
	t.Helper()
	job, err := store.GetJob(context.Background(), "batch_1")
	require.NoError(t, err)
	return job.Attempts
}

func TestEveryClaimCountsAnAttempt(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	claimAt(t, mini, store, time.Unix(3000, 0))
	assert.Equal(t, int64(1), attemptsOf(t, store))

	mini.SetTime(time.Unix(4000, 0))
	taken, err := store.Takeover(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, taken)
	lease, err := store.Claim(ctx, "pod-b", newFence(), testLease)
	require.NoError(t, err)
	require.NotNil(t, lease)
	assert.Equal(t, int64(2), attemptsOf(t, store), "a run that failed, or whose replica died, keeps its attempt")

	require.NoError(t, store.Release(ctx, lease))
	require.NoError(t, store.Release(ctx, lease), "a retry finds the batch queued")
	assert.Equal(t, int64(1), attemptsOf(t, store), "a shutdown is not the batch's fault, so its attempt is given back, once")
}

func TestACheckpointWithProgressStartsTheAttemptsAgain(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	steps := []struct {
		counts Checkpoint
		want   int64
		why    string
	}{
		{Checkpoint{Total: 10}, 4, "a checkpoint without a new line is no progress"},
		{Checkpoint{Total: 10, Failed: 1}, 0, "a line that failed is progress too"},
		{Checkpoint{Total: 10, Failed: 1}, 4, "the same counts again are no progress"},
		{Checkpoint{Total: 10, Completed: 1, Failed: 1}, 0, "an answered line is progress"},
	}
	for _, step := range steps {
		mini.HSet(store.jobKey("batch_1"), "attempts", "4")
		_, err := store.Checkpoint(ctx, lease, &step.counts)
		require.NoError(t, err)
		assert.Equal(t, step.want, attemptsOf(t, store), step.why)
	}

	require.NoError(t, store.Release(ctx, lease))
	assert.Equal(t, int64(0), attemptsOf(t, store), "the attempt of this run was taken off already")
}

func TestALateCheckpointChangesNothing(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	older := &Checkpoint{Total: 10, Completed: 2, Segments: []Segment{{ID: "out", Bytes: 20}}, Done: []byte{0b0011}}
	newer := &Checkpoint{Total: 10, Completed: 3, Failed: 1, Segments: []Segment{{ID: "out", Bytes: 30}}, Done: []byte{0b1111}}
	_, err := store.Checkpoint(ctx, lease, newer)
	require.NoError(t, err)
	mini.HSet(store.jobKey("batch_1"), "attempts", "4")

	// The older one got stuck in the network, and arrives after the newer one.
	end, err := store.Checkpoint(ctx, lease, older)
	require.NoError(t, err)
	assert.Empty(t, end)
	saved, err := store.GetCheckpoint(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, newer, saved, "the next run would ask for two lines again")
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 3, 1, 4}, []int64{job.Total, job.Completed, job.Failed, job.Attempts})

	_, err = store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)
	end, err = store.Checkpoint(ctx, lease, older)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, end, "the run learns of a cancel in any case")
}

func TestTransitionFailsABatchWithItsErrors(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	mini.SetTime(time.Unix(3005, 0))
	errs := `[{"code":"too_many_attempts","message":"it kept failing"}]`
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusFailed, map[string]string{"errors": errs}, nil))

	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusFailed, job.Status)
	assert.Equal(t, int64(3005), job.FailedAt)
	assert.Equal(t, []BatchError{{Code: "too_many_attempts", Message: "it kept failing"}}, job.Errors)
	assert.False(t, mini.Exists(store.activeKey()), "a failed batch has no lease")
	assert.False(t, mini.Exists(store.fileRefsKey(job.InputFileID)), "and lets go of its input")
}

func TestTakeoverExpiresQueuedBatchesPastTheirWindow(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	mini.SetTime(time.Unix(4000, 0))
	// batch_1 ran and was handed back, so only a run may end it, with its result files.
	queueJobEnding(t, store, "batch_1", 1000, 5000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), testLease)
	require.NoError(t, err)
	require.NotNil(t, lease)
	require.NoError(t, store.Release(ctx, lease))
	queueJobEnding(t, store, "batch_2", 1001, 5000)
	queueJobEnding(t, store, "batch_3", 1002, 5001)
	queueJobEnding(t, store, "batch_4", 1003, 0)
	queueJobEnding(t, store, "batch_5", 1004, 4999)
	mini.SetTime(time.Unix(5000, 0))

	taken, err := store.Takeover(ctx)
	require.NoError(t, err)
	assert.Zero(t, taken, "no lease ran out")

	want := map[string]Status{
		"batch_1": StatusInProgress,
		"batch_2": StatusExpired,
		"batch_5": StatusExpired,
		// One second is left of its window.
		"batch_3": StatusValidating,
		// A batch without a window never expires.
		"batch_4": StatusValidating,
	}
	for id, status := range want {
		job, err := store.GetJob(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, status, job.Status, id)
	}
	expired, err := store.GetJob(ctx, "batch_2")
	require.NoError(t, err)
	assert.Equal(t, int64(5000), expired.ExpiredAt)
	assert.Zero(t, expired.InProgressAt, "it never ran")
	queued, err := mini.ZMembers(store.queueKey())
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_1", "batch_3", "batch_4"}, queued, "an expired batch leaves the queue")
	held, err := mini.SMembers(store.fileRefsKey(expired.InputFileID))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"batch_1", "batch_3", "batch_4"}, held, "and lets go of its input")
	unstarted, err := mini.ZMembers(store.unstartedKey())
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_3"}, unstarted, "only a batch that never ran and can still expire is left to scan")
}

func TestTakeoverExpiresAQueuedBatchBehindAHundredThatRan(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	mini.SetTime(time.Unix(4000, 0))
	// A hundred batches that ran were handed back, and wait at the front of the queue.
	var leases []*Lease
	for i := range 100 {
		queueJobEnding(t, store, "batch_ran_"+strconv.Itoa(i), int64(1000+i), 9000)
		lease, err := store.Claim(ctx, "pod-a", newFence(), testLease)
		require.NoError(t, err)
		require.NotNil(t, lease)
		leases = append(leases, lease)
	}
	for _, lease := range leases {
		require.NoError(t, store.Release(ctx, lease))
	}
	late := queueJobEnding(t, store, "batch_late", 2000, 5000)
	mini.SetTime(time.Unix(5000, 0))

	// No runner is free, so only the scan can end it, however often the scan runs.
	for range 3 {
		_, err := store.Takeover(ctx)
		require.NoError(t, err)
	}
	assert.Equal(t, StatusExpired, statusOf(t, store, late))
	queued, err := mini.ZMembers(store.queueKey())
	require.NoError(t, err)
	assert.Len(t, queued, 100, "it left the queue, and the batches that ran wait for a runner")
	assert.NotContains(t, queued, late)
	held, err := mini.SIsMember(store.fileRefsKey("file-input-alice"), late)
	require.NoError(t, err)
	assert.False(t, held, "it lets go of its input")
	assert.Equal(t, StatusInProgress, statusOf(t, store, "batch_ran_0"))
}

func TestOneScanExpiresAtMostAHundredBatches(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	mini.SetTime(time.Unix(4000, 0))
	for i := range 101 {
		queueJobEnding(t, store, "batch_"+strconv.Itoa(i), int64(1000+i), 5000)
	}
	mini.SetTime(time.Unix(5000, 0))

	for _, left := range []int64{1, 0} {
		_, err := store.Takeover(ctx)
		require.NoError(t, err)
		queued, err := store.client.ZCard(ctx, store.queueKey()).Result()
		require.NoError(t, err)
		assert.Equal(t, left, queued)
	}
}

func TestABatchThatAnOlderReplicaCancelledStaysCancelled(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	mini.SetTime(time.Unix(4000, 0))
	queueJobEnding(t, store, "batch_1", 1000, 5000)
	// An older replica knows neither this queue nor the expiry index, so its cancel leaves both entries.
	mini.HSet(store.jobKey("batch_1"), "status", string(StatusCancelled))
	mini.SetTime(time.Unix(5000, 0))

	_, err := store.Takeover(ctx)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, statusOf(t, store, "batch_1"), "a batch that ended does not expire")
	assert.False(t, mini.Exists(store.unstartedKey()), "the stale entry is gone")
	lease, err := store.Claim(ctx, "pod-a", newFence(), testLease)
	require.NoError(t, err)
	assert.Nil(t, lease, "and no worker runs it")
	assert.False(t, mini.Exists(store.queueKey()))
}

func TestABatchThatStartsOrEndsLeavesTheExpiryIndex(t *testing.T) {
	cases := []struct {
		name string
		end  func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore)
		want Status
	}{
		{"started", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) {
			lease, err := store.Claim(context.Background(), "pod-a", newFence(), testLease)
			require.NoError(t, err)
			require.NotNil(t, lease)
		}, StatusInProgress},
		{"expired when a runner reached it", func(t *testing.T, mini *miniredis.Miniredis, store *RedisStore) {
			mini.SetTime(time.Unix(5000, 0))
			lease, err := store.Claim(context.Background(), "pod-a", newFence(), testLease)
			require.NoError(t, err)
			require.Nil(t, lease)
		}, StatusExpired},
		{"cancelled while queued", func(t *testing.T, _ *miniredis.Miniredis, store *RedisStore) {
			_, err := store.CancelJob(context.Background(), "alice", "batch_1")
			require.NoError(t, err)
		}, StatusCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mini, store := newTestStore(t)
			mini.SetTime(time.Unix(4000, 0))
			queueJobEnding(t, store, "batch_1", 1000, 5000)
			score, err := mini.ZScore(store.unstartedKey(), "batch_1")
			require.NoError(t, err, "a new batch is in the expiry index")
			require.Equal(t, float64(5000), score, "by the end of its window")

			tc.end(t, mini, store)
			assert.Equal(t, tc.want, statusOf(t, store, "batch_1"))
			assert.False(t, mini.Exists(store.unstartedKey()), "the scan has nothing left to do for it")
		})
	}
}
