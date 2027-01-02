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
2. When `engine=tensorrtllm`, the JSON array from `trtllm-serve` `/metrics` is decoded first. The newest sample's `numQueuedRequests` is published as `kthena:num_requests_waiting`. Active requests and KV-cache usage are published as `trtllm:num_requests_running` and `trtllm:kv_cache_usage_perc`, the same fields the router parser reads, because those measurements have no `kthena:` name. An empty array is a successful scrape with no samples.
3. Only metrics covered by built-in mappings are standardized, and the original metrics are preserved. You can obtain all raw engine metrics plus the standardized metrics.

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
