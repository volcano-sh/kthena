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

package accesslog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lestrrat-go/jwx/v3/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateClaimFields(t *testing.T) {
	maxFields := make(map[string]string, MaxClaimFields)
	for i := 0; i < MaxClaimFields; i++ {
		maxFields[fmt.Sprintf("claim_%d", i)] = "sub"
	}
	tooManyFields := make(map[string]string, MaxClaimFields+1)
	for i := 0; i <= MaxClaimFields; i++ {
		tooManyFields[fmt.Sprintf("claim_%d", i)] = "sub"
	}
	longestFieldName := "f" + strings.Repeat("x", MaxClaimFieldNameBytes-1)
	longestClaimName := strings.Repeat("c", MaxClaimNameBytes)

	tests := []struct {
		name        string
		claimFields map[string]string
		wantErr     string
	}{
		{name: "nil mapping", claimFields: nil},
		{name: "empty mapping", claimFields: map[string]string{}},
		{
			name: "issuer templates",
			claimFields: map[string]string{
				"user_id":   "sub",
				"client_id": "azp",
				"tenant":    "https://example.com/tenant",
			},
		},
		{name: "digits and underscores", claimFields: map[string]string{"org_id_2": "org_id"}},
		{name: "same claim twice", claimFields: map[string]string{"user_id": "sub", "subject": "sub"}},
		{name: "maximum field count", claimFields: maxFields},
		{name: "maximum name lengths", claimFields: map[string]string{longestFieldName: longestClaimName}},
		{name: "64 byte UTF-8 claim name", claimFields: map[string]string{"tenant": strings.Repeat("租", 21) + "a"}},
		{
			name:        "65 byte UTF-8 claim name",
			claimFields: map[string]string{"tenant": strings.Repeat("租", 21) + "ab"},
			wantErr:     `claim field "tenant" names a 65-byte JWT claim, at most 64 bytes are allowed`,
		},
		{
			name:        "too many fields",
			claimFields: tooManyFields,
			wantErr:     "at most 8 claim fields are allowed, got 9",
		},
		{
			name:        "field name too long",
			claimFields: map[string]string{longestFieldName + "x": "sub"},
			wantErr:     fmt.Sprintf("claim field name %q is 65 bytes, at most 64 are allowed", longestFieldName+"x"),
		},
		{
			name:        "empty field name",
			claimFields: map[string]string{"": "sub"},
			wantErr:     `claim field name "" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "uppercase field name",
			claimFields: map[string]string{"userId": "sub"},
			wantErr:     `claim field name "userId" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "field name starting with a digit",
			claimFields: map[string]string{"1user": "sub"},
			wantErr:     `claim field name "1user" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "field name starting with an underscore",
			claimFields: map[string]string{"_user": "sub"},
			wantErr:     `claim field name "_user" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "field name with a hyphen",
			claimFields: map[string]string{"user-id": "sub"},
			wantErr:     `claim field name "user-id" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "field names cannot supply their own namespace",
			claimFields: map[string]string{"jwt_claims.user_id": "sub"},
			wantErr:     `claim field name "jwt_claims.user_id" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "field name with a space",
			claimFields: map[string]string{"user id": "sub"},
			wantErr:     `claim field name "user id" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "field name with an equals sign",
			claimFields: map[string]string{"user=id": "sub"},
			wantErr:     `claim field name "user=id" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:        "field name with a trailing newline",
			claimFields: map[string]string{"user\n": "sub"},
			wantErr:     `claim field name "user\n" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name: "built-in names are valid inside jwt_claims",
			claimFields: map[string]string{
				"model_name":          "preferred_model",
				"request_id":          "jti",
				"tokens":              "sub",
				"timings":             "latency",
				"jwt_claims":          "tid",
				"cached_input_tokens": "quota",
			},
		},
		{
			name:        "empty claim name",
			claimFields: map[string]string{"user_id": ""},
			wantErr:     `claim field "user_id" must name a JWT claim`,
		},
		{
			name:        "blank claim name",
			claimFields: map[string]string{"user_id": "  "},
			wantErr:     `claim field "user_id" must name a JWT claim`,
		},
		{
			name:        "claim name with surrounding whitespace",
			claimFields: map[string]string{"user_id": " sub"},
			wantErr:     `claim field "user_id" names JWT claim " sub", which has leading or trailing whitespace`,
		},
		{
			name:        "claim name with trailing whitespace",
			claimFields: map[string]string{"user_id": "sub "},
			wantErr:     `claim field "user_id" names JWT claim "sub ", which has leading or trailing whitespace`,
		},
		{
			name:        "claim name too long",
			claimFields: map[string]string{"user_id": longestClaimName + "c"},
			wantErr:     `claim field "user_id" names a 65-byte JWT claim, at most 64 bytes are allowed`,
		},
		{
			// Fields are checked in sorted order, so the error is stable.
			name:        "first invalid field in sorted order",
			claimFields: map[string]string{"zz": "", "aa": "", "mm": ""},
			wantErr:     `claim field "aa" must name a JWT claim`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateClaimFields(tt.claimFields)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.wantErr, err.Error())
		})
	}
}

// tokenFromClaims decodes payload the way the auth filter's jwt.Parse does,
// so claim values have the types a real token carries.
func tokenFromClaims(t *testing.T, payload string) jwt.Token {
	t.Helper()
	token := jwt.New()
	require.NoError(t, json.Unmarshal([]byte(payload), token))
	return token
}

func TestClaimValue(t *testing.T) {
	longest := strings.Repeat("v", MaxClaimValueBytes)
	// 85 three-byte runes are 255 bytes, one more is 258.
	multiByteFits := strings.Repeat("租", 85)
	multiByteTooLong := multiByteFits + "租"

	tests := []struct {
		name      string
		claim     string
		payload   string
		wantValue string
		wantOK    bool
	}{
		{name: "string", claim: "tid", payload: `{"tid":"team-search"}`, wantValue: "team-search", wantOK: true},
		{name: "string is trimmed", claim: "tid", payload: `{"tid":"  team-search\n"}`, wantValue: "team-search", wantOK: true},
		{name: "registered string claim", claim: "sub", payload: `{"sub":"u-1024"}`, wantValue: "u-1024", wantOK: true},
		{name: "namespaced claim", claim: "https://example.com/tenant", payload: `{"https://example.com/tenant":"acme"}`, wantValue: "acme", wantOK: true},
		{name: "integer", claim: "org_id", payload: `{"org_id":1024}`, wantValue: "1024", wantOK: true},
		{name: "zero is usable", claim: "org_id", payload: `{"org_id":0}`, wantValue: "0", wantOK: true},
		{name: "negative decimal", claim: "score", payload: `{"score":-1.5}`, wantValue: "-1.5", wantOK: true},
		{name: "large integer", claim: "org_id", payload: `{"org_id":1e21}`, wantValue: "1000000000000000000000", wantOK: true},
		{name: "true", claim: "admin", payload: `{"admin":true}`, wantValue: "true", wantOK: true},
		{name: "false", claim: "admin", payload: `{"admin":false}`, wantValue: "false", wantOK: true},
		{name: "numeric date", claim: "iat", payload: `{"iat":1700000000}`, wantValue: "1700000000", wantOK: true},
		{name: "value at the length limit", claim: "tid", payload: `{"tid":"` + longest + `"}`, wantValue: longest, wantOK: true},
		{name: "multi-byte value under the limit", claim: "tid", payload: `{"tid":"` + multiByteFits + `"}`, wantValue: multiByteFits, wantOK: true},
		{name: "256 bytes after trimming", claim: "tid", payload: `{"tid":" ` + multiByteFits + `x "}`, wantValue: multiByteFits + "x", wantOK: true},
		{name: "257 bytes omitted", claim: "tid", payload: `{"tid":"` + multiByteFits + `xy"}`},
		{name: "missing", claim: "tid", payload: `{"sub":"u-1024"}`},
		{name: "claim names are case sensitive", claim: "TID", payload: `{"tid":"team-search"}`},
		{name: "null", claim: "tid", payload: `{"tid":null}`},
		{name: "empty string", claim: "tid", payload: `{"tid":""}`},
		{name: "blank string", claim: "tid", payload: `{"tid":"   "}`},
		{name: "object", claim: "tenant", payload: `{"tenant":{"id":"acme"}}`},
		{name: "nested path is not followed", claim: "tenant.id", payload: `{"tenant":{"id":"acme"}}`},
		{name: "array", claim: "groups", payload: `{"groups":["a","b"]}`},
		{name: "audience array", claim: "aud", payload: `{"aud":["kthena.io"]}`},
		{name: "value over the length limit is not truncated", claim: "tid", payload: `{"tid":"` + longest + `v"}`},
		{name: "multi-byte value over the length limit", claim: "tid", payload: `{"tid":"` + multiByteTooLong + `"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, ok := claimValue(tokenFromClaims(t, tt.payload), tt.claim)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantValue, value)
		})
	}
}

func TestClaimFieldExtractor(t *testing.T) {
	assert.Nil(t, NewClaimFieldExtractor(nil, nil))
	assert.Nil(t, NewClaimFieldExtractor(map[string]string{}, nil))

	var nilExtractor *ClaimFieldExtractor
	assert.Nil(t, nilExtractor.Extract(tokenFromClaims(t, `{"sub":"u-1024"}`)))

	claimFields := map[string]string{
		"user_id":   "sub",
		"tenant":    "tid",
		"client_id": "azp",
		"groups":    "groups",
	}
	tests := []struct {
		name        string
		payload     string
		want        []ClaimField
		wantMissing []string
	}{
		{
			name:    "all claims present",
			payload: `{"sub":"u-1024","tid":"team-search","azp":"web","groups":"ops"}`,
			want: []ClaimField{
				{Name: "client_id", Value: "web"},
				{Name: "groups", Value: "ops"},
				{Name: "tenant", Value: "team-search"},
				{Name: "user_id", Value: "u-1024"},
			},
		},
		{
			name:        "missing and unusable claims are reported",
			payload:     `{"sub":"u-1024","tid":"","groups":["ops"]}`,
			want:        []ClaimField{{Name: "user_id", Value: "u-1024"}},
			wantMissing: []string{"client_id", "groups", "tenant"},
		},
		{
			name:        "no claim present",
			payload:     `{}`,
			wantMissing: []string{"client_id", "groups", "tenant", "user_id"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var missing []string
			extractor := NewClaimFieldExtractor(claimFields, func(field string) { missing = append(missing, field) })
			assert.Equal(t, tt.want, extractor.Extract(tokenFromClaims(t, tt.payload)))
			assert.Equal(t, tt.wantMissing, missing)
		})
	}

	t.Run("nil token", func(t *testing.T) {
		called := false
		extractor := NewClaimFieldExtractor(claimFields, func(string) { called = true })
		assert.Nil(t, extractor.Extract(nil))
		assert.False(t, called)
	})

	t.Run("nil missing callback", func(t *testing.T) {
		extractor := NewClaimFieldExtractor(claimFields, nil)
		assert.Equal(t, []ClaimField{{Name: "user_id", Value: "u-1024"}}, extractor.Extract(tokenFromClaims(t, `{"sub":"u-1024"}`)))
	})
}
