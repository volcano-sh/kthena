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

package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/accesslog"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

func TestExtractTokenFromHeader(t *testing.T) {
	tests := []struct {
		name     string
		header   string
		expected string
	}{
		{
			name:     "valid bearer token",
			header:   "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
			expected: "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		},
		{
			name:     "no bearer prefix",
			header:   "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
			expected: "",
		},
		{
			name:     "empty header",
			header:   "",
			expected: "",
		},
		{
			name:     "bearer with space",
			header:   "Bearer ",
			expected: "",
		},
		{
			name:     "lowercase bearer scheme",
			header:   "bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
			expected: "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		},
		{
			name:     "bearer token with extra whitespace",
			header:   "  Bearer   eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9  ",
			expected: "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
		},
		{
			name:     "token with embedded whitespace",
			header:   "Bearer token with space",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set("Authorization", tt.header)

			result := extractTokenFromHeader(req)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestNewJWTAuthenticatorConfig(t *testing.T) {
	t.Run("nil config", func(t *testing.T) {
		validator := NewJWTAuthenticator(nil)
		assert.NotNil(t, validator)
		assert.False(t, validator.IsEnabled())
	})

	t.Run("empty JWKS URI", func(t *testing.T) {
		config := &conf.RouterConfiguration{
			Auth: conf.AuthenticationConfig{
				JwksUri: "",
				Issuer:  "test-issuer",
			},
		}
		validator := NewJWTAuthenticator(config)
		assert.NotNil(t, validator)
		assert.False(t, validator.IsEnabled())
	})

	t.Run("invalid JWKS URI", func(t *testing.T) {
		config := &conf.RouterConfiguration{
			Auth: conf.AuthenticationConfig{
				JwksUri: "invalid-url",
				Issuer:  "test-issuer",
			},
		}
		validator := NewJWTAuthenticator(config)
		assert.NotNil(t, validator)
		// The validator is enabled even with invalid URI, but will fail during actual validation
		assert.True(t, validator.IsEnabled())
		// Clean up the validator
		validator.Close()
	})

	t.Run("neither issuer nor audiences set", func(t *testing.T) {
		state := klog.CaptureState()
		defer state.Restore()
		var logBuffer bytes.Buffer
		klog.LogToStderr(false)
		klog.SetOutput(&logBuffer)

		config := &conf.RouterConfiguration{
			Auth: conf.AuthenticationConfig{
				JwksUri: "invalid-url",
			},
		}
		validator := NewJWTAuthenticator(config)
		defer validator.Close()
		klog.Flush()

		assert.Contains(t, logBuffer.String(), "auth.issuer and auth.audiences are both unset",
			"a router that scopes tokens by nothing but the JWKS should say so at startup")
	})

	t.Run("audiences alone is enough to stay quiet", func(t *testing.T) {
		state := klog.CaptureState()
		defer state.Restore()
		var logBuffer bytes.Buffer
		klog.LogToStderr(false)
		klog.SetOutput(&logBuffer)

		config := &conf.RouterConfiguration{
			Auth: conf.AuthenticationConfig{
				JwksUri:   "invalid-url",
				Audiences: []string{"kthena"},
			},
		}
		validator := NewJWTAuthenticator(config)
		defer validator.Close()
		klog.Flush()

		assert.NotContains(t, logBuffer.String(), "auth.issuer and auth.audiences are both unset")
	})
}

func TestJWTAuthenticatorIsEnabled(t *testing.T) {
	t.Run("enabled validator", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: true}
		assert.True(t, validator.IsEnabled())
	})

	t.Run("disabled validator", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: false}
		assert.False(t, validator.IsEnabled())
	})
}

func TestJWTAuthenticatorValidateToken(t *testing.T) {
	t.Run("disabled validator", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: false}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())

		err := validator.ValidateToken(context.Background(), c, "some-token")
		assert.NoError(t, err)
	})

	t.Run("empty token", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: true}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())

		err := validator.ValidateToken(context.Background(), c, "")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "authorization header missing")
	})

	t.Run("missing jwks cache", func(t *testing.T) {
		validator := &JWTAuthenticator{
			enabled: true,
			rotator: NewJWKSRotator(conf.AuthenticationConfig{
				JwksUri: "invalid-url",
			}),
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())

		err := validator.ValidateToken(context.Background(), c, "some-token")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no JWKS available")
	})
}

func TestJWTAuthenticatorMiddleware(t *testing.T) {
	t.Run("disabled authenticator", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: false}
		middleware := validator.Authenticate()

		// Create test request
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/", nil)

		// Test that middleware passes through when disabled
		middleware(c)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("enabled authenticator without token", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: true}
		middleware := validator.Authenticate()

		// Create test request without authorization header
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/", nil)

		// Test that middleware returns 401 when no token provided
		middleware(c)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("enabled authenticator with empty token", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: true}
		middleware := validator.Authenticate()

		// Create test request with empty authorization header
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/", nil)
		c.Request.Header.Set("Authorization", "Bearer ")

		// Test that middleware returns 401 when empty token provided
		middleware(c)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("enabled authenticator with invalid authorization scheme", func(t *testing.T) {
		validator := &JWTAuthenticator{enabled: true}
		middleware := validator.Authenticate()

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/", nil)
		c.Request.Header.Set("Authorization", "Basic some-token")

		middleware(c)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestValidateAudiences(t *testing.T) {
	authenticator := &JWTAuthenticator{}
	token := jwt.New()

	t.Run("skip validation when no audiences configured", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{},
		}

		err := authenticator.validateAudiences(token, jwks)
		assert.NoError(t, err, "Should skip validation when no audiences configured")
	})

	t.Run("skip validation when no audiences configured and JWT have audience", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{},
		}
		token.Set("aud", "expected-audience")

		err := authenticator.validateAudiences(token, jwks)
		assert.NoError(t, err, "Should skip validation when no audiences configured")
		token.Remove("aud")
	})

	t.Run("missing audience claim in token", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{"expected-audience"},
		}

		err := authenticator.validateAudiences(token, jwks)
		assert.Error(t, err, "Should return error when audience claim is missing")
		assert.Contains(t, err.Error(), "audience claim missing", "Error message should indicate missing audience claim")
	})

	t.Run("nil audience value", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{"expected-audience"},
		}

		token.Set("aud", nil)

		err := authenticator.validateAudiences(token, jwks)
		assert.Error(t, err, "Should return error when audience is nil")
		assert.Contains(t, err.Error(), "audience claim missing", "Error message should indicate need for audience")
	})

	t.Run("single audience match", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{"expected-audience", "another-audience"},
		}

		token.Set("aud", "expected-audience")

		err := authenticator.validateAudiences(token, jwks)
		assert.NoError(t, err, "Should pass validation when single audience matches")
	})

	t.Run("single audience mismatch", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{"expected-audience", "another-audience"},
		}
		token.Set("aud", "different-audience")

		err := authenticator.validateAudiences(token, jwks)
		assert.Error(t, err, "Should return error when single audience does not match")
		assert.Contains(t, err.Error(), "audience mismatch", "Error message should indicate audience mismatch")
	})

	t.Run("multiple audiences match", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{"expected-audience", "another-audience"},
		}
		token.Set("aud", []string{"different-audience", "expected-audience"})

		err := authenticator.validateAudiences(token, jwks)
		assert.NoError(t, err, "Should pass validation when one of multiple audiences matches")
	})

	t.Run("multiple audiences mismatch", func(t *testing.T) {
		jwks := &Jwks{
			Audiences: []string{"expected-audience", "another-audience"},
		}
		token.Set("aud", []string{"different-audience", "yet-another-audience"})

		err := authenticator.validateAudiences(token, jwks)
		assert.Error(t, err, "Should return error when none of multiple audiences match")
		assert.Contains(t, err.Error(), "audience mismatch", "Error message should indicate audience mismatch")
	})

	token.Remove("aud")
}

// verifies issuer claim is correctly matched against the configured JWKS issuer
// including mismatch and missing claim cases

func TestValidateIssuer(t *testing.T) {
	authenticator := &JWTAuthenticator{}

	t.Run("valid issuer", func(t *testing.T) {
		token := jwt.New()
		token.Set("iss", "https://valid-issuer.example.com")
		jwks := &Jwks{Issuer: "https://valid-issuer.example.com"}
		err := authenticator.validateIssuer(token, jwks)
		assert.NoError(t, err)
	})

	t.Run("issuer mismatch", func(t *testing.T) {
		token := jwt.New()
		token.Set("iss", "https://wrong-issuer.example.com")
		jwks := &Jwks{Issuer: "https://expected-issuer.example.com"}
		err := authenticator.validateIssuer(token, jwks)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid issuer")
	})

	t.Run("missing issuer claim", func(t *testing.T) {
		token := jwt.New()
		jwks := &Jwks{Issuer: "https://expected-issuer.example.com"}
		err := authenticator.validateIssuer(token, jwks)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid issuer")
	})

	t.Run("issuer not configured", func(t *testing.T) {
		token := jwt.New()
		token.Set("iss", "https://any-issuer.example.com")
		jwks := &Jwks{}
		err := authenticator.validateIssuer(token, jwks)
		assert.NoError(t, err)
	})

	t.Run("issuer not configured and token has no issuer claim", func(t *testing.T) {
		token := jwt.New()
		jwks := &Jwks{}
		err := authenticator.validateIssuer(token, jwks)
		assert.NoError(t, err)
	})
}

// verify token expiration across all supported claim types(time.Time, float64, json.Number)
// including expired tokens, valid tokens, invalid names and unsupported types

func TestValidateExpiration(t *testing.T) {
	authenticator := &JWTAuthenticator{}
	now := time.Now()

	t.Run("valid expiration as time.Time", func(t *testing.T) {
		exp := now.Add(1 * time.Hour)
		err := authenticator.validateExpiration(exp, now)
		assert.NoError(t, err)
	})

	t.Run("expired token as time.Time", func(t *testing.T) {
		exp := now.Add(-1 * time.Hour)
		err := authenticator.validateExpiration(exp, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token has expired")
	})

	t.Run("valid expiration as float64", func(t *testing.T) {
		exp := float64(now.Add(1 * time.Hour).Unix())
		err := authenticator.validateExpiration(exp, now)
		assert.NoError(t, err)
	})

	t.Run("expired token as float64", func(t *testing.T) {
		exp := float64(now.Add(-1 * time.Hour).Unix())
		err := authenticator.validateExpiration(exp, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token has expired")
	})

	t.Run("valid expiration as json.Number", func(t *testing.T) {
		exp := json.Number(fmt.Sprintf("%d", now.Add(1*time.Hour).Unix()))
		err := authenticator.validateExpiration(exp, now)
		assert.NoError(t, err)
	})

	t.Run("expired token as json.Number", func(t *testing.T) {
		exp := json.Number(fmt.Sprintf("%d", now.Add(-1*time.Hour).Unix()))
		err := authenticator.validateExpiration(exp, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token has expired")
	})

	t.Run("invalid json.Number", func(t *testing.T) {
		exp := json.Number("not-a-number")
		err := authenticator.validateExpiration(exp, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid exp value")
	})

	t.Run("unsupported type", func(t *testing.T) {
		err := authenticator.validateExpiration("unsupported", now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported exp type")
	})
}

// verifies the nbf claim prevents token use before its activation time across all supported types
// including boundary and invalid value cases

func TestValidateNotBefore(t *testing.T) {
	authenticator := &JWTAuthenticator{}
	now := time.Now()

	t.Run("valid nbf as time.Time — token already active", func(t *testing.T) {
		nbf := now.Add(-1 * time.Minute)
		err := authenticator.validateNotBefore(nbf, now)
		assert.NoError(t, err)
	})

	t.Run("token not yet valid as time.Time", func(t *testing.T) {
		nbf := now.Add(10 * time.Minute)
		err := authenticator.validateNotBefore(nbf, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token not yet valid")
	})

	t.Run("valid nbf as float64", func(t *testing.T) {
		nbf := float64(now.Add(-1 * time.Minute).Unix())
		err := authenticator.validateNotBefore(nbf, now)
		assert.NoError(t, err)
	})

	t.Run("token not yet valid as float64", func(t *testing.T) {
		nbf := float64(now.Add(10 * time.Minute).Unix())
		err := authenticator.validateNotBefore(nbf, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token not yet valid")
	})

	t.Run("valid nbf as json.Number", func(t *testing.T) {
		nbf := json.Number(fmt.Sprintf("%d", now.Add(-1*time.Minute).Unix()))
		err := authenticator.validateNotBefore(nbf, now)
		assert.NoError(t, err)
	})

	t.Run("token not yet valid as json.Number", func(t *testing.T) {
		nbf := json.Number(fmt.Sprintf("%d", now.Add(10*time.Minute).Unix()))
		err := authenticator.validateNotBefore(nbf, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token not yet valid")
	})

	t.Run("invalid json.Number", func(t *testing.T) {
		nbf := json.Number("not-a-number")
		err := authenticator.validateNotBefore(nbf, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid nbf value")
	})

	t.Run("unsupported type", func(t *testing.T) {
		err := authenticator.validateNotBefore("unsupported", now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported nbf type")
	})
}

// verifies the iat claim rejects tokens issued too far in the future
// while allowing a 1 minute clock skew across all supported types

func TestValidateIssuedAt(t *testing.T) {
	authenticator := &JWTAuthenticator{}
	now := time.Now()

	t.Run("valid iat as time.Time", func(t *testing.T) {
		iat := now.Add(-5 * time.Minute)
		err := authenticator.validateIssuedAt(iat, now)
		assert.NoError(t, err)
	})

	t.Run("token issued in future as time.Time — exceeds clock skew", func(t *testing.T) {
		iat := now.Add(2 * time.Minute) // beyond 1 min clock skew
		err := authenticator.validateIssuedAt(iat, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token issued in the future")
	})

	t.Run("token within clock skew as time.Time", func(t *testing.T) {
		iat := now.Add(30 * time.Second) // within 1 min skew
		err := authenticator.validateIssuedAt(iat, now)
		assert.NoError(t, err)
	})

	t.Run("valid iat as float64", func(t *testing.T) {
		iat := float64(now.Add(-5 * time.Minute).Unix())
		err := authenticator.validateIssuedAt(iat, now)
		assert.NoError(t, err)
	})

	t.Run("token issued in future as float64", func(t *testing.T) {
		iat := float64(now.Add(2 * time.Minute).Unix())
		err := authenticator.validateIssuedAt(iat, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token issued in the future")
	})

	t.Run("valid iat as json.Number", func(t *testing.T) {
		iat := json.Number(fmt.Sprintf("%d", now.Add(-5*time.Minute).Unix()))
		err := authenticator.validateIssuedAt(iat, now)
		assert.NoError(t, err)
	})

	t.Run("token issued in future as json.Number", func(t *testing.T) {
		iat := json.Number(fmt.Sprintf("%d", now.Add(2*time.Minute).Unix()))
		err := authenticator.validateIssuedAt(iat, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token issued in the future")
	})

	t.Run("invalid json.Number", func(t *testing.T) {
		iat := json.Number("not-a-number")
		err := authenticator.validateIssuedAt(iat, now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid iat value")
	})

	t.Run("unsupported type", func(t *testing.T) {
		err := authenticator.validateIssuedAt("unsupported", now)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported iat type")
	})
}

func TestAuthenticateTokenWithoutSubject(t *testing.T) {
	token := jwt.New()
	sub, ok := token.Subject()
	assert.False(t, ok, "a token created with jwt.New() has no subject claim")
	assert.Empty(t, sub, "subject should be empty when not present")
}

// newRS256Key returns an RS256 private JWK with the given key ID.
func newRS256Key(t *testing.T, kid string) jwk.Key {
	t.Helper()
	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	key, err := jwk.Import(raw)
	require.NoError(t, err)
	require.NoError(t, key.Set(jwk.KeyIDKey, kid))
	require.NoError(t, key.Set(jwk.AlgorithmKey, jwa.RS256()))
	return key
}

func TestAccessLogOnlyUsesVerifiedJWTClaims(t *testing.T) {
	trusted := newRS256Key(t, "test-key")
	publicKey, err := jwk.PublicKeyOf(trusted)
	require.NoError(t, err)
	keys := jwk.NewSet()
	require.NoError(t, keys.AddKey(publicKey))
	authenticator := &JWTAuthenticator{
		enabled: true,
		rotator: &JWKSRotator{jwks: &Jwks{Jwks: keys, Issuer: "iss"}},
	}
	extractor := accesslog.NewClaimFieldExtractor(map[string]string{"model_name": "preferred_model"}, nil)
	token := jwt.New()
	require.NoError(t, token.Set(jwt.IssuerKey, "iss"))
	require.NoError(t, token.Set(jwt.SubjectKey, "unmapped-user"))
	require.NoError(t, token.Set(jwt.ExpirationKey, time.Now().Add(time.Hour)))
	require.NoError(t, token.Set("preferred_model", "llama3"))
	require.NoError(t, token.Set("model_name", "unmapped-model"))

	// Use identical claims and key IDs so only the signature distinguishes the requests.
	for _, tc := range []struct {
		name   string
		key    jwk.Key
		status int
	}{
		{"valid signature", trusted, http.StatusOK},
		{"wrong signature", newRS256Key(t, "test-key"), http.StatusUnauthorized},
	} {
		signed, err := jwt.Sign(token, jwt.WithKey(jwa.RS256(), tc.key))
		require.NoError(t, err)
		for _, format := range []accesslog.LogFormat{accesslog.FormatJSON, accesslog.FormatText} {
			t.Run(tc.name+"/"+string(format), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "access.log")
				logger, err := accesslog.NewAccessLogger(&accesslog.AccessLoggerConfig{Enabled: true, Format: format, Output: path})
				require.NoError(t, err)
				engine := gin.New()
				engine.Use(accesslog.AccessLogMiddleware(logger, extractor), authenticator.Authenticate())
				engine.POST("/", func(c *gin.Context) {
					accesslog.SetModelName(c, "qwen3")
					c.Status(http.StatusOK)
				})
				req := httptest.NewRequest(http.MethodPost, "/", nil)
				req.Header.Set("Authorization", "Bearer "+string(signed))
				resp := httptest.NewRecorder()
				engine.ServeHTTP(resp, req)
				require.NoError(t, logger.Close())
				require.Equal(t, tc.status, resp.Code)

				data, err := os.ReadFile(path)
				require.NoError(t, err)
				line := string(data)
				require.Equal(t, 1, strings.Count(line, "\n"))
				assert.NotContains(t, line, "unmapped-")
				assert.NotContains(t, line, string(signed))
				if tc.status == http.StatusUnauthorized {
					assert.NotContains(t, line, "jwt_claims")
					assert.NotContains(t, line, "llama3")
				} else if format == accesslog.FormatJSON {
					var record map[string]any
					require.NoError(t, json.Unmarshal(data, &record))
					assert.Equal(t, "qwen3", record["model_name"])
					assert.Equal(t, map[string]any{"model_name": "llama3"}, record["jwt_claims"])
				} else {
					assert.Contains(t, line, " model_name=qwen3 ")
					assert.Contains(t, line, " jwt_claims.model_name=llama3 ")
					assert.Equal(t, 1, strings.Count(line, " jwt_claims."))
				}
			})
		}
	}
}

func TestParseAndValidateTimeClaims(t *testing.T) {
	signingKey := newRS256Key(t, "test-key")
	// Same kid, different key material: only the signature check can reject it.
	otherKey := newRS256Key(t, "test-key")
	publicKey, err := jwk.PublicKeyOf(signingKey)
	require.NoError(t, err)
	set := jwk.NewSet()
	require.NoError(t, set.AddKey(publicKey))
	authenticator := &JWTAuthenticator{rotator: &JWKSRotator{jwks: &Jwks{Jwks: set, Issuer: "iss"}}}

	now := time.Now()
	exp := now.Add(time.Hour)
	tests := []struct {
		name    string
		claims  map[string]any // set in addition to sub and iss
		key     jwk.Key        // signing key, defaults to signingKey
		wantErr string
	}{
		{
			name:   "iat now",
			claims: map[string]any{jwt.ExpirationKey: exp, jwt.IssuedAtKey: now},
		},
		{
			name:   "iat 30s ahead is within the clock skew",
			claims: map[string]any{jwt.ExpirationKey: exp, jwt.IssuedAtKey: now.Add(30 * time.Second)},
		},
		{
			name:    "iat 2m ahead exceeds the clock skew",
			claims:  map[string]any{jwt.ExpirationKey: exp, jwt.IssuedAtKey: now.Add(2 * time.Minute)},
			wantErr: `"iat" not satisfied`,
		},
		{
			name:    "exp in the past",
			claims:  map[string]any{jwt.ExpirationKey: now.Add(-2 * time.Minute)},
			wantErr: `"exp" not satisfied`,
		},
		{
			name:    "exp missing",
			claims:  map[string]any{jwt.IssuedAtKey: now},
			wantErr: "expiration claim (exp) missing",
		},
		{
			name:    "nbf in the future",
			claims:  map[string]any{jwt.ExpirationKey: exp, jwt.NotBeforeKey: now.Add(2 * time.Minute)},
			wantErr: `"nbf" not satisfied`,
		},
		{
			name:    "signed with a different key",
			claims:  map[string]any{jwt.ExpirationKey: exp, jwt.IssuedAtKey: now},
			key:     otherKey,
			wantErr: "could not verify message",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token := jwt.New()
			require.NoError(t, token.Set(jwt.SubjectKey, "user"))
			require.NoError(t, token.Set(jwt.IssuerKey, "iss"))
			for name, value := range tt.claims {
				require.NoError(t, token.Set(name, value))
			}
			key := signingKey
			if tt.key != nil {
				key = tt.key
			}
			signed, err := jwt.Sign(token, jwt.WithKey(jwa.RS256(), key))
			require.NoError(t, err)

			_, sub, err := authenticator.parseAndValidate(string(signed))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "user", sub)
		})
	}
}
