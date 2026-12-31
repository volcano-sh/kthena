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
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	api "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/bootstrap"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/inplace"
	"github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
)

func TestHashUnitTable(t *testing.T) {
	signals := []unitSignals{{invalid: true}, {retiring: true}, {partial: true}, {changing: true}, {booked: true}, {lost: true}, {tail: true}, {absent: true}, {incomplete: true}, {down: true}, {ready: true}, {}}
	normal := []hashUnitState{unitGuard, unitDrain, unitMarked, unitPatch, unitReserve, unitLost, unitCleanup, unitGone, unitBuild, unitUnready, unitReady, unitGuard}
	for state := unitScan; state <= unitGone; state++ {
		for i, s := range signals {
			want := normal[i]
			switch state {
			case unitGone:
				want = unitGone
			case unitDrain, unitCleanup, unitSealGuard:
				want = unitSealGuard
				if s.retiring && state != unitCleanup {
					want = unitDrain
				}
				if s.absent {
					want = unitGone
				}
				if s.tail {
					want = unitCleanup
				}
			case unitReserve:
				if s.changing {
					want = unitGuard
				}
			case unitGuard, unitScan:
			default:
				if s.booked {
					want = unitGuard
				}
			}
			require.Equal(t, want, projectUnitState(state, s), "state=%d input=%d", state, i)
		}
	}
	require.Equal(t, unitLost, projectUnitState(unitScan, unitSignals{lost: true, tail: true, absent: true}))
	require.Equal(t, unitPatch, projectUnitState(unitLost, unitSignals{changing: true, lost: true, absent: true}))
	require.Equal(t, unitMarked, projectUnitState(unitReady, unitSignals{partial: true, changing: true, lost: true}))
}

func TestHashEpochHandoff(t *testing.T) {
	ms := hashTestMS("d")
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "old"}}
	late := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "new"}}
	id := groupScope("g")
	r := hashRound{ms: ms, state: &hashState{members: map[types.UID]hashMember{"old": {}, "new": {}}}}
	r.commitSeal(id, map[types.UID]string{"old": hashMarker(ms, old, "group")})
	u := hashUnit{pods: []*corev1.Pod{old, late}}
	r.projectUnit(id, "group", &u, unitSignals{ready: true})
	require.Equal(t, unitSealGuard, u.state)
	require.False(t, u.ready)
	require.Empty(t, r.state.sealed[late.UID])
	epoch := u.epoch
	delete(r.state.members, "old")
	r.state.retiringEpochs[id].cleanupInFlight = true
	r.reconcileRetiringEpochs()
	require.Contains(t, r.state.retiringEpochs, id)
	r.state.retiringEpochs[id].cleanupInFlight = false
	r.reconcileRetiringEpochs()
	require.NotContains(t, r.state.retiringEpochs, id)
	next := hashUnit{pods: []*corev1.Pod{late}}
	r.projectUnit(id, "group", &next, unitSignals{ready: true})
	require.Equal(t, unitReady, next.state)
	require.Greater(t, next.epoch, epoch)
	// Role-only marks cannot be combined into a parent seal after takeover.
	r.state.sealed[late.UID] = hashMarker(ms, late, "role")
	r.projectUnit(id, "group", &next, unitSignals{down: true})
	require.Equal(t, unitUnready, next.state)
	require.Empty(t, r.state.retiringEpochs)
}

func TestHashPatchPriority(t *testing.T) {
	for mask := range 1 << 10 {
		b := func(n int) bool { return mask&(1<<n) != 0 }
		c := hashPatchContext{inFlight: b(0), ready: b(1), clearOrParentExit: b(2), bDesired: b(3), gateA: b(4), gateB: b(5), faultDue: b(6), recoveryEnabled: b(7), unpatchedOrig: b(8), deadlineExpired: b(9)}
		// Last assignment wins. In particular disabled fault recovery must
		// not disable safe removal of an obsolete destination.
		want := patchPending
		if b(9) {
			want = patchOverdue
		}
		if b(8) {
			want = patchPatchNext
		}
		if b(6) && b(7) {
			want = patchFault
		}
		if !b(3) {
			want = patchHoldObsolete
			if b(4) || b(5) {
				want = patchExitObsolete
			}
		}
		if b(2) {
			want = patchExitObsolete
		}
		if b(1) {
			want = patchFinish
		}
		if b(0) {
			want = patchInspect
		}
		require.Equal(t, want, evaluatePatch(c), "mask=%010b", mask)
	}
}

func TestHashParentFates(t *testing.T) {
	for _, tc := range []struct {
		u, s   int
		fate   hashFate
		create bool
	}{
		{1, 0, fateDispensable, false}, {1, 1, fateDispensable, true}, {0, 1, fateRetained, true},
	} {
		g := &hashGroup{hashUnit: hashUnit{id: "old", version: hashStable, state: unitBuild}}
		r := &hashRound{groups: []*hashGroup{g}, pool: hashPool{n: 1, target: "B", stable: "A", unavailable: tc.u, surge: tc.s}}
		r.pool.add(&g.hashUnit)
		require.Equal(t, tc.fate, r.classifyFates()["old"])
		require.Equal(t, tc.create, r.pool.next(false).create == "B")
		require.Equal(t, 1, r.pool.active)
		g.reserved = true
		require.Equal(t, fateRetained, r.classifyFates()["old"])
	}
}

func TestHashBatchAndFairness(t *testing.T) {
	r := &hashRound{state: &hashState{}, ms: hashTestMS("d"), ModelServingController: &ModelServingController{}}
	for i := range 32 {
		r.offer(hashCandidate{op: resumeExit, class: rootResume, parent: &hashGroup{hashUnit: hashUnit{id: fmt.Sprint(i)}}})
	}
	r.offer(hashCandidate{op: createReplica, class: rootScale, parent: &hashGroup{hashUnit: hashUnit{id: "other"}}})
	require.Equal(t, rootResume, r.chooseRootClass())
	plan, err := r.admitBatch(rootResume)
	require.NoError(t, err)
	require.Len(t, plan, 16)
	require.True(t, r.truncated)
	require.Equal(t, "0", plan[0].groupID())
	r.state.batchSequence++
	rotated, err := r.admitBatch(rootResume)
	require.NoError(t, err)
	require.Equal(t, "1", rotated[0].groupID())
	require.Equal(t, "16", rotated[15].groupID())
	require.NoError(t, r.executeBatch(rootResume, nil))
	require.Equal(t, rootNone, r.state.lastClass)
	r.state.lastClass = rootResume
	require.Equal(t, rootScale, r.chooseRootClass())
	r.candidates[0].urgent = true
	require.Equal(t, rootResume, r.chooseRootClass())
	r.offer(hashCandidate{class: rootBind, op: bindRevision})
	require.Equal(t, rootBind, r.chooseRootClass())
}

func allowHashTest(*api.ModelServing) utils.HashValidation {
	return utils.HashValidation{}
}

func hashTestMS(roles ...string) *api.ModelServing {
	ms := &api.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "sample", Namespace: "default", UID: "owner", Generation: 1}}
	ms.Spec.ReplicaIdentity = api.ReplicaIdentityHash
	ms.Spec.Replicas = ptr.To[int32](1)
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.ServingGroupRollingUpdate}
	ms.Spec.SchedulerName = corev1.DefaultSchedulerName
	for _, name := range roles {
		ms.Spec.Template.Roles = append(ms.Spec.Template.Roles, api.Role{Name: name, Replicas: ptr.To[int32](1),
			EntryTemplate: api.PodTemplateSpec{Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways, Containers: []corev1.Container{{Name: "model", Image: "a"}}}}})
	}
	return ms
}

func TestHashReverseClosure(t *testing.T) {
	a := hashTestMS("f", "d", "e", "independent")
	a.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{
		MaxSkew: ptr.To(intstr.FromString("10%")), Dependencies: []api.RoleRolloutDependency{
			{Role: "f", DependsOn: []string{"d"}}, {Role: "d", DependsOn: []string{"e"}},
		},
	}}
	b := a.DeepCopy()
	for _, i := range []int{0, 2} {
		b.Spec.Template.Roles[i].EntryTemplate.Spec.Containers[0].Image = "b"
	}
	b.Status.CurrentRevision = "A"
	for _, test := range []struct {
		name    string
		caller  string
		source  bool
		protect bool
	}{
		{"older caller through unchanged D", "A", false, true},
		{"caller on B has a complete path", "B", false, false},
		{"pending switch protects source", "B", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := hashRound{ms: b, target: "B", roleMode: true, roles: &roleRolloutPolicy{enabled: true}, state: &hashState{},
				workloads: map[string]*api.ModelServing{"A": a, "B": b}, comparisons: map[[3]string]bool{}}
			g := &hashGroup{name: "g", pools: map[string]*hashPool{}}
			for _, name := range []string{"f", "d", "e", "independent"} {
				g.pools[name] = &hashPool{n: 1, target: "B", stable: "A"}
			}
			add := func(name, rev string) *hashReplica {
				x := &hashReplica{hashUnit: hashUnit{id: name + rev, ready: true}, role: name, revision: rev}
				if rev == "A" {
					x.version = hashStable
				}
				g.instances = append(g.instances, x)
				g.pools[name].add(&x.hashUnit)
				return x
			}
			f := add("f", test.caller)
			if test.source {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "source", UID: "uid", Namespace: b.Namespace, Labels: map[string]string{api.RevisionLabelKey: "A"}}}
				client := kubefake.NewSimpleClientset(pod)
				_, err := inplace.StartScoped(t.Context(), client, pod, nil, "B", time.Now(), false)
				require.NoError(t, err)
				pod, err = client.CoreV1().Pods(b.Namespace).Get(t.Context(), pod.Name, metav1.GetOptions{})
				require.NoError(t, err)
				f.pods = []*corev1.Pod{pod}
			}
			add("d", "B")
			old := add("e", "A")
			add("e", "B")
			require.NoError(t, r.checkReverseClosureInHPrime(g))
			require.Equal(t, test.protect, old.protected)
			require.True(t, g.dependencies.root("f"))
			require.False(t, g.dependencies.root("d"))
		})
	}
}

func TestHashDormantCallerDoesNotLinkServingComponents(t *testing.T) {
	ms := hashTestMS("f", "d", "e")
	ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](0)
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{
		Dependencies: []api.RoleRolloutDependency{{Role: "f", DependsOn: []string{"d", "e"}}},
	}}
	g := &hashGroup{pools: map[string]*hashPool{}}
	for _, name := range []string{"d", "e"} {
		p := &hashPool{n: 1, target: "B"}
		p.add(&hashUnit{id: name, ready: name == "d"})
		g.pools[name] = p
	}
	r := hashRound{groups: []*hashGroup{g}, target: "B", ms: ms}
	status := api.ModelServingStatus{CurrentRevision: "A"}
	r.promoteComponents(&status)
	require.Equal(t, map[string]string{"d": "B"}, status.RoleCurrentRevisions)
}

func TestHashZeroRoleWaitsForTerminatingCaller(t *testing.T) {
	ms := hashTestMS("f", "d", "other")
	ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](0)
	ms.Spec.Template.Roles[1].Replicas = ptr.To[int32](0)
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{
		Dependencies: []api.RoleRolloutDependency{{Role: "f", DependsOn: []string{"d"}}},
	}}
	for _, caller := range []bool{true, false} {
		p := &hashPool{target: "A"}
		d := &hashReplica{role: "d", revision: "A", hashUnit: hashUnit{ready: true}}
		p.add(&d.hashUnit)
		g := &hashGroup{pools: map[string]*hashPool{"d": p}, instances: []*hashReplica{d}}
		if caller {
			g.instances = append(g.instances, &hashReplica{role: "f", revision: "A", hashUnit: hashUnit{leaving: true}})
		}
		r := hashRound{target: "A", ms: ms, state: &hashState{}, roles: &roleRolloutPolicy{enabled: true}}
		require.NoError(t, r.checkReverseClosureInHPrime(g))
		require.Equal(t, caller, d.protected)
		require.Equal(t, !caller, p.next(false).retire != nil)
	}
}

func TestHashRecoveryGraceRestartsAfterDisabledInterval(t *testing.T) {
	ms := hashTestMS("d")
	ms.Spec.RecoveryPolicy = api.RoleRecreate
	ms.Spec.Template.RestartGracePeriodSeconds = ptr.To[int64](20)
	r := hashRound{ms: ms, state: &hashState{failures: map[types.UID]time.Time{}}, now: time.Unix(100, 0)}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "same"}, Status: corev1.PodStatus{Phase: corev1.PodFailed}}
	require.False(t, r.failed(p))
	ms.Spec.RecoveryPolicy = api.NoneRestartPolicy
	r.now = r.now.Add(5 * time.Second)
	setPodReady(p, true)
	require.False(t, r.failed(p))
	require.Empty(t, r.state.failures)
	ms.Spec.RecoveryPolicy = api.RoleRecreate
	r.now = r.now.Add(time.Minute)
	p.Status.Phase = corev1.PodFailed
	require.False(t, r.failed(p))
	require.Equal(t, r.now, r.state.failures[p.UID])
	r.now = r.now.Add(20 * time.Second)
	require.True(t, r.failed(p))
}

func TestHashComponentPromotion(t *testing.T) {
	ms := hashTestMS("f", "d", "other")
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{Dependencies: []api.RoleRolloutDependency{{Role: "f", DependsOn: []string{"d"}}}}}
	g := &hashGroup{pools: map[string]*hashPool{}}
	for _, name := range []string{"f", "d", "other"} {
		p := &hashPool{n: 1, target: "B"}
		p.add(&hashUnit{id: name, ready: name != "f"})
		g.pools[name] = p
		g.instances = append(g.instances, &hashReplica{role: name, hashUnit: hashUnit{id: name}})
	}
	r := hashRound{groups: []*hashGroup{g}, target: "B", ms: ms}
	status := api.ModelServingStatus{CurrentRevision: "A"}
	g.auxMissing = true
	r.promoteComponents(&status)
	require.Empty(t, status.RoleCurrentRevisions)
	g.auxMissing = false
	r.promoteComponents(&status)
	require.Equal(t, map[string]string{"other": "B"}, status.RoleCurrentRevisions)
	g.pools["f"].ready = 1
	g.serviceMissing = map[string]bool{"d": true}
	r.promoteComponents(&status)
	require.Equal(t, map[string]string{"other": "B"}, status.RoleCurrentRevisions)
	g.serviceMissing = nil
	r.promoteComponents(&status)
	require.Equal(t, map[string]string{"other": "B", "f": "B", "d": "B"}, status.RoleCurrentRevisions)
}

func TestHashPartialMarkAndSameName(t *testing.T) {
	ms := hashTestMS("d")
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "old", Namespace: "default", Name: "p", ResourceVersion: "1"}}
	sibling := old.DeepCopy()
	sibling.Name = "s"
	sibling.UID = "sibling"
	marker := hashMarker(ms, old, "role")
	old.Annotations = map[string]string{api.HashDeletionAnnotationKey: marker}
	kube := kubefake.NewSimpleClientset(old, sibling)
	r := hashRound{ctx: t.Context(), ms: ms, state: &hashState{sealed: map[types.UID]string{old.UID: marker}},
		ModelServingController: &ModelServingController{kubeClientSet: kube}}
	unit := hashUnit{pods: []*corev1.Pod{old, sibling}}
	r.projectUnit(roleScope("g", "r"), "role", &unit, unitSignals{lost: true})
	require.Equal(t, unitMarked, unit.state)
	require.NoError(t, r.finishExit(old))
	require.Len(t, kube.Actions(), 1)
	deleted := kube.Actions()[0].(clienttesting.DeleteAction)
	require.Equal(t, old.Name, deleted.GetName())
	require.Equal(t, old.UID, *deleted.GetDeleteOptions().Preconditions.UID)
	require.Equal(t, "1", *deleted.GetDeleteOptions().Preconditions.ResourceVersion)
	replacement := old.DeepCopy()
	replacement.UID = "new"
	replacement.Annotations = nil
	require.NoError(t, r.finishExit(replacement))
	require.NoError(t, r.finishExit(sibling))
	require.Len(t, kube.Actions(), 1)
}

func TestHashReceiptDoubtAndConflict(t *testing.T) {
	ms := hashTestMS("d")
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "old", Name: "pod", Namespace: "default"}}
	s := &hashState{anchors: map[string]string{}}
	r := hashRound{ctx: t.Context(), ms: ms, state: s, now: time.Now(), ModelServingController: &ModelServingController{}}
	kube := kubefake.NewSimpleClientset(p)
	r.kubeClientSet = kube
	fail := apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, p.Name, errors.New("collision"))
	kube.PrependReactor("patch", "pods", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, fail })
	u := &hashUnit{id: "g", pods: []*corev1.Pod{p}}
	require.Error(t, r.retire(hashCandidate{unit: u}))
	require.Empty(t, s.inFlight)
	require.Empty(t, s.sealed)
	kube.PrependReactor("patch", "pods", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, context.DeadlineExceeded })
	require.ErrorIs(t, r.retire(hashCandidate{unit: u}), context.DeadlineExceeded)
	require.Equal(t, writeDoubt, s.inFlight[p.Name].state)
	require.Empty(t, s.sealed)
	wait, err := r.observedReceipts([]*corev1.Pod{p}, false)
	require.NoError(t, err)
	require.True(t, wait)
	p.Annotations = map[string]string{api.HashDeletionAnnotationKey: hashMarker(ms, p, "group")}
	wait, err = r.observedReceipts([]*corev1.Pod{p}, false)
	require.NoError(t, err)
	require.False(t, wait)
	require.Empty(t, s.inFlight)
	require.Contains(t, s.sealed, p.UID)
}

func TestHashSteadyReadBudget(t *testing.T) {
	ms := hashTestMS("decode")
	ms.Spec.Replicas = ptr.To[int32](2)
	ms.Spec.Template.Roles[0].Replicas = ptr.To[int32](3)
	kube := kubefake.NewSimpleClientset()
	client := kthenafake.NewSimpleClientset(ms)
	seq := 0
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		seq++
		pod := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
		pod.UID = types.UID(fmt.Sprint(seq))
		setPodReady(pod, true)
		return false, nil, nil
	})
	c, err := NewModelServingController(kube, client, nil, apiextfake.NewSimpleClientset(), WithHashProtection(true, allowHashTest))
	require.NoError(t, err)
	t.Cleanup(c.workqueue.ShutDown)
	for range 12 {
		require.NoError(t, c.reconcileHash(t.Context(), ms))
	}
	require.Equal(t, 6, seq)
	pods, err := kube.CoreV1().Pods(ms.Namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	revisions, err := kube.AppsV1().ControllerRevisions(ms.Namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, revisions.Items, 1)
	for i := range pods.Items {
		require.NoError(t, c.podsInformer.GetIndexer().Add(&pods.Items[i]))
	}
	// Run the real revision informer so HasSynced is an actual cache fence.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go c.revisionsInformer.RunWithContext(ctx)
	require.Eventually(t, c.revisionsInformer.HasSynced, 5*time.Second, time.Millisecond)
	c.initialSync.Store(true)
	c.hashStates.Delete(ms.UID)
	for range 3 {
		kube.ClearActions()
		client.ClearActions()
		require.NoError(t, c.reconcileHash(t.Context(), ms))
		require.Empty(t, kube.Actions())
		require.Len(t, client.Actions(), 1)
		require.True(t, client.Actions()[0].Matches("get", "modelservings"))
	}
	state, _ := c.hashStates.Load(ms.UID)
	require.True(t, state.(*hashState).nextWakeup.IsZero())
}

func TestHashScaleAndRollSequences(t *testing.T) {
	for _, tc := range []struct {
		n, p, s  int
		versions string
		released bool
		want     string
	}{
		{2, 1, 1, "abb", false, "wait"}, {2, 1, 0, "abb", false, "retire"}, {2, 0, 1, "abb", true, "retire"},
		{2, 2, 1, "abb", true, "retire"}, {2, 1, 1, "ABB", false, "retire"}, {3, 0, 2, "aabb", false, "create"},
		{3, 0, 2, "aabbb", false, "wait"}, {3, 0, 2, "aaBBB", false, "retire"},
	} {
		p := hashPool{n: tc.n, partition: tc.p, surge: tc.s, stable: "A", target: "B", released: tc.released}
		for i, v := range tc.versions {
			u := &hashUnit{id: fmt.Sprint(i), version: hashTarget, ready: v == 'A' || v == 'B'}
			if v == 'A' || v == 'a' {
				u.version = hashStable
			}
			p.add(u)
		}
		for range 2 {
			got := "wait"
			action := p.next(false)
			if action.create != "" {
				got = "create"
			} else if action.retire != nil {
				got = "retire"
			}
			require.Equal(t, tc.want, got, "%+v", tc)
			slices.Reverse(p.units)
		}
	}
}

func TestHashPatchIndependentExitCredit(t *testing.T) {
	for _, tc := range []struct {
		partition  int
		u          int
		otherReady bool
		want       bool
	}{
		{1, 2, false, false}, // another I cannot serve the retained quota
		{0, 0, false, false},
		{0, 1, false, false},
		{0, 2, false, true},
		{0, 1, true, true},
		{1, 1, true, true},
	} {
		p := hashPool{n: 2, partition: tc.partition, unavailable: tc.u, stable: "A", target: "B"}
		u := &hashUnit{id: "first", version: hashStable, state: unitPatch, updating: true}
		p.add(u)
		p.add(&hashUnit{id: "second", version: hashStable, updating: !tc.otherReady, ready: tc.otherReady})
		before := p.clone()
		require.Equal(t, tc.want, p.independentExit(u), "%+v", tc)
		require.Equal(t, before, p)
		require.True(t, u.updating)
		require.Empty(t, p.directVictims(), "the private credit must not be lent")
		u.reserved = true
		require.False(t, p.independentExit(u))
	}
}

func TestHashRequestAndActionLimits(t *testing.T) {
	r := hashRound{ctx: t.Context(), state: &hashState{}, now: time.Now()}
	for range hashMaxReads {
		require.True(t, r.guardRequest(false, nil))
	}
	require.False(t, r.guardRequest(false, nil))
	require.True(t, r.truncated)
	r.truncated = false
	for i := range hashMaxWrites {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint(i)}}
		require.True(t, r.beginPodWrite(p, writeCreate, "B"))
		require.NoError(t, r.endPodWrite(p, nil))
	}
	require.False(t, r.beginPodWrite(&corev1.Pod{}, writeCreate, "B"))
	require.Len(t, r.state.inFlight, 64)
	require.Equal(t, 32, r.reads)
	require.True(t, r.truncated)
}

func TestHashAcceptedDeleteAndMissingWatch(t *testing.T) {
	now := time.Now()
	ms := hashTestMS("d")
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: ms.Namespace, UID: "old",
		DeletionTimestamp: &metav1.Time{Time: now}, Labels: map[string]string{api.ModelServingNameLabelKey: ms.Name}}}
	kube := kubefake.NewSimpleClientset()
	c, err := NewModelServingController(kube, kthenafake.NewSimpleClientset(ms), nil, apiextfake.NewSimpleClientset())
	require.NoError(t, err)
	t.Cleanup(c.workqueue.ShutDown)
	require.NoError(t, c.podsInformer.GetIndexer().Add(p))
	c.initialSync.Store(true)
	r := hashRound{ctx: t.Context(), ModelServingController: c, ms: ms, state: &hashState{}, now: now}
	require.True(t, r.beginPodWrite(p, writeDelete, ""))
	require.NoError(t, r.endPodWrite(p, nil))
	kube.ClearActions()
	items, err := r.observePods()
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Len(t, r.state.inFlight, 1, "202 is not deletion")
	require.Empty(t, kube.Actions())
	r.now = now.Add(hashWatchFallback)
	items, err = r.observePods()
	require.NoError(t, err)
	require.Empty(t, items)
	require.Empty(t, r.state.inFlight)
	require.Len(t, kube.Actions(), 1)
	require.True(t, kube.Actions()[0].Matches("list", "pods"))
	intermediate := p.DeepCopy()
	intermediate.ResourceVersion = "2"
	require.NoError(t, c.podsInformer.GetIndexer().Update(intermediate))
	items, err = r.observePods()
	require.NoError(t, err)
	require.Empty(t, items, "a delayed intermediate watch must not revive the terminated UID")
	require.NoError(t, c.podsInformer.GetIndexer().Delete(intermediate))
	items, err = r.observePods()
	require.NoError(t, err)
	require.Empty(t, items)
	require.Empty(t, r.state.stalePods)
}

func TestHashCleanupEpochReadback(t *testing.T) {
	now := time.Now()
	ms := hashTestMS("d")
	key := roleScope("g", "r")
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: ms.Namespace, UID: "svc"}}
	r := hashRound{ctx: t.Context(), ModelServingController: &ModelServingController{kubeClientSet: kubefake.NewSimpleClientset(s)},
		state: &hashState{}, ms: ms, now: now, aux: hashAuxiliary{allowed: map[types.UID]string{s.UID: key}}}
	r.recordCleanup(s, apierrors.NewConflict(schema.GroupResource{Resource: "services"}, s.Name, errors.New("new reference")))
	require.Empty(t, r.state.retiringEpochs)
	r.recordCleanup(s, context.DeadlineExceeded)
	require.Len(t, r.state.cleaning, 1)
	services := map[string]*corev1.Service{s.Name: s}
	require.NoError(t, r.checkCleanup(services, nil))
	require.Contains(t, r.state.retiringEpochs, key)
	r.now = now.Add(time.Second)
	require.NoError(t, r.checkCleanup(services, nil))
	require.Empty(t, r.state.retiringEpochs)
	require.Empty(t, r.state.cleaning)
	require.True(t, r.truncated)
	r.truncated = false
	r.recordCleanup(s, nil)
	late := hashUnit{pods: []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{UID: "late"}}}}
	r.projectUnit(key, "role", &late, unitSignals{ready: true})
	require.Equal(t, unitSealGuard, late.state)
	require.NoError(t, r.checkCleanup(nil, nil))
	require.True(t, r.truncated)
	next := hashUnit{pods: late.pods}
	r.projectUnit(key, "role", &next, unitSignals{ready: true})
	require.Equal(t, unitReady, next.state)
	require.Greater(t, next.epoch, late.epoch)
}

func TestHashProgressAtExactPartition(t *testing.T) {
	p := hashPool{n: 2, partition: 1, stable: "A", target: "B", distinct: true}
	a, b := &hashUnit{version: hashStable}, &hashUnit{version: hashTarget, ready: true}
	p.add(a)
	p.add(b)
	require.True(t, p.exact())
	require.False(t, p.updatingStatus())
	a.ready, b.ready = true, false
	require.True(t, p.updatingStatus())
}

func TestHashDependencyOrderedDrain(t *testing.T) {
	ms := hashTestMS("f", "d", "e")
	ms.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{
		Dependencies: []api.RoleRolloutDependency{{Role: "f", DependsOn: []string{"d"}}, {Role: "d", DependsOn: []string{"e"}}},
	}}
	g := &hashGroup{hashUnit: hashUnit{id: "g", leaving: true}}
	r := hashRound{ctx: t.Context(), ModelServingController: &ModelServingController{}, ms: ms, state: &hashState{sealed: map[types.UID]string{}}, groups: []*hashGroup{g}}
	for _, role := range []string{"e", "d", "f"} {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(role), Labels: map[string]string{api.RoleLabelKey: role}}}
		marker := hashMarker(ms, p, "group")
		r.state.sealed[p.UID] = marker
		p.Annotations = map[string]string{api.HashDeletionAnnotationKey: marker}
		g.pods = append(g.pods, p)
	}
	for i := 2; i >= 0; i-- {
		r.candidates = nil
		require.NoError(t, r.collectCandidates())
		require.Len(t, r.candidates, 1)
		require.Same(t, g.pods[i], r.candidates[0].pod)
		r.candidates = nil
		g.pods[i].DeletionTimestamp = &metav1.Time{Time: time.Now()}
		require.NoError(t, r.collectCandidates())
		require.Empty(t, r.candidates, "a terminating caller still protects the path")
		g.pods = g.pods[:i]
	}
}

func TestHashInternalRoleMayStartBeforeLeaf(t *testing.T) {
	a := hashTestMS("f", "d", "e")
	b := a.DeepCopy()
	b.Status.CurrentRevision = "A"
	b.Spec.RolloutStrategy = &api.RolloutStrategy{Type: api.RoleRollingUpdate, RoleCoordination: &api.RoleCoordination{
		MaxSkew:      ptr.To(intstr.FromString("100%")),
		Dependencies: []api.RoleRolloutDependency{{Role: "f", DependsOn: []string{"d"}}, {Role: "d", DependsOn: []string{"e"}}},
	}}
	g := &hashGroup{name: "group", pools: map[string]*hashPool{}}
	for i := range b.Spec.Template.Roles {
		role := &b.Spec.Template.Roles[i]
		role.EntryTemplate.Spec.Containers[0].Image = "b"
		p := &hashPool{n: 2, target: "B", stable: "A", unavailable: 1}
		g.pools[role.Name] = p
		for j := range 2 {
			x := &hashReplica{hashUnit: hashUnit{id: role.Name + fmt.Sprint(j), ready: true, version: hashStable, state: unitReady}, role: role.Name, revision: "A"}
			if role.Name == "d" && j == 0 {
				x.revision = "B"
				x.version = hashTarget
			}
			p.add(&x.hashUnit)
			g.instances = append(g.instances, x)
		}
	}
	r := hashRound{ms: b, target: "B", roleMode: true, state: &hashState{}, roles: &roleRolloutPolicy{enabled: true},
		workloads: map[string]*api.ModelServing{"A": a, "B": b}, comparisons: map[[3]string]bool{}}
	for range 2 {
		require.NoError(t, r.coordinate(g))
		require.Nil(t, g.pools["d"].next(false).retire, "F-A needs the last D-A")
		require.False(t, g.pools["f"].limits.allowTargetStart, "E-B has not started")
		require.NotNil(t, g.pools["e"].next(false).retire, "D-B must not lock both E-A")
		slices.Reverse(g.instances)
	}
}

func TestHashCreateConflictRefreshesStaleCache(t *testing.T) {
	ms := hashTestMS("d")
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "late", UID: "winner", Namespace: ms.Namespace, ResourceVersion: "4", Labels: map[string]string{api.ModelServingNameLabelKey: ms.Name}}}
	c, kube, _ := newHashExecutionTest(t, ms)
	_, err := kube.CoreV1().Pods(ms.Namespace).Create(t.Context(), p, metav1.CreateOptions{})
	require.NoError(t, err)
	c.initialSync.Store(true)
	r := hashRound{ctx: t.Context(), ModelServingController: c, ms: ms, state: &hashState{}, now: time.Now()}
	require.True(t, r.beginPodWrite(p, writeCreate, "b"))
	require.Error(t, r.endPodWrite(p, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, p.Name)))
	require.Empty(t, r.state.inFlight, "an explicit rejection has no open permit")
	for range 2 {
		items, err := r.observePods()
		require.NoError(t, err)
		require.Len(t, items, 1, "inspect late winner even if its Add event was lost")
	}
}

func TestHashBootstrapCountsInPlaceDestination(t *testing.T) {
	a := hashTestMS("d")
	a.Spec.Replicas = ptr.To[int32](3)
	a.Spec.BootstrapAccelerateStrategy = &api.BootstrapAccelerateStrategy{InitialSeedReplicas: ptr.To(intstr.FromInt32(1))}
	b := a.DeepCopy()
	b.Spec.Template.Roles[0].EntryTemplate.Spec.Containers[0].Image = "b"
	oldPool, nextPool := bootstrap.PoolFor(a, "d"), bootstrap.PoolFor(b, "d")
	require.NotEqual(t, oldPool, nextPool)
	for _, group := range []bool{false, true} {
		x := &hashReplica{role: "d", revision: "B"}
		x.pods = []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{api.RoleTemplateHashLabelKey: oldPool.TemplateHash}}}}
		g := &hashGroup{instances: []*hashReplica{x}}
		g.updating, x.updating = group, !group
		r := &hashRound{ms: b, groups: []*hashGroup{g}, workloads: map[string]*api.ModelServing{"B": b}}
		admit, err := r.seedAdmitter()
		require.NoError(t, err)
		require.False(t, admit.AdmitPools([]bootstrap.PoolKey{oldPool}))
		require.False(t, admit.AdmitPools([]bootstrap.PoolKey{nextPool}), "destination already has a cold seed, group=%t", group)
		g.updating, x.updating, x.ready = false, false, true
		x.pods[0].Labels[api.RoleTemplateHashLabelKey] = nextPool.TemplateHash
		admit, err = r.seedAdmitter()
		require.NoError(t, err)
		require.True(t, admit.AdmitPools([]bootstrap.PoolKey{nextPool}))
	}
}

func TestHashTerminatingRepresentativeHandoff(t *testing.T) {
	ms := hashTestMS("d")
	first := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "first", DeletionTimestamp: ptr.To(metav1.Now()), Labels: map[string]string{api.ScaleRepresentativeLabelKey: string(ms.UID)}}}
	next := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "next"}}
	g := &hashGroup{instances: []*hashReplica{{role: "d", ranks: map[int]*corev1.Pod{0: first}}, {role: "d", ranks: map[int]*corev1.Pod{0: next}}}}
	g.pods = []*corev1.Pod{first, next}
	r := &hashRound{ms: ms}
	p, value := r.representative(g)
	require.Same(t, first, p)
	require.Nil(t, value)
	delete(first.Labels, api.ScaleRepresentativeLabelKey)
	p, value = r.representative(g)
	require.Same(t, next, p)
	require.Equal(t, string(ms.UID), value)
}

func TestHashPartitionReleaseDuringLeaderHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, reason, key, target string
		gap                       int64
		endpoint                  int
		release                   bool
	}{
		{"cleared", "WaitingForReady", "groups", "B", 1, 0, true},
		{"raised", "WaitingForReady", "groups", "B", 1, 2, true},
		{"other pool", "WaitingForReady", "old-group/decode", "B", 1, 0, false},
		{"stale", "WaitingForReady", "groups", "B", 2, 0, false},
		{"changed history", "WaitingForReady", "groups", "C", 1, 0, false},
		{"surge", "RollingUpdate", "groups", "B", 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := hashTestMS("d")
			ms.Generation = 3 + tc.gap
			ms.Spec.Replicas = ptr.To[int32](2)
			ms.Status = api.ModelServingStatus{ObservedGeneration: 3, CurrentRevision: "A", UpdateRevision: "B", Replicas: 3, CurrentReplicas: 1, UpdatedReplicas: 2,
				Conditions: []metav1.Condition{{Type: string(api.ModelServingUpdateInProgress), Status: metav1.ConditionTrue, ObservedGeneration: 3, Reason: tc.reason,
					Message: "Ready groups 0/2, updated groups 2. waiting for enough Ready capacity to shrink " + tc.key + " from 3 to 2"}}}
			r := &hashRound{ms: ms, state: &hashState{}, target: tc.target, pool: hashPool{n: 2, stable: "A", target: tc.target, partition: tc.endpoint, distinct: true, surge: 1}}
			for i, v := range []hashVersion{hashStable, hashTarget, hashTarget} {
				r.pool.add(&hashUnit{id: fmt.Sprint(i), version: v})
			}
			r.trackPartitions()
			require.Equal(t, tc.release, r.pool.released)
			require.Equal(t, tc.release, r.pool.next(false).retire != nil)
		})
	}
}

func TestHashBootstrapCountsVirtualRepair(t *testing.T) {
	ms := hashTestMS("d", "f")
	ms.Spec.Replicas = ptr.To[int32](2)
	ms.Spec.RecoveryPolicy = api.NoneRestartPolicy
	ms.Spec.BootstrapAccelerateStrategy = &api.BootstrapAccelerateStrategy{InitialSeedReplicas: ptr.To(intstr.FromInt32(1))}
	x := &hashReplica{role: "d", revision: "A", hashUnit: hashUnit{id: "x", state: unitLost}}
	g := &hashGroup{instances: []*hashReplica{x}, pools: map[string]*hashPool{"d": {n: 1, active: 1, target: "A"}}}
	r := &hashRound{ms: ms, groups: []*hashGroup{g}, workloads: map[string]*api.ModelServing{"A": ms}}
	admitter, err := r.seedAdmitter()
	require.NoError(t, err)
	require.False(t, admitter.AdmitGroup(ms), "the missing instance already consumes its group's seed")
}

type hashQueueClock struct {
	*clocktesting.FakeClock
	timers chan time.Duration
}

func (c *hashQueueClock) NewTimer(d time.Duration) clock.Timer {
	timer := c.FakeClock.NewTimer(d)
	c.timers <- d
	return timer
}

func TestHashRateLimitCannotConsumeReservationExpiry(t *testing.T) {
	now := time.Now()
	fake := &hashQueueClock{FakeClock: clocktesting.NewFakeClock(now), timers: make(chan time.Duration, 8)}
	q := workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[any](), workqueue.TypedRateLimitingQueueConfig[any]{Clock: fake})
	t.Cleanup(q.ShutDown)
	ms := hashTestMS("d")
	key := ms.Namespace + "/" + ms.Name
	r := hashRound{ms: ms, now: now, state: &hashState{}, ModelServingController: &ModelServingController{workqueue: q}}
	expiry := now.Add(time.Minute)
	r.wakeAt(expiry)
	r.scheduleNextWakeup()
	q.AddRateLimited(key)
	// Wait until the queue has replaced this key's expiry with its
	// earlier conflict retry. It retains only the earliest due entry.
	require.Eventually(t, func() bool {
		select {
		case d := <-fake.timers:
			return d < time.Second
		default:
			return false
		}
	}, time.Second, time.Millisecond)
	fake.Step(time.Second)
	require.Eventually(t, func() bool { return q.Len() == 1 }, time.Second, time.Millisecond)
	got, shutdown := q.Get()
	require.False(t, shutdown)
	require.Equal(t, key, got)
	q.Forget(got)
	q.Done(got)
	r.now = fake.Now()
	r.wakeup = time.Time{}
	r.wakeAt(expiry)
	r.scheduleNextWakeup()
	fake.Step(time.Minute)
	require.Eventually(t, func() bool { return q.Len() == 1 }, time.Second, time.Millisecond, "expiry must wake a second time without an informer event")
}
