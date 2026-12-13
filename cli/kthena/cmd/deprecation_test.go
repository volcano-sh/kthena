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
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestModelBoosterCLICommandsAreDeprecated(t *testing.T) {
	tests := []struct {
		name               string
		args               []string
		wantCommandName    string
		wantDeprecatedText []string
		wantHelpText       []string
	}{
		{
			name:            "get model-boosters",
			args:            []string{"get", "model-boosters"},
			wantCommandName: "model-boosters",
			wantDeprecatedText: []string{
				"Kthena v1.1",
				"Kthena v1.5",
				"kthena get model-servings",
				"kthena get model-servers",
				"kthena get model-routes",
			},
			wantHelpText: []string{
				"model-booster",
				"kthena get model-servings",
			},
		},
		{
			name:            "get model-booster alias",
			args:            []string{"get", "model-booster"},
			wantCommandName: "model-boosters",
			wantDeprecatedText: []string{
				"Kthena v1.1",
				"Kthena v1.5",
				"kthena get model-servings",
			},
			wantHelpText: []string{
				"model-booster",
			},
		},
		{
			name:            "describe model-booster",
			args:            []string{"describe", "model-booster"},
			wantCommandName: "model-booster",
			wantDeprecatedText: []string{
				"Kthena v1.1",
				"Kthena v1.5",
				"kthena describe model-serving",
				"kthena describe model-server",
				"kthena describe model-route",
			},
			wantHelpText: []string{
				"kthena describe model-serving",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, _, err := GetRootCmd().Find(tt.args)
			require.NoError(t, err)
			require.Equal(t, tt.wantCommandName, cmd.Name())
			require.NotEmpty(t, cmd.Deprecated)
			for _, want := range tt.wantDeprecatedText {
				assert.Contains(t, cmd.Deprecated, want)
			}
			for _, want := range tt.wantHelpText {
				assert.Contains(t, cmd.Long, want)
			}
		})
	}
}

func TestDeprecatedModelBoosterCommandsEmitWarningOnRun(t *testing.T) {
	tests := []struct {
		name string
		args []string
		cmd  *cobra.Command
	}{
		{
			name: "get model-boosters",
			args: []string{"get", "model-boosters"},
			cmd:  getModelBoostersCmd,
		},
		{
			name: "get model-booster alias",
			args: []string{"get", "model-booster"},
			cmd:  getModelBoostersCmd,
		},
		{
			name: "describe model-booster",
			args: []string{"describe", "model-booster", "demo"},
			cmd:  describeModelBoosterCmd,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origRunE := tt.cmd.RunE
			tt.cmd.RunE = func(*cobra.Command, []string) error { return nil }
			t.Cleanup(func() {
				tt.cmd.RunE = origRunE
			})

			root := GetRootCmd()
			var outBuf, errBuf bytes.Buffer
			root.SetOut(&outBuf)
			root.SetErr(&errBuf)
			root.SetArgs(tt.args)
			t.Cleanup(func() {
				root.SetOut(nil)
				root.SetErr(nil)
				root.SetArgs(nil)
			})

			require.NoError(t, root.Execute())
			combined := outBuf.String() + errBuf.String()
			assert.Contains(t, combined, "is deprecated")
			assert.Contains(t, combined, "Kthena v1.1")
			assert.Contains(t, combined, "Kthena v1.5")
		})
	}
}

func TestWarnIfModelBoosterResources(t *testing.T) {
	tests := []struct {
		name      string
		kinds     []string
		wantWarn  bool
		wantCount int
	}{
		{
			name:      "no modelbooster resources",
			kinds:     []string{"ModelServing", "ModelServer", "ModelRoute"},
			wantWarn:  false,
			wantCount: 0,
		},
		{
			name:      "single modelbooster resource",
			kinds:     []string{"ModelBooster"},
			wantWarn:  true,
			wantCount: 1,
		},
		{
			name:      "multiple modelbooster resources emit once",
			kinds:     []string{"ModelServing", "ModelBooster", "ModelBooster"},
			wantWarn:  true,
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resources []*unstructured.Unstructured
			for _, kind := range tt.kinds {
				obj := &unstructured.Unstructured{}
				obj.SetKind(kind)
				resources = append(resources, obj)
			}

			var buf bytes.Buffer
			got := warnIfModelBoosterResources(&buf, resources)
			assert.Equal(t, tt.wantWarn, got)
			assert.Equal(t, tt.wantCount, strings.Count(buf.String(), createModelBoosterDeprecationWarning))
		})
	}
}
