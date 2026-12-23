# Inference Router Customization

## Overview

ConfigMap is a Kubernetes API object used to store configuration data. Kthena Router uses ConfigMap to configure scheduler plugins and authentication settings, allowing users to customize router behavior without recompiling the code.

**NOTICE:** The ConfigMap must be prepared before launching the router pod, otherwise it will not take effect. Because we do not support hot reload.

## Configuration options

### Scheduler Configuration

The scheduler configuration includes plugin configurations and lists of enabled/disabled plugins.

Plugin Configuration (PluginConfig):

| Plugin Name   | Parameters                                                                              | Description                                                                                                                                                                                               |
| ------------- | --------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| least-request | maxWaitingRequests<br />inflightRequestWeight<br />waitingRequestWeight                 | Sets the maximum number of waiting requests (must not be negative; 0 or omitted uses the default of 10) and the two weights of the score formula (see below). |
| least-latency | TTFTTPOTWeightFactor                                                                    | Sets the TTFT weight factor. Must be between `0.0` and `1.0`.                                                                                                                                             |
| prefix-cache  | blockSizeToHash<br />maxBlocksToMatch<br />maxHashCacheSize<br />topKMatches            | Configures prefix cache parameters. See the [Prefix Cache Plugin](./prefix-cache) guide for their meaning and tuning.                                                                                     |
| kvcache-aware | blockSizeToHash<br />maxBlocksToMatch<br />indexMode<br />runtimePort                   | Configures KV cache aware token-block matching parameters. Requires the Kthena Runtime sidecar; uses Redis (`indexMode: redis`, default) or an in-memory index streamed from the runtimes (`indexMode: memory`). |

`TTFTTPOTWeightFactor` controls how the least-latency plugin balances Time To First Token (TTFT) and Time Per Output Token (TPOT):

- `0.0` prioritizes TPOT.
- `0.5` gives equal weight to TTFT and TPOT.
- `1.0` prioritizes TTFT.

The router exits with a configuration error when this value is outside the `0.0` to `1.0` range, or is non-finite.

`inflightRequestWeight` and `waitingRequestWeight` are the two weights of the least-request score formula. A pod's load is:

```text
load = inflightRequestWeight × onFlight + waitingRequestWeight × max(onFlight - running, 0)
```

`onFlight` is the number of requests the router has sent to the pod that have not finished yet. `running` comes from the pod's last metrics scrape (`METRICS_SCRAPE_INTERVAL`), so `max(onFlight - running, 0)` counts the requests that the pod does not report as running yet. The pod with the lowest load gets the highest score. Scores are normalized against the highest load, so only the ratio between the two weights changes the scores.

The defaults are `1` and `100`. A pod that has just received requests can look queued until the next scrape, while a busy pod whose last sample is already high does not. With a long scrape interval, the default ratio can keep sending requests to busy pods. A smaller `waitingRequestWeight` such as `1` reduces this, and `waitingRequestWeight: 0` scores on `onFlight` alone.

`inflightRequestWeight` must not be negative; `0` or omitted uses `1`. `waitingRequestWeight` must not be negative; omitted uses `100`. The router exits with a configuration error for a negative or non-integer value.

The two weights only tune this formula. If you need a different way to measure load, implement your own least-request style score plugin and register it in the scheduler.

Filter Plugins (Filter):

| Configuration Name | Description                     |
| ------------------ | ------------------------------- |
| enabled            | List of enabled filter plugins  |
| disabled           | List of disabled filter plugins |

Score Plugins (Score):

| Configuration Item | Description                                  |
| ------------------ | -------------------------------------------- |
| enabled            | List of enabled score plugins. Each entry must set a `weight` greater than 0, which scales that plugin's scores when they are combined. |
| disabled           | List of disabled score plugins               |

### Authentication Configuration

Authentication configuration is used to enable and configure JWT authentication.

| Parameter | Type     | Description        |
| --------- | -------- | ------------------ |
| issuer    | string   | JWT issuer         |
| audiences | []string | JWT audiences list |
| jwksUri   | string   | Jwks Provider  URI |

### Access Log Configuration

The `accessLog` section holds access-log options that are not set through the
`ACCESS_LOG_*` environment variables. Enablement, format and output stay on
those variables; see [Router Observability](./router-observability.md#access-logs).

| Parameter            | Type | Default | Description |
| -------------------- | ---- | ------- | ----------- |
| includeUpstreamUsage | bool | `false` | Record the input and cached-input token counts the upstream reports in its usage as `upstream_input_tokens` and `cached_input_tokens` |
| jwtClaims | map[string]string | none | Map output names under `jwt_claims` to top-level claims of a validated JWT |

```yaml
accessLog:
  includeUpstreamUsage: true
  jwtClaims:
    user_id: sub
    tenant: tid
```

The router validates the mapping at startup. If it is invalid, the router
reports the configuration key and the reason, then exits without starting.

- At most 8 fields.
- Output names must match `^[a-z][a-z0-9_]*$` and be at most 64 bytes. Names
  such as `model_name`, `tokens` and `timings` are valid because the router
  writes mapped values under `jwt_claims`. Omit the prefix in the configuration.
- Claim names must be non-empty, at most 64 bytes, and without leading or
  trailing whitespace. They name top-level claims exactly; nested paths are not
  supported.

Claims are read only from a JWT validated by the `auth` section, so the mapping
has no effect while JWT authentication or access logging is disabled; the
router logs this at startup. See
[JWT claim fields](./router-observability.md#jwt-claim-fields) for the value rules.

When installing with Helm, set `networking.kthenaRouter.accessLog.includeUpstreamUsage`
and `networking.kthenaRouter.accessLog.jwtClaims` instead of editing the
ConfigMap by hand.

:::note Upgrading from a development build
Keep `accessLog.claimFields` while any router sharing the ConfigMap still
runs an older image. Helm preserves that key when it is the only non-empty
mapping. Both versions can read it. Older routers can silently ignore
`jwtClaims`. New routers warn about the old key and write mapped fields under
`jwt_claims` even before you rename it. Update queries for new routers to
read `.jwt_claims.user_id` in JSON and `jwt_claims.user_id=` in text.

Once all routers support `jwtClaims`, rename `networking.kthenaRouter.accessLog.claimFields`
to `networking.kthenaRouter.accessLog.jwtClaims` in Helm values. Copy **all**
the mappings you want to keep. With `helm upgrade --reuse-values`, Helm can
restore a saved `claimFields` mapping even if you set it to `null`. A non-empty
`jwtClaims` takes precedence. The chart warns and ignores the entire old
mapping, including entries absent from the new one.

To remove a saved legacy mapping, use `--reset-then-reuse-values` with
`networking.kthenaRouter.accessLog.claimFields` set to `null`, or pass
`--reset-values` with your complete values file. Otherwise, clearing
`jwtClaims` can reactivate the saved mapping. Empty or null legacy mappings
produce no warning.

If you manage the router configuration directly, rename `accessLog.claimFields`
to `accessLog.jwtClaims`. The router refuses to start if both keys contain
mappings. Before rolling back to an older image, restore the old key and
check the older router's field name restrictions.
:::

### Watch Scope Configuration

The `watchScope` section limits the ModelRoutes, ModelServers and
ExternalModelProviders the router watches to one namespace, optionally filtered
by labels. Omit `watchScope` to watch the entire cluster. A non-empty
`matchLabels` requires a namespace.

```yaml
watchScope:
  namespace: team-a
  labelSelector:
    matchLabels:
      kthena.io/router: team-a
```

When installing with Helm, set `networking.kthenaRouter.watchScope` instead.
See [Router Watch Scope](./router-watch-scope.md) for the semantics and
limitations.

<!-- Add routing rules here -->

## Examples

<!-- Add examples here -->
### Basic Scheduler Configuration

Here's a complete ConfigMap example showing how to configure the scheduler:

```yaml showLineNumbers
apiVersion: v1
kind: ConfigMap
metadata:
  name: kthena-router-config
  namespace: <namespace>
data:
  routerConfiguration: |-
    scheduler:
      pluginConfig:
      - name: least-request
        args: 
          maxWaitingRequests: 10
      - name: least-latency
        args:
          TTFTTPOTWeightFactor: 0.5
      - name: prefix-cache
        args:
          blockSizeToHash: 64
          maxBlocksToMatch: 128
          maxHashCacheSize: 50000
          topKMatches: 5
      - name: kvcache-aware
        args:
          blockSizeToHash: 16
          maxBlocksToMatch: 128
      plugins:
        Filter:
          enabled:
            - least-request
          disabled:
            - lora-affinity
        Score:
          enabled:
            - name: least-request
              weight: 1
            - name: kvcache-aware
              weight: 1
            - name: least-latency
              weight: 1
            - name: prefix-cache
              weight: 1
```

If you want to use Authentication feature of router. Here is an example:

```yaml showLineNumbers
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ include "kthena.name" . }}-router-config
  namespace: {{ .Release.Namespace }}
data:
  routerConfiguration: |-
    scheduler:
      pluginConfig:
      - name: least-request
        args: 
          maxWaitingRequests: 10
      - name: least-latency
        args:
          TTFTTPOTWeightFactor: 0.5
      - name: prefix-cache
        args:
          blockSizeToHash: 64
          maxBlocksToMatch: 128
          maxHashCacheSize: 50000
          topKMatches: 5
      - name: kvcache-aware
        args:
          # The default block size of vllm is 16, keep in line with it.
          # Changes as needed.
          blockSizeToHash: 16
          maxBlocksToMatch: 128
      plugins:
        Filter:
          enabled:
            - least-request
          disabled:
            - lora-affinity
        Score:
          enabled:
            - name: least-request
              weight: 1
            - name: kvcache-aware
              weight: 1
            - name: least-latency
              weight: 1
            - name: prefix-cache
              weight: 1
    auth:
      issuer: "testing@secure.istio.io"
      audiences: ["kthena.io"]
      jwksUri: "https://raw.githubusercontent.com/istio/istio/release-1.27/security/tools/jwt/samples/jwks.json"
```

After creating or updating the ConfigMap, you need to restart the Router Pod for the configuration to take effect:

```bash
# Create ConfigMap
kubectl apply -f configmap.yaml

# Restart Router Pod
kubectl rollout restart deployment/kthena-router
```
