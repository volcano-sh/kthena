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

package controller

import (
	"context"
	"fmt"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/convert"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/utils"
	msplugins "github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
)

// createOrUpdateModelServing attempts to create model serving if model serving does not exist, or update it if it is different from model.
func (mc *ModelBoosterController) createOrUpdateModelServing(ctx context.Context, model *workload.ModelBooster) error {
	existingModelServings, err := mc.listModelServingsByLabel(model)
	if err != nil {
		return err
	}

	modelServing, err := convert.BuildModelServing(model)
	if err != nil {
		klog.Errorf("failed to build model serving for model %s: %v", model.Name, err)
		return err
	}

	oldModelServing, err := mc.modelServingLister.ModelServings(modelServing.Namespace).Get(modelServing.Name)
	if err != nil {
		// check if not found error directly return
		if !apierrors.IsNotFound(err) {
			klog.Errorf("failed to get ModelServing %s: %v", klog.KObj(modelServing), err)
			return err
		}
		// resource not found need create
		if err := mc.checkLiveModel(ctx, model); err != nil {
			return err
		}
		klog.V(4).Infof("Create ModelServing %s", modelServing.Name)
		if _, err := mc.client.WorkloadV1alpha1().ModelServings(model.Namespace).Create(ctx, modelServing, metav1.CreateOptions{}); err != nil {
			klog.Errorf("failed to create ModelServing %s: %v", klog.KObj(modelServing), err)
			return err
		}
	} else if err := checkModelServingOwner(model, oldModelServing); err != nil {
		return err
	} else if oldModelServing.Labels[utils.RevisionLabelKey] == modelServing.Labels[utils.RevisionLabelKey] {
		// The revision label is derived from the ModelBooster, so an equal label
		// means the user changed nothing. Skip the legacy-child check here: the
		// converter's output can differ between controller versions, and that
		// difference is not a change the user asked for.
		klog.Infof("ModelServing %s of model %s does not need to update", modelServing.Name, model.Name)
	} else {
		oldModelServing, err = mc.liveChild(ctx, model, oldModelServing)
		if err != nil {
			return err
		}
		preserveLegacyTemplateRevision(oldModelServing, modelServing)
		if err := msplugins.PreserveChildPluginConfiguration(oldModelServing, modelServing); err != nil {
			return err
		}
		updated := oldModelServing.DeepCopy()
		updated.Spec = modelServing.Spec
		if updated.Labels == nil {
			updated.Labels = make(map[string]string)
		}
		for key, value := range modelServing.Labels {
			updated.Labels[key] = value
		}
		if _, err := mc.client.WorkloadV1alpha1().ModelServings(model.Namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to update ModelServing %s: %v", klog.KObj(modelServing), err)
			return err
		}
		klog.V(4).Infof("Updated ModelServing %s for model %s", modelServing.Name, model.Name)
	}

	// Delete old ModelServings that are not the current one
	for _, existingModelServing := range existingModelServings {
		if existingModelServing.Name == modelServing.Name {
			continue
		}
		if err := mc.checkLiveModel(ctx, model); err != nil {
			return err
		}
		child, err := mc.liveChildObject(ctx, model, existingModelServing)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &child.UID, ResourceVersion: &child.ResourceVersion}}
		if err := mc.client.WorkloadV1alpha1().ModelServings(model.Namespace).Delete(ctx, child.Name, options); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		klog.V(4).Infof("Delete ModelServing %s", existingModelServing.Name)
	}
	return nil
}

func checkModelServingOwner(model *workload.ModelBooster, ms *workload.ModelServing) error {
	owner := metav1.GetControllerOfNoCopy(ms)
	if owner == nil || owner.UID != model.UID || owner.Name != model.Name ||
		owner.APIVersion != workload.GroupVersion.String() || owner.Kind != workload.ModelKind.Kind ||
		ms.Spec.ReplicaIdentity.Effective() != workload.ReplicaIdentityIndex {
		return fmt.Errorf("ModelServing %s/%s is not an Index child of ModelBooster %s (%s)", ms.Namespace, ms.Name, model.Name, model.UID)
	}
	return nil
}

func (mc *ModelBoosterController) checkLiveModel(ctx context.Context, model *workload.ModelBooster) error {
	current, err := mc.client.WorkloadV1alpha1().ModelBoosters(model.Namespace).Get(ctx, model.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if current.UID != model.UID || current.Generation != model.Generation || current.DeletionTimestamp != nil {
		return fmt.Errorf("ModelBooster %s/%s changed during reconciliation", model.Namespace, model.Name)
	}
	return nil
}

// A cached label match is only a candidate. Recheck both objects before a
// write and use the live child's resourceVersion to detect later changes.
func (mc *ModelBoosterController) liveChild(ctx context.Context, model *workload.ModelBooster, cached *workload.ModelServing) (*workload.ModelServing, error) {
	if err := mc.checkLiveModel(ctx, model); err != nil {
		return nil, err
	}
	return mc.liveChildObject(ctx, model, cached)
}

func (mc *ModelBoosterController) liveChildObject(ctx context.Context, model *workload.ModelBooster, cached *workload.ModelServing) (*workload.ModelServing, error) {
	child, err := mc.client.WorkloadV1alpha1().ModelServings(model.Namespace).Get(ctx, cached.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if child.UID != cached.UID || child.Labels[utils.OwnerUIDKey] != string(model.UID) || child.DeletionTimestamp != nil {
		return nil, fmt.Errorf("ModelServing %s/%s changed identity or is terminating", model.Namespace, cached.Name)
	}
	return child, checkModelServingOwner(model, child)
}

// A backend count change also changes the converter's revision label. Retain
// that generated Pod-template label for legacy children so safe count reductions
// cannot trigger a template rollout. All actual user template changes remain
// subject to the legacy-child migration check.
func preserveLegacyTemplateRevision(old, desired *workload.ModelServing) {
	for _, plugin := range old.Spec.Plugins {
		if plugin.Name == msplugins.HeadlessServicePluginName {
			return
		}
	}
	preserve := func(previous, next *workload.PodTemplateSpec) {
		if previous == nil || next == nil || next.Metadata == nil {
			return
		}
		delete(next.Metadata.Labels, utils.RevisionLabelKey)
		if previous.Metadata != nil {
			if value, ok := previous.Metadata.Labels[utils.RevisionLabelKey]; ok {
				if next.Metadata.Labels == nil {
					next.Metadata.Labels = make(map[string]string)
				}
				next.Metadata.Labels[utils.RevisionLabelKey] = value
			}
		}
	}
	for i := range desired.Spec.Template.Roles {
		for _, role := range old.Spec.Template.Roles {
			if role.Name == desired.Spec.Template.Roles[i].Name {
				// Older converters persisted unused worker templates. Preserve that
				// historical representation instead of rolling a legacy child just
				// because the current converter omits zero-worker templates.
				if role.WorkerReplicas == 0 && desired.Spec.Template.Roles[i].WorkerReplicas == 0 && desired.Spec.Template.Roles[i].WorkerTemplate == nil {
					desired.Spec.Template.Roles[i].WorkerTemplate = role.WorkerTemplate.DeepCopy()
				}
				preserve(&role.EntryTemplate, &desired.Spec.Template.Roles[i].EntryTemplate)
				preserve(role.WorkerTemplate, desired.Spec.Template.Roles[i].WorkerTemplate)
				break
			}
		}
	}
}

// listModelServingsByLabel list all model serving which label key is "owner" and label value is model uid
func (mc *ModelBoosterController) listModelServingsByLabel(model *workload.ModelBooster) ([]*workload.ModelServing, error) {
	if modelServings, err := mc.modelServingLister.ModelServings(model.Namespace).List(labels.SelectorFromSet(map[string]string{
		utils.OwnerUIDKey: string(model.UID),
	})); err != nil {
		return nil, err
	} else {
		return modelServings, nil
	}
}
