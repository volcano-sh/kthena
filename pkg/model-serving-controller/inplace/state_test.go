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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
)

func podWithState(t *testing.T, state *State, ready bool, status corev1.ContainerStatus) *corev1.Pod {
	t.Helper()
	status.Name = "main"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{status},
		},
	}
	if ready {
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	if state != nil {
		raw, err := json.Marshal(state)
		require.NoError(t, err)
		pod.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey] = string(raw)
		// The live spec carries the image the update asked for.
		pod.Spec.Containers = []corev1.Container{{Name: "main", Image: state.Patched["main"].Image}}
	}
	return pod
}

const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestStatePredicates(t *testing.T) {
	// "main" was patched to v2 while running container c1 with image id1, after one earlier update restart.
	started := &State{
		Revision: "v2",
		Patched:  map[string]PatchedContainer{"main": {Image: "registry/app:v2", PrevContainerID: "c1", PrevImageID: "id1"}},
		Expected: map[string]int32{"main": 2},
	}
	done := &State{Revision: "v2", Expected: map[string]int32{"main": 2}, Done: true}
	old := corev1.ContainerStatus{RestartCount: 1, ContainerID: "c1", Image: "registry/app:v1", ImageID: "id1"}
	updated := corev1.ContainerStatus{RestartCount: 2, ContainerID: "c2", Image: "registry/app:v2", ImageID: "id2"}

	tests := []struct {
		name                  string
		state                 *State
		ready                 bool
		status                corev1.ContainerStatus
		wantInProgress        bool
		wantFinished          bool
		wantUpdating          bool
		wantUnexpectedRestart bool
	}{
		{name: "no state, no restarts"},
		{name: "no state, crash loop", status: corev1.ContainerStatus{RestartCount: 1}, wantUnexpectedRestart: true},
		{name: "started, stale ready before kubelet notices", state: started, ready: true, status: old, wantInProgress: true, wantUpdating: true},
		{name: "started, restarted but not ready", state: started, status: updated, wantInProgress: true, wantUpdating: true},
		{name: "started, restarted and ready", state: started, ready: true, status: updated, wantInProgress: true, wantFinished: true},
		{
			name: "started, old image crashed and restarted", state: started, ready: true, wantInProgress: true, wantUpdating: true,
			status: corev1.ContainerStatus{RestartCount: 2, ContainerID: "c2", Image: "registry/app:v1", ImageID: "id1"},
		},
		{
			name: "started, extra crash on the target image is not finished", state: started, ready: true, wantInProgress: true, wantUpdating: true, wantUnexpectedRestart: true,
			status: corev1.ContainerStatus{RestartCount: 3, ContainerID: "c3", Image: "registry/app:v2", ImageID: "id2"},
		},
		{
			name: "started, runtime reports normalized name", state: started, ready: true, wantInProgress: true, wantFinished: true,
			status: corev1.ContainerStatus{RestartCount: 2, ContainerID: "c2", Image: "registry/app:v2", ImageID: "id2"},
		},
		{
			name: "started, runtime reports a digest instead of the name", state: started, ready: true, wantInProgress: true, wantFinished: true,
			status: corev1.ContainerStatus{RestartCount: 2, ContainerID: "c2", Image: "sha256:abcd", ImageID: "id2"},
		},
		{
			name: "started, crashed again after the update restart", state: started, status: corev1.ContainerStatus{RestartCount: 3, ContainerID: "c3", Image: "registry/app:v2", ImageID: "id2"},
			wantInProgress: true, wantUpdating: true, wantUnexpectedRestart: true,
		},
		{
			name: "first start after fixing a bad image has no restart", wantInProgress: true, wantFinished: true, ready: true,
			state:  &State{Revision: "v2", Patched: map[string]PatchedContainer{"main": {Image: "app:v2"}}, Expected: map[string]int32{"main": 1}},
			status: corev1.ContainerStatus{ContainerID: "c1", Image: "docker.io/library/app:v2", ImageID: "id2"},
		},
		{
			name: "patched before first start, old image started meanwhile", ready: true, wantInProgress: true, wantUpdating: true,
			state:  &State{Revision: "v2", Patched: map[string]PatchedContainer{"main": {Image: "app:v2"}}, Expected: map[string]int32{"main": 1}},
			status: corev1.ContainerStatus{ContainerID: "c1", Image: "sha256:old", ImageID: "id1"},
		},
		{
			name: "digest-pinned target matches a tagless runtime report", ready: true, wantInProgress: true, wantFinished: true,
			state:  &State{Revision: "v2", Patched: map[string]PatchedContainer{"main": {Image: "app:v2@sha256:" + digest, PrevContainerID: "c1", PrevImageID: "id1"}}, Expected: map[string]int32{"main": 2}},
			status: corev1.ContainerStatus{RestartCount: 2, ContainerID: "c2", Image: "docker.io/library/app@sha256:" + digest, ImageID: "id2"},
		},
		{name: "done, only the expected restarts", state: done, ready: true, status: updated},
		{name: "done, crashed afterwards", state: done, ready: true, status: corev1.ContainerStatus{RestartCount: 3}, wantUnexpectedRestart: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := podWithState(t, tt.state, tt.ready, tt.status)
			assert.Equal(t, tt.wantInProgress, InProgress(pod))
			assert.Equal(t, tt.wantFinished, IsFinished(pod))
			assert.Equal(t, tt.wantUpdating, IsUpdating(pod))
			assert.Equal(t, tt.wantUnexpectedRestart, HasUnexpectedRestart(pod))
		})
	}
}

func TestImagesUpdatedWaitsForKubeletToObserveTheSpec(t *testing.T) {
	state := &State{
		Revision: "v2",
		Patched:  map[string]PatchedContainer{"main": {Image: "registry/app:v2", PrevContainerID: "c1", PrevImageID: "id1"}},
		Expected: map[string]int32{"main": 1},
	}
	updated := corev1.ContainerStatus{RestartCount: 1, ContainerID: "c2", Image: "registry/app:v2", ImageID: "id2"}
	tests := []struct {
		name               string
		generation         int64
		observedGeneration int64
		want               bool
	}{
		{name: "kubelet observed the patched spec", generation: 2, observedGeneration: 2, want: true},
		{name: "kubelet has not observed the patched spec", generation: 2, observedGeneration: 1},
		// A later spec change (for example an image edit) must be observed too.
		{name: "kubelet lags behind a later spec change", generation: 3, observedGeneration: 2},
		// Pods patched by an earlier release on a cluster without generation tracking.
		{name: "cluster without generation tracking", want: true},
		// The API server sets metadata.generation since Kubernetes 1.33, also where kubelet
		// does not report status.observedGeneration. New updates fall back to recreation there,
		// but one an earlier release started must still finish.
		{name: "update an earlier release started where kubelet does not report observedGeneration", generation: 2, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := podWithState(t, state, true, updated)
			pod.Generation, pod.Status.ObservedGeneration = tt.generation, tt.observedGeneration
			assert.Equal(t, tt.want, GetState(pod).ImagesUpdated(pod))
			// Another actor may change the spec at any time (a resize, a toleration). A lagging
			// observedGeneration only delays completion; it must not turn the expected update
			// restart into a crash, which would send the Pod to recovery.
			assert.False(t, GetState(pod).HasUnexpectedRestart(pod))
		})
	}
}

func TestTracksGeneration(t *testing.T) {
	tests := []struct {
		name               string
		generation         int64
		observedGeneration int64
		want               bool
	}{
		{name: "API server and kubelet track generation", generation: 1, observedGeneration: 1, want: true},
		{name: "kubelet does not report observedGeneration", generation: 1},
		{name: "API server does not set generation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Generation: tt.generation}, Status: corev1.PodStatus{ObservedGeneration: tt.observedGeneration}}
			assert.Equal(t, tt.want, TracksGeneration(pod))
		})
	}
}

func TestUpdateImagesKeepsExpectedRestartsAcrossUpdates(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p", UID: "uid", ResourceVersion: "7"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "a", Image: "a:v2"}, {Name: "b", Image: "b:v1"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "a", RestartCount: 1, ContainerID: "a1", ImageID: "ia2"},
			{Name: "b", ContainerID: "b0", ImageID: "ib1"},
		}},
	}
	pod.Annotations = map[string]string{workloadv1alpha1.InPlaceUpdateStateAnnotationKey: `{"revision":"v2","startedAt":null,"expected":{"a":1},"done":true}`}
	client := kubefake.NewSimpleClientset(pod)

	started, err := UpdateImages(context.Background(), client, pod, map[string]string{"a": "a:v2", "b": "b:v2"}, "v3", time.Now())
	require.NoError(t, err)
	require.True(t, started)

	got, err := client.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
	require.NoError(t, err)
	state := GetState(got)
	require.NotNil(t, state)
	assert.Equal(t, map[string]int32{"a": 1, "b": 1}, state.Expected, "an earlier update restart stays expected")
	assert.Equal(t, map[string]PatchedContainer{"b": {Image: "b:v2", PrevContainerID: "b0", PrevImageID: "ib1"}}, state.Patched)
	assert.Equal(t, "b:v2", got.Spec.Containers[1].Image)
}

func TestUpdateImagesNeverRedirectsAnUnfinishedUpdate(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p", UID: "uid", ResourceVersion: "7"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}},
		Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "main", ContainerID: "c1", ImageID: "id1"}}},
	}
	client := kubefake.NewSimpleClientset(pod)
	_, err := UpdateImages(context.Background(), client, pod, map[string]string{"main": "app:v2"}, "v2", time.Now())
	require.NoError(t, err)
	pod, err = client.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
	require.NoError(t, err)

	tests := []struct {
		name        string
		image       string
		revision    string
		wantStarted bool
		wantErr     bool
	}{
		{name: "same revision is a no-op", image: "app:v2", revision: "v2"},
		{name: "another revision is refused", image: "app:v3", revision: "v3", wantErr: true},
		{name: "a revert is refused", image: "app:v1", revision: "v1", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started, err := UpdateImages(context.Background(), client, pod, map[string]string{"main": tt.image}, tt.revision, time.Now())
			assert.Equal(t, tt.wantErr, err != nil)
			assert.Equal(t, tt.wantStarted, started)
			got, err := client.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, "app:v2", got.Spec.Containers[0].Image)
			assert.Equal(t, "v2", GetState(got).Revision)
		})
	}
}

func TestHasUnexpectedRestartInitContainer(t *testing.T) {
	pod := podWithState(t, nil, true, corev1.ContainerStatus{})
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", RestartCount: 1}}
	assert.True(t, HasUnexpectedRestart(pod))

	pod.Status.Phase = corev1.PodSucceeded
	assert.False(t, HasUnexpectedRestart(pod))
}

func TestTemplateImages(t *testing.T) {
	template := func(image string) workloadv1alpha1.PodTemplateSpec {
		return workloadv1alpha1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: image}}}}
	}
	worker := template("worker:v2")
	ms := &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{Template: workloadv1alpha1.ServingGroup{
		Roles: []workloadv1alpha1.Role{{Name: "r", EntryTemplate: template("entry:v2"), WorkerTemplate: &worker}},
	}}}

	tests := []struct {
		name   string
		labels map[string]string
		want   map[string]string
	}{
		{name: "entry pod", labels: map[string]string{workloadv1alpha1.RoleLabelKey: "r", workloadv1alpha1.EntryLabelKey: "true"}, want: map[string]string{"main": "entry:v2"}},
		{name: "worker pod", labels: map[string]string{workloadv1alpha1.RoleLabelKey: "r"}, want: map[string]string{"main": "worker:v2"}},
		{name: "unknown role", labels: map[string]string{workloadv1alpha1.RoleLabelKey: "gone"}, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: tt.labels}}
			assert.Equal(t, tt.want, TemplateImages(ms, pod))
		})
	}
}

func TestGetStateReadsAnnotationsOfEarlierReleases(t *testing.T) {
	annotate := func(raw string) *corev1.Pod {
		pod := podWithState(t, nil, true, corev1.ContainerStatus{RestartCount: 1, ContainerID: "c2", Image: "app:v2", ImageID: "id2"})
		pod.Annotations[workloadv1alpha1.InPlaceUpdateStateAnnotationKey] = raw
		pod.Spec.Containers = []corev1.Container{{Name: "main", Image: "app:v2"}}
		return pod
	}
	tests := []struct {
		name           string
		raw            string
		wantState      bool
		wantInProgress bool
		wantFinished   bool
		wantUnexpected bool
	}{
		{
			name:      "v1.1.0 finished update keeps its expected restart and ignores revert fields",
			raw:       `{"revision":"v2","startedAt":null,"expected":{"main":1},"done":true,"revertUntil":"2026-01-01T00:00:00Z","revertBaseline":{"main":0}}`,
			wantState: true,
		},
		{
			name:           "v1.1.0 unfinished update that already restarted finishes",
			raw:            `{"revision":"v2","startedAt":null,"patched":{"main":{"image":"app:v2","prevImage":"app:v1","prevContainerID":"c1","prevImageID":"id1"}},"expected":{"main":1}}`,
			wantState:      true,
			wantInProgress: true, wantFinished: true,
		},
		{
			name:           "v1.1.0 unfinished update whose container has not restarted keeps waiting",
			raw:            `{"revision":"v2","startedAt":null,"patched":{"main":{"image":"app:v2","prevContainerID":"c2","prevImageID":"id2"}},"expected":{"main":2}}`,
			wantState:      true,
			wantInProgress: true,
		},
		{
			// This format was never released; without a revision it carries no usable state.
			name:           "unreleased versioned format is no state",
			raw:            `{"version":1,"phase":"Done","targetRevision":"v2"}`,
			wantUnexpected: true,
		},
		{name: "malformed annotation is no state", raw: `{`, wantUnexpected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := annotate(tt.raw)
			assert.Equal(t, tt.wantState, GetState(pod) != nil)
			assert.Equal(t, tt.wantInProgress, InProgress(pod))
			assert.Equal(t, tt.wantFinished, IsFinished(pod))
			assert.Equal(t, tt.wantUnexpected, HasUnexpectedRestart(pod))
		})
	}
}

func TestCompleteUpdateDropsUnusedRestartAllowance(t *testing.T) {
	tests := []struct {
		name         string
		restartCount int32
		want         int32
	}{
		{name: "first start needed no restart", restartCount: 0, want: 0},
		{name: "the update restart was used", restartCount: 1, want: 1},
		{name: "extra crash is not absorbed", restartCount: 3, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &State{Revision: "v2", Patched: map[string]PatchedContainer{"main": {Image: "app:v2"}}, Expected: map[string]int32{"main": 1}}
			pod := podWithState(t, state, true, corev1.ContainerStatus{RestartCount: tt.restartCount, ContainerID: "c1"})
			pod.Namespace, pod.Name = "ns", "p"
			client := kubefake.NewSimpleClientset(pod)

			require.NoError(t, CompleteUpdate(context.Background(), client, pod, "v2", ""))

			got, err := client.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
			require.NoError(t, err)
			done := GetState(got)
			require.NotNil(t, done)
			assert.True(t, done.Done)
			assert.Equal(t, tt.want, done.Expected["main"])
		})
	}
}

func TestUpdateImagesBaselinesEarlierRestarts(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p", UID: "uid", ResourceVersion: "1"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}, {Name: "side", Image: "side:v1"}}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "main", RestartCount: 1, ContainerID: "c1", ImageID: "id1"},
				{Name: "side", ContainerID: "s1"},
			},
		},
	}
	client := kubefake.NewSimpleClientset(pod)

	_, err := UpdateImages(context.Background(), client, pod, map[string]string{"main": "app:v2", "side": "side:v1"}, "v2", time.Now())
	require.NoError(t, err)
	got, err := client.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
	require.NoError(t, err)
	state := GetState(got)
	require.NotNil(t, state)
	assert.Equal(t, map[string]int32{"main": 2}, state.Expected, "earlier restart plus the update restart")

	// kubelet restarts main for the update, which is not a crash.
	got.Status = pod.Status
	kubeletRestart := &got.Status.ContainerStatuses[0]
	kubeletRestart.RestartCount, kubeletRestart.ContainerID, kubeletRestart.Image, kubeletRestart.ImageID = 2, "c2", "app:v2", "id2"
	assert.False(t, HasUnexpectedRestart(got))
	assert.True(t, IsFinished(got))
}

func TestFinishedRequiresLiveSpecToKeepTargetImage(t *testing.T) {
	state := &State{
		Revision: "v2",
		Patched:  map[string]PatchedContainer{"main": {Image: "registry/app:v2", PrevContainerID: "c1", PrevImageID: "id1"}},
		Expected: map[string]int32{"main": 1},
	}
	// A new container with a changed image ID would pass the runtime checks on its own.
	status := corev1.ContainerStatus{RestartCount: 1, ContainerID: "c2", Image: "registry/app:v3", ImageID: "id3"}
	tests := []struct {
		name       string
		containers []corev1.Container
		want       bool
	}{
		{name: "spec still asks for the target image", containers: []corev1.Container{{Name: "main", Image: "registry/app:v2"}}, want: true},
		{name: "spec was edited to another image", containers: []corev1.Container{{Name: "main", Image: "registry/app:v3"}}},
		{name: "container is gone from the spec", containers: []corev1.Container{{Name: "other", Image: "registry/app:v2"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := podWithState(t, state, true, status)
			pod.Spec.Containers = tt.containers
			assert.Equal(t, tt.want, IsFinished(pod))
		})
	}
}

func TestMissingContainers(t *testing.T) {
	ms := &workloadv1alpha1.ModelServing{Spec: workloadv1alpha1.ModelServingSpec{Template: workloadv1alpha1.ServingGroup{
		Roles: []workloadv1alpha1.Role{{Name: "prefill", EntryTemplate: workloadv1alpha1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "a", Image: "i:2"}, {Name: "b", Image: "j:2"}}},
		}}},
	}}}
	pod := func(names ...string) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
			workloadv1alpha1.RoleLabelKey: "prefill", workloadv1alpha1.EntryLabelKey: "true",
		}}}
		for _, name := range names {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: name})
		}
		return p
	}
	tests := []struct {
		name string
		pod  *corev1.Pod
		want []string
	}{
		{name: "all containers exist", pod: pod("a", "b")},
		{name: "extra injected container is fine", pod: pod("a", "b", "sidecar")},
		{name: "renamed container", pod: pod("a", "renamed"), want: []string{"b"}},
		{name: "all missing", pod: pod("x"), want: []string{"a", "b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, MissingContainers(ms, tt.pod))
		})
	}
}

func TestChangedImages(t *testing.T) {
	pod := func(images map[string]string) *corev1.Pod {
		p := podWithState(t, nil, true, corev1.ContainerStatus{})
		p.Spec.Containers = nil
		for _, name := range []string{"main", "sidecar"} {
			if image, ok := images[name]; ok {
				p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: name, Image: image})
			}
		}
		return p
	}
	target := map[string]string{"main": "app:v2", "sidecar": "side:v1"}
	source := map[string]string{"main": "app:v1", "sidecar": "side:v1"}

	tests := []struct {
		name       string
		pod        *corev1.Pod
		target     map[string]string
		source     map[string]string
		wantImages map[string]string
		wantDrift  []string
	}{
		{name: "changed container on the source image", pod: pod(source), target: target, source: source, wantImages: map[string]string{"main": "app:v2"}},
		{name: "unchanged container rewritten by a webhook is kept", pod: pod(map[string]string{"main": "app:v1", "sidecar": "side:injected"}), target: target, source: source, wantImages: map[string]string{"main": "app:v2"}},
		{name: "changed container rewritten by a webhook is drift", pod: pod(map[string]string{"main": "app:injected", "sidecar": "side:v1"}), target: target, source: source, wantImages: map[string]string{}, wantDrift: []string{"main"}},
		{
			name: "container already at the target without an update of ours is drift", target: target, source: source,
			pod:        pod(map[string]string{"main": "app:v2", "sidecar": "side:v1"}),
			wantImages: map[string]string{}, wantDrift: []string{"main"},
		},
		{name: "no source template is drift", pod: pod(source), target: target, wantImages: map[string]string{}, wantDrift: []string{"main"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			images, drift := ChangedImages(tt.pod, tt.target, tt.source)
			assert.Equal(t, tt.wantImages, images)
			assert.Equal(t, tt.wantDrift, drift)
		})
	}
}

func TestImagesUpdatedIgnoresCrashes(t *testing.T) {
	state := &State{
		Revision: "v2",
		Patched:  map[string]PatchedContainer{"main": {Image: "registry/app:v2", PrevContainerID: "c1", PrevImageID: "id1"}},
		Expected: map[string]int32{"main": 2},
	}
	pod := podWithState(t, state, true, corev1.ContainerStatus{RestartCount: 3, ContainerID: "c3", Image: "registry/app:v2", ImageID: "id2"})
	assert.True(t, state.ImagesUpdated(pod))
	assert.False(t, IsFinished(pod))
}
