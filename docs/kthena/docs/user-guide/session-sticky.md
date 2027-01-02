# Session Sticky Routing

Session sticky pins requests that share the same **session key** to the same backend of a `ModelServer` for a configurable TTL. For an aggregated ModelServer the backend is one Pod; for a PD-disaggregated ModelServer it is the complete Prefill/Decode pair from the same PD group.

Sticky applies **after** `ModelRoute` selects a ModelServer. It does not change weighted or canary selection among ModelServers.

## When to use

Use session sticky when follow-up requests should reuse the same backend (for example to keep a warm prefix / KV cache). It pairs well with [session boost](./session-boost), which only reorders the queue and does not pin Pods by itself.

Omit `trafficPolicy.sessionSticky` when you want normal load balancing inside the ModelServer.

## How it works

1. `ModelRoute` selects a destination ModelServer.
2. If that ModelServer has `sessionSticky`, the router evaluates `sources` in order and takes the first non-empty value as the session key. An empty key skips sticky for that request.
3. The router looks up a binding keyed by ModelServer identity + session key.
4. `mode` decides how a valid binding is used:
   - **Hard** (default): if the bound Pod (or Prefill/Decode pair) remains selectable, scheduling pins it and skips scoring. Otherwise the stale binding is cleared and a new backend is chosen.
   - **Soft**: scheduling still runs the score plugins. The bound backend receives an extra `100 * weight` score, so it stays preferred unless load or cache scores outweigh that bonus. A different winner is written back to the binding store.
5. Each successful sticky schedule refreshes the TTL (sliding expiry).

## Configure ModelServer

Enable sticky with a non-nil `spec.trafficPolicy.sessionSticky`. There is no separate `enabled` flag.

| Field | Description |
| ----- | ----------- |
| `sources` | Ordered list (max 16). Required and non-empty when sticky is set. First non-empty extraction wins. |
| `sessionAffinitySeconds` | Binding TTL in seconds. Optional; default **300**. Minimum **1** when set. |
| `mode` | `Hard` (default) pins a selectable binding. `Soft` keeps scoring and treats the binding as a weighted preference. |
| `weight` | Soft-only affinity multiplier. Optional; default **2**. Minimum **1**. Rejected unless `mode` is `Soft`. |

```yaml
apiVersion: networking.serving.volcano.sh/v1alpha1
kind: ModelServer
metadata:
  name: deepseek-r1-1-5b-sticky
  namespace: default
spec:
  workloadSelector:
    matchLabels:
      app: deepseek-r1-1-5b
  workloadPort:
    port: 8000
  model: "deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B"
  inferenceEngine: "vLLM"
  trafficPolicy:
    timeout: 10s
    sessionSticky:
      mode: Hard
      sessionAffinitySeconds: 300
      sources:
        - type: Header
          name: X-Session-ID
        - type: Query
          name: session_id
        - type: Cookie
          name: session_sid
```

Admission rejects `sessionSticky` with an empty `sources` list.

### Session key sources

| `type` | `name` | Notes |
| ------ | ------ | ----- |
| `Header` | Header name | Case-insensitive. |
| `Query` | Query parameter | |
| `Cookie` | Cookie name | Case-sensitive. |
| `JWTClaim` | Claim name | Requires router JWT auth so the claim is available. |

## Store backend (router config)

The binding store is configured on the **router**, not on the ModelServer CRD.

| Backend | Behavior |
| ------- | -------- |
| `memory` (default) | Per-process map. Replicas do **not** share bindings. |
| `redis` | Shared across replicas. Startup fails if `redis.address` is missing or unreachable. |

Helm values:

```yaml
networking:
  kthenaRouter:
    sessionSticky:
      backend: memory   # or redis
      redis:
        address: "redis:6379"   # required when backend is redis
```

Equivalent ConfigMap snippet under `routerConfiguration`:

```yaml
sessionSticky:
  backend: redis
  redis:
    address: redis:6379
```

Use Redis whenever you run more than one router replica and need cross-replica stickiness.

## End-to-end example

To try it without a GPU, deploy the [mock model server](https://github.com/volcano-sh/kthena/blob/main/examples/kthena-router/LLM-Mock-ds1.5b.yaml) (3 replicas), then apply the [ModelServer](https://github.com/volcano-sh/kthena/blob/main/examples/kthena-router/ModelServer-sticky.yaml) shown above and a [ModelRoute](https://github.com/volcano-sh/kthena/blob/main/examples/kthena-router/ModelRoute-sticky.yaml) that routes the model name to it. Sticky is configured with header `X-Session-ID`.

```bash
kubectl apply -f https://raw.githubusercontent.com/volcano-sh/kthena/refs/heads/main/examples/kthena-router/LLM-Mock-ds1.5b.yaml
kubectl rollout status deploy/deepseek-r1-1-5b --timeout=240s
kubectl apply -f https://raw.githubusercontent.com/volcano-sh/kthena/refs/heads/main/examples/kthena-router/ModelServer-sticky.yaml -f https://raw.githubusercontent.com/volcano-sh/kthena/refs/heads/main/examples/kthena-router/ModelRoute-sticky.yaml
```

```bash
# Same session key → same backend (verify as below)
curl -s http://$ROUTER_IP/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "X-Session-ID: conv-1" \
  -d '{"model":"deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B","messages":[{"role":"user","content":"Hi"}]}'

curl -s http://$ROUTER_IP/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "X-Session-ID: conv-1" \
  -d '{"model":"deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B","messages":[{"role":"user","content":"Hi again"}]}'
```

**Try it out**: requests sent one at a time to idle pods often all land on the same pod, even without sticky, so they do not show the difference. Send them in parallel instead, first without a session key and then with the same key:

```bash
URL=http://$ROUTER_IP/v1/chat/completions
body='{"model":"deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B","messages":[{"role":"user","content":"Hi"}]}'
send() { seq 1 30 | xargs -P 15 -I{} curl -s -o /dev/null -H "Content-Type: application/json" -d "$body" "$@"; }
count() { kubectl logs -n kthena-system deploy/kthena-router | grep "POST /v1/chat/completions" | tail -n 30 | grep -o "selected_pod=[^ ]*" | sort | uniq -c; }

send $URL; count
```
```
  15 selected_pod=deepseek-r1-1-5b-78fb9549f7-8qz6d
   9 selected_pod=deepseek-r1-1-5b-78fb9549f7-fz8rx
   6 selected_pod=deepseek-r1-1-5b-78fb9549f7-mksm6
```

The first request with a new key creates the binding, so send it once before the burst. The 30 requests that follow all use that binding:

```bash
curl -s -o /dev/null -H "Content-Type: application/json" -H "X-Session-ID: conv-2" -d "$body" $URL
send $URL -H "X-Session-ID: conv-2"; count
```
```
  30 selected_pod=deepseek-r1-1-5b-78fb9549f7-8qz6d
```

Without a session key the requests are spread over the pods. With the same key, all of them go to one pod.

Different session keys get independent bindings. Omitting the session key disables sticky for that request only; other requests for the ModelServer still stick when they present a key.

Confirm stickiness as follows:

- **Aggregated ModelServers**: compare `selected_pod` in router access logs across requests that share the session key.
- **PD-disaggregated ModelServers**: compare `selected_pod` (decode pod) and `selected_prefill_pod` (prefill pod) in router access logs. With `backend: redis`, you can also inspect the binding (`pod` / `prefillPod` hash fields) for the mapping key.

After the bound Pod (or either side of a PD pair) becomes unselectable, the next request with the same key rebinds and the store is updated.

## PD-disaggregated ModelServers

When the ModelServer has a `PDGroup`, sticky binds the **complete Prefill/Decode pair**. A half pair is never preferred. In Hard mode, if either side fails filters or leaves the selectable set, the binding is cleared and a new pair is selected. In Soft mode, Decode and Prefill each receive the affinity bonus when they match the bound pair, and scoring may still choose a different complete pair.

## Limitations

- Sticky does not override `ModelRoute` weights among ModelServers.
- Memory store is not shared across router replicas; use Redis for multi-replica affinity.
- Bindings are scoped per ModelServer. The same session key on two ModelServers yields two independent bindings.
- Design details: [session sticky proposal](https://github.com/volcano-sh/kthena/blob/main/docs/proposal/kthena-router-session-sticky.md).
