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

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/convert"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/migrate"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func TestMigrateModelBoosterArgumentValidation(t *testing.T) {
	tests := []struct {
		name      string
		file      string
		output    string
		deleteMB  bool
		args      []string
		wantError string
	}{
		{
			name:      "neither file nor name",
			wantError: "specify either --file",
		},
		{
			name:      "both file and name",
			file:      "model.yaml",
			args:      []string{"demo"},
			wantError: "cannot specify both --file and a ModelBooster name",
		},
		{
			name:      "delete flag with file",
			file:      "model.yaml",
			deleteMB:  true,
			wantError: "--delete-model-booster cannot be used with --file",
		},
		{
			name:      "output flag with live name",
			output:    "out.yaml",
			args:      []string{"demo"},
			wantError: "--output can only be used with --file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldFile, oldOutput, oldDelete := migrateFile, migrateOutput, migrateDeleteModelBooster
			t.Cleanup(func() {
				migrateFile, migrateOutput, migrateDeleteModelBooster = oldFile, oldOutput, oldDelete
			})
			migrateFile, migrateOutput, migrateDeleteModelBooster = tt.file, tt.output, tt.deleteMB

			err := runMigrateModelBooster(migrateModelBoosterCmd, tt.args)
			require.ErrorContains(t, err, tt.wantError)
		})
	}
}

func TestRunMigrateModelBoosterFile(t *testing.T) {
	examplePath := filepath.Join("..", "..", "..", "examples", "model-booster", "Qwen2.5-0.5B-Instruct.yaml")
	outFile := filepath.Join(t.TempDir(), "migrated.yaml")

	var outBuf bytes.Buffer
	migrateModelBoosterCmd.SetOut(&outBuf)
	t.Cleanup(func() {
		migrateModelBoosterCmd.SetOut(nil)
	})

	require.NoError(t, runMigrateModelBoosterFile(migrateModelBoosterCmd, examplePath, outFile))
	assert.Contains(t, outBuf.String(), outFile)

	rendered, err := os.ReadFile(outFile)
	require.NoError(t, err)
	assert.Contains(t, string(rendered), "kind: ModelServing")
	assert.Contains(t, string(rendered), "kind: ModelServer")
	assert.Contains(t, string(rendered), "kind: ModelRoute")
	assert.NotContains(t, string(rendered), "ownerReferences")
}

func TestRunMigrateModelBoosterCluster(t *testing.T) {
	examplePath := filepath.Join("..", "..", "..", "examples", "model-booster", "Qwen2.5-0.5B-Instruct.yaml")
	raw, err := os.ReadFile(examplePath)
	require.NoError(t, err)

	var model workload.ModelBooster
	require.NoError(t, yaml.Unmarshal(raw, &model))
	model.Namespace = metav1.NamespaceDefault
	model.UID = "cli-migrate-uid"

	serving, err := convert.BuildModelServing(&model)
	require.NoError(t, err)
	servers, err := convert.BuildModelServer(&model)
	require.NoError(t, err)
	route := convert.BuildModelRoute(&model)

	client := fake.NewSimpleClientset(&model, serving, servers[0], route)
	var outBuf bytes.Buffer

	err = runMigrateModelBoosterCluster(context.Background(), client, &outBuf, model.Namespace, model.Name, migrate.DetachOptions{})
	require.NoError(t, err)
	assert.Contains(t, outBuf.String(), "ModelServing/demo-backend1 (namespace default): detached")
	assert.Contains(t, outBuf.String(), "ModelServer/demo-backend1 (namespace default): detached")
	assert.Contains(t, outBuf.String(), "ModelRoute/demo (namespace default): detached")
	assert.Contains(t, outBuf.String(), "kubectl delete modelbooster demo -n default --cascade=orphan")
}
