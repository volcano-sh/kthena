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
	"strings"
	"testing"
)

func parseConfigString(t *testing.T, config string) (*RouterConfiguration, error) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "routerConfiguration.yaml")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write router configuration: %v", err)
	}
	return ParseRouterConfig(configPath)
}

func TestParseRouterConfigWatchScope(t *testing.T) {
	tt := []struct {
		name         string
		config       string
		wantSet      bool
		wantNS       string
		wantSelector string
	}{
		{name: "section absent", config: "scheduler: {}\n"},
		{name: "empty section", config: "watchScope: {}\n"},
		{name: "empty selector", config: "watchScope:\n  labelSelector: {}\n"},
		{name: "empty matchLabels", config: "watchScope:\n  labelSelector:\n    matchLabels: {}\n"},
		{name: "namespace only", config: "watchScope:\n  namespace: team-a\n", wantSet: true, wantNS: "team-a"},
		{name: "namespace with empty labels", config: "watchScope:\n  namespace: team-a\n  labelSelector:\n    matchLabels: {}\n", wantSet: true, wantNS: "team-a"},
		{
			name:         "namespace and labels",
			config:       "watchScope:\n  namespace: team-a\n  labelSelector:\n    matchLabels:\n      team: a\n      example.com/router: shared\n",
			wantSet:      true,
			wantNS:       "team-a",
			wantSelector: "example.com/router=shared,team=a",
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			routerConfig, err := parseConfigString(t, tc.config)
			if err != nil {
				t.Fatalf("parse router configuration: %v", err)
			}
			scope := routerConfig.WatchScope
			if got := scope.IsSet(); got != tc.wantSet {
				t.Fatalf("IsSet() = %v, want %v", got, tc.wantSet)
			}
			gotNS := ""
			if scope != nil {
				gotNS = scope.Namespace
			}
			if gotNS != tc.wantNS {
				t.Fatalf("Namespace = %q, want %q", gotNS, tc.wantNS)
			}
			if got := scope.Selector(); got != tc.wantSelector {
				t.Fatalf("Selector() = %q, want %q", got, tc.wantSelector)
			}
		})
	}
}

func TestParseRouterConfigRejectsInvalidWatchScope(t *testing.T) {
	tt := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name:    "labels without namespace",
			config:  "watchScope:\n  labelSelector:\n    matchLabels:\n      team: a\n",
			wantErr: "watchScope.namespace",
		},
		{
			name:    "labels with empty namespace",
			config:  "watchScope:\n  namespace: \"\"\n  labelSelector:\n    matchLabels:\n      team: a\n",
			wantErr: "watchScope.namespace",
		},
		{
			name:    "misspelled field",
			config:  "watchScope:\n  namespaces: team-a\n",
			wantErr: "unknown field watchScope.namespaces",
		},
		{
			name:    "matchExpressions",
			config:  "watchScope:\n  labelSelector:\n    matchExpressions:\n    - key: team\n      operator: In\n      values: [a]\n",
			wantErr: "unknown field watchScope.labelSelector.matchExpressions",
		},
		{
			name:    "not a mapping",
			config:  "watchScope: team-a\n",
			wantErr: "watchScope must be a mapping",
		},
		{
			name:    "invalid namespace",
			config:  "watchScope:\n  namespace: Team_A\n",
			wantErr: "watchScope.namespace",
		},
		{
			name:    "invalid label key",
			config:  "watchScope:\n  namespace: team-a\n  labelSelector:\n    matchLabels:\n      \"team a\": x\n",
			wantErr: "watchScope.labelSelector.matchLabels",
		},
		{
			name:    "invalid label value",
			config:  "watchScope:\n  namespace: team-a\n  labelSelector:\n    matchLabels:\n      team: \"a b\"\n",
			wantErr: "watchScope.labelSelector.matchLabels",
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfigString(t, tc.config)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParseRouterConfig() error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
