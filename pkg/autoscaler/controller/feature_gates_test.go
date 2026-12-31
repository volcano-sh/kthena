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
	"net"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientfake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	workloadLister "github.com/volcano-sh/kthena/client-go/listers/workload/v1alpha1"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
)

func TestConfiguratorGatesReconcileWithoutPolicies(t *testing.T) {
	for _, gate := range []struct {
		name     string
		hints    bool
		feedback bool
	}{
		{name: "both-off"},
		{name: "hints-only", hints: true},
		{name: "feedback-only", feedback: true},
		{name: "both-on", hints: true, feedback: true},
	} {
		t.Run(gate.name, func(t *testing.T) {
			client := clientfake.NewSimpleClientset()
			kubeClient := k8sfake.NewSimpleClientset()
			ac := NewAutoscaleController(kubeClient, client, 0, gate.hints, gate.feedback)
			require.NotNil(t, ac)
			ac.autoscalingPoliciesLister = workloadLister.NewAutoscalingPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}))
			ac.Reconcile(context.Background())
			assert.Empty(t, client.Actions())
			assert.Empty(t, kubeClient.Actions())
			assert.Empty(t, ac.scalerMap)
			assert.Empty(t, ac.optimizerMap)
			assert.Empty(t, ac.disaggregatedScalerMap)
		})
	}
}

func TestConfiguratorGatesReconcileExistingScalingPaths(t *testing.T) {
	server := httptest.NewServer(httpHandlerWithBody("# TYPE load gauge\nload 100\n"))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)

	const ns = "gate-test"
	metricSource := map[string]workload.MetricSource{"load": {Pod: &workload.PodMetricSource{Name: "load", Uri: u.Path, Port: toInt32(port)}}}
	metric := []workload.AutoscalingPolicyMetric{{Name: "load", TargetValue: resource.MustParse("1")}}
	target := func(name string) workload.Target {
		return workload.Target{TargetRef: corev1.ObjectReference{Kind: workload.ModelServingKind.Kind, Name: name}, MetricSources: metricSource}
	}
	gates := []struct {
		name     string
		hints    bool
		feedback bool
	}{
		{name: "both-off"},
		{name: "hints-only", hints: true},
		{name: "feedback-only", feedback: true},
		{name: "both-on", hints: true, feedback: true},
	}
	for _, path := range []string{"homogeneous", "heterogeneous", "disaggregated"} {
		for _, gate := range gates {
			t.Run(path+"/"+gate.name, func(t *testing.T) {
				policy := &workload.AutoscalingPolicy{ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: ns, Generation: 1}, Spec: workload.AutoscalingPolicySpec{Metrics: metric}}
				msA := &workload.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns}, Spec: workload.ModelServingSpec{Replicas: ptrInt32(1)}}
				msB := &workload.ModelServing{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: ns}, Spec: workload.ModelServingSpec{Replicas: ptrInt32(2)}}
				pods := []*corev1.Pod{readyPod(ns, "pod-a", host, nil), readyPod(ns, "pod-b", host, nil)}
				switch path {
				case "homogeneous":
					policy.Spec.HomogeneousTarget = &workload.HomogeneousTarget{Target: target("a"), MinReplicas: 1, MaxReplicas: 5}
				case "heterogeneous":
					threshold := int32(200)
					policy.Spec.Behavior.ScaleUp.PanicPolicy = workload.AutoscalingPolicyPanicPolicy{Period: metav1.Duration{Duration: time.Second}, PanicThresholdPercent: &threshold}
					policy.Spec.HeterogeneousTarget = &workload.HeterogeneousTarget{CostExpansionRatePercent: 100, Params: []workload.HeterogeneousTargetParam{
						{Target: target("a"), MinReplicas: 1, MaxReplicas: 3, Cost: 10},
						{Target: target("b"), MinReplicas: 2, MaxReplicas: 4, Cost: 20},
					}}
				case "disaggregated":
					msA.Spec.Template.Roles = []workload.Role{{Name: "prefill", Replicas: ptrInt32(1)}, {Name: "decode", Replicas: ptrInt32(2)}}
					policy.Spec.DisaggregatedTarget = &workload.DisaggregatedTarget{
						TargetRef: target("a").TargetRef,
						Roles: map[string]workload.RoleScalingParam{
							"prefill": {MinReplicas: 1, MaxReplicas: 5, Metrics: metric, MetricSources: metricSource},
							"decode":  {MinReplicas: 2, MaxReplicas: 6, Metrics: metric, MetricSources: metricSource},
						},
					}
					pods = []*corev1.Pod{
						readyPod(ns, "prefill", host, map[string]string{workload.ModelServingNameLabelKey: "a", workload.EntryLabelKey: "true", workload.RoleLabelKey: "prefill"}),
						readyPod(ns, "decode", host, map[string]string{workload.ModelServingNameLabelKey: "a", workload.EntryLabelKey: "true", workload.RoleLabelKey: "decode"}),
					}
				}
				client := clientfake.NewSimpleClientset(msA.DeepCopy(), msB.DeepCopy(), policy.DeepCopy())
				kubeClient := k8sfake.NewSimpleClientset()
				ac := NewAutoscaleController(kubeClient, client, 0, gate.hints, gate.feedback)
				require.NotNil(t, ac)
				assert.Equal(t, gate.hints, ac.configuratorHintsEnabled)
				assert.Equal(t, gate.feedback, ac.correctionFeedbackEnabled)
				policyIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
				require.NoError(t, policyIndexer.Add(policy))
				ac.autoscalingPoliciesLister = workloadLister.NewAutoscalingPolicyLister(policyIndexer)
				ac.modelServingLister = workloadLister.NewModelServingLister(newModelServingIndexer(msA, msB))
				ac.podsLister = fakePodLister{podsByNs: map[string][]*corev1.Pod{ns: pods}}
				ac.Reconcile(context.Background())

				// The only allowed API operations are the existing replica patches and,
				// for disaggregated scaling, the existing policy status update.
				patches, statusUpdates := 0, 0
				for _, action := range client.Actions() {
					switch {
					case action.Matches("patch", "modelservings") && action.GetSubresource() == "":
						patches++
					case action.Matches("update", "autoscalingpolicies") && action.GetSubresource() == "status":
						statusUpdates++
					default:
						t.Errorf("unexpected API action: %s %s/%s", action.GetVerb(), action.GetResource().Resource, action.GetSubresource())
					}
				}
				assert.Empty(t, kubeClient.Actions())
				updatedA, err := client.WorkloadV1alpha1().ModelServings(ns).Get(context.Background(), "a", metav1.GetOptions{})
				require.NoError(t, err)
				switch path {
				case "homogeneous":
					assert.Equal(t, int32(5), *updatedA.Spec.Replicas)
					assert.Equal(t, 1, patches)
					assert.Zero(t, statusUpdates)
					assert.Len(t, ac.scalerMap, 1)
				case "heterogeneous":
					updatedB, err := client.WorkloadV1alpha1().ModelServings(ns).Get(context.Background(), "b", metav1.GetOptions{})
					require.NoError(t, err)
					assert.Equal(t, int32(3), *updatedA.Spec.Replicas)
					assert.Equal(t, int32(4), *updatedB.Spec.Replicas)
					assert.Equal(t, 2, patches)
					assert.Zero(t, statusUpdates)
					assert.Len(t, ac.optimizerMap, 1)
				case "disaggregated":
					assert.Equal(t, int32(5), *updatedA.Spec.Template.Roles[0].Replicas)
					assert.Equal(t, int32(6), *updatedA.Spec.Template.Roles[1].Replicas)
					assert.Equal(t, 1, patches)
					assert.Equal(t, 1, statusUpdates)
					assert.Len(t, ac.disaggregatedScalerMap, 1)
					updatedPolicy, err := client.WorkloadV1alpha1().AutoscalingPolicies(ns).Get(context.Background(), "policy", metav1.GetOptions{})
					require.NoError(t, err)
					require.NotNil(t, updatedPolicy.Status.DisaggregatedStatus)
					assert.Len(t, updatedPolicy.Status.DisaggregatedStatus.Roles, 2)
				}
			})
		}
	}
}
