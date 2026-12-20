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
	"context"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HashValidation separates unsafe specifications from rollout-only limits.
// A zero budget in one Role must not freeze repairs or unrelated Roles.
type HashValidation struct {
	Fatal         error
	RollBudgetErr error
	RoleRollErrs  map[string]error
	Warnings      []string
}

// HashRequestGuard accounts for requests made inside shared helpers. The
// root owns its counters. Only auxiliary deletes pass an object, so the root
// can fence their UID against the read-only plan before issuing a DELETE.
type HashRequestGuard struct {
	Allow   func(write bool, deleting metav1.Object) bool
	Deleted func(metav1.Object, error)
}
type guardKey struct{}

var ErrHashBatchFull = errors.New("Hash request budget exhausted")

func WithHashRequestGuard(ctx context.Context, guard HashRequestGuard) context.Context {
	return context.WithValue(ctx, guardKey{}, guard)
}

// HashRequest checks each actual API attempt, including conflict retries.
// Other callers (notably Index) have no guard and keep their behavior.
func HashRequest(ctx context.Context, write bool, deleting metav1.Object) error {
	guard, _ := ctx.Value(guardKey{}).(HashRequestGuard)
	if guard.Allow != nil && !guard.Allow(write, deleting) {
		return ErrHashBatchFull
	}
	return nil
}

// DeleteHashAuxiliary reports the server response to the root. A failed
// precondition is not an outstanding cleanup, while a timeout needs readback.
func DeleteHashAuxiliary(ctx context.Context, obj metav1.Object, send func() error) error {
	if err := HashRequest(ctx, true, obj); err != nil {
		return err
	}
	err := send()
	if guard, ok := ctx.Value(guardKey{}).(HashRequestGuard); ok && guard.Deleted != nil {
		guard.Deleted(obj, err)
	}
	return err
}
