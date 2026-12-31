# Fairness Scheduling

Kthena Router fairness scheduling prevents a single user from dominating a model's serving capacity during periods of contention. Instead of serving requests strictly in arrival order, the router maintains a per-model fairness queue and prioritizes users with lower recent usage.

This guide explains how fairness scheduling works, how to enable it, which configuration knobs are available, and how to verify that it is behaving as expected.

Fairness scheduling and [Session Boost](./session-boost) are **mutually exclusive** scheduling strategies. Enable user fairness with `ENABLE_FAIRNESS_SCHEDULING=true`, or session boost with `ENABLE_SESSION_BOOST=true`, but not both. Enabling both is a configuration error.

## Overview

When fairness scheduling is enabled, the router does the following for each request:

1. Extracts the user identity for the request.
2. Calculates a priority from the user's recent usage for that model.
3. Enqueues the request into a per-model priority queue.
4. Dequeues requests when the queue policy allows them to proceed.
5. Records token usage after the request completes so future requests reflect recent consumption.

The queue uses these rules:

- **Different users**: lower recent usage gets higher priority.
- **Same user**: requests remain FIFO by arrival time.
- **Same priority**: earlier requests win.

Fairness is enforced **per model**. Heavy usage on one model does not currently reduce a user's priority on a different model.

## Fairness Modes

The router supports two token-tracking strategies, selected with `FAIRNESS_MODE`:

- **`window`** (default): tracks usage in a sliding time window per `(user, model)` pair. Usage naturally decays as it falls outside the window. This is the original tracker described below.
- **`vtc`**: tracks a cumulative Virtual Token Counter per `(user, model)` pair, based on the VTC algorithm from the [S-LoRA fairness paper](https://arxiv.org/abs/2401.00588). Instead of a time window, each user's counter only grows with usage, and the queue prioritizes the lowest counter. Without correction, a user who goes idle for a while would rejoin the queue with a stale, low counter and unfairly jump ahead of users who kept sending requests the whole time. To prevent that, a user's counter is raised (never lowered) to the current minimum among active users the moment they re-enter the queue after being idle. As in S-LoRA, a user counts as active while any of their requests is queued or being served. To prevent unbounded memory growth in long-running routers with high user cardinality, idle entries (no in-flight requests) are evicted after `FAIRNESS_VTC_IDLE_TTL` (default 30m), which reclaims memory and resets accumulated usage history for users who remain idle past the TTL.

`vtc` is useful when recent-usage decay isn't the fairness property you want, for example when you want a long-lived, session-independent measure of how much of a model's capacity a user has consumed. Both modes are configured with the same `FAIRNESS_INPUT_TOKEN_WEIGHT` / `FAIRNESS_OUTPUT_TOKEN_WEIGHT` variables and plug into the same priority queue and metrics.

## How Priority Is Calculated

The fairness scheduler tracks usage per `(user, model)` pair, either recent usage in a sliding window (`window` mode) or a cumulative, non-decaying counter (`vtc` mode), depending on `FAIRNESS_MODE`.

First, the token tracker builds weighted historical usage:

$$
weighted\_tokens = input\_tokens \times inputTokenWeight + output\_tokens \times outputTokenWeight
$$

Then the queue priority is calculated as:

$$
priority = tokenWeight \times weighted\_tokens + requestNumWeight \times requestCount
$$

Lower priority values are served first.

In practice this means:

- Users with lower recent token usage move ahead of heavier users.
- You can optionally include request count in the score for workloads with many small requests.
- Input/output token cost and queue priority weighting are configured separately.

## Queue Behavior

The priority queue currently supports two dequeue modes:

- **QPS mode**: when `FAIRNESS_MAX_CONCURRENT=0`, the queue releases requests at a fixed maximum dequeue rate controlled by `FAIRNESS_MAX_QPS`.
- **Concurrency-gated mode**: when `FAIRNESS_MAX_CONCURRENT>0`, the queue allows only that many in-flight requests through the gate for a model at a time.

The queue also supports the following runtime protections:

- **Request-scoped timeout**: requests waiting too long in the queue time out.
- **Client disconnect handling**: cancelled requests are skipped instead of being sent downstream later.
- **Dequeue-time priority refresh**: when `FAIRNESS_PRIORITY_REFRESH_RETRIES > 0`, the priority of the candidate request (the heap root) is recalculated against current usage before it is released. If a fresher priority would put it behind another waiting request, it is reinserted and the next candidate is tried instead.
- **Heap rebuild fallback**: when dequeue-time refresh retries are exhausted *and* the current queue depth is at or below `FAIRNESS_REBUILD_THRESHOLD`, all queued item priorities are recalculated from current usage and the heap is fully rebuilt. This bounds the staleness of the entire queue while protecting against expensive rebuilds on large queues.

## Prerequisites

- A Kubernetes cluster with Kthena installed.
- A deployed `ModelRoute` and backend `ModelServer` for the model you want to protect.
- JWT authentication enabled on the router, see [Authentication Configuration](./config-router#authentication-configuration). Fairness scheduling uses the `sub` claim of the request's token as the user ID, and requests without a valid token are rejected with `401`. If authentication is not enabled, requests have no user ID. They are still served, but all of them get the lowest priority, so they are not scheduled fairly.

## Enable Fairness Scheduling

The simplest way to enable fairness scheduling is through the Helm values used by the Kthena Router chart.

```yaml
networking:
  kthenaRouter:
    fairness:
      enabled: true
      windowSize: "1h"
      inputTokenWeight: 1.0
      outputTokenWeight: 2.0
```

Apply the change with Helm:

```bash
helm upgrade --install kthena charts/kthena \
  --namespace kthena-system \
  --create-namespace \
  -f your-values.yaml
```

This config enables fairness scheduling and sets the token tracking window and token weighting used to accumulate recent usage.

## Advanced Configuration

The router supports additional fairness environment variables beyond the basic Helm values above. These can be set directly on the `kthena-router` Deployment when you need finer control over dequeue policy or queue scoring.

```yaml
env:
- name: ENABLE_FAIRNESS_SCHEDULING
  value: "true"
- name: FAIRNESS_QUEUE_TIMEOUT
  value: "45s"
- name: FAIRNESS_MAX_CONCURRENT
  value: "32"
- name: FAIRNESS_MAX_QPS
  value: "100"
- name: FAIRNESS_PRIORITY_TOKEN_WEIGHT
  value: "1.0"
- name: FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT
  value: "0.2"
- name: FAIRNESS_PRIORITY_REFRESH_RETRIES
  value: "2"
- name: FAIRNESS_REBUILD_THRESHOLD
  value: "64"
```

## Configuration Reference

### Core Settings

| Environment Variable           | Purpose                                               | Default              | Notes                                                                                                            |
| ------------------------------ | ----------------------------------------------------- | -------------------- | ---------------------------------------------------------------------------------------------------------------- |
| `ENABLE_FAIRNESS_SCHEDULING`   | Enables fairness scheduling in the router             | `false`              | Global feature switch. Mutually exclusive with `ENABLE_SESSION_BOOST`                                            |
| `FAIRNESS_MODE`                | Token-tracking strategy: `window` or `vtc`            | `window`             | See [Fairness Modes](#fairness-modes). Invalid values fall back to `window`                                       |
| `FAIRNESS_WINDOW_SIZE`         | Sliding window used to track recent usage             | runtime default `5m` | Only applies when `FAIRNESS_MODE=window`. The Helm chart default sets this to `1h` when fairness is enabled       |
| `FAIRNESS_VTC_IDLE_TTL`        | How long an idle user/model entry is retained before eviction | `30m`         | Only applies when `FAIRNESS_MODE=vtc`. Active entries are never evicted. Reclaims memory and resets usage history for users idle past TTL. Non-positive or unparsable values fall back to the default |
| `FAIRNESS_INPUT_TOKEN_WEIGHT`  | Weight applied to input tokens when recording usage   | `1.0`                | Used by the token tracker                                                                                        |
| `FAIRNESS_OUTPUT_TOKEN_WEIGHT` | Weight applied to output tokens when recording usage  | `2.0`                | Used by the token tracker                                                                                        |
| `FAIRNESS_QUEUE_TIMEOUT`       | Maximum time a request may wait in the fairness queue | `60s`                | Waiting longer returns a timeout (504) to the client. Applies only to the user-fairness queue, not session boost |

### Queue Policy Settings

| Environment Variable                | Purpose                                                                 | Default | Notes                                                  |
| ----------------------------------- | ----------------------------------------------------------------------- | ------- | ------------------------------------------------------ |
| `FAIRNESS_MAX_CONCURRENT`           | Maximum in-flight requests admitted per model through the fairness gate | `0`     | `0` disables semaphore mode and falls back to QPS mode |
| `FAIRNESS_MAX_QPS`                  | Maximum dequeue rate in QPS mode                                        | `100`   | Used only when `FAIRNESS_MAX_CONCURRENT=0`             |
| `FAIRNESS_PRIORITY_REFRESH_RETRIES` | Max dequeue-time refresh/reinsert attempts before heap rebuild          | `0`     | `0` disables dequeue-time refresh                      |
| `FAIRNESS_REBUILD_THRESHOLD`        | Queue size threshold controlling when heap rebuild is allowed           | `64`    | Helps bound rebuild cost                               |

### Priority Score Settings

| Environment Variable                   | Purpose                                                | Default | Notes                                            |
| -------------------------------------- | ------------------------------------------------------ | ------- | ------------------------------------------------ |
| `FAIRNESS_PRIORITY_TOKEN_WEIGHT`       | Weight of tracked token usage in the final queue score | `1.0`   | Multiplies the tracked weighted token total      |
| `FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT` | Weight of request count in the final queue score       | `0.0`   | Enables composite token + request-count priority |

## Choosing Good Settings

Start with the defaults unless you have a clear throughput or fairness issue to solve.

Recommended tuning guidance:

- **Latency-sensitive online serving**: use `FAIRNESS_MAX_CONCURRENT` so dequeue is tied to actual in-flight capacity instead of a fixed release rate.
- **Stable, simple rollout**: keep `FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT=0.0` and tune only token weights first.
- **Small-request-heavy workloads**: add a small non-zero `FAIRNESS_PRIORITY_REQUEST_NUM_WEIGHT` so users sending many tiny requests do not dominate the queue.
- **Rapidly changing usage patterns**: enable bounded refresh with `FAIRNESS_PRIORITY_REFRESH_RETRIES=1` or `2`.
- **Long prompts and expensive generations**: increase `FAIRNESS_OUTPUT_TOKEN_WEIGHT` if generated tokens are materially more expensive than prompt ingestion in your environment.

## Example Scenarios

### 1. Protect a Shared Model From Heavy Users

If user A has consumed far more recent tokens than user B on the same model, user B's next request is likely to run first. This reduces the chance that a single tenant monopolizes the model under load.

### 2. Preserve Order Within One User Session

If the same user sends several requests in sequence, Kthena preserves FIFO order for that user. Fairness applies across users, not by reordering a single user's own requests.

### 3. Match Admission to Backend Capacity

If the backend safely handles only 16 concurrent requests, set `FAIRNESS_MAX_CONCURRENT=16`. The queue then becomes capacity-aware instead of pushing requests at a fixed rate that may be too low or too high for the backend.

## Verify Fairness Scheduling

### 1. Check Router Environment

```bash
kubectl -n kthena-system get deployment kthena-router -o yaml | grep FAIRNESS
```

Confirm that the router is running with the fairness variables you expect.

### 2. Inspect Prometheus Metrics

Port-forward the router metrics endpoint:

```bash
kubectl -n kthena-system port-forward svc/kthena-router-metrics 9090:9090
```

Then inspect fairness metrics:

```bash
curl -s http://localhost:9090/metrics | grep kthena_router_fairness_queue
```

Key metrics to watch:

- `kthena_router_fairness_queue_size`
- `kthena_router_fairness_queue_duration_seconds`
- `kthena_router_fairness_queue_cancelled_total`
- `kthena_router_fairness_queue_dequeue_total`
- `kthena_router_fairness_queue_inflight`
- `kthena_router_fairness_queue_priority_refresh_total`
- `kthena_router_fairness_queue_heap_rebuild_total`

Fairness metrics are aggregated per model. Their `user_id` label is fixed to
`_all`; raw user identities are not exported, which bounds Prometheus series
cardinality and avoids exposing identity data.

### 3. Compare Competing Users

Generate concurrent traffic from at least two users against the same model. Under contention, the user with lower recent usage should observe shorter queue wait times than the heavier user.

## Operational Notes

- Fairness is **per model**, not cross-model.
- Token history is **in memory** on each router instance. In a multi-replica router deployment, fairness state is not shared across replicas.
- Requests without a resolved user identity cannot be scheduled fairly.
- Queue timeout, cancellation handling, and priority refresh are router-side behaviors; they do not require changes to `ModelRoute` resources.

## Troubleshooting

### Router logs `user ID not found in request <request-id>`

The request has no user ID because JWT authentication is not enabled on the router. The request is still served, but with the lowest priority, behind every request that has a user ID. Enable authentication as described in [Authentication Configuration](./config-router#authentication-configuration) so that each request carries a token whose `sub` claim identifies the user.

### Fairness is enabled but throughput is lower than expected

If `FAIRNESS_MAX_CONCURRENT=0`, the queue runs in fixed-QPS mode. Increase `FAIRNESS_MAX_QPS` or switch to concurrency-gated mode with `FAIRNESS_MAX_CONCURRENT`.

### Queue wait times remain high even after enabling fairness

Fairness improves distribution during contention, but it does not create capacity. If all backends are saturated, queue wait time will still grow. Combine fairness with autoscaling and observability to identify true capacity limits.

### Priority does not seem to react quickly enough to recent traffic

Reduce `FAIRNESS_WINDOW_SIZE` for more responsiveness, or enable dequeue-time refresh with `FAIRNESS_PRIORITY_REFRESH_RETRIES`.

## Related Guides

- [Session Boost Queue](./session-boost) — the mutually exclusive prefix-cache strategy
- [Router Routing](./router-routing)
- [Router Rate Limiting](./rate-limit)
- [Router Observability](./router-observability)
