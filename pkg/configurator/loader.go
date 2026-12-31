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
	"fmt"
	"os"
	"strings"

	"k8s.io/klog/v2"
)

// Loader abstracts where strategy input comes from.
type Loader interface {
	Load(ctx context.Context, inputPath string) (*ProfileBundle, error)
}

type fileLoader struct{}

// NewFileLoader creates a basic file-backed strategy loader.
func NewFileLoader() Loader {
	return &fileLoader{}
}

func (l *fileLoader) Load(ctx context.Context, inputPath string) (*ProfileBundle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(inputPath) == "" {
		return nil, fmt.Errorf("strategy input path is empty")
	}

	data, err := os.ReadFile(inputPath)
	if err != nil {
		return nil, fmt.Errorf("read strategy input %q: %w", inputPath, err)
	}

	var bundle *ProfileBundle
	if err := json.Unmarshal(data, &bundle); err != nil {
		return nil, fmt.Errorf("decode strategy input %q: %w", inputPath, err)
	}
	if bundle == nil {
		return nil, fmt.Errorf("decode strategy input %q: profile bundle is null", inputPath)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	klog.Infof("Loaded profile bundle %q version %q with %d hints", bundle.Name, bundle.Version, len(bundle.Hints))
	return bundle, nil
}
