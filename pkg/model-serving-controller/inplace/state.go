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

package inplace

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

// State is the in-place update record kept in the Pod's inplace-update-state
// annotation. It is written in the same PATCH as the new images, so a restarted
// controller can resume an unfinished update and tell the expected container
// restart from a crash.
type State struct {
	// Revision is the ModelServing revision the Pod is updated to.
	Revision string `json:"revision"`
	// StartedAt is when the images were patched. progressDeadlineSeconds counts from it.
	StartedAt metav1.Time `json:"startedAt"`
	// Patched holds, per container whose image the update changes, the target image
	// and the container instance that ran before the patch. It is nil once Done.
	Patched map[string]PatchedContainer `json:"patched,omitempty"`
	// Expected is the restart count of each container caused by in-place updates. It
	// accumulates over updates; a restart beyond it is a crash.
	Expected map[string]int32 `json:"expected,omitempty"`
	// Done is set together with the revision label flip.
	Done bool `json:"done,omitempty"`
}

// PatchedContainer identifies the container instance an image patch replaces.
type PatchedContainer struct {
	// Image is the target image.
	Image string `json:"image"`
	// PrevContainerID and PrevImageID describe the instance that ran before the
	// patch. They are empty when the container had not started yet.
	PrevContainerID string `json:"prevContainerID,omitempty"`
	PrevImageID     string `json:"prevImageID,omitempty"`
}

// GetState returns the in-place update state of pod, or nil when it has none.
// Fields that earlier releases recorded for in-place retargets are ignored.
func GetState(pod *corev1.Pod) *State {
	raw, ok := pod.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey]
	if !ok {
		return nil
	}
	state := &State{}
	if err := json.Unmarshal([]byte(raw), state); err != nil || state.Revision == "" {
		return nil
	}
	return state
}

// InProgress reports whether pod has an in-place update whose revision label has not flipped yet.
func InProgress(pod *corev1.Pod) bool {
	return GetState(pod).InProgress()
}

// IsFinished reports whether the in-place update of pod finished and can be completed.
func IsFinished(pod *corev1.Pod) bool {
	return GetState(pod).Finished(pod)
}

// IsUpdating reports whether pod is being updated in place and has not finished yet.
func IsUpdating(pod *corev1.Pod) bool {
	return GetState(pod).Updating(pod)
}

// HasUnexpectedRestart reports a container restart that no in-place update caused.
func HasUnexpectedRestart(pod *corev1.Pod) bool {
	return GetState(pod).HasUnexpectedRestart(pod)
}

// StartedAnotherUpdate reports whether after, a later copy of before, is being
// updated in place by an update that before did not have, for example one started
// after the update of before finished.
func StartedAnotherUpdate(before, after *corev1.Pod) bool {
	earlier, current := GetState(before), GetState(after)
	if !current.InProgress() {
		return false
	}
	return !earlier.InProgress() || earlier.Revision != current.Revision || !earlier.StartedAt.Equal(&current.StartedAt)
}

// TracksGeneration reports whether the cluster reports which Pod spec kubelet has
// observed: the API server sets metadata.generation (Kubernetes 1.33+) and kubelet
// sets status.observedGeneration (PodObservedGenerationTracking, on by default since
// 1.34). In-place updates need both to know that kubelet received new images. The
// API server creates every Pod without status.observedGeneration, so the answer is
// only meaningful once AcknowledgedByKubelet.
func TracksGeneration(pod *corev1.Pod) bool {
	return pod.Generation > 0 && pod.Status.ObservedGeneration > 0
}

// AcknowledgedByKubelet reports whether kubelet has reported status for the Pod. It
// sets status.startTime in the same status update that first reports
// status.observedGeneration.
func AcknowledgedByKubelet(pod *corev1.Pod) bool {
	return pod.Status.StartTime != nil
}

// The methods below are safe on a nil State, which stands for a Pod without
// in-place update state.

// InProgress reports whether the update was started and its revision label has not flipped yet.
func (s *State) InProgress() bool {
	return s != nil && !s.Done
}

// Finished reports ImagesUpdated without a crash on top of the expected restart: a
// crash must go through recovery first.
func (s *State) Finished(pod *corev1.Pod) bool {
	return s.ImagesUpdated(pod) && !s.HasUnexpectedRestart(pod)
}

// ImagesUpdated reports whether kubelet observed the latest spec, every patched
// container runs its target image in a new container instance, and the Pod is
// Ready. It ignores crashes, so recoveryPolicy None, which never restarts a crashed
// Pod, can finish an update whose containers recovered by themselves.
//
// Kubelet reports a generation as observed before it restarts the containers, so
// the generation only proves that the new images reached kubelet, and the
// container instance check proves that kubelet acted on them. Together they reject
// a stale Ready condition and a crash of the old container. A Pod that reports no
// observed generation was patched by an earlier release on a cluster without
// generation tracking, where new updates fall back to recreation; its update
// finishes on the container instance check alone, as it would have before.
func (s *State) ImagesUpdated(pod *corev1.Pod) bool {
	observed := pod.Status.ObservedGeneration
	if !s.InProgress() || (observed > 0 && observed < pod.Generation) || !utils.IsPodRunningAndReady(pod) {
		return false
	}
	for name, patched := range s.Patched {
		// The live spec must still ask for the target image: a Pod edited meanwhile
		// could otherwise pass the runtime checks below while running another image.
		if !specRequests(pod, name, patched.Image) {
			return false
		}
		if status := containerStatus(pod, name); status == nil || !runsNewImage(status, patched) {
			return false
		}
	}
	return true
}

// runsNewImage reports whether the container instance in status replaced the one
// that ran before the patch and runs the target image. The image ID is the
// fallback for runtimes that report a digest or another tag instead of the image
// name of the spec. Without a previous ID (the container never started) it proves nothing.
func runsNewImage(status *corev1.ContainerStatus, patched PatchedContainer) bool {
	if status.ContainerID == "" || status.ContainerID == patched.PrevContainerID {
		return false
	}
	if sameImage(status.Image, patched.Image) {
		return true
	}
	return status.ImageID != "" && patched.PrevImageID != "" && status.ImageID != patched.PrevImageID
}

// Updating reports an update that has started and not finished.
func (s *State) Updating(pod *corev1.Pod) bool {
	return s.InProgress() && !s.Finished(pod)
}

// HasUnexpectedRestart replaces a plain "container restarted" check. The restarts
// counted in Expected are caused by in-place updates and must not trigger recovery;
// any restart beyond them is a crash, also while an update is in progress.
func (s *State) HasUnexpectedRestart(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning && pod.Status.Phase != corev1.PodPending {
		return false
	}
	for _, status := range pod.Status.InitContainerStatuses {
		// kubelet is still retrying while the Pod is Pending, and a clean exit
		// keeps its restarts for good. Neither means it is down now.
		terminatedOK := status.State.Terminated != nil && status.State.Terminated.ExitCode == 0
		if pod.Status.Phase == corev1.PodPending || terminatedOK {
			continue
		}
		if status.RestartCount > 0 {
			return true
		}
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.RestartCount > s.expectedRestarts(status.Name) {
			return true
		}
	}
	return false
}

func (s *State) expectedRestarts(name string) int32 {
	if s == nil {
		return 0
	}
	return s.Expected[name]
}

// TemplateImages returns the images the Pod's containers should run in ms.
func TemplateImages(ms *workloadv1alpha1.ModelServing, pod *corev1.Pod) map[string]string {
	role := findRole(ms, pod.Labels[workloadv1alpha1.RoleLabelKey])
	if role == nil {
		return nil
	}
	template := &role.EntryTemplate
	if pod.Labels[workloadv1alpha1.EntryLabelKey] != utils.Entry && role.WorkerTemplate != nil {
		template = role.WorkerTemplate
	}
	images := make(map[string]string, len(template.Spec.Containers))
	for _, container := range template.Spec.Containers {
		images[container.Name] = container.Image
	}
	return images
}

// ChangedImages returns the target images of the containers that still run the
// image of their source template, which an update has to patch. A container whose
// live image matches neither template was rewritten after creation, for example by
// a webhook. It is left alone when the template does not change it, and reported as
// drift otherwise, because overwriting it would be a guess.
func ChangedImages(pod *corev1.Pod, target, source map[string]string) (images map[string]string, drift []string) {
	images = map[string]string{}
	for _, container := range pod.Spec.Containers {
		want, ok := target[container.Name]
		if !ok {
			continue
		}
		src, known := source[container.Name]
		switch {
		case container.Image == want:
			// Already at the target without an update of ours: the runtime may still run the
			// old image and nothing would verify the switch, so it is not trusted.
			if known && src != want {
				drift = append(drift, container.Name)
			}
		case known && container.Image == src:
			images[container.Name] = want
		case known && src == want:
		default:
			drift = append(drift, container.Name)
		}
	}
	sort.Strings(drift)
	return images, drift
}

func specRequests(pod *corev1.Pod, name, image string) bool {
	for _, container := range pod.Spec.Containers {
		if container.Name == name {
			return container.Image == image
		}
	}
	return false
}

// MissingContainers returns the containers of the target template that the live Pod
// does not have, for example after admission renamed them. Such a Pod cannot be patched.
func MissingContainers(ms *workloadv1alpha1.ModelServing, pod *corev1.Pod) []string {
	var missing []string
	for name := range TemplateImages(ms, pod) {
		found := false
		for _, container := range pod.Spec.Containers {
			if container.Name == name {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return missing
}

func containerStatus(pod *corev1.Pod, name string) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == name {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

// sameImage compares image references after normalization, because the runtime
// reports "docker.io/library/nginx:latest" for a spec that says "nginx". A bare
// digest reported by a runtime also matches a digest-pinned spec image with the
// same digest.
func sameImage(a, b string) bool {
	if normalizeImage(a) == normalizeImage(b) {
		return true
	}
	if strings.HasPrefix(a, "sha256:") && imageDigest(b) == a {
		return true
	}
	return strings.HasPrefix(b, "sha256:") && imageDigest(a) == b
}

// imageDigest extracts a digest from either a bare "sha256:..." or a digested
// reference "repo@sha256:...", or returns "" for tagged/unparsed names.
func imageDigest(image string) string {
	if strings.HasPrefix(image, "sha256:") {
		return image
	}
	if named, err := reference.ParseNormalizedNamed(image); err == nil {
		if digested, ok := named.(reference.Digested); ok {
			return digested.Digest().String()
		}
	}
	return ""
}

func normalizeImage(image string) string {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return image
	}
	if digested, ok := named.(reference.Digested); ok {
		// The digest identifies the image; a tag next to it is informational.
		return named.Name() + "@" + digested.Digest().String()
	}
	return reference.TagNameOnly(named).String()
}

// UpdateImages patches the images of pod and records the update state in the same
// request. It returns false without a request when pod is already being updated to
// revision. An unfinished update to another revision is never redirected: its
// expected restarts and container instances would no longer be verifiable. The
// resourceVersion precondition makes a concurrent second start conflict.
func UpdateImages(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod, images map[string]string, revision string, now time.Time) (bool, error) {
	prior := GetState(pod)
	if prior.InProgress() {
		if prior.Revision == revision {
			return false, nil
		}
		return false, fmt.Errorf("pod %s/%s is still being updated in place to revision %s", pod.Namespace, pod.Name, prior.Revision)
	}
	state := State{Revision: revision, StartedAt: metav1.NewTime(now), Patched: map[string]PatchedContainer{}, Expected: map[string]int32{}}
	if prior != nil {
		maps.Copy(state.Expected, prior.Expected)
	}
	var containers []map[string]string
	for _, container := range pod.Spec.Containers {
		image, ok := images[container.Name]
		if !ok || image == container.Image {
			continue
		}
		patched := PatchedContainer{Image: image}
		if status := containerStatus(pod, container.Name); status != nil {
			patched.PrevContainerID, patched.PrevImageID = status.ContainerID, status.ImageID
			// Restarts before the patch stay behind the baseline; only the update restart is added.
			state.Expected[container.Name] = max(state.Expected[container.Name], status.RestartCount)
		}
		state.Expected[container.Name]++
		state.Patched[container.Name] = patched
		containers = append(containers, map[string]string{"name": container.Name, "image": image})
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return false, err
	}
	patch := map[string]interface{}{
		"metadata": preconditionedMetadata(pod, map[string]interface{}{
			"annotations": map[string]string{workloadv1alpha1.InPlaceUpdateStateAnnotationKey: string(raw)},
		}),
	}
	if len(containers) > 0 {
		patch["spec"] = map[string]interface{}{"containers": containers}
	}
	return true, applyPatch(ctx, client, pod, patch)
}

// CompleteUpdate flips the revision label of pod (and its Role template hash when
// roleHash is set) and marks the update done. Run it only once every Pod of the
// update unit has finished, so a unit never carries mixed revisions.
func CompleteUpdate(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod, revision, roleHash string) error {
	state := GetState(pod)
	if state == nil {
		state = &State{Revision: revision, StartedAt: metav1.Now()}
	}
	state.Done = true
	// Drop restart allowances the update did not use, for example for a container
	// that had not started before the patch, so a later crash cannot hide behind them.
	for name := range state.Patched {
		if status := containerStatus(pod, name); status != nil && status.RestartCount < state.Expected[name] {
			state.Expected[name] = status.RestartCount
		}
	}
	state.Patched = nil
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	podLabels := map[string]string{workloadv1alpha1.RevisionLabelKey: revision}
	if roleHash != "" {
		podLabels[workloadv1alpha1.RoleTemplateHashLabelKey] = roleHash
	}
	return applyPatch(ctx, client, pod, map[string]interface{}{
		"metadata": preconditionedMetadata(pod, map[string]interface{}{
			"labels":      podLabels,
			"annotations": map[string]string{workloadv1alpha1.InPlaceUpdateStateAnnotationKey: string(raw)},
		}),
	})
}

// preconditionedMetadata pins the patch to the observed Pod instance. A conflict
// is retried with fresh state, and a Pod recreated under the same name is never
// marked done by a decision made about its predecessor.
func preconditionedMetadata(pod *corev1.Pod, metadata map[string]interface{}) map[string]interface{} {
	if pod.ResourceVersion != "" {
		metadata["resourceVersion"] = pod.ResourceVersion
	}
	if pod.UID != "" {
		metadata["uid"] = pod.UID
	}
	return metadata
}

func applyPatch(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod, patch map[string]interface{}) error {
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	if _, err := client.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.StrategicMergePatchType, data, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patch pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return nil
}
