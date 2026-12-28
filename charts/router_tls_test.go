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
)

const routerTemplates = "kthena/charts/networking/templates/kthena-router/component/"

func TestRouterTLS(t *testing.T) {
	const (
		enabled     = "networking.kthenaRouter.tls.enabled=true"
		certManager = "global.certManagementMode=cert-manager"
		manual      = "global.certManagementMode=manual,global.webhook.caBundle=Zm9v"
	)
	tests := []struct {
		name            string
		settings        string
		wantSecret      string // Secret mounted for the inference listener; empty means plain HTTP.
		wantCertificate bool
		wantErr         string
	}{
		{name: "defaults"},
		{name: "null tls section", settings: "networking.kthenaRouter.tls=null"},
		{name: "cert-manager without router TLS", settings: certManager},
		{name: "manual without router TLS", settings: manual},
		{
			name:     "auto rejects router TLS",
			settings: enabled,
			wantErr:  "kthenaRouter.tls.enabled is not supported when certManagementMode is set to 'auto'",
		},
		{name: "auto ignores router TLS when networking is disabled", settings: enabled + ",networking.enabled=false"},
		{
			name:            "cert-manager creates the certificate",
			settings:        enabled + "," + certManager,
			wantSecret:      "kthena-router-tls",
			wantCertificate: true,
		},
		{
			name:       "manual uses the default Secret name",
			settings:   enabled + "," + manual,
			wantSecret: "kthena-router-tls",
		},
		{
			name:       "manual uses the configured Secret name",
			settings:   enabled + "," + manual + ",networking.kthenaRouter.tls.secretName=my-router-tls",
			wantSecret: "my-router-tls",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chart, err := loader.Load("kthena")
			require.NoError(t, err)
			values, err := strvals.Parse(tt.settings)
			require.NoError(t, err)
			require.NoError(t, chartutil.ProcessDependencies(chart, values))
			options := chartutil.ReleaseOptions{Name: "kthena", Namespace: "kthena-system", IsInstall: true}
			renderValues, err := chartutil.ToRenderValues(chart, values, options, nil)
			require.NoError(t, err)

			rendered, err := engine.Render(chart, renderValues)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			manifest, ok := rendered[routerTemplates+"deployment.yaml"]
			if !ok {
				require.Contains(t, tt.settings, "networking.enabled=false")
				return
			}
			var deployment appsv1.Deployment
			require.NoError(t, yaml.Unmarshal([]byte(manifest), &deployment))
			router := deployment.Spec.Template.Spec.Containers[0]

			var secret, mountPath string
			for _, volume := range deployment.Spec.Template.Spec.Volumes {
				if volume.Name == "router-tls-certs" {
					secret = volume.Secret.SecretName
				}
			}
			for _, mount := range router.VolumeMounts {
				if mount.Name == "router-tls-certs" {
					mountPath = mount.MountPath
				}
			}
			assert.Equal(t, tt.wantSecret, secret)

			wantScheme := corev1.URIScheme("")
			if tt.wantSecret != "" {
				wantScheme = corev1.URISchemeHTTPS
				assert.Equal(t, "/etc/router-tls", mountPath)
				assert.Contains(t, router.Args, "--tls-cert=/etc/router-tls/tls.crt")
				assert.Contains(t, router.Args, "--tls-key=/etc/router-tls/tls.key")
			} else {
				assert.Empty(t, mountPath)
				assert.NotContains(t, manifest, "--tls-cert=")
				assert.NotContains(t, manifest, "--tls-key=")
			}
			assert.Equal(t, wantScheme, router.LivenessProbe.HTTPGet.Scheme)
			assert.Equal(t, wantScheme, router.ReadinessProbe.HTTPGet.Scheme)

			if tt.wantCertificate {
				assert.Contains(t, rendered[routerTemplates+"cert-manager.yaml"], "name: kthena-router-cert\n")
			} else {
				assert.NotContains(t, rendered[routerTemplates+"cert-manager.yaml"], "name: kthena-router-cert\n")
			}
		})
	}
}
