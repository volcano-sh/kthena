# Runtime

Kthena Runtime is a lightweight sidecar service designed to standardize Prometheus metrics from inference engines, provide LoRA adapter download/load/unload capabilities, support model downloading, and publish KV cache events for the `kvcache-aware` router plugin — either to Redis or directly to router instances in memory push mode.

## Overview

- Metrics standardization: fetch native metrics from the engine's /metrics endpoint, rename them to unified Kthena metrics according to rules.
- LoRA lifecycle management: simple HTTP APIs to download+load and unload LoRA adapters for dynamic enable/disable.
- Model downloading: supports downloading models from S3/OBS/PVC/HuggingFace to a local path.
- KV cache event ingestion: publishes standardized token block hashes for the router's [`kvcache-aware`](kvcache-aware.md) score plugin.
  - vLLM / SGLang: subscribe to the engine ZMQ `kv-events` stream.
  - TensorRT-LLM (`--engine tensorrtllm`): poll buffered `POST /kv_cache_events` (Dynamo-style idle backoff: default 5–20 ms, factor 1.5) and normalize into the same vLLM-compatible handlers.
  - Two sync modes (env `KV_EVENT_SYNC_MODE`):
    - `redis` (default): block hashes are written into Redis and queried by the router per request.
    - `memory`: router instances register with the runtime via `POST /kvcache/routers/register` and keep the request open; the runtime streams KV events (starting with its full block index) back in the response, so the router can score from its local in-memory index without Redis.

Notes:

1. If you want to download from S3/OBS, you first need to upload the model to the bucket.

## Graceful drain for ModelServing

Set `modelserving.volcano.sh/drain-timeout: "300s"` on a ModelServing to wait for in-flight requests during graceful Pod deletion. The inference image does not need Python or a shell. Use a Runtime image matching the controller.

Drain requires Kubernetes native sidecars. On Kubernetes 1.28, enable the `SidecarContainers` feature gate on the control plane and every node. We recommend Kubernetes 1.29 or later, where the feature is enabled by default. Native sidecars are stable since 1.33.

On new Pods, the controller selects the container declaring the `metrics` TCP port, falling back to the first declared TCP port. Name the port `metrics` in multi-container Pods. Pods without a TCP port are unchanged. The controller installs an HTTP `preStop` hook on that container, not on Runtime:

- Without Runtime, the controller adds a native sidecar from `workload.controllerManager.runtimeImage` with `--drain-only`. It serves `/health` and `/drain` on port 8900 of the primary Pod IP (`status.podIP`, IPv4 or IPv6) and polls `http://localhost:<port>/metrics` without starting Redis or KV event subscriptions.
- To reuse Runtime, place `runtime` under `initContainers` with `restartPolicy: Always`. Declare exactly one TCP port matching `--port`, configure the engine URL and metrics path, and allow kubelet to reach the listener via the Pod IP. Its startup probe must not wait for the engine. Upgrade the Runtime image before enabling drain.
- With `hostNetwork: true`, configure a native Runtime explicitly and choose a port unique on the node. The controller skips automatic injection to avoid port conflicts and reports `DrainSkipped`.
- A regular `runtime` container can stop before the engine. Migrate it explicitly; the controller does not move it or overwrite an existing engine `preStop`. Check `DrainSkipped` Warning events on the ModelServing for conflicts.

The injected sidecar runs for the lifetime of the Pod. Set `workload.controllerManager.drainRuntimeResources.cpu` (default `100m`) and `memory` (default `128Mi`) to positive Kubernetes quantities. Each value sets both the request and limit to preserve Guaranteed QoS. Invalid quantities cause the controller to skip injection and emit a `DrainSkipped` warning. These settings do not affect an existing Runtime or Pods with drain disabled.

During deletion, Router withdraws the Pod while kubelet calls `GET /drain`. Runtime waits for all vLLM or SGLang running and waiting gauges to reach zero. Missing or invalid samples are retried. For disaggregated prefill, set `modelserving.volcano.sh/drain-kv-buffer` on the role's entry template to hold the engine for up to 30 additional seconds for KV transfers. Polling and this hold **share** the smaller of the drain timeout (minimum 60s) and 70% of `terminationGracePeriodSeconds`, rounded down. With the default 30s grace period this leaves only 21s for drain.

Runtime logs a warning and returns HTTP 503 with `timeout` or `buffer_truncated` for an incomplete drain. Kubelet can ignore HTTP lifecycle hook response codes, so do not rely on a `FailedPreStopHook` event. When the default `/dev/termination-log` is available and not in use by another component, Runtime also records the reason there. After Runtime exits, check its `state.terminated.message` under `status.initContainerStatuses` while the Pod still exists. A later successful drain clears the previous drain warning.

A failed or unreachable hook does not prevent termination. A zero sample is not an acknowledgement from every Router. Forced deletion or a shortened deletion grace period can interrupt the wait. Changing the annotation does not retrofit hooks onto existing Pods.

## Installation

:::note ModelBooster examples
ModelBooster is deprecated in v1.1; use ModelServing, ModelServer, and ModelRoute. Removal is no earlier than v1.5. The ModelBooster examples on this page are retained for existing users. For new deployments, configure the runtime sidecar in your ModelServing Pod template as shown below. The runtime itself is not deprecated; see the [deployment guidance](./model-deployment.md#modelbooster-deprecation).
:::

- Runtime does not support separate installation. It will be automatically deployed alongside the inference container as a sidecar when you are using `ModelBooster` to deploy an LLM.
- When deploying via the ModelBooster CR (one-stop deployment), no additional configuration is needed; ModelServing will automatically enable the runtime feature.
- For standalone deployment using ModelServing YAML, you can add the following configuration to start Runtime as sidecar container:

  ```yaml showLineNumbers
  - name: runtime
    ports:
      - containerPort: 8900
    image: kthena/runtime:latest
    args:
      - --port
      - "8900"
      - --engine
      - vllm
      - --engine-base-url
      - http://localhost:8000
      - --engine-metrics-path
      - /metrics
      - --pod
      - $(POD_NAME).$(NAMESPACE)
      - --model
      - test-model
    env:
      - name: ENDPOINT
        value: https://obs.test.com
      - name: RUNTIME_PORT
        value: "8900"
      - name: POD_NAME
        valueFrom:
          fieldRef:
            fieldPath: metadata.name
      - name: NAMESPACE
        valueFrom:
          fieldRef:
            fieldPath: metadata.namespace
      - name: VLLM_USE_V1
        value: "1"
    envFrom:
      - secretRef:
          name: "test-secret"
    readinessProbe:
      httpGet:
        path: /health
        port: 8900
      initialDelaySeconds: 5
      periodSeconds: 10
    resources: { }
  ```

Startup arguments:

- `-E, --engine` (required): engine name, supports `vllm`, `sglang`, `tensorrtllm`
- `-H, --host` (default `0.0.0.0`): listen address for Runtime
- `-P, --port` (default `9000`): listen port for Runtime
- `-B, --engine-base-url` (default `http://localhost:8000`): engine base URL
- `-M, --engine-metrics-path` (default `/metrics`): engine metrics path
- `-I, --pod` (required): current instance/Pod identifier, used for events and Redis keys
- `-N, --model` (required): model name

Environment variables:

- `KV_EVENT_SYNC_MODE` (default `redis`): KV cache event sync backend, `redis` or `memory`. In `memory` mode the runtime does not connect to Redis; instead it streams KV events to router instances that registered themselves via `POST /kvcache/routers/register`. See the [`kvcache-aware`](kvcache-aware.md) guide for the full setup.
- `REDIS_HOST`, `REDIS_PORT`, `REDIS_PASSWORD`: Redis connection used in `redis` mode.
- TensorRT-LLM KV poller (only when `--engine tensorrtllm`):
  - `TRTLLM_KV_EVENTS_MIN_SLEEP_SEC` (default `0.005`): idle sleep after a drain with events, and the backoff floor.
  - `TRTLLM_KV_EVENTS_MAX_SLEEP_SEC` (default `0.02`): idle sleep cap when `/kv_cache_events` keeps returning empty.
  - `TRTLLM_KV_EVENTS_BACKOFF_FACTOR` (default `1.5`): multiply idle sleep when empty (clamped by max).
  - `TRTLLM_KV_EVENTS_PATH` (default `/kv_cache_events`): engine events path.

In the ModelBooster YAML, you can control Runtime startup values via `spec.backend.env`:

```yaml showLineNumbers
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
    type: "vLLM" # --engine
    modelURI: s3://kthena/Qwen/Qwen2.5-Coder-32B-Instruct
    cacheURI: hostpath:///cache/
    envFrom:
      - secretRef:
          name: your-secrets
    env:
      - name: "RUNTIME_PORT"  # default 8100
        value: "8200"
      - name: "RUNTIME_URL"   # default http://localhost:8000/metrics
        value: "http://localhost:8100"
      - name: "RUNTIME_METRICS_PATH" # default /metrics
        value: "/metrics"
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

## Metric Standardization

Runtime renames key metrics from different engines to unified names prefixed with `kthena:*` for consistent observability (Prometheus/Grafana):

- `kthena:generation_tokens_total`
- `kthena:num_requests_waiting`. For SGLang, this includes each scheduler's queue total. Per-priority breakdowns are available in the original `sglang:num_queue_reqs` metric.
- `kthena:time_to_first_token_seconds`
- `kthena:time_per_output_token_seconds`
- `kthena:e2e_request_latency_seconds`

Notes:

1. When `engine=vllm` or `engine=sglang`, key metrics from vLLM/SGLang are renamed to the standard names above.
2. Only metrics covered by built-in mappings are standardized, and the original metrics are preserved. You can obtain all raw engine metrics plus the standardized metrics.

## Dynamic Lora configuration

You can use ModelBooster YAML to configure LoRA adapters for automatic download and loading during the model startup.
If you only change loraAdapters in ModelBooster YAML, Runtime will dynamically download and load/unload the adapters without restarting the Pod.

```yaml showLineNumbers
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: ModelBooster
metadata:
  annotations:
    api.kubernetes.io/name: example
  name: deepseek-r1-distill-llama-8b
spec:
  name: deepseek-r1-distill-llama-8b
  owner: example
  backend:
    name: "deepseek-r1-distill-llama-8b-vllm"
    type: "vLLM"
    modelURI: "s3://model-bucket/deepseek-r1-distill-llama-8b"
    cacheURI: hostpath:///cache/
    envFrom:
      - secretRef:
          name: your-secrets  # AccessKey/SecretKey for S3/OBS or HF_AUTH_TOKEN for HuggingFace
    env:
      - name: "ENDPOINT"
        value: "https://obs.test.com"
      - name: "VLLM_ALLOW_RUNTIME_LORA_UPDATING"
        value: "True"  # Enable dynamic LoRA load/unload
    replicas: 1
    workers:
      - type: server
        image: openeuler/vllm-ascend:latest
        replicas: 1
        pods: 1
```

Notes:

1. To enable dynamic LoRA configuration, ensure that the environment variable `VLLM_ALLOW_RUNTIME_LORA_UPDATING` is set to `True`.
2. `loraAdapters.artifactURL` supports the same sources and formats as modelURI in the ModelBooster CR, including:
   - Hugging Face: `<namespace>/<repo_name>`, e.g., `microsoft/phi-2`
   - S3: `s3://bucket/path`
   - OBS: `obs://bucket/path`
   - PVC: `pvc://path`
3. You can configure the following environment variables for Runtime to access private models or object storage services:
   - Hugging Face:
     - `HF_AUTH_TOKEN` (optional): token for accessing private models
     - `HF_ENDPOINT` (optional): custom HF API endpoint
     - `HF_REVISION` (optional): model branch/revision (e.g., `main`)
   - S3/OBS:
     - `ACCESS_KEY`, `SECRET_KEY`: access credentials (recommended to store in a Secret and load via `envFrom.secretRef.name`)
     - `ENDPOINT`: object storage service endpoint (e.g., `https://s3.us-east-1.amazonaws.com` or `https://obs.test.com`)
