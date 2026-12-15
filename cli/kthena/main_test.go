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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/cli/kthena/cmd"
)

func TestCreateManifestDryRunEmitsModelBoosterDeprecationWarning(t *testing.T) {
	cmd.InitTemplates(templatesFS)

	root := cmd.GetRootCmd()
	var outBuf, errBuf bytes.Buffer
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	root.SetArgs([]string{"create", "manifest", "--template", "Qwen/Qwen3-8B", "--name", "test-qwen", "--dry-run"})
	t.Cleanup(func() {
		root.SetOut(nil)
		root.SetErr(nil)
		root.SetArgs(nil)
	})

	require.NoError(t, root.Execute())
	assert.Contains(t, errBuf.String(), "ModelBooster is deprecated as of Kthena v1.1")
	assert.Contains(t, errBuf.String(), "Kthena v1.5")
}
