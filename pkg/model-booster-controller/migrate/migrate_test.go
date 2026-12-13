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
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kthenafake "github.com/volcano-sh/kthena/client-go/clientset/versioned/fake"
	networking "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/convert"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

func TestConvertYAMLAgainstAllExamples(t *testing.T) {
	exampleFiles, err := filepath.Glob("../../../examples/model-booster/*.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, exampleFiles, "expected ModelBooster examples to exist")

	for _, filePath := range exampleFiles {
		t.Run(filepath.Base(filePath), func(t *testing.T) {
			input, err := os.ReadFile(filePath)
			require.NoError(t, err)

			output, err := ConvertYAML(input)
			require.NoError(t, err)

			// Verify conversion is deterministic and idempotent.
			secondOutput, err := ConvertYAML(input)
			require.NoError(t, err)
			assert.Equal(t, string(output), string(secondOutput))

			docs := decodeUnstructuredDocs(t, output)
			require.Len(t, docs, 3, "expected ModelServing, ModelServer, and ModelRoute")
			assert.Equal(t, workload.ModelServingKind.Kind, docs[0].GetKind())
			assert.Equal(t, networking.ModelServerKind, docs[1].GetKind())
			assert.Equal(t, networking.ModelRouteKind, docs[2].GetKind())

			servingName := docs[0].GetName()
			for _, doc := range docs {
				assert.Empty(t, doc.GetOwnerReferences(), "%s must have no ownerReferences", doc.GetKind())
				for _, key := range controllerLabelKeys {
					assert.NotContains(t, doc.GetLabels(), key, "%s must not retain controller label %s", doc.GetKind(), key)
				}
			}

			var server networking.ModelServer
			serverBytes, err := yaml.Marshal(docs[1].Object)
			require.NoError(t, err)
			require.NoError(t, yaml.Unmarshal(serverBytes, &server))
			require.NotNil(t, server.Spec.WorkloadSelector)
			assert.Equal(t, map[string]string{
				workload.ModelServingNameLabelKey: servingName,
			}, server.Spec.WorkloadSelector.MatchLabels)
		})
	}
}

func TestConvertModelBoosterPreservesUserLabelsAndAnnotations(t *testing.T) {
	model := loadExampleModelBooster(t, "../../../examples/model-booster/Qwen2.5-0.5B-Instruct.yaml")
	model.Labels = map[string]string{
		"team":            "ml-platform",
		"env":             "prod",
		utils.ManageBy:    workload.GroupName,
		utils.OwnerUIDKey: "old-uid",
	}
	model.Annotations = map[string]string{
		"owner":                  "inference-team",
		lastAppliedAnnotationKey: `{"apiVersion":"workload.serving.volcano.sh/v1alpha1"}`,
	}

	res, err := ConvertModelBooster(model)
	require.NoError(t, err)
	require.Len(t, res.ModelServers, 1)

	metas := []metav1.ObjectMeta{
		res.ModelServing.ObjectMeta,
		res.ModelServers[0].ObjectMeta,
		res.ModelRoute.ObjectMeta,
	}
	for _, meta := range metas {
		assert.Empty(t, meta.OwnerReferences)
		assert.Equal(t, map[string]string{
			"team": "ml-platform",
			"env":  "prod",
		}, meta.Labels)
		assert.Equal(t, map[string]string{
			"owner": "inference-team",
		}, meta.Annotations)
	}
	for _, role := range res.ModelServing.Spec.Template.Roles {
		if role.EntryTemplate.Metadata != nil {
			for _, key := range controllerLabelKeys {
				assert.NotContains(t, role.EntryTemplate.Metadata.Labels, key)
			}
		}
	}
}

func TestConvertYAMLInvalidInputs(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{
			name:    "empty input",
			input:   "",
			wantErr: "no ModelBooster documents found",
		},
		{
			name:    "non-ModelBooster kind",
			input:   "apiVersion: workload.serving.volcano.sh/v1alpha1\nkind: ModelServing\nmetadata:\n  name: ms\n",
			wantErr: `has kind "ModelServing"`,
		},
		{
			name:    "malformed yaml",
			input:   "kind: [\n",
			wantErr: "failed to decode YAML document 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ConvertYAML([]byte(tt.input))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestDetachModelBoosterIdempotentAndPreservesSpecsAndUnrelatedRefs(t *testing.T) {
	ctx := context.Background()
	model := loadExampleModelBooster(t, "../../../examples/model-booster/Qwen2.5-0.5B-Instruct.yaml")
	model.Namespace = "prod"
	model.UID = "mb-uid-123"
	model.Labels = map[string]string{
		"team": "inference",
	}
	model.Annotations = map[string]string{
		"ticket":                 "OPS-42",
		lastAppliedAnnotationKey: "ignored",
	}

	serving, err := convert.BuildModelServing(model)
	require.NoError(t, err)
	servers, err := convert.BuildModelServer(model)
	require.NoError(t, err)
	route := convert.BuildModelRoute(model)

	// Add an unrelated ownerReference and a custom label on ModelServing to ensure both are preserved.
	unrelatedRef := metav1.OwnerReference{
		APIVersion: "argoproj.io/v1alpha1",
		Kind:       "Application",
		Name:       "gitops-app",
		UID:        "argo-uid-1",
	}
	serving.OwnerReferences = append(serving.OwnerReferences, unrelatedRef)
	serving.Labels["team"] = "custom-team"

	origServingSpec := serving.Spec.DeepCopy()
	origServerSpec := servers[0].Spec.DeepCopy()
	origRouteSpec := route.Spec.DeepCopy()

	client := kthenafake.NewSimpleClientset(model, serving, servers[0], route)

	// Dry-run must report planned actions without mutating cluster resources.
	dryRes, err := DetachModelBooster(ctx, client, model.Namespace, model.Name, DetachOptions{
		DryRun:             true,
		DeleteModelBooster: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []ResourceAction{
		{Kind: workload.ModelServingKind.Kind, Name: serving.Name, Namespace: model.Namespace, Status: StatusWouldDetach},
		{Kind: networking.ModelServerKind, Name: servers[0].Name, Namespace: model.Namespace, Status: StatusWouldDetach},
		{Kind: networking.ModelRouteKind, Name: route.Name, Namespace: model.Namespace, Status: StatusWouldDetach},
		{Kind: workload.ModelKind.Kind, Name: model.Name, Namespace: model.Namespace, Status: StatusWouldDelete},
	}, dryRes.Actions)
	for _, action := range client.Actions() {
		assert.NotContains(t, []string{"update", "delete", "patch"}, action.GetVerb())
	}

	// First live run detaches all children without deleting ModelBooster.
	client.ClearActions()
	firstRes, err := DetachModelBooster(ctx, client, model.Namespace, model.Name, DetachOptions{})
	require.NoError(t, err)
	assert.Equal(t, []ResourceAction{
		{Kind: workload.ModelServingKind.Kind, Name: serving.Name, Namespace: model.Namespace, Status: StatusDetached},
		{Kind: networking.ModelServerKind, Name: servers[0].Name, Namespace: model.Namespace, Status: StatusDetached},
		{Kind: networking.ModelRouteKind, Name: route.Name, Namespace: model.Namespace, Status: StatusDetached},
	}, firstRes.Actions)

	gotServing, err := client.WorkloadV1alpha1().ModelServings(model.Namespace).Get(ctx, serving.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, []metav1.OwnerReference{unrelatedRef}, gotServing.OwnerReferences)
	assert.Equal(t, "custom-team", gotServing.Labels["team"])
	assert.Equal(t, "OPS-42", gotServing.Annotations["ticket"])
	assert.NotContains(t, gotServing.Annotations, lastAppliedAnnotationKey)
	assert.Equal(t, *origServingSpec, gotServing.Spec, "ModelServing spec must remain untouched for zero-downtime migration")

	gotServer, err := client.NetworkingV1alpha1().ModelServers(model.Namespace).Get(ctx, servers[0].Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, gotServer.OwnerReferences)
	assert.Equal(t, "inference", gotServer.Labels["team"])
	assert.Equal(t, *origServerSpec, gotServer.Spec, "ModelServer spec must remain untouched so pod routing continues uninterrupted")

	gotRoute, err := client.NetworkingV1alpha1().ModelRoutes(model.Namespace).Get(ctx, route.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, gotRoute.OwnerReferences)
	assert.Equal(t, "inference", gotRoute.Labels["team"])
	assert.Equal(t, *origRouteSpec, gotRoute.Spec)

	// Second run is a no-op (idempotent) with zero updates.
	client.ClearActions()
	secondRes, err := DetachModelBooster(ctx, client, model.Namespace, model.Name, DetachOptions{})
	require.NoError(t, err)
	assert.Equal(t, []ResourceAction{
		{Kind: workload.ModelServingKind.Kind, Name: serving.Name, Namespace: model.Namespace, Status: StatusAlreadyDetached},
		{Kind: networking.ModelServerKind, Name: servers[0].Name, Namespace: model.Namespace, Status: StatusAlreadyDetached},
		{Kind: networking.ModelRouteKind, Name: route.Name, Namespace: model.Namespace, Status: StatusAlreadyDetached},
	}, secondRes.Actions)
	for _, action := range client.Actions() {
		assert.NotEqual(t, "update", action.GetVerb())
	}

	// Third run with DeleteModelBooster deletes ModelBooster with Orphan propagation.
	var gotPropagation *metav1.DeletionPropagation
	client.PrependReactor("delete", "modelboosters", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deleteAction, ok := action.(k8stesting.DeleteAction)
		if ok {
			gotPropagation = deleteAction.GetDeleteOptions().PropagationPolicy
		}
		return false, nil, nil
	})
	thirdRes, err := DetachModelBooster(ctx, client, model.Namespace, model.Name, DetachOptions{
		DeleteModelBooster: true,
	})
	require.NoError(t, err)
	assert.Equal(t, ptr.To(metav1.DeletePropagationOrphan), gotPropagation)
	assert.Equal(t, StatusDeleted, thirdRes.Actions[len(thirdRes.Actions)-1].Status)

	// Fourth run after ModelBooster deletion is still idempotent and returns not-found without error.
	fourthRes, err := DetachModelBooster(ctx, client, model.Namespace, model.Name, DetachOptions{
		DeleteModelBooster: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []ResourceAction{
		{Kind: workload.ModelKind.Kind, Name: model.Name, Namespace: model.Namespace, Status: StatusNotFound},
	}, fourthRes.Actions)
}

func TestDetachModelBoosterRecoversInterruptedMigration(t *testing.T) {
	ctx := context.Background()
	model := loadExampleModelBooster(t, "../../../examples/model-booster/Qwen2.5-0.5B-Instruct.yaml")
	model.Namespace = metav1.NamespaceDefault
	model.UID = "mb-uid-interrupted"

	serving, err := convert.BuildModelServing(model)
	require.NoError(t, err)
	servers, err := convert.BuildModelServer(model)
	require.NoError(t, err)
	route := convert.BuildModelRoute(model)

	// Simulate an interrupted migration where ModelServing was already detached
	// while ModelServer and ModelRoute are still owned by ModelBooster.
	serving.OwnerReferences = nil
	for _, key := range controllerLabelKeys {
		delete(serving.Labels, key)
	}

	client := kthenafake.NewSimpleClientset(model, serving, servers[0], route)
	res, err := DetachModelBooster(ctx, client, model.Namespace, model.Name, DetachOptions{})
	require.NoError(t, err)
	assert.Equal(t, []ResourceAction{
		{Kind: workload.ModelServingKind.Kind, Name: serving.Name, Namespace: model.Namespace, Status: StatusAlreadyDetached},
		{Kind: networking.ModelServerKind, Name: servers[0].Name, Namespace: model.Namespace, Status: StatusDetached},
		{Kind: networking.ModelRouteKind, Name: route.Name, Namespace: model.Namespace, Status: StatusDetached},
	}, res.Actions)
}

func loadExampleModelBooster(t *testing.T, path string) *workload.ModelBooster {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var model workload.ModelBooster
	require.NoError(t, yaml.Unmarshal(data, &model))
	return &model
}

func decodeUnstructuredDocs(t *testing.T, content []byte) []*unstructured.Unstructured {
	t.Helper()
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
	var docs []*unstructured.Unstructured
	for {
		var raw map[string]interface{}
		err := decoder.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return docs
		}
		require.NoError(t, err)
		if len(raw) > 0 {
			docs = append(docs, &unstructured.Unstructured{Object: raw})
		}
	}
}
