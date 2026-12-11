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
	defaultMaxLineBytes = int64(1 << 20)
	progressEvery       = 200
	progressAfter       = 5 * time.Second
	// publishTimeout bounds publishing, which runs on after shutdown starts and must end inside the router's wait.
	publishTimeout = 10 * time.Second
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
	progressEvery int
	progressAfter time.Duration
}

func newExecutor(store Store, files FileStore, dispatcher Dispatcher) *executor {
	return &executor{store: store, files: files, dispatcher: dispatcher, now: time.Now, newID: newID, concurrency: defaultConcurrency, maxLine: defaultMaxLineBytes, progressEvery: progressEvery, progressAfter: progressAfter}
}

// run answers every line of the batch and publishes the result files; a cancel or the end of its window ends it early with an error line for each line not answered, and any other stop publishes nothing.
func (e *executor) run(ctx context.Context, lease *Lease) error {
	job, err := e.store.GetJob(ctx, lease.JobID)
	if err != nil {
		return err
	}
	total, err := e.count(ctx, job)
	if err != nil {
		return err
	}
	end, err := e.store.Progress(ctx, lease, total, 0, 0)
	if err != nil {
		return err
	}
	out, err := e.newResults(ctx, job)
	if err != nil {
		return err
	}
	defer out.abort()
	done := newLineSet(total)
	if end == "" {
		if end, err = e.answer(ctx, lease, job, total, out, done); err != nil {
			return err
		}
	}
	if end != "" {
		if err := e.writeUnfinished(ctx, job, end, out, done); err != nil {
			return err
		}
	}
	return e.publish(ctx, lease, job, total, out, end)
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

// answer sends the lines with at most concurrency in flight and writes each answer as it arrives, until every line is answered or a cancel or the end of the window ends the batch early.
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
	go e.send(runCtx, job, newLineReader(input, e.maxLine), answered, readErr)

	// The counts are also written on a timer, so a cancel or the end of the window reaches a run whose lines take long.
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
			// A run that stops for good publishes nothing, and a line cut off by an early end gets its error line later.
			if failure != nil || ctx.Err() != nil || result.aborted {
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
		next, err := e.store.Progress(ctx, lease, total, out.completed, out.failed)
		switch {
		case errors.Is(err, ErrNotOwner):
			failure = err
			stop()
		case err != nil:
			// The counts are only for the client to watch; publishing writes the final ones.
			klog.Errorf("batch: cannot update the counts of %s: %v", job.ID, err)
		case next != "":
			// The lines in flight are aborted; every line not answered gets its error line once the sender has stopped.
			end = next
			stop()
		}
	}
	if failure != nil {
		return "", failure
	}
	// After an early end the reader stops on purpose.
	if err := <-readErr; err != nil && end == "" {
		return "", err
	}
	return end, ctx.Err()
}

// send reads the lines and answers each in its own goroutine, closing answered once every one has reported.
func (e *executor) send(ctx context.Context, job *Job, lines *lineReader, answered chan<- lineResult, readErr chan<- error) {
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
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			readErr <- ctx.Err()
			return
		}
		// A slot freed by an aborted line can come with the stop; the stop wins, so no line is sent after it.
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

// unfinished is the error of a line that a cancel or the end of the window kept from finishing.
var unfinished = map[Status]lineError{
	StatusCancelled: {Code: "batch_cancelled", Message: "This request could not be executed before the batch was cancelled."},
	StatusExpired:   {Code: "batch_expired", Message: "This request could not be executed before the completion window expired."},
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

// customIDOf reads only the custom_id of a line, so a line that was never sent is still named when it can be.
func customIDOf(raw []byte) string {
	var line struct {
		CustomID string `json:"custom_id"`
	}
	if json.Unmarshal(raw, &line) != nil {
		return ""
	}
	return line.CustomID
}

// lineSet marks the lines of the input that are finished, one bit per line.
type lineSet []uint64

func newLineSet(lines int64) lineSet {
	return make(lineSet, (lines+63)/64)
}

func (s lineSet) add(line int64) {
	if line < int64(len(s))*64 {
		s[line/64] |= 1 << (line % 64)
	}
}

func (s lineSet) has(line int64) bool {
	return line < int64(len(s))*64 && s[line/64]&(1<<(line%64)) != 0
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
	// A request the run stopped on its way did not finish; it gets its error line after the stop.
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

// results are the output and error files of one run, under IDs no other run uses.
type results struct {
	output, errors    FileWriter
	outputID, errorID string
	completed, failed int64
	published         bool
}

func (e *executor) newResults(ctx context.Context, job *Job) (*results, error) {
	out := &results{outputID: e.newID("file-"), errorID: e.newID("file-")}
	var err error
	if out.output, err = e.files.NewWriter(ctx, job.Tenant, out.outputID); err != nil {
		return nil, err
	}
	if out.errors, err = e.files.NewWriter(ctx, job.Tenant, out.errorID); err != nil {
		out.output.Abort()
		return nil, err
	}
	return out, nil
}

func (r *results) write(result lineResult) error {
	target := r.output
	if result.failed {
		target = r.errors
	}
	if _, err := target.Write(result.record); err != nil {
		return err
	}
	if result.failed {
		r.failed++
	} else {
		r.completed++
	}
	return nil
}

// abort throws away both files unless they were published.
func (r *results) abort() {
	if !r.published {
		r.output.Abort()
		r.errors.Abort()
	}
}

// resultPart is one result file of a run on its way to being published.
type resultPart struct {
	lines  int64
	writer FileWriter
	id     string
	field  string
	suffix string
}

// publish makes the result files durable, then records them and ends the batch in one fenced step, so a client lists only the files of a batch that has ended.
func (e *executor) publish(ctx context.Context, lease *Lease, job *Job, total int64, out *results, end Status) error {
	// The answers are paid for, so a shutdown that starts now does not throw them away.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	fields := map[string]string{"total": strconv.FormatInt(total, 10), "completed": strconv.FormatInt(out.completed, 10), "failed": strconv.FormatInt(out.failed, 10)}
	var parts []resultPart
	for _, part := range []resultPart{
		{lines: out.completed, writer: out.output, id: out.outputID, field: "output_file_id", suffix: "output"},
		{lines: out.failed, writer: out.errors, id: out.errorID, field: "error_file_id", suffix: "error"},
	} {
		if part.lines == 0 {
			part.writer.Abort()
			continue
		}
		parts = append(parts, part)
	}
	records := make([]*File, 0, len(parts))
	for i, part := range parts {
		size, err := part.writer.Commit()
		if err != nil {
			e.remove(finish, job, parts[:i])
			return err
		}
		now := e.now()
		records = append(records, &File{ID: part.id, Tenant: job.Tenant, Filename: job.ID + "_" + part.suffix + ".jsonl", Purpose: PurposeBatchOutput, Status: FileProcessed, Bytes: size, CreatedAt: now.Unix(), ExpiresAt: now.Add(resultExpiration).Unix()})
		fields[part.field] = part.id
	}
	out.published = true
	from, to := StatusInProgress, StatusCompleted
	switch end {
	case StatusCancelled:
		from, to = StatusCancelling, StatusCancelled
	case StatusExpired:
		to = StatusExpired
	}
	err := e.store.Transition(finish, lease, from, to, fields, records)
	// Past its window the batch ends expired, with the same files.
	if errors.Is(err, ErrExpired) {
		to = StatusExpired
		err = e.store.Transition(finish, lease, from, to, fields, records)
	}
	// A cancel that came while the run was ending ends the batch with the same files.
	if errors.Is(err, ErrStatusChanged) && from == StatusInProgress {
		to = StatusCancelled
		err = e.store.Transition(finish, lease, StatusCancelling, to, fields, records)
	}
	if err == nil {
		return nil
	}
	// A refused step never lands, so no record can ever point at these bytes.
	if errors.Is(err, ErrNotOwner) || errors.Is(err, ErrStatusChanged) {
		e.remove(finish, job, parts)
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
func (e *executor) remove(ctx context.Context, job *Job, parts []resultPart) {
	for _, part := range parts {
		if err := e.files.Remove(ctx, job.Tenant, part.id); err != nil && !errors.Is(err, ErrNotFound) {
			klog.Errorf("batch: removing the result bytes of %s: %v", part.id, err)
		}
	}
}
