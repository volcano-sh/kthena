# Least Request Plugin

The `least-request` plugin is a filter and score plugin for the Kthena Router scheduler that keeps requests away from busy pods.

## Overview

The plugin has two parts:

- **Filter** removes pods that have too many waiting requests.
- **Score** prefers the pod with the least work.

The Helm chart enables both by default.

## How It Works

The plugin uses three numbers for each pod:

| Number     | Meaning                                         | Comes from                          |
| ---------- | ----------------------------------------------- | ----------------------------------- |
| `waiting`  | Requests waiting in the engine                  | Engine metrics, read every second   |
| `running`  | Requests the engine is working on               | Engine metrics, read every second   |
| `onFlight` | Requests sent to the pod that have not finished | The router, updated right away      |

The Filter removes a pod when `waiting` reaches `maxWaitingRequests`.

The Score calculates a load for each pod and prefers the pod with the lowest load:

```text
load = inflightRequestWeight × onFlight + waitingRequestWeight × max(onFlight - running, 0)
```

`onFlight - running` estimates how many requests are waiting right now. The engine metrics can be up to a second old, so a pod can report no waiting requests and still get a low score.

## When to Use

- **Both**: a good choice for most cases.
- **Filter only**: another plugin, such as [`prefix-cache`](./prefix-cache), chooses the pod, but pods with too many waiting requests are skipped.
- **Score only**: requests are never rejected because pods are busy.

With the Filter on, a request fails with `503` if every pod has reached `maxWaitingRequests`.

## Configuration

This example enables both, with the default values:

```yaml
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
          inflightRequestWeight: 1
          waitingRequestWeight: 100
      plugins:
        Filter:
          enabled:
            - least-request
        Score:
          enabled:
            - name: least-request
              weight: 1
```

For Filter only, use another plugin under `Score`. For Score only, remove `least-request` from `Filter`.

Restart the router after a change:

```bash
kubectl rollout restart deployment/kthena-router -n <namespace>
```

:::note
The two weights do not work in v1.1.0, which always uses 1 and 100.
:::

## Example with Two Pods

Each pod can run 8 requests at a time, and `maxWaitingRequests` is 3.

| Step                                   | Pod | waiting | running | onFlight | Load               | Chosen |
| -------------------------------------- | --- | ------: | ------: | -------: | ------------------ | ------ |
| 1. B has just received 3 requests      | A   |       0 |       8 |        8 | 8 + 100 × 0 = 8    | ✓      |
|                                        | B   |       0 |       0 |        3 | 3 + 100 × 3 = 303  |        |
| 2. A receives 3 more requests          | A   |       0 |       8 |       11 | 11 + 100 × 3 = 311 |        |
|                                        | B   |       0 |       3 |        3 | 3 + 100 × 0 = 3    | ✓      |
| 3. The router reads A's new metrics    | A   |       3 |       8 |       11 | Removed by Filter  |        |
|                                        | B   |       0 |       3 |        3 | 3 + 100 × 0 = 3    | ✓      |

- **Step 1**: B looks busy only because the router has not read its new metrics yet, so A is chosen.
- **Step 2**: B's metrics are now up to date. A's metrics do not show the 3 new requests yet, but the Score already avoids A.
- **Step 3**: A's metrics show 3 waiting requests, so the Filter removes A.

These settings change the result:

- **`waitingRequestWeight`**: a lower value makes the problem in step 1 smaller. With `1`, B is chosen in step 1.
- **`maxWaitingRequests`**: with the default of 10, the Filter would not remove A in step 3. A lower value removes busy pods sooner, but can cause more `503` errors.
- **`METRICS_SCRAPE_INTERVAL`**: how often the router reads the engine metrics, `1s` by default. This is an environment variable of the router. A shorter interval makes step 1 end sooner, but the router reads metrics more often.
- **`BACKEND_MAX_RESPONSE_BYTES`**: how much of one `/metrics` or `/v1/models` response of a pod the router reads, `10485760` (10 MiB) by default. This is an environment variable of the router. For a pod over the limit the router keeps the last values it read and logs a warning.

## Multiple Routers

Without Redis, a router only knows about its own requests, so the Score can choose a pod that is busy with requests from other routers. Keep the Filter on in this case.

With Redis, routers share their `onFlight` counts every 100ms. To set it up, follow the [Redis example](https://github.com/volcano-sh/kthena/tree/main/examples/redis) and restart the routers.

If Redis is down, the router still handles requests:

- **Redis stops while routers are running**: after 3 seconds, each router uses only its own counts. Sharing starts again when Redis is back.
- **Redis is down when a router starts**: the router uses only its own counts until you restart it.

:::note
This is how versions after v1.1.0 work. In v1.1.0, a router crash or a Redis error can leave wrong counts in Redis. After upgrading all routers, you can delete the old `kthena:on-flight-requests` key.
:::

## Checking the Numbers

To see `waiting` and `running`:

```bash
kubectl port-forward deployment/kthena-router 15000:15000 -n <namespace>
curl -s http://localhost:15000/debug/config_dump/pods | jq '.pods[] | {name, metrics}'
```

To see `onFlight`, read it from Redis. Each router has its own entry:

```bash
redis-cli ZRANGE 'kthena:{on-flight}:routers' 0 -1
redis-cli HGETALL 'kthena:{on-flight}:router:<router-id>'
```
