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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/strvals"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

func renderRouterChart(t *testing.T, settings string) map[string]string {
	t.Helper()
	chart, err := loader.Load("kthena")
	require.NoError(t, err)
	values, err := strvals.Parse(settings)
	require.NoError(t, err)
	require.NoError(t, chartutil.ProcessDependencies(chart, values))
	opts := chartutil.ReleaseOptions{Name: "test", Namespace: "default", IsInstall: true}
	renderValues, err := chartutil.ToRenderValues(chart, values, opts, nil)
	require.NoError(t, err)
	rendered, err := engine.Render(chart, renderValues)
	require.NoError(t, err)
	return rendered
}

func TestJWTClaimsNoticeWhenDisabled(t *testing.T) {
	for _, setting := range []string{"networking.enabled=false", "networking.kthenaRouter.enabled=false"} {
		t.Run(setting, func(t *testing.T) {
			rendered := renderRouterChart(t, setting+",networking.kthenaRouter.accessLog.claimFields.user_id=sub")
			assert.Empty(t, rendered["kthena/templates/NOTES.txt"])
			manifest := rendered["kthena/charts/networking/templates/kthena-router/component/configmap.yaml"]
			assert.NotContains(t, manifest, "claimFields is deprecated")
		})
	}
}

func TestRouterJWTClaimsChecksum(t *testing.T) {
	checksum := func(settings string) string {
		t.Helper()
		rendered := renderRouterChart(t, settings)
		var deploy appsv1.Deployment
		manifest := rendered["kthena/charts/networking/templates/kthena-router/component/deployment.yaml"]
		require.NoError(t, yaml.Unmarshal([]byte(manifest), &deploy))
		value := deploy.Spec.Template.Annotations["checksum/config"]
		require.NotEmpty(t, value)
		return value
	}

	const current = "networking.kthenaRouter.accessLog.jwtClaims.user_id=sub"
	want := checksum(current)
	assert.Equal(t, want, checksum(current+",networking.kthenaRouter.accessLog.claimFields.tenant_id=tid"),
		"removing an ignored legacy mapping must not roll the router")
	assert.NotEqual(t, want, checksum("networking.kthenaRouter.accessLog.jwtClaims.user_id=oid"),
		"changing the active mapping must roll the router")
}

func TestRouterAccessLogJWTClaims(t *testing.T) {
	claims := map[string]any{"model_name": "preferred_model", "tenant_id": "tid"}
	previous := map[string]any{"tenant_id": "old_tid", "user_id": "sub"}
	valuesFor := func(accessLog map[string]any) map[string]any {
		return map[string]any{"networking": map[string]any{"kthenaRouter": map[string]any{"accessLog": accessLog}}}
	}
	tests := []struct {
		name       string
		accessLog  map[string]any
		reuse      bool
		wantKey    string
		wantNotice bool
		wantErr    string
	}{
		{name: "defaults"},
		{name: "new mapping", accessLog: map[string]any{"jwtClaims": claims}, wantKey: "jwtClaims"},
		{name: "old mapping stays readable by old routers", accessLog: map[string]any{"claimFields": previous}, wantKey: "claimFields", wantNotice: true},
		{name: "reuse-values without overrides keeps the old key", reuse: true, wantKey: "claimFields", wantNotice: true},
		{name: "reused empty old default", accessLog: map[string]any{"claimFields": map[string]any{}}},
		{name: "null old mapping", accessLog: map[string]any{"claimFields": nil}},
		{
			name:      "new mapping with empty old default",
			accessLog: map[string]any{"jwtClaims": claims, "claimFields": map[string]any{}},
			wantKey:   "jwtClaims",
		},
		{
			name:       "empty new mapping keeps old key",
			accessLog:  map[string]any{"jwtClaims": map[string]any{}, "claimFields": previous},
			wantKey:    "claimFields",
			wantNotice: true,
		},
		{
			name:       "both set uses only the new mapping",
			accessLog:  map[string]any{"jwtClaims": claims, "claimFields": previous},
			wantKey:    "jwtClaims",
			wantNotice: true,
		},
		{
			name:       "reuse-values with an empty new mapping can restore the old key",
			accessLog:  map[string]any{"jwtClaims": map[string]any{}, "claimFields": nil},
			reuse:      true,
			wantKey:    "claimFields",
			wantNotice: true,
		},
		{
			name:       "reuse-values restores the old mapping despite a null override",
			accessLog:  map[string]any{"jwtClaims": claims, "claimFields": nil},
			reuse:      true,
			wantKey:    "jwtClaims",
			wantNotice: true,
		},
		{
			name:      "invalid old mapping",
			accessLog: map[string]any{"claimFields": "sub"},
			wantErr:   "claimFields is deprecated",
		},
		{
			name:      "invalid new mapping",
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
				values = valuesFor(tt.accessLog)
			}
			if tt.reuse {
				// Helm --reuse-values uses the prior release's computed values as defaults.
				saved := valuesFor(map[string]any{"claimFields": previous})
				chart.Values, err = chartutil.CoalesceValues(chart, saved)
				require.NoError(t, err)
				values = chartutil.CoalesceTables(values, saved)
			}
			opts := chartutil.ReleaseOptions{Name: "test", Namespace: "default", IsInstall: !tt.reuse, IsUpgrade: tt.reuse}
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
			raw := cm.Data["routerConfiguration"]
			// Check the exact wire format before the router normalizes old keys.
			var config map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(raw), &config))
			// Parse the same ConfigMap data that the router reads on startup.
			path := filepath.Join(t.TempDir(), "routerConfiguration.yaml")
			require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
			routerConfig, err := conf.ParseRouterConfig(path)
			require.NoError(t, err)
			switch tt.wantKey {
			case "jwtClaims":
				assert.Equal(t, map[string]any{"jwtClaims": claims}, config["accessLog"])
				assert.Equal(t, map[string]string{"model_name": "preferred_model", "tenant_id": "tid"}, routerConfig.AccessLog.JWTClaims)
			case "claimFields":
				assert.Equal(t, map[string]any{"claimFields": previous}, config["accessLog"])
				assert.Equal(t, map[string]string{"user_id": "sub", "tenant_id": "old_tid"}, routerConfig.AccessLog.JWTClaims)
			default:
				assert.NotContains(t, config, "accessLog")
				assert.Empty(t, routerConfig.AccessLog.JWTClaims)
			}

			notes := rendered["kthena/templates/NOTES.txt"]
			if tt.wantNotice {
				// Operators set values on the parent chart, so both places must show its full path.
				for _, notice := range []string{notes, manifest} {
					assert.Contains(t, notice, "networking.kthenaRouter.accessLog.claimFields is deprecated")
					assert.Contains(t, notice, "networking.kthenaRouter.accessLog.jwtClaims")
					assert.Contains(t, notice, "jwt_claims.<field>")
					assert.Equal(t, tt.wantKey == "jwtClaims", strings.Contains(notice, "It is ignored"))
				}
			} else {
				assert.NotContains(t, manifest, "claimFields is deprecated")
				// Helm prints a NOTES heading even for a single newline.
				assert.Empty(t, notes)
			}
		})
	}
}
