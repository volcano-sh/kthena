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
	"fmt"
	"os"
	"strings"
)

// inClusterNamespacePath is where the service account exposes the namespace
// the pod runs in.
const inClusterNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// GetInClusterNamespace returns the namespace of the pod the component runs
// in, read from the mounted service account; components out of a cluster
// (local development) receive an error and must supply a namespace another
// way.
func GetInClusterNamespace() (string, error) {
	return getNamespaceFromFile(inClusterNamespacePath)
}

func getNamespaceFromFile(path string) (string, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", fmt.Errorf("not running in-cluster, please specify namespace")
	} else if err != nil {
		return "", fmt.Errorf("error checking namespace file: %v", err)
	}
	namespace, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("error reading namespace file: %v", err)
	}
	return strings.TrimSpace(string(namespace)), nil
}
