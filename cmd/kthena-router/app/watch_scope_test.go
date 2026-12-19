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
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/volcano-sh/kthena/pkg/kthena-router/controller"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

func TestValidateWatchScope(t *testing.T) {
	namespaceScope := &conf.WatchScopeConfig{Namespace: "team-a"}
	labelScope := &conf.WatchScopeConfig{Namespace: "team-a", LabelSelector: &conf.WatchLabelSelector{MatchLabels: map[string]string{"team": "a"}}}
	emptyScope := &conf.WatchScopeConfig{LabelSelector: &conf.WatchLabelSelector{}}

	tests := []struct {
		name             string
		scope            *conf.WatchScopeConfig
		configSource     string
		enableGatewayAPI bool
		wantErr          string
	}{
		{name: "unset with Gateway API", scope: nil, configSource: ConfigSourceKubernetes, enableGatewayAPI: true},
		{name: "empty with Gateway API", scope: emptyScope, configSource: ConfigSourceKubernetes, enableGatewayAPI: true},
		{name: "unset with file source", scope: nil, configSource: ConfigSourceFile},
		{name: "namespace", scope: namespaceScope, configSource: ConfigSourceKubernetes},
		{name: "labels", scope: labelScope, configSource: ConfigSourceKubernetes},
		{
			name:             "namespace with Gateway API",
			scope:            namespaceScope,
			configSource:     ConfigSourceKubernetes,
			enableGatewayAPI: true,
			wantErr:          "watchScope is not supported with --enable-gateway-api",
		},
		{
			name:             "labels with Gateway API",
			scope:            labelScope,
			configSource:     ConfigSourceKubernetes,
			enableGatewayAPI: true,
			wantErr:          "watchScope is not supported with --enable-gateway-api",
		},
		{
			name:         "file source",
			scope:        namespaceScope,
			configSource: ConfigSourceFile,
			wantErr:      "watchScope is not supported with --config-source=file",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWatchScope(tc.scope, tc.configSource, tc.enableGatewayAPI)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestNewControllerWatchScope(t *testing.T) {
	assert.Equal(t, controller.WatchScope{}, newControllerWatchScope(nil))
	assert.Equal(t,
		controller.WatchScope{Namespace: "team-a", LabelSelector: "router=a,team=a"},
		newControllerWatchScope(&conf.WatchScopeConfig{
			Namespace:     "team-a",
			LabelSelector: &conf.WatchLabelSelector{MatchLabels: map[string]string{"team": "a", "router": "a"}},
		}))
}
