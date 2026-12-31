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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const chatLine = `{"custom_id":"q1","method":"POST","url":"/v1/chat/completions","body":{"model":"m","messages":[]}}` + "\n"

func createRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, batchesPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func createBody(input string) string {
	return `{"input_file_id":"` + input + `","endpoint":"/v1/chat/completions","completion_window":"24h"}`
}

func mustCreate(t *testing.T, api *testAPI, tenant, input string) map[string]any {
	t.Helper()
	rec := api.call(t, tenant, createRequest(createBody(input)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return decode(t, rec)
}

func TestCreateAndGetABatch(t *testing.T) {
	api := newTestAPI(t)
	api.service.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	input := mustUpload(t, api, "alice", chatLine)

	body := `{"input_file_id":"` + input + `","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"run":"7"}}`
	rec := api.call(t, "alice", createRequest(body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	created := decode(t, rec)
	id, _ := created["id"].(string)
	assert.True(t, strings.HasPrefix(id, "batch_"), id)
	want := map[string]any{
		"id":                id,
		"object":            "batch",
		"endpoint":          "/v1/chat/completions",
		"model":             nil,
		"errors":            nil,
		"input_file_id":     input,
		"completion_window": "24h",
		"status":            "validating",
		"output_file_id":    nil,
		"error_file_id":     nil,
		"created_at":        float64(1_800_000_000),
		"in_progress_at":    nil,
		"expires_at":        float64(1_800_000_000 + 24*3600),
		"finalizing_at":     nil,
		"completed_at":      nil,
		"failed_at":         nil,
		"expired_at":        nil,
		"cancelling_at":     nil,
		"cancelled_at":      nil,
		"request_counts":    map[string]any{"total": float64(0), "completed": float64(0), "failed": float64(0)},
		"usage":             nil,
		"metadata":          map[string]any{"run": "7"},
	}
	assert.Equal(t, want, created, "every field of the OpenAI batch object is there, unset ones as null")

	got := api.call(t, "alice", httptest.NewRequest(http.MethodGet, batchesPath+"/"+id, nil))
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())
	assert.Equal(t, want, decode(t, got))

	job, err := api.store.GetJob(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "alice", job.Subject, "the lines will run as the caller")
	assert.Equal(t, tenantID("", "alice"), job.Tenant)
}

func TestCreateBatchChecksTheRequest(t *testing.T) {
	long := func(n int) string { return strings.Repeat("é", n) }
	pairs := func(n int) string {
		parts := make([]string, 0, n)
		for i := 0; i < n; i++ {
			parts = append(parts, fmt.Sprintf(`"k%d":"v"`, i))
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	cases := []struct {
		name   string
		body   string
		status int
		param  any
	}{
		{"not JSON", `input_file_id=file-1`, http.StatusBadRequest, nil},
		{"a JSON array", `[]`, http.StatusBadRequest, nil},
		{"two objects", createBody("INPUT") + `{}`, http.StatusBadRequest, nil},
		{"two whole requests", createBody("INPUT") + createBody("INPUT"), http.StatusBadRequest, nil},
		{"text after the object", createBody("INPUT") + `x`, http.StatusBadRequest, nil},
		{"an unknown parameter", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","output_expires_after":{"anchor":"created_at","seconds":3600}}`, http.StatusBadRequest, "output_expires_after"},
		{"no input file", `{"endpoint":"/v1/chat/completions","completion_window":"24h"}`, http.StatusBadRequest, "input_file_id"},
		{"another endpoint", `{"input_file_id":"INPUT","endpoint":"/v1/embeddings","completion_window":"24h"}`, http.StatusBadRequest, "endpoint"},
		{"no endpoint", `{"input_file_id":"INPUT","completion_window":"24h"}`, http.StatusBadRequest, "endpoint"},
		{"another window", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"48h"}`, http.StatusBadRequest, "completion_window"},
		{"metadata that is not text", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"n":1}}`, http.StatusBadRequest, nil},
		{"16 metadata pairs", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":` + pairs(16) + `}`, http.StatusOK, nil},
		{"17 metadata pairs", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":` + pairs(17) + `}`, http.StatusBadRequest, "metadata"},
		{"a 64 character key", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"` + long(64) + `":"v"}}`, http.StatusOK, nil},
		{"a 65 character key", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"` + long(65) + `":"v"}}`, http.StatusBadRequest, "metadata"},
		{"a 512 character value", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"k":"` + long(512) + `"}}`, http.StatusOK, nil},
		{"a 513 character value", `{"input_file_id":"INPUT","endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"k":"` + long(513) + `"}}`, http.StatusBadRequest, "metadata"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newTestAPI(t)
			input := mustUpload(t, api, "alice", chatLine)
			rec := api.call(t, "alice", createRequest(strings.ReplaceAll(tc.body, "INPUT", input)))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status != http.StatusOK {
				body := errorOf(t, rec)
				assert.Equal(t, errInvalidRequest, body["type"])
				assert.Equal(t, tc.param, body["param"])
				assert.False(t, api.mini.Exists(api.store.queueKey()), "a refused request queues nothing")
			}
		})
	}
}

func TestCreateBatchSaysTheInputFileIsMissing(t *testing.T) {
	api := newTestAPI(t)
	rec := api.call(t, "alice", createRequest(`{"endpoint":"/v1/chat/completions","completion_window":"24h"}`))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, "input_file_id is required", errorOf(t, rec)["message"], "an empty ID is named as missing, not looked up")
}

func TestCreateBatchRefusesAnOversizedBody(t *testing.T) {
	api := newTestAPI(t)
	body := `{"input_file_id":"` + strings.Repeat("x", maxCreateBody) + `"}`
	rec := api.call(t, "alice", createRequest(body))
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
}

func TestCreateBatchRefusesAnUnusableInput(t *testing.T) {
	api := newTestAPI(t)
	bobs := mustUpload(t, api, "bob", chatLine)
	for name, input := range map[string]string{"missing": "file-none", "another tenant's": bobs} {
		t.Run(name, func(t *testing.T) {
			rec := api.call(t, "alice", createRequest(createBody(input)))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			body := errorOf(t, rec)
			assert.Equal(t, "input_file_id", body["param"])
			assert.Equal(t, "no such file: "+input, body["message"], "another tenant's file looks exactly like a missing one")
		})
	}
	t.Run("a result file", func(t *testing.T) {
		require.NoError(t, api.store.CreateFile(context.Background(), &File{ID: "file-out", Tenant: tenantID("", "alice"), Purpose: PurposeBatchOutput, CreatedAt: 1}))
		rec := api.call(t, "alice", createRequest(createBody("file-out")))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Equal(t, "input_file_id", errorOf(t, rec)["param"])
	})
}

func TestGetBatchIsOnlyForItsOwner(t *testing.T) {
	api := newTestAPI(t)
	id := mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))["id"].(string)
	for name, call := range map[string]func() *httptest.ResponseRecorder{
		"another tenant": func() *httptest.ResponseRecorder {
			return api.call(t, "bob", httptest.NewRequest(http.MethodGet, batchesPath+"/"+id, nil))
		},
		"a missing batch": func() *httptest.ResponseRecorder {
			return api.call(t, "alice", httptest.NewRequest(http.MethodGet, batchesPath+"/batch_none", nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := call()
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Equal(t, "id", errorOf(t, rec)["param"])
		})
	}
}

func TestListBatches(t *testing.T) {
	api := newTestAPI(t)
	// Redis checks the input's expiry on its own clock, so this clock starts now, one second per call.
	clock := time.Now()
	api.service.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))["id"].(string))
	}
	list := func(tenant, query string) *httptest.ResponseRecorder {
		return api.call(t, tenant, httptest.NewRequest(http.MethodGet, batchesPath+query, nil))
	}
	listed := func(rec *httptest.ResponseRecorder) []string {
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got []string
		for _, item := range decode(t, rec)["data"].([]any) {
			got = append(got, item.(map[string]any)["id"].(string))
		}
		return got
	}

	newestFirst := []string{ids[2], ids[1], ids[0]}
	assert.Equal(t, newestFirst, listed(list("alice", "")))
	assert.Equal(t, newestFirst, listed(list("alice", "?order=asc")), "a batch list has no order")
	assert.Equal(t, newestFirst, listed(list("alice", "?limit=10000")), "a limit above the page size is clamped, not refused")
	assert.Equal(t, newestFirst, listed(list("alice", "?limit=99999999999999999999")), "also one too large for an int")

	body := decode(t, list("alice", "?limit=2"))
	assert.Equal(t, "list", body["object"])
	assert.Equal(t, true, body["has_more"])
	assert.Equal(t, ids[2], body["first_id"])
	assert.Equal(t, ids[1], body["last_id"])
	first := body["data"].([]any)[0].(map[string]any)
	assert.Equal(t, "batch", first["object"], "each item is a whole batch object")
	assert.Equal(t, "validating", first["status"])
	assert.Equal(t, []string{ids[0]}, listed(list("alice", "?limit=2&after="+ids[1])))

	for query, param := range map[string]string{"?limit=0": "limit", "?limit=x": "limit", "?after=batch_unknown": "after"} {
		rec := list("alice", query)
		assert.Equal(t, http.StatusBadRequest, rec.Code, query)
		assert.Equal(t, param, errorOf(t, rec)["param"], query)
	}

	body = decode(t, list("bob", ""))
	assert.Empty(t, body["data"])
	assert.Nil(t, body["first_id"])
	assert.Nil(t, body["last_id"])
	assert.Equal(t, false, body["has_more"])
}

func cancelRequest(id string) *http.Request {
	return httptest.NewRequest(http.MethodPost, batchesPath+"/"+id+"/cancel", nil)
}

func TestCancelAQueuedBatch(t *testing.T) {
	api := newTestAPI(t)
	input := mustUpload(t, api, "alice", chatLine)
	id := mustCreate(t, api, "alice", input)["id"].(string)

	for _, try := range []string{"cancel", "a retried cancel"} {
		rec := api.call(t, "alice", cancelRequest(id))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		body := decode(t, rec)
		assert.Equal(t, "cancelled", body["status"], try)
		assert.NotNil(t, body["cancelling_at"], try)
		assert.NotNil(t, body["cancelled_at"], try)
	}
	assert.False(t, api.mini.Exists(api.store.fileRefsKey(input)), "the input is no longer held")
}

func TestCancelABatchThatRan(t *testing.T) {
	api := newTestAPI(t)
	id := mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))["id"].(string)
	lease, err := api.store.Claim(context.Background(), "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)

	rec := api.call(t, "alice", cancelRequest(id))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := decode(t, rec)
	assert.Equal(t, "cancelling", body["status"])
	assert.NotNil(t, body["cancelling_at"])
	assert.Nil(t, body["cancelled_at"], "its run ends it")
}

func TestCancelIsRefusedOnceEveryLineIsDone(t *testing.T) {
	// A finalizing batch has every line answered, so it completes.
	for _, status := range []Status{StatusFinalizing, StatusCompleted, StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			api := newTestAPI(t)
			ctx := context.Background()
			id := mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))["id"].(string)
			lease, err := api.store.Claim(ctx, "pod-a", newFence(), time.Minute)
			require.NoError(t, err)
			require.NoError(t, api.store.Transition(ctx, lease, StatusInProgress, status, nil, nil))

			rec := api.call(t, "alice", cancelRequest(id))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			body := errorOf(t, rec)
			assert.Equal(t, errInvalidRequest, body["type"])
			assert.Equal(t, "cannot cancel a batch that is "+string(status), body["message"])
			job, err := api.store.GetJob(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, status, job.Status)
		})
	}
}

func TestCancelBatchIsOnlyForItsOwner(t *testing.T) {
	api := newTestAPI(t)
	id := mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))["id"].(string)
	for _, who := range [][2]string{{"bob", id}, {"alice", "batch_none"}} {
		rec := api.call(t, who[0], cancelRequest(who[1]))
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Equal(t, "id", errorOf(t, rec)["param"])
	}
	rec := api.call(t, "alice", httptest.NewRequest(http.MethodGet, batchesPath+"/"+id, nil))
	assert.Equal(t, "validating", decode(t, rec)["status"], "another tenant cannot cancel it")
}

func TestCancelNeedsItsExactRoute(t *testing.T) {
	api := newTestAPI(t)
	id := mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))["id"].(string)
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, batchesPath+"/"+id+"/stop", nil),
		httptest.NewRequest(http.MethodPost, batchesPath+"/"+id+"/cancel/now", nil),
		httptest.NewRequest(http.MethodGet, batchesPath+"/"+id+"/cancel", nil),
		httptest.NewRequest(http.MethodPut, batchesPath+"/"+id+"/cancel", nil),
	} {
		rec := api.call(t, "alice", req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s", req.Method, req.URL.Path)
	}
	rec := api.call(t, "alice", httptest.NewRequest(http.MethodGet, batchesPath+"/"+id, nil))
	assert.Equal(t, "validating", decode(t, rec)["status"], "only POST .../cancel cancels")
}

// failingJobs answers every batch call with an outage, while files keep working.
type failingJobs struct{ Store }

func (failingJobs) CreateJob(context.Context, *Job) error {
	return errors.New("i/o timeout")
}

func (failingJobs) GetJob(context.Context, string) (*Job, error) {
	return nil, errors.New("i/o timeout")
}

func (failingJobs) ListJobs(context.Context, string, string, int) ([]*Job, bool, error) {
	return nil, false, errors.New("i/o timeout")
}

func (failingJobs) CancelJob(context.Context, string, string) (Status, error) {
	return "", errors.New("i/o timeout")
}

func TestBatchesAnswer503WhenTheStoreIsDown(t *testing.T) {
	api := newTestAPI(t)
	input := mustUpload(t, api, "alice", chatLine)
	api.service.store = failingJobs{api.store}
	for name, req := range map[string]*http.Request{
		"create": createRequest(createBody(input)),
		"get":    httptest.NewRequest(http.MethodGet, batchesPath+"/batch_1", nil),
		"list":   httptest.NewRequest(http.MethodGet, batchesPath, nil),
		"cancel": cancelRequest("batch_1"),
	} {
		t.Run(name, func(t *testing.T) {
			rec := api.call(t, "alice", req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			assert.Equal(t, errAPI, errorOf(t, rec)["type"])
		})
	}
}

// A line carries no Gateway listener, so in Gateway API mode a batch is refused before anything is queued.
func TestCreateBatchIsRefusedInGatewayAPIMode(t *testing.T) {
	api := newTestAPI(t)
	api.service.config.GatewayAPI = true
	input := mustUpload(t, api, "alice", chatLine)

	rec := api.call(t, "alice", createRequest(createBody(input)))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	body := errorOf(t, rec)
	assert.Equal(t, errInvalidRequest, body["type"])
	assert.Contains(t, body["message"], "Gateway API mode")
	assert.False(t, api.mini.Exists(api.store.queueKey()), "nothing is queued")
}

func TestUnknownBatchRoutesAre404(t *testing.T) {
	api := newTestAPI(t)
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodDelete, batchesPath+"/batch_1", nil),
		httptest.NewRequest(http.MethodPost, batchesPath+"/batch_1", nil),
		httptest.NewRequest(http.MethodGet, batchesPath+"/batch_1/results", nil),
		httptest.NewRequest(http.MethodPut, batchesPath, nil),
		httptest.NewRequest(http.MethodDelete, batchesPath, nil),
	} {
		rec := api.call(t, "alice", req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s %s", req.Method, req.URL.Path)
	}
}

func TestCreateBatchOverHTTP2(t *testing.T) {
	api := newTestAPI(t)
	input := mustUpload(t, api, "alice", chatLine)
	server := http2Service(t, api)
	req, err := http.NewRequest(http.MethodPost, server.URL+batchesPath, strings.NewReader(createBody(input)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, 2, resp.ProtoMajor)
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
}

// lostCreateReply stores the batch and then loses the answer.
type lostCreateReply struct{ Store }

func (s lostCreateReply) CreateJob(ctx context.Context, job *Job) error {
	if err := s.Store.CreateJob(ctx, job); err != nil {
		return err
	}
	return errors.New("i/o timeout")
}

// A create that stops sending, inside its object or after it, must not hold a handler and a connection forever.
func TestAStalledCreateIsCutOff(t *testing.T) {
	cases := []struct {
		name string
		sent string
	}{
		{"inside the object", `{"input_file_id":`},
		{"after the object", createBody("file-1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newTestAPI(t)
			api.service.uploadIdle = 200 * time.Millisecond
			conn := dialService(t, api)
			_, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: kthena\r\nContent-Type: application/json\r\nContent-Length: 100000\r\n\r\n%s", batchesPath, tc.sent)
			require.NoError(t, err)

			assert.Equal(t, http.StatusRequestTimeout, readStatus(t, conn, 3*time.Second))
		})
	}
}

func TestAStalledCreateOverHTTP2IsCutOff(t *testing.T) {
	api := newTestAPI(t)
	api.service.uploadIdle = 200 * time.Millisecond
	server := http2Service(t, api)
	body, sender := io.Pipe()
	t.Cleanup(func() { _ = sender.Close() })
	go func() { _, _ = io.WriteString(sender, `{"input_file_id":`) }()
	req, err := http.NewRequest(http.MethodPost, server.URL+batchesPath, body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	client := server.Client()
	client.Timeout = 5 * time.Second

	resp, err := client.Do(req)
	require.NoError(t, err, "the stalled create must be answered")
	defer resp.Body.Close()
	require.Equal(t, "HTTP/2.0", resp.Proto)
	assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
}

func TestACreateWhoseAnswerWasLostStillAnswersTheBatch(t *testing.T) {
	api := newTestAPI(t)
	input := mustUpload(t, api, "alice", chatLine)
	api.service.store = lostCreateReply{api.store}
	rec := api.call(t, "alice", createRequest(createBody(input)))
	require.Equal(t, http.StatusOK, rec.Code, "the batch is there, so the client must not create it again: %s", rec.Body.String())
	members, err := api.mini.ZMembers(api.store.queueKey())
	require.NoError(t, err)
	assert.Equal(t, []string{decode(t, rec)["id"].(string)}, members)
}

func TestGetShowsWhenABatchExpired(t *testing.T) {
	api := newTestAPI(t)
	created := mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))
	expires := int64(created["expires_at"].(float64))
	api.mini.SetTime(time.Unix(expires, 0))
	lease, err := api.store.Claim(context.Background(), "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	assert.Nil(t, lease, "a batch past its window is not run")

	body := decode(t, api.call(t, "alice", httptest.NewRequest(http.MethodGet, batchesPath+"/"+created["id"].(string), nil)))
	assert.Equal(t, "expired", body["status"])
	assert.Equal(t, float64(expires), body["expired_at"])
	assert.Nil(t, body["in_progress_at"])
	assert.Nil(t, body["output_file_id"])
}

func TestAFailedBatchShowsWhyItFailed(t *testing.T) {
	api := newTestAPI(t)
	ctx := context.Background()
	id := mustCreate(t, api, "alice", mustUpload(t, api, "alice", chatLine))["id"].(string)
	lease, err := api.store.Claim(ctx, "pod-a", newFence(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, lease)
	errs := `[{"code":"too_many_attempts","message":"it kept failing","param":null,"line":null}]`
	require.NoError(t, api.store.Transition(ctx, lease, StatusInProgress, StatusFailed, map[string]string{"errors": errs}, nil))

	rec := api.call(t, "alice", httptest.NewRequest(http.MethodGet, batchesPath+"/"+id, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decode(t, rec)
	assert.Equal(t, "failed", got["status"])
	assert.NotNil(t, got["failed_at"])
	want := map[string]any{"object": "list", "data": []any{map[string]any{"code": "too_many_attempts", "message": "it kept failing", "param": nil, "line": nil}}}
	assert.Equal(t, want, got["errors"], "the errors list has the OpenAI shape")
}
