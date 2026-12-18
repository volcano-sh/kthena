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

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/cli/kthena/cmd"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestCreateManifestDryRunOutputsYAML(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values string
		want   float64
	}{
		{name: "default", want: 1},
		{name: "explicit replicas", values: "replicas: 3\n", want: 3},
		{name: "scale to zero", values: "replicas: 0\n", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"create", "manifest", "--template", "Qwen/Qwen3-8B", "--name", "dry-run-test", "--dry-run"}
			if tc.values != "" {
				valuesFile := filepath.Join(t.TempDir(), "values.yaml")
				require.NoError(t, os.WriteFile(valuesFile, []byte(tc.values), 0o600))
				args = append(args, "--values-file", valuesFile)
			}
			manifest := createManifestDryRun(t, args)
			assert.Equal(t, "ModelBooster", manifest.GetKind())
			assert.Equal(t, "dry-run-test", manifest.GetName())
			replicas, found, err := unstructured.NestedFloat64(manifest.Object, "spec", "backend", "replicas")
			require.NoError(t, err)
			assert.True(t, found, "spec.backend.replicas must be present")
			assert.Equal(t, tc.want, replicas)
			for _, field := range []string{"minReplicas", "maxReplicas"} {
				_, found, err := unstructured.NestedFieldNoCopy(manifest.Object, "spec", "backend", field)
				require.NoError(t, err)
				assert.False(t, found, "spec.backend.%s is no longer in the API", field)
			}
		})
	}
}

func createManifestDryRun(t *testing.T, args []string) unstructured.Unstructured {
	t.Helper()
	cmd.InitTemplates(templatesFS)

	var output bytes.Buffer
	root := cmd.GetRootCmd()
	manifestCmd, _, err := root.Find(args)
	require.NoError(t, err)
	for _, name := range []string{"template", "name", "dry-run", "values-file"} {
		flag := manifestCmd.Flags().Lookup(name)
		value, changed := flag.Value.String(), flag.Changed
		t.Cleanup(func() {
			if err := flag.Value.Set(value); err != nil {
				t.Errorf("restore --%s: %v", name, err)
			}
			flag.Changed = changed
		})
	}

	previousOutput := root.OutOrStdout()
	t.Cleanup(func() {
		root.SetOut(previousOutput)
		root.SetArgs(nil)
	})
	root.SetOut(&output)
	root.SetArgs(args)
	require.NoError(t, root.Execute())

	var manifest unstructured.Unstructured
	require.NoError(t, yaml.Unmarshal(output.Bytes(), &manifest.Object), "stdout: %s", &output)
	return manifest
}
