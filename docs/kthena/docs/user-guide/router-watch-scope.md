# Router Watch Scope

## Overview

By default Kthena Router watches every ModelRoute, ModelServer and
ExternalModelProvider in the cluster, tracks the Pods selected by every
ModelServer, and scrapes metrics from all of them. This is the simplest setup
when a single router serves every model in the cluster.

A watch scope limits the objects the router watches to one namespace, to
objects that carry a set of labels, or to both. Typical use cases are:

- **Smaller deployments**: run a router that serves only the models of one
  team or one application, without caching and scraping the rest of the
  cluster.
- **Isolation**: give a group of models a dedicated router, so that its
  traffic, scheduling state and failures do not affect other models.
- **Large clusters**: reduce the memory, API server load and metrics scraping
  of a router when the cluster hosts many models.

The watch scope is set in the `watchScope` section of the router
configuration. It is read only at startup.

## How it works

| Resource | Filtered by `namespace` | Filtered by `labelSelector` |
| -------- | ----------------------- | --------------------------- |
| ModelRoute | Yes | Yes |
| ModelServer | Yes | Yes |
| ExternalModelProvider | Yes | Yes |
| Credential Secrets of ExternalModelProviders | Yes | No |
| Pods | Yes | No |

- **Namespace**: when `namespace` is set, the router lists and watches the
  resources above only in that namespace. Objects in other namespaces are
  invisible to the router.
- **Label selector**: when `labelSelector.matchLabels` is set, the router only
  watches ModelRoutes, ModelServers and ExternalModelProviders that carry all
  of these labels. The selector is sent to the API server, so unselected
  objects are never cached.
- **Both**: when both are set, an object must be in the namespace **and**
  carry the labels.

Pods are not filtered by the label selector, because workload Pods carry the
labels of their workload, not of the ModelServer. The router still only tracks
and scrapes the Pods that match the `workloadSelector` of a watched
ModelServer, so a scope that selects fewer ModelServers also reduces the Pods
the router tracks and the metrics it scrapes.

## Configuration

| Parameter | Type | Default | Description |
| --------- | ---- | ------- | ----------- |
| `watchScope.namespace` | string | `""` | Namespace whose resources the router watches. Empty watches all namespaces. |
| `watchScope.labelSelector.matchLabels` | map[string]string | none | Labels a ModelRoute, ModelServer or ExternalModelProvider must carry to be watched. Empty watches all of them. |

Only `matchLabels` is supported; `matchExpressions` and any other field are
rejected. When neither field is set, or `watchScope` is omitted, the router
watches the whole cluster as before.

### With Helm

Set the watch scope with the `networking.kthenaRouter.watchScope` values:

```yaml
networking:
  kthenaRouter:
    watchScope:
      namespace: team-a
      labelSelector:
        matchLabels:
          kthena.io/router: team-a
```

```bash
helm upgrade --install kthena oci://ghcr.io/volcano-sh/charts/kthena \
  -n kthena-system --reuse-values -f watch-scope-values.yaml
```

The chart renders the values into the `kthena-router-config` ConfigMap. The
router does not reload this ConfigMap, so restart it after changing the watch
scope:

```bash
kubectl -n kthena-system rollout restart deployment/kthena-router
```

The chart fails to render when `watchScope` is set together with
`networking.kthenaRouter.gatewayAPI.enabled`, or when `watchScope` contains a
field other than `namespace` and `labelSelector.matchLabels`.

When the [tokenizer service](./tokenizer-service.md) is enabled, the chart
also passes the scope to `kthena-tokenizer` through the `WATCH_NAMESPACE` and
`WATCH_LABEL_SELECTOR` environment variables, so it only loads tokenizers for
the ModelServers the router watches.

### With the router configuration file

Without Helm, add the `watchScope` section to the router configuration file
(`/etc/config/routerConfiguration.yaml` by default, or the file passed with
`--router-config`), next to the scheduler and authentication sections:

```yaml
watchScope:
  namespace: team-a
  labelSelector:
    matchLabels:
      kthena.io/router: team-a
```

When the router starts with a watch scope, it logs it:

```text
Router watch scope: namespace=team-a, labelSelector=kthena.io/router=team-a
```

## Semantics

### Every object of a route must be in scope

A ModelRoute refers to ModelServers and ExternalModelProviders by name in its
own namespace. The router resolves these references only among the objects it
watches, so an object outside the scope behaves exactly as if it did not
exist:

- A request for the model of an unselected ModelRoute fails with
  `404 route not found`.
- A selected ModelRoute that targets an unselected ModelServer fails with
  `404 can't find model server: <name>`.
- A selected ModelRoute that targets an unselected ExternalModelProvider fails
  with `404 can't find external model provider: <name>`.

When you use a label selector, label the ModelRoute **and** every ModelServer
and ExternalModelProvider it targets, in every rule.

### Label changes take effect without a restart

The label selector is evaluated by the API server on every change, so:

- Adding the labels to an object makes the router pick it up, just like a
  newly created object.
- Removing the labels from an object makes the router drop it, just like a
  deleted object. Requests for its model then fail with `404 route not found`.

Changing the `watchScope` itself requires a router restart.

### Validation

The watch scope is validated at startup. The router refuses to start, and
logs the reason, when:

- `namespace` is not a valid namespace name (a DNS-1123 label).
- A key or value in `matchLabels` is not a valid Kubernetes label key or value.
- `watchScope` or `labelSelector` contains an unknown field, such as
  `namespaces` or `matchExpressions`, so that a typo cannot silently widen the
  scope.
- `watchScope` is set together with `--enable-gateway-api` or
  `--config-source=file` (see [Limitations](#limitations)).

## Example

This example runs a router that only serves the models of namespace `team-a`
labeled `kthena.io/router: team-a`.

1. Configure and restart the router as described in
   [Configuration](#configuration).

2. Create a labeled ModelServer and ModelRoute in `team-a`, plus a ModelRoute
   without the label:

   ```yaml
   apiVersion: networking.serving.volcano.sh/v1alpha1
   kind: ModelServer
   metadata:
     name: qwen
     namespace: team-a
     labels:
       kthena.io/router: team-a
   spec:
     workloadSelector:
       matchLabels:
         app: qwen
     workloadPort:
       port: 8000
     model: Qwen/Qwen2.5-0.5B-Instruct
     inferenceEngine: vLLM
   ---
   apiVersion: networking.serving.volcano.sh/v1alpha1
   kind: ModelRoute
   metadata:
     name: qwen
     namespace: team-a
     labels:
       kthena.io/router: team-a
   spec:
     modelName: qwen
     rules:
     - name: default
       targetModels:
       - modelServerName: qwen
   ---
   apiVersion: networking.serving.volcano.sh/v1alpha1
   kind: ModelRoute
   metadata:
     name: qwen-unlabeled
     namespace: team-a
   spec:
     modelName: qwen-unlabeled
     rules:
     - name: default
       targetModels:
       - modelServerName: qwen
   ```

3. Send requests to the router:

   ```bash
   # Served: the ModelRoute and ModelServer are in scope.
   curl -s http://$ROUTER_IP/v1/chat/completions \
     -H "Content-Type: application/json" \
     -d '{"model": "qwen", "messages": [{"role": "user", "content": "Hello"}]}'

   # 404 route not found: the ModelRoute does not carry the label.
   curl -s http://$ROUTER_IP/v1/chat/completions \
     -H "Content-Type: application/json" \
     -d '{"model": "qwen-unlabeled", "messages": [{"role": "user", "content": "Hello"}]}'
   ```

4. Label the second ModelRoute. The router serves it shortly after, without a
   restart:

   ```bash
   kubectl -n team-a label modelroute qwen-unlabeled kthena.io/router=team-a
   ```

You can check what the router watches with its debug endpoints, for example
`/debug/config_dump/modelroutes` and `/debug/config_dump/pods`. See
[Debug and pprof endpoints](./router-observability.md#debug-and-pprof-endpoints).

## Running several scoped routers

The Helm chart installs a single router. Its ClusterRole, webhook
configuration and other cluster-scoped objects have fixed names, so the chart
cannot be installed twice in one cluster. To run additional routers with their
own scope, deploy them next to the chart-managed router:

1. Create a ConfigMap with the router configuration and the new
   `watchScope`, for example `kthena-router-team-b-config`.
2. Copy the `kthena-router` Deployment and Service under new names, for
   example `kthena-router-team-b`, and change the Pod labels and the Service
   selector so they select only the new router.
3. Keep the `kthena-router` ServiceAccount, so the new router has the same
   permissions.
4. Mount the new ConfigMap at `/etc/config/routerConfiguration.yaml`, or set
   `--router-config` to where it is mounted.
5. Start the new router with `--enable-webhook=false`. The chart-managed router
   already serves the validating webhook for the whole cluster.
6. If the copied Deployment runs the `kthena-tokenizer` sidecar, set its
   `WATCH_NAMESPACE` and `WATCH_LABEL_SELECTOR` environment variables to the
   new scope, for example `kthena.io/router=team-b`.

Give every router a disjoint scope: an object should be watched by at most one
router. ExternalModelProvider status is written by the routers that watch it,
so overlapping scopes make routers overwrite each other's status.

Do not share a Redis instance between routers with different scopes. Redis
state is keyed without the router's scope, for example:

- Global rate limiting keys token buckets by model name, so routers that serve
  the same model name from different namespaces share one bucket and overwrite
  each other's limits.
- The Batch API uses the same job queue for every router, so a router can pick
  up a job for a model it does not serve.
- The `kvcache-aware` plugin removes the cache entries of Pods it does not
  track, which includes every Pod outside its scope.

Give each scoped router its own Redis instance, or disable the features that
need Redis on the additional routers.

## Limitations

- **Gateway API**: the watch scope is not supported together with Gateway API
  mode (`--enable-gateway-api`, Helm `networking.kthenaRouter.gatewayAPI.enabled`),
  including the Gateway Inference Extension. The router refuses to start when
  both are configured. Support may be added later.
- **File-based resources**: the watch scope applies only to resources watched
  on the Kubernetes API server. With `--config-source=file` the router refuses
  to start; put only the wanted objects in the configuration directory
  instead. See [Standalone Router](./standalone-router.md).
- **Single namespace**: `namespace` accepts one namespace. To serve models from
  several namespaces with one router, leave `namespace` empty and use a label
  selector.
- **Validating webhook**: the router's validating webhook is not scoped. It
  still validates ModelRoutes, ModelServers and ExternalModelProviders in every
  namespace.
- **Permissions**: the watch scope is not an authorization boundary. The
  router keeps the cluster-wide permissions granted by its ClusterRole; a
  router that must not read other namespaces needs RBAC restricted separately.
- **Restart required**: the router reads `watchScope` only at startup.
