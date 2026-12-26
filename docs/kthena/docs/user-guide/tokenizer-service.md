# Tokenizer Service

The Kthena Tokenizer Service is an optional, GPU-free component that tokenizes prompts for the [kvcache-aware plugin](./kvcache-aware.md) so that the router does not need to call the backend inference engines for tokenization. A Go control plane watches ModelServer objects and supervises one lightweight, weight-free `vllm launch render` subprocess per served model, so tokenization and chat-template rendering are guaranteed to match the inference engine.

The feature is **disabled by default**. When enabled, the router sends `/tokenize` requests to the tokenizer service first and, by default, **falls back to engine-side tokenization** if the service is unavailable or has not loaded the requested model's tokenizer.

## Why use it

With `kvcache-aware` routing enabled, every scheduling decision tokenizes the prompt. Without the tokenizer service, the router sends this request to a randomly selected backend engine pod (vLLM `/tokenize`), which:

- adds load to GPU pods that are already serving inference traffic, and
- puts a busy engine HTTP frontend on the routing critical path, increasing latency.

The tokenizer service moves this work to a cheap CPU-only component that can scale independently.

## How it works

1. The service watches ModelServer objects (all namespaces by default) and reads their `spec.model` field.
2. For each served model with a configured tokenizer source, it launches a `vllm launch render` subprocess — vLLM's tokenizer/renderer frontend that loads no model weights and needs no GPU — and proxies the vLLM-compatible `/tokenize` API and the `/v1/chat/completions/render`, `/v1/responses/render` and `/v1/messages/render` APIs to it. The router uses the render API for prompts with media (see [Multimodal Requests](./multimodal#kv-cache-aware)). Only prompts whose media is inline (data URLs or `input_audio`) are sent to the service; media passed by URL is rendered on a vLLM pod instead, so the service never fetches client-provided URLs. The renderer is a Python CLI with an HTTP interface, so a local subprocess per model is the inherent cost of reusing the engine's exact tokenization behavior; the supervising control plane and frontend are a single static Go binary.
3. Because `spec.model` is an engine-side alias (`served-model-name`) and not necessarily a loadable model identifier, the tokenizer source must be configured explicitly per served name via the `models` map (a Hugging Face repository id or a mounted local path). The alias is passed to the renderer via `--served-model-name`.
4. If no renderer is ready for the requested model (unmapped, still loading, or failed), the frontend returns `503` and the router falls back to engine tokenization (unless fallback is disabled).

## Mapping served models to tokenizers

Set the `models` Helm value (rendered into the `MODEL_TOKENIZERS` env var) to map each served model name to its tokenizer source:

```yaml
networking:
  kthenaRouter:
    tokenizerService:
      enabled: true
      models:
        # served model name -> Hugging Face repo id or mounted local path
        deepseek-v3: deepseek-ai/DeepSeek-V3
        qwen3: /models/qwen3   # directory containing tokenizer files
```

Served models without a mapping are skipped and keep using engine-side tokenization.

## Deployment modes

### Sidecar mode (default)

The tokenizer runs as an extra container in the router pod. This gives the lowest latency (localhost) and scales together with the router.

```bash
helm upgrade --install kthena charts/kthena -n kthena-system \
  --set networking.kthenaRouter.tokenizerService.enabled=true \
  --set networking.kthenaRouter.tokenizerService.mode=sidecar
```

### Standalone mode

The tokenizer runs as its own Deployment and ClusterIP Service. Use this when you serve many models or want to scale tokenizer capacity independently of router replicas.

```bash
helm upgrade --install kthena charts/kthena -n kthena-system \
  --set networking.kthenaRouter.tokenizerService.enabled=true \
  --set networking.kthenaRouter.tokenizerService.mode=standalone \
  --set networking.kthenaRouter.tokenizerService.standalone.replicas=2
```

## Mount a local tokenizer

Use `extraVolumes` and `extraVolumeMounts` when a served model maps to a local
directory. The same settings work in both deployment modes, and the mount is
added to the tokenizer container.

```yaml
networking:
  kthenaRouter:
    tokenizerService:
      enabled: true
      models:
        qwen3: /models/qwen3
      extraVolumes:
        - name: tokenizer-models
          persistentVolumeClaim:
            claimName: tokenizer-models
      extraVolumeMounts:
        - name: tokenizer-models
          mountPath: /models
          readOnly: true
```

Create the claim in the Helm release namespace and populate its `qwen3`
directory with the tokenizer files. If tokenizer pods run on multiple nodes,
choose a volume that supports access from those nodes.

## Router configuration

Enable the tokenizer service in the `kvcache-aware` plugin args of the router ConfigMap (`kthena-router-config`).
For a [scoped release](./router-watch-scope.md#running-several-scoped-routers) named `blue`, use
`kthena-blue-router-config` and, in standalone mode, the `kthena-blue-tokenizer` Service.

```yaml
scheduler:
  pluginConfig:
  - name: kvcache-aware
    args:
      blockSizeToHash: 16
      maxBlocksToMatch: 128
      tokenizerService:
        # Default: false. When false, the router tokenizes via the backend engines.
        enabled: true
        # Sidecar mode:
        endpoint: http://127.0.0.1:8100
        # Standalone mode (adjust the namespace):
        # endpoint: http://kthena-tokenizer.kthena-system.svc:8100
        # Default: true. Fall back to engine tokenization when the service fails.
        fallbackToEngine: true
  plugins:
    Score:
      enabled:
        - name: kvcache-aware
          weight: 1
        - name: least-request
          weight: 1
```

Restart the router after changing the ConfigMap (hot reload is not supported).

| Field                               | Default                   | Description                                                 |
| ----------------------------------- | ------------------------- | ----------------------------------------------------------- |
| `tokenizerService.enabled`          | `false`                   | Use the dedicated tokenizer service for prompt tokenization |
| `tokenizerService.endpoint`         | — (required when enabled) | Base URL of the tokenizer service                           |
| `tokenizerService.fallbackToEngine` | `true`                    | Fall back to engine `/tokenize` on any service failure      |

## Helm values reference

All values live under `networking.kthenaRouter.tokenizerService`:

| Value                 | Default                               | Description                                      |
| --------------------- | ------------------------------------- | ------------------------------------------------ |
| `enabled`             | `false`                               | Deploy the tokenizer service                     |
| `mode`                | `sidecar`                             | `sidecar` or `standalone`                        |
| `port`                | `8100`                                | Frontend listen port                             |
| `image.repository`    | `ghcr.io/volcano-sh/kthena-tokenizer` | Image repository                                 |
| `image.tag`           | `latest`                              | Image tag                                        |
| `maxTokenizers`       | `8`                                   | Max concurrently loaded model tokenizers         |
| `models`              | `{}`                                  | Served model name → tokenizer source (HF repo id or local path) |
| `extraEnv`            | `[]`                                  | Extra env vars, e.g. `HF_TOKEN` for gated models |
| `resources`           | 500m/1Gi – 2/4Gi                      | Container resources                              |
| `standalone.replicas` | `1`                                   | Replicas in standalone mode                      |

Service environment variables (advanced, set via `extraEnv`):

| Variable                           | Default    | Description                                                                    |
| ---------------------------------- | ---------- | ------------------------------------------------------------------------------ |
| `MODEL_TOKENIZERS`                 | `{}`       | JSON object mapping served model names to tokenizer sources (set via `models`) |
| `MAX_TOKENIZERS`                   | `8`        | Cap on concurrently running renderers                                          |
| `WATCH_NAMESPACE`                  | `""` (all) | Restrict the ModelServer watch to one namespace. Set from the router [watch scope](./router-watch-scope.md) |
| `WATCH_LABEL_SELECTOR`             | `""` (all) | Restrict the ModelServer watch within `WATCH_NAMESPACE` to a selector such as `team=a`. Requires `WATCH_NAMESPACE` when set. Both come from the router [watch scope](./router-watch-scope.md). |
| `VLLM_RENDER_EXTRA_ARGS`           | —          | Extra arguments appended to every renderer command, e.g. `--trust-remote-code` |
| `RENDERER_STARTUP_TIMEOUT_SECONDS` | `600`      | Max time for a renderer to become healthy (includes tokenizer download)        |
| `RENDERER_MAX_RESTARTS`            | `3`        | Consecutive restarts allowed for a crashed renderer                            |
| `RENDERER_STABLE_WINDOW_SECONDS`   | `600`      | How long a renderer must run while ready before its budget is restored         |
| `MAX_REQUEST_BODY_BYTES`           | `10485760` | Max proxied request body; raise it for larger inline media. Larger requests get `413` and the router falls back to engine rendering (unless fallback is disabled) |
| `HF_TOKEN`                         | —          | Hugging Face token for gated models                                            |
| `HF_ENDPOINT`                      | —          | Alternative Hugging Face endpoint, e.g. a private mirror                       |

## Verification

1. Run the port-forward command for your deployment mode and leave it running. If you changed the Helm `port` value, replace the second `8100` with that value:

   ```bash
   # Sidecar mode (default)
   kubectl -n kthena-system port-forward deployment/kthena-router 8100:8100

   # Standalone mode
   kubectl -n kthena-system port-forward svc/kthena-tokenizer 8100:8100
   ```

2. In a second terminal, check that the tokenizer discovered your models:

   ```bash
   curl -fsS http://localhost:8100/models | jq
   ```

   Look for `"status": "ready"` for the model you want to test. For the `qwen3` mapping above, the response looks like this:

   ```json
   {"models": [{"model": "qwen3", "source": "/models/qwen3", "status": "ready", "port": 8200, "restarts": 0, "lastError": ""}]}
   ```

3. Tokenize directly against the service. Substitute a model name listed as ready in the previous step:

   ```bash
   curl -fsS http://localhost:8100/tokenize \
     -H 'Content-Type: application/json' \
     -d '{"model": "qwen3", "prompt": "Hello, world!"}' | jq
   ```

4. Send an inference request through the router and confirm in the router logs (`-v=4`) that tokenization no longer targets engine pod IPs, and that `KVCacheAware.Score` reports tokens.

5. With fallback enabled, send a text-only request through the router for a model that has a healthy inference backend but no tokenizer mapping. Confirm that the request succeeds and the router logs `tokenizer service failed for model ..., falling back to engine`.

## Troubleshooting

- **Model stays in `loading`**: the renderer is starting and downloading tokenizer files from the model hub. For gated models, set `HF_TOKEN` via `extraEnv`; for air-gapped clusters, mount the tokenizer files and use a local path in `models`.
- **Model shows `failed`**: check `lastError` in `/models` and the pod logs. Common causes: wrong tokenizer source in `models`, hub unreachable, renderer startup timeout, exhausted restart budget, or `maxTokenizers` reached (increase it or use standalone mode).
- **Model missing from `/models`**: the served name has no entry in the `models` map; add one, otherwise the router keeps using engine-side tokenization for it.
- **Router never uses the service**: verify `tokenizerService.enabled: true` and a non-empty `endpoint` in the kvcache-aware plugin args, then restart the router.
