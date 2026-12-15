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
	"fmt"
	"io"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	getModelBoosterDeprecatedMsg = "ModelBooster is deprecated as of Kthena v1.1 and will be removed no earlier than Kthena v1.5. " +
		"Use \"kthena get model-servings\", \"kthena get model-servers\", and \"kthena get model-routes\" instead."
	describeModelBoosterDeprecatedMsg = "ModelBooster is deprecated as of Kthena v1.1 and will be removed no earlier than Kthena v1.5. " +
		"Use \"kthena describe model-serving\", \"kthena describe model-server\", and \"kthena describe model-route\" instead."
	createModelBoosterDeprecationWarning = "Warning: ModelBooster is deprecated as of Kthena v1.1 and will be removed no earlier than Kthena v1.5. " +
		"Use ModelServing, ModelServer, and ModelRoute instead."
)

// warnIfModelBoosterResources writes a single deprecation warning when rendered
// or applied manifests include a ModelBooster resource.
func warnIfModelBoosterResources(errOut io.Writer, resources []*unstructured.Unstructured) bool {
	for _, obj := range resources {
		if obj != nil && obj.GetKind() == workloadv1alpha1.ModelKind.Kind {
			_, _ = fmt.Fprintln(errOut, createModelBoosterDeprecationWarning)
			return true
		}
	}
	return false
}
