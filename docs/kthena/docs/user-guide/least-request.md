# Least Request Plugin

The `least-request` plugin helps the Kthena Router avoid sending work to busy inference pods. It can act as a filter, a score plugin, or both.

## Overview

| Use | Signal | Effect |
| --- | --- | --- |
| Filter only | Waiting requests reported by the engine at its last scrape | Removes pods whose waiting count is greater than or equal to `maxWaitingRequests`. |
| Score only | Router-tracked in-flight requests and the engine's last reported running count | Gives less loaded candidates higher scores without imposing a queue cutoff. |
| Filter and Score | Both signals | Excludes pods at the queue threshold, then ranks the remaining candidates. |

Use Filter when you want a queue threshold on each candidate pod. Use Score when you prefer to keep candidates eligible and steer work toward lower load. Using both lets you tune the cutoff separately from the ranking.

## Configuration

Set the scheduler configuration in the router ConfigMap. The example below enables both extension points. Replace the namespace with the router's namespace. For an existing installation, merge the scheduler settings into its existing configuration and restart the router pods so they read the update. See [Inference Router Customization](./config-router) for how to configure other plugins.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kthena-router-config
  namespace: kthena-system
data:
  routerConfiguration: |-
    scheduler:
      pluginConfig:
        - name: least-request
          args:
            maxWaitingRequests: 4
            inflightRequestWeight: 1
            waitingRequestWeight: 10
      plugins:
        Filter:
          enabled:
            - least-request
        Score:
          enabled:
            - name: least-request
              weight: 1
```

To use Filter only, list `least-request` under `Filter.enabled` and omit it from `Score.enabled`. To use Score only, list it under `Score.enabled` with a weight and omit it from `Filter.enabled`. The outer Score `weight` controls how this plugin combines with other score plugins. The weights in `args` control this plugin's load calculation.

## Two-pod example

For each eligible pod, the plugin computes:

```text
estimatedQueued = max(onFlight - running, 0)
load = inflightRequestWeight × onFlight + waitingRequestWeight × estimatedQueued
```

Lower load gives a higher score. With the example settings above:

| Pod | Waiting at last scrape | Running at last scrape | Router in flight | Estimated queued | Load |
| --- | ---: | ---: | ---: | ---: | ---: |
| A | 0 | 2 | 5 | 3 | 35 |
| B | 1 | 3 | 3 | 0 | 3 |

Both pass the threshold of 4. Pod B scores higher even though it reported more waiting requests. Pod A has three more requests in flight than the engine last reported as running. With only this scoring plugin, B is preferred. Other score plugins can affect the final choice.

- If B later reports 4 waiting requests, Filter excludes it before scoring. With Score only, B stays eligible.
- Setting `waitingRequestWeight: 0` ranks by in-flight requests only. In this example B still ranks higher, but A's load drops from 35 to 5.
- If A's next scrape reports 5 running and its in-flight count stays at 5, its estimated queue drops to zero and its load drops to 5. The engine metrics refresh every second by default. A longer `METRICS_SCRAPE_INTERVAL` lets the difference between recent dispatches and the last engine scrape persist longer. A shorter interval increases scrape traffic.

## Multiple routers and Redis

Each router counts its own in-flight requests immediately. Without Redis-backed sharing, a router only sees the requests it dispatched. To share load across replicas, configure the routers to use the same Redis instance through the router Redis settings, including `REDIS_HOST`. On current `main`, each router publishes its own counts and refreshes peer counts on a 100 ms interval. Peer counts are snapshots and can lag behind local dispatches.

If a router crashes, its last published counts expire after three seconds. A router that starts without a working Redis connection uses local counts. During a Redis outage, a router keeps its most recent peer snapshot until it is three seconds old, then uses local counts until a Redis read succeeds again. Filter continues to use the engine-reported waiting count.
