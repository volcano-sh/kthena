# Releases

This page summarizes Kthena releases, notable breaking changes, and upgrade guidance. For full release notes and artifacts, see the [GitHub Releases](https://github.com/volcano-sh/kthena/releases) page.

## Latest Release

### v1.1.0 (2026-11-12)

- **Announcement:** [Kthena v1.1.0 Released](/blog/release-v1.1.0)
- **GitHub Release:** [v1.1.0](https://github.com/volcano-sh/kthena/releases/tag/v1.1.0)

**Highlights:**

- **External model provider routing (Alpha):** Added the `ExternalModelProvider` CRD so `ModelRoute` can route to OpenAI-compatible and Anthropic APIs with shared auth, rate limiting, and metrics.
- **Session sticky routing:** Added `ModelServer.spec.trafficPolicy.sessionSticky` with `memory` and `redis` binding stores.
- **ModelServing rollout controls:** Added `maxSurge` for ServingGroup and Role updates, `InPlace` update method (Alpha), coordinated proportional Role rollouts (Alpha), per-Role `partition`, and an eviction protection webhook (Alpha).
- **KV-cache-aware routing enhancements:** Added an in-memory KV cache index (`indexMode: memory`, Alpha) and an optional GPU-free tokenizer service (Alpha).
- **Standalone router (Alpha):** Added `--config-source=file` to run `kthena-router` from local manifests without a Kubernetes API server.
- **ModelBooster deprecation:** `ModelBooster` is deprecated as of v1.1.0; use `ModelServing`, `ModelServer`, and `ModelRoute` for new deployments.

## Release History

| Version | Release Date | Highlights | Announcement |
| --- | --- | --- | --- |
| `v1.1.0` | 2026-11-12 | `ExternalModelProvider`, session sticky routing, `maxSurge` & `InPlace` rollouts, in-memory KV index, standalone router, `ModelBooster` deprecation | [v1.1.0 Blog](/blog/release-v1.1.0) |
| `v1.0.0` | 2026-07-16 | `AutoscalingPolicy` consolidation, P/D coordinated disaggregated autoscaling, session boost, Gateway API & `HTTPRoute` fixes, `GET /v1/models` | [v1.0.0 Blog](/blog/release-v1.0.0) |
| `v0.4.0` | 2026-04-21 | Role status Kubernetes Events, router access logging, deterministic `ModelRoute` conflict resolution, configurable prefix caching, role-based rolling updates | [v0.4.0 Blog](/blog/release-v0.4.0) |
| `v0.3.0` | 2026-01-31 | `LeaderWorkerSet` (LWS) integration, role-level gang scheduling & network topology awareness, partition revision control, router observability | [v0.3.0 Blog](/blog/release-v0.3.0) |
| `v0.2.0` | 2025-12-10 | Gateway API & Gateway API Inference Extension support, role-level network-topology-aware scheduling, and binpack scale-down | [v0.2.0 Release](https://github.com/volcano-sh/kthena/releases/tag/v0.2.0) |
| `v0.1.0` | 2025-10-31 | First release | [v0.1.0 Release](https://github.com/volcano-sh/kthena/releases/tag/v0.1.0) |

## Breaking Changes

### v1.1.0

- **Router metrics port:** `/metrics` moved off the public inference listener to `--metrics-port` (default `9090`, exposed via `kthena-router-metrics`). Set `networking.kthenaRouter.metrics.exposeOnRouterPort: true` (`--expose-metrics-on-router-port`) for legacy compatibility.
- **`headless-service` plugin:** Now opt-in on `ModelServing` (`plugins: [{name: headless-service, type: BuiltIn}]`). Existing `ModelServing` objects without this plugin lose `ENTRY_ADDRESS` and the generated DNS settings once their Pods are recreated; since `plugins` is immutable, migrate existing objects by recreating them.
- **`recoveryPolicy: None` and `restartGracePeriodSeconds: -1`:** With `recoveryPolicy: None`, failed or restarted Pods are left to the kubelet instead of being deleted by the controller. `restartGracePeriodSeconds: -1` now disables controller recovery for failed/restarted Pods instead of triggering immediate recovery—use `0` to keep immediate recovery.
- **Stricter admission & router validation:** `ModelServer.spec.workloadPort` is required unless every `spec.endpoints` entry sets a port. The router validates `routerConfiguration` at startup and exits on invalid score plugin weights (`<= 0` or omitted) or negative `maxWaitingRequests`.
- **Helm values & CRDs:** Re-apply CRDs when upgrading to v1.1.0. Unused top-level `webhook` values were removed, and the Redis secret key is `REDIS_PASSWORD`.

### v1.0.0

- **`AutoscalingPolicyBinding` removed:** Target configuration is consolidated directly into `AutoscalingPolicy` via `homogeneousTarget`, `heterogeneousTarget`, and `disaggregatedTarget`.

## Migration Guides

- **Migrating from `ModelBooster` (deprecated in v1.1.0):** `ModelBooster` remains available in v1.1.0 (removal is no earlier than v1.5.0), but new deployments should use `ModelServing`, `ModelServer`, and `ModelRoute` directly. See [ModelBooster deprecation](../user-guide/model-deployment.md#modelbooster-deprecation) and the [ModelServing quick start](../getting-started/quick-start.md#modelserving).
- **Upgrading from v1.0.0 to v1.1.0:** Review the [v1.1.0 Upgrade Notes](/blog/release-v1.1.0#upgrade-notes) before upgrading, especially if you use custom `routerConfiguration`, Prometheus scraping on the router inference port, or `restartGracePeriodSeconds: -1`.
- **Installing or upgrading Helm charts:** See the [Installation Guide](../getting-started/installation.md).
