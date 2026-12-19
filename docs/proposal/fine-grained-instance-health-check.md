---
title: Fine-Grained Instance Health Check for Kthena Router
authors:
- "@helloworldGT"
reviewers:
- TBD
approvers:
- TBD

creation-date: 2026-03-20

---

## Fine-Grained Instance Health Check for Kthena Router

### Summary

Kthena Router's current health-check mechanism primarily relies on Pod connectivity (TCP/HTTP Ping), lacking awareness of individual instance internal states, business logic health, and real-time traffic quality. This proposal introduces a fine-grained instance health-check mechanism that combines active probing and passive observation to track vLLM instance health, adjust traffic weights, isolate faults, and support gradual recovery.

### Motivation

#### Current Limitations

- **Coarse-grained health checks:** Checks typically operate at Service level or report simple instance up/down status. They cannot distinguish partially unavailable or degraded instances.
- **Slow fault detection:** Active probes may have detection cycles of 10 seconds or more, allowing faulty instances to continue receiving traffic during that window.
- **Lack of business-load awareness:** Network-connectivity checks cannot detect a hung instance, request timeouts, or queuing.
- **Aggressive fault recovery:** An instance may receive full traffic immediately after recovery, causing a thundering-herd effect.

#### User Pain Points

- **SRE/Ops:** Need faster fault isolation, fewer error-rate alerts, and automatic recovery after a fault is resolved.
- **Developers:** Want the Router to recognize business-defined health beyond port availability, such as queue depth, memory use, or model-loading status.

#### Goals

- Maintain an independent, observable health state for each backend instance.
- Support configurable active health checks and passive checks based on request traffic or instance load.
- Adjust traffic weights based on health and isolate faulty instances.
- Gradually restore traffic after an instance recovers.
- Expose health information through metrics, logs, and a status endpoint.
- Keep health checks from adding significant latency to request forwarding.

#### Non-Goals

- Require business-code changes or a specific SDK. Standard HTTP/gRPC protocols should be used, with support for custom headers.
- Require global consistency for health state. State is primarily local to each Router, with centralized consistency optional.

### Proposal

Add an independent health-check module to the Router request-scheduling flow. It combines active checks, fault-event detection, hang detection, and request-traffic analysis. The load balancer uses health information when selecting instances, isolates faulty instances, and gradually restores traffic after recovery.

The expected outcome is to:

- Detect and isolate faulty instances within seconds.
- Gradually restore traffic during a warm-up period.
- Provide health visibility through metrics and status endpoints.
- Keep health checking from materially affecting request-forwarding latency.

Success is measured by reduced error rates during instance failures, faster detection and recovery, improved availability, and positive feedback from SREs and developers on observability.

#### User Stories (Optional)

##### Story 1: SRE Fault Management

As an SRE, when instances start experiencing problems, I want the Router to detect faults within seconds and shift traffic away from faulty instances. After repair, I want traffic to return gradually to avoid sudden load spikes.

##### Story 2: Developer Health Insights

As a service developer, I want to define health-check endpoints that reflect application health rather than port availability, so the Router can use business health indicators such as queue depth, memory use, and model-loading status.

#### Notes/Constraints/Caveats (Optional)

**Key constraints and considerations:**

- Health checks must not add significant latency to request forwarding.
- The Router must handle network partitions without excessive false positives.
- Configuration should balance flexibility and ease of use.
- Existing routing configurations must remain compatible.
- Health checks must not consume excessive CPU or memory.

**Core concepts:**

- **Health Score:** Numerical representation of instance health from 0 to 100.
- **State Machine:** Instance health transitions between states with defined triggers.
- **Active vs. Passive:** Complementary approaches to health assessment.
- **Weight Adjustment:** Load balancing based on health scores.
- **Observability:** Metrics, logs, and status endpoints for monitoring.

**Related work:** [PR #1367](https://github.com/volcano-sh/kthena/pull/1367) also changes Router behavior based on backend request failures. Its scope should be considered when reviewing the passive-health portion of this proposal.

#### Risks and Mitigations

**Technical risks:**

- False positives or false negatives in health detection.
- Increased resource consumption.
- State-management complexity.
- Performance degradation under load.

**Mitigations:** Use configurable thresholds, sampling strategies, efficient data structures, and thorough testing.

**Security review:** Review authentication and authorization for health-check endpoints. Validate network rules and access controls, and review authentication to prevent endpoint abuse.

**UX review:** Review configuration usability, monitoring dashboards, API design, and documentation with the product, developer-experience, and SRE teams.

**External stakeholders:** Platform engineering for deployment considerations and the monitoring team for metrics integration.

### Design Details

#### Instance Health State Model

##### Worker Pod States

| State | Meaning |
| --- | --- |
| Deploying | The worker is starting; not all checks have passed. |
| Running | All checks are normal and the worker can provide service. |
| Fault | Checks identify a fault and the worker cannot provide normal service. |

##### Inference Instance States

| State | Proposed condition |
| --- | --- |
| Running | No faulty or deploying worker exists (`!isFaultExists` and `!isDeployingExists`); the instance can serve (`canService = true`). |
| Concerning | A faulty or deploying worker exists (`isFaultExists || isDeployingExists`), but the instance can serve (`canService = true`). |
| Deploying | No faulty worker exists, a deploying worker exists, and the instance cannot serve. |
| Fault | A faulty worker exists and the instance cannot serve. |

#### Check Mechanisms

##### Active Health Check

Support active health checks for prefill/decode worker nodes. The initial example is HTTP `GET /health` every 10 seconds, with a 5-second timeout and traffic removal after 3 failures.

**Protocol support:** HTTP (GET/POST), TCP, and gRPC Health Checking Protocol.

**Configuration options:**

- `periodSeconds`: Probe interval; default 10 seconds.
- `timeout`: Probe timeout; default 5 seconds.
- `failureThreshold`: Consecutive failures before marking unhealthy; example 3.
- `successThreshold`: Consecutive successes before marking healthy; example 9.
- `path`: Health-check path, such as `/health`; the endpoint must be supported by the inference instance or worker Pod.

**Optimization:** Use asynchronous non-blocking I/O so probe tasks do not block request-forwarding threads.

##### Passive Health Check

Passive checks analyze actual forwarded request results to identify faults or hangs.

**Request-result signals:**

- Instance returns 5xx errors.
- Connection failures occur.
- Request latency exceeds a configured threshold.

Maintain a sliding time window, for example 30 seconds, to track error rate and average latency. If the error rate exceeds a configured threshold, for example 50%, mark the worker or instance faulty.

**Instance or worker load:** Observe instance or worker load status. This part of the proposal is to be supplemented.

#### Fault Isolation and Recovery

The load balancer combines health scores when selecting instances. The proposed weight calculation is:

\[
W_{final} = W_{config} \times \frac{100}{HealthScore}
\]

- **Fault isolation:** Temporarily remove an unhealthy instance or worker from the available list.
- **Fault recovery:** After recovery, enter a warm-up state and increase traffic weight linearly over time.

#### Configuration Model

Use YAML configuration, potentially integrated into `RouteRule`, to define service health-check strategies. The configuration can be expanded in detail during design.

#### Data Structures

The Router's `GET /status` endpoint can return the overall instance status and per-role instance details. Example:

```json
{
  "status": "running",
  "prefills": [
    {
      "status": "running",
      "url": "http://X.XXX.XXX.XXX:60064",
      "pod_name": "",
      "role": "prefill",
      "fault_message": "healthy",
      "alert": ""
    }
  ],
  "decodes": [
    {
      "status": "running",
      "url": "http://X.XXX.XXX.XXX:60074",
      "pod_name": "",
      "role": "decode",
      "fault_message": "healthy",
      "alert": ""
    }
  ]
}
```

Field meanings:

- `status`: Overall cluster status (`running`, `concerning`, `deploying`, or `fault`).
- `prefills` and `decodes`: Lists of instances for each role.
- Instance `status`: `running`, `fault`, or `deploying`.
- `url`: Instance access endpoint.
- `pod_name`: Pod name.
- `role`: Instance role.
- `fault_message`: Fault information; empty when there is no fault.
- `alert`: Alert information; empty when there is no alert.

#### Concurrency and Performance

- **Probe goroutine pool:** Maintain a fixed probe goroutine pool for each upstream to avoid creating too many goroutines when handling many instances.
- **Lock-free reading:** Use atomic operations or `RWMutex` when the load balancer reads health state.
- **State-update throttling:** Health-score updates need not trigger load-balancer rebalancing on every probe. For example, notify the load balancer only when the score changes by more than 10 points.

#### Coordination with Service Discovery

- When service discovery, such as Kubernetes Endpoints, removes an instance, the Router removes its health state.
- When the Router marks an instance unhealthy, it does not delete records from service discovery; isolation is local to the Router.

#### Observability

Provide a Router status interface for instance health. When an instance changes state, such as Healthy to Unhealthy, log a warning with the instance IP, reason (timeout or error code), and time.

#### Test Plan

- Unit tests for health-state-machine transitions.
- Integration tests for coordination between active and passive health checks.
- Performance tests to ensure minimal impact on request forwarding.
- Chaos tests for network-partition scenarios.
- End-to-end tests with real vLLM deployments.

### Alternatives

1. **Kubernetes native health probes:** Considered relying on Kubernetes liveness/readiness probes, but they operate at Pod level rather than inference-instance level and do not provide the proposed business-health awareness.
2. **External health-check service:** Considered a separate health-check service, but it adds operational complexity, network hops, and a potential single point of failure.
3. **Sidecar mode:** Considered sidecars, but they add resource overhead, share workload failure modes, and still need a way to expose health information to the Router.
4. **Push-based health reporting:** Considered having instances push health state, but this introduces missed-report handling and application integration requirements.
5. **Passive-only checks:** They cannot detect faults before traffic reaches an instance and detect recovery more slowly.
6. **Active-only checks:** They cannot identify all real request-path failures and only detect issues on the probe schedule.
