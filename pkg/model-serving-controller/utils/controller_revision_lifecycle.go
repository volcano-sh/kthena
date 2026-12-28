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

package utils

import (
	"bytes"
	"context"
	"fmt"
	"reflect"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

// RecordModelServingRevision applies the StatefulSet revision lifecycle to
// canonical revision data. Equivalent data reuses its ControllerRevision;
// only its numeric Revision may be advanced. Data is never modified.
//
// The returned collision count must be persisted in ModelServingStatus by the
// caller when it differs from the current value.
func RecordModelServingRevision(
	ctx context.Context,
	client kubernetes.Interface,
	ms *workloadv1alpha1.ModelServing,
	data []byte,
) (*appsv1.ControllerRevision, *int32, error) {
	if ms == nil {
		return nil, nil, fmt.Errorf("model serving is nil")
	}
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("revision data is empty")
	}
	if _, err := decodeRevisionPatch(data); err != nil {
		return nil, nil, fmt.Errorf("invalid revision data: %w", err)
	}

	selector := labels.SelectorFromSet(map[string]string{
		ControllerRevisionLabelKey: ms.Name,
	})
	if err := HashRequest(ctx, false, nil); err != nil {
		return nil, nil, err
	}
	history, err := client.AppsV1().ControllerRevisions(ms.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector.String(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list controller revisions: %w", err)
	}

	items := make([]*appsv1.ControllerRevision, len(history.Items))
	for i := range history.Items {
		items[i] = &history.Items[i]
	}
	latest, equivalent, maxRevision := FindModelServingRevision(ms, data, items)
	if latest != nil && equivalent != nil && latest.Name == equivalent.Name {
		return latest.DeepCopy(), modelServingCollisionCount(ms), nil
	}
	nextRevision := maxRevision + 1

	if equivalent != nil {
		result, err := updateControllerRevision(ctx, client, equivalent, nextRevision)
		if err != nil {
			return nil, nil, err
		}
		return result, modelServingCollisionCount(ms), nil
	}

	collisionCount := modelServingCollisionCount(ms)
	for {
		hash := RevisionDataHash(data, collisionCount)
		name := GenerateControllerRevisionName(ms.Name, hash)
		revision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ms.Namespace,
				Labels: map[string]string{
					ControllerRevisionLabelKey:         ms.Name,
					ControllerRevisionRevisionLabelKey: hash,
				},
				Annotations: map[string]string{
					ControllerRevisionDataVersionAnnotation: ControllerRevisionDataVersionV1,
				},
				OwnerReferences: []metav1.OwnerReference{newModelServingOwnerRef(ms)},
			},
			Revision: nextRevision,
			Data: runtime.RawExtension{
				Raw: append([]byte(nil), data...),
			},
		}
		if err := HashRequest(ctx, true, nil); err != nil {
			return nil, nil, err
		}
		created, err := client.AppsV1().ControllerRevisions(ms.Namespace).Create(ctx, revision, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			if err := HashRequest(ctx, false, nil); err != nil {
				return nil, nil, err
			}
			existing, getErr := client.AppsV1().ControllerRevisions(ms.Namespace).Get(ctx, name, metav1.GetOptions{})
			if getErr != nil {
				return nil, nil, fmt.Errorf("get existing controller revision %s: %w", name, getErr)
			}
			if controlledByModelServing(existing, ms) &&
				existing.DeletionTimestamp == nil &&
				existing.Annotations[ControllerRevisionDataVersionAnnotation] == ControllerRevisionDataVersionV1 &&
				revisionDataEqual(existing.Data.Raw, data) {
				if existing.Revision < nextRevision {
					existing, err = updateControllerRevision(ctx, client, existing, nextRevision)
					if err != nil {
						return nil, nil, err
					}
				}
				return existing, collisionCount, nil
			}
			(*collisionCount)++
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("create controller revision %s: %w", name, err)
		}
		return created, collisionCount, nil
	}
}

// FindModelServingRevision is the read-only half of revision binding. The
// Hash planner uses the same ownership, legacy and equality checks as the
// live writer. An equivalent but older revision still requires a Bind.
func FindModelServingRevision(ms *workloadv1alpha1.ModelServing, data []byte, history []*appsv1.ControllerRevision) (latest, equivalent *appsv1.ControllerRevision, maxRevision int64) {
	for _, revision := range history {
		if !controlledByModelServing(revision, ms) {
			continue
		}
		identity := revision.Labels[ControllerRevisionRevisionLabelKey]
		if identity == "" || revision.Name != GenerateControllerRevisionName(ms.Name, identity) {
			continue
		}
		if revision.Revision > maxRevision {
			maxRevision = revision.Revision
		}
		if revision.DeletionTimestamp != nil {
			continue
		}
		if latest == nil || controllerRevisionLess(latest, revision) {
			latest = revision
		}
		comparison := revision.Data.Raw
		if revision.Annotations[ControllerRevisionDataVersionAnnotation] == "" {
			workload, err := ModelServingForControllerRevision(ms, revision)
			if err != nil {
				continue
			}
			comparison, err = BuildRevisionData(workload)
			if err != nil {
				continue
			}
		} else if revision.Annotations[ControllerRevisionDataVersionAnnotation] != ControllerRevisionDataVersionV1 {
			continue
		}
		if revisionDataEqual(comparison, data) {
			if equivalent == nil || controllerRevisionLess(equivalent, revision) {
				equivalent = revision
			}
		}
	}

	return latest, equivalent, maxRevision
}

// controllerRevisionLess matches the ordering used by Kubernetes controller
// history: numeric revision, creation timestamp, then name.
func controllerRevisionLess(left, right *appsv1.ControllerRevision) bool {
	if left.Revision != right.Revision {
		return left.Revision < right.Revision
	}
	if !left.CreationTimestamp.Equal(&right.CreationTimestamp) {
		return left.CreationTimestamp.Before(&right.CreationTimestamp)
	}
	return left.Name < right.Name
}

func updateControllerRevision(
	ctx context.Context,
	client kubernetes.Interface,
	revision *appsv1.ControllerRevision,
	newRevision int64,
) (*appsv1.ControllerRevision, error) {
	clone := revision.DeepCopy()
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if clone.Revision >= newRevision {
			return nil
		}
		candidate := clone.DeepCopy()
		candidate.Revision = newRevision
		if err := HashRequest(ctx, true, nil); err != nil {
			return err
		}
		updated, err := client.AppsV1().ControllerRevisions(candidate.Namespace).Update(ctx, candidate, metav1.UpdateOptions{})
		if err == nil {
			clone = updated
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		if err := HashRequest(ctx, false, nil); err != nil {
			return err
		}
		current, getErr := client.AppsV1().ControllerRevisions(clone.Namespace).Get(ctx, clone.Name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("refresh controller revision %s after conflict: %w", clone.Name, getErr)
		}
		// A conflict can also be a delete/recreate. Never promote a
		// different history under the earlier comparison's authority.
		if current.UID != revision.UID || current.DeletionTimestamp != nil ||
			!reflect.DeepEqual(metav1.GetControllerOfNoCopy(current), metav1.GetControllerOfNoCopy(revision)) ||
			current.Labels[ControllerRevisionLabelKey] != revision.Labels[ControllerRevisionLabelKey] ||
			current.Labels[ControllerRevisionRevisionLabelKey] != revision.Labels[ControllerRevisionRevisionLabelKey] ||
			current.Annotations[ControllerRevisionDataVersionAnnotation] != revision.Annotations[ControllerRevisionDataVersionAnnotation] ||
			!bytes.Equal(current.Data.Raw, revision.Data.Raw) {
			return fmt.Errorf("controller revision %s changed identity or content after conflict", clone.Name)
		}
		clone = current
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("advance controller revision %s: %w", revision.Name, err)
	}
	return clone, nil
}

func copyInt32(value *int32) *int32 {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func modelServingCollisionCount(ms *workloadv1alpha1.ModelServing) *int32 {
	if ms.Status.CollisionCount != nil {
		return copyInt32(ms.Status.CollisionCount)
	}
	value := int32(0)
	return &value
}
