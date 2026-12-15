# Migrating from ModelBooster

:::warning Deprecated in v1.1
`ModelBooster` is deprecated as of Kthena v1.1 and will be removed no earlier than Kthena v1.5.
Migrate existing workloads to standalone `ModelServing`, `ModelServer`, and `ModelRoute` resources.
Follow [the deprecation tracking issue](https://github.com/volcano-sh/kthena/issues/1706) and [the original discussion](https://github.com/volcano-sh/kthena/issues/1679) for milestones and rationale.
:::

## Overview

`ModelBooster` is a convenience wrapper that generates and reconciles three independent Kthena resources:

- **`ModelServing`** (`workload.serving.volcano.sh/v1alpha1`): manages ServingGroups, Roles, and inference Pods.
- **`ModelServer`** (`networking.serving.volcano.sh/v1alpha1`): discovers inference Pods, configures engine ports, PD grouping, KV connector settings, and traffic policy.
- **`ModelRoute`** (`networking.serving.volcano.sh/v1alpha1`): routes incoming model requests to the target `ModelServer`.

Because `ModelBooster` does not sit in the inference traffic path, you can migrate running workloads in place **without restarting Pods or dropping traffic**, or convert static manifests offline for GitOps workflows.

## 1. Discover Existing ModelBooster Resources

List all `ModelBooster` resources across the cluster:

```bash
kubectl get modelboosters.workload.serving.volcano.sh --all-namespaces
```

## 2. Child Resource Inventory and OwnerReference Hierarchy

Every reconciled `ModelBooster` creates the following child resources in the same namespace:

| Child Kind | Generated Name | Controller `ownerReference` | Key Generated Labels |
| :--- | :--- | :--- | :--- |
| `ModelServing` | `<model.name>-<backend.name>` | `ModelBooster/<model.name>` (`controller: true`, `blockOwnerDeletion: true`) | `workload.serving.volcano.sh/managed-by`, `model-name`, `backend-name`, `revision`, `model-uid` |
| `ModelServer` | `<model.name>-<backend.name>` | `ModelBooster/<model.name>` (`controller: true`, `blockOwnerDeletion: true`) | `workload.serving.volcano.sh/managed-by`, `model-name`, `backend-name`, `revision`, `model-uid` |
| `ModelRoute` | `<model.name>` | `ModelBooster/<model.name>` (`controller: true`, `blockOwnerDeletion: true`) | `workload.serving.volcano.sh/managed-by`, `model-name`, `backend-name`, `revision`, `model-uid` |

```mermaid
flowchart TD
    MB["ModelBooster (metadata.name)"] -->|ownerReference| MS["ModelServing (model-backend)"]
    MB -->|ownerReference| MSV["ModelServer (model-backend)"]
    MB -->|ownerReference| MR["ModelRoute (model)"]
    MS -->|ownerReference| Pods["Inference Pods"]
```

:::danger Do not run plain `kubectl delete modelbooster` before detaching children
Because `ModelServing`, `ModelServer`, and `ModelRoute` carry a Kubernetes `ownerReference` pointing to the `ModelBooster`, running `kubectl delete modelbooster <name>` with default cascading deletion will trigger Kubernetes garbage collection and **delete the `ModelServing`, its inference Pods, the `ModelServer`, and the `ModelRoute`**.
:::

## 3. Zero-Downtime In-Place Migration (Running Workloads)

In-place migration detaches the existing `ModelServing`, `ModelServer`, and `ModelRoute` from the `ModelBooster` while leaving their `spec` untouched so no Pods are restarted and Kthena Router keeps routing to the existing Pods.

:::important Keep Pod selector labels unchanged during in-place migration
For `ModelBooster`-generated workloads, `ModelServer.spec.workloadSelector.matchLabels` selects Pods using `workload.serving.volcano.sh/model-uid: <model.uid>`, which is also stamped on the running Pods via `ModelServing`'s Pod template labels.
In-place detachment removes `workload.serving.volcano.sh/*` labels from the top-level `metadata.labels` of `ModelServing`, `ModelServer`, and `ModelRoute`, while leaving Pod template labels and `ModelServer.spec.workloadSelector` unchanged so existing Pods remain routable without a rollout.
:::

### Option A: Using the Kthena CLI (Recommended)

The `kthena migrate model-booster` command is idempotent, preserves user-defined labels and annotations from the `ModelBooster`, and never mutates workload `spec` fields during live detachment.

1. Preview the detachment plan:

   ```bash
   kthena migrate model-booster <MODEL_BOOSTER_NAME> -n <NAMESPACE> --dry-run
   ```

2. Detach child resources without deleting the `ModelBooster` yet:

   ```bash
   kthena migrate model-booster <MODEL_BOOSTER_NAME> -n <NAMESPACE>
   ```

3. Verify that no child resource still references the `ModelBooster` and that traffic continues normally:

   ```bash
   kubectl get modelserving,modelserver,modelroute -n <NAMESPACE> \
     -o custom-columns=KIND:.kind,NAME:.metadata.name,OWNERS:.metadata.ownerReferences
   ```

4. Delete the old `ModelBooster` using orphan propagation (or re-run the CLI with `--delete-model-booster`):

   ```bash
   kubectl delete modelbooster <MODEL_BOOSTER_NAME> -n <NAMESPACE> --cascade=orphan
   ```

   Or combine steps 2 and 4 in a single idempotent command:

   ```bash
   kthena migrate model-booster <MODEL_BOOSTER_NAME> -n <NAMESPACE> --delete-model-booster
   ```

### Option B: Manual `kubectl` Detachment

If you prefer not to use the `kthena` CLI:

1. Remove `metadata.ownerReferences` and the ModelBooster controller labels from each child resource (keep any unrelated `ownerReferences` if you use GitOps controllers such as Argo CD):

   ```bash
   export NS=<NAMESPACE>
   export MB=<MODEL_BOOSTER_NAME>
   export CHILD=<MODEL_BOOSTER_NAME>-<BACKEND_NAME>

   for res in "modelserving/${CHILD}" "modelserver/${CHILD}" "modelroute/${MB}"; do
     kubectl patch "${res}" -n "${NS}" --type=merge -p '{
       "metadata": {
         "ownerReferences": null,
         "labels": {
           "workload.serving.volcano.sh/managed-by": null,
           "workload.serving.volcano.sh/model-name": null,
           "workload.serving.volcano.sh/backend-name": null,
           "workload.serving.volcano.sh/revision": null,
           "workload.serving.volcano.sh/model-uid": null
         }
       }
     }'
   done
   ```

2. Verify `metadata.ownerReferences` is empty on all three resources, then delete the `ModelBooster` with `--cascade=orphan`:

   ```bash
   kubectl delete modelbooster "${MB}" -n "${NS}" --cascade=orphan
   ```

## 4. Offline Manifest Conversion (GitOps / Fresh Rollout)

To convert existing `ModelBooster` YAML files into clean, standalone `ModelServing`, `ModelServer`, and `ModelRoute` manifests:

```bash
kthena migrate model-booster -f examples/model-booster/Qwen2.5-0.5B-Instruct.yaml -o migrated.yaml
```

You can also pipe YAML from stdin using `-f -`:

```bash
cat my-model-booster.yaml | kthena migrate model-booster -f - > migrated.yaml
```

Offline conversion:

- Strips all `ModelBooster` `ownerReferences` and `workload.serving.volcano.sh/*` controller labels.
- Preserves user-defined `metadata.labels` and `metadata.annotations` (excluding `kubectl.kubernetes.io/last-applied-configuration`).
- Replaces the `ModelBooster` UID selector in `ModelServer.spec.workloadSelector.matchLabels` with `modelserving.volcano.sh/name: <modelServing.name>`.
- Produces deterministic, idempotent multi-document YAML ready for review and version control.

## 5. Complete `ModelBoosterSpec` Field Mapping

### Top-Level `ModelBoosterSpec`

| `ModelBooster` Field | Target Resource & Field | Notes |
| :--- | :--- | :--- |
| `metadata.name` | `ModelRoute.metadata.name`; prefix of `ModelServing` / `ModelServer` (`<name>-<backend.name>`) | Also default `ModelRoute.spec.modelName` when `spec.name` is empty. |
| `metadata.namespace` | `metadata.namespace` on all three resources | Must match across `ModelServing`, `ModelServer`, and `ModelRoute`. |
| `metadata.labels` / `annotations` | `metadata.labels` / `annotations` on all three resources | Preserved by `kthena migrate model-booster` (controller labels excluded). |
| `spec.name` | `ModelRoute.spec.modelName` | Client-facing model name used for routing lookup. Falls back to `metadata.name`. |
| `spec.owner` | No direct CRD field | Preserve as a label or annotation (for example `owner: <value>`) if needed. |
| `spec.modelMatch` | `ModelRoute.spec.rules[0].modelMatch` | Copied directly to the default route rule. |
| `spec.backend` | Expands into `ModelServing`, `ModelServer`, and `ModelRoute.spec.rules[0].targetModels[0]` | See backend and worker tables below. |

### `spec.backend` (`ModelBackend`)

| `ModelBackend` Field | Target Resource & Field | Notes |
| :--- | :--- | :--- |
| `name` | Suffix of `ModelServing.metadata.name`, `ModelServer.metadata.name`, and `ModelRoute.spec.rules[0].targetModels[0].modelServerName` | Format: `<model.name>-<backend.name>`. |
| `type` | `ModelServer.spec.inferenceEngine` and `ModelServing` role layout | `vLLM` -> single `leader` role; `vLLMDisaggregated` -> `prefill` and `decode` roles + `ModelServer.spec.workloadSelector.pdGroup`. |
| `modelURI` | Downloader `initContainer` `--source` argument + model path passed to engine `--model` | See [Downloader Guide](./downloader.md). |
| `cacheURI` | `ModelServing` Pod `volumes` / `volumeMounts` (`pvc://` -> PVC, `hostpath://` -> HostPath, empty -> `emptyDir`) | Mounted in both the downloader `initContainer` and engine container. |
| `envFrom` | `envFrom` on the downloader `initContainer` and `runtime` sidecar container | Supply secrets/configmaps directly in container specs. |
| `env` | Container `env` plus special runtime/downloader controls | See special environment variables table below. |
| `replicas` | `ModelServing.spec.replicas` | Number of ServingGroups. |
| `schedulerName` | `ModelServing.spec.schedulerName` | For example `volcano`. |
| `runtimeClassName` | `ModelServing` Pod `spec.runtimeClassName` on entry and worker templates | Set per role template. |
| `workers` | `ModelServing.spec.template.roles[*]` and `ModelServer` port / KV connector settings | See worker mapping table below. |

### Special `spec.backend.env` Variables

| Environment Variable | Target Configuration |
| :--- | :--- |
| `ENDPOINT`, `HF_ENDPOINT`, `MS_TOKEN`, `MS_REVISION` | `env` on the downloader `initContainer`. |
| `RUNTIME_PORT` (default `8100`) | `runtime` sidecar container `--port`, `containerPort`, and readiness probe port. |
| `RUNTIME_URL` (default `http://localhost:<enginePort>`) | `runtime` sidecar `--engine-base-url`. |
| `RUNTIME_METRICS_PATH` (default `/metrics`) | `runtime` sidecar `--engine-metrics-path`. |
| `KTHENA_SKIP_ENGINE_DEPENDENCY_INSTALL` | No longer needed when your engine container command and image are declared explicitly. |

### `spec.backend.workers[*]` (`ModelWorker`)

| `ModelWorker` Field | Target Resource & Field | Notes |
| :--- | :--- | :--- |
| `type` | `ModelServing.spec.template.roles[*].name` | `server` -> `leader`; `prefill` -> `prefill`; `decode` -> `decode`. |
| `image` | Engine container `image` in `entryTemplate` (and `workerTemplate` when `pods > 1`) | Explicitly set on each container. |
| `replicas` | `ModelServing.spec.template.roles[*].replicas` and `gangPolicy.minRoleReplicas[<role>]` | Role instance count per ServingGroup. |
| `pods` | `ModelServing.spec.template.roles[*].workerReplicas` (`max(pods - 1, 0)`) | When `pods > 1`, declare `workerTemplate` and enable the `headless-service` plugin on `ModelServing`. |
| `resources` | Engine container `resources` | Set on entry and worker containers. |
| `affinity` | Role Pod `spec.affinity` | Set on `entryTemplate` (and `workerTemplate` if used). |
| `tolerations` | Role Pod `spec.tolerations` | Set on `entryTemplate` (and `workerTemplate` if used). |
| `config` | Engine container CLI arguments (`--<key> <value>`) | Also controls derived fields: `port` -> `ModelServer.spec.workloadPort.port` (default `8000`); `served-model-name` -> `ModelServer.spec.model`; `kv-transfer-config` -> `ModelServer.spec.kvConnector`. |

## 6. Before-and-After YAML Examples

### Standard vLLM Deployment

#### Before (`ModelBooster`)

```yaml
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: ModelBooster
metadata:
  name: demo
  namespace: default
spec:
  backend:
    name: backend1
    type: vLLM
    modelURI: hf://Qwen/Qwen2.5-0.5B-Instruct
    cacheURI: hostpath://tmp/cache
    replicas: 1
    workers:
      - type: server
        image: vllm/vllm-openai-cpu:latest
        replicas: 1
        pods: 1
        config:
          served-model-name: Qwen2.5-0.5B-Instruct
          max-model-len: 2048
        resources:
          limits:
            cpu: "4"
            memory: 8Gi
```

#### After (`ModelServing` + `ModelServer` + `ModelRoute`)

```yaml
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: ModelServing
metadata:
  name: demo-backend1
  namespace: default
spec:
  replicas: 1
  template:
    restartGracePeriodSeconds: 60
    roles:
      - name: leader
        replicas: 1
        workerReplicas: 0
        entryTemplate:
          spec:
            volumes:
              - name: cache-volume
                hostPath:
                  path: /tmp/cache
                  type: DirectoryOrCreate
            initContainers:
              - name: demo-model-downloader
                image: ghcr.io/volcano-sh/downloader:latest
                args:
                  - --source
                  - hf://Qwen/Qwen2.5-0.5B-Instruct
                  - --output-dir
                  - /tmp/cache/Qwen2.5-0.5B-Instruct
                volumeMounts:
                  - name: cache-volume
                    mountPath: /tmp/cache
            containers:
              - name: engine
                image: vllm/vllm-openai-cpu:latest
                command:
                  - python3
                  - -m
                  - vllm.entrypoints.openai.api_server
                  - --model
                  - /tmp/cache/Qwen2.5-0.5B-Instruct
                  - --served-model-name
                  - Qwen2.5-0.5B-Instruct
                  - --max-model-len
                  - "2048"
                ports:
                  - containerPort: 8000
                resources:
                  limits:
                    cpu: "4"
                    memory: 8Gi
                volumeMounts:
                  - name: cache-volume
                    mountPath: /tmp/cache
                readinessProbe:
                  httpGet:
                    path: /health
                    port: 8000
                  initialDelaySeconds: 60
                  periodSeconds: 5
---
apiVersion: networking.serving.volcano.sh/v1alpha1
kind: ModelServer
metadata:
  name: demo-backend1
  namespace: default
spec:
  model: Qwen2.5-0.5B-Instruct
  inferenceEngine: vLLM
  workloadSelector:
    matchLabels:
      modelserving.volcano.sh/name: demo-backend1
  workloadPort:
    port: 8000
  trafficPolicy:
    retry:
      attempts: 5
      retryInterval: 0s
---
apiVersion: networking.serving.volcano.sh/v1alpha1
kind: ModelRoute
metadata:
  name: demo
  namespace: default
spec:
  modelName: demo
  rules:
    - name: default
      targetModels:
        - modelServerName: demo-backend1
```

### Prefill-Decode (PD) Disaggregated Deployment

For `type: vLLMDisaggregated`, declare two roles (`prefill` and `decode`) in `ModelServing`, configure `pdGroup` and `kvConnector` in `ModelServer`, and point `ModelRoute` at that `ModelServer`. See the complete [ModelServing vLLM PD Disaggregation guide](./prefill-decode-disaggregation/modelserving-vllm-pd-disaggregation.md) or convert your existing manifest directly with `kthena migrate model-booster -f <your-pd-modelbooster.yaml>`.

Key PD-specific `ModelServer` fields generated from `ModelBooster`:

```yaml
spec:
  workloadSelector:
    matchLabels:
      modelserving.volcano.sh/name: <model>-<backend>
    pdGroup:
      groupKey: modelserving.volcano.sh/group-name
      prefillLabels:
        modelserving.volcano.sh/role: prefill
      decodeLabels:
        modelserving.volcano.sh/role: decode
  kvConnector:
    type: nixl # or mooncake / lmcache, derived from worker kv-transfer-config
```

## 7. Autoscaling Migration

`AutoscalingPolicy` targets `ModelServing` directly (not `ModelBooster`). After detaching your `ModelServing` (or converting manifests offline), create or update your `AutoscalingPolicy` to reference the `ModelServing` name (`<model.name>-<backend.name>`):

```yaml
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: AutoscalingPolicy
metadata:
  name: demo-autoscale
  namespace: default
spec:
  tolerancePercent: 10
  metrics:
    - name: kthena:num_requests_waiting
      targetValue: "10"
  homogeneousTarget:
    target:
      targetRef:
        kind: ModelServing
        name: demo-backend1
      metricSources:
        kthena:num_requests_waiting:
          metricSourceType: Pod
    minReplicas: 1
    maxReplicas: 4
```

See the [Kthena Autoscaler guide](./autoscaler.md) for homogeneous, heterogeneous, and PD-disaggregated autoscaling options.

## 8. Behaviors Without a Direct 1:1 Field Replacement

The following `ModelBooster` conveniences are intentionally explicit in `ModelServing`:

- **Model downloader `initContainer`**: `ModelBooster` synthesizes a downloader `initContainer` from `modelURI` and `cacheURI`. In `ModelServing`, declare the downloader `initContainer` and cache volume explicitly (see [Downloader Guide](./downloader.md)).
- **Runtime sidecar**: `ModelBooster` injects the `kthena-runtime` sidecar container automatically. In `ModelServing`, add the `runtime` container to your Pod template when you need normalized engine metrics, KV-cache event publishing, or LoRA management (see [Runtime Guide](./runtime.md)).
- **Startup `pip install` for KV connectors**: `ModelBooster` wraps the vLLM command with `pip install` for `MooncakeConnector`/`NixlConnector` on GPU pods unless `KTHENA_SKIP_ENGINE_DEPENDENCY_INSTALL=true`. With `ModelServing`, bake dependencies into your container image or specify the startup command explicitly.
- **Multi-node Ray bootstrapping**: `ModelBooster` translates `pods > 1` into `workerTemplate`, `headless-service` plugin registration, and Ray leader/worker shell commands. Declare these explicitly in `ModelServing` (see [Multi-Node Inference](./multi-node-inference.md) and [Plugin Framework](./modelserving-plugin-framework.md)).
- **Immutable `plugins` on legacy `ModelServing` children**: If an existing `ModelBooster`-created `ModelServing` predates the opt-in `headless-service` plugin, its `spec.plugins` field is immutable. In-place detachment preserves the running workload, while adopting `headless-service` later requires creating a new `ModelServing` and cutting traffic over via `ModelRoute`.

## 9. Status and Condition Differences

| Aspect | `ModelBooster` (Deprecated) | Replacement Resources |
| :--- | :--- | :--- |
| Readiness conditions | `Initialized`, `Active`, `Failed` on `ModelBooster.status.conditions` | `ModelServing.status.conditions` (`Available`, `Progressing`, `UpdateInProgress`) plus `replicas`, `availableReplicas`, `currentReplicas`, and `updatedReplicas`. |
| Generation tracking | `ModelBooster.status.observedGeneration` | `ModelServing.status.observedGeneration`. |
| Routing and discovery health | Implicitly hidden behind `ModelBooster` reconcile errors | Inspect `ModelServer` and `ModelRoute` directly with `kubectl get/describe` and `kthena get/describe`. |

## 10. Recovery from an Interrupted Migration and Rollback

### Recovering an Interrupted Migration

If migration stops after detaching only some of the child resources:

- **Controller safety**: Once a child resource's `ModelBooster` `ownerReference` is removed, `ModelBoosterController` treats that resource as detached and will **not** overwrite it, delete it, or re-attach `ownerReferences`.
- **Resume safely**: Re-run `kthena migrate model-booster <NAME> -n <NAMESPACE>` (with `--delete-model-booster` when ready). Already-detached resources are reported as `already-detached` and skipped cleanly.
- **Verify before deleting**: Confirm that none of `ModelServing`, `ModelServer`, or `ModelRoute` still list the `ModelBooster` in `metadata.ownerReferences`, then delete the `ModelBooster` with `--cascade=orphan`.

### Rollback Behavior

- **Before deleting the `ModelBooster`**: If you ran `kthena migrate model-booster --dry-run`, nothing changed. If you already detached the children and have not deleted the `ModelBooster`, your live `ModelServing`, `ModelServer`, and `ModelRoute` are already running independently—no rollback is required to keep serving traffic.
- **Restoring a `ModelBooster` YAML**: Keep a backup copy (`kubectl get modelbooster <NAME> -n <NAMESPACE> -o yaml > backup-modelbooster.yaml`) before deleting the `ModelBooster`. Because the detached children keep the same resource names, re-applying the backed-up `ModelBooster` will not overwrite detached children until you intentionally re-adopt or replace them with a fresh rollout.
