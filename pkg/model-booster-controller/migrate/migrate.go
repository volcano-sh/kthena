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

package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	clientset "github.com/volcano-sh/kthena/client-go/clientset/versioned"
	networking "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/convert"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/utils"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

const (
	lastAppliedAnnotationKey = "kubectl.kubernetes.io/last-applied-configuration"

	// StatusDetached indicates the resource's ModelBooster ownership metadata was removed.
	StatusDetached = "detached"
	// StatusAlreadyDetached indicates the resource was already independent of the ModelBooster.
	StatusAlreadyDetached = "already-detached"
	// StatusWouldDetach indicates the resource would be detached when DryRun is disabled.
	StatusWouldDetach = "would-detach"
	// StatusNotFound indicates the target resource did not exist in the cluster.
	StatusNotFound = "not-found"
	// StatusDeleted indicates the ModelBooster was deleted with orphan propagation.
	StatusDeleted = "deleted"
	// StatusWouldDelete indicates the ModelBooster would be deleted when DryRun is disabled.
	StatusWouldDelete = "would-delete"
)

var controllerLabelKeys = []string{
	utils.ModelNameLabelKey,
	utils.BackendNameLabelKey,
	utils.ManageBy,
	utils.RevisionLabelKey,
	utils.OwnerUIDKey,
}

// ConvertResult holds the standalone Kthena resources converted from a single ModelBooster.
type ConvertResult struct {
	// ModelServing is the converted standalone workload resource.
	ModelServing *workload.ModelServing
	// ModelServers are the converted standalone backend discovery resources.
	ModelServers []*networking.ModelServer
	// ModelRoute is the converted standalone routing resource.
	ModelRoute *networking.ModelRoute
}

// DetachOptions configures live cluster migration of a ModelBooster.
type DetachOptions struct {
	// DryRun computes planned detachments without mutating cluster resources.
	DryRun bool
	// DeleteModelBooster deletes the ModelBooster with orphan propagation after all children are detached.
	DeleteModelBooster bool
}

// ResourceAction describes the migration outcome for a single Kubernetes resource.
type ResourceAction struct {
	// Kind is the Kubernetes resource kind (ModelServing, ModelServer, ModelRoute, or ModelBooster).
	Kind string
	// Name is the resource metadata name.
	Name string
	// Namespace is the resource namespace.
	Namespace string
	// Status is one of the Status* constants describing the action taken.
	Status string
}

// DetachResult summarizes all actions performed during a live detachment run.
type DetachResult struct {
	// Actions lists the migration outcome for each inspected child resource and the ModelBooster.
	Actions []ResourceAction
}

// ConvertModelBooster converts a ModelBooster manifest into standalone ModelServing,
// ModelServer, and ModelRoute resources with no ModelBooster ownerReferences or controller labels.
func ConvertModelBooster(model *workload.ModelBooster) (*ConvertResult, error) {
	if model == nil {
		return nil, fmt.Errorf("model booster must not be nil")
	}
	modelCopy := model.DeepCopy()
	if modelCopy.Namespace == "" {
		modelCopy.Namespace = metav1.NamespaceDefault
	}

	modelServing, err := convert.BuildModelServing(modelCopy)
	if err != nil {
		return nil, fmt.Errorf("failed to build ModelServing: %w", err)
	}
	modelServers, err := convert.BuildModelServer(modelCopy)
	if err != nil {
		return nil, fmt.Errorf("failed to build ModelServer: %w", err)
	}
	modelRoute := convert.BuildModelRoute(modelCopy)

	userLabels := filterUserLabels(modelCopy.Labels)
	userAnnotations := filterUserAnnotations(modelCopy.Annotations)

	sanitizeStandaloneMetadata(&modelServing.ObjectMeta, modelCopy, userLabels, userAnnotations)
	sanitizePodTemplates(modelServing)

	for _, ms := range modelServers {
		sanitizeStandaloneMetadata(&ms.ObjectMeta, modelCopy, userLabels, userAnnotations)
		if ms.Spec.WorkloadSelector != nil {
			// Replace the ModelBooster UID selector with the stable ModelServing pod label.
			ms.Spec.WorkloadSelector.MatchLabels = map[string]string{
				workload.ModelServingNameLabelKey: modelServing.Name,
			}
		}
	}

	sanitizeStandaloneMetadata(&modelRoute.ObjectMeta, modelCopy, userLabels, userAnnotations)

	return &ConvertResult{
		ModelServing: modelServing,
		ModelServers: modelServers,
		ModelRoute:   modelRoute,
	}, nil
}

// ConvertYAML converts one or more ModelBooster YAML documents into standalone
// multi-document YAML containing ModelServing, ModelServer, and ModelRoute manifests.
func ConvertYAML(input []byte) ([]byte, error) {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(input), 4096)
	var docs [][]byte
	converted := 0

	for docIndex := 1; ; docIndex++ {
		var raw map[string]interface{}
		err := decoder.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to decode YAML document %d: %w", docIndex, err)
		}
		if len(raw) == 0 {
			continue
		}

		obj := &unstructured.Unstructured{Object: raw}
		if obj.GetKind() != workload.ModelKind.Kind {
			return nil, fmt.Errorf("document %d has kind %q, expected %q", docIndex, obj.GetKind(), workload.ModelKind.Kind)
		}

		model := &workload.ModelBooster{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, model); err != nil {
			return nil, fmt.Errorf("failed to convert document %d to ModelBooster: %w", docIndex, err)
		}

		res, err := ConvertModelBooster(model)
		if err != nil {
			return nil, fmt.Errorf("failed to convert ModelBooster %q (document %d): %w", model.Name, docIndex, err)
		}

		resources := make([]any, 0, 2+len(res.ModelServers))
		resources = append(resources, res.ModelServing)
		for _, ms := range res.ModelServers {
			resources = append(resources, ms)
		}
		resources = append(resources, res.ModelRoute)

		for _, resource := range resources {
			rendered, err := marshalCleanYAML(resource)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal migrated resource: %w", err)
			}
			docs = append(docs, bytes.TrimSpace(rendered))
		}
		converted++
	}

	if converted == 0 {
		return nil, fmt.Errorf("no ModelBooster documents found in input")
	}

	var out bytes.Buffer
	for i, doc := range docs {
		if i > 0 {
			out.WriteString("---\n")
		}
		out.Write(doc)
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// DetachModelBooster detaches generated ModelServing, ModelServer, and ModelRoute resources
// from a live ModelBooster without modifying workload specs or restarting inference pods.
func DetachModelBooster(ctx context.Context, client clientset.Interface, namespace, name string, opts DetachOptions) (*DetachResult, error) {
	if namespace == "" {
		namespace = metav1.NamespaceDefault
	}
	result := &DetachResult{}

	model, err := client.WorkloadV1alpha1().ModelBoosters(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			result.Actions = append(result.Actions, ResourceAction{
				Kind:      workload.ModelKind.Kind,
				Name:      name,
				Namespace: namespace,
				Status:    StatusNotFound,
			})
			return result, nil
		}
		return nil, fmt.Errorf("failed to get ModelBooster %s/%s: %w", namespace, name, err)
	}

	userLabels := filterUserLabels(model.Labels)
	userAnnotations := filterUserAnnotations(model.Annotations)

	servingNames, err := discoverModelServingNames(ctx, client, model)
	if err != nil {
		return nil, err
	}
	for _, servingName := range servingNames {
		action, err := detachModelServing(ctx, client, model, servingName, userLabels, userAnnotations, opts.DryRun)
		if err != nil {
			return nil, err
		}
		result.Actions = append(result.Actions, action)
	}

	serverNames, err := discoverModelServerNames(ctx, client, model)
	if err != nil {
		return nil, err
	}
	for _, serverName := range serverNames {
		action, err := detachModelServer(ctx, client, model, serverName, userLabels, userAnnotations, opts.DryRun)
		if err != nil {
			return nil, err
		}
		result.Actions = append(result.Actions, action)
	}

	routeNames, err := discoverModelRouteNames(ctx, client, model)
	if err != nil {
		return nil, err
	}
	for _, routeName := range routeNames {
		action, err := detachModelRoute(ctx, client, model, routeName, userLabels, userAnnotations, opts.DryRun)
		if err != nil {
			return nil, err
		}
		result.Actions = append(result.Actions, action)
	}

	if opts.DeleteModelBooster {
		if opts.DryRun {
			result.Actions = append(result.Actions, ResourceAction{
				Kind:      workload.ModelKind.Kind,
				Name:      model.Name,
				Namespace: model.Namespace,
				Status:    StatusWouldDelete,
			})
			return result, nil
		}
		// Use orphan propagation as an extra safeguard against garbage collection.
		deleteOpts := metav1.DeleteOptions{
			PropagationPolicy: ptr.To(metav1.DeletePropagationOrphan),
		}
		if err := client.WorkloadV1alpha1().ModelBoosters(model.Namespace).Delete(ctx, model.Name, deleteOpts); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to delete ModelBooster %s/%s: %w", model.Namespace, model.Name, err)
		}
		result.Actions = append(result.Actions, ResourceAction{
			Kind:      workload.ModelKind.Kind,
			Name:      model.Name,
			Namespace: model.Namespace,
			Status:    StatusDeleted,
		})
	}

	return result, nil
}

func discoverModelServingNames(ctx context.Context, client clientset.Interface, model *workload.ModelBooster) ([]string, error) {
	nameSet := map[string]struct{}{}
	if expected := utils.GetBackendResourceName(model.Name, model.Spec.Backend.Name); expected != "" {
		nameSet[expected] = struct{}{}
	}
	if model.UID != "" {
		list, err := client.WorkloadV1alpha1().ModelServings(model.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(map[string]string{utils.OwnerUIDKey: string(model.UID)}).String(),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list ModelServings for ModelBooster %s/%s: %w", model.Namespace, model.Name, err)
		}
		for i := range list.Items {
			nameSet[list.Items[i].Name] = struct{}{}
		}
	}
	return sortedKeys(nameSet), nil
}

func discoverModelServerNames(ctx context.Context, client clientset.Interface, model *workload.ModelBooster) ([]string, error) {
	nameSet := map[string]struct{}{}
	if expected := utils.GetBackendResourceName(model.Name, model.Spec.Backend.Name); expected != "" {
		nameSet[expected] = struct{}{}
	}
	if model.UID != "" {
		list, err := client.NetworkingV1alpha1().ModelServers(model.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(map[string]string{utils.OwnerUIDKey: string(model.UID)}).String(),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list ModelServers for ModelBooster %s/%s: %w", model.Namespace, model.Name, err)
		}
		for i := range list.Items {
			nameSet[list.Items[i].Name] = struct{}{}
		}
	}
	return sortedKeys(nameSet), nil
}

func discoverModelRouteNames(ctx context.Context, client clientset.Interface, model *workload.ModelBooster) ([]string, error) {
	nameSet := map[string]struct{}{
		model.Name: {},
	}
	if model.UID != "" {
		list, err := client.NetworkingV1alpha1().ModelRoutes(model.Namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(map[string]string{utils.OwnerUIDKey: string(model.UID)}).String(),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list ModelRoutes for ModelBooster %s/%s: %w", model.Namespace, model.Name, err)
		}
		for i := range list.Items {
			nameSet[list.Items[i].Name] = struct{}{}
		}
	}
	return sortedKeys(nameSet), nil
}

func detachModelServing(
	ctx context.Context,
	client clientset.Interface,
	model *workload.ModelBooster,
	servingName string,
	userLabels, userAnnotations map[string]string,
	dryRun bool,
) (ResourceAction, error) {
	action := ResourceAction{
		Kind:      workload.ModelServingKind.Kind,
		Name:      servingName,
		Namespace: model.Namespace,
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := client.WorkloadV1alpha1().ModelServings(model.Namespace).Get(ctx, servingName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				action.Status = StatusNotFound
				return nil
			}
			return err
		}
		updated := current.DeepCopy()
		changed := detachMetadata(&updated.ObjectMeta, model, userLabels, userAnnotations)
		if !changed {
			action.Status = StatusAlreadyDetached
			return nil
		}
		if dryRun {
			action.Status = StatusWouldDetach
			return nil
		}
		if _, err := client.WorkloadV1alpha1().ModelServings(model.Namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return err
		}
		action.Status = StatusDetached
		return nil
	})
	if err != nil {
		return action, fmt.Errorf("failed to detach ModelServing %s/%s: %w", model.Namespace, servingName, err)
	}
	return action, nil
}

func detachModelServer(
	ctx context.Context,
	client clientset.Interface,
	model *workload.ModelBooster,
	serverName string,
	userLabels, userAnnotations map[string]string,
	dryRun bool,
) (ResourceAction, error) {
	action := ResourceAction{
		Kind:      networking.ModelServerKind,
		Name:      serverName,
		Namespace: model.Namespace,
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := client.NetworkingV1alpha1().ModelServers(model.Namespace).Get(ctx, serverName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				action.Status = StatusNotFound
				return nil
			}
			return err
		}
		updated := current.DeepCopy()
		changed := detachMetadata(&updated.ObjectMeta, model, userLabels, userAnnotations)
		if !changed {
			action.Status = StatusAlreadyDetached
			return nil
		}
		if dryRun {
			action.Status = StatusWouldDetach
			return nil
		}
		if _, err := client.NetworkingV1alpha1().ModelServers(model.Namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return err
		}
		action.Status = StatusDetached
		return nil
	})
	if err != nil {
		return action, fmt.Errorf("failed to detach ModelServer %s/%s: %w", model.Namespace, serverName, err)
	}
	return action, nil
}

func detachModelRoute(
	ctx context.Context,
	client clientset.Interface,
	model *workload.ModelBooster,
	routeName string,
	userLabels, userAnnotations map[string]string,
	dryRun bool,
) (ResourceAction, error) {
	action := ResourceAction{
		Kind:      networking.ModelRouteKind,
		Name:      routeName,
		Namespace: model.Namespace,
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := client.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, routeName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				action.Status = StatusNotFound
				return nil
			}
			return err
		}
		updated := current.DeepCopy()
		changed := detachMetadata(&updated.ObjectMeta, model, userLabels, userAnnotations)
		if !changed {
			action.Status = StatusAlreadyDetached
			return nil
		}
		if dryRun {
			action.Status = StatusWouldDetach
			return nil
		}
		if _, err := client.NetworkingV1alpha1().ModelRoutes(model.Namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return err
		}
		action.Status = StatusDetached
		return nil
	})
	if err != nil {
		return action, fmt.Errorf("failed to detach ModelRoute %s/%s: %w", model.Namespace, routeName, err)
	}
	return action, nil
}

// detachMetadata removes ModelBooster ownerReferences and controller labels from meta
// and merges missing user-defined labels and annotations.
func detachMetadata(meta *metav1.ObjectMeta, model *workload.ModelBooster, userLabels, userAnnotations map[string]string) bool {
	changed := false

	if len(meta.OwnerReferences) > 0 {
		kept := make([]metav1.OwnerReference, 0, len(meta.OwnerReferences))
		for _, ref := range meta.OwnerReferences {
			if matchesModelBoosterOwnerRef(ref, model) {
				changed = true
				continue
			}
			kept = append(kept, ref)
		}
		if changed {
			if len(kept) == 0 {
				meta.OwnerReferences = nil
			} else {
				meta.OwnerReferences = kept
			}
		}
	}

	for _, key := range controllerLabelKeys {
		if _, ok := meta.Labels[key]; ok {
			delete(meta.Labels, key)
			changed = true
		}
	}

	if len(userLabels) > 0 {
		if meta.Labels == nil {
			meta.Labels = make(map[string]string, len(userLabels))
		}
		for k, v := range userLabels {
			if _, exists := meta.Labels[k]; !exists {
				meta.Labels[k] = v
				changed = true
			}
		}
	}
	if len(meta.Labels) == 0 {
		meta.Labels = nil
	}

	if len(userAnnotations) > 0 {
		if meta.Annotations == nil {
			meta.Annotations = make(map[string]string, len(userAnnotations))
		}
		for k, v := range userAnnotations {
			if _, exists := meta.Annotations[k]; !exists {
				meta.Annotations[k] = v
				changed = true
			}
		}
	}
	if len(meta.Annotations) == 0 {
		meta.Annotations = nil
	}

	return changed
}

func matchesModelBoosterOwnerRef(ref metav1.OwnerReference, model *workload.ModelBooster) bool {
	if ref.Kind != workload.ModelKind.Kind {
		return false
	}
	if model.UID != "" && ref.UID != "" {
		return ref.UID == model.UID
	}
	return ref.Name == model.Name
}

func sanitizeStandaloneMetadata(meta *metav1.ObjectMeta, model *workload.ModelBooster, userLabels, userAnnotations map[string]string) {
	detachMetadata(meta, model, userLabels, userAnnotations)
}

func sanitizePodTemplates(ms *workload.ModelServing) {
	stripTemplateLabels := func(tmpl *workload.PodTemplateSpec) {
		if tmpl == nil || tmpl.Metadata == nil {
			return
		}
		for _, key := range controllerLabelKeys {
			delete(tmpl.Metadata.Labels, key)
		}
		if len(tmpl.Metadata.Labels) == 0 {
			tmpl.Metadata.Labels = nil
		}
		if len(tmpl.Metadata.Labels) == 0 && len(tmpl.Metadata.Annotations) == 0 {
			tmpl.Metadata = nil
		}
	}
	for i := range ms.Spec.Template.Roles {
		stripTemplateLabels(&ms.Spec.Template.Roles[i].EntryTemplate)
		stripTemplateLabels(ms.Spec.Template.Roles[i].WorkerTemplate)
	}
}

func filterUserLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if isControllerLabel(k) {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func filterUserAnnotations(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if k == lastAppliedAnnotationKey {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func isControllerLabel(key string) bool {
	for _, controllerKey := range controllerLabelKeys {
		if key == controllerKey {
			return true
		}
	}
	return strings.HasPrefix(key, workload.GroupName+"/")
}

func marshalCleanYAML(obj any) ([]byte, error) {
	unstructuredMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	delete(unstructuredMap, "status")
	if metaMap, ok := unstructuredMap["metadata"].(map[string]interface{}); ok {
		delete(metaMap, "creationTimestamp")
	}
	return yaml.Marshal(unstructuredMap)
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
