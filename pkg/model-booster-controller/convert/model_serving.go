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

package convert

import (
	"bytes"
	"crypto/md5"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/volcano-sh/kthena/pkg/model-booster-controller/env"
	icUtils "github.com/volcano-sh/kthena/pkg/model-serving-controller/utils"
	"k8s.io/utils/ptr"

	workload "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/config"
	"github.com/volcano-sh/kthena/pkg/model-booster-controller/utils"
	msplugins "github.com/volcano-sh/kthena/pkg/model-serving-controller/plugins"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const (
	CacheURIPrefixPVC              = "pvc://"
	CacheURIPrefixHostPath         = "hostpath://"
	URIPrefixSeparator             = "://"
	VllmTemplatePath               = "templates/vllm.yaml"
	VllmDisaggregatedTemplatePath  = "templates/vllm-pd.yaml"
	VllmMultiNodeServingScriptPath = "examples/online_serving/multi-node-serving.sh"
	modelRouteRuleName             = "default"
	// /dev/shm is too small to support NCCL, we need a larger memory volume
	dshm = "dshm"
)

//go:embed templates/*
var templateFS embed.FS

// BuildModelServing creates a ModelServing object based on the model's backend.
func BuildModelServing(model *workload.ModelBooster) (*workload.ModelServing, error) {
	backend := &model.Spec.Backend
	var serving *workload.ModelServing
	var err error
	switch backend.Type {
	case workload.ModelBackendTypeVLLM:
		serving, err = buildVllmModelServing(model)
	case workload.ModelBackendTypeVLLMDisaggregated:
		serving, err = buildVllmDisaggregatedModelServing(model)
	default:
		return nil, fmt.Errorf("not support model backend type: %s", backend.Type)
	}
	if err != nil {
		return nil, err
	}
	// Do not emit unused Pod templates. In particular, an empty worker template
	// is invalid under native Pod validation even when no workers are requested.
	for i := range serving.Spec.Template.Roles {
		if serving.Spec.Template.Roles[i].WorkerReplicas == 0 {
			serving.Spec.Template.Roles[i].WorkerTemplate = nil
		}
	}
	// Plugins are immutable: declare discovery at creation even when no workers
	// are requested yet. Roles without a worker template have no plugin effects.
	serving.Spec.Plugins = append(serving.Spec.Plugins, workload.PluginSpec{
		Name: msplugins.HeadlessServicePluginName,
		Type: workload.PluginTypeBuiltIn,
	})
	return serving, nil
}

// buildVllmDisaggregatedModelServing handles VLLM disaggregated backend creation.
func buildVllmDisaggregatedModelServing(model *workload.ModelBooster) (*workload.ModelServing, error) {
	backend := &model.Spec.Backend
	workersMap := mapWorkers(backend.Workers)
	if workersMap[workload.ModelWorkerTypePrefill] == nil {
		return nil, fmt.Errorf("prefill worker not found in backend")
	}
	if workersMap[workload.ModelWorkerTypeDecode] == nil {
		return nil, fmt.Errorf("decode worker not found in backend")
	}
	enginePort, err := utils.GetEnginePort(backend)
	if err != nil {
		return nil, err
	}
	cacheVolume, err := buildCacheVolume(backend)
	if err != nil {
		return nil, err
	}
	modelDownloadPath := GetCachePath(backend.CacheURI) + GetMountPath(backend.ModelURI)

	// Build an initial container list including model downloader container
	var envVars []corev1.EnvVar
	endpointEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.Endpoint, []corev1.EnvVar{
		{Name: env.Endpoint},
	})
	if len(endpointEnvVars) > 0 && endpointEnvVars[0].Value != "" {
		envVars = append(envVars, endpointEnvVars[0])
	}
	hfEndpointEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.HfEndpoint, []corev1.EnvVar{
		{Name: env.HfEndpoint},
	})
	if len(hfEndpointEnvVars) > 0 && hfEndpointEnvVars[0].Value != "" {
		envVars = append(envVars, hfEndpointEnvVars[0])
	}
	msTokenEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.MsToken, []corev1.EnvVar{
		{Name: env.MsToken},
	})
	if len(msTokenEnvVars) > 0 && msTokenEnvVars[0].Value != "" {
		envVars = append(envVars, msTokenEnvVars[0])
	}
	msRevisionEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.MsRevision, []corev1.EnvVar{
		{Name: env.MsRevision},
	})
	if len(msRevisionEnvVars) > 0 && msRevisionEnvVars[0].Value != "" {
		envVars = append(envVars, msRevisionEnvVars[0])
	}
	initContainers := []corev1.Container{
		{
			Name:  model.Name + "-model-downloader",
			Image: config.Config.DownloaderImage(),
			Args: []string{
				"--source", backend.ModelURI,
				"--output-dir", modelDownloadPath,
			},
			Env:     envVars,
			EnvFrom: backend.EnvFrom,
			VolumeMounts: []corev1.VolumeMount{{
				Name:      cacheVolume.Name,
				MountPath: GetCachePath(backend.CacheURI),
			}},
		},
	}

	var preFillCommand []string
	var decodeCommand []string
	for _, worker := range backend.Workers {
		if worker.Type == workload.ModelWorkerTypePrefill {
			preFillCommand, err = buildCommands(backend, &worker.Config, modelDownloadPath, workersMap)
			if err != nil {
				return nil, err
			}
		} else if worker.Type == workload.ModelWorkerTypeDecode {
			decodeCommand, err = buildCommands(backend, &worker.Config, modelDownloadPath, workersMap)
			if err != nil {
				return nil, err
			}
		}
	}

	prefillEngineEnv := buildEngineEnvVars(backend,
		corev1.EnvVar{Name: "HF_HUB_OFFLINE", Value: "1"},
		corev1.EnvVar{Name: "HCCL_IF_IP", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"},
		}},
	)

	decodeEngineEnv := buildEngineEnvVars(backend,
		corev1.EnvVar{Name: "HF_HUB_OFFLINE", Value: "1"},
		corev1.EnvVar{Name: "GLOO_SOCKET_IFNAME", Value: "eth0"},
		corev1.EnvVar{Name: "TP_SOCKET_IFNAME", Value: "eth0"},
		corev1.EnvVar{Name: "HCCL_SOCKET_IFNAME", Value: "eth0"},
	)

	data := map[string]interface{}{
		"MODEL_SERVING_TEMPLATE_METADATA": &metav1.ObjectMeta{
			Name:      utils.GetBackendResourceName(model.Name, backend.Name),
			Namespace: model.Namespace,
			Labels:    utils.GetModelControllerLabels(model, backend.Name, icUtils.Revision(backend)),
			OwnerReferences: []metav1.OwnerReference{
				utils.NewModelOwnerRef(model),
			},
		},
		"VOLUME_MOUNTS": []corev1.VolumeMount{{
			Name:      cacheVolume.Name,
			MountPath: GetCachePath(backend.CacheURI),
		}},
		"VOLUMES": []*corev1.Volume{
			cacheVolume,
		},
		"MODEL_NAME":             model.Name,
		"BACKEND_REPLICAS":       backend.Replicas,
		"INIT_CONTAINERS":        initContainers,
		"MODEL_DOWNLOAD_ENVFROM": backend.EnvFrom,
		"ENGINE_PREFILL_COMMAND": preFillCommand,
		"ENGINE_DECODE_COMMAND":  decodeCommand,
		"SERVER_ENTRY_TEMPLATE_METADATA": &metav1.ObjectMeta{
			Labels: utils.GetModelControllerLabels(model, backend.Name, icUtils.Revision(backend)),
		},
		"MODEL_SERVING_RUNTIME_IMAGE":        config.Config.RuntimeImage(),
		"MODEL_SERVING_RUNTIME_PORT":         env.GetEnvValueOrDefault[int32](backend, env.RuntimePort, 8100),
		"MODEL_SERVING_RUNTIME_URL":          env.GetEnvValueOrDefault[string](backend, env.RuntimeUrl, fmt.Sprintf("http://localhost:%d", enginePort)),
		"MODEL_SERVING_RUNTIME_METRICS_PATH": env.GetEnvValueOrDefault[string](backend, env.RuntimeMetricsPath, "/metrics"),
		"ENGINE_PORT":                        enginePort,
		"ENGINE_PREFILL_ENV":                 prefillEngineEnv,
		"ENGINE_DECODE_ENV":                  decodeEngineEnv,
		"MODEL_SERVING_RUNTIME_ENGINE":       strings.ToLower(string(backend.Type)),
		"MODEL_SERVING_RUNTIME_POD":          "$(POD_NAME).$(NAMESPACE)",
		"PREFILL_REPLICAS":                   workersMap[workload.ModelWorkerTypePrefill].Replicas,
		"DECODE_REPLICAS":                    workersMap[workload.ModelWorkerTypeDecode].Replicas,
		"ENGINE_DECODE_RESOURCES":            workersMap[workload.ModelWorkerTypeDecode].Resources,
		"ENGINE_DECODE_IMAGE":                workersMap[workload.ModelWorkerTypeDecode].Image,
		"ENGINE_PREFILL_RESOURCES":           workersMap[workload.ModelWorkerTypePrefill].Resources,
		"ENGINE_PREFILL_IMAGE":               workersMap[workload.ModelWorkerTypePrefill].Image,
		"SCHEDULER_NAME":                     backend.SchedulerName,
		"RUNTIME_CLASS_NAME":                 backend.RuntimeClassName,
		"PREFILL_AFFINITY":                   workersMap[workload.ModelWorkerTypePrefill].Affinity,
		"DECODE_AFFINITY":                    workersMap[workload.ModelWorkerTypeDecode].Affinity,
		"PREFILL_TOLERATIONS":                workersMap[workload.ModelWorkerTypePrefill].Tolerations,
		"DECODE_TOLERATIONS":                 workersMap[workload.ModelWorkerTypeDecode].Tolerations,
	}
	return loadModelServingTemplate(VllmDisaggregatedTemplatePath, &data)
}

// buildVllmModelServing handles VLLM backend creation.
func buildVllmModelServing(model *workload.ModelBooster) (*workload.ModelServing, error) {
	backend := &model.Spec.Backend
	workersMap := mapWorkers(backend.Workers)
	if workersMap[workload.ModelWorkerTypeServer] == nil {
		return nil, fmt.Errorf("server worker not found in backend: %s", backend.Name)
	}
	enginePort, err := utils.GetEnginePort(backend)
	if err != nil {
		return nil, err
	}
	cacheVolume, err := buildCacheVolume(backend)
	if err != nil {
		return nil, err
	}
	modelDownloadPath := GetCachePath(backend.CacheURI) + GetMountPath(backend.ModelURI)
	// only one worker in such circumstance so get the first worker's config as commands
	commands, err := buildCommands(backend, &backend.Workers[0].Config, modelDownloadPath, workersMap)
	if err != nil {
		return nil, err
	}

	// Build an initial container list including model downloader container
	var envVars []corev1.EnvVar
	endpointEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.Endpoint, []corev1.EnvVar{
		{Name: env.Endpoint},
	})
	if len(endpointEnvVars) > 0 && endpointEnvVars[0].Value != "" {
		envVars = append(envVars, endpointEnvVars[0])
	}
	hfEndpointEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.HfEndpoint, []corev1.EnvVar{
		{Name: env.HfEndpoint},
	})
	if len(hfEndpointEnvVars) > 0 && hfEndpointEnvVars[0].Value != "" {
		envVars = append(envVars, hfEndpointEnvVars[0])
	}
	msTokenEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.MsToken, []corev1.EnvVar{
		{Name: env.MsToken},
	})
	if len(msTokenEnvVars) > 0 && msTokenEnvVars[0].Value != "" {
		envVars = append(envVars, msTokenEnvVars[0])
	}
	msRevisionEnvVars := env.GetEnvValueOrDefault[[]corev1.EnvVar](backend, env.MsRevision, []corev1.EnvVar{
		{Name: env.MsRevision},
	})
	if len(msRevisionEnvVars) > 0 && msRevisionEnvVars[0].Value != "" {
		envVars = append(envVars, msRevisionEnvVars[0])
	}
	initContainers := []corev1.Container{
		{
			Name:  model.Name + "-model-downloader",
			Image: config.Config.DownloaderImage(),
			Args: []string{
				"--source", backend.ModelURI,
				"--output-dir", modelDownloadPath,
			},
			Env:     envVars,
			EnvFrom: backend.EnvFrom,
			VolumeMounts: []corev1.VolumeMount{{
				Name:      cacheVolume.Name,
				MountPath: GetCachePath(backend.CacheURI),
			}},
		},
	}

	engineEnv := buildEngineEnvVars(backend)
	// Pods has no schema default (Minimum is 0), so an omitted or explicit-zero value
	// decodes to 0. A role can never meaningfully have zero pods, so treat that as the
	// single-pod baseline (no extra Ray workers) instead of computing a negative replicas.
	workerReplicas := workersMap[workload.ModelWorkerTypeServer].Pods - 1
	if workersMap[workload.ModelWorkerTypeServer].Pods <= 1 {
		workerReplicas = 0
	}
	data := map[string]interface{}{
		"MODEL_SERVING_TEMPLATE_METADATA": &metav1.ObjectMeta{
			Name:      utils.GetBackendResourceName(model.Name, backend.Name),
			Namespace: model.Namespace,
			Labels:    utils.GetModelControllerLabels(model, backend.Name, icUtils.Revision(backend)),
			OwnerReferences: []metav1.OwnerReference{
				utils.NewModelOwnerRef(model),
			},
		},
		"MODEL_NAME":       model.Name,
		"BACKEND_NAME":     strings.ToLower(backend.Name),
		"BACKEND_REPLICAS": backend.Replicas,
		"BACKEND_TYPE":     strings.ToLower(string(backend.Type)),
		"ENGINE_ENV":       engineEnv,
		"WORKER_ENV":       backend.Env,
		"SERVER_REPLICAS":  workersMap[workload.ModelWorkerTypeServer].Replicas,
		"SERVER_ENTRY_TEMPLATE_METADATA": &metav1.ObjectMeta{
			Labels: utils.GetModelControllerLabels(model, backend.Name, icUtils.Revision(backend)),
		},
		"SERVER_WORKER_TEMPLATE_METADATA": &metav1.ObjectMeta{
			Labels: utils.GetModelControllerLabels(model, backend.Name, icUtils.Revision(backend)),
		},
		"VOLUMES": []*corev1.Volume{
			cacheVolume,
			{
				Name: dshm,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{
						Medium: corev1.StorageMediumMemory,
					},
				},
			},
		},
		"VOLUME_MOUNTS": []corev1.VolumeMount{{
			Name:      cacheVolume.Name,
			MountPath: GetCachePath(backend.CacheURI),
		}, {
			Name:      dshm,
			MountPath: "/dev/shm",
		}},
		"INIT_CONTAINERS":                    initContainers,
		"MODEL_DOWNLOAD_ENVFROM":             backend.EnvFrom,
		"MODEL_SERVING_RUNTIME_IMAGE":        config.Config.RuntimeImage(),
		"MODEL_SERVING_RUNTIME_PORT":         env.GetEnvValueOrDefault[int32](backend, env.RuntimePort, 8100),
		"MODEL_SERVING_RUNTIME_URL":          env.GetEnvValueOrDefault[string](backend, env.RuntimeUrl, fmt.Sprintf("http://localhost:%d", enginePort)),
		"MODEL_SERVING_RUNTIME_METRICS_PATH": env.GetEnvValueOrDefault[string](backend, env.RuntimeMetricsPath, "/metrics"),
		"MODEL_SERVING_RUNTIME_ENGINE":       strings.ToLower(string(backend.Type)),
		"MODEL_SERVING_RUNTIME_POD":          "$(POD_NAME).$(NAMESPACE)",
		"ENGINE_PORT":                        enginePort,
		"ENGINE_SERVER_RESOURCES":            workersMap[workload.ModelWorkerTypeServer].Resources,
		"ENGINE_SERVER_IMAGE":                workersMap[workload.ModelWorkerTypeServer].Image,
		"ENGINE_SERVER_COMMAND":              commands,
		"ENGINE_WORKER_COMMAND":              buildWorkerCommands(backend, &backend.Workers[0].Config, workersMap),
		"WORKER_REPLICAS":                    workerReplicas,
		"SCHEDULER_NAME":                     backend.SchedulerName,
		"RUNTIME_CLASS_NAME":                 backend.RuntimeClassName,
		"SERVER_AFFINITY":                    workersMap[workload.ModelWorkerTypeServer].Affinity,
		"SERVER_TOLERATIONS":                 workersMap[workload.ModelWorkerTypeServer].Tolerations,
	}
	return loadModelServingTemplate(VllmTemplatePath, &data)
}

// mapWorkers creates a map of workers by type.
func mapWorkers(workers []workload.ModelWorker) map[workload.ModelWorkerType]*workload.ModelWorker {
	workersMap := make(map[workload.ModelWorkerType]*workload.ModelWorker, len(workers))
	for _, worker := range workers {
		workersMap[worker.Type] = &worker
	}
	return workersMap
}

// buildCommands constructs the command list for the backend.
func buildCommands(backend *workload.ModelBackend, workerConfig *apiextensionsv1.JSON, modelDownloadPath string,
	workersMap map[workload.ModelWorkerType]*workload.ModelWorker) ([]string, error) {
	commands := []string{"python3", "-m", "vllm.entrypoints.openai.api_server", "--model", modelDownloadPath}
	args, err := utils.ConvertVLLMArgsFromJson(workerConfig)
	if err != nil {
		return nil, err
	}
	commands = append(commands, args...)

	var setupSteps []string
	if installStep := connectorInstallStep(backend, workerConfig, workersMap); installStep != "" {
		setupSteps = append(setupSteps, installStep)
	}

	if server := workersMap[workload.ModelWorkerTypeServer]; server != nil && server.Pods > 1 {
		commands = append(commands, "--distributed_executor_backend", "ray")
		setupSteps = append(setupSteps, fmt.Sprintf(
			"chmod u+x %s && %s leader --ray_cluster_size=%d --num-gpus=%d",
			VllmMultiNodeServingScriptPath,
			VllmMultiNodeServingScriptPath,
			server.Pods,
			utils.GetDeviceNum(server),
		))
	}

	if len(setupSteps) > 0 {
		// Pass commands as positional parameters after "--" so exec "$@" preserves argv boundaries.
		script := strings.Join(setupSteps, " && ") + ` && exec "$@"`
		return append([]string{"bash", "-c", script, "--"}, commands...), nil
	}

	return commands, nil
}

// buildWorkerCommands constructs the command list for remote Ray worker Pods.
func buildWorkerCommands(backend *workload.ModelBackend, workerConfig *apiextensionsv1.JSON,
	workersMap map[workload.ModelWorkerType]*workload.ModelWorker) []string {
	var setupSteps []string
	if installStep := connectorInstallStep(backend, workerConfig, workersMap); installStep != "" {
		setupSteps = append(setupSteps, installStep)
	}
	setupSteps = append(setupSteps, fmt.Sprintf(
		"chmod u+x %s && %s worker --ray_address=$(ENTRY_ADDRESS)",
		VllmMultiNodeServingScriptPath,
		VllmMultiNodeServingScriptPath,
	))
	return []string{"bash", "-c", strings.Join(setupSteps, " && ")}
}

// connectorInstallStep returns the startup pip install command for KV connectors
// that are not pre-installed in the base vLLM image, or "" if none is needed.
func connectorInstallStep(backend *workload.ModelBackend, workerConfig *apiextensionsv1.JSON,
	workersMap map[workload.ModelWorkerType]*workload.ModelWorker) string {
	if !hasGPU(workersMap) || env.GetEnvValueOrDefault[bool](backend, env.SkipEngineDependencyInstall, false) {
		return ""
	}
	switch getKvConnectorFromConfig(workerConfig) {
	case "MooncakeConnector":
		return "pip install mooncake-transfer-engine"
	case "NixlConnector":
		return "PIP_DISABLE_PIP_VERSION_CHECK=1 pip install -U --no-cache-dir nixl"
	default:
		return ""
	}
}

// hasGPU returns true if any worker in the map requests GPU resources (nvidia.com/gpu).
func hasGPU(workersMap map[workload.ModelWorkerType]*workload.ModelWorker) bool {
	for _, w := range workersMap {
		if w == nil {
			continue
		}
		if w.Resources.Limits != nil {
			if val, ok := w.Resources.Limits["nvidia.com/gpu"]; ok {
				if val.Value() > 0 {
					return true
				}
			}
		}
	}
	return false
}

// getKvConnectorFromConfig extracts the kv_connector value from worker config.
func getKvConnectorFromConfig(config *apiextensionsv1.JSON) string {
	if config == nil || config.Raw == nil {
		return ""
	}
	kvTransferConfig, err := utils.TryGetField(config.Raw, "kv-transfer-config")
	if err != nil || kvTransferConfig == nil {
		return ""
	}
	kvTransferConfigStr, ok := kvTransferConfig.(string)
	if !ok {
		return ""
	}
	kvTransferType, err := utils.TryGetField([]byte(kvTransferConfigStr), "kv_connector")
	if err != nil || kvTransferType == nil {
		return ""
	}
	if converted, ok := kvTransferType.(string); ok {
		return converted
	}
	return ""
}

// GetMountPath returns the hashed sub-directory appended to the cache mount point where
// the downloader writes—and the inference engine reads—the model files.
//
// The sub-directory is the MD5 hex digest of modelURI, which keeps downloads from
// different sources isolated and avoids filename collisions inside the cache volume.
// The full model path inside every container is: GetCachePath(cacheURI) + GetMountPath(modelURI).
func GetMountPath(modelURI string) string {
	h := md5.New()
	h.Write([]byte(modelURI))
	hashBytes := h.Sum(nil)
	hashHex := hex.EncodeToString(hashBytes)
	return "/" + hashHex
}

func buildCacheVolume(backend *workload.ModelBackend) (*corev1.Volume, error) {
	volumeName := getVolumeName(backend.Name)
	switch {
	case backend.CacheURI == "":
		return &corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		}, nil
	case strings.HasPrefix(backend.CacheURI, CacheURIPrefixPVC):
		claimName := GetPVCClaimName(backend.CacheURI)
		if claimName == "" {
			return nil, fmt.Errorf("invalid cacheURI %q: must include a PVC claim name", backend.CacheURI)
		}
		return &corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: claimName,
				},
			},
		}, nil
	case strings.HasPrefix(backend.CacheURI, CacheURIPrefixHostPath):
		cachePath := GetCachePath(backend.CacheURI)
		if cachePath == "" {
			return nil, fmt.Errorf("invalid cacheURI %q: must include a host path", backend.CacheURI)
		}
		return &corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: cachePath,
					Type: ptr.To(corev1.HostPathDirectoryOrCreate),
				},
			},
		}, nil
	}
	return nil, fmt.Errorf("not support prefix in CacheURI: %s", backend.CacheURI)
}

// GetCachePath returns the absolute in-container path at which the cache volume
// is mounted. It is derived from the cache URI by taking the part after "://",
// trimming surrounding slashes, and prepending "/".
//
// Examples:
//
//	"pvc://model-cache"          → "/model-cache"
//	"pvc:///model-cache"         → "/model-cache"
//	"hostpath:///tmp/cache"      → "/tmp/cache"
//
// This path is used as VolumeMount.MountPath for both the downloader init
// container and the inference engine containers.  It is NOT the PVC claim name;
// use GetPVCClaimName for that.
func GetCachePath(path string) string {
	if path == "" {
		return ""
	}

	// Parse the URI robustly rather than using manual string splitting
	u, err := url.ParseRequestURI(path)
	if err != nil || u.Scheme == "" {
		return ""
	}

	// Reconstruct the path after the scheme (e.g. for pvc://my-cache/path -> my-cache/path)
	s := strings.Trim(u.Host+u.Path, "/")
	if s == "" {
		return ""
	}

	return "/" + s
}

// GetPVCClaimName extracts the bare PVC name from a "pvc://" cache URI, trimming
// surrounding slashes so malformed inputs like "pvc:///my-pvc" still yield a
// valid Kubernetes resource name (which cannot contain slashes).
func GetPVCClaimName(uri string) string {
	return strings.Trim(strings.TrimPrefix(uri, CacheURIPrefixPVC), "/")
}

func getVolumeName(backendName string) string {
	return backendName + "-weights"
}

// loadModelServingTemplate loads and processes the template file.
func loadModelServingTemplate(templatePath string, data *map[string]interface{}) (*workload.ModelServing, error) {
	templateBytes, err := templateFS.ReadFile(templatePath)
	if err != nil {
		return nil, err
	}

	var jsonObj interface{}
	if err = yaml.Unmarshal(templateBytes, &jsonObj); err != nil {
		return nil, fmt.Errorf("YAML template parse failed: %w", err)
	}
	if err = utils.ReplacePlaceholders(&jsonObj, data); err != nil {
		return nil, fmt.Errorf("replace placeholders failed: %v", err)
	}

	replacedJsonBytes, err := json.Marshal(jsonObj)
	if err != nil {
		return nil, fmt.Errorf("JSON parse failed with replaced json bytes: %w", err)
	}

	modelServing := &workload.ModelServing{}
	reader := bytes.NewReader(replacedJsonBytes)
	decoder := yaml.NewYAMLOrJSONDecoder(reader, 1024)
	if err := decoder.Decode(modelServing); err != nil {
		return nil, fmt.Errorf("model serving parse json failed : %w", err)
	}

	return modelServing, nil
}

func buildEngineEnvVars(backend *workload.ModelBackend, additionalEnvs ...corev1.EnvVar) []corev1.EnvVar {
	standardEnvs := []corev1.EnvVar{
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			},
		},
		{
			Name: "NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
			},
		},
		{Name: "VLLM_USE_V1", Value: "1"},
		{
			Name: "REDIS_HOST",
			ValueFrom: &corev1.EnvVarSource{
				ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "redis-config"},
					Key:                  "REDIS_HOST",
					Optional:             &[]bool{true}[0],
				},
			},
		},
		{
			Name: "REDIS_PORT",
			ValueFrom: &corev1.EnvVarSource{
				ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "redis-config"},
					Key:                  "REDIS_PORT",
					Optional:             &[]bool{true}[0],
				},
			},
		},
		{
			Name: "REDIS_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "redis-secret"},
					Key:                  "REDIS_PASSWORD",
					Optional:             &[]bool{true}[0],
				},
			},
		},
	}
	return append(append(append([]corev1.EnvVar(nil), backend.Env...), standardEnvs...), additionalEnvs...)
}
