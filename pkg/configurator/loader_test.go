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

package configurator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileLoaderLoad(t *testing.T) {
	generated := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name        string
		path        string
		contents    string
		writeFile   bool
		cancel      bool
		want        *ProfileBundle
		wantErr     error
		wantErrText string
		syntaxError bool
	}{
		{
			name: "valid bundle", path: "bundle.json", writeFile: true,
			contents: `{"name":"example","version":"v1","generated":"2026-01-02T03:04:05Z","hints":[{"key":"replicas","value":"2","reason":"capacity","required":true}]}`,
			want:     &ProfileBundle{Name: "example", Version: "v1", Generated: generated, Hints: []Hint{{Key: "replicas", Value: "2", Reason: "capacity", Required: true}}},
		},
		{name: "empty object", path: "bundle.json", writeFile: true, contents: `{}`, want: &ProfileBundle{}},
		{name: "empty path", wantErrText: "path is empty"},
		{name: "whitespace path", path: " \t ", wantErrText: "path is empty"},
		{name: "missing file", path: "missing.json", wantErr: os.ErrNotExist, wantErrText: "read strategy input"},
		{name: "invalid JSON", path: "bundle.json", writeFile: true, contents: `{`, wantErrText: "decode strategy input", syntaxError: true},
		{name: "empty file", path: "bundle.json", writeFile: true, wantErrText: "decode strategy input", syntaxError: true},
		{name: "null bundle", path: "bundle.json", writeFile: true, contents: `null`, wantErrText: "bundle is null"},
		{name: "cancelled context", path: "missing.json", cancel: true, wantErr: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := tt.path
			if path != "" && path != " \t " {
				path = filepath.Join(t.TempDir(), path)
			}
			if tt.writeFile {
				require.NoError(t, os.WriteFile(path, []byte(tt.contents), 0600))
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				cancel()
			}

			got, err := NewFileLoader().Load(ctx, path)
			if tt.wantErr != nil || tt.wantErrText != "" || tt.syntaxError {
				require.Error(t, err)
				assert.Nil(t, got)
				if tt.wantErr != nil {
					assert.ErrorIs(t, err, tt.wantErr)
				}
				if tt.wantErrText != "" {
					assert.ErrorContains(t, err, tt.wantErrText)
				}
				if tt.syntaxError {
					var syntaxErr *json.SyntaxError
					assert.ErrorAs(t, err, &syntaxErr)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
