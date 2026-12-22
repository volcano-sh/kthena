# Router Watch Scope

## Overview

By default Kthena Router watches every ModelRoute, ModelServer and
ExternalModelProvider in the cluster, tracks the Pods selected by every
ModelServer, and scrapes metrics from all of them. This is the simplest setup
when a single router serves every model in the cluster.

A watch scope limits the router to one namespace, optionally filtering
objects in that namespace by label. Typical use cases are:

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

Pods are not filtered by the label selector, because workload Pods carry the
labels of their workload, not of the ModelServer. The router still only tracks
and scrapes the Pods that match the `workloadSelector` of a watched
ModelServer, so a scope that selects fewer ModelServers also reduces the Pods
the router tracks and the metrics it scrapes.

## Configuration

| Parameter | Type | Default | Description |
| --------- | ---- | ------- | ----------- |
| `watchScope.namespace` | string | `""` | Namespace to watch. Required for non-empty `matchLabels`. |
| `watchScope.labelSelector.matchLabels` | map[string]string | `{}` | Labels required within the namespace. Quote values such as `"1.10"` to preserve the exact string. |

There are three supported scopes. Omitting `watchScope`, `labelSelector` or
`matchLabels` has the same effect as leaving the corresponding mapping empty.

| `namespace` | `labelSelector.matchLabels` | Result |
| ----------- | --------------------------- | ------ |
| Omitted or empty | Omitted or empty | Watch the entire cluster (default). |
| `team-a` | Omitted or empty | Watch all resources listed above in `team-a`. |
| `team-a` | `{"team": "blue"}` | Watch matching routing resources in `team-a`, plus Pods and credential Secrets in that namespace. |
| Omitted or empty | Non-empty | Invalid. Helm and the router reject cross-namespace label selection. |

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
helm upgrade --install blue oci://ghcr.io/volcano-sh/charts/kthena \
  -n kthena-system --create-namespace --set workload.enabled=false \
  -f watch-scope-values.yaml
```

The target namespace must exist before installation unless Helm creates it
as the release namespace. The chart renders the scope into `kthena-blue-router-config`
and rolls out the router when the rendered configuration changes.

To change the watch namespace or label selector, update `watch-scope-values.yaml`
and rerun the `helm upgrade --install` command above with the release's full
values. **Do not edit the generated ConfigMap directly.** Restarting the router
alone leaves the tokenizer's environment variables, webhook selectors and
RBAC bindings unchanged. After a namespace change, the router may lack
permission to list or watch resources in the new namespace.

The chart rejects a non-empty scope with `networking.kthenaRouter.gatewayAPI.enabled`,
unknown scope fields and non-string namespace or label values. For names such
as `0` or `false`, quote the value in YAML or use `--set-string` on the command line.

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

For a non-Helm deployment, update the router configuration, the tokenizer's
`WATCH_NAMESPACE` and `WATCH_LABEL_SELECTOR`, webhook selectors and RBAC
permissions together as applicable. Restart the router and any affected
tokenizers to pick up the new settings.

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
- Removing a required label from a ModelRoute makes the router drop the route
  (`404 route not found`). Removing it from a ModelServer instead leaves the
  route selected but makes that backend unavailable (`404 can't find model server`).
  The router stops tracking Pods that no other selected ModelServer uses.

This applies to resource labels, not to the router's `watchScope` configuration.
For Helm deployments, [upgrade the release](#with-helm) to change the scope.

### Validation

The watch scope is validated at startup. The router refuses to start, and
logs the reason, when:

- `namespace` is not a valid namespace name (a DNS-1123 label).
- `matchLabels` is non-empty but `namespace` is omitted or empty.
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

Use a distinct Helm release name for each router in the **installation namespace**.
The **watch namespace** can be the same or different. Install the workload
controller at most once; set `workload.enabled=false` for router-only releases.
For example, install two routers in `kthena-system` that serve different
sets of models in an existing `team-a` namespace:

```bash
helm upgrade --install blue oci://ghcr.io/volcano-sh/charts/kthena \
  -n kthena-system --create-namespace --set workload.enabled=false \
  --set networking.kthenaRouter.watchScope.namespace=team-a \
  --set-string networking.kthenaRouter.watchScope.labelSelector.matchLabels.team=blue

helm upgrade --install green oci://ghcr.io/volcano-sh/charts/kthena \
  -n kthena-system --create-namespace --set workload.enabled=false \
  --set networking.kthenaRouter.watchScope.namespace=team-a \
  --set-string networking.kthenaRouter.watchScope.labelSelector.matchLabels.team=green
```

Send requests to `kthena-blue-router.kthena-system.svc` or
`kthena-green-router.kthena-system.svc`. To watch a whole namespace, omit
the `--set-string` line. Upgrade each release independently, or remove just
one with `helm uninstall blue -n kthena-system`.

Scoped releases have separate Deployments, Services, ConfigMaps, ServiceAccounts
and webhook certificates. The chart creates watch Roles and RoleBindings in
`team-a` for the respective ServiceAccounts. When using standalone tokenizers,
point each router's tokenizer endpoint at its own Service, for example
`http://kthena-blue-tokenizer.kthena-system.svc:8100`. If you override TLS
Secret names, use distinct names per release. For Service names and related
resources, the chart replaces dots with hyphens. If the release name contains
a dot, exceeds 41 characters, or ends in a hyphen followed by exactly 10
lowercase hexadecimal digits, the chart uses up to 30 normalized characters
followed by a hyphen and the first 10 hexadecimal digits of the original
name's SHA-256 hash. This reserves the generated suffix so a release named
`team-blue-87c5cc7f0a` does not reuse the Service name generated for `team.blue`.

An omitted or empty scope keeps the original names, including `kthena-router`.
Use at most one cluster-wide installation. Switching between scoped and
cluster-wide modes changes the Service name; update clients accordingly.

The default cluster-wide router can coexist with these releases. Its webhook
validates every namespace. Each scoped release registers a separate webhook
with a `namespaceSelector` for the watch namespace and an `objectSelector`
when labels are set. Kubernetes can call more than one webhook for the same
request. On updates, an object selector matches either the old or new object.
Each scoped router can get and update only its own cluster-scoped
`ValidatingWebhookConfiguration` to maintain its CA bundle; it does not watch
cluster-scoped objects. Set `networking.kthenaRouter.webhook.enabled=false`
to omit that webhook and its cluster permissions.

Prefer disjoint scopes. If a cluster-wide router also runs, it serves the
scoped routes too. Routers watching the same ExternalModelProvider can
overwrite each other's status.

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
need Redis on the additional routers. The `blue` release reads Redis settings
from the optional `blue-redis-config` ConfigMap and `blue-redis-secret` Secret
in the installation namespace, not the global router's `redis-config` and
`redis-secret`. Set `REDIS_HOST` explicitly when using Redis-backed features.

## Limitations

- **Gateway API**: the watch scope is not supported together with Gateway API
  mode (`--enable-gateway-api`, Helm `networking.kthenaRouter.gatewayAPI.enabled`),
  including the Gateway Inference Extension. The router refuses to start when
  both are configured. Support may be added later.
- **File-based resources**: the watch scope applies only to resources watched
  on the Kubernetes API server. With `--config-source=file` the router refuses
  to start; put only the wanted objects in the configuration directory
  instead. See [Standalone Router](./standalone-router.md).
- **Single namespace**: use separate scoped releases for different namespaces
  or one cluster-wide router for all namespaces.
- **Permissions**: Kubernetes RBAC does not restrict list/watch by label.
  Label selection is not a security boundary within a namespace. For non-Helm
  deployments, configure RBAC and webhook selectors separately; `watchScope`
  alone changes only the informers.
- **Restart required**: the router reads `watchScope` only at startup.
