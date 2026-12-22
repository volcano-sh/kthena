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

package conf

import (
	"fmt"
	"slices"
	"strings"

	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

// WatchScopeConfig limits the Kubernetes objects the router watches. When
// unset, the router watches all namespaces and all objects.
type WatchScopeConfig struct {
	// Namespace limits the router to ModelRoutes, ModelServers,
	// ExternalModelProviders, credential Secrets and Pods in this namespace.
	Namespace string `yaml:"namespace,omitempty"`
	// LabelSelector requires Namespace and limits the router to ModelRoutes, ModelServers and
	// ExternalModelProviders carrying all of these labels. It does not apply
	// to Pods, which are selected by the workloadSelector of a ModelServer.
	LabelSelector *WatchLabelSelector `yaml:"labelSelector,omitempty"`
}

// WatchLabelSelector selects objects by labels. Only matchLabels is supported.
type WatchLabelSelector struct {
	MatchLabels map[string]string `yaml:"matchLabels,omitempty"`
}

// UnmarshalYAML rejects unknown fields, so that a misspelled field does not
// silently widen the scope to the whole cluster.
func (w *WatchScopeConfig) UnmarshalYAML(value *yaml.Node) error {
	if err := checkMappingKeys(value, "watchScope", "namespace", "labelSelector"); err != nil {
		return err
	}
	type plain WatchScopeConfig
	return value.Decode((*plain)(w))
}

// UnmarshalYAML rejects fields other than matchLabels, such as
// matchExpressions, which would otherwise be ignored.
func (s *WatchLabelSelector) UnmarshalYAML(value *yaml.Node) error {
	if err := checkMappingKeys(value, "watchScope.labelSelector", "matchLabels"); err != nil {
		return err
	}
	type plain WatchLabelSelector
	return value.Decode((*plain)(s))
}

func checkMappingKeys(value *yaml.Node, path string, allowed ...string) error {
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("%s must be a mapping", path)
	}
	for i := 0; i < len(value.Content); i += 2 {
		key := value.Content[i].Value
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unknown field %s.%s, supported fields are: %s", path, key, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// IsSet reports whether the scope limits the objects the router watches.
func (w *WatchScopeConfig) IsSet() bool {
	return w != nil && (w.Namespace != "" || w.Selector() != "")
}

// Selector returns the label selector in the format of the list option
// labelSelector, or an empty string when no label is required.
func (w *WatchScopeConfig) Selector() string {
	if w == nil || w.LabelSelector == nil || len(w.LabelSelector.MatchLabels) == 0 {
		return ""
	}
	return labels.SelectorFromSet(w.LabelSelector.MatchLabels).String()
}

// String describes the scope for logging.
func (w *WatchScopeConfig) String() string {
	namespace := "<all>"
	if w != nil && w.Namespace != "" {
		namespace = w.Namespace
	}
	selector := "<none>"
	if s := w.Selector(); s != "" {
		selector = s
	}
	return fmt.Sprintf("namespace=%s, labelSelector=%s", namespace, selector)
}

func validateWatchScope(w *WatchScopeConfig) error {
	if w == nil {
		return nil
	}
	var errs field.ErrorList
	path := field.NewPath("watchScope")
	if w.Namespace != "" {
		for _, msg := range validation.IsDNS1123Label(w.Namespace) {
			errs = append(errs, field.Invalid(path.Child("namespace"), w.Namespace, msg))
		}
	}
	if w.LabelSelector != nil {
		if len(w.LabelSelector.MatchLabels) > 0 && w.Namespace == "" {
			errs = append(errs, field.Required(path.Child("namespace"), "required when watchScope.labelSelector.matchLabels is non-empty"))
		}
		errs = append(errs, metav1validation.ValidateLabels(w.LabelSelector.MatchLabels, path.Child("labelSelector", "matchLabels"))...)
	}
	return errs.ToAggregate()
}
