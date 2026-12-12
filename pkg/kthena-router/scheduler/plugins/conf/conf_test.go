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
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

func TestParseRouterConfig(t *testing.T) {
	testCases := []struct {
		name       string
		configFile string
		expectErrs string
	}{
		{
			name:       "ParseRouterConfig success",
			configFile: "../../../utils/testdata/configmap-jwt.yaml",
			expectErrs: "",
		},
		{
			name:       "missing config file",
			configFile: "non-existent-file.yaml",
			expectErrs: "failed to read config file",
		},
		{
			name:       "invalid YAML syntax",
			configFile: "../../../utils/testdata/configmap-malformed.yaml",
			expectErrs: "failed to Unmarshal routerConfiguration",
		},
		{
			name:       "plugin entry is not a mapping",
			configFile: "../../../utils/testdata/configmap-invalid.yaml",
			expectErrs: "plugin configuration must be a mapping",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRouterConfig(tc.configFile)
			if tc.expectErrs == "" {
				if err != nil {
					t.Errorf("expected no error, got %q", err.Error())
				}
				return
			}
			if err == nil {
				t.Errorf("expected error %q, got none", tc.expectErrs)
				return
			}
			if !strings.Contains(err.Error(), tc.expectErrs) {
				t.Errorf("expected error %q, got %q", tc.expectErrs, err.Error())
			}
		})
	}
}

func TestParseRouterConfigRejectsNonScalarPluginName(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "routerConfiguration.yaml")
	config := `scheduler:
  pluginConfig:
    - name:
        nested: least-latency
`
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write router configuration: %v", err)
	}

	_, err := ParseRouterConfig(configPath)
	if err == nil {
		t.Fatal("expected a non-scalar plugin name to be rejected")
	}
	if !strings.Contains(err.Error(), "cannot unmarshal") {
		t.Fatalf("expected a plugin name type error, got %v", err)
	}
}

// TestLoadSchedulerConfigAssemblesMaps checks the pure config-to-maps
// assembly; validation lives with the chain builders now.
func TestLoadSchedulerConfigAssemblesMaps(t *testing.T) {
	schedulerConfig := &SchedulerConfiguration{
		PluginConfig: []PluginConfig{
			{Name: "least-request", Args: runtime.RawExtension{Raw: []byte(`{"maxWaitingRequests": 10}`)}},
		},
		Plugins: Plugins{
			Filter: Filter{Enabled: []string{"least-request"}},
			Score:  Score{Enabled: []PluginWithWeight{{Name: "least-request", Weight: 3}}},
		},
	}

	scorePluginMap, filterPlugins, pluginsArgMap, err := LoadSchedulerConfig(schedulerConfig)
	if err != nil {
		t.Fatalf("load scheduler configuration: %v", err)
	}
	if got := scorePluginMap["least-request"]; got != 3 {
		t.Errorf("expected weight 3, got %d", got)
	}
	if len(filterPlugins) != 1 || filterPlugins[0] != "least-request" {
		t.Errorf("unexpected filter plugins %v", filterPlugins)
	}
	if _, ok := pluginsArgMap["least-request"]; !ok {
		t.Errorf("expected least-request args to be carried through")
	}
}

func TestParseRouterConfigAccessLog(t *testing.T) {
	tt := []struct {
		name   string
		config string
		want   AccessLogConfig
	}{
		{name: "section absent", config: "scheduler: {}\n", want: AccessLogConfig{}},
		{name: "upstream usage disabled", config: "accessLog:\n  includeUpstreamUsage: false\n", want: AccessLogConfig{}},
		{name: "upstream usage enabled", config: "accessLog:\n  includeUpstreamUsage: true\n", want: AccessLogConfig{IncludeUpstreamUsage: true}},
		{
			name:   "claim fields",
			config: "accessLog:\n  claimFields:\n    user_id: sub\n    tenant: https://example.com/tenant\n",
			want:   AccessLogConfig{ClaimFields: map[string]string{"user_id": "sub", "tenant": "https://example.com/tenant"}},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "routerConfiguration.yaml")
			if err := os.WriteFile(configPath, []byte(tc.config), 0o600); err != nil {
				t.Fatalf("write router configuration: %v", err)
			}
			routerConfig, err := ParseRouterConfig(configPath)
			if err != nil {
				t.Fatalf("parse router configuration: %v", err)
			}
			if !reflect.DeepEqual(routerConfig.AccessLog, tc.want) {
				t.Fatalf("AccessLog = %+v, want %+v", routerConfig.AccessLog, tc.want)
			}
		})
	}
}

func TestParseRouterConfigRejectsInvalidClaimFields(t *testing.T) {
	tt := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name:    "reserved field name",
			config:  "accessLog:\n  claimFields:\n    model_name: sub\n",
			wantErr: `invalid accessLog.claimFields: claim field name "model_name" is reserved by the access log`,
		},
		{
			name:    "invalid field name",
			config:  "accessLog:\n  claimFields:\n    User: sub\n",
			wantErr: `invalid accessLog.claimFields: claim field name "User" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name:    "empty claim name",
			config:  "accessLog:\n  claimFields:\n    user_id: \"\"\n",
			wantErr: `invalid accessLog.claimFields: claim field "user_id" must name a JWT claim`,
		},
		{
			// goyaml.v3 rejects duplicate keys before validation runs.
			name:    "duplicate field name",
			config:  "accessLog:\n  claimFields:\n    user_id: sub\n    user_id: oid\n",
			wantErr: `mapping key "user_id" already defined`,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "routerConfiguration.yaml")
			if err := os.WriteFile(configPath, []byte(tc.config), 0o600); err != nil {
				t.Fatalf("write router configuration: %v", err)
			}
			_, err := ParseRouterConfig(configPath)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParseRouterConfig() error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestParseRouterConfigRejectsDuplicatePluginFields(t *testing.T) {
	for _, tc := range []struct {
		field string
		entry string
	}{
		{field: "name", entry: "    - name: least-latency\n      name: least-request\n"},
		{field: "args", entry: "    - name: least-request\n      args: {maxWaitingRequests: 10}\n      args: {maxWaitingRequests: 100}\n"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "routerConfiguration.yaml")
			if err := os.WriteFile(path, []byte("scheduler:\n  pluginConfig:\n"+tc.entry), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := ParseRouterConfig(path); err == nil || !strings.Contains(err.Error(), "duplicate plugin configuration field "+strconv.Quote(tc.field)) {
				t.Fatalf("expected duplicate %q error, got %v", tc.field, err)
			}
		})
	}
}
