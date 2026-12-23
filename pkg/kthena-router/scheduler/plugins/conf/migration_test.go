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

package conf

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"
	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

func TestAccessLogMigration(t *testing.T) {
	const warning = "accessLog.claimFields is deprecated. Rename it to accessLog.jwtClaims"
	const mapping = "{user_id: sub, tenant_id: tid, model_name: preferred_model}"
	tests := []struct {
		name        string
		fields      string
		warn        bool
		wantMapping bool
		wantErr     string
	}{
		{name: "new only", fields: "jwtClaims: " + mapping, wantMapping: true},
		{name: "legacy only", fields: "claimFields: " + mapping, warn: true, wantMapping: true},
		{name: "neither"},
		{name: "empty legacy", fields: "claimFields: {}"},
		{name: "null legacy", fields: "claimFields: null"},
		{name: "new with empty legacy default", fields: "jwtClaims: " + mapping + "\n  claimFields: {}", wantMapping: true},
		{name: "legacy with empty new default", fields: "claimFields: " + mapping + "\n  jwtClaims: {}", warn: true, wantMapping: true},
		{name: "legacy alias", fields: "claimFields: *claims", warn: true, wantMapping: true},
		{name: "merged legacy", fields: "<<: *legacy", warn: true, wantMapping: true},
		{name: "merged legacy and new", fields: "<<: *legacy\n  jwtClaims: *claims", warn: true, wantErr: "accessLog.claimFields and accessLog.jwtClaims cannot both be non-empty"},
		{name: "both set", fields: "claimFields: {tenant_id: team}\n  jwtClaims: {tenant_id: tid}", warn: true, wantErr: "accessLog.claimFields and accessLog.jwtClaims cannot both be non-empty"},
		{name: "invalid legacy shape", fields: "claimFields: [sub]", warn: true, wantErr: "invalid accessLog.claimFields, use accessLog.jwtClaims"},
		{name: "invalid legacy mapping", fields: "claimFields: {User: sub}", warn: true, wantErr: `invalid accessLog.claimFields: claim field name "User"`},
		{name: "invalid new shape", fields: "jwtClaims: [sub]", wantErr: "invalid accessLog.jwtClaims"},
		{name: "invalid new mapping", fields: "jwtClaims: {User: sub}", wantErr: "invalid accessLog.jwtClaims"},
		{name: "duplicate legacy field", fields: "claimFields: {user_id: sub, user_id: oid}", warn: true, wantErr: `mapping key "user_id" already defined`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := klog.CaptureState()
			defer state.Restore()
			var log bytes.Buffer
			klog.LogToStderr(false)
			klog.SetOutput(io.Discard)
			klog.SetOutputBySeverity("WARNING", &log)
			const anchors = "claims: &claims " + mapping + "\nlegacy: &legacy {claimFields: *claims}\n"
			cfg, err := parseConfigString(t, anchors+"accessLog:\n  includeUpstreamUsage: true\n  "+tt.fields+"\n")
			klog.Flush()
			if tt.warn {
				assert.Equal(t, 1, strings.Count(log.String(), warning), log.String())
				assert.Contains(t, log.String(), "jwt_claims.<field>")
			} else {
				assert.NotContains(t, log.String(), warning)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, cfg)
				return
			}
			require.NoError(t, err)
			require.True(t, cfg.AccessLog.IncludeUpstreamUsage)
			if !tt.wantMapping {
				assert.Empty(t, cfg.AccessLog.JWTClaims)
				return
			}
			require.Equal(t, map[string]string{"user_id": "sub", "tenant_id": "tid", "model_name": "preferred_model"}, cfg.AccessLog.JWTClaims)
			encoded, err := yaml.Marshal(cfg.AccessLog)
			require.NoError(t, err)
			assert.Contains(t, string(encoded), "jwtClaims:")
			assert.NotContains(t, string(encoded), "claimFields:")
		})
	}
}
