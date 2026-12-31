# Model Deployment

## ModelBooster deprecation

:::warning Deprecated in v1.1
ModelBooster is deprecated in v1.1; use ModelServing, ModelServer, and ModelRoute. Removal is no earlier than v1.5.
:::

For new deployments, create and manage `ModelServing`, `ModelServer`, and `ModelRoute` directly. Start with the [ModelServing quick start](../getting-started/quick-start.md#modelserving) or the complete [vLLM prefill-decode guide](./prefill-decode-disaggregation/modelserving-vllm-pd-disaggregation.md). Configure autoscaling separately when needed; see the [autoscaling guide](./autoscaler.md).

ModelBooster remains available and its controller remains enabled by default in v1.1. The ModelBooster examples below are retained for existing users. Deprecation does not require deleting existing resources: deleting a ModelBooster can also delete its generated resources through Kubernetes owner references.

The earliest removal version is a lower bound, not a scheduled removal date. Follow [the deprecation tracking issue](https://github.com/volcano-sh/kthena/issues/1706) for migration work and future disabling and removal milestones; see [the original discussion](https://github.com/volcano-sh/kthena/issues/1679) for the rationale.

## Choose a ModelServing replica identity

Set `spec.replicaIdentity` when creating a ModelServing. This choice applies to ServingGroups and to Role instances within each group. It stays fixed across upgrades, template changes, and scaling to zero.

| Choice | When to use it | What happens during a rollout |
| --- | --- | --- |
| `Index` (default) | Existing workloads, LeaderWorkerSet integration, or clients that need fixed replica numbers | `partition` protects positions below the specified index. Temporary surge replicas can be retired to restore those positions. |
| `Hash` | New services that can discover interchangeable replicas by label | A replacement gets a new identity. A Ready replica started with surge capacity can stay in service. Increasing `partition` during a rollout can actively restore the previous stable version. |

With Hash, ModelServing manages Pods directly. It creates no Deployment or ReplicaSet. Use the `modelserving.volcano.sh/group-name` and `modelserving.volcano.sh/role-id` labels for identity. Pod names and DNS addresses can change on replacement. The entry Pod still has rank 0 and workers have ranks 1 through `workerReplicas`. The `/scale` selector uses one representative entry per group. During a change of representative, the group can briefly have no sample.

### Upgrade a cluster that uses Index

1. Keep clients from requesting Hash during the upgrade. An older CRD can discard the field, and the old webhook cannot enforce the new creation setting. Install the new controller manager and validating webhooks with `workload.controllerManager.webhook.enabled=true` and `workload.controllerManager.webhook.allowHashCreation=false`. This pauses new Hash objects once the new webhook is serving. Existing objects continue to reconcile.
2. Confirm that every old writer has stopped. The chart enables leader election by default. Check the holder of the `lease.kthena.controller-manager` Lease in the release namespace. The manager ServiceAccount needs `get`, `create`, and `update` on Leases. If the previous deployment ran without election, complete the upgrade with one manager before adding replicas. A single-replica deployment uses `Recreate` to stop the previous writer first. Expect a brief pause in webhook admission and reconciliation during that handoff. Running multiple managers requires leader election. An explicit `--leader-elect=false` in `workload.controllerManager.image.args` is supported only with one manager.
3. Review the live ModelServing CRD and the new definition in `charts/kthena/charts/workload/crds/`. Helm can own `.spec.versions` on an existing installation. Resolve any ownership conflicts with the CRD maintainer before applying the update. Verify that the server reports Index for an existing service, that its Pod UIDs are unchanged after the upgrade, and that a Hash creation dry run is rejected by the creation gate. Then set `workload.controllerManager.webhook.allowHashCreation=true`.

Keep the CRD, controller managers and validating webhooks at a compatible version while Hash objects exist, including services scaled to zero. With the manager webhook disabled, the controller leaves Hash workloads untouched because it cannot trust their recovery metadata. Keep the webhook enabled even when eviction protection is off. Restrict use of the `kthena-controller-manager` ServiceAccount in the release namespace to the manager. Its identity authorizes writes to Hash status, child identities, revision history, eviction reservations, and deletion markers.

The manager checks its webhook configuration flag at startup. If the validating webhook configuration is removed or bypassed, stop reconciliation and check managed objects against a trusted snapshot before resuming. A matching UID alone cannot authenticate changes made during an admission outage.

Verify that the server returns `Hash` on a dry run and after creation. When updating a Hash object, preserve `spec.replicaIdentity` in any full-object replacement. Leave the identity, rank, revision, and scale representative labels, the owner references of child objects, and the spec of the PodGroups of a Hash service to the controller.

### Try a partitioned Hash rollout

Run this [three-group example](https://github.com/volcano-sh/kthena/blob/main/examples/model-serving/hash-rollout.yaml) from the repository root in a test namespace. It uses nginx and the default Kubernetes scheduler. For a model server, configure the readiness probe to succeed only when the model can handle requests.

```bash
kubectl create --dry-run=server -f examples/model-serving/hash-rollout.yaml -o jsonpath='{.spec.replicaIdentity}{"\n"}'
kubectl create -f examples/model-serving/hash-rollout.yaml -o jsonpath='{.spec.replicaIdentity}{"\n"}'
kubectl wait --for=condition=Available modelserving/hash-rollout --timeout=2m
```

All three groups start with the initial image, even with `partition: 1`, because there is no previous stable version. Change the image to start the rollout.

```bash
kubectl patch modelserving hash-rollout --type=json -p='[{"op":"replace","path":"/spec/template/roles/0/entryTemplate/spec/containers/0/image","value":"nginx:alpine"}]'
kubectl wait --for=jsonpath='{.status.updatedReplicas}'=2 modelserving/hash-rollout --timeout=2m
kubectl wait --for=condition=Available modelserving/hash-rollout --timeout=2m
kubectl get pods -l modelserving.volcano.sh/name=hash-rollout -o 'custom-columns=NAME:.metadata.name,UID:.metadata.uid,IMAGE:.spec.containers[0].image'
```

At the partition stop, one group runs the stable image and two run the new image. Check for `UpdateInProgress=False` with reason `PartitionReached`. The controller can start one extra group and waits for a replacement to become Ready before retiring an old group. A terminating group still uses capacity.

Raise the partition to two to roll one group back. Check the images again, then lower the partition to zero to finish the rollout.

```bash
kubectl patch modelserving hash-rollout --type=merge -p='{"spec":{"rolloutStrategy":{"rollingUpdateConfiguration":{"partition":2}}}}'
kubectl wait --for=jsonpath='{.status.updatedReplicas}'=1 modelserving/hash-rollout --timeout=2m
kubectl wait --for=condition=Available modelserving/hash-rollout --timeout=2m
kubectl get pods -l modelserving.volcano.sh/name=hash-rollout -o 'custom-columns=NAME:.metadata.name,UID:.metadata.uid,IMAGE:.spec.containers[0].image'
kubectl patch modelserving hash-rollout --type=merge -p='{"spec":{"rolloutStrategy":{"rollingUpdateConfiguration":{"partition":0}}}}'
kubectl wait --for=jsonpath='{.status.updatedReplicas}'=3 modelserving/hash-rollout --timeout=2m
kubectl wait --for=condition=Available modelserving/hash-rollout --timeout=2m
kubectl get modelserving hash-rollout -o yaml
```

Once the new version is fully Ready and `status.currentRevision` equals `status.updateRevision`, it becomes the stable version. Raising the partition then keeps that version. To restore an older version, submit its template again with partition zero. Scaling to zero preserves the last stable revision. Delete the example with `kubectl delete modelserving hash-rollout` when finished.

For `RoleRollingUpdate`, put `partition`, `maxSurge`, and `maxUnavailable` directly on each Role in `spec.template.roles[]`. Each group applies the counts independently. A group with a mix of stable and updated instances can be available while contributing to neither whole-group version count. When one Role completes its update across all groups before another, `status.roleCurrentRevisions` records its new stable revision.

After a controller restart, a retained replica with missing ranks has unknown prior state and falls back to `spec.recoveryPolicy` once desired quotas and planned operations are applied: `RoleRecreate` (default) recreates the affected Role instance, `ServingGroupRecreate` recreates the degraded ServingGroup, and `None` refills only the missing ranks in place. Use `recoveryPolicy: None` only with applications that can accept a replacement worker under the surviving instance's identity.

## ModelBooster vs ModelServing Deployment Approaches

Kthena recommends the **ModelServing approach** for new LLM inference workloads. The **ModelBooster approach** is deprecated and remains documented for existing users.

### Deployment Approach Comparison

| Deployment Method | Manually Created CRDs                 | Automatically Managed Components      | Use Case                                     |
|-------------------|---------------------------------------|---------------------------------------|----------------------------------------------|
| **ModelBooster (deprecated)** | ModelBooster                          | ModelServing, ModelServer, ModelRoute | Existing ModelBooster deployments             |
| **ModelServing**  | ModelServing, ModelServer, ModelRoute | Pod Management                        | Recommended for new deployments               |

### ModelBooster Approach

**Advantages:**

- Simplified configuration with built-in disaggregation support optimized for AI accelerators
- Automatic KV cache transfer configuration using accelerator-optimized protocols
- Integrated support for major accelerators (e.g., NVIDIA GPUs, Huawei Ascend NPUs) with automatic resource allocation
- Streamlined deployment process with hardware-specific optimizations
- Built-in communication backend configuration (e.g., NCCL, HCCL)

**Automatically Managed Components:**

- ModelServing (automatically created and managed for workload orchestration)
- ModelServer (automatically created and managed with hardware awareness)
- ModelRoute (automatically created and managed)
- AutoscalingPolicy and Binding (automatically created when `autoscalingPolicy` is defined in ModelBooster spec)
- Inter-service communication configuration (backend-optimized)
- Load balancing and routing for AI workloads
- Accelerator resource scheduling and allocation

**User Only Needs to Create:**

- ModelBooster CRD with accelerator resource specifications

### ModelServing Approach

**Advantages:**

- Fine-grained control over accelerator container configuration
- Support for init containers and complex volume mounts for device drivers
- Detailed environment variable configuration for hardware-specific settings
- Flexible accelerator resource allocation (e.g., `nvidia.com/gpu`, `huawei.com/ascend-1980`)
- Custom network interface configuration for communication backends

**Manually Created Components:**

- ModelServing CRD with accelerator resource specifications
- ModelServer CRD with hardware-aware workload selection
- ModelRoute CRD for AI service routing
- AutoscalingPolicy and Binding CRDs (if autoscaling is required)
- Manual inter-service communication configuration (e.g., NCCL/HCCL settings)

**Networking Components:**

- **ModelServer** - Manages inter-service communication and load balancing for AI workloads
- **ModelRoute** - Provides request routing and traffic distribution to AI services
- **Supported KV Connector Types** - nixl, mooncake, lmcache (optimized for accelerator communication)
- **Communication Backend Integration** - Libraries (e.g., NCCL, HCCL) for accelerator-to-accelerator communication

### Selection Guidance

- **Recommended: Use ModelServing Approach** - Manage `ModelServing`, `ModelServer`, and `ModelRoute` directly for new deployments.
- **ModelBooster Approach (deprecated)** - Retained for existing deployments during the deprecation period.

## Model Booster Examples

The following deprecated ModelBooster examples are retained for existing users. For new deployments, use the [ModelServing quick start](../getting-started/quick-start.md#modelserving).

### Aggregated Deployment

This example shows a standard aggregated deployment where prefill and decode phases run on the same instance.

<details>
<summary>
<b>Qwen2.5-Coder-32B-Instruct.yaml</b>
</summary>

```yaml
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: ModelBooster
metadata:
  annotations:
    api.kubernetes.io/name: example
  name: qwen25
spec:
  name: qwen25-coder-32b
  owner: example
  backend:
    name: "qwen25-coder-32b-server"
    type: "vLLM"
    modelURI: s3://kthena/Qwen/Qwen2.5-Coder-32B-Instruct
    cacheURI: hostpath://cache/
    envFrom:
      - secretRef:
          name: your-secrets
    env:
      - name: "RUNTIME_PORT"  # default 8100
        value: "8200"
      - name: "RUNTIME_URL"   # default http://localhost:8000/metrics
        value: "http://localhost:8100/metrics"
    replicas: 1
    workers:
      - type: server
        image: openeuler/vllm-ascend:latest
        replicas: 1
        pods: 1
        resources:
          limits:
            cpu: "8"
            memory: 96Gi
            huawei.com/ascend-1980: "2"
          requests:
            cpu: "1"
            memory: 96Gi
            huawei.com/ascend-1980: "2"
```

</details>

### Disaggregated Deployment

This example demonstrates a disaggregated deployment where prefill and decode phases are separated into different worker pools, optimized for performance.

<details>
<summary>
<b>prefill-decode-disaggregation.yaml</b>
</summary>

```yaml
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: ModelBooster
metadata:
  name: deepseek-v2-lite
  namespace: dev
spec:
  name: deepseek-v2-lite
  owner: example
  backend:
    name: deepseek-v2-lite
    type: vLLMDisaggregated
    modelURI: hf://deepseek-ai/DeepSeek-V2-Lite
    cacheURI: hostpath://mnt/cache/
    replicas: 1
    workers:
      - type: prefill
        image: ghcr.io/volcano-sh/kthena-engine:vllm-ascend_v0.10.1rc1_mooncake_v0.3.5
        replicas: 1
        pods: 1
        resources:
          limits:
            cpu: "8"
            memory: 64Gi
            huawei.com/ascend-1980: "4"
          requests:
            cpu: "8"
            memory: 64Gi
            huawei.com/ascend-1980: "4"
        config:
          served-model-name: "deepseek-ai/DeepSeekV2"
          tensor-parallel-size: 2
          max-model-len: 8192
          gpu-memory-utilization: 0.8
          max-num-batched-tokens: 8192
          trust-remote-code: ""
          enforce-eager: ""
          kv-transfer-config: |
            {"kv_connector": "MooncakeConnector",
              "kv_buffer_device": "npu",
              "kv_role": "kv_producer",
              "kv_parallel_size": 1,
              "kv_port": "20001",
              "engine_id": "0",
              "kv_rank": 0,
              "kv_connector_module_path": "vllm_ascend.distributed.mooncake_connector",
              "kv_connector_extra_config": {
                "prefill": {
                  "dp_size": 2,
                  "tp_size": 2
                },
                "decode": {
                  "dp_size": 2,
                  "tp_size": 2
                }
              }
            }
      - type: decode
        image: ghcr.io/volcano-sh/kthena-engine:vllm-ascend_v0.10.1rc1_mooncake_v0.3.5
        replicas: 1
        pods: 1
        resources:
          limits:
            cpu: "8"
            memory: 64Gi
            huawei.com/ascend-1980: "4"
          requests:
            cpu: "8"
            memory: 64Gi
            huawei.com/ascend-1980: "4"
        config:
          served-model-name: "deepseek-ai/DeepSeekV2"
          tensor-parallel-size: 2
          max-model-len: 8192
          gpu-memory-utilization: 0.8
          max-num-batched-tokens: 16384
          trust-remote-code: ""
          enforce-eager: ""
          kv-transfer-config: |
            {"kv_connector": "MooncakeConnector",
              "kv_buffer_device": "npu",
              "kv_role": "kv_consumer",
              "kv_parallel_size": 1,
              "kv_port": "20002",
              "engine_id": "1",
              "kv_rank": 1,
              "kv_connector_module_path": "vllm_ascend.distributed.mooncake_connector",
              "kv_connector_extra_config": {
                "prefill": {
                  "dp_size": 2,
                  "tp_size": 2
                },
                "decode": {
                  "dp_size": 2,
                  "tp_size": 2
                }
              }
            }
```

</details>

## Model Serving Examples

Below are examples of ModelServing configurations for different deployment scenarios.

### Headless Service plugin

ModelServing does not create per-Role-replica Headless Services by default. If
entry and worker Pods rely on the generated `ENTRY_ADDRESS` or per-Pod DNS,
enable the built-in plugin when creating the ModelServing:

```yaml
spec:
  plugins:
    - name: headless-service
      type: BuiltIn
```

The plugin maintains two Services for each matching Role instance with a
`workerTemplate`. The Entry Service retains its existing name, selects only the
Entry Pod, and supplies `ENTRY_ADDRESS=<entry-service>.<namespace>`. A separate
discovery Service selects Entry and Worker Pods. Newly created Pods use their
generated Pod name as hostname and the discovery Service as subdomain, allowing
individual member DNS queries before the Pods become Ready. A Pod whose template
already sets `subdomain` keeps its own hostname and subdomain.

Without the plugin, these Services and DNS settings are not created or recovered.
The plugin chain is immutable after creation, including adding the first plugin
to an older object. Existing workloads without the plugin require a new
ModelServing and traffic migration. See [plugin configuration and migration](modelserving-plugin-framework.md#upgrade-and-migration)
for the compatibility boundaries and converter behavior.

### GPU PD Disaggregation

This example demonstrates a disaggregated deployment using NVIDIA GPUs with prefill and decode roles.

<details>
<summary>
<b>gpu-pd-disaggregation.yaml</b>
</summary>

```yaml
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: ModelServing
metadata:
  name: pd-sample
  namespace: default
spec:
  schedulerName: volcano
  replicas: 1
  recoveryPolicy: ServingGroupRecreate
  template:
    restartGracePeriodSeconds: 60
    roles:
      - name: prefill
        replicas: 1
        entryTemplate:
          spec:
            initContainers:
              - name: downloader
                imagePullPolicy: IfNotPresent
                image: ghcr.io/volcano-sh/downloader:latest
                args:
                  - --source
                  - Qwen/Qwen3-8B
                  - --output-dir
                  - /models/Qwen3-8B/
                volumeMounts:
                  - name: models
                    mountPath: /models
            containers:
              - name: prefill
                image: vllm/vllm-openai:v0.13.0
                command: [ "sh", "-c" ]
                args:
                  - |
                    python3 -m vllm.entrypoints.openai.api_server \
                    --host "0.0.0.0" \
                    --port "8000" \
                    --uvicorn-log-level warning \
                    --model /models/Qwen3-8B \
                    --served-model-name qwen3-8B \
                    --kv-transfer-config '{"kv_connector":"NixlConnector","kv_role":"kv_both"}'
                env:
                  - name: PYTHONHASHSEED
                    value: "1047"
                  - name: VLLM_SERVER_DEV_MODE
                    value: "1"
                  - name: VLLM_NIXL_SIDE_CHANNEL_HOST
                    value: "0.0.0.0"
                  - name: VLLM_NIXL_SIDE_CHANNEL_PORT
                    value: "5558"
                  - name: VLLM_WORKER_MULTIPROC_METHOD
                    value: spawn
                  - name: VLLM_ENABLE_V1_MULTIPROCESSING
                    value: "0"
                  - name: GLOO_SOCKET_IFNAME
                    value: eth0
                  - name: NCCL_SOCKET_IFNAME
                    value: eth0
                  - name: NCCL_IB_DISABLE
                    value: "0"
                  - name: NCCL_IB_GID_INDEX
                    value: "7"
                  - name: NCCL_DEBUG
                    value: "INFO"
                  - name: UCX_TLS
                    value: ^gga
                volumeMounts:
                  - name: models
                    mountPath: /models
                    readOnly: true
                  - name: shared-mem
                    mountPath: /dev/shm
                resources:
                  limits:
                    nvidia.com/gpu: 1
                securityContext:
                  capabilities:
                    add:
                      - IPC_LOCK
                readinessProbe:
                  initialDelaySeconds: 5
                  periodSeconds: 5
                  failureThreshold: 3
                  httpGet:
                    path: /health
                    port: 8000
                livenessProbe:
                  initialDelaySeconds: 900
                  periodSeconds: 5
                  failureThreshold: 3
                  httpGet:
                    path: /health
                    port: 8000
            volumes:
              - name: models
                emptyDir: { }
              - name: shared-mem
                emptyDir:
                  sizeLimit: 256Mi
                  medium: Memory
        workerReplicas: 0
      - name: decode
        replicas: 1
        entryTemplate:
          spec:
            initContainers:
              - name: downloader
                imagePullPolicy: IfNotPresent
                image: ghcr.io/volcano-sh/downloader:latest
                args:
                  - --source
                  - Qwen/Qwen3-8B
                  - --output-dir
                  - /models/Qwen3-8B/
                volumeMounts:
                  - name: models
                    mountPath: /models
            containers:
              - name: decode
                image: vllm/vllm-openai:v0.13.0
                command: [ "sh", "-c" ]
                args:
                  - |
                    python3 -m vllm.entrypoints.openai.api_server \
                    --host "0.0.0.0" \
                    --port "8000" \
                    --uvicorn-log-level warning \
                    --model /models/Qwen3-8B \
                    --served-model-name qwen3-8B \
                    --kv-transfer-config '{"kv_connector":"NixlConnector","kv_role":"kv_both"}'
                env:
                  - name: PYTHONHASHSEED
                    value: "1047"
                  - name: VLLM_SERVER_DEV_MODE
                    value: "1"
                  - name: VLLM_NIXL_SIDE_CHANNEL_HOST
                    value: "0.0.0.0"
                  - name: VLLM_NIXL_SIDE_CHANNEL_PORT
                    value: "5558"
                  - name: VLLM_WORKER_MULTIPROC_METHOD
                    value: spawn
                  - name: VLLM_ENABLE_V1_MULTIPROCESSING
                    value: "0"
                  - name: GLOO_SOCKET_IFNAME
                    value: eth0
                  - name: NCCL_SOCKET_IFNAME
                    value: eth0
                  - name: NCCL_IB_DISABLE
                    value: "0"
                  - name: NCCL_IB_GID_INDEX
                    value: "7"
                  - name: NCCL_DEBUG
                    value: "INFO"
                  - name: UCX_TLS
                    value: ^gga
                volumeMounts:
                  - name: models
                    mountPath: /models
                    readOnly: true
                  - name: shared-mem
                    mountPath: /dev/shm
                resources:
                  limits:
                    nvidia.com/gpu: 1
                securityContext:
                  capabilities:
                    add:
                      - IPC_LOCK
                readinessProbe:
                  initialDelaySeconds: 5
                  periodSeconds: 5
                  failureThreshold: 3
                  httpGet:
                    path: /health
                    port: 8000
                livenessProbe:
                  initialDelaySeconds: 900
                  periodSeconds: 5
                  failureThreshold: 3
                  httpGet:
                    path: /health
                    port: 8000
            volumes:
              - name: models
                emptyDir: { }
              - name: shared-mem
                emptyDir:
                  sizeLimit: 256Mi
                  medium: Memory
        workerReplicas: 0
```

</details>

You can find more examples of model booster CR [here](https://github.com/volcano-sh/kthena/tree/main/examples/model-booster), and model serving CR [here](https://github.com/volcano-sh/kthena/tree/main/examples/model-serving).

## ModelBooster URI Semantics

### How `modelURI` and `cacheURI` work together

ModelBooster uses two URI fields to describe **where to fetch a model from** and **where to store it**:

| Field | Role |
|---|---|
| `modelURI` | Source passed to the downloader init container (`--source`) |
| `cacheURI` | Storage volume mounted into every pod; the model is written here |

The downloader writes files to a hashed sub-directory under the `cacheURI` mount point:

```
model path = GetCachePath(cacheURI) + "/" + MD5(modelURI)
```

For example, with `cacheURI: pvc://model-cache` and `modelURI: hf://Qwen/Qwen2.5-7B`:

- The PVC `model-cache` is mounted at `/model-cache` in every pod.
- The downloader writes files to `/model-cache/<md5-of-modelURI>/`.
- The inference engine starts with `--model /model-cache/<md5-of-modelURI>/`.

### URI scheme reference

**`modelURI` schemes**

| Scheme | Description | Example |
|---|---|---|
| `hf://` | Hugging Face Hub repository | `hf://Qwen/Qwen2.5-7B-Instruct` |
| `ms://` | ModelScope repository | `ms://Qwen/Qwen2.5-7B-Instruct` |
| `s3://` | S3-compatible object storage | `s3://my-bucket/models/Qwen` |
| `obs://` | Huawei Object Storage Service | `obs://my-bucket/models/Qwen` |
| `pvc://` | Path inside a PVC mounted via `cacheURI` | `pvc:///crater-storage/models/Qwen` |

**`cacheURI` schemes**

| Scheme | Description | Mount point |
|---|---|---|
| `pvc://<claimName>` | Kubernetes PersistentVolumeClaim | `/<claimName>` |
| `hostpath://<path>` | Host-local directory | `/<path>` |
| *(omitted)* | *(currently not supported by ModelBooster; always specify `pvc://` or `hostpath://`)* | N/A |

### Configuration examples

#### Case 1 — Hugging Face model cached on a PVC

The downloader fetches the model from Hugging Face and writes it to the PVC.
On subsequent pod restarts the model is already present and no download occurs.

```yaml
backend:
  modelURI: "hf://Qwen/Qwen2.5-7B-Instruct"
  cacheURI: "pvc://model-cache"
```

#### Case 2 — Platform-managed model already on a PVC

When the model files already exist on a PVC (for example, pre-staged by an
external platform such as Crater), point both `modelURI` and `cacheURI` at the
same PVC. The downloader copies the files into its hashed cache directory; the
inference engine then reads from that directory.

**Why the same PVC for both fields?** The downloader init container only mounts
the volume specified by `cacheURI`. For `modelURI: pvc://...` to work, the source
path must be visible inside that container, which requires the same PVC to be
mounted there.

```yaml
backend:
  # The PVC "crater-storage" is mounted at /crater-storage inside the pod.
  cacheURI: "pvc://crater-storage"
  # The downloader reads from /crater-storage/models/Qwen (visible via the mount above).
  modelURI: "pvc:///crater-storage/models/Qwen"
```

The path segments work out as follows:

- `cacheURI: pvc://crater-storage` → PVC `crater-storage` mounted at `/crater-storage`
- `modelURI: pvc:///crater-storage/models/Qwen` → downloader reads `/crater-storage/models/Qwen`
- `/crater-storage/models/Qwen` is inside the mount → the source is visible ✓

#### Case 3 — Incorrect configuration (source PVC not mounted)

The following configuration will fail at runtime because the downloader can only
see the `hostpath` volume, not the `shared` PVC:

```yaml
backend:
  modelURI: "pvc:///shared/models/Qwen"   # reads /shared/models/Qwen
  cacheURI: "hostpath:///tmp/cache"        # only /tmp/cache is mounted
```

The webhook admission controller rejects this configuration before any pod is
created, with an error message explaining the mismatch.

#### Case 4 — Platform-managed models (no direct-mount support)

There is currently no way to instruct ModelBooster to mount a PVC directly into
the inference engine without staging through the cache directory. The downloader
always copies or syncs model files into the hashed cache sub-directory, and the
engine always loads from that path.

If you need the engine to load a model directly from an arbitrary path, use the
lower-level `ModelServing` API where you can define init containers and volume
mounts explicitly.

## Advanced features

### Gang Scheduling

`GangPolicy` is enabled by default, we may make it optional in future release.
