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

package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/batch"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
)

// fakeModelServer answers chat completions and remembers every prompt and request ID it was sent.
type fakeModelServer struct {
	server     *httptest.Server
	mu         sync.Mutex
	prompts    map[string]int
	requestIDs []string
}

func newFakeModelServer(t *testing.T) *fakeModelServer {
	t.Helper()
	m := &fakeModelServer{prompts: map[string]int{}}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			return
		}
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &request)
		prompt := ""
		if len(request.Messages) > 0 {
			prompt = request.Messages[0].Content
		}
		m.mu.Lock()
		m.prompts[prompt]++
		m.requestIDs = append(m.requestIDs, r.Header.Get("X-Request-ID"))
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"re: %s"},"finish_reason":"stop"}]}`, prompt)
	}))
	t.Cleanup(m.server.Close)
	return m
}

// routedStore holds one model server with one pod, and a ModelRoute for model m.
func routedStore(t *testing.T, backend *httptest.Server) datastore.Store {
	t.Helper()
	address, err := url.Parse(backend.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(address.Port())
	require.NoError(t, err)
	model := "base"
	server := &aiv1alpha1.ModelServer{
		ObjectMeta: metav1.ObjectMeta{Name: "ms-1", Namespace: "default"},
		Spec:       aiv1alpha1.ModelServerSpec{Model: &model, WorkloadPort: aiv1alpha1.WorkloadPort{Port: int32(port)}, InferenceEngine: "vLLM"},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "default"}, Status: corev1.PodStatus{PodIP: address.Hostname(), Phase: corev1.PodRunning}}
	route := &aiv1alpha1.ModelRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "mr-1", Namespace: "default"},
		Spec:       aiv1alpha1.ModelRouteSpec{ModelName: "m", Rules: []*aiv1alpha1.Rule{{TargetModels: []*aiv1alpha1.TargetModel{{ModelServerName: "ms-1"}}}}},
	}
	store := datastore.New()
	require.NoError(t, store.AddOrUpdateModelServer(server, sets.New(types.NamespacedName{Name: "pod-1", Namespace: "default"})))
	require.NoError(t, store.AddOrUpdatePod(pod, []*aiv1alpha1.ModelServer{server}))
	require.NoError(t, store.AddOrUpdateModelRoute(route))
	return store
}

func batchLine(prompt string) string {
	return `{"custom_id":"` + prompt + `","method":"POST","url":"/v1/chat/completions","body":{"model":"m","messages":[{"role":"user","content":"` + prompt + `"}]}}` + "\n"
}

func TestABatchRunsThroughTheRouter(t *testing.T) {
	enableBatch(t)
	t.Setenv("ACCESS_LOG_ENABLED", "false")
	model := newFakeModelServer(t)
	r := NewRouter(routedStore(t, model.server), testRouterConfig, common.NewTransportRegistry())
	done := (&Server{}).startBatch(t.Context(), r)
	require.NotNil(t, done)
	t.Cleanup(func() { waitForBatch(done, 15*time.Second) })
	handler := defaultListener(t, r)

	uploaded := serve(handler, uploadRequest(t, batchLine("q1")+batchLine("q2"), ""))
	require.Equal(t, http.StatusOK, uploaded.Code, uploaded.Body.String())
	input, _ := decodeBody(t, uploaded)["id"].(string)
	create := httptest.NewRequest(http.MethodPost, "/v1/batches", bytes.NewBufferString(`{"input_file_id":"`+input+`","endpoint":"/v1/chat/completions","completion_window":"24h"}`))
	create.Header.Set("Content-Type", "application/json")
	created := serve(handler, create)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	id, _ := decodeBody(t, created)["id"].(string)

	var job map[string]any
	require.Eventually(t, func() bool {
		job = decodeBody(t, serve(handler, request(http.MethodGet, "/v1/batches/"+id, "")))
		return job["status"] == "completed"
	}, 30*time.Second, 20*time.Millisecond, "the worker runs the batch to the end")
	if errors, ok := job["error_file_id"].(string); ok {
		t.Fatalf("lines failed: %s", serve(handler, request(http.MethodGet, "/v1/files/"+errors+"/content", "")).Body.String())
	}
	assert.Equal(t, map[string]any{"total": float64(2), "completed": float64(2), "failed": float64(0)}, job["request_counts"])
	assert.Nil(t, job["error_file_id"])

	content := serve(handler, request(http.MethodGet, "/v1/files/"+job["output_file_id"].(string)+"/content", ""))
	require.Equal(t, http.StatusOK, content.Code, content.Body.String())
	answers := map[string]string{}
	scanner := bufio.NewScanner(strings.NewReader(content.Body.String()))
	for scanner.Scan() {
		var line struct {
			CustomID string `json:"custom_id"`
			Response struct {
				StatusCode int `json:"status_code"`
				Body       struct {
					Choices []struct {
						Message struct {
							Content string `json:"content"`
						} `json:"message"`
					} `json:"choices"`
				} `json:"body"`
			} `json:"response"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line), scanner.Text())
		require.Equal(t, http.StatusOK, line.Response.StatusCode)
		require.Len(t, line.Response.Body.Choices, 1)
		answers[line.CustomID] = line.Response.Body.Choices[0].Message.Content
	}
	assert.Equal(t, map[string]string{"q1": "re: q1", "q2": "re: q2"}, answers, "every line came back once, with the model's own answer")

	model.mu.Lock()
	defer model.mu.Unlock()
	assert.Equal(t, map[string]int{"q1": 1, "q2": 1}, model.prompts, "the model was asked each line once")
	for _, requestID := range model.requestIDs {
		assert.True(t, strings.HasPrefix(requestID, "batch_req_"), "the model sees the line's request ID, got %q", requestID)
	}
}

// The router has sent a 200 by the time the model server cuts its answer off, so the line itself must tell.
func TestACutOffAnswerFailsItsLine(t *testing.T) {
	enableBatch(t)
	t.Setenv("ACCESS_LOG_ENABLED", "false")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 500\r\n\r\n" + `{"id":"chatcmpl-1","choices":[`)
		_ = buffered.Flush()
	}))
	t.Cleanup(backend.Close)
	r := NewRouter(routedStore(t, backend), testRouterConfig, common.NewTransportRegistry())
	done := (&Server{}).startBatch(t.Context(), r)
	require.NotNil(t, done)
	t.Cleanup(func() { waitForBatch(done, 15*time.Second) })
	handler := defaultListener(t, r)

	uploaded := serve(handler, uploadRequest(t, batchLine("q1"), ""))
	require.Equal(t, http.StatusOK, uploaded.Code, uploaded.Body.String())
	input, _ := decodeBody(t, uploaded)["id"].(string)
	create := httptest.NewRequest(http.MethodPost, "/v1/batches", bytes.NewBufferString(`{"input_file_id":"`+input+`","endpoint":"/v1/chat/completions","completion_window":"24h"}`))
	create.Header.Set("Content-Type", "application/json")
	created := serve(handler, create)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	id, _ := decodeBody(t, created)["id"].(string)
	var job map[string]any
	require.Eventually(t, func() bool {
		job = decodeBody(t, serve(handler, request(http.MethodGet, "/v1/batches/"+id, "")))
		return job["status"] == "completed"
	}, 30*time.Second, 20*time.Millisecond)

	assert.Equal(t, map[string]any{"total": float64(1), "completed": float64(0), "failed": float64(1)}, job["request_counts"])
	assert.Nil(t, job["output_file_id"], "a cut-off answer is never in the output file")
	errors := serve(handler, request(http.MethodGet, "/v1/files/"+job["error_file_id"].(string)+"/content", ""))
	var line struct {
		Response any               `json:"response"`
		Error    map[string]string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(errors.Body.Bytes(), &line), errors.Body.String())
	assert.Nil(t, line.Response)
	assert.Equal(t, "invalid_response", line.Error["code"])
}

func TestBatchIdentityStandsInForAuthentication(t *testing.T) {
	quietGin(t)
	engine := gin.New()
	engine.Use(batchIdentity())
	engine.Any("/*path", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"user": c.GetString(common.UserIdKey)})
	})

	refused := serve(engine, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	assert.Equal(t, http.StatusForbidden, refused.Code, "a request without a batch identity is refused")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	identity := batch.Identity{Subject: "alice"}
	accepted := serve(engine, req.WithContext(batch.WithIdentity(req.Context(), identity)))
	require.Equal(t, http.StatusOK, accepted.Code)
	assert.Equal(t, map[string]any{"user": "alice"}, decodeBody(t, accepted))
}

func TestWaitForBatchIsBounded(t *testing.T) {
	waitForBatch(nil, time.Hour)
	closed := make(chan struct{})
	close(closed)
	waitForBatch(closed, time.Hour)
	start := time.Now()
	waitForBatch(make(chan struct{}), 20*time.Millisecond)
	assert.Less(t, time.Since(start), 5*time.Second, "a worker that never stops does not hold the router")
}

func TestASignedBatchBelongsToItsOwner(t *testing.T) {
	redisServer, _ := enableBatch(t)
	t.Setenv("ACCESS_LOG_ENABLED", "false")
	issuer := newTokenIssuer(t)
	model := newFakeModelServer(t)
	r := NewRouter(routedStore(t, model.server), issuer.routerConfig(t), common.NewTransportRegistry())
	done := (&Server{}).startBatch(t.Context(), r)
	require.NotNil(t, done)
	t.Cleanup(func() { waitForBatch(done, 15*time.Second) })
	handler := defaultListener(t, r)
	alice := issuer.token(t, "https://issuer.example", "alice")
	bob := issuer.token(t, "https://issuer.example", "bob")
	createAs := func(token, input string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/batches", bytes.NewBufferString(`{"input_file_id":"`+input+`","endpoint":"/v1/chat/completions","completion_window":"24h"}`))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return serve(handler, req)
	}

	uploaded := serve(handler, uploadRequest(t, batchLine("q1"), alice))
	require.Equal(t, http.StatusOK, uploaded.Code, uploaded.Body.String())
	input, _ := decodeBody(t, uploaded)["id"].(string)
	assert.Equal(t, http.StatusUnauthorized, createAs("", input).Code, "authentication runs before the batch API")
	assert.Equal(t, http.StatusBadRequest, createAs(bob, input).Code, "another tenant's file cannot start a batch")
	created := createAs(alice, input)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	id, _ := decodeBody(t, created)["id"].(string)

	assert.Equal(t, http.StatusNotFound, serve(handler, request(http.MethodGet, "/v1/batches/"+id, bob)).Code, "another tenant sees no batch")
	var job map[string]any
	require.Eventually(t, func() bool {
		job = decodeBody(t, serve(handler, request(http.MethodGet, "/v1/batches/"+id, alice)))
		return job["status"] == "completed"
	}, 30*time.Second, 20*time.Millisecond)
	assert.Equal(t, "alice", redisServer.HGet("kthena:batch:{b}:job:"+id, "subject"), "the lines run as the token's subject")
	output := job["output_file_id"].(string)
	assert.Equal(t, http.StatusOK, serve(handler, request(http.MethodGet, "/v1/files/"+output+"/content", alice)).Code)
	assert.Equal(t, http.StatusNotFound, serve(handler, request(http.MethodGet, "/v1/files/"+output+"/content", bob)).Code, "the results belong to the owner")
}

func TestTheLeaseLengthComesFromTheEnvironment(t *testing.T) {
	redisServer, _ := enableBatch(t)
	t.Setenv("BATCH_LEASE_TTL", "2m")
	t.Setenv("ACCESS_LOG_ENABLED", "false")
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The router also asks the pod for its metrics.
		if r.URL.Path != "/v1/chat/completions" {
			return
		}
		once.Do(func() { close(reached) })
		<-release
	}))
	t.Cleanup(backend.Close)
	// The held line is let go before the server closes, which waits for it.
	t.Cleanup(func() { close(release) })
	r := NewRouter(routedStore(t, backend), testRouterConfig, common.NewTransportRegistry())
	done := (&Server{}).startBatch(t.Context(), r)
	require.NotNil(t, done)
	t.Cleanup(func() { waitForBatch(done, 15*time.Second) })
	handler := defaultListener(t, r)

	uploaded := serve(handler, uploadRequest(t, batchLine("q1"), ""))
	require.Equal(t, http.StatusOK, uploaded.Code, uploaded.Body.String())
	input, _ := decodeBody(t, uploaded)["id"].(string)
	create := httptest.NewRequest(http.MethodPost, "/v1/batches", bytes.NewBufferString(`{"input_file_id":"`+input+`","endpoint":"/v1/chat/completions","completion_window":"24h"}`))
	create.Header.Set("Content-Type", "application/json")
	created := serve(handler, create)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	id, _ := decodeBody(t, created)["id"].(string)
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the worker never ran the batch")
	}

	end, err := redisServer.ZScore(batch.DefaultKeyPrefix+"active", id)
	require.NoError(t, err, "a running batch has a lease")
	left := time.Until(time.UnixMilli(int64(end)))
	assert.Greater(t, left, 90*time.Second, "the lease is two minutes long, not the default 30 s")
	assert.LessOrEqual(t, left, 2*time.Minute)
}

func TestTheAttemptLimitComesFromTheEnvironment(t *testing.T) {
	redisServer, _ := enableBatch(t)
	t.Setenv("BATCH_MAX_ATTEMPTS", "1")
	r := newBatchRouter(t, testRouterConfig)
	handler := defaultListener(t, r)
	uploaded := serve(handler, uploadRequest(t, batchLine("q1"), ""))
	require.Equal(t, http.StatusOK, uploaded.Code, uploaded.Body.String())
	input, _ := decodeBody(t, uploaded)["id"].(string)
	create := httptest.NewRequest(http.MethodPost, "/v1/batches", bytes.NewBufferString(`{"input_file_id":"`+input+`","endpoint":"/v1/chat/completions","completion_window":"24h"}`))
	create.Header.Set("Content-Type", "application/json")
	created := serve(handler, create)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	id, _ := decodeBody(t, created)["id"].(string)
	// One run failed to go on with the batch, and one to give it up.
	redisServer.HSet(batch.DefaultKeyPrefix+"job:"+id, "attempts", "2")

	var got map[string]any
	require.Eventually(t, func() bool {
		got = decodeBody(t, serve(handler, request(http.MethodGet, "/v1/batches/"+id, "")))
		return got["status"] == "failed"
	}, 15*time.Second, 50*time.Millisecond, "the third claim ends the batch")
	assert.NotNil(t, got["failed_at"])
	want := map[string]any{"code": "too_many_attempts", "message": "The batch reached its attempt limit of 1 without progress.", "param": nil, "line": nil}
	assert.Equal(t, map[string]any{"object": "list", "data": []any{want}}, got["errors"])
}
