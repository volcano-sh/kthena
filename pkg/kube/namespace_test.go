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

package kube

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetNamespaceFromFile verifies the namespace reported for a present
// service account file, the error for the missing one, and the whitespace
// and trailing newline the file can carry.
func TestGetNamespaceFromFile(t *testing.T) {
	t.Run("namespace file with trailing newline", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "namespace")
		require.NoError(t, os.WriteFile(path, []byte("my-ns\n"), 0o600))

		ns, err := getNamespaceFromFile(path)
		require.NoError(t, err)
		assert.Equal(t, "my-ns", ns)
	})

	t.Run("namespace file missing", func(t *testing.T) {
		_, err := getNamespaceFromFile(filepath.Join(t.TempDir(), "does-not-exist"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not running in-cluster")
	})
}
