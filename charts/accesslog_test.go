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

package charts_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

func TestRouterAccessLogJWTClaims(t *testing.T) {
	claims := map[string]any{"model_name": "preferred_model", "tenant_id": "tid"}
	wantClaims := map[string]string{"model_name": "preferred_model", "tenant_id": "tid"}
	tests := []struct {
		name      string
		accessLog map[string]any
		want      conf.AccessLogConfig
		wantErr   string
	}{
		{name: "defaults"},
		{
			name:      "JWT claims may share built-in names",
			accessLog: map[string]any{"jwtClaims": claims},
			want:      conf.AccessLogConfig{JWTClaims: wantClaims},
		},
		{
			name:      "JWT claims with upstream usage",
			accessLog: map[string]any{"jwtClaims": claims, "includeUpstreamUsage": true},
			want:      conf.AccessLogConfig{JWTClaims: wantClaims, IncludeUpstreamUsage: true},
		},
		{
			name:      "invalid mapping",
			accessLog: map[string]any{"jwtClaims": []any{"sub"}},
			wantErr:   "accessLog.jwtClaims must be a mapping",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chart, err := loader.Load("kthena")
			require.NoError(t, err)
			values := map[string]any{}
			if tt.accessLog != nil {
				values["networking"] = map[string]any{"kthenaRouter": map[string]any{"accessLog": tt.accessLog}}
			}
			require.NoError(t, chartutil.ProcessDependencies(chart, values))
			opts := chartutil.ReleaseOptions{Name: "test", Namespace: "default", IsInstall: true}
			renderValues, err := chartutil.ToRenderValues(chart, values, opts, nil)
			require.NoError(t, err)
			rendered, err := engine.Render(chart, renderValues)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			var cm corev1.ConfigMap
			manifest := rendered["kthena/charts/networking/templates/kthena-router/component/configmap.yaml"]
			require.NoError(t, yaml.Unmarshal([]byte(manifest), &cm))
			require.Contains(t, cm.Data, "routerConfiguration")
			raw := []byte(cm.Data["routerConfiguration"])
			var config map[string]any
			require.NoError(t, yaml.Unmarshal(raw, &config))
			if tt.accessLog == nil {
				assert.NotContains(t, config, "accessLog")
			} else {
				assert.Equal(t, tt.accessLog, config["accessLog"])
			}

			path := filepath.Join(t.TempDir(), "routerConfiguration.yaml")
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			routerConfig, err := conf.ParseRouterConfig(path)
			require.NoError(t, err)
			assert.Equal(t, tt.want, routerConfig.AccessLog)
		})
	}
}
