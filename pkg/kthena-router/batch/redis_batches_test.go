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
		res, err := claimJobScript.Run(ctx, store.client, []string{store.queueKey(), store.claimedKey("f00d"), store.activeKey()}, store.prefix, "pod-a", "f00d", claimScan, testLease.Milliseconds()).Result()
		require.NoError(t, err)
		return res
	}
	// A reply lost on the way back makes go-redis run the same script again with the same fence.
	assert.Equal(t, "batch_1", claim())
	assert.Equal(t, "batch_1", claim())
	members, err := mini.ZMembers(store.queueKey())
	require.NoError(t, err)
	assert.Equal(t, []string{"batch_2"}, members, "the retry did not take a second batch")
}

func TestProgressIsWrittenOnlyByTheOwner(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)

	end, err := store.Progress(ctx, lease, 10, 4, 1)
	require.NoError(t, err)
	assert.Empty(t, end, "a running batch goes on")
	_, err = store.Progress(ctx, lease, 10, 4, 1)
	require.NoError(t, err, "a retry writes the same counts")
	stale := &Lease{JobID: "batch_1", Holder: "pod-b", Fence: "0123"}
	_, err = store.Progress(ctx, stale, 10, 9, 0)
	assert.ErrorIs(t, err, ErrNotOwner)

	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 4, 1}, []int64{job.Total, job.Completed, job.Failed})
}

func TestALateProgressWriteKeepsTheFinalCounts(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, map[string]string{"total": "10", "completed": "9", "failed": "1"}, nil))

	_, err = store.Progress(ctx, lease, 10, 4, 1)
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
	require.NoError(t, store.Transition(ctx, lease, StatusFinalizing, StatusCompleted, map[string]string{"output_file_id": "file-out", "completed": "3"}, nil))

	got, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCompleted, got.Status)
	assert.Equal(t, int64(5000), got.FinalizingAt)
	assert.Equal(t, int64(5000), got.CompletedAt)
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
	_, err = store.Progress(ctx, lease, 1, 1, 0)
	assert.ErrorIs(t, err, ErrNotOwner, "the old run can no longer write")

	next, err := store.Claim(ctx, "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, "batch_1", next.JobID)
	assert.ErrorIs(t, store.Release(ctx, lease), ErrNotOwner, "the old run cannot hand back a batch it lost")
}

func TestReleaseLeavesAFinishingBatchAlone(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil))

	assert.ErrorIs(t, store.Release(ctx, lease), ErrStatusChanged)
	assert.False(t, mini.Exists(store.queueKey()), "a batch past its lines is not run again")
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

func TestProgressTellsARunItWasCancelled(t *testing.T) {
	_, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	_, err = store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)

	end, err := store.Progress(ctx, lease, 10, 4, 1)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, end, "the run must end the batch cancelled")
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 4, 1}, []int64{job.Total, job.Completed, job.Failed}, "the counts are still written")
	stale := &Lease{JobID: "batch_1", Holder: "pod-b", Fence: "0123"}
	_, err = store.Progress(ctx, stale, 10, 9, 0)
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

func TestProgressTellsARunItsWindowEnded(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)

	mini.SetTime(time.Unix(job.ExpiresAt-1, 0))
	end, err := store.Progress(ctx, lease, 10, 4, 1)
	require.NoError(t, err)
	assert.Empty(t, end, "inside its window the run goes on")

	mini.SetTime(time.Unix(job.ExpiresAt, 0))
	end, err = store.Progress(ctx, lease, 10, 5, 1)
	require.NoError(t, err)
	assert.Equal(t, StatusExpired, end)
	stored, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, []int64{10, 5, 1}, []int64{stored.Total, stored.Completed, stored.Failed}, "the counts are still written")
	assert.Equal(t, StatusInProgress, stored.Status, "the run ends it once its files are built")

	_, err = store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)
	end, err = store.Progress(ctx, lease, 10, 5, 1)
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
	require.NoError(t, store.Transition(ctx, completing, StatusInProgress, StatusCompleted, nil, nil))

	expired, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, int64(5000), expired.ExpiredAt)
	assert.Zero(t, expired.FinalizingAt, "finalizing means the batch ran to its end")
	completed, err := store.GetJob(ctx, "batch_2")
	require.NoError(t, err)
	assert.Equal(t, []int64{5000, 5000}, []int64{completed.FinalizingAt, completed.CompletedAt})
}

func TestTransitionWillNotCompleteABatchPastItsWindow(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	mini.SetTime(time.Unix(job.ExpiresAt, 0))
	result := &File{ID: "file-out", Tenant: "alice", Filename: "batch_1_output.jsonl", Purpose: PurposeBatchOutput, Status: FileProcessed, Bytes: 42, CreatedAt: 3000, ExpiresAt: 4000}

	assert.ErrorIs(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, nil, []*File{result}), ErrExpired)
	assert.False(t, mini.Exists(store.fileKey("file-out")), "a refused step records nothing")
	unchanged, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusInProgress, unchanged.Status)
	assert.Zero(t, unchanged.CompletedAt)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusExpired, nil, []*File{result}), "the run can still end it expired")
}

func TestTransitionRetriedAfterTheWindowKeepsACompletionThatLanded(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	queueJob(t, store, "batch_1", 1000)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	mini.SetTime(time.Unix(job.ExpiresAt-1, 0))
	lease, err := store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, nil, nil))

	// go-redis retries a script whose answer was lost, here after the window closed.
	mini.SetTime(time.Unix(job.ExpiresAt+1, 0))
	require.NoError(t, store.Transition(ctx, lease, StatusInProgress, StatusCompleted, nil, nil), "the retry of a step that landed answers OK")
	done, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Equal(t, job.ExpiresAt-1, done.CompletedAt)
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

func TestRenewKeepsTheLeaseOfABatchThatIsBeingCancelled(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	lease := claimAt(t, mini, store, time.Unix(3000, 0))
	_, err := store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)
	mini.SetTime(time.Unix(3020, 0))

	require.NoError(t, store.Renew(ctx, lease, testLease), "the run still has to end the batch")
	assert.Equal(t, float64(3_050_000), leaseEnd(t, mini, store, "batch_1"))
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
	_, err = store.Progress(ctx, lease, 1, 1, 0)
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

func TestTakeoverKeepsACancellingBatchCancelling(t *testing.T) {
	mini, store := newTestStore(t)
	ctx := context.Background()
	claimAt(t, mini, store, time.Unix(3000, 0))
	_, err := store.CancelJob(ctx, "alice", "batch_1")
	require.NoError(t, err)
	mini.SetTime(time.Unix(3031, 0))

	taken, err := store.Takeover(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, taken)
	job, err := store.GetJob(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, StatusCancelling, job.Status, "the next run ends it")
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
