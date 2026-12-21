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
	"strings"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/types"

	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/accesslog"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/filters/auth"
)

const (
	claudeSessionHeader          = "x-claude-code-session-id"
	claudeAgentHeader            = "x-claude-code-agent-id"
	codexThreadHeader            = "thread-id"
	openCodeSessionHeader        = "x-session-id"
	deepseekHarnessSessionHeader = "x-deepseek-harness-session-id"
	responsesPath                = "/v1/responses"
)

// ExtractSessionKey returns the first non-empty session key from spec.Sources,
// then falls back to native agent session identities.
func ExtractSessionKey(c *gin.Context, spec *networkingv1alpha1.SessionSticky) string {
	if spec == nil || len(spec.Sources) == 0 || c == nil || c.Request == nil {
		return ""
	}
	for i := range spec.Sources {
		if v := extractOne(c, &spec.Sources[i]); v != "" {
			return v
		}
	}
	return extractNativeSessionKey(c)
}

// LookupBinding extracts the session key and returns a mapped Pod binding when present.
// owner is the ModelServer identity used to scope the store key.
func LookupBinding(c *gin.Context, owner types.NamespacedName, spec *networkingv1alpha1.SessionSticky, store Store) (sessionKey, storeKey string, binding Binding, ok bool) {
	if spec == nil || store == nil || c == nil || c.Request == nil {
		return "", "", Binding{}, false
	}
	sessionKey = ExtractSessionKey(c, spec)
	if sessionKey == "" {
		return "", "", Binding{}, false
	}
	storeKey = MappingKey(owner, sessionKey)
	binding, ok = store.Get(c.Request.Context(), storeKey)
	if !ok || !binding.Valid() {
		return sessionKey, storeKey, Binding{}, false
	}
	return sessionKey, storeKey, binding, true
}

func extractOne(c *gin.Context, src *networkingv1alpha1.SessionKeySource) string {
	req := c.Request
	if src == nil || src.Name == "" {
		return ""
	}
	switch src.Type {
	case networkingv1alpha1.SessionKeySourceHeader:
		return strings.TrimSpace(req.Header.Get(src.Name))
	case networkingv1alpha1.SessionKeySourceQuery:
		return strings.TrimSpace(req.URL.Query().Get(src.Name))
	case networkingv1alpha1.SessionKeySourceCookie:
		if ck, err := req.Cookie(src.Name); err == nil {
			return strings.TrimSpace(ck.Value)
		}
		return ""
	case networkingv1alpha1.SessionKeySourceJWTClaim:
		return strings.TrimSpace(auth.ClaimFromContext(c, src.Name))
	default:
		return ""
	}
}

// extractNativeSessionKey follows Dynamo's session identity order, then the
// DeepSeek Harness header. Parent IDs are ignored: sticky pins the current chain.
func extractNativeSessionKey(c *gin.Context) string {
	body := requestJSONMap(c)
	if isResponsesRequest(c) {
		if v := nestedString(body, "conversation_params", "conversation_id"); v != "" {
			return v
		}
	}
	if v := firstNonEmpty(
		claudeSessionKey(c),
		headerValue(c, codexThreadHeader),
		headerValue(c, openCodeSessionHeader),
		headerValue(c, deepseekHarnessSessionHeader),
	); v != "" {
		return v
	}
	return firstNonEmpty(
		nestedString(body, "client_metadata", "thread_id"),
		nestedString(body, "client_metadata", "session_id"),
	)
}

func claudeSessionKey(c *gin.Context) string {
	root := headerValue(c, claudeSessionHeader)
	if root == "" {
		return ""
	}
	if child := headerValue(c, claudeAgentHeader); child != "" {
		return child
	}
	return root
}

func headerValue(c *gin.Context, name string) string {
	return strings.TrimSpace(c.Request.Header.Get(name))
}

func isResponsesRequest(c *gin.Context) bool {
	if c.Request.URL.Path == responsesPath {
		return true
	}
	accessCtx := accesslog.GetAccessLogContext(c)
	return accessCtx != nil && accessCtx.Path == responsesPath
}

func requestJSONMap(c *gin.Context) map[string]interface{} {
	raw, ok := c.Get(common.RawRequestBodyKey)
	if !ok {
		return nil
	}
	body, ok := raw.([]byte)
	if !ok || len(body) == 0 {
		return nil
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}
	return parsed
}

func nestedString(m map[string]interface{}, keys ...string) string {
	var cur interface{} = m
	for _, key := range keys {
		obj, ok := cur.(map[string]interface{})
		if !ok {
			return ""
		}
		cur = obj[key]
	}
	return jsonString(cur)
}

func jsonString(v interface{}) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
