# kthena

A Helm chart for deploying Kthena

![Version: 1.0.0](https://img.shields.io/badge/Version-1.0.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: 1.0.0](https://img.shields.io/badge/AppVersion-1.0.0-informational?style=flat-square)

## Requirements

| Repository | Name | Version |
|------------|------|---------|
|  | networking | 1.0.0 |
|  | workload | 1.0.0 |

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| global.certManagementMode | string | `"auto"` | Certificate Management Mode.<br/>  Three mutually exclusive options for managing TLS certificates:<br/>  - `auto`: Webhook servers generate self-signed certificates automatically.<br/>  - `cert-manager`: Use cert-manager to generate and manage certificates (requires cert-manager installation).<br/>  - `manual`: Provide your own certificates via caBundle. |
| global.webhook.caBundle | string | `""` | CA bundle for webhook server certificates (base64-encoded).<br/> This is ONLY required when `certManagementMode` is set to "manual".<br/> You can generate it with: `cat /path/to/your/ca.crt | base64 | tr -d '\n'`<br/> |
| networking.enabled | bool | `true` | Enable the networking subchart. |
| networking.kthenaRouter.accessLog.claimFields | object | `{}` | Map access-log field names to top-level JWT claim names, for example `user_id: sub`. Logged only for requests with a validated JWT. |
| networking.kthenaRouter.accessLog.enabled | bool | `true` | Enable router access logging. |
| networking.kthenaRouter.accessLog.format | string | `"text"` | Access-log format. Supported values are `text` and `json`. |
| networking.kthenaRouter.accessLog.includeUpstreamUsage | bool | `false` | Record the upstream-reported input and cached-input token counts as `upstream_input_tokens` and `cached_input_tokens`. |
| networking.kthenaRouter.accessLog.output | string | `"stdout"` | Access-log destination: `stdout`, `stderr`, or a file path. |
| networking.kthenaRouter.batch.enabled | bool | `false` | Enable the batch API. It needs the Redis from the `redis-config` ConfigMap. |
| networking.kthenaRouter.batch.limits.maxFileBytes | int | `209715200` | Largest file one upload may have, in bytes. |
| networking.kthenaRouter.batch.storage.claimName | string | `""` | Existing PersistentVolumeClaim shared by every router replica. Required when batch is enabled; ReadWriteMany when `replicas` is more than one. With one replica on a ReadWriteOnce claim, set `strategy.type` to `Recreate`, or a rollout can wait for the volume forever. |
| networking.kthenaRouter.batch.storage.fsGroup | int | `65532` | fsGroup that lets the router user write to the volume; `0` leaves it unset. |
| networking.kthenaRouter.batch.storage.mountPath | string | `"/var/lib/kthena/batch"` | Path where the claim is mounted in the router container. |
| networking.kthenaRouter.debugPort | int | `15000` | Debug server port for Kthena Router (localhost only). |
| networking.kthenaRouter.drainTimeout | string | `"5m"` | This should be less than terminationGracePeriodSeconds. |
| networking.kthenaRouter.enabled | bool | `true` | Enable Kthena Router. |
| networking.kthenaRouter.fairness.enabled | bool | `false` | Enable user-fairness scheduling. Mutually exclusive with sessionBoost. |
| networking.kthenaRouter.fairness.inputTokenWeight | float | `1` | User-fairness strategy: weight multiplier for input tokens. |
| networking.kthenaRouter.fairness.maxConcurrent | int | `0` | Global total inflight request limit admitted through the fairness gate.<br/> `0` or unset falls back to QPS-based rate limiting. |
| networking.kthenaRouter.fairness.outputTokenWeight | float | `2` | User-fairness strategy: weight multiplier for output tokens. |
| networking.kthenaRouter.fairness.windowSize | string | `"1h"` | User-fairness strategy: sliding window duration for token usage tracking. |
| networking.kthenaRouter.gatewayAPI.enabled | bool | `false` | Enable Gateway API related features. |
| networking.kthenaRouter.gatewayAPI.inferenceExtension | bool | `false` | Enable Gateway API Inference Extension features.<br/> Requires `gatewayAPI.enabled` to be true. |
| networking.kthenaRouter.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy for Kthena Router. |
| networking.kthenaRouter.image.repository | string | `"ghcr.io/volcano-sh/kthena-router"` | Image repository for Kthena Router. |
| networking.kthenaRouter.image.tag | string | `"latest"` | Image tag for Kthena Router. |
| networking.kthenaRouter.metrics.exposeOnRouterPort | bool | `false` | Also expose /metrics on the public inference listener. Enable only for legacy compatibility. |
| networking.kthenaRouter.metrics.port | int | `9090` | Internal Prometheus metrics port for Kthena Router. |
| networking.kthenaRouter.port | int | `8080` | Container port for Kthena Router. |
| networking.kthenaRouter.replicas | int | `1` | Number of Kthena Router instances to run. |
| networking.kthenaRouter.service.type | string | `"LoadBalancer"` | Kubernetes Service type used to expose Kthena Router. |
| networking.kthenaRouter.sessionBoost.enabled | bool | `false` | Enable session-boost scheduling. Mutually exclusive with fairness. |
| networking.kthenaRouter.sessionBoost.gracePeriod | string | `"0s"` | Wait time after a request completes for a same-session follow-up.<br/> Disabled by default (`0s`). |
| networking.kthenaRouter.sessionBoost.header | string | `"X-Session-ID"` | HTTP header used to identify conversation sessions. |
| networking.kthenaRouter.sessionBoost.inflightPerPod | int | `16` | Maximum inflight requests admitted per backend pod.<br/> Total inflight limit is this value times the number of backend pods.<br/> `0` or unset uses the router default (16). |
| networking.kthenaRouter.sessionBoost.maxSessions | int | `4096` | Maximum number of recently-completed sessions kept warm for boosting.<br/> Bounds an LRU cache; the least-recently-used session is evicted automatically.<br/> Size it by the number of concurrent conversations to keep boosted. |
| networking.kthenaRouter.sessionBoost.timeout | string | `"30s"` | Maximum time a request may wait in the session-boost queue before it is<br/> rejected with HTTP 504. Defaults to `30s`; set a non-positive duration<br/> (e.g. `0s`) to disable it (bounded only by client disconnect). |
| networking.kthenaRouter.sessionSticky.backend | string | `"memory"` | Backend store for session affinity: "memory" (default) or "redis". |
| networking.kthenaRouter.sessionSticky.redis.address | string | `""` | Address of the Redis instance (e.g. "redis:6379"). Required when backend is redis. |
| networking.kthenaRouter.sessionSticky.redis.secretRef.key | string | `""` | Key within the Secret containing the Redis password (defaults to "password"). |
| networking.kthenaRouter.sessionSticky.redis.secretRef.name | string | `""` | Kubernetes Secret name containing the Redis password. |
| networking.kthenaRouter.strategy | object | `{}` | Deployment update strategy for the router pods; empty keeps the Kubernetes default (RollingUpdate). |
| networking.kthenaRouter.terminationGracePeriodSeconds | int | `330` | The router will drain all in-flight requests before forcefully closing connections. |
| networking.kthenaRouter.tls.dnsName | string | `"your-domain.com"` | DNS name to use for the certificate. |
| networking.kthenaRouter.tls.enabled | bool | `false` | Enable TLS for Kthena Router server. |
| networking.kthenaRouter.tls.secretName | string | `"kthena-router-tls"` | Secret name to store the certificate and key. |
| networking.kthenaRouter.tokenizerService.enabled | bool | `false` | Enable the dedicated tokenizer service (vLLM renderers supervised by a Go control plane). |
| networking.kthenaRouter.tokenizerService.extraEnv | list | `[]` | Extra environment variables for the tokenizer container (e.g. HF_TOKEN). |
| networking.kthenaRouter.tokenizerService.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy for the tokenizer service. |
| networking.kthenaRouter.tokenizerService.image.repository | string | `"ghcr.io/volcano-sh/kthena-tokenizer"` | Image repository for the tokenizer service. |
| networking.kthenaRouter.tokenizerService.image.tag | string | `"latest"` | Image tag for the tokenizer service. |
| networking.kthenaRouter.tokenizerService.maxTokenizers | int | `8` | Maximum number of concurrently loaded model tokenizers. |
| networking.kthenaRouter.tokenizerService.mode | string | `"sidecar"` | Deployment mode: `sidecar` (runs in the router pod) or `standalone` (dedicated Deployment + Service). |
| networking.kthenaRouter.tokenizerService.models | object | `{}` | Maps a served model name (`ModelServer.spec.model`) to its tokenizer source: a Hugging Face repository id or a mounted local path. Served names are engine-side aliases, so the source must be configured explicitly; unmapped models fall back to engine-side tokenization. |
| networking.kthenaRouter.tokenizerService.port | int | `8100` | Port the tokenizer service listens on. |
| networking.kthenaRouter.tokenizerService.resources | object | `{"limits":{"cpu":"2","memory":"4Gi"},"requests":{"cpu":"500m","memory":"1Gi"}}` | Resources for the tokenizer container. |
| networking.kthenaRouter.tokenizerService.standalone.replicas | int | `1` | Number of tokenizer service replicas in standalone mode. |
| networking.kthenaRouter.tolerations | list | `[]` | Tolerations for Kthena Router pods. |
| networking.kthenaRouter.webhook.enabled | bool | `true` | Enable webhook for Kthena Router. |
| networking.kthenaRouter.webhook.port | int | `8443` | Container port for Kthena Router webhook. |
| networking.kthenaRouter.webhook.servicePort | int | `443` | Service port for Kthena Router webhook. |
| networking.kthenaRouter.webhook.tls.certFile | string | `"/etc/tls/tls.crt"` | Certificate file path for the webhook. |
| networking.kthenaRouter.webhook.tls.keyFile | string | `"/etc/tls/tls.key"` | Key file path for the webhook. |
| networking.kthenaRouter.webhook.tls.secretName | string | `"kthena-router-webhook-certs"` | Secret name for storing webhook certificates. |
| workload.controllerManager.autoscalingSyncPeriodSeconds | int | `0` | Reconcile interval in seconds for the autoscaler. Smaller values react faster to traffic spikes but increase API server load. 0 uses the binary default (15). |
| workload.controllerManager.debugPort | int | `0` | Debug server port for Controller Manager (set 0 to disable). |
| workload.controllerManager.downloaderImage.repository | string | `"ghcr.io/volcano-sh/downloader"` | Image repository for the Downloader. |
| workload.controllerManager.downloaderImage.tag | string | `"latest"` | Image tag for the Downloader. |
| workload.controllerManager.evictionWebhook.enabled | bool | `false` | Enable pods/eviction protection webhook for ModelServing. |
| workload.controllerManager.evictionWebhook.failurePolicy | string | `"Fail"` | Failure policy for the pods/eviction webhook. |
| workload.controllerManager.evictionWebhook.timeoutSeconds | int | `5` | Timeout for the pods/eviction webhook. |
| workload.controllerManager.evictionWebhook.trackerTTLSeconds | int | `60` | ConfigMap-backed disruption tracker TTL in seconds. |
| workload.controllerManager.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy for the Controller Manager. |
| workload.controllerManager.image.repository | string | `"ghcr.io/volcano-sh/kthena-controller-manager"` | Image repository for the Controller Manager. |
| workload.controllerManager.image.tag | string | `"latest"` | Image tag for the Controller Manager. |
| workload.controllerManager.modelExpressServerAddress | string | `""` | host:port of the ModelExpress server injected as MX_SERVER_ADDRESS into engine containers of ModelServings using spec.bootstrapAccelerateStrategy. Empty leaves it unset. |
| workload.controllerManager.replicas | int | `1` | Number of Controller Manager instances to run. |
| workload.controllerManager.runtimeImage.repository | string | `"ghcr.io/volcano-sh/runtime"` | Image repository for the Runtime. |
| workload.controllerManager.runtimeImage.tag | string | `"latest"` | Image tag for the Runtime. |
| workload.controllerManager.tolerations | list | `[]` | Tolerations for Controller Manager pods. |
| workload.controllerManager.webhook.enabled | bool | `true` | Enable webhook for the Controller Manager. |
| workload.controllerManager.webhook.tls.certSecretName | string | `"kthena-controller-manager-webhook-certs"` | Secret name for storing webhook certificates. |
| workload.controllerManager.webhook.tls.serviceName | string | `"kthena-controller-manager-webhook"` | Service name for the webhook. |
| workload.enabled | bool | `true` | Enable the workload subchart. |

### Session-Sticky Redis Authentication

When `networking.kthenaRouter.sessionSticky.backend` is set to `"redis"` and the Redis instance requires authentication, configure a Kubernetes Secret reference:

```yaml
networking:
  kthenaRouter:
    sessionSticky:
      backend: "redis"
      redis:
        address: "redis:6379"
        secretRef:
          name: "session-sticky-redis-credentials"
          key: "redis-password"  # optional; defaults to "password" if omitted
```

Example Kubernetes Secret:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: session-sticky-redis-credentials
  namespace: kthena-system
type: Opaque
stringData:
  redis-password: "<your-redis-password>"
```

The router deployment injects this secret into the container environment variable `SESSION_STICKY_REDIS_PASSWORD` via `secretKeyRef`. The password is read at runtime during store initialization and is never rendered into the router ConfigMap.

## Notes

- Values marked as “usually set by CI” are automatically updated during the release process; manual changes are not required.
- For detailed information about each component, refer to the corresponding architecture and user guide documents.
- Always review the [values.yaml](https://github.com/volcano-sh/kthena/blob/main/charts/kthena/values.yaml) file in the repository for the latest defaults and available options.