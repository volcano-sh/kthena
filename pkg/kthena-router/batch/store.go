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
	"time"
)

// Store keeps the batch records shared between router replicas.
type Store interface {
	// CreateFile stores the record for an uploaded or produced file; a retry of the same ID changes nothing.
	CreateFile(ctx context.Context, file *File) error
	// GetFile returns one file record, or ErrNotFound.
	GetFile(ctx context.Context, id string) (*File, error)
	// DeleteFile marks a file deleted and reports whether its bytes can go now.
	DeleteFile(ctx context.Context, id string) (bool, error)
	// ListFiles returns one page of a tenant's files and whether more follow.
	ListFiles(ctx context.Context, query FileQuery) ([]*File, bool, error)
	// ClaimVolume records volumeID as the volume of these records unless one is recorded, and returns the recorded one.
	ClaimVolume(ctx context.Context, volumeID string) (string, error)
	// CreateJob holds the input file for the batch and queues it in one step; a retry of the same ID changes nothing.
	CreateJob(ctx context.Context, job *Job) error
	// GetJob returns one batch record, or ErrNotFound.
	GetJob(ctx context.Context, id string) (*Job, error)
	// ListJobs pages a tenant's batches, newest first, and answers ErrNotFound for others' cursors.
	ListJobs(ctx context.Context, tenant, after string, limit int) ([]*Job, bool, error)
	// Claim takes the oldest queued batch for holder under fence, or returns nil when none is waiting; a call with the same fence returns the same batch.
	Claim(ctx context.Context, holder, fence string, ttl time.Duration) (*Lease, error)
	// Renew makes the lease of a running batch end ttl from now, or returns ErrNotOwner.
	Renew(ctx context.Context, lease *Lease, ttl time.Duration) error
	// Takeover requeues and counts batches whose lease ran out, and expires queued ones past their window.
	Takeover(ctx context.Context) (int, error)
	// Checkpoint saves how far a run got and returns cancelled, expired, or "" for the run to go on.
	Checkpoint(ctx context.Context, lease *Lease, checkpoint *Checkpoint) (Status, error)
	// GetCheckpoint returns the last checkpoint of a batch, empty when it has none.
	GetCheckpoint(ctx context.Context, id string) (*Checkpoint, error)
	// Transition moves the batch from one status to the next, sets fields and records the result files in the same step; a final status lets go of the input file.
	Transition(ctx context.Context, lease *Lease, from, to Status, fields map[string]string, results []*File) error
	// Release hands a running batch back to the queue at its original place, and gives back its attempt.
	Release(ctx context.Context, lease *Lease) error
	// CancelJob cancels a tenant's batch and returns its new status, or ErrNotFound for another's.
	CancelJob(ctx context.Context, tenant, id string) (Status, error)
}

// FileQuery selects one page of a tenant's files.
type FileQuery struct {
	Tenant    string
	Purpose   string
	After     string
	Limit     int
	Ascending bool
	// Now is when the listing is made, in Unix seconds; files past their expires_at are left out, and zero keeps them all.
	Now int64
}
