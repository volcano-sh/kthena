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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	createJobScript     = mustLoadScript("create_job.lua")
	claimJobScript      = mustLoadScript("claim_job.lua")
	checkpointJobScript = mustLoadScript("checkpoint_job.lua")
	transitionJobScript = mustLoadScript("transition_job.lua")
	releaseJobScript    = mustLoadScript("release_job.lua")
	renewJobScript      = mustLoadScript("renew_job.lua")
	takeoverJobScript   = mustLoadScript("takeover_job.lua")
	moveOldQueueScript  = mustLoadScript("move_old_queue.lua")
	cancelJobScript     = mustLoadScript("cancel_job.lua")
)

// claimScan bounds how many queue entries one claim reads past batches that cannot run.
const claimScan = 100

func (s *RedisStore) jobKey(id string) string        { return s.prefix + "job:" + id }
func (s *RedisStore) queueKey() string               { return s.prefix + "queue:v2" }
func (s *RedisStore) activeKey() string              { return s.prefix + "active" }
func (s *RedisStore) unstartedKey() string           { return s.prefix + "unstarted" }
func (s *RedisStore) checkpointKey(id string) string { return s.prefix + "ckpt:" + id }
func (s *RedisStore) claimedKey(fence string) string { return s.prefix + "claimed:" + fence }

// oldQueueKey is the queue of builds without checkpoints, whose workers cannot continue our batches.
func (s *RedisStore) oldQueueKey() string { return s.prefix + "queue" }

// moveOldQueue moves 100 batches of the old queue into ours and gives the waiting ones an expiry entry.
func (s *RedisStore) moveOldQueue(ctx context.Context) error {
	return moveOldQueueScript.Run(ctx, s.client, []string{s.oldQueueKey(), s.queueKey(), s.unstartedKey()}, s.prefix).Err()
}

func (s *RedisStore) batchIndexKey(tenant string) string { return s.prefix + "idx:batches:" + tenant }

// newFence makes the random token of one claim, so a fence is never handed out twice.
func newFence() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic("batch: cannot read randomness: " + err.Error())
	}
	return hex.EncodeToString(buf)
}

// Claim takes the oldest queued batch; a call with the same fence, also a retry, returns the batch that fence already took.
func (s *RedisStore) Claim(ctx context.Context, holder, fence string, ttl time.Duration) (*Lease, error) {
	// What an older build queued moves over first, so the oldest batch of both queues is claimed.
	if err := s.moveOldQueue(ctx); err != nil {
		return nil, err
	}
	id, err := claimJobScript.Run(ctx, s.client, []string{s.queueKey(), s.claimedKey(fence), s.activeKey(), s.unstartedKey()}, s.prefix, holder, fence, claimScan, ttl.Milliseconds()).Text()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Lease{JobID: id, Holder: holder, Fence: fence}, nil
}

// Renew gives the run of lease another ttl before its batch can be taken over.
func (s *RedisStore) Renew(ctx context.Context, lease *Lease, ttl time.Duration) error {
	res, err := renewJobScript.Run(ctx, s.client, []string{s.jobKey(lease.JobID), s.activeKey()}, lease.Fence, lease.JobID, ttl.Milliseconds()).Text()
	return fencedResult(res, err, lease.JobID)
}

// Takeover requeues the batches whose run stopped renewing, and a retry finds them queued.
func (s *RedisStore) Takeover(ctx context.Context) (int, error) {
	// A claim needs a free runner, so the scan moves them too and can expire the ones that wait.
	if err := s.moveOldQueue(ctx); err != nil {
		return 0, err
	}
	return takeoverJobScript.Run(ctx, s.client, []string{s.activeKey(), s.queueKey(), s.unstartedKey()}, s.prefix).Int()
}

// GetCheckpoint reads the last checkpoint, which is empty for a batch that never saved one.
func (s *RedisStore) GetCheckpoint(ctx context.Context, id string) (*Checkpoint, error) {
	raw, err := s.client.HGetAll(ctx, s.checkpointKey(id)).Result()
	if err != nil {
		return nil, err
	}
	checkpoint := &Checkpoint{Total: parseInt(raw["total"]), Completed: parseInt(raw["completed"]), Failed: parseInt(raw["failed"])}
	if len(raw) == 0 {
		return checkpoint, nil
	}
	// A done line read wrongly would be answered twice or never.
	if raw["v"] != recordVersion {
		return nil, fmt.Errorf("batch: the checkpoint of %s has format %q, this replica reads %q", id, raw["v"], recordVersion)
	}
	if err := json.Unmarshal([]byte(raw["segments"]), &checkpoint.Segments); err != nil {
		return nil, fmt.Errorf("batch: the checkpoint of %s cannot be read: %w", id, err)
	}
	if done := raw["done"]; done != "" {
		checkpoint.Done = []byte(done)
	}
	return checkpoint, nil
}

// Checkpoint saves how far the run got and returns the status to end the batch in now, or "" to go on.
func (s *RedisStore) Checkpoint(ctx context.Context, lease *Lease, checkpoint *Checkpoint) (Status, error) {
	segments, err := json.Marshal(checkpoint.Segments)
	if err != nil {
		return "", err
	}
	keys := []string{s.jobKey(lease.JobID), s.checkpointKey(lease.JobID)}
	res, err := checkpointJobScript.Run(ctx, s.client, keys, lease.Fence, checkpoint.Total, checkpoint.Completed, checkpoint.Failed, segments, checkpoint.Done, recordVersion).Text()
	switch {
	case err == nil && res == "CANCELLED":
		return StatusCancelled, nil
	case err == nil && res == "EXPIRED":
		return StatusExpired, nil
	}
	return "", fencedResult(res, err, lease.JobID)
}

// Transition moves the batch of lease from one status to the next and records its result files in the same step; a final status lets go of the input file.
func (s *RedisStore) Transition(ctx context.Context, lease *Lease, from, to Status, fields map[string]string, results []*File) error {
	job, err := s.GetJob(ctx, lease.JobID)
	if err != nil {
		return err
	}
	release := "0"
	if to.terminal() {
		release = "1"
	}
	keys := []string{s.jobKey(lease.JobID), s.fileRefsKey(job.InputFileID), s.fileIndexKey(job.Tenant), s.activeKey()}
	args := []any{lease.Fence, string(from), string(to), to.stampField(), release, lease.JobID}
	for _, file := range results {
		record := s.fileRecord(file)
		keys = append(keys, s.fileKey(file.ID))
		args = append(args, len(record))
		args = append(args, record...)
	}
	for name, value := range fields {
		args = append(args, name, value)
	}
	res, err := transitionJobScript.Run(ctx, s.client, keys, args...).Text()
	return fencedResult(res, err, lease.JobID)
}

// Release hands the running batch of lease back to the queue at its original place.
func (s *RedisStore) Release(ctx context.Context, lease *Lease) error {
	res, err := releaseJobScript.Run(ctx, s.client, []string{s.jobKey(lease.JobID), s.queueKey(), s.activeKey()}, lease.Fence, lease.JobID).Text()
	return fencedResult(res, err, lease.JobID)
}

// CancelJob cancels a tenant's batch and returns its new status, and a retry changes nothing.
func (s *RedisStore) CancelJob(ctx context.Context, tenant, id string) (Status, error) {
	res, err := cancelJobScript.Run(ctx, s.client, []string{s.jobKey(id), s.queueKey(), s.unstartedKey()}, tenant, id, s.prefix).Text()
	if err != nil {
		return "", err
	}
	if res == "NOT_FOUND" {
		return "", ErrNotFound
	}
	return Status(res), nil
}

// fencedResult turns the reply of a fenced script into an error.
func fencedResult(res string, err error, id string) error {
	if err != nil {
		return err
	}
	switch res {
	case "OK":
		return nil
	case "NOT_OWNER":
		return ErrNotOwner
	case "STATUS_CHANGED":
		return ErrStatusChanged
	case "EXPIRED":
		return ErrExpired
	}
	return fmt.Errorf("batch: unexpected reply %q for %s", res, id)
}

// CreateJob holds the input, then queues, indexes and records the batch in one retry-safe step.
func (s *RedisStore) CreateJob(ctx context.Context, job *Job) error {
	if job == nil || job.ID == "" {
		return errors.New("batch: job id is required")
	}
	job.IndexedAt = s.indexTime(job.CreatedAt)
	fields, err := job.toHash()
	if err != nil {
		return err
	}
	keys := []string{s.fileKey(job.InputFileID), s.fileRefsKey(job.InputFileID), s.jobKey(job.ID), s.queueKey(), s.batchIndexKey(job.Tenant), s.unstartedKey()}
	args := append([]any{job.Tenant, job.ID, job.CreatedAt, indexMember(job.IndexedAt, job.ID), job.ExpiresAt}, fields...)
	res, err := createJobScript.Run(ctx, s.client, keys, args...).Text()
	if err != nil {
		return err
	}
	switch res {
	case "OK", "EXISTS":
		return nil
	case "NO_FILE":
		return ErrNoInputFile
	case "NOT_BATCH":
		return ErrNotBatchFile
	}
	return fmt.Errorf("batch: unexpected reply %q when creating %s", res, job.ID)
}

// GetJob returns one batch record.
func (s *RedisStore) GetJob(ctx context.Context, id string) (*Job, error) {
	raw, err := s.client.HGetAll(ctx, s.jobKey(id)).Result()
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, ErrNotFound
	}
	return jobFromHash(raw)
}

// ListJobs returns one page of a tenant's batches, newest first.
func (s *RedisStore) ListJobs(ctx context.Context, tenant, after string, limit int) ([]*Job, bool, error) {
	from := ""
	if after != "" {
		cursor, err := s.GetJob(ctx, after)
		if err != nil {
			return nil, false, err
		}
		if cursor.Tenant != tenant {
			return nil, false, ErrNotFound
		}
		from = indexMember(cursor.IndexedAt, cursor.ID)
	}
	// Batches are never filtered, so only index entries without a record are passed over.
	return readPage(ctx, s, s.batchIndexKey(tenant), from, limit, false, s.getJobs, func(*Job) bool { return true })
}

// getJobs reads the records of index members in one round trip, skipping any that are gone.
func (s *RedisStore) getJobs(ctx context.Context, members []string) ([]*Job, error) {
	if len(members) == 0 {
		return nil, nil
	}
	pipe := s.client.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, 0, len(members))
	for _, member := range members {
		_, id, _ := strings.Cut(member, ":")
		cmds = append(cmds, pipe.HGetAll(ctx, s.jobKey(id)))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	jobs := make([]*Job, 0, len(cmds))
	for _, cmd := range cmds {
		raw := cmd.Val()
		if len(raw) == 0 {
			continue
		}
		job, err := jobFromHash(raw)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

func (j *Job) toHash() ([]any, error) {
	metadata := ""
	if len(j.Metadata) > 0 {
		encoded, err := json.Marshal(j.Metadata)
		if err != nil {
			return nil, err
		}
		metadata = string(encoded)
	}
	return []any{
		"v", recordVersion,
		"id", j.ID,
		"tenant", j.Tenant,
		"subject", j.Subject,
		"status", string(j.Status),
		"endpoint", j.Endpoint,
		"input_file_id", j.InputFileID,
		"completion_window", j.CompletionWindow,
		"metadata", metadata,
		"output_file_id", j.OutputFileID,
		"error_file_id", j.ErrorFileID,
		"total", j.Total,
		"completed", j.Completed,
		"failed", j.Failed,
		"created_at", j.CreatedAt,
		"indexed_at", j.IndexedAt,
		"expires_at", j.ExpiresAt,
		"in_progress_at", j.InProgressAt,
		"finalizing_at", j.FinalizingAt,
		"completed_at", j.CompletedAt,
		"cancelling_at", j.CancellingAt,
		"cancelled_at", j.CancelledAt,
		"expired_at", j.ExpiredAt,
		"holder", j.Holder,
		"fence", j.Fence,
	}, nil
}

func jobFromHash(raw map[string]string) (*Job, error) {
	job := &Job{
		ID:               raw["id"],
		Tenant:           raw["tenant"],
		Subject:          raw["subject"],
		Status:           Status(raw["status"]),
		Endpoint:         raw["endpoint"],
		InputFileID:      raw["input_file_id"],
		CompletionWindow: raw["completion_window"],
		OutputFileID:     raw["output_file_id"],
		ErrorFileID:      raw["error_file_id"],
		Total:            parseInt(raw["total"]),
		Completed:        parseInt(raw["completed"]),
		Failed:           parseInt(raw["failed"]),
		CreatedAt:        parseInt(raw["created_at"]),
		IndexedAt:        parseInt(raw["indexed_at"]),
		ExpiresAt:        parseInt(raw["expires_at"]),
		InProgressAt:     parseInt(raw["in_progress_at"]),
		FinalizingAt:     parseInt(raw["finalizing_at"]),
		CompletedAt:      parseInt(raw["completed_at"]),
		CancellingAt:     parseInt(raw["cancelling_at"]),
		CancelledAt:      parseInt(raw["cancelled_at"]),
		ExpiredAt:        parseInt(raw["expired_at"]),
		FailedAt:         parseInt(raw["failed_at"]),
		Attempts:         parseInt(raw["attempts"]),
		Holder:           raw["holder"],
		Fence:            raw["fence"],
	}
	if value := raw["errors"]; value != "" {
		if err := json.Unmarshal([]byte(value), &job.Errors); err != nil {
			return nil, fmt.Errorf("batch: the errors of %s cannot be read: %w", job.ID, err)
		}
	}
	if value := raw["metadata"]; value != "" {
		if err := json.Unmarshal([]byte(value), &job.Metadata); err != nil {
			return nil, fmt.Errorf("batch: the metadata of %s cannot be read: %w", job.ID, err)
		}
	}
	return job, nil
}
