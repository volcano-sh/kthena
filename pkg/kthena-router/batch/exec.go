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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

// byteOrderMark may start a UTF-8 file; it is not part of the first line.
const byteOrderMark = "\xEF\xBB\xBF"

// boms is the room a byte order mark takes on the first line.
func boms(first bool) int {
	if first {
		return len(byteOrderMark)
	}
	return 0
}

const (
	defaultConcurrency  = 8
	defaultMaxAttempts  = 5
	defaultMaxLineBytes = int64(1 << 20)
	// defaultMaxRequests is OpenAI's limit, and keeps checkpoints small, as they have a bit per line.
	defaultMaxRequests = int64(50000)
	progressEvery      = 200
	progressAfter      = 5 * time.Second
	// publishTimeout lets publishing go on after a stop, and must fit in the router's shutdown wait.
	publishTimeout = 10 * time.Second
	// saveTimeout bounds the first and the last checkpoint of a run, also once a shutdown has started.
	saveTimeout = 5 * time.Second
	// resultExpiration is how long result files live, the OpenAI default for batch files.
	resultExpiration = 30 * 24 * time.Hour
)

// ErrResponseTooLarge means a model answered with more bytes than a batch line may keep.
var ErrResponseTooLarge = errors.New("batch: the response is too large")

// Request is one batch line, ready to be sent to a model.
type Request struct {
	JobID     string
	RequestID string
	Endpoint  string
	Subject   string
	Body      []byte
}

// Response is what came back for one line, or why nothing did.
type Response struct {
	StatusCode int
	Body       []byte
	Err        error
}

// Dispatcher sends one batch line through the router's own request path.
type Dispatcher interface {
	Dispatch(ctx context.Context, request *Request) *Response
}

// executor runs one claimed batch from its first line to its result files.
type executor struct {
	store         Store
	files         FileStore
	dispatcher    Dispatcher
	now           func() time.Time
	newID         func(prefix string) string
	concurrency   int
	maxLine       int64
	maxRequests   int64
	progressEvery int
	progressAfter time.Duration
	publishWait   time.Duration
	saveWait      time.Duration
	// maxAttempts is how many runs in a row may make no progress before the batch fails.
	maxAttempts int64
}

func newExecutor(store Store, files FileStore, dispatcher Dispatcher) *executor {
	return &executor{store: store, files: files, dispatcher: dispatcher, now: time.Now, newID: newID, concurrency: defaultConcurrency, maxLine: defaultMaxLineBytes, maxRequests: defaultMaxRequests, progressEvery: progressEvery, progressAfter: progressAfter, publishWait: publishTimeout, saveWait: saveTimeout, maxAttempts: defaultMaxAttempts}
}

// run runs the batch, or gives it up when too many runs in a row made no progress.
func (e *executor) run(ctx context.Context, lease *Lease) error {
	job, err := e.store.GetJob(ctx, lease.JobID)
	if err != nil {
		return err
	}
	// The runs that give a batch up can fail too, and after as many of them it ends without result files.
	if job.Attempts-e.maxAttempts > e.maxAttempts {
		klog.Errorf("batch: %s ends without result files, as %d runs in a row failed", job.ID, job.Attempts-1)
		return e.fail(ctx, lease, job, e.tooManyAttempts())
	}
	return e.attempt(ctx, lease, job, job.Attempts > e.maxAttempts)
}

// fail ends the batch without result files, and errs tells the client why.
func (e *executor) fail(ctx context.Context, lease *Lease, job *Job, errs string) error {
	to := StatusFailed
	// A batch that is being cancelled can only end cancelled.
	if job.Status == StatusCancelling {
		to = StatusCancelled
	}
	return e.store.Transition(ctx, lease, job.Status, to, map[string]string{"errors": errs}, nil)
}

// tooManyAttempts is the errors list of a batch that was given up.
func (e *executor) tooManyAttempts() string {
	return errorList("too_many_attempts", fmt.Sprintf("The batch reached its attempt limit of %d without progress.", e.maxAttempts))
}

// errorList is the errors field of a batch that failed for one reason.
func errorList(code, message string) string {
	list, _ := json.Marshal([]BatchError{{Code: code, Message: message}})
	return string(list)
}

// attempt answers the lines that the checkpoint does not mark done and publishes the result files.
func (e *executor) attempt(ctx context.Context, lease *Lease, job *Job, stuck bool) error {
	saved, err := e.store.GetCheckpoint(ctx, job.ID)
	if err != nil {
		return err
	}
	// A batch found finalizing has every line done, so only its result files are left to build.
	if job.Status == StatusFinalizing {
		return e.publish(ctx, lease, job, job.Total, &results{segments: saved.Segments, completed: saved.Completed, failed: saved.Failed}, "")
	}
	total, err := e.count(ctx, job)
	if err != nil {
		return err
	}
	if total > e.maxRequests {
		return e.fail(ctx, lease, job, errorList("too_many_requests", fmt.Sprintf("The input file has %d requests, and a batch can have at most %d.", total, e.maxRequests)))
	}
	done := newLineSet(total)
	copy(done, saved.Done)
	// The segments start before any line is sent, so no answer is paid for that cannot be kept.
	out, err := e.newResults(ctx, job, lease, saved)
	if err != nil {
		return err
	}
	// The segments stay on the volume for the next run and for the result files.
	defer out.close()
	end, err := e.save(ctx, lease, total, out, done)
	if err != nil {
		return err
	}
	// A stuck batch with lines left sends nothing more: what it has is published and the batch fails.
	if stuck && end == "" && out.completed+out.failed < total {
		end = StatusFailed
	}
	if end == "" {
		end, err = e.answer(ctx, lease, job, total, out, done)
		// A run that stopped or failed saves its answers too, so the next run does not ask for them again.
		_, saveErr := e.save(context.WithoutCancel(ctx), lease, total, out, done)
		if err != nil {
			return err
		}
		// Without this checkpoint a later run could not tell that every line is done.
		if saveErr != nil {
			return saveErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	// After a cancel, the end of the window or a failure, each line not answered gets an error line.
	if end != "" {
		if err := e.writeUnfinished(ctx, job, end, out, done); err != nil {
			return err
		}
	}
	return e.publish(ctx, lease, job, total, out, end)
}

// save makes the answers so far durable, records them, and returns how the batch must end, if it must.
func (e *executor) save(ctx context.Context, lease *Lease, total int64, out *results, done lineSet) (Status, error) {
	// A node that dies must not leave Redis naming a line done whose answer never reached the volume.
	if err := out.sync(); err != nil {
		return "", err
	}
	// The limit starts after the sync, which can take longer than that on a slow volume.
	saving, cancel := context.WithTimeout(ctx, e.saveWait)
	defer cancel()
	return e.store.Checkpoint(saving, lease, out.checkpoint(total, done))
}

// count reads the input once, so the batch shows its total before the first line is sent.
func (e *executor) count(ctx context.Context, job *Job) (int64, error) {
	input, err := e.files.Open(ctx, job.Tenant, job.InputFileID)
	if err != nil {
		return 0, err
	}
	defer input.Close()
	lines := newLineReader(input, e.maxLine)
	var total int64
	for {
		if _, _, err := lines.next(); errors.Is(err, io.EOF) {
			return total, nil
		} else if err != nil {
			return 0, err
		}
		total++
		if total%1000 == 0 && ctx.Err() != nil {
			return 0, ctx.Err()
		}
	}
}

// answer sends the lines, concurrency at a time, until all are answered or the batch ends early.
func (e *executor) answer(ctx context.Context, lease *Lease, job *Job, total int64, out *results, done lineSet) (Status, error) {
	input, err := e.files.Open(ctx, job.Tenant, job.InputFileID)
	if err != nil {
		return "", err
	}
	defer input.Close()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	answered := make(chan lineResult, e.concurrency)
	readErr := make(chan error, 1)
	// The sender gets its own copy of the done lines, as this loop marks more of them.
	go e.send(runCtx, job, newLineReader(input, e.maxLine), append(lineSet(nil), done...), answered, readErr)

	// A timer also writes a checkpoint, so a cancel or the window's end reaches a run with slow lines.
	ticker := time.NewTicker(e.progressAfter)
	defer ticker.Stop()
	var failure error
	var end Status
	since := 0
	for answered != nil {
		select {
		case result, ok := <-answered:
			if !ok {
				answered = nil
				continue
			}
			// A finished answer is kept even after a stop, and only a line that the stop cut off is skipped.
			if failure != nil || result.aborted {
				continue
			}
			if failure = out.write(result); failure != nil {
				stop()
				continue
			}
			done.add(result.index)
			since++
			if since < e.progressEvery {
				continue
			}
		case <-ticker.C:
		}
		if end != "" || failure != nil || ctx.Err() != nil {
			continue
		}
		since = 0
		// Bytes that could not be synced are not safe, so the run does not go on over them.
		if failure = out.sync(); failure != nil {
			stop()
			continue
		}
		next, err := e.store.Checkpoint(ctx, lease, out.checkpoint(total, done))
		switch {
		case errors.Is(err, ErrNotOwner):
			failure = err
			stop()
		case err != nil:
			// Only logged: the next checkpoint saves these answers too.
			klog.Errorf("batch: cannot save a checkpoint of %s: %v", job.ID, err)
		case next != "":
			// Lines in flight are aborted, and every unanswered line gets its error line once sending stops.
			end = next
			stop()
		}
	}
	if failure != nil {
		return "", failure
	}
	// After an early end or a stop the reader stops on purpose.
	if err := <-readErr; err != nil && end == "" && ctx.Err() == nil {
		return "", err
	}
	return end, nil
}

// send reads the lines and answers each in its own goroutine, closing answered once every one has reported.
func (e *executor) send(ctx context.Context, job *Job, lines *lineReader, skip lineSet, answered chan<- lineResult, readErr chan<- error) {
	var sending sync.WaitGroup
	defer func() {
		sending.Wait()
		close(answered)
	}()
	slots := make(chan struct{}, e.concurrency)
	for index := int64(0); ; index++ {
		line, tooLong, err := lines.next()
		if errors.Is(err, io.EOF) {
			readErr <- nil
			return
		}
		if err != nil {
			readErr <- err
			return
		}
		// A line that the checkpoint marks done is not sent again.
		if skip.has(index) && ctx.Err() == nil {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			readErr <- ctx.Err()
			return
		}
		// A slot freed by an aborted line can race the stop, which wins, so no line goes out after it.
		if ctx.Err() != nil {
			<-slots
			readErr <- ctx.Err()
			return
		}
		sending.Add(1)
		go func() {
			defer sending.Done()
			defer func() { <-slots }()
			result := e.line(ctx, job, line, tooLong)
			result.index = index
			answered <- result
		}()
	}
}

// unfinished is the error of a line that the early end of its batch kept from finishing.
var unfinished = map[Status]lineError{
	StatusCancelled: {Code: "batch_cancelled", Message: "This request could not be executed before the batch was cancelled."},
	StatusExpired:   {Code: "batch_expired", Message: "This request could not be executed before the completion window expired."},
	StatusFailed:    {Code: "batch_failed", Message: "This request could not be executed because the batch failed."},
}

// writeUnfinished reads the input again and writes an error line for every line the run did not finish.
func (e *executor) writeUnfinished(ctx context.Context, job *Job, end Status, out *results, done lineSet) error {
	input, err := e.files.Open(ctx, job.Tenant, job.InputFileID)
	if err != nil {
		return err
	}
	defer input.Close()
	reason := unfinished[end]
	lines := newLineReader(input, e.maxLine)
	for index := int64(0); ; index++ {
		if index%1000 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		raw, tooLong, err := lines.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if done.has(index) {
			continue
		}
		result := resultLine{ID: e.newID("batch_req_"), Error: &reason}
		if !tooLong {
			result.CustomID = orNull(customIDOf(raw))
		}
		if err := out.write(encodeResult(result, true)); err != nil {
			return err
		}
	}
}

// customIDOf reads only a line's custom_id, so even a line never sent is named when possible.
func customIDOf(raw []byte) string {
	var line struct {
		CustomID string `json:"custom_id"`
	}
	if json.Unmarshal(raw, &line) != nil {
		return ""
	}
	return line.CustomID
}

// lineSet marks the lines of the input that are finished, one bit per line, as a checkpoint stores it.
type lineSet []byte

func newLineSet(lines int64) lineSet {
	return make(lineSet, (lines+7)/8)
}

func (s lineSet) add(line int64) {
	if line < int64(len(s))*8 {
		s[line/8] |= 1 << (line % 8)
	}
}

func (s lineSet) has(line int64) bool {
	return line < int64(len(s))*8 && s[line/8]&(1<<(line%8)) != 0
}

// lineResult is one line of the output or the error file, or a line the run stopped before it finished.
type lineResult struct {
	record  []byte
	failed  bool
	index   int64
	aborted bool
}

// resultLine is the OpenAI shape of one result line.
type resultLine struct {
	ID       string        `json:"id"`
	CustomID any           `json:"custom_id"`
	Response *lineResponse `json:"response"`
	Error    *lineError    `json:"error"`
}

type lineResponse struct {
	StatusCode int             `json:"status_code"`
	RequestID  string          `json:"request_id"`
	Body       json.RawMessage `json:"body"`
}

type lineError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// line sends one line, or explains why it was not sent, and shapes the result line.
func (e *executor) line(ctx context.Context, job *Job, raw []byte, tooLong bool) lineResult {
	result := resultLine{ID: e.newID("batch_req_")}
	if tooLong {
		result.Error = &lineError{Code: "line_too_long", Message: "the line is longer than " + strconv.FormatInt(e.maxLine, 10) + " bytes"}
		return encodeResult(result, true)
	}
	body, customID, problem := parseLine(raw, job.Endpoint)
	result.CustomID = orNull(customID)
	if problem != "" {
		result.Error = &lineError{Code: "invalid_request", Message: problem}
		return encodeResult(result, true)
	}
	response := e.dispatcher.Dispatch(ctx, &Request{JobID: job.ID, RequestID: result.ID, Endpoint: job.Endpoint, Subject: job.Subject, Body: body})
	// A request the run stopped did not finish, so it gets its error line after the stop.
	if ctx.Err() != nil && (response == nil || response.Err != nil) {
		return lineResult{aborted: true}
	}
	switch {
	case response == nil:
		result.Error = &lineError{Code: "request_failed", Message: "the request got no answer"}
	case errors.Is(response.Err, ErrResponseTooLarge):
		result.Error = &lineError{Code: "response_too_large", Message: "the response is larger than a batch line may keep"}
	case response.Err != nil:
		result.Error = &lineError{Code: "request_failed", Message: response.Err.Error()}
	case response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices && !json.Valid(response.Body):
		result.Error = &lineError{Code: "invalid_response", Message: "the answer is cut off or is not JSON"}
	default:
		result.Response = &lineResponse{StatusCode: response.StatusCode, RequestID: result.ID, Body: jsonOrString(response.Body)}
		return encodeResult(result, response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices)
	}
	return encodeResult(result, true)
}

func encodeResult(result resultLine, failed bool) lineResult {
	record, err := json.Marshal(result)
	if err != nil {
		record, _ = json.Marshal(resultLine{ID: result.ID, CustomID: result.CustomID, Error: &lineError{Code: "request_failed", Message: "the result cannot be written as JSON"}})
		failed = true
	}
	return lineResult{record: append(record, '\n'), failed: failed}
}

// jsonOrString keeps a JSON body as it is and turns anything else into a JSON string.
func jsonOrString(body []byte) json.RawMessage {
	if json.Valid(body) {
		return body
	}
	quoted, _ := json.Marshal(string(body))
	return quoted
}

type inputLine struct {
	CustomID string          `json:"custom_id"`
	Method   string          `json:"method"`
	URL      string          `json:"url"`
	Body     json.RawMessage `json:"body"`
}

// parseLine returns the body to send and the custom_id, or what keeps the line from being sent.
func parseLine(raw []byte, endpoint string) ([]byte, string, string) {
	var line inputLine
	if err := json.Unmarshal(raw, &line); err != nil {
		return nil, "", "the line is not a JSON object with custom_id, method, url and body"
	}
	body := bytes.TrimSpace(line.Body)
	var fields map[string]json.RawMessage
	switch {
	case line.CustomID == "":
		return nil, "", "custom_id is required"
	case line.Method != http.MethodPost:
		return nil, line.CustomID, "method must be POST"
	case line.URL != endpoint:
		return nil, line.CustomID, "url must be " + endpoint + ", the endpoint of the batch"
	case len(body) == 0 || body[0] != '{':
		return nil, line.CustomID, "body must be a JSON object"
	case json.Unmarshal(body, &fields) != nil || streams(fields["stream"]):
		return nil, line.CustomID, "a batch request cannot stream; leave stream out or set it to false"
	}
	return body, line.CustomID, ""
}

// streams reads the value of the exact key stream, as the router does; only no value, false or null do not stream.
func streams(value json.RawMessage) bool {
	if value == nil {
		return false
	}
	var stream *bool
	return json.Unmarshal(value, &stream) != nil || (stream != nil && *stream)
}

// lineReader yields the non-blank lines of a file, never holding more than max bytes of one.
type lineReader struct {
	r     *bufio.Reader
	max   int64
	first bool
}

func newLineReader(r io.Reader, max int64) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, 64<<10), max: max, first: true}
}

// next returns the next line without its line break, or reports that it was too long; io.EOF ends the file.
func (l *lineReader) next() ([]byte, bool, error) {
	for {
		var line []byte
		tooLong := false
		var err error
		for {
			var chunk []byte
			chunk, err = l.r.ReadSlice('\n')
			if !tooLong {
				// Room for the line break, and on the first line for a byte order mark, which are trimmed below.
				if int64(len(line)+len(chunk)) > l.max+2+int64(boms(l.first)) {
					tooLong, line = true, nil
				} else {
					line = append(line, chunk...)
				}
			}
			if !errors.Is(err, bufio.ErrBufferFull) {
				break
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		if l.first {
			l.first = false
			line = bytes.TrimPrefix(line, []byte(byteOrderMark))
		}
		line = bytes.TrimRight(line, "\r\n")
		if !tooLong && int64(len(line)) > l.max {
			tooLong, line = true, nil
		}
		if tooLong || len(bytes.TrimSpace(line)) > 0 {
			return line, tooLong, nil
		}
		if err != nil {
			return nil, false, io.EOF
		}
	}
}

// results are the segments of a batch, with the two that this run appends to at the end.
type results struct {
	segments          []Segment
	output, errors    AppendFile
	completed, failed int64
	// unsynced is the error of the first sync that failed.
	unsynced error
}

// newResults starts this run's two segments after the ones in the checkpoint.
func (e *executor) newResults(ctx context.Context, job *Job, lease *Lease, saved *Checkpoint) (*results, error) {
	out := &results{segments: saved.Segments, completed: saved.Completed, failed: saved.Failed}
	// The fence in the name keeps every run to its own segments.
	outputID, errorID := job.ID+"-out-"+lease.Fence, job.ID+"-err-"+lease.Fence
	var err error
	if out.output, err = e.files.Append(ctx, job.Tenant, outputID); err != nil {
		return nil, err
	}
	if out.errors, err = e.files.Append(ctx, job.Tenant, errorID); err != nil {
		_ = out.output.Close()
		return nil, err
	}
	out.segments = append(out.segments, Segment{ID: outputID}, Segment{ID: errorID, Failed: true})
	return out, nil
}

func (r *results) write(result lineResult) error {
	file, segment := r.output, &r.segments[len(r.segments)-2]
	if result.failed {
		file, segment = r.errors, &r.segments[len(r.segments)-1]
	}
	if _, err := file.Write(result.record); err != nil {
		return err
	}
	// Only whole lines are counted, so what a failed write left behind is never read.
	segment.Bytes += int64(len(result.record))
	if result.failed {
		r.failed++
	} else {
		r.completed++
	}
	return nil
}

// sync makes what this run wrote durable, and keeps failing once it failed.
func (r *results) sync() error {
	// A disk reports lost bytes once, so a later sync that works would hide them.
	if r.unsynced == nil {
		r.unsynced = errors.Join(r.output.Sync(), r.errors.Sync())
	}
	return r.unsynced
}

func (r *results) close() {
	_ = r.output.Close()
	_ = r.errors.Close()
}

// checkpoint is everything the next run needs to go on after this one.
func (r *results) checkpoint(total int64, done lineSet) *Checkpoint {
	return &Checkpoint{Total: total, Completed: r.completed, Failed: r.failed, Segments: r.segments, Done: done}
}

// stoppable ends a long copy when ctx ends.
type stoppable struct {
	ctx context.Context
	r   io.Reader
}

func (s stoppable) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.r.Read(p)
}

// build copies the counted bytes of one kind of segment into a new result file, if there are any.
func (e *executor) build(ctx context.Context, job *Job, segments []Segment, failed bool, suffix string) (*File, error) {
	var size int64
	for _, segment := range segments {
		if segment.Failed == failed {
			size += segment.Bytes
		}
	}
	if size == 0 {
		return nil, nil
	}
	id := e.newID("file-")
	writer, err := e.files.NewWriter(ctx, job.Tenant, id)
	if err != nil {
		return nil, err
	}
	for _, segment := range segments {
		if segment.Failed != failed || segment.Bytes == 0 {
			continue
		}
		if err := e.copySegment(ctx, writer, job.Tenant, segment); err != nil {
			writer.Abort()
			return nil, err
		}
	}
	if _, err := writer.Commit(); err != nil {
		return nil, err
	}
	now := e.now()
	return &File{ID: id, Tenant: job.Tenant, Filename: job.ID + "_" + suffix + ".jsonl", Purpose: PurposeBatchOutput, Status: FileProcessed, Bytes: size, CreatedAt: now.Unix(), ExpiresAt: now.Add(resultExpiration).Unix()}, nil
}

// copySegment copies the bytes of a segment that its checkpoint counts.
func (e *executor) copySegment(ctx context.Context, w io.Writer, tenant string, segment Segment) error {
	file, err := e.files.Open(ctx, tenant, segment.ID)
	if err != nil {
		return err
	}
	defer file.Close()
	// Bytes after the count were written after the last checkpoint and belong to no done line.
	if _, err := io.CopyN(w, stoppable{ctx: ctx, r: file}, segment.Bytes); err != nil {
		return fmt.Errorf("batch: segment %s does not hold the %d bytes of its checkpoint: %w", segment.ID, segment.Bytes, err)
	}
	return nil
}

// publish builds the result files and lists them in the fenced step that ends the batch.
func (e *executor) publish(ctx context.Context, lease *Lease, job *Job, total int64, out *results, end Status) error {
	// The answers are paid for, so a run told to stop now still has publishWait to publish them.
	finish, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(e.publishWait, cancel) })()
	// Half a result is never published as a whole one.
	if end == "" && out.completed+out.failed != total {
		return fmt.Errorf("batch: %s has %d of its %d lines done and cannot complete", job.ID, out.completed+out.failed, total)
	}
	// With every line done the batch is finalizing, and the next run of it would only build the files.
	if end == "" {
		err := e.store.Transition(finish, lease, StatusInProgress, StatusFinalizing, nil, nil)
		switch {
		case errors.Is(err, ErrExpired):
			// Past its window the batch ends expired, with the same answers.
			end = StatusExpired
		case errors.Is(err, ErrStatusChanged):
			// A cancel came while the last lines were answered.
			end = StatusCancelled
		case err != nil:
			return err
		}
	}
	fields := map[string]string{"total": strconv.FormatInt(total, 10), "completed": strconv.FormatInt(out.completed, 10), "failed": strconv.FormatInt(out.failed, 10)}
	var records []*File
	for _, part := range []struct {
		failed        bool
		field, suffix string
	}{{false, "output_file_id", "output"}, {true, "error_file_id", "error"}} {
		record, err := e.build(finish, job, out.segments, part.failed, part.suffix)
		if err != nil {
			e.remove(finish, job, records)
			return err
		}
		if record != nil {
			records = append(records, record)
			fields[part.field] = record.ID
		}
	}
	from, to := StatusFinalizing, StatusCompleted
	switch end {
	case StatusCancelled:
		from, to = StatusCancelling, StatusCancelled
	case StatusExpired:
		from, to = StatusInProgress, StatusExpired
	case StatusFailed:
		from, to = StatusInProgress, StatusFailed
		fields["errors"] = e.tooManyAttempts()
	}
	err := e.store.Transition(finish, lease, from, to, fields, records)
	// A cancel that came while the batch was ending another way ends it cancelled, with the same files.
	if errors.Is(err, ErrStatusChanged) && from == StatusInProgress {
		to = StatusCancelled
		err = e.store.Transition(finish, lease, StatusCancelling, to, fields, records)
	}
	if err == nil {
		return nil
	}
	// A refused step never lands, so no record can ever point at these bytes.
	if errors.Is(err, ErrNotOwner) || errors.Is(err, ErrStatusChanged) {
		e.remove(finish, job, records)
		return err
	}
	// The step may have landed with only its answer lost; a batch finished under this fence is published.
	if current, getErr := e.store.GetJob(finish, job.ID); getErr == nil && current.Status == to && current.Fence == lease.Fence {
		return nil
	}
	// The step may still land and point at these bytes, so they stay for the cleanup; without records no client lists them.
	klog.Errorf("batch: the result files of %s are kept in case its last step still lands: %v", job.ID, err)
	return err
}

// remove deletes the bytes of result files that no record points at.
func (e *executor) remove(ctx context.Context, job *Job, files []*File) {
	for _, file := range files {
		if err := e.files.Remove(ctx, job.Tenant, file.ID); err != nil && !errors.Is(err, ErrNotFound) {
			klog.Errorf("batch: removing the result bytes of %s: %v", file.ID, err)
		}
	}
}
