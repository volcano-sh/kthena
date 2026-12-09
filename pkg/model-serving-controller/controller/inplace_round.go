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

	corev1 "k8s.io/api/core/v1"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// inPlaceRound is what the units of one rolling update round share. It memoizes what
// is the same for all of them: whether in-place updates are usable, the templates of
// source revisions, the "only images changed" verdicts, and whether the target revision
// is persisted. It also remembers the Pods the round wrote: their informer copies
// predate the write until the next round, so the round does not act on them again.
// It lives in the context of one manageRollingUpdate call and is used by one goroutine.
type inPlaceRound struct {
	enabled *bool
	sources map[string]*workloadv1alpha1.ModelServing
	// imagesOnly is keyed by source revision and, for a Role unit, the Role name.
	imagesOnly   map[string]bool
	roleEqual    map[string]bool
	written      map[string]bool
	targetStored bool
}

type inPlaceRoundKey struct{}

func withInPlaceRound(ctx context.Context) context.Context {
	return context.WithValue(ctx, inPlaceRoundKey{}, newInPlaceRound())
}

func newInPlaceRound() *inPlaceRound {
	return &inPlaceRound{
		sources:    map[string]*workloadv1alpha1.ModelServing{},
		imagesOnly: map[string]bool{},
		roleEqual:  map[string]bool{},
		written:    map[string]bool{},
	}
}

// ensureRound returns ctx with a round, so everything below it shares one.
func ensureRound(ctx context.Context) context.Context {
	if _, ok := ctx.Value(inPlaceRoundKey{}).(*inPlaceRound); ok {
		return ctx
	}
	return withInPlaceRound(ctx)
}

// roundOf returns the round of ctx, or a throwaway one when ctx carries none.
func roundOf(ctx context.Context) *inPlaceRound {
	if round, ok := ctx.Value(inPlaceRoundKey{}).(*inPlaceRound); ok {
		return round
	}
	return newInPlaceRound()
}

// enabledFor reports whether updateMethod, plugins, and SG budget permit attempting
// an in-place update, evaluated once per round.
func (r *inPlaceRound) enabledFor(c *ModelServingController, ms *workloadv1alpha1.ModelServing) bool {
	if r.enabled == nil {
		enabled := c.inPlaceConfiguredAndBudgeted(ms)
		r.enabled = &enabled
	}
	return *r.enabled
}

func (r *inPlaceRound) isRoleEqual(sourceRevision, roleName string, source, desired *workloadv1alpha1.ModelServing) bool {
	key := sourceRevision + "/" + roleName
	equal, ok := r.roleEqual[key]
	if !ok {
		var err error
		equal, err = utils.EqualRoleRevisions("", "", source, desired, roleName)
		equal = err == nil && equal
		r.roleEqual[key] = equal
	}
	return equal
}

// source returns the template of a source revision, read from history once per round.
func (r *inPlaceRound) source(ctx context.Context, c *ModelServingController, ms *workloadv1alpha1.ModelServing, revision string) (*workloadv1alpha1.ModelServing, error) {
	if source, ok := r.sources[revision]; ok {
		return source, nil
	}
	source, err := c.revisionHistory(ctx, ms).workload(ctx, revision)
	if err != nil {
		return nil, err
	}
	r.sources[revision] = source
	return source, nil
}

// onlyImagesChanged is inPlaceUnit.onlyImagesChanged, evaluated once per source revision.
func (r *inPlaceRound) onlyImagesChanged(unit *inPlaceUnit, sourceRevision string, source, desired *workloadv1alpha1.ModelServing) bool {
	key := sourceRevision + "/" + unit.roleName
	same, ok := r.imagesOnly[key]
	if !ok {
		same = unit.onlyImagesChanged(source, desired)
		r.imagesOnly[key] = same
	}
	return same
}

func (r *inPlaceRound) wrote(pod *corev1.Pod) {
	r.written[inPlacePodKey(pod)] = true
}

func (r *inPlaceRound) hasWrites() bool {
	return len(r.written) > 0
}

func (r *inPlaceRound) wroteAny(pods []*corev1.Pod) bool {
	for _, pod := range pods {
		if r.written[inPlacePodKey(pod)] {
			return true
		}
	}
	return false
}

func inPlacePodKey(pod *corev1.Pod) string {
	return fmt.Sprintf("%s/%s/%s", pod.Namespace, pod.Name, pod.UID)
}
