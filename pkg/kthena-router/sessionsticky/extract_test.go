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

package sessionsticky

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

func TestExtractSessionKey_HeaderFirstWins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/v1/foo?sid=q1", nil)
	req.Header.Set("X-A", "a1")
	req.Header.Set("X-B", "b1")
	c.Request = req

	spec := &networkingv1alpha1.SessionSticky{
		Sources: []networkingv1alpha1.SessionKeySource{
			{Type: networkingv1alpha1.SessionKeySourceHeader, Name: "X-A"},
			{Type: networkingv1alpha1.SessionKeySourceQuery, Name: "sid"},
		},
	}
	got := ExtractSessionKey(c, spec, nil)
	require.Equal(t, "a1", got)
}

func TestExtractSessionKey_QueryFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/v1/foo?sid=qval", nil)
	c.Request = req

	spec := &networkingv1alpha1.SessionSticky{
		Sources: []networkingv1alpha1.SessionKeySource{
			{Type: networkingv1alpha1.SessionKeySourceHeader, Name: "Missing"},
			{Type: networkingv1alpha1.SessionKeySourceQuery, Name: "sid"},
		},
	}
	require.Equal(t, "qval", ExtractSessionKey(c, spec, nil))
}

func TestExtractSessionKey_Cookie(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: "cval"})
	c.Request = req

	spec := &networkingv1alpha1.SessionSticky{
		Sources: []networkingv1alpha1.SessionKeySource{
			{Type: networkingv1alpha1.SessionKeySourceCookie, Name: "sid"},
		},
	}
	require.Equal(t, "cval", ExtractSessionKey(c, spec, nil))
}

func TestExtractSessionKey_NilSpec(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	require.Equal(t, "", ExtractSessionKey(c, nil, nil))
}

func TestExtractSessionKey_ConfiguredSourceBeatsNativeHarness(t *testing.T) {
	c := nativeStickyContext(t)
	c.Request.Header.Set("X-Session-ID", "configured")
	c.Request.Header.Set("thread-id", "codex-thread")
	c.Request.Header.Set("x-deepseek-harness-session-id", "dsh-sess")

	spec := &networkingv1alpha1.SessionSticky{
		Sources: []networkingv1alpha1.SessionKeySource{
			{Type: networkingv1alpha1.SessionKeySourceHeader, Name: "X-Session-ID"},
		},
	}
	require.Equal(t, "configured", ExtractSessionKey(c, spec, nil))
}

func TestExtractSessionKey_NativeIdentities(t *testing.T) {
	spec := headerSpecForNative()
	tests := []struct {
		name    string
		path    string
		headers map[string]string
		body    string
		want    string
	}{
		{
			name:    "codex thread-id",
			headers: map[string]string{"thread-id": "codex-thread", "session-id": "codex-sess"},
			want:    "codex-thread",
		},
		{
			name:    "codex session-id alone is ignored",
			headers: map[string]string{"session-id": "codex-sess"},
			want:    "",
		},
		{
			name: "claude child agent",
			headers: map[string]string{
				"x-claude-code-session-id": "claude-root",
				"x-claude-code-agent-id":   "claude-child",
			},
			want: "claude-child",
		},
		{
			name:    "claude root session",
			headers: map[string]string{"x-claude-code-session-id": "claude-root"},
			want:    "claude-root",
		},
		{
			name:    "opencode session",
			headers: map[string]string{"x-session-id": "oc-1"},
			want:    "oc-1",
		},
		{
			name:    "deepseek harness session",
			headers: map[string]string{"x-deepseek-harness-session-id": "dsh-sess"},
			want:    "dsh-sess",
		},
		{
			name: "responses conversation_id beats thread header",
			path: "/v1/responses",
			headers: map[string]string{
				"thread-id": "codex-thread",
			},
			body: `{"conversation_params":{"conversation_id":"conv-1"}}`,
			want: "conv-1",
		},
		{
			name: "conversation_id ignored off responses",
			path: "/v1/chat/completions",
			body: `{"conversation_params":{"conversation_id":"conv-1"}}`,
			want: "",
		},
		{
			name: "client_metadata thread_id",
			body: `{"client_metadata":{"thread_id":"meta-thread","session_id":"meta-sess"}}`,
			want: "meta-thread",
		},
		{
			name: "client_metadata session_id",
			body: `{"client_metadata":{"session_id":"meta-sess"}}`,
			want: "meta-sess",
		},
		{
			name: "prompt_cache_key ignored",
			body: `{"prompt_cache_key":"cache-1"}`,
			want: "",
		},
		{
			name:    "thread header beats client_metadata",
			headers: map[string]string{"thread-id": "codex-thread"},
			body:    `{"client_metadata":{"thread_id":"meta-thread"}}`,
			want:    "codex-thread",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := nativeStickyContext(t)
			if tt.path != "" {
				c.Request = httptest.NewRequest(http.MethodPost, tt.path, nil)
			}
			for k, v := range tt.headers {
				c.Request.Header.Set(k, v)
			}
			var body map[string]interface{}
			if tt.body != "" {
				require.NoError(t, json.Unmarshal([]byte(tt.body), &body))
			}
			require.Equal(t, tt.want, ExtractSessionKey(c, spec, body))
		})
	}
}

func nativeStickyContext(t *testing.T) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	return c
}

func headerSpecForNative() *networkingv1alpha1.SessionSticky {
	return &networkingv1alpha1.SessionSticky{
		Sources: []networkingv1alpha1.SessionKeySource{
			{Type: networkingv1alpha1.SessionKeySourceHeader, Name: "X-Session-ID"},
		},
	}
}

func TestLookupBinding_NilGuards(t *testing.T) {
	spec := &networkingv1alpha1.SessionSticky{
		Sources: []networkingv1alpha1.SessionKeySource{
			{Type: networkingv1alpha1.SessionKeySourceHeader, Name: "X-Session-ID"},
		},
	}
	owner := types.NamespacedName{Namespace: "default", Name: "ms"}
	store := NewMemoryStore()

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Request.Header.Set("X-Session-ID", "sess-1")

	// 1. Nil context
	require.NotPanics(t, func() {
		sessKey, storeKey, binding, ok := LookupBinding(nil, owner, spec, store, nil)
		require.False(t, ok)
		require.Equal(t, "", sessKey)
		require.Equal(t, "", storeKey)
		require.Equal(t, Binding{}, binding)
	})

	// 2. Nil request
	cNilReq, _ := gin.CreateTestContext(httptest.NewRecorder())
	cNilReq.Request = nil
	require.NotPanics(t, func() {
		sessKey, storeKey, binding, ok := LookupBinding(cNilReq, owner, spec, store, nil)
		require.False(t, ok)
		require.Equal(t, "", sessKey)
		require.Equal(t, "", storeKey)
		require.Equal(t, Binding{}, binding)
	})

	// 3. Nil spec
	sessKey, storeKey, binding, ok := LookupBinding(c, owner, nil, store, nil)
	require.False(t, ok)
	require.Equal(t, "", sessKey)
	require.Equal(t, "", storeKey)
	require.Equal(t, Binding{}, binding)

	// 4. Nil store
	sessKey, storeKey, binding, ok = LookupBinding(c, owner, spec, nil, nil)
	require.False(t, ok)
	require.Equal(t, "", sessKey)
	require.Equal(t, "", storeKey)
	require.Equal(t, Binding{}, binding)
}

func TestLookupBinding_NativeHarnessFallback(t *testing.T) {
	owner := types.NamespacedName{Namespace: "ns", Name: "llama"}
	bound := Binding{ModelServer: "llama", Pod: "llama-0"}
	spec := headerSpecForNative()

	t.Run("codex thread-id", func(t *testing.T) {
		store := NewMemoryStore()
		defer func() { require.NoError(t, store.Close()) }()
		c := nativeStickyContext(t)
		c.Request.Header.Set("thread-id", "codex-1")
		key := MappingKey(owner, "codex-1")
		_, err := store.Commit(c.Request.Context(), key, bound, time.Minute)
		require.NoError(t, err)

		sessionKey, storeKey, binding, ok := LookupBinding(c, owner, spec, store, nil)
		require.True(t, ok)
		require.Equal(t, "codex-1", sessionKey)
		require.Equal(t, key, storeKey)
		require.Equal(t, bound, binding)
	})

	t.Run("deepseek harness session header", func(t *testing.T) {
		store := NewMemoryStore()
		defer func() { require.NoError(t, store.Close()) }()
		c := nativeStickyContext(t)
		c.Request.Header.Set("x-deepseek-harness-session-id", "dsh-1")
		key := MappingKey(owner, "dsh-1")
		_, err := store.Commit(c.Request.Context(), key, bound, time.Minute)
		require.NoError(t, err)

		sessionKey, storeKey, binding, ok := LookupBinding(c, owner, spec, store, nil)
		require.True(t, ok)
		require.Equal(t, "dsh-1", sessionKey)
		require.Equal(t, key, storeKey)
		require.Equal(t, bound, binding)
	})
}

func TestMemoryStore_GetSetTTL(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	key := "k1"
	_, ok := s.Get(ctx, key)
	require.False(t, ok)

	want := Binding{ModelServer: "ms-a", Pod: "pod-a"}
	_, err := s.Commit(ctx, key, want, 2*time.Second)
	require.NoError(t, err)
	v, ok := s.Get(ctx, key)
	require.True(t, ok)
	require.Equal(t, want, v)

	out, err := s.Commit(ctx, key, Binding{ModelServer: "ms-b", Pod: "pod-b"}, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, want, out)
}

func TestMemoryStore_GetMissAfterTTL(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	key := "k-ttl"
	_, err := s.Commit(ctx, key, Binding{ModelServer: "ms-a", Pod: "pod-a"}, 50*time.Millisecond)
	require.NoError(t, err)

	time.Sleep(80 * time.Millisecond)
	_, ok := s.Get(ctx, key)
	require.False(t, ok)
	_, ok = s.Get(ctx, key)
	require.False(t, ok)
}

func TestMappingKey_Deterministic(t *testing.T) {
	a := MappingKey(types.NamespacedName{Namespace: "ns", Name: "r"}, "sess")
	b := MappingKey(types.NamespacedName{Namespace: "ns", Name: "r"}, "sess")
	require.Equal(t, a, b)
	require.NotEqual(t, a, MappingKey(types.NamespacedName{Namespace: "ns", Name: "r2"}, "sess"))
}

func TestBinding_ValidEqual(t *testing.T) {
	a := Binding{ModelServer: "ms-a", Pod: "pod-a"}
	require.True(t, a.Valid())
	require.True(t, a.Equal(Binding{ModelServer: "ms-a", Pod: "pod-a"}))
	require.False(t, a.Equal(Binding{ModelServer: "ms-b", Pod: "pod-a"}))
	require.False(t, Binding{}.Valid())
	require.Equal(t, "ms-a/pod-a", a.String())
}

func TestBinding_Pair(t *testing.T) {
	a := Binding{ModelServer: "ms-a", Pod: "decode-a", PrefillPod: "prefill-a"}
	require.True(t, a.Valid())
	require.True(t, a.ValidPD())
	require.True(t, a.Equal(Binding{ModelServer: "ms-a", Pod: "decode-a", PrefillPod: "prefill-a"}))
	require.False(t, a.Equal(Binding{ModelServer: "ms-a", Pod: "decode-a", PrefillPod: "prefill-b"}))
	require.Equal(t, "ms-a/prefill-a->decode-a", a.String())
}
