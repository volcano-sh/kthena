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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeModel answers every line it is sent and remembers them.
type fakeModel struct {
	mu       sync.Mutex
	requests []*Request
	answer   func(ctx context.Context, request *Request) *Response
}

func (m *fakeModel) Dispatch(ctx context.Context, request *Request) *Response {
	m.mu.Lock()
	m.requests = append(m.requests, request)
	m.mu.Unlock()
	if m.answer != nil {
		return m.answer(ctx, request)
	}
	return &Response{StatusCode: http.StatusOK, Body: []byte(`{"echo":` + string(request.Body) + `}`)}
}

func (m *fakeModel) sent() []*Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*Request(nil), m.requests...)
}

type runFixture struct {
	mini  *miniredis.Miniredis
	store *RedisStore
	files *FSStore
	root  string
	exec  *executor
	model *fakeModel
}

func newRunFixture(t *testing.T) *runFixture {
	t.Helper()
	mini, store := newTestStore(t)
	files, root := newTestFileStore(t)
	model := &fakeModel{}
	exec := newExecutor(store, files, model)
	exec.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	return &runFixture{mini: mini, store: store, files: files, root: root, exec: exec, model: model}
}

// claimBatch uploads input as alice's file, creates a batch on it and claims it.
func (f *runFixture) claimBatch(t *testing.T, input string) (*Job, *Lease) {
	t.Helper()
	ctx := context.Background()
	tenant := tenantID("", "alice")
	written, err := f.files.Create(ctx, tenant, "file-input", strings.NewReader(input), 0)
	require.NoError(t, err)
	require.NoError(t, f.store.CreateFile(ctx, &File{ID: "file-input", Tenant: tenant, Purpose: PurposeBatch, Status: FileProcessed, Bytes: written, CreatedAt: 1000}))
	job := newJob("batch_1", tenant, "file-input")
	require.NoError(t, f.store.CreateJob(ctx, job))
	lease, err := f.store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	return job, lease
}

func (f *runFixture) job(t *testing.T) *Job {
	t.Helper()
	job, err := f.store.GetJob(context.Background(), "batch_1")
	require.NoError(t, err)
	return job
}

// resultLines reads a published result file as JSON objects.
func (f *runFixture) resultLines(t *testing.T, id string) []map[string]any {
	t.Helper()
	return resultLinesOf(t, f.files, id)
}

// resultLinesOf reads one of alice's result files as JSON objects.
func resultLinesOf(t *testing.T, files FileStore, id string) []map[string]any {
	t.Helper()
	if id == "" {
		return nil
	}
	file, err := files.Open(context.Background(), tenantID("", "alice"), id)
	require.NoError(t, err)
	defer file.Close()
	var lines []map[string]any
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := map[string]any{}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line), scanner.Text())
		lines = append(lines, line)
	}
	require.NoError(t, scanner.Err())
	return lines
}

func chat(customID string) string {
	return `{"custom_id":"` + customID + `","method":"POST","url":"/v1/chat/completions","body":{"model":"m","messages":[{"role":"user","content":"` + customID + `"}]}}` + "\n"
}

func TestRunAnswersEveryLineExactlyOnce(t *testing.T) {
	f := newRunFixture(t)
	f.model.answer = func(_ context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"bad"`) {
			return &Response{StatusCode: http.StatusBadRequest, Body: []byte(`{"error":{"message":"no"}}`)}
		}
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{"id":"chatcmpl-1"}`)}
	}
	job, lease := f.claimBatch(t, chat("a")+chat("bad")+chat("c"))
	require.NoError(t, f.exec.run(context.Background(), lease))

	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Equal(t, []int64{3, 2, 1}, []int64{done.Total, done.Completed, done.Failed})
	assert.NotZero(t, done.FinalizingAt)
	assert.NotZero(t, done.CompletedAt)
	output := f.resultLines(t, done.OutputFileID)
	errorLines := f.resultLines(t, done.ErrorFileID)
	require.Len(t, output, 2)
	require.Len(t, errorLines, 1)
	seen := map[any]int{}
	for _, line := range append(output, errorLines...) {
		seen[line["custom_id"]]++
	}
	assert.Equal(t, map[any]int{"a": 1, "bad": 1, "c": 1}, seen, "every custom_id appears once across both files")

	answered := output[0]
	assert.Nil(t, answered["error"])
	response := answered["response"].(map[string]any)
	assert.Equal(t, float64(200), response["status_code"])
	assert.Equal(t, answered["id"], response["request_id"])
	assert.True(t, strings.HasPrefix(answered["id"].(string), "batch_req_"))
	assert.Equal(t, map[string]any{"id": "chatcmpl-1"}, response["body"])
	refused := errorLines[0]
	assert.Nil(t, refused["error"], "a line the model answered keeps that answer, even in the error file")
	assert.Equal(t, float64(400), refused["response"].(map[string]any)["status_code"])

	for _, id := range []string{done.OutputFileID, done.ErrorFileID} {
		record, err := f.store.GetFile(context.Background(), id)
		require.NoError(t, err)
		assert.Equal(t, PurposeBatchOutput, record.Purpose)
		assert.Equal(t, job.Tenant, record.Tenant)
		assert.Equal(t, FileProcessed, record.Status)
		assert.Equal(t, int64(1_800_000_000+30*24*3600), record.ExpiresAt, "result files expire after 30 days")
		assert.True(t, strings.HasPrefix(id, "file-"), id)
	}
	assert.False(t, f.mini.Exists(f.store.fileRefsKey("file-input")), "a finished batch lets go of its input")
}

func TestRunSendsEachLineAsTheBatchOwner(t *testing.T) {
	f := newRunFixture(t)
	job, lease := f.claimBatch(t, chat("a"))
	require.NoError(t, f.exec.run(context.Background(), lease))

	sent := f.model.sent()
	require.Len(t, sent, 1)
	request := sent[0]
	assert.Equal(t, "batch_1", request.JobID)
	assert.Equal(t, chatCompletions, request.Endpoint)
	assert.Equal(t, "user-"+job.Tenant, request.Subject)
	assert.JSONEq(t, `{"model":"m","messages":[{"role":"user","content":"a"}]}`, string(request.Body), "the body is sent as the line wrote it")
	assert.True(t, strings.HasPrefix(request.RequestID, "batch_req_"))
	assert.Equal(t, request.RequestID, f.resultLines(t, f.job(t).OutputFileID)[0]["id"], "the result line names the request that was sent")
}

func TestRunTurnsBadLinesIntoErrorLines(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		customID any
		code     string
		message  string
	}{
		{"not JSON", "not json", nil, "invalid_request", "not a JSON object"},
		{"an array", `[1,2]`, nil, "invalid_request", "not a JSON object"},
		{"no custom_id", `{"method":"POST","url":"/v1/chat/completions","body":{}}`, nil, "invalid_request", "custom_id is required"},
		{"another method", `{"custom_id":"x","method":"GET","url":"/v1/chat/completions","body":{}}`, "x", "invalid_request", "method must be POST"},
		{"another url", `{"custom_id":"x","method":"POST","url":"/v1/embeddings","body":{}}`, "x", "invalid_request", "url must be /v1/chat/completions"},
		{"a body that is not an object", `{"custom_id":"x","method":"POST","url":"/v1/chat/completions","body":[1]}`, "x", "invalid_request", "body must be a JSON object"},
		{"no body", `{"custom_id":"x","method":"POST","url":"/v1/chat/completions"}`, "x", "invalid_request", "body must be a JSON object"},
		{"streaming", `{"custom_id":"x","method":"POST","url":"/v1/chat/completions","body":{"stream":true}}`, "x", "invalid_request", "cannot stream"},
		{"streaming beside a Stream key", `{"custom_id":"x","method":"POST","url":"/v1/chat/completions","body":{"stream":true,"Stream":false}}`, "x", "invalid_request", "cannot stream"},
		{"stream that is not a boolean", `{"custom_id":"x","method":"POST","url":"/v1/chat/completions","body":{"stream":"true"}}`, "x", "invalid_request", "cannot stream"},
		{"too long", `{"custom_id":"x","method":"POST","url":"/v1/chat/completions","body":{"p":"` + strings.Repeat("a", 200) + `"}}`, nil, "line_too_long", "longer than 150 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			f.exec.maxLine = 150
			_, lease := f.claimBatch(t, tc.line+"\n"+chat("ok"))
			require.NoError(t, f.exec.run(context.Background(), lease))

			done := f.job(t)
			assert.Equal(t, []int64{2, 1, 1}, []int64{done.Total, done.Completed, done.Failed})
			errorLines := f.resultLines(t, done.ErrorFileID)
			require.Len(t, errorLines, 1)
			assert.Equal(t, tc.customID, errorLines[0]["custom_id"])
			assert.Nil(t, errorLines[0]["response"], "a bad line is never sent")
			failure := errorLines[0]["error"].(map[string]any)
			assert.Equal(t, tc.code, failure["code"])
			assert.Contains(t, failure["message"], tc.message)
			assert.Len(t, f.model.sent(), 1, "only the good line reached the model")
		})
	}
}

// The router streams only when the exact key stream is true, so the check reads that key and no other.
func TestRunSendsLinesThatDoNotStream(t *testing.T) {
	for _, body := range []string{`{"stream":false}`, `{"stream":null}`, `{"Stream":true}`} {
		t.Run(body, func(t *testing.T) {
			f := newRunFixture(t)
			_, lease := f.claimBatch(t, `{"custom_id":"x","method":"POST","url":"/v1/chat/completions","body":`+body+`}`+"\n")
			require.NoError(t, f.exec.run(context.Background(), lease))
			assert.Equal(t, int64(1), f.job(t).Completed)
		})
	}
}

func TestRunSkipsBlankLinesAndAByteOrderMark(t *testing.T) {
	f := newRunFixture(t)
	input := "\xEF\xBB\xBF" + strings.TrimSuffix(chat("a"), "\n") + "\r\n\n   \r\n" + strings.TrimSuffix(chat("b"), "\n")
	_, lease := f.claimBatch(t, input)
	require.NoError(t, f.exec.run(context.Background(), lease))

	done := f.job(t)
	assert.Equal(t, []int64{2, 2, 0}, []int64{done.Total, done.Completed, done.Failed}, "a last line without a newline still counts")
	assert.Empty(t, done.ErrorFileID, "no error file when nothing failed")
	assert.Equal(t, 4, f.storedBytes(t), "the input, the run's two segments and one result file: no empty error file")
}

func TestRunMarksAnswersThatCannotBeKept(t *testing.T) {
	f := newRunFixture(t)
	f.model.answer = func(_ context.Context, request *Request) *Response {
		switch {
		case strings.Contains(string(request.Body), `"big"`):
			return &Response{StatusCode: http.StatusOK, Err: ErrResponseTooLarge}
		case strings.Contains(string(request.Body), `"lost"`):
			return &Response{Err: errors.New("connection reset")}
		case strings.Contains(string(request.Body), `"nil"`):
			return nil
		}
		return &Response{StatusCode: http.StatusBadGateway, Body: []byte("upstream says no")}
	}
	_, lease := f.claimBatch(t, chat("big")+chat("lost")+chat("nil")+chat("text"))
	require.NoError(t, f.exec.run(context.Background(), lease))

	byID := map[any]map[string]any{}
	for _, line := range f.resultLines(t, f.job(t).ErrorFileID) {
		byID[line["custom_id"]] = line
	}
	require.Len(t, byID, 4)
	assert.Equal(t, "response_too_large", byID["big"]["error"].(map[string]any)["code"])
	assert.Equal(t, "request_failed", byID["lost"]["error"].(map[string]any)["code"])
	assert.Contains(t, byID["lost"]["error"].(map[string]any)["message"], "connection reset")
	assert.Equal(t, "request_failed", byID["nil"]["error"].(map[string]any)["code"])
	assert.Equal(t, "upstream says no", byID["text"]["response"].(map[string]any)["body"], "a body that is not JSON is kept as a string")
}

func TestRunKeepsAtMostConcurrencyLinesInFlight(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 3
	var inFlight, most atomic.Int32
	f.model.answer = func(context.Context, *Request) *Response {
		now := inFlight.Add(1)
		for {
			seen := most.Load()
			if now <= seen || most.CompareAndSwap(seen, now) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		inFlight.Add(-1)
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
	}
	var input strings.Builder
	for i := 0; i < 40; i++ {
		input.WriteString(chat(fmt.Sprintf("q%d", i)))
	}
	_, lease := f.claimBatch(t, input.String())
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Equal(t, int64(40), f.job(t).Completed)
	assert.LessOrEqual(t, most.Load(), int32(3))
	assert.Greater(t, most.Load(), int32(1), "lines are sent side by side")
}

func TestRunShowsProgressWhileItRuns(t *testing.T) {
	f := newRunFixture(t)
	f.exec.progressEvery = 2
	f.exec.concurrency = 1
	reached := make(chan struct{})
	release := make(chan struct{})
	f.model.answer = func(_ context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"q4"`) {
			close(reached)
			<-release
		}
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
	}
	_, lease := f.claimBatch(t, chat("q0")+chat("q1")+chat("q2")+chat("q3")+chat("q4")+chat("q5"))
	finished := make(chan error, 1)
	go func() { finished <- f.exec.run(context.Background(), lease) }()
	<-reached
	// The fifth line is held, so the counts stop at four lines done.
	require.Eventually(t, func() bool { return f.job(t).Completed == 4 }, 5*time.Second, 5*time.Millisecond, "the counts move while the batch runs")
	running := f.job(t)
	close(release)
	require.NoError(t, <-finished)
	assert.Equal(t, StatusInProgress, running.Status)
	assert.Equal(t, int64(6), running.Total, "the total is known before the first line runs")
}

func TestABatchShowsItsTotalBeforeALineIsDone(t *testing.T) {
	f := newRunFixture(t)
	f.model.answer = hang
	_, lease := f.claimBatch(t, chat("a")+chat("b"))
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	finished := f.runInBackground(ctx, lease)
	require.Eventually(t, func() bool { return f.job(t).Total == 2 }, eventually, time.Millisecond)
	stop()
	require.ErrorIs(t, waitForRun(t, finished), context.Canceled)
}

func TestRunThatIsStoppedPublishesNothing(t *testing.T) {
	f := newRunFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.model.answer = func(ctx context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"q2"`) {
			cancel()
		}
		<-ctx.Done()
		return &Response{Err: ctx.Err()}
	}
	_, lease := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3"))
	err := f.exec.run(ctx, lease)
	require.ErrorIs(t, err, context.Canceled)

	job := f.job(t)
	assert.Equal(t, StatusInProgress, job.Status, "the worker hands the batch back")
	assert.Empty(t, job.OutputFileID)
	assert.Empty(t, job.ErrorFileID)
	assert.Equal(t, 3, f.storedBytes(t), "the input and the run's two segments: no result and no temporary file")
}

// brokenVolume cannot start a new file.
type brokenVolume struct{ FileStore }

func (brokenVolume) NewWriter(context.Context, string, string) (FileWriter, error) {
	return nil, errors.New("read-only file system")
}

func (brokenVolume) Append(context.Context, string, string) (AppendFile, error) {
	return nil, errors.New("read-only file system")
}

func TestRunFailsWhenTheVolumeCannotTakeResults(t *testing.T) {
	f := newRunFixture(t)
	_, lease := f.claimBatch(t, chat("a"))
	f.exec.files = brokenVolume{f.files}
	require.Error(t, f.exec.run(context.Background(), lease))
	assert.Equal(t, StatusInProgress, f.job(t).Status)
	assert.Empty(t, f.model.sent(), "nothing is sent when its answer cannot be kept")
}

func TestRunByARunThatLostTheBatchChangesNothing(t *testing.T) {
	f := newRunFixture(t)
	_, lease := f.claimBatch(t, chat("a"))
	stale := &Lease{JobID: lease.JobID, Holder: "pod-b", Fence: "0123"}
	require.ErrorIs(t, f.exec.run(context.Background(), stale), ErrNotOwner)
	assert.Empty(t, f.model.sent())
	assert.Equal(t, int64(0), f.job(t).Total)
}

func TestRunLineLimitIsExact(t *testing.T) {
	line := strings.TrimSuffix(chat("edge"), "\n")
	cases := []struct {
		name  string
		limit int64
		ends  string
		fits  bool
	}{
		{"at the limit with CRLF", int64(len(line)), "\r\n", true},
		{"at the limit without a line break", int64(len(line)), "", true},
		{"one byte over with LF", int64(len(line)) - 1, "\n", false},
		{"one byte over with CRLF", int64(len(line)) - 1, "\r\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			f.exec.maxLine = tc.limit
			_, lease := f.claimBatch(t, line+tc.ends)
			require.NoError(t, f.exec.run(context.Background(), lease))
			done := f.job(t)
			if tc.fits {
				assert.Equal(t, int64(1), done.Completed, "the line break does not count toward the limit")
				return
			}
			require.Equal(t, int64(1), done.Failed)
			assert.Equal(t, "line_too_long", f.resultLines(t, done.ErrorFileID)[0]["error"].(map[string]any)["code"])
		})
	}
}

// shutdownOnPublish starts the shutdown the moment the result files are recorded.
type shutdownOnPublish struct {
	Store
	stop context.CancelFunc
}

func (s shutdownOnPublish) Transition(ctx context.Context, lease *Lease, from, to Status, fields map[string]string, results []*File) error {
	s.stop()
	return s.Store.Transition(ctx, lease, from, to, fields, results)
}

func TestAShutdownWhilePublishingStillFinishesTheBatch(t *testing.T) {
	f := newRunFixture(t)
	_, lease := f.claimBatch(t, chat("a"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.exec.store = shutdownOnPublish{Store: f.store, stop: cancel}
	require.NoError(t, f.exec.run(ctx, lease))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status, "answers that are already paid for are published, not thrown away")
	assert.Len(t, f.resultLines(t, done.OutputFileID), 1)
}

// stepStore counts transitions and can fail the final one, after running it or with failFinal instead of running it.
type stepStore struct {
	Store
	steps          atomic.Int32
	failFinalizing error
	failFinal      error
	landThenFail   bool
}

func (s *stepStore) Transition(ctx context.Context, lease *Lease, from, to Status, fields map[string]string, results []*File) error {
	s.steps.Add(1)
	if to == StatusCompleted && s.landThenFail {
		_ = s.Store.Transition(ctx, lease, from, to, fields, results)
		return errors.New("i/o timeout")
	}
	if to == StatusCompleted && s.failFinal != nil {
		return s.failFinal
	}
	if to == StatusFinalizing && s.failFinalizing != nil {
		return s.failFinalizing
	}
	return s.Store.Transition(ctx, lease, from, to, fields, results)
}

func TestRunFinishesTheBatchInTwoSteps(t *testing.T) {
	f := newRunFixture(t)
	steps := &stepStore{Store: f.store}
	f.exec.store = steps
	_, lease := f.claimBatch(t, chat("a"))
	require.NoError(t, f.exec.run(context.Background(), lease))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Equal(t, int32(2), steps.steps.Load(), "finalizing once every line is done, completed once the files are built")
	assert.NotZero(t, done.FinalizingAt)
}

// answerOKOrBad answers a line 400 when its prompt is "bad", so a run fills both result files.
func answerOKOrBad(_ context.Context, request *Request) *Response {
	if strings.Contains(string(request.Body), `"bad"`) {
		return &Response{StatusCode: http.StatusBadRequest, Body: []byte(`{}`)}
	}
	return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
}

func TestAPublishWhoseLastStepFailsCanBeHandedBack(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		bytesLeft int
		because   string
	}{
		{"a refused step", ErrNotOwner, 3, "a refused step never lands, so only the input and the segments are left"},
		{"a step whose answer was lost", errors.New("i/o timeout"), 5, "the step may still land, so the bytes it would point at stay"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			f.exec.store = &stepStore{Store: f.store, failFinal: tc.err}
			f.model.answer = answerOKOrBad
			_, lease := f.claimBatch(t, chat("ok")+chat("bad"))
			require.Error(t, f.exec.run(context.Background(), lease))
			assert.Equal(t, StatusFinalizing, f.job(t).Status)
			assert.Empty(t, f.listedResults(t), "no result file of a batch that is not completed can be listed")
			assert.Equal(t, tc.bytesLeft, f.storedBytes(t), tc.because)
			assert.NoError(t, f.store.Release(context.Background(), lease), "the worker can hand it back")
		})
	}
}

func TestAFinalStepWhoseAnswerWasLostStillCounts(t *testing.T) {
	f := newRunFixture(t)
	f.exec.store = &stepStore{Store: f.store, landThenFail: true}
	_, lease := f.claimBatch(t, chat("a"))
	require.NoError(t, f.exec.run(context.Background(), lease), "a batch finished under this fence is published")
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Equal(t, []string{done.OutputFileID}, f.listedResults(t))
}

func TestRunFailsALineWhoseAnswerIsNotJSON(t *testing.T) {
	f := newRunFixture(t)
	f.model.answer = func(context.Context, *Request) *Response {
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{"id":"chatcmpl-1","choi`)}
	}
	_, lease := f.claimBatch(t, chat("a"))
	require.NoError(t, f.exec.run(context.Background(), lease))
	done := f.job(t)
	assert.Equal(t, []int64{1, 0, 1}, []int64{done.Total, done.Completed, done.Failed}, "a cut-off answer is not a success")
	failed := f.resultLines(t, done.ErrorFileID)
	require.Len(t, failed, 1)
	assert.Equal(t, "invalid_response", failed[0]["error"].(map[string]any)["code"])
}

// flakyCheckpoints fails the second and third checkpoint of a run, written while it sends lines.
type flakyCheckpoints struct {
	Store
	calls atomic.Int32
}

func (s *flakyCheckpoints) Checkpoint(ctx context.Context, lease *Lease, checkpoint *Checkpoint) (Status, error) {
	if n := s.calls.Add(1); n == 2 || n == 3 {
		return "", errors.New("i/o timeout")
	}
	return s.Store.Checkpoint(ctx, lease, checkpoint)
}

func TestRunKeepsGoingWhenACheckpointCannotBeWritten(t *testing.T) {
	f := newRunFixture(t)
	checkpoints := &flakyCheckpoints{Store: f.store}
	f.exec.store = checkpoints
	f.exec.progressEvery = 1
	f.exec.concurrency = 1
	_, lease := f.claimBatch(t, chat("a")+chat("b")+chat("c"))
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Greater(t, checkpoints.calls.Load(), int32(3), "the run went on past the checkpoints that failed")
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status, "the answers are kept and published")
	assert.ElementsMatch(t, []any{"a", "b", "c"}, customIDs(f.resultLines(t, done.OutputFileID)))
}

func (f *runFixture) listedResults(t *testing.T) []string {
	t.Helper()
	files, _, err := f.store.ListFiles(context.Background(), FileQuery{Tenant: tenantID("", "alice"), Purpose: PurposeBatchOutput, Limit: 10})
	require.NoError(t, err)
	return idsOf(files)
}

func (f *runFixture) storedBytes(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.root, tenantID("", "alice")))
	require.NoError(t, err)
	return len(entries)
}

// secondCommitFails makes the second result file of a run fail to commit.
type secondCommitFails struct {
	FileStore
	writers atomic.Int32
}

type failingCommit struct{ FileWriter }

func (w failingCommit) Commit() (int64, error) {
	w.FileWriter.Abort()
	return 0, errors.New("no space left on device")
}

func (v *secondCommitFails) NewWriter(ctx context.Context, tenant, id string) (FileWriter, error) {
	writer, err := v.FileStore.NewWriter(ctx, tenant, id)
	if err == nil && v.writers.Add(1) == 2 {
		return failingCommit{writer}, nil
	}
	return writer, err
}

func TestAFailedCommitRemovesTheOtherResultFile(t *testing.T) {
	f := newRunFixture(t)
	f.exec.files = &secondCommitFails{FileStore: f.files}
	f.model.answer = answerOKOrBad
	_, lease := f.claimBatch(t, chat("ok")+chat("bad"))
	require.Error(t, f.exec.run(context.Background(), lease))
	assert.Empty(t, f.listedResults(t))
	assert.Equal(t, 3, f.storedBytes(t), "the output file already committed is removed too, and the segments stay")
}

func TestRunAcceptsAByteOrderMarkBeforeAFirstLineAtTheLimit(t *testing.T) {
	f := newRunFixture(t)
	line := strings.TrimSuffix(chat("edge"), "\n")
	f.exec.maxLine = int64(len(line))
	_, lease := f.claimBatch(t, "\xEF\xBB\xBF"+line+"\n"+line+"\n")
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Equal(t, int64(2), f.job(t).Completed, "the mark does not count toward the first line")
}

const cancelledMessage = "This request could not be executed before the batch was cancelled."

// customIDs lists the custom_id of each result line.
func customIDs(lines []map[string]any) []any {
	ids := make([]any, 0, len(lines))
	for _, line := range lines {
		ids = append(ids, line["custom_id"])
	}
	return ids
}

// assertUnfinished checks that every line says it never ran because the batch ended early with code.
func assertUnfinished(t *testing.T, lines []map[string]any, code, message string) {
	t.Helper()
	for _, line := range lines {
		assert.Nil(t, line["response"])
		assert.Equal(t, map[string]any{"code": code, "message": message}, line["error"], line["custom_id"])
	}
}

// hang keeps every line in flight until its run stops it.
func hang(ctx context.Context, _ *Request) *Response {
	<-ctx.Done()
	return &Response{Err: ctx.Err()}
}

// runInBackground starts the run and returns where its result arrives.
func (f *runFixture) runInBackground(ctx context.Context, lease *Lease) <-chan error {
	finished := make(chan error, 1)
	go func() { finished <- f.exec.run(ctx, lease) }()
	return finished
}

func waitForRun(t *testing.T, finished <-chan error) error {
	t.Helper()
	select {
	case err := <-finished:
		return err
	case <-time.After(eventually):
		t.Fatal("the run did not end")
		return nil
	}
}

func (f *runFixture) cancel(t *testing.T, job *Job) {
	t.Helper()
	_, err := f.store.CancelJob(context.Background(), job.Tenant, job.ID)
	require.NoError(t, err)
}

func TestCancelStopsARunningBatchAndKeepsItsAnswers(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 2
	f.exec.progressEvery = 1
	f.exec.progressAfter = 10 * time.Millisecond
	f.model.answer = func(ctx context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"q4"`) || strings.Contains(string(request.Body), `"q5"`) {
			return hang(ctx, request)
		}
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
	}
	var input strings.Builder
	for i := 0; i < 10; i++ {
		input.WriteString(chat(fmt.Sprintf("q%d", i)))
	}
	job, lease := f.claimBatch(t, input.String())
	finished := f.runInBackground(context.Background(), lease)
	require.Eventually(t, func() bool { return f.job(t).Completed == 4 }, eventually, 5*time.Millisecond)
	f.cancel(t, job)
	require.NoError(t, waitForRun(t, finished))

	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status)
	assert.NotZero(t, done.CancelledAt)
	assert.Equal(t, []int64{10, 4, 6}, []int64{done.Total, done.Completed, done.Failed})
	assert.ElementsMatch(t, []any{"q0", "q1", "q2", "q3"}, customIDs(f.resultLines(t, done.OutputFileID)), "the answers stay")
	unfinished := f.resultLines(t, done.ErrorFileID)
	assert.ElementsMatch(t, []any{"q4", "q5", "q6", "q7", "q8", "q9"}, customIDs(unfinished), "every other line once")
	assertUnfinished(t, unfinished, "batch_cancelled", cancelledMessage)
	for _, request := range f.model.sent() {
		for _, late := range []string{"q6", "q7", "q8", "q9"} {
			assert.NotContains(t, string(request.Body), `"`+late+`"`, "no line is sent after the stop")
		}
	}
}

func TestCancelReachesARunWhoseLinesHang(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 2
	f.exec.progressAfter = 10 * time.Millisecond
	f.model.answer = hang
	job, lease := f.claimBatch(t, chat("a")+chat("b")+chat("c"))
	finished := f.runInBackground(context.Background(), lease)
	require.Eventually(t, func() bool { return len(f.model.sent()) == 2 }, eventually, 5*time.Millisecond)
	f.cancel(t, job)
	require.NoError(t, waitForRun(t, finished), "the timer brings the cancel to a run that gets no answers")

	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status)
	assert.Empty(t, done.OutputFileID)
	assert.Equal(t, []int64{3, 0, 3}, []int64{done.Total, done.Completed, done.Failed})
	assert.ElementsMatch(t, []any{"a", "b", "c"}, customIDs(f.resultLines(t, done.ErrorFileID)))
}

func TestAnAnswerThatArrivesWhileTheRunStopsIsKept(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 2
	f.exec.progressAfter = 10 * time.Millisecond
	f.model.answer = func(ctx context.Context, request *Request) *Response {
		<-ctx.Done()
		if strings.Contains(string(request.Body), `"slow"`) {
			return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
		}
		return &Response{Err: ctx.Err()}
	}
	job, lease := f.claimBatch(t, chat("slow")+chat("hang")+chat("rest"))
	finished := f.runInBackground(context.Background(), lease)
	require.Eventually(t, func() bool { return len(f.model.sent()) == 2 }, eventually, 5*time.Millisecond)
	f.cancel(t, job)
	require.NoError(t, waitForRun(t, finished))

	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status)
	assert.Equal(t, []any{"slow"}, customIDs(f.resultLines(t, done.OutputFileID)), "a whole answer is kept")
	assert.ElementsMatch(t, []any{"hang", "rest"}, customIDs(f.resultLines(t, done.ErrorFileID)))
}

func TestACancellingBatchEndsWithoutSendingALine(t *testing.T) {
	f := newRunFixture(t)
	f.exec.maxLine = 200
	long := `{"custom_id":"long","note":"` + strings.Repeat("x", 300) + `"}` + "\n"
	job, lease := f.claimBatch(t, chat("a")+"not json\n"+`{"custom_id":7}`+"\n"+long+chat("b"))
	f.cancel(t, job)
	require.NoError(t, f.exec.run(context.Background(), lease))

	assert.Empty(t, f.model.sent(), "a batch cancelled before its run sends nothing")
	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status)
	assert.Empty(t, done.OutputFileID)
	assert.Equal(t, []int64{5, 0, 5}, []int64{done.Total, done.Completed, done.Failed})
	unfinished := f.resultLines(t, done.ErrorFileID)
	assert.Equal(t, []any{"a", nil, nil, nil, "b"}, customIDs(unfinished), "each line once, named when it can be")
	assertUnfinished(t, unfinished, "batch_cancelled", cancelledMessage)
	assert.False(t, f.mini.Exists(f.store.fileRefsKey("file-input")), "the input is let go")
}

func TestCancellingAnEmptyBatchEndsItWithoutFiles(t *testing.T) {
	f := newRunFixture(t)
	job, lease := f.claimBatch(t, "")
	f.cancel(t, job)
	require.NoError(t, f.exec.run(context.Background(), lease))

	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status)
	assert.NotZero(t, done.CancelledAt)
	assert.Empty(t, done.OutputFileID)
	assert.Empty(t, done.ErrorFileID)
	assert.Equal(t, []int64{0, 0, 0}, []int64{done.Total, done.Completed, done.Failed})
}

// stopOnSecondOpen ends the run's context on the input's second open, the unfinished-lines pass.
type stopOnSecondOpen struct {
	FileStore
	opens atomic.Int32
	stop  context.CancelFunc
}

func (v *stopOnSecondOpen) Open(ctx context.Context, tenant, id string) (ReadFile, error) {
	if v.opens.Add(1) == 2 {
		v.stop()
	}
	return v.FileStore.Open(ctx, tenant, id)
}

func TestAShutdownWhileEndingACancelPublishesNothing(t *testing.T) {
	f := newRunFixture(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	f.exec.files = &stopOnSecondOpen{FileStore: f.files, stop: stop}
	job, lease := f.claimBatch(t, chat("a")+chat("b"))
	f.cancel(t, job)
	require.ErrorIs(t, f.exec.run(ctx, lease), context.Canceled)

	done := f.job(t)
	assert.Equal(t, StatusCancelling, done.Status, "the worker hands it back for the next run to end")
	assert.Empty(t, done.OutputFileID)
	assert.Empty(t, done.ErrorFileID)
	assert.Equal(t, 3, f.storedBytes(t), "only the input and the run's segments are left")
}

// failsTheCancelOnce fails the first count write that would tell the run about a cancel.
type failsTheCancelOnce struct {
	Store
	failed atomic.Bool
}

func (s *failsTheCancelOnce) Checkpoint(ctx context.Context, lease *Lease, checkpoint *Checkpoint) (Status, error) {
	end, err := s.Store.Checkpoint(ctx, lease, checkpoint)
	if end != "" && s.failed.CompareAndSwap(false, true) {
		return "", errors.New("i/o timeout")
	}
	return end, err
}

func TestACancelIsSeenAfterACountWriteFails(t *testing.T) {
	f := newRunFixture(t)
	counts := &failsTheCancelOnce{Store: f.store}
	f.exec.store = counts
	f.exec.concurrency = 2
	f.exec.progressAfter = 10 * time.Millisecond
	f.model.answer = hang
	job, lease := f.claimBatch(t, chat("a")+chat("b")+chat("c"))
	finished := f.runInBackground(context.Background(), lease)
	require.Eventually(t, func() bool { return len(f.model.sent()) == 2 }, eventually, 5*time.Millisecond)
	f.cancel(t, job)
	require.NoError(t, waitForRun(t, finished))

	assert.True(t, counts.failed.Load(), "one write that would have told the run failed")
	assert.Equal(t, StatusCancelled, f.job(t).Status, "the next write tells it")
}

// cancelBeforeTheLastStep cancels the batch just before the run's final step reaches the store.
type cancelBeforeTheLastStep struct {
	Store
	tenant    string
	once      sync.Once
	cancelErr error
}

func (s *cancelBeforeTheLastStep) Transition(ctx context.Context, lease *Lease, from, to Status, fields map[string]string, results []*File) error {
	s.once.Do(func() { _, s.cancelErr = s.CancelJob(ctx, s.tenant, lease.JobID) })
	return s.Store.Transition(ctx, lease, from, to, fields, results)
}

func TestACancelDuringPublishEndsTheBatchCancelledWithEveryAnswer(t *testing.T) {
	f := newRunFixture(t)
	job, lease := f.claimBatch(t, chat("a")+chat("b")+chat("c"))
	store := &cancelBeforeTheLastStep{Store: f.store, tenant: job.Tenant}
	f.exec.store = store
	require.NoError(t, f.exec.run(context.Background(), lease))
	require.NoError(t, store.cancelErr)

	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status, "the cancel wins over a batch that is ending")
	assert.NotZero(t, done.CancelledAt)
	assert.Zero(t, done.FinalizingAt)
	assert.ElementsMatch(t, []any{"a", "b", "c"}, customIDs(f.resultLines(t, done.OutputFileID)), "with every answer")
	assert.Empty(t, done.ErrorFileID)
	assert.Equal(t, []int64{3, 3, 0}, []int64{done.Total, done.Completed, done.Failed})
	assert.Equal(t, []string{done.OutputFileID}, f.listedResults(t), "its result file is listed")
}

// expireBeforeTheLastStep closes the batch's window just before the final step.
type expireBeforeTheLastStep struct {
	Store
	mini      *miniredis.Miniredis
	expires   int64
	tenant    string // set it to also cancel the batch before the expired step
	cancelErr error
}

func (s *expireBeforeTheLastStep) Transition(ctx context.Context, lease *Lease, from, to Status, fields map[string]string, results []*File) error {
	s.mini.SetTime(time.Unix(s.expires, 0))
	if s.tenant != "" && to == StatusExpired {
		_, s.cancelErr = s.CancelJob(ctx, s.tenant, lease.JobID)
	}
	return s.Store.Transition(ctx, lease, from, to, fields, results)
}

func TestAWindowThatClosesDuringPublishEndsTheBatchExpiredWithEveryAnswer(t *testing.T) {
	f := newRunFixture(t)
	job, lease := f.claimBatch(t, chat("a")+chat("b")+chat("c"))
	f.exec.store = &expireBeforeTheLastStep{Store: f.store, mini: f.mini, expires: job.ExpiresAt}
	require.NoError(t, f.exec.run(context.Background(), lease))

	done := f.job(t)
	assert.Equal(t, StatusExpired, done.Status, "no batch completes after its window, even one that is ending")
	assert.Equal(t, job.ExpiresAt, done.ExpiredAt)
	assert.Zero(t, done.FinalizingAt)
	assert.Zero(t, done.CompletedAt)
	assert.ElementsMatch(t, []any{"a", "b", "c"}, customIDs(f.resultLines(t, done.OutputFileID)), "with every answer")
	assert.Empty(t, done.ErrorFileID)
	assert.Equal(t, []int64{3, 3, 0}, []int64{done.Total, done.Completed, done.Failed})
	assert.Equal(t, []string{done.OutputFileID}, f.listedResults(t), "its result file is listed")
}

func TestACancelBetweenTheRefusedCompletionAndTheExpiredStepStillWins(t *testing.T) {
	f := newRunFixture(t)
	job, lease := f.claimBatch(t, chat("a")+chat("b"))
	store := &expireBeforeTheLastStep{Store: f.store, mini: f.mini, expires: job.ExpiresAt, tenant: job.Tenant}
	f.exec.store = store
	require.NoError(t, f.exec.run(context.Background(), lease))
	require.NoError(t, store.cancelErr)

	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status, "a cancelling batch can only end cancelled")
	assert.ElementsMatch(t, []any{"a", "b"}, customIDs(f.resultLines(t, done.OutputFileID)), "with every answer")
}

func TestNoLineIsSentOnceTheRunIsStopped(t *testing.T) {
	f := newRunFixture(t)
	ctx, stop := context.WithCancel(context.Background())
	stop()
	job := &Job{ID: "batch_1", Endpoint: chatCompletions}
	// A free slot and the stop are both ready, and select picks at random, so one try proves little.
	for i := 0; i < 100; i++ {
		answered := make(chan lineResult, 1)
		readErr := make(chan error, 1)
		f.exec.send(ctx, job, newLineReader(strings.NewReader(chat("a")), f.exec.maxLine), nil, answered, readErr)
		for range answered {
		}
		require.ErrorIs(t, <-readErr, context.Canceled)
	}
	assert.Empty(t, f.model.sent())
}

func TestAStoppedRunDoesNotReadOnThroughLinesThatAreDone(t *testing.T) {
	f := newRunFixture(t)
	ctx, stop := context.WithCancel(context.Background())
	stop()
	readErr := make(chan error, 1)
	lines := newLineReader(strings.NewReader(chat("a")+chat("b")), f.exec.maxLine)
	f.exec.send(ctx, &Job{}, lines, lineSet{0b11}, make(chan lineResult), readErr)
	require.ErrorIs(t, <-readErr, context.Canceled, "a long input would hold up the shutdown")
}

const expiredMessage = "This request could not be executed before the completion window expired."

func TestARunPastItsWindowEndsExpired(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	f.exec.progressEvery = 1
	f.exec.progressAfter = 10 * time.Millisecond
	f.model.answer = func(ctx context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"q2"`) {
			return hang(ctx, request)
		}
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
	}
	var input strings.Builder
	for i := 0; i < 5; i++ {
		input.WriteString(chat(fmt.Sprintf("q%d", i)))
	}
	job, lease := f.claimBatch(t, input.String())
	finished := f.runInBackground(context.Background(), lease)
	require.Eventually(t, func() bool { return f.job(t).Completed == 2 }, eventually, 5*time.Millisecond)
	f.mini.SetTime(time.Unix(job.ExpiresAt, 0))
	require.NoError(t, waitForRun(t, finished))

	done := f.job(t)
	assert.Equal(t, StatusExpired, done.Status)
	assert.Equal(t, job.ExpiresAt, done.ExpiredAt)
	assert.Zero(t, done.FinalizingAt)
	assert.Equal(t, []int64{5, 2, 3}, []int64{done.Total, done.Completed, done.Failed})
	assert.ElementsMatch(t, []any{"q0", "q1"}, customIDs(f.resultLines(t, done.OutputFileID)), "the answers stay")
	unfinished := f.resultLines(t, done.ErrorFileID)
	assert.ElementsMatch(t, []any{"q2", "q3", "q4"}, customIDs(unfinished))
	assertUnfinished(t, unfinished, "batch_expired", expiredMessage)
}

// claimPastItsWindow hands the claimed batch back, moves Redis past its window and claims it again.
func (f *runFixture) claimPastItsWindow(t *testing.T, job *Job, first *Lease) *Lease {
	t.Helper()
	require.NoError(t, f.store.Release(context.Background(), first))
	f.mini.SetTime(time.Unix(job.ExpiresAt, 0))
	lease, err := f.store.Claim(context.Background(), "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	return lease
}

func TestABatchClaimedPastItsWindowSendsNothing(t *testing.T) {
	f := newRunFixture(t)
	job, first := f.claimBatch(t, chat("a")+chat("b"))
	lease := f.claimPastItsWindow(t, job, first)
	require.NoError(t, f.exec.run(context.Background(), lease))

	assert.Empty(t, f.model.sent(), "no line is sent after the window")
	done := f.job(t)
	assert.Equal(t, StatusExpired, done.Status)
	assert.Equal(t, []int64{2, 0, 2}, []int64{done.Total, done.Completed, done.Failed})
	unfinished := f.resultLines(t, done.ErrorFileID)
	assert.Equal(t, []any{"a", "b"}, customIDs(unfinished))
	assertUnfinished(t, unfinished, "batch_expired", expiredMessage)
	assert.False(t, f.mini.Exists(f.store.fileRefsKey("file-input")), "the input is let go")
}

func TestACancelAfterTheRunDecidedItExpiredEndsCancelled(t *testing.T) {
	f := newRunFixture(t)
	job, first := f.claimBatch(t, chat("a")+chat("b"))
	lease := f.claimPastItsWindow(t, job, first)
	store := &cancelBeforeTheLastStep{Store: f.store, tenant: job.Tenant}
	f.exec.store = store
	require.NoError(t, f.exec.run(context.Background(), lease))
	require.NoError(t, store.cancelErr)

	assert.Empty(t, f.model.sent(), "the run decided at its start that the window was over")
	done := f.job(t)
	assert.Equal(t, StatusCancelled, done.Status, "a cancelling batch can only end cancelled")
	unfinished := f.resultLines(t, done.ErrorFileID)
	assert.Equal(t, []any{"a", "b"}, customIDs(unfinished))
	assertUnfinished(t, unfinished, "batch_expired", expiredMessage)
}

// nextRun hands the batch back as a stopped run does, and claims it for another replica.
func (f *runFixture) nextRun(t *testing.T, stopped *Lease) *Lease {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.store.Release(ctx, stopped))
	lease, err := f.store.Claim(ctx, "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	return lease
}

// takeOver lets the lease of a replica that died run out, and claims its batch for another replica.
func (f *runFixture) takeOver(t *testing.T) *Lease {
	t.Helper()
	ctx := context.Background()
	f.mini.SetTime(time.Now().Add(2 * time.Minute))
	taken, err := f.store.Takeover(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, taken)
	lease, err := f.store.Claim(ctx, "pod-b", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	return lease
}

// written counts the result lines that the runs of the batch have put in their segments.
func (f *runFixture) written() int {
	return segmentLines(f.root, "batch_1")
}

// segmentLines counts the result lines in the segments of one of alice's batches.
func segmentLines(root, batch string) int {
	dir := filepath.Join(root, tenantID("", "alice"))
	entries, _ := os.ReadDir(dir)
	lines := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), batch+"-") {
			content, _ := os.ReadFile(filepath.Join(dir, entry.Name()))
			lines += strings.Count(string(content), "\n")
		}
	}
	return lines
}

// stopAt answers each line, and stops the run at the one asking q once lines results are written.
func (f *runFixture) stopAt(q string, lines int, stop context.CancelFunc) func(context.Context, *Request) *Response {
	return func(ctx context.Context, request *Request) *Response {
		if !strings.Contains(string(request.Body), `"`+q+`"`) {
			return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
		}
		for deadline := time.Now().Add(eventually); f.written() < lines && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		stop()
		<-ctx.Done()
		return &Response{Err: ctx.Err()}
	}
}

// prompts counts how often each line was sent to the model.
func (m *fakeModel) prompts() map[string]int {
	sent := map[string]int{}
	for _, request := range m.sent() {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(request.Body, &body)
		if len(body.Messages) > 0 {
			sent[body.Messages[0].Content]++
		}
	}
	return sent
}

func TestAStoppedRunIsContinuedByTheNextRun(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	f.model.answer = f.stopAt("q3", 2, stop)
	_, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3")+chat("q4"))
	require.ErrorIs(t, f.exec.run(ctx, first), context.Canceled)
	stopped := f.job(t)
	assert.Equal(t, StatusInProgress, stopped.Status)
	assert.Equal(t, []int64{4, 2, 0}, []int64{stopped.Total, stopped.Completed, stopped.Failed}, "a run that stops saves its answers")

	f.model.answer = nil
	require.NoError(t, f.exec.run(context.Background(), f.nextRun(t, first)))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Equal(t, []int64{4, 4, 0}, []int64{done.Total, done.Completed, done.Failed})
	assert.ElementsMatch(t, []any{"q1", "q2", "q3", "q4"}, customIDs(f.resultLines(t, done.OutputFileID)), "every line is answered once")
	assert.Equal(t, map[string]int{"q1": 1, "q2": 1, "q3": 2, "q4": 1}, f.model.prompts(), "only the line in flight at the stop is sent again")
}

// heldVolume holds the third sync of a run's segments, the first one after an answer, until freed.
type heldVolume struct {
	FileStore
	syncs   atomic.Int32
	waiting chan struct{}
	release chan struct{}
	held    sync.Once
	freed   sync.Once
}

// newHeldVolume frees everything when the test ends, so a test that fails early leaves nothing blocked.
func newHeldVolume(t *testing.T, files FileStore) *heldVolume {
	v := &heldVolume{FileStore: files, waiting: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		v.hold()
		v.free()
	})
	return v
}

func (v *heldVolume) hold() { v.held.Do(func() { close(v.waiting) }) }

func (v *heldVolume) free() { v.freed.Do(func() { close(v.release) }) }

func (v *heldVolume) Append(ctx context.Context, tenant, id string) (AppendFile, error) {
	file, err := v.FileStore.Append(ctx, tenant, id)
	return heldFile{AppendFile: file, volume: v}, err
}

type heldFile struct {
	AppendFile
	volume *heldVolume
}

func (f heldFile) Sync() error {
	// The start of the run syncs both segments first.
	if f.volume.syncs.Add(1) == 3 {
		f.volume.hold()
		<-f.volume.release
	}
	return f.AppendFile.Sync()
}

func TestAnAnswerThatArrivesDuringAShutdownIsSaved(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 2
	f.exec.progressEvery = 1
	f.exec.progressAfter = time.Hour
	volume := newHeldVolume(t, f.files)
	f.exec.files = volume
	answered := make(chan struct{})
	f.model.answer = func(_ context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"q2"`) {
			// q2 is answered while the run syncs the answer to q1.
			<-volume.waiting
			defer close(answered)
		}
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	_, first := f.claimBatch(t, chat("q1")+chat("q2"))
	finished := f.runInBackground(ctx, first)
	select {
	case <-answered:
	case <-time.After(eventually):
		t.Fatal("q2 was never answered")
	}
	stop()
	volume.free()
	require.ErrorIs(t, waitForRun(t, finished), context.Canceled)
	assert.Equal(t, int64(2), f.job(t).Completed, "the last checkpoint keeps the answer that waited to be written")

	f.model.answer = nil
	require.NoError(t, f.exec.run(context.Background(), f.nextRun(t, first)))
	assert.Equal(t, map[string]int{"q1": 1, "q2": 1}, f.model.prompts(), "an answer that was paid for is not asked for again")
}

// diesAfter saves only the first checkpoints of a run, as a replica does that then dies.
type diesAfter struct {
	Store
	left atomic.Int32
}

func newDiesAfter(store Store, checkpoints int32) *diesAfter {
	s := &diesAfter{Store: store}
	s.left.Store(checkpoints)
	return s
}

func (s *diesAfter) Checkpoint(ctx context.Context, lease *Lease, checkpoint *Checkpoint) (Status, error) {
	if s.left.Add(-1) < 0 {
		return "", errors.New("i/o timeout")
	}
	return s.Store.Checkpoint(ctx, lease, checkpoint)
}

func TestBytesWrittenAfterTheLastCheckpointAreIgnored(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	f.exec.progressEvery = 2
	// The checkpoint at the start and the one after two lines are saved, and nothing after.
	f.exec.store = newDiesAfter(f.store, 2)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	f.model.answer = f.stopAt("q4", 3, stop)
	_, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3")+chat("q4")+chat("q5"))
	require.Error(t, f.exec.run(ctx, first))
	require.Equal(t, 3, f.written(), "the answer to q3 is in the segment and in no checkpoint")

	f.exec.store = f.store
	f.model.answer = nil
	require.NoError(t, f.exec.run(context.Background(), f.takeOver(t)))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Equal(t, []int64{5, 5, 0}, []int64{done.Total, done.Completed, done.Failed})
	assert.ElementsMatch(t, []any{"q1", "q2", "q3", "q4", "q5"}, customIDs(f.resultLines(t, done.OutputFileID)), "q3 is there once")
	assert.Equal(t, map[string]int{"q1": 1, "q2": 1, "q3": 2, "q4": 2, "q5": 1}, f.model.prompts())
}

func TestABatchFoundFinishingIsPublishedWithoutSendingALine(t *testing.T) {
	f := newRunFixture(t)
	f.model.answer = answerOKOrBad
	f.exec.store = &stepStore{Store: f.store, failFinal: errors.New("i/o timeout")}
	_, first := f.claimBatch(t, chat("ok")+chat("bad")+chat("fine"))
	require.Error(t, f.exec.run(context.Background(), first))
	require.Equal(t, StatusFinalizing, f.job(t).Status)
	sent := len(f.model.sent())

	f.exec.store = f.store
	require.NoError(t, f.exec.run(context.Background(), f.nextRun(t, first)))
	assert.Len(t, f.model.sent(), sent, "every line was done, so none is sent")
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Equal(t, []int64{3, 2, 1}, []int64{done.Total, done.Completed, done.Failed})
	assert.ElementsMatch(t, []any{"ok", "fine"}, customIDs(f.resultLines(t, done.OutputFileID)))
	assert.Equal(t, []any{"bad"}, customIDs(f.resultLines(t, done.ErrorFileID)))
	assert.ElementsMatch(t, []string{done.OutputFileID, done.ErrorFileID}, f.listedResults(t), "the first run's result files are in no listing")
}

func TestAFinishingBatchWithLinesMissingIsNotPublished(t *testing.T) {
	f := newRunFixture(t)
	ctx := context.Background()
	_, lease := f.claimBatch(t, chat("a")+chat("b"))
	_, err := f.store.Checkpoint(ctx, lease, &Checkpoint{Total: 2, Completed: 1})
	require.NoError(t, err)
	require.NoError(t, f.store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil))

	require.Error(t, f.exec.run(ctx, lease))
	assert.Equal(t, StatusFinalizing, f.job(t).Status, "half a result is never published as a whole one")
	assert.Empty(t, f.model.sent())
	assert.Empty(t, f.listedResults(t))
}

func TestARunThatLostItsBatchLeavesTheNextRunsResultAlone(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	held, release := make(chan struct{}), make(chan struct{})
	f.model.answer = func(_ context.Context, request *Request) *Response {
		if strings.Contains(string(request.Body), `"q2"`) {
			close(held)
			<-release
		}
		return &Response{StatusCode: http.StatusOK, Body: []byte(`{"by":"the run that was cut off"}`)}
	}
	_, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3"))
	cutOff := f.runInBackground(context.Background(), first)
	<-held

	// The first replica is cut off from Redis, and another one runs the whole batch.
	second := newExecutor(f.store, f.files, &fakeModel{})
	require.NoError(t, second.run(context.Background(), f.takeOver(t)))
	close(release)
	require.ErrorIs(t, waitForRun(t, cutOff), ErrNotOwner)

	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	output := f.resultLines(t, done.OutputFileID)
	assert.ElementsMatch(t, []any{"q1", "q2", "q3"}, customIDs(output))
	for _, line := range output {
		assert.NotContains(t, fmt.Sprint(line["response"]), "cut off", "no answer of the first run is in the result")
	}
	assert.Equal(t, []string{done.OutputFileID}, f.listedResults(t))
}

func TestARunThatLostItsBatchStopsTheLinesInFlight(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	f.exec.progressAfter = 5 * time.Millisecond
	f.model.answer = hang
	_, first := f.claimBatch(t, chat("q1")+chat("q2"))
	cutOff := f.runInBackground(context.Background(), first)
	require.Eventually(t, func() bool { return len(f.model.sent()) == 1 }, eventually, time.Millisecond)

	f.takeOver(t)
	require.ErrorIs(t, waitForRun(t, cutOff), ErrNotOwner, "its next checkpoint finds the new owner")
	assert.Len(t, f.model.sent(), 1, "the next line is left to the new owner")
}

// openSegments counts the segments that are open, and starts no more than left.
type openSegments struct {
	FileStore
	left, open atomic.Int32
}

func (v *openSegments) Append(ctx context.Context, tenant, id string) (AppendFile, error) {
	if v.left.Add(-1) < 0 {
		return nil, errors.New("too many open files")
	}
	v.open.Add(1)
	file, err := v.FileStore.Append(ctx, tenant, id)
	return openSegment{AppendFile: file, open: &v.open}, err
}

type openSegment struct {
	AppendFile
	open *atomic.Int32
}

func (s openSegment) Close() error {
	s.open.Add(-1)
	return s.AppendFile.Close()
}

func TestARunLeavesNoSegmentOpen(t *testing.T) {
	cases := []struct {
		name string
		left int32
		want Status
	}{
		{"the batch is done", 2, StatusCompleted},
		{"the second segment cannot be started", 1, StatusInProgress},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			volume := &openSegments{FileStore: f.files}
			volume.left.Store(tc.left)
			f.exec.files = volume
			_, lease := f.claimBatch(t, chat("a"))
			_ = f.exec.run(context.Background(), lease)
			assert.Equal(t, tc.want, f.job(t).Status)
			assert.Zero(t, volume.open.Load())
		})
	}
}

// syncWatch notes whether a checkpoint is ever written while a segment has bytes that were not synced.
type syncWatch struct {
	mu          sync.Mutex
	dirty       map[string]bool
	checkpoints int
	early       int
}

type watchedVolume struct {
	FileStore
	watch *syncWatch
}

func (v watchedVolume) Append(ctx context.Context, tenant, id string) (AppendFile, error) {
	file, err := v.FileStore.Append(ctx, tenant, id)
	return watchedFile{AppendFile: file, id: id, watch: v.watch}, err
}

type watchedFile struct {
	AppendFile
	id    string
	watch *syncWatch
}

func (f watchedFile) Write(p []byte) (int, error) {
	f.watch.mu.Lock()
	f.watch.dirty[f.id] = true
	f.watch.mu.Unlock()
	return f.AppendFile.Write(p)
}

func (f watchedFile) Sync() error {
	err := f.AppendFile.Sync()
	f.watch.mu.Lock()
	delete(f.watch.dirty, f.id)
	f.watch.mu.Unlock()
	return err
}

type watchedStore struct {
	Store
	watch *syncWatch
}

func (s watchedStore) Checkpoint(ctx context.Context, lease *Lease, checkpoint *Checkpoint) (Status, error) {
	s.watch.mu.Lock()
	s.watch.checkpoints++
	if len(s.watch.dirty) > 0 {
		s.watch.early++
	}
	s.watch.mu.Unlock()
	return s.Store.Checkpoint(ctx, lease, checkpoint)
}

func TestAnswersAreOnDiskBeforeTheirCheckpoint(t *testing.T) {
	f := newRunFixture(t)
	watch := &syncWatch{dirty: map[string]bool{}}
	f.exec.files = watchedVolume{FileStore: f.files, watch: watch}
	f.exec.store = watchedStore{Store: f.store, watch: watch}
	f.exec.progressEvery = 2
	f.model.answer = answerOKOrBad
	// Seven lines, so the last one is written after the last checkpoint of the loop.
	_, lease := f.claimBatch(t, chat("a")+chat("bad")+chat("c")+chat("d")+chat("bad")+chat("f")+chat("g"))
	require.NoError(t, f.exec.run(context.Background(), lease))

	assert.Equal(t, 5, watch.checkpoints, "at the start, after every two lines and at the end")
	assert.Zero(t, watch.early, "a node that dies must not leave Redis naming a line whose answer is lost")
}

// dyingVolume takes a number of writes to segments, and after a number of syncs it fails one.
type dyingVolume struct {
	FileStore
	writes, syncs atomic.Int32
}

func newDyingVolume(files FileStore, writes, syncs int32) *dyingVolume {
	v := &dyingVolume{FileStore: files}
	v.writes.Store(writes)
	v.syncs.Store(syncs)
	return v
}

func (v *dyingVolume) Append(ctx context.Context, tenant, id string) (AppendFile, error) {
	file, err := v.FileStore.Append(ctx, tenant, id)
	return dyingFile{AppendFile: file, volume: v}, err
}

type dyingFile struct {
	AppendFile
	volume *dyingVolume
}

func (f dyingFile) Write(p []byte) (int, error) {
	if f.volume.writes.Add(-1) < 0 {
		// A full volume takes the start of the line.
		n, _ := f.AppendFile.Write(p[:len(p)/2])
		return n, errors.New("no space left on device")
	}
	return f.AppendFile.Write(p)
}

func (f dyingFile) Sync() error {
	// A disk reports lost bytes once, and the next sync says that all is well.
	if f.volume.syncs.Add(-1) == -1 {
		return errors.New("input/output error")
	}
	return f.AppendFile.Sync()
}

func TestAFailedRunSavesTheAnswersItGot(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	f.exec.files = newDyingVolume(f.files, 2, 100)
	_, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3")+chat("q4"))
	require.ErrorContains(t, f.exec.run(context.Background(), first), "no space left on device")
	failed := f.job(t)
	assert.Equal(t, StatusInProgress, failed.Status)
	assert.Equal(t, []int64{4, 2, 0}, []int64{failed.Total, failed.Completed, failed.Failed})

	f.exec.files = f.files
	require.NoError(t, f.exec.run(context.Background(), f.takeOver(t)))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.ElementsMatch(t, []any{"q1", "q2", "q3", "q4"}, customIDs(f.resultLines(t, done.OutputFileID)), "half a line is in no result")
	sent := f.model.prompts()
	assert.Equal(t, []int{1, 1}, []int{sent["q1"], sent["q2"]}, "an answer that was paid for is not asked for again")
}

func TestAnswersThatCouldNotBeSyncedAreNeverSaved(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	f.exec.progressEvery = 2
	// The two segments are synced at the start, and the first sync after two answers fails.
	f.exec.files = newDyingVolume(f.files, 100, 2)
	_, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3"))
	require.ErrorContains(t, f.exec.run(context.Background(), first), "input/output error")
	checkpoint, err := f.store.GetCheckpoint(context.Background(), "batch_1")
	require.NoError(t, err)
	assert.Zero(t, checkpoint.Completed, "a later sync that works says nothing about the bytes that were lost")

	f.exec.files = f.files
	require.NoError(t, f.exec.run(context.Background(), f.takeOver(t)))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.ElementsMatch(t, []any{"q1", "q2", "q3"}, customIDs(f.resultLines(t, done.OutputFileID)))
}

// slowSync is a volume that takes delay to make new bytes of a segment durable.
type slowSync struct {
	FileStore
	delay time.Duration
}

func (v slowSync) Append(ctx context.Context, tenant, id string) (AppendFile, error) {
	file, err := v.FileStore.Append(ctx, tenant, id)
	return &slowSyncFile{AppendFile: file, delay: v.delay}, err
}

type slowSyncFile struct {
	AppendFile
	delay time.Duration
	dirty bool
}

func (f *slowSyncFile) Write(p []byte) (int, error) {
	f.dirty = true
	return f.AppendFile.Write(p)
}

func (f *slowSyncFile) Sync() error {
	if f.dirty {
		time.Sleep(f.delay)
	}
	f.dirty = false
	return f.AppendFile.Sync()
}

// silentCheckpoints answers the first checkpoint, and no later one before the caller gives up.
type silentCheckpoints struct {
	Store
	calls atomic.Int32
}

func (s *silentCheckpoints) Checkpoint(ctx context.Context, _ *Lease, _ *Checkpoint) (Status, error) {
	if s.calls.Add(1) == 1 {
		return "", nil
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestASilentRedisHoldsUpNoShutdown(t *testing.T) {
	f := newRunFixture(t)
	f.exec.saveWait = 10 * time.Millisecond
	f.exec.store = &silentCheckpoints{Store: f.store}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	f.model.answer = func(ctx context.Context, request *Request) *Response {
		stop()
		return hang(ctx, request)
	}
	_, lease := f.claimBatch(t, chat("a"))
	require.ErrorIs(t, waitForRun(t, f.runInBackground(ctx, lease)), context.DeadlineExceeded)
}

func TestAVolumeSlowerThanTheLastSaveMayTakeLosesNoAnswer(t *testing.T) {
	f := newRunFixture(t)
	f.exec.saveWait = 200 * time.Millisecond
	f.exec.files = slowSync{FileStore: f.files, delay: 300 * time.Millisecond}
	_, lease := f.claimBatch(t, chat("a")+chat("b"))
	require.NoError(t, f.exec.run(context.Background(), lease), "a slow volume is not a broken one")
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.ElementsMatch(t, []any{"a", "b"}, customIDs(f.resultLines(t, done.OutputFileID)))
}

func TestARunWhoseLastCheckpointFailsDoesNotFinishTheBatch(t *testing.T) {
	f := newRunFixture(t)
	f.exec.store = newDiesAfter(f.store, 1)
	_, first := f.claimBatch(t, chat("a")+chat("b"))
	require.Error(t, f.exec.run(context.Background(), first))
	assert.Equal(t, StatusInProgress, f.job(t).Status, "a batch is finishing only once every answer is saved")

	f.exec.store = f.store
	require.NoError(t, f.exec.run(context.Background(), f.nextRun(t, first)))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.ElementsMatch(t, []any{"a", "b"}, customIDs(f.resultLines(t, done.OutputFileID)))
}

func TestASegmentThatLostBytesIsNotPublished(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	f.model.answer = f.stopAt("q3", 2, stop)
	_, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3"))
	require.ErrorIs(t, f.exec.run(ctx, first), context.Canceled)
	checkpoint, err := f.store.GetCheckpoint(context.Background(), "batch_1")
	require.NoError(t, err)
	require.NotEmpty(t, checkpoint.Segments)
	// The volume lost the last byte that the checkpoint counts.
	path, err := f.files.path(tenantID("", "alice"), checkpoint.Segments[0].ID)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, checkpoint.Segments[0].Bytes-1))

	f.model.answer = nil
	require.Error(t, f.exec.run(context.Background(), f.nextRun(t, first)))
	assert.NotEqual(t, StatusCompleted, f.job(t).Status)
	assert.Empty(t, f.listedResults(t), "a result file with a hole in it is never listed")
}

func TestABatchEndedAfterAHandBackKeepsItsAnswers(t *testing.T) {
	cases := []struct {
		name    string
		end     func(t *testing.T, f *runFixture, job *Job)
		want    Status
		code    string
		message string
	}{
		{"cancelled", func(t *testing.T, f *runFixture, job *Job) { f.cancel(t, job) }, StatusCancelled, "batch_cancelled", cancelledMessage},
		{"past its window", func(_ *testing.T, f *runFixture, job *Job) { f.mini.SetTime(time.Unix(job.ExpiresAt, 0)) }, StatusExpired, "batch_expired", expiredMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			f.exec.concurrency = 1
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			f.model.answer = f.stopAt("q3", 2, stop)
			job, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3")+chat("q4"))
			require.ErrorIs(t, f.exec.run(ctx, first), context.Canceled)
			sent := len(f.model.sent())
			require.NoError(t, f.store.Release(context.Background(), first))
			tc.end(t, f, job)
			lease, err := f.store.Claim(context.Background(), "pod-b", newFence(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, lease)

			require.NoError(t, f.exec.run(context.Background(), lease))
			assert.Len(t, f.model.sent(), sent, "no line is sent for a batch that must end")
			done := f.job(t)
			assert.Equal(t, tc.want, done.Status)
			assert.Equal(t, []int64{4, 2, 2}, []int64{done.Total, done.Completed, done.Failed})
			assert.ElementsMatch(t, []any{"q1", "q2"}, customIDs(f.resultLines(t, done.OutputFileID)), "the answers of the run before are kept")
			unfinished := f.resultLines(t, done.ErrorFileID)
			assert.Equal(t, []any{"q3", "q4"}, customIDs(unfinished))
			assertUnfinished(t, unfinished, tc.code, tc.message)
		})
	}
}

// slowVolume takes delay to start a result file, as a big copy on a slow volume takes long.
type slowVolume struct {
	FileStore
	delay time.Duration
}

func (v slowVolume) NewWriter(ctx context.Context, tenant, id string) (FileWriter, error) {
	select {
	case <-time.After(v.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return v.FileStore.NewWriter(ctx, tenant, id)
}

func TestBuildingTheResultFilesMayTakeLongerThanAShutdownAllows(t *testing.T) {
	f := newRunFixture(t)
	f.exec.publishWait = 20 * time.Millisecond
	f.exec.files = slowVolume{FileStore: f.files, delay: 150 * time.Millisecond}
	_, lease := f.claimBatch(t, chat("a"))
	require.NoError(t, f.exec.run(context.Background(), lease), "only a run that is told to stop has to hurry")
	assert.Equal(t, StatusCompleted, f.job(t).Status)
}

func TestAShutdownStopsABuildThatTakesTooLong(t *testing.T) {
	f := newRunFixture(t)
	f.exec.publishWait = 20 * time.Millisecond
	f.exec.files = slowVolume{FileStore: f.files, delay: time.Hour}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	_, first := f.claimBatch(t, chat("a"))
	finished := f.runInBackground(ctx, first)
	require.Eventually(t, func() bool { return f.job(t).Status == StatusFinalizing }, eventually, time.Millisecond)
	stop()
	require.Error(t, waitForRun(t, finished), "the router does not wait for a long copy")
	require.Equal(t, StatusFinalizing, f.job(t).Status)

	f.exec.files = f.files
	require.NoError(t, f.exec.run(context.Background(), f.nextRun(t, first)))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status)
	assert.Len(t, f.resultLines(t, done.OutputFileID), 1)
	assert.Len(t, f.model.sent(), 1, "the next run builds the files and sends nothing")
}

func TestAFinishingBatchWhoseCheckpointIsGoneIsNotPublishedEmpty(t *testing.T) {
	f := newRunFixture(t)
	ctx := context.Background()
	_, lease := f.claimBatch(t, chat("a")+chat("b"))
	_, err := f.store.Checkpoint(ctx, lease, &Checkpoint{Total: 2, Completed: 2})
	require.NoError(t, err)
	require.NoError(t, f.store.Transition(ctx, lease, StatusInProgress, StatusFinalizing, nil, nil))
	f.mini.Del(f.store.checkpointKey("batch_1"))

	require.Error(t, f.exec.run(ctx, lease))
	lost := f.job(t)
	assert.Equal(t, StatusFinalizing, lost.Status)
	assert.Equal(t, int64(2), lost.Total, "the counts that the client saw are not set to zero")
}

// dripVolume hands out a segment one byte at a time, as a slow volume does, and counts the bytes.
type dripVolume struct {
	FileStore
	read atomic.Int64
}

func (v *dripVolume) Open(ctx context.Context, tenant, id string) (ReadFile, error) {
	file, err := v.FileStore.Open(ctx, tenant, id)
	if err != nil || !strings.HasPrefix(id, "batch_") {
		return file, err
	}
	return dripFile{ReadFile: file, read: &v.read}, nil
}

type dripFile struct {
	ReadFile
	read *atomic.Int64
}

func (f dripFile) Read(p []byte) (int, error) {
	time.Sleep(2 * time.Millisecond)
	n, err := f.ReadFile.Read(p[:1])
	f.read.Add(int64(n))
	return n, err
}

func TestAStopEndsACopyThatTakesTooLong(t *testing.T) {
	f := newRunFixture(t)
	f.exec.publishWait = 20 * time.Millisecond
	drip := &dripVolume{FileStore: f.files}
	f.exec.files = drip
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	_, lease := f.claimBatch(t, chat("a"))
	finished := f.runInBackground(ctx, lease)
	require.Eventually(t, func() bool { return drip.read.Load() > 0 }, eventually, time.Millisecond)
	stop()
	require.Error(t, waitForRun(t, finished))
	checkpoint, err := f.store.GetCheckpoint(context.Background(), "batch_1")
	require.NoError(t, err)
	assert.Less(t, drip.read.Load(), checkpoint.Segments[0].Bytes, "the copy stopped before the end of the segment")
	assert.Equal(t, StatusFinalizing, f.job(t).Status)
}

const failedMessage = "This request could not be executed because the batch failed."

// tooOften marks the batch as claimed once more than a batch may be without progress.
func (f *runFixture) tooOften() {
	f.attempts(6)
}

// attempts sets how many runs in a row claimed the batch without progress, this one included.
func (f *runFixture) attempts(n int) {
	f.mini.HSet(f.store.jobKey("batch_1"), "attempts", strconv.Itoa(n))
}

func TestABatchRunTooOftenWithoutProgressFails(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	f.model.answer = f.stopAt("q3", 2, stop)
	_, first := f.claimBatch(t, chat("q1")+chat("q2")+chat("q3")+chat("q4"))
	require.ErrorIs(t, f.exec.run(ctx, first), context.Canceled)
	sent := len(f.model.sent())
	lease := f.nextRun(t, first)
	f.tooOften()

	f.model.answer = nil
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Len(t, f.model.sent(), sent, "no line is sent for a batch that is given up")
	failed := f.job(t)
	assert.Equal(t, StatusFailed, failed.Status)
	assert.NotZero(t, failed.FailedAt)
	assert.Equal(t, []BatchError{{Code: "too_many_attempts", Message: "The batch reached its attempt limit of 5 without progress."}}, failed.Errors)
	assert.Equal(t, []int64{4, 2, 2}, []int64{failed.Total, failed.Completed, failed.Failed})
	assert.ElementsMatch(t, []any{"q1", "q2"}, customIDs(f.resultLines(t, failed.OutputFileID)), "what was answered is published")
	unfinished := f.resultLines(t, failed.ErrorFileID)
	assert.Equal(t, []any{"q3", "q4"}, customIDs(unfinished))
	assertUnfinished(t, unfinished, "batch_failed", failedMessage)
}

func TestABatchWithEveryLineDoneCompletesEvenAfterTooManyAttempts(t *testing.T) {
	f := newRunFixture(t)
	// The run saved every answer, and its replica died before the batch was finalizing.
	f.exec.store = &stepStore{Store: f.store, failFinalizing: errors.New("i/o timeout")}
	_, first := f.claimBatch(t, chat("a")+chat("b"))
	require.Error(t, f.exec.run(context.Background(), first))
	require.Equal(t, StatusInProgress, f.job(t).Status)
	lease := f.nextRun(t, first)
	f.tooOften()

	f.exec.store = f.store
	require.NoError(t, f.exec.run(context.Background(), lease))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status, "there is no line left that could have failed the batch")
	assert.Empty(t, done.Errors)
	assert.Len(t, f.resultLines(t, done.OutputFileID), 2)
	assert.Len(t, f.model.sent(), 2)
}

func TestABatchWhoseGiveUpFailsKeepsItsAnswers(t *testing.T) {
	f := newRunFixture(t)
	f.exec.concurrency = 1
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	f.model.answer = f.stopAt("q2", 1, stop)
	_, first := f.claimBatch(t, chat("q1")+chat("q2"))
	require.ErrorIs(t, f.exec.run(ctx, first), context.Canceled)
	lease := f.nextRun(t, first)
	f.model.answer = nil

	// Every run that gives the batch up may fail too, the last of them included.
	f.attempts(10)
	f.exec.files = brokenVolume{FileStore: f.files}
	require.Error(t, f.exec.run(context.Background(), lease))
	assert.Equal(t, StatusInProgress, f.job(t).Status, "an answer that was paid for is not thrown away at the first error")
	f.exec.files = f.files
	require.NoError(t, f.exec.run(context.Background(), lease))
	failed := f.job(t)
	assert.Equal(t, StatusFailed, failed.Status)
	assert.Equal(t, []any{"q1"}, customIDs(f.resultLines(t, failed.OutputFileID)))
}

func TestABatchAtItsLastAttemptStillRuns(t *testing.T) {
	f := newRunFixture(t)
	_, lease := f.claimBatch(t, chat("a"))
	f.mini.HSet(f.store.jobKey("batch_1"), "attempts", "5")
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Equal(t, StatusCompleted, f.job(t).Status, "five runs may try before the batch is given up")
}

func TestTheLargestAttemptLimitGivesNoBatchUp(t *testing.T) {
	f := newRunFixture(t)
	f.exec.maxAttempts = math.MaxInt64
	_, lease := f.claimBatch(t, chat("a"))
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Equal(t, StatusCompleted, f.job(t).Status)
}

func TestABatchFoundFinishingCompletesEvenAfterTooManyAttempts(t *testing.T) {
	f := newRunFixture(t)
	f.exec.store = &stepStore{Store: f.store, failFinal: errors.New("i/o timeout")}
	_, first := f.claimBatch(t, chat("a"))
	require.Error(t, f.exec.run(context.Background(), first))
	lease := f.nextRun(t, first)
	f.tooOften()

	f.exec.store = f.store
	require.NoError(t, f.exec.run(context.Background(), lease))
	done := f.job(t)
	assert.Equal(t, StatusCompleted, done.Status, "every line is answered, so the batch is not thrown away")
	assert.Empty(t, done.Errors)
}

func TestABatchGivenUpOnAVolumeThatTakesNothingEndsWithoutFiles(t *testing.T) {
	cases := []struct {
		name string
		// reach brings the batch to the status it is found in, and returns its lease.
		reach func(t *testing.T, f *runFixture) *Lease
		want  Status
	}{
		{"running", func(t *testing.T, f *runFixture) *Lease {
			_, lease := f.claimBatch(t, chat("a")+chat("b"))
			return lease
		}, StatusFailed},
		{"cancelling", func(t *testing.T, f *runFixture) *Lease {
			job, lease := f.claimBatch(t, chat("a")+chat("b"))
			f.cancel(t, job)
			return lease
		}, StatusCancelled},
		{"finalizing", func(t *testing.T, f *runFixture) *Lease {
			f.exec.store = &stepStore{Store: f.store, failFinal: errors.New("i/o timeout")}
			_, first := f.claimBatch(t, chat("a")+chat("b"))
			require.Error(t, f.exec.run(context.Background(), first))
			f.exec.store = f.store
			return f.nextRun(t, first)
		}, StatusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			lease := tc.reach(t, f)
			sent := len(f.model.sent())
			// Five runs tried to go on, and five more to publish what there is.
			f.attempts(11)
			f.exec.files = brokenVolume{FileStore: f.files}

			require.NoError(t, f.exec.run(context.Background(), lease))
			ended := f.job(t)
			assert.Equal(t, tc.want, ended.Status)
			require.Len(t, ended.Errors, 1, "the batch says why it has no result files")
			assert.Equal(t, "too_many_attempts", ended.Errors[0].Code)
			assert.Empty(t, ended.OutputFileID+ended.ErrorFileID)
			assert.Empty(t, f.listedResults(t))
			assert.Len(t, f.model.sent(), sent, "no line is sent")
		})
	}
}

func TestABatchWithTooManyRequestsFails(t *testing.T) {
	assert.Equal(t, int64(50000), newExecutor(nil, nil, nil).maxRequests, "as many as OpenAI takes")
	f := newRunFixture(t)
	f.exec.maxRequests = 2
	_, lease := f.claimBatch(t, chat("a")+chat("b")+chat("c"))
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Empty(t, f.model.sent(), "no line is paid for")
	failed := f.job(t)
	assert.Equal(t, StatusFailed, failed.Status)
	assert.Equal(t, []BatchError{{Code: "too_many_requests", Message: "The input file has 3 requests, and a batch can have at most 2."}}, failed.Errors)
	assert.Empty(t, failed.OutputFileID+failed.ErrorFileID)
	assert.False(t, f.mini.Exists(f.store.checkpointKey("batch_1")), "a checkpoint of so many lines would be too big")
}

func TestACancelledBatchWithTooManyRequestsEndsCancelled(t *testing.T) {
	f := newRunFixture(t)
	f.exec.maxRequests = 2
	job, lease := f.claimBatch(t, chat("a")+chat("b")+chat("c"))
	f.cancel(t, job)
	require.NoError(t, f.exec.run(context.Background(), lease))
	ended := f.job(t)
	assert.Equal(t, StatusCancelled, ended.Status, "the cancel came first")
	require.Len(t, ended.Errors, 1, "the batch says why it has no result files")
	assert.Equal(t, "too_many_requests", ended.Errors[0].Code)
	assert.Empty(t, ended.OutputFileID+ended.ErrorFileID)
}

func TestABatchWithAsManyRequestsAsAllowedRuns(t *testing.T) {
	f := newRunFixture(t)
	f.exec.maxRequests = 2
	_, lease := f.claimBatch(t, chat("a")+chat("b"))
	require.NoError(t, f.exec.run(context.Background(), lease))
	assert.Equal(t, StatusCompleted, f.job(t).Status)
}

func TestABatchPastItsWindowIsNotFailedForItsAttempts(t *testing.T) {
	f := newRunFixture(t)
	job, lease := f.claimBatch(t, chat("a")+chat("b"))
	f.mini.SetTime(time.Unix(job.ExpiresAt, 0))
	f.tooOften()

	require.NoError(t, f.exec.run(context.Background(), lease))
	ended := f.job(t)
	assert.Equal(t, StatusExpired, ended.Status, "the window closed, whatever the runs did")
	assert.Empty(t, ended.Errors)
	assertUnfinished(t, f.resultLines(t, ended.ErrorFileID), "batch_expired", expiredMessage)
}

func TestABatchBeingCancelledIsNotFailedForItsAttempts(t *testing.T) {
	f := newRunFixture(t)
	job, lease := f.claimBatch(t, chat("a")+chat("b"))
	f.cancel(t, job)
	f.tooOften()

	require.NoError(t, f.exec.run(context.Background(), lease))
	ended := f.job(t)
	assert.Equal(t, StatusCancelled, ended.Status, "the cancel that was asked for can still be done")
	assert.Empty(t, ended.Errors)
	unfinished := f.resultLines(t, ended.ErrorFileID)
	assert.Equal(t, []any{"a", "b"}, customIDs(unfinished))
	assertUnfinished(t, unfinished, "batch_cancelled", cancelledMessage)
}
