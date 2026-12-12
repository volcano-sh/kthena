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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
)

const (
	batchesPath = "/v1/batches"
	// chatCompletions is the only endpoint a batch can target so far.
	chatCompletions  = "/v1/chat/completions"
	completionWindow = "24h"
	batchWindow      = 24 * time.Hour
	maxCreateBody    = 1 << 20
	maxMetadata      = 16
	maxMetadataKey   = 64
	maxMetadataValue = 512
)

type createBatchRequest struct {
	InputFileID      string            `json:"input_file_id"`
	Endpoint         string            `json:"endpoint"`
	CompletionWindow string            `json:"completion_window"`
	Metadata         map[string]string `json:"metadata"`
}

func (s *Service) serveBatches(c *gin.Context) {
	method := c.Request.Method
	rest := strings.Trim(strings.TrimPrefix(c.Request.URL.Path, batchesPath), "/")
	id, action, nested := strings.Cut(rest, "/")
	switch {
	case rest == "" && method == http.MethodPost:
		s.createBatch(c)
	case rest == "" && method == http.MethodGet:
		s.listBatches(c)
	case rest != "" && !nested && method == http.MethodGet:
		s.getBatch(c, id)
	case nested && action == "cancel" && method == http.MethodPost:
		s.cancelBatch(c, id)
	default:
		fail(c, http.StatusNotFound, errInvalidRequest, "", "unknown route "+method+" "+c.Request.URL.Path)
	}
}

func (s *Service) createBatch(c *gin.Context) {
	// Without its Gateway listener a line would skip the namespace check that requests through a Gateway get.
	if s.config.GatewayAPI {
		fail(c, http.StatusBadRequest, errInvalidRequest, "", "batches are not supported in Gateway API mode yet")
		return
	}
	request, param, message, status := s.readCreateRequest(c)
	if message == "" {
		param, message = checkCreateRequest(request)
		status = http.StatusBadRequest
	}
	if message != "" {
		fail(c, status, errInvalidRequest, param, message)
		return
	}
	now := s.now()
	job := &Job{
		ID:               s.newID("batch_"),
		Tenant:           tenantOf(c),
		Subject:          c.GetString(common.UserIdKey),
		Status:           StatusValidating,
		Endpoint:         request.Endpoint,
		InputFileID:      request.InputFileID,
		CompletionWindow: request.CompletionWindow,
		Metadata:         request.Metadata,
		CreatedAt:        now.Unix(),
		ExpiresAt:        now.Add(batchWindow).Unix(),
	}
	err := s.createJob(c.Request.Context(), job)
	switch {
	case errors.Is(err, ErrNoInputFile):
		fail(c, http.StatusBadRequest, errInvalidRequest, "input_file_id", "no such file: "+request.InputFileID)
	case errors.Is(err, ErrNotBatchFile):
		fail(c, http.StatusBadRequest, errInvalidRequest, "input_file_id", "the input file must have purpose "+PurposeBatch)
	case err != nil:
		unavailable(c, "cannot record the batch", err)
	default:
		c.JSON(http.StatusOK, batchObject(job))
	}
}

// createJob records the batch; a write whose answer was lost is looked up, so a retry by the client does not run it twice.
func (s *Service) createJob(ctx context.Context, job *Job) error {
	err := s.store.CreateJob(ctx, job)
	if err == nil || errors.Is(err, ErrNoInputFile) || errors.Is(err, ErrNotBatchFile) {
		return err
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	if stored, lookupErr := s.store.GetJob(settle, job.ID); lookupErr == nil && stored.Tenant == job.Tenant {
		return nil
	}
	return err
}

// readCreateRequest decodes exactly one JSON object with known parameters, and says what is wrong otherwise.
func (s *Service) readCreateRequest(c *gin.Context) (*createBatchRequest, string, string, int) {
	// A body that sends nothing for a while is cut off, as an upload is.
	body := &stallGuard{ReadCloser: http.MaxBytesReader(c.Writer, c.Request.Body, maxCreateBody), rc: http.NewResponseController(c.Writer), idle: s.uploadIdle}
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	request := &createBatchRequest{}
	err := decoder.Decode(request)
	if err == nil {
		// Raw bytes take any second value, so unknown fields in it are not reported as parameters.
		var extra json.RawMessage
		if err = decoder.Decode(&extra); err == nil {
			err = errors.New("the body holds more than one JSON value")
		} else if err == io.EOF {
			err = nil
		}
	}
	var tooBig *http.MaxBytesError
	switch {
	case err == nil:
		return request, "", "", 0
	case errors.Is(err, os.ErrDeadlineExceeded):
		return nil, "", "the request stopped sending data", http.StatusRequestTimeout
	case errors.As(err, &tooBig):
		return nil, "", "the request body is larger than " + strconv.Itoa(maxCreateBody) + " bytes", http.StatusRequestEntityTooLarge
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		name := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		return nil, name, "unknown parameter: " + name, http.StatusBadRequest
	default:
		return nil, "", "the request body must be one JSON object with the batch parameters: " + err.Error(), http.StatusBadRequest
	}
}

// checkCreateRequest applies the OpenAI limits; metadata is counted in characters, as the OpenAI API states it.
func checkCreateRequest(request *createBatchRequest) (string, string) {
	switch {
	case request.InputFileID == "":
		return "input_file_id", "input_file_id is required"
	case request.Endpoint != chatCompletions:
		return "endpoint", "endpoint must be " + chatCompletions + ", the only endpoint batches support so far"
	case request.CompletionWindow != completionWindow:
		return "completion_window", "completion_window must be " + completionWindow
	case len(request.Metadata) > maxMetadata:
		return "metadata", "metadata may hold at most " + strconv.Itoa(maxMetadata) + " pairs"
	}
	for key, value := range request.Metadata {
		if utf8.RuneCountInString(key) > maxMetadataKey {
			return "metadata", "metadata keys may be at most " + strconv.Itoa(maxMetadataKey) + " characters"
		}
		if utf8.RuneCountInString(value) > maxMetadataValue {
			return "metadata", "metadata values may be at most " + strconv.Itoa(maxMetadataValue) + " characters"
		}
	}
	return "", ""
}

func (s *Service) getBatch(c *gin.Context, id string) {
	job, err := s.store.GetJob(c.Request.Context(), id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		unavailable(c, "cannot read the batch", err)
		return
	}
	if err != nil || job.Tenant != tenantOf(c) {
		fail(c, http.StatusNotFound, errInvalidRequest, "id", "no such batch: "+id)
		return
	}
	c.JSON(http.StatusOK, batchObject(job))
}

// cancelBatch cancels the caller's batch: at once if it never ran, within seconds if it is running.
func (s *Service) cancelBatch(c *gin.Context, id string) {
	status, err := s.store.CancelJob(c.Request.Context(), tenantOf(c), id)
	if errors.Is(err, ErrNotFound) {
		fail(c, http.StatusNotFound, errInvalidRequest, "id", "no such batch: "+id)
		return
	}
	if err != nil {
		unavailable(c, "cannot cancel the batch", err)
		return
	}
	if status != StatusCancelling && status != StatusCancelled {
		fail(c, http.StatusBadRequest, errInvalidRequest, "", "cannot cancel a batch that is "+string(status))
		return
	}
	s.getBatch(c, id)
}

// listBatches answers one page of the caller's batches, newest first (OpenAI's list has no set order).
func (s *Service) listBatches(c *gin.Context) {
	limit, ok := pageLimit(c)
	if !ok {
		return
	}
	jobs, more, err := s.store.ListJobs(c.Request.Context(), tenantOf(c), c.Query("after"), limit)
	if errors.Is(err, ErrNotFound) {
		fail(c, http.StatusBadRequest, errInvalidRequest, "after", "unknown cursor")
		return
	}
	if err != nil {
		unavailable(c, "cannot list batches right now", err)
		return
	}
	data := make([]gin.H, 0, len(jobs))
	for _, job := range jobs {
		data = append(data, batchObject(job))
	}
	c.JSON(http.StatusOK, listObject(data, more))
}

// batchObject is the OpenAI batch object; a field that is not set yet is null rather than missing.
func batchObject(job *Job) gin.H {
	out := gin.H{
		"id":                job.ID,
		"object":            "batch",
		"endpoint":          job.Endpoint,
		"model":             nil,
		"errors":            nil,
		"input_file_id":     job.InputFileID,
		"completion_window": job.CompletionWindow,
		"status":            string(job.Status),
		"output_file_id":    orNull(job.OutputFileID),
		"error_file_id":     orNull(job.ErrorFileID),
		"created_at":        job.CreatedAt,
		"in_progress_at":    orNull(job.InProgressAt),
		"expires_at":        orNull(job.ExpiresAt),
		"finalizing_at":     orNull(job.FinalizingAt),
		"completed_at":      orNull(job.CompletedAt),
		"failed_at":         orNull(job.FailedAt),
		"expired_at":        orNull(job.ExpiredAt),
		"cancelling_at":     orNull(job.CancellingAt),
		"cancelled_at":      orNull(job.CancelledAt),
		"request_counts":    gin.H{"total": job.Total, "completed": job.Completed, "failed": job.Failed},
		"usage":             nil,
		"metadata":          nil,
	}
	if len(job.Metadata) > 0 {
		out["metadata"] = job.Metadata
	}
	if len(job.Errors) > 0 {
		out["errors"] = gin.H{"object": "list", "data": job.Errors}
	}
	return out
}

// orNull turns the zero value of a field into null.
func orNull[T comparable](value T) any {
	var zero T
	if value == zero {
		return nil
	}
	return value
}
