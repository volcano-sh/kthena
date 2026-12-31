---
title: Kthena Configurator Proposal V1
authors:
- "@Senbo Fu"
reviewers:
- TBD
approvers:
- TBD
creation-date: 2026-11-03
---

## Kthena Configurator Proposal V1

### Summary

This proposal defines the design and minimum viable development plan for the first version of Kthena's planning layer, using Dynamo's [AI Configurator](https://github.com/ai-dynamo/aiconfigurator/tree/main) capabilities as a reference.

Rather than attempting to surpass all of Dynamo's capabilities at once, the goal is to introduce an independent planning component, Kthena Configurator, without compromising the stability of the existing Kthena autoscaler. It will enable the following feedback loop:

1. Accept SLA requirements and workload assumptions.
2. Generate candidate configurations using historical profiles and fast estimates.
3. Produce actionable strategy bundles for the autoscaler to execute.
4. Compute online correction factors in the autoscaler and feed execution results back to Configurator for candidate revisions requiring explicit promotion.

V1 targets a parity-oriented minimum feature set covering the essential capabilities of Dynamo AI Configurator and SLA Planner, while providing extension points for mixed GPU and NPU environments.

### Motivation

Kthena already provides a mature set of scaling capabilities in its execution layer:

1. Support for homogeneous, heterogeneous, and disaggregated scaling targets.
2. An established pipeline for metric collection and scaling behavior adjustment.
3. Periodic controller reconciliation and status updates.

However, it lacks an independent planning layer:

1. No standardized offline or nearline profiling artifacts.
2. No profile-based strategy generator.
3. No end-to-end strategy lifecycle management covering versioning, staged rollout, and rollback.

Dynamo separates planning from execution: AIC provides strategy recommendations, while Planner handles online execution and correction. Kthena V1 should adopt this pattern as an open solution supporting multiple hardware platforms and inference engines.

### Goals

1. Introduce Kthena Configurator as an independent planning component.
2. Implement the minimum V1 capabilities:
   1. SLA input.
   2. Fast offline estimation.
   3. Strategy bundle generation.
   4. Integration with the autoscaler execution layer.
   5. Online correction feedback.
3. Preserve backward compatibility with the existing AutoscalingPolicy API.
4. Support staged enablement through feature gates and a simple rollback mechanism.

### Non-Goals (V1)

1. Build a fully automated machine-learning optimizer.
2. Solve the complete multi-objective global optimization problem.
3. Introduce complex cross-cluster orchestration in V1.
4. Rewrite the autoscaler's existing core execution algorithms.

### Capability Parity Matrix (V1)

| Capability | Dynamo reference | Kthena V1 scope | Notes |
| --- | --- | --- | --- |
| SLA and workload inputs (TTFT/ITL/ISL/OSL) | Supported | Supported | Equivalent input capabilities |
| Fast offline estimation (AIC-like path) | Supported | Supported | V1 uses rules and interpolation rather than heavyweight models |
| Live online profiling | Supported | Partially supported | V1 initially integrates existing benchmarks and historical data |
| Strategy artifact versioning | Supported | Supported | Versioned ProfileBundle artifacts |
| Planner-driven online scaling | Supported | Supported | Reuses the existing autoscaler execution layer |
| Correction factors | Supported | Supported | V1 starts with a single correction layer |
| Multiple hardware platforms (GPU/NPU) | Subject to the support matrix | Supported at the abstraction layer | V1 provides interfaces and fallback behavior |
| Router coordination signals | Not a core capability | Partially supported | Establishes a foundation for Kthena differentiation |

### High-Level Architecture

1. Configurator (planning layer)
   1. Reads user intent and historical profiles.
   2. Generates ProfileBundle strategy artifacts.
   3. Publishes strategy versions.
2. Autoscaler (execution layer)
   1. Retrieves ProfileBundle artifacts.
   2. Executes scaling decisions using the strategy.
   3. Produces online observations and correction factors.
3. Data Plane
   1. Prometheus metrics.
   2. Runtime metrics.
   3. Router metrics (optional).

### V1 Core Design

#### 1. Component Boundaries

Configurator may reside in a separate repository or module. The recommended starting point is a dedicated directory within the Kthena repository, with the option to move it to a separate repository later.

Responsibilities:

1. Configurator computes and publishes strategies; it does not directly modify replica counts.
2. The autoscaler handles execution and safeguards; it does not perform complex offline searches.
3. Strategy artifacts decouple the two components.

#### 2. Strategy Artifact Model

V1 uses a `ProfileBundle` CRD for immutable strategy revisions with admission-enforced lifecycle safeguards. ConfigMap-backed bundles are out of scope for V1; the feedback loop's status subresource and conflict-safe status updates belong to the separate `ProfileFeedback` CRD. Each published revision is a separate immutable object: admission rejects spec changes after creation, and the consumer identifies the revision by namespace, name, UID, and `spec.version`. Configurator publishes a new object instead of changing the assumptions behind a revision already in use.

V1 deliberately does not implement automatic bundle reclamation. Admission requires the bundle protection finalizer at creation, fails closed if validation is unavailable, and prevents ordinary users and controllers from removing it. The finalizer is never automatically removed, even after a delete request sets `deletionTimestamp`. Admission rejects policy reference acquisitions or changes when a live API read finds that the exact bundle UID/version is missing or terminating; it fails closed if the read cannot be completed. Admission alone is not atomic with deletion: a reference request admitted before deletion may still be persisted afterwards. Keeping the finalizer in place also protects those in-flight acquisitions. Reconciliation rechecks UID, version, deletion state, expiry, and applicability; a missing or terminating bundle is not used and causes a diagnosable fallback to the existing algorithm. RBAC restricts the privileged maintenance path for finalizer removal.

Reclaiming bundles is an explicit administrative maintenance operation, not an online V1 guarantee. Before an administrator removes the finalizer, policy reference writes and bundle promotion must be fenced and all previously admitted/in-flight writes drained; then the administrator must use live API reads to verify that no policies reference the bundle UID and its feedback-retention period has elapsed. The fence remains active until deletion completes. If quiescence or either check cannot be established, the finalizer remains. An administrative override outside this protocol can invalidate a reference; the consumer still detects the missing or recreated UID and falls back. A future automatic reclamation design must serialize reference acquisition with finalizer removal rather than relying on a check-then-delete sequence.

 Namespace deletion and uninstall require explicit pre-teardown cleanup. Before deleting a namespace containing bundles or removing the admission service, operators must clear or migrate all policy references to the affected bundles, stop publication of new bundles, and complete the fenced reclamation protocol above for every affected bundle. Admission and its dependencies must remain available until bundle deletion completes; if reference, retention, or drain checks fail, teardown must stop rather than remove the webhook first. V1 acceptance testing must verify that this sequence allows namespace deletion and uninstall to complete without stranded finalizers, including when the admission service is hosted in the namespace being removed.

Each bundle contains one or more target profile entries. The minimum contract is:

1. `targetRef`: the exact namespaced `ModelServing` referenced by the consumer's target. For disaggregated serving, the entry also includes the role name. Entries are unique by `(targetRef, role)`; an omitted role means the whole deployment.
2. `modelIdentity`: model name and immutable revision or digest.
3. `backend`: inference backend and engine identity/version.
4. `hardwareClass`: accelerator type and any topology dimension that materially affects the curve.
5. `servingConfigFingerprint`: a stable fingerprint of performance-relevant effective serving configuration, including the model artifact/revision, engine image/version, parallelism, quantization, KV-cache, batching, and queue settings used to produce the profile.
6. `workloadEnvelope`: supported ISL/OSL percentile summaries (at least p50, p90, and p99), maximum offered request rate **per replica** (requests/second/replica), active concurrency **per replica** (requests/replica), and the profiled burst envelope **per replica** with its duration and units. The envelope declares the joint operating regions for which these limits and the latency/capacity curve were profiled; individual maxima do not imply that every combination of maxima is supported. The producer records the statistic definitions, units, window durations, aggregation, and normalization used by the policy's declared `workloadAssumptions` and by each curve.
7. `slaTarget` and `baselineCurve`: the SLA and measured or estimated capacity/latency curve for this target profile. Every curve point identifies its operating point, including offered request rate per replica, active concurrency per replica, ISL/OSL distribution, and replica/parallelism configuration. The curve also declares the supported interpolation dimensions and bounds.
8. `correctionPrior` and `scalingPolicyHints`: prior correction data and bounded, advisory scaling recommendations.
9. `confidence`: a value in `[0, 1]` with its calculation/version documented by the producer.
10. `version` and `expiry`: immutable version identity and expiration time.

The consumer must verify the model revision, backend/engine, hardware class, serving-configuration fingerprint, workload assumptions, and target/role mapping before using an entry. Workload assumptions are declared on `AutoscalingPolicy.spec.workloadAssumptions`. The declared ISL/OSL percentiles must use the same definitions and units and fall within the corresponding profiled ranges; rate, concurrency, and burst must fall within the profiled joint operating region after the scope and normalization below are applied. If an identity is unavailable, differs, falls outside the profiled envelope, or the entry is missing/expired, the controller reports the reason and falls back to the existing autoscaler path. It must not infer compatibility from confidence or SLA alone.

#### Demand Allocation and Envelope Validation

For a heterogeneous policy, `workloadAssumptions` describes the **aggregate offered demand** across the policy's target set over a declared window: total request arrival rate (requests/second), total active concurrency (requests), burst magnitude and duration, and ISL/OSL distributions. Offered demand includes requests arriving before target routing, including queued or rejected requests; completed throughput is not a substitute. Its window, units, and statistical definitions must be compatible with the per-target envelopes. The aggregate rate, concurrency, and burst are not each compared directly with every target's per-replica envelope.

V1 validates a candidate as a complete tuple: one replica count and an explicit, time-bounded demand allocation for each target, using the same policy generation and bundle revision. `workloadAssumptions.routingBounds` identifies each target and supplies non-negative **target-total upper bounds** for rate, concurrency, and each declared burst window, including their scope, units, source, and validity period. Each bound must be safe for that target individually even if other targets receive less traffic; the bounds need not sum to exactly the aggregate, but the routing contract and candidate together must cover the aggregate assumptions without omitting queued, rejected, or unroutable demand. Request retries must be accounted for consistently and not double-counted. Target-specific ISL/OSL distributions must be declared or measured on a matching basis; policy-wide percentiles alone do not prove each target's distribution. The planner or optimizer may calculate a candidate split using the target-specific curves, costs, and hard replica bounds, but a mathematically feasible split alone does not prove that the routing layer will honor it. Hints may be applied only when a configured routing constraint or an explicitly verified operational routing contract provides fresh, target-specific upper bounds for the same interval; stale observations or historical traffic shares alone are not such a guarantee. V1 does not assume that the current Router enforces optimizer allocations.

For each target with allocated demand, divide its target-total rate, concurrency, and burst bounds by its positive **ready** replica count to obtain per-replica quantities on the envelope's declared basis. This division is valid only when routing or a verified operational contract bounds per-replica skew consistently with profiling; otherwise use a verified worst-case per-replica bound or fall back. The target's assigned ISL/OSL distributions and the resulting simultaneous rate/concurrency/burst point must all be inside its profiled joint operating region and satisfy its SLA and curve limits. A target with zero ready replicas can receive no demand; never divide by zero. A planned scale-up may be evaluated with candidate replica counts to identify a prospective allocation, but those replicas do not validate live demand until they are ready and the routing bound is established. Before a hint-based scale-down, validate the prospective post-removal ready capacity and routing bounds as well as the current state; revalidate after readiness, routing, workload, or replica changes and before subsequent hint use.

If the split, routing/skew bounds, window-aligned inputs, joint profile coverage, or ready capacity cannot be established, or no allocation covering aggregate demand satisfies every target's hard bounds and envelope, the controller records a reason and ignores Configurator hints for the whole heterogeneous policy for that reconciliation; the existing optimizer remains responsible for scaling. The fallback is not a guarantee of SLA compliance. For homogeneous policies, the aggregate demand is assigned to the single target and normalized using its ready replicas. For disaggregated policies, use separately measured or explicitly declared **per-role** demand and normalization matching each role's curve; prefill and decode are sequential stages, not traffic shares whose rates may be summed as independent heterogeneous backends. Missing role demand or an incompatible role envelope disables hints for the whole disaggregated policy.

For example, an aggregate offered rate of 200 requests/second can use two targets with one ready replica each and per-replica limits of 100 requests/second only when the supported routing contract bounds each target and replica to 100 requests/second, both targets' concurrency, burst, ISL/OSL and joint profile limits also hold, and all other safeguards pass. An unconstrained or unknown split is not evidence that a 100/100 split will occur.

Target mapping is explicit:

1. Homogeneous scaling selects the entry matching its `target.targetRef` with no role.
2. Heterogeneous scaling selects one entry for each `HeterogeneousTarget.params[].target.targetRef`. Each entry supplies that target's own capacity/latency curve and hints; a global allocation weight is not a substitute for a target-specific curve. If any configured target has no compatible entry, the optimizer ignores Configurator hints for the whole policy and runs its existing optimization path rather than partially mixing profiles.
3. Disaggregated scaling selects entries by `(DisaggregatedTarget.targetRef, role)`. A missing or incompatible role entry disables hints for the whole disaggregated policy and uses the existing role scaling and ratio enforcement.

The `ProfileBundle` spec holds immutable strategy data only. Online feedback is stored separately in a `ProfileFeedback` CRD with a status subresource, not in the bundle and not in a ConfigMap.

#### 3. Minimum Configurator Algorithm Set

V1 prioritizes explainability and steady-state improvements over algorithmic complexity:

1. Rule engine:
   1. Classifies SLA strictness.
   2. Filters hardware candidates.
2. Interpolation-based estimation:
   1. Estimates TTFT, ITL, and throughput from historical data points.
   2. Recommends parallelism settings or replica ranges.
3. Confidence assessment:
   1. Data coverage.
   2. Drift risk.

#### 4. Execution Layer Integration

Add optional strategy bundle consumption to the autoscaler controller:

1. Integrate the compatible homogeneous target entry into doScale.
2. Integrate each compatible per-target curve into doOptimize; do not apply one hardware profile to multiple heterogeneous targets.
3. Integrate the compatible per-role entries into doDisaggregatedScale while preserving existing role bounds and ratio enforcement.

Safeguards:

1. Hints are advisory and must never override hard constraints.
2. Low-confidence strategies automatically fall back to the existing algorithms.
3. Missing or invalid strategies trigger seamless fallback.

#### 5. Online Correction Feedback

V1 calculates correction only from comparable observations:

1. Prefill TTFT correction = observed TTFT p95 / profiled TTFT p95.
2. Decode ITL correction = observed ITL p95 / profiled ITL p95.

 For either correction, the profiled latency must be finite and strictly positive, the observed latency must be finite and non-negative, and the resulting factor must be finite. Otherwise, skip correction and record the invalid-input or invalid-factor reason.

For each factor, observed and profiled values must use the same metric definition and unit, percentile/statistic, rolling observation-window duration, and aggregation scope (the same target and role, including the same pod-selection and aggregation method). The baseline curve records these definitions. The existing pod-histogram collector uses p95 with a nominal hard-coded 60-second interval, but selects an older snapshot and uses cumulative data when no prior snapshot is available. V1 must expose actual observation timestamps and sample coverage, match the measured duration to the baseline contract, and skip cumulative warm-up observations or unmatched windows; the nominal interval alone does not establish comparability.

Correction must compare the observed latency with the baseline curve evaluated at the observed operating point, not with a fixed or arbitrarily selected curve point. The curve defines the load coordinates and normalization; at minimum these include per-replica offered request rate, active concurrency, and ISL/OSL distribution, with replica count and serving configuration used to verify applicability. Feedback records the measured values of those coordinates, the serving-configuration fingerprint, and the curve point or interpolation bracket used. Interpolation is allowed only within the profiled range and along dimensions the curve declares as interpolatable; no extrapolation is allowed. If the observed load coordinates cannot be measured on the same basis as the curve, the operating point cannot be matched, it falls outside the profiled range, the curve lacks a required dimension, the required histogram/metric is absent, sample coverage is insufficient, or any statistic definition differs, the controller skips correction and records why. It must not treat a load change as model error or substitute a mean, another percentile, a different scope, or an extrapolated baseline.

V1 feedback is **latest-only**, not a history or a delivery queue. One `ProfileFeedback` object per `(AutoscalingPolicy UID, targetRef, role)` resides in the policy namespace, has a deterministic identity derived from that key, and is owned by the policy. Its status holds one complete snapshot: policy generation, exact `ProfileBundle` namespace/name/UID/version observed, observation-window start and end, measured operating-point coordinates, serving-configuration fingerprint, baseline curve lookup/interpolation bracket, sample coverage, metric definitions, actual and expected values, correction factors, and any skip reason. A snapshot belongs to exactly one bundle revision and observation window; values from different revisions or windows must never be merged into a correction.

The autoscaler is the sole status writer. Updates replace the entire snapshot atomically and use resource-version preconditions; on conflict, the writer rereads the object and compares the candidate with the stored snapshot before retrying. For the same policy generation and bundle UID/version, a window with a later end time supersedes an earlier one; a retry for the same window is idempotent, and an older or ambiguously ordered window is discarded. A higher policy generation supersedes a lower one, including during promotion or rollback; a delayed write from an older generation cannot overwrite a snapshot for a newer generation. A snapshot for a skipped correction also supersedes an older successful snapshot when it is newer, so an unavailable observation is not hidden by a stale factor. A policy change can race with a status write, so generation and bundle identity are checked again by the reader rather than relying on cross-resource atomicity.

Configurator accepts a snapshot only if its policy UID and generation and bundle UID/version match the current policy and the snapshot is within a configured maximum age measured from the window end. Before reusing a correction, Configurator also verifies that the snapshot's target/role and serving-configuration fingerprint match both the current workload and the candidate entry to which the correction would be applied. It ignores missing, stale, skipped, or mismatched snapshots and generates a strategy without that correction; it must not reuse a factor from a prior revision or observation, or apply it to a different serving-configuration fingerprint. Configurator may then publish a new immutable bundle revision rather than modifying a consumed revision. Deleting the policy removes its feedback object.

New snapshots may overwrite unread windows or prior-revision feedback, including while Configurator is offline; V1 provides no per-window retention, acknowledgement, replay, or exactly-once delivery. Resource-version retries prevent stale writers from silently replacing a newer snapshot under the ordering rules above, but do not guarantee that every observation is read. An acknowledged or bounded-history feedback store is future work if lossless consumption becomes a requirement.

### API and Integration Plan

#### 1. Minimum API Extensions

Extend AutoscalingPolicy with the following optional fields:

1. profileRef (exact immutable bundle namespace/name/UID/version)
2. objectivePolicy
3. fallbackPolicy
4. workloadAssumptions (policy-aggregate offered arrival rate, active concurrency, burst envelope, ISL/OSL distributions, and their units, window, and statistic definitions; disaggregated policies also need per-role demand)

`profileRef` identifies one exact, immutable `ProfileBundle` revision by namespace, name, UID, and version; it does not name a floating channel or automatically follow the latest version. The referenced revision contains all entries used by that policy, including every heterogeneous target and disaggregated role, so one policy reconciliation never combines entries from different bundle revisions. When `profileRef` is set and Configurator hints are enabled, `workloadAssumptions` is required to validate profile applicability. If it is absent or incompatible, the autoscaler records a non-applicable-profile condition and uses its existing path. If `profileRef` is not configured, existing behavior remains unchanged.

Configurator may publish candidate revisions but does not change `AutoscalingPolicy.spec.profileRef` and does not promote a candidate automatically. V1 promotion is explicit: an operator reviews a candidate, applies it first to a canary policy/workload, then updates the intended policy references. A single policy update switches its complete target/role set to the new revision. To roll back, the operator requests the previous exact `profileRef`; retaining the object does not guarantee that its hints are still usable. If admission rejects the update because the previous revision is missing, terminating, or has a different UID/version, the API reports the rejection and the policy reference remains unchanged; the existing reference continues to be reconciled under its own compatibility checks. If the rollback reference is accepted, the autoscaler revalidates UID/version, deletion state, expiry, target/role coverage, workload envelope, serving fingerprint, and all other compatibility checks before applying hints. If any check fails, it reports the specific reason in policy status and falls back to the existing algorithm without applying stale or partial hints. An operator can then select or generate a compatible revision. The autoscaler reports the resolved bundle namespace/name/UID/version and whether it applied hints or fell back in policy status, allowing operators to verify rollout and rollback. Updates use Kubernetes resource-version conflict handling and must not overwrite unrelated policy changes.

V1 adds `ProfileBundle` and `ProfileFeedback` CRDs. `ProfileFeedback` exposes a status subresource; RBAC grants status updates only to the autoscaler and read access to Configurator. `AutoscalingPolicy.status` reports the resolved revision and whether hints were applied or the existing algorithm was used. ConfigMap-backed bundles and feedback are out of scope for V1.

#### 2. Feature Gate

Introduce the following feature gates:

1. ConfiguratorHintsEnabled
2. CorrectionFeedbackEnabled

Both gates are disabled by default and enabled through staged rollout.

### Development Plan (MVP)

#### Phase 0: Design and Skeleton (1–2 Weeks)

1. Define the ProfileBundle and ProfileFeedback schemas, including immutable version and ownership semantics.
2. Define workload/serving-configuration compatibility and per-target/per-role matching contracts.
3. Define operating-point matching and bounded baseline-curve interpolation for correction.
4. Define explicit bundle promotion, canary rollout, rollback, and retention procedures.
5. Define the autoscaler interface, comparable latency-statistic contract, and error fallback matrix.

Deliverables:

1. Draft API.
2. Design review records.
3. Feature gate scaffolding without behavioral changes.

#### Phase 1: Minimal Strategy Generation Loop (2–3 Weeks)

1. Implement Configurator input parsing.
2. Implement minimal strategy generation using rules and interpolation.
3. Publish ProfileBundle v1.

Deliverables:

1. A runnable Configurator service.
2. ProfileBundle examples.
3. Unit tests covering core strategy logic.

#### Phase 2: Autoscaler Integration (2–3 Weeks)

1. Integrate hints into all three controller execution paths.
2. Add confidence checks and fallback logic.
3. Report the strategy version and decision source in status.

Deliverables:

1. Pull requests integrating the execution paths.
2. Tests for fallback safeguards.
3. End-to-end smoke tests.

#### Phase 3: Correction Feedback and Validation (2 Weeks)

1. Aggregate observed metrics to calculate correction factors.
2. Write feedback back to inform the next strategy generation cycle.
3. Complete benchmark comparisons and rollout recommendations.

Deliverables:

1. Correction implementation and tests.
2. A comparison report covering the Kthena baseline and V1.
3. A staged rollout guide.

### Acceptance Criteria (V1)

Functional criteria:

1. ProfileBundle artifacts can be created and consumed by the autoscaler.
2. Homogeneous, heterogeneous, and disaggregated execution paths can all consume hints.
3. Unavailable strategies trigger automatic fallback without interrupting scaling.
4. A changed model revision, serving-configuration fingerprint, workload envelope, target mapping, or expired bundle is rejected with a diagnosable status reason and falls back to the existing algorithm.
5. Heterogeneous hints are mapped one-to-one to configured target references; if any required entry is missing or incompatible, no Configurator hints are partially applied.
6. Disaggregated hints are matched per role and never bypass existing replica bounds or ratio enforcement.
7. Correction is skipped when units, statistic/percentile, window, aggregation scope, or sample coverage are not comparable.
8. Feedback objects are isolated by policy UID, target, and role; each latest-only snapshot records its bundle UID/version and observation window. Concurrent updates retry with resource-version checks and cannot replace a newer snapshot with an older one, but unread windows and previous-revision snapshots may be overwritten.
9. Correction evaluates the baseline at the recorded observed operating point, interpolates only within declared curve bounds, and skips out-of-range or unmatched observations without extrapolation.
10. Configurator-published revisions do not become active automatically; a policy pins one exact revision, canary promotion switches the policy's complete target/role set together, and rollback restores the previous reference.
11. A bundle reference whose UID/version does not match the stored immutable revision is rejected. New acquisitions observed against a terminating bundle are rejected, and the V1 finalizer is never automatically removed, including when a policy acquisition was admitted concurrently with deletion.
12. Given two curve points with different p95 latency at different offered loads, correction uses the point/interpolation result matching the measured load; when observed latency equals the matched baseline, the correction factor is 1 at either load point. An unmeasurable or out-of-range load point records a skip reason and produces no correction.
13. Publishing a newer revision does not change the active policy reference. Promoting it in a canary policy switches all of that policy's target/role entries to the new UID/version. Reverting the reference restores previous hints only when the previous bundle is still valid and compatible. Admission rejects a rollback to a missing, terminating, or UID/version-mismatched bundle and leaves the current reference unchanged. When a rollback reference is accepted but the bundle is expired or incompatible, reconciliation reports the specific reason and falls back without applying its hints.
14. Exercise the race where admission accepts a policy reference before deletion starts but the policy write completes afterwards: the finalizer remains, the bundle cannot disappear, and reconciliation detects the terminating bundle and falls back. Administrative finalizer removal is allowed only after the reference-write fence is active, in-flight writes are drained, and live reference and retention checks both pass.
15. When two windows arrive before Configurator reads feedback, only the newer snapshot is required to remain; a late write for the older window cannot replace it. After promotion or rollback, an older-generation write cannot replace a newer snapshot, and Configurator ignores a snapshot for a non-current generation or bundle revision. Missing, stale, or skipped feedback is not reused as a correction.
16. For an aggregate offered rate of 200 requests/second, two targets with one ready replica each and 100 requests/second/replica envelopes pass rate validation with a verified 100/100 routing bound; they do not each receive a comparison against the full 200 requests/second. Concurrency, burst, ISL/OSL, joint-region, and SLA checks must also pass before hints are applied.
17. For the same aggregate demand, an unknown, stale, or unenforced split, excessive per-replica skew, or a target allocation outside its joint envelope causes a diagnosable whole-policy fallback, even if a hypothetical 100/100 allocation is mathematically feasible. A target with zero ready replicas cannot carry allocated demand, and planned replicas do not count as ready capacity.
18. Changing replica readiness, routing bounds, or aggregate demand triggers revalidation before hint-based scale-down or subsequent use. Homogeneous demand is normalized against the single target's ready replicas; disaggregated demand is validated independently per role without summing sequential role rates as independent traffic.

Performance criteria (proposed thresholds):

1. SLA compliance is no worse than the baseline for each benchmark scenario.
2. The cost-weighted overprovisioning rate is reduced by at least 10% relative to the baseline for each applicable scenario.
3. Scaling oscillations are reduced by at least 10% relative to the baseline for each applicable scenario.

#### Performance Benchmark Protocol

This protocol is a proposed V1 acceptance benchmark, not a claim that the current repository already implements it. Before running it, publish a versioned benchmark manifest containing the workload traces and seeds, SLA thresholds, routing and skew contracts, profile/capacity data, per-target accelerator allocation and cost weights, initial state, and all configuration values. Use the same manifest and measurement code for both variants:

1. **Baseline:** existing autoscaler behavior with both Configurator feature gates disabled and no profile hints or correction feedback applied.
2. **V1:** the same autoscaler and safeguards with the Configurator gates enabled, a valid explicitly promoted bundle, and feedback enabled. Record the bundle identity and whether hints and feedback were actually used; a run intended to measure V1 that never applies hints is invalid, not a successful comparison.

For each homogeneous, heterogeneous, and disaggregated scenario, replay the identical open-loop trace, including scheduled arrival times, input/output lengths, burst shape, and request timeouts. Compare like-for-like policy types and use the same model revision, engine image, parallelism and serving configuration, available hardware and topology, router and routing bounds, policy limits and behavior, cluster capacity, metric sources, autoscaler synchronization period, and initial per-target/role replica counts for both variants. A variant may choose different replica counts or target allocations within those fixed constraints. The manifest specifies the reset and preconditioning procedure for model/cache state, metric history, and controller state; apply it to each run and verify the recorded initial state before measurement. Allow a 30-minute warm-up, then measure the same 60-minute trace interval; warm-up and drain are excluded from cost and oscillation metrics. Replay five paired runs with the same five manifest-specified seeds for both variants; run pairs sequentially on an isolated cluster, alternating which variant runs first. Report each pair and aggregate the five runs separately for each scenario. Record trace, configuration and artifact versions, observed scale actions, reserved resources, request outcomes, timestamps, and invalid-run reasons. Environmental variance remains possible and must be reported; do not silently drop or replace failed runs.

**SLA compliance.** Count every request scheduled during the measured interval, including rejected requests, errors, timeouts, and requests still unfinished after a 10-minute drain. Such requests are noncompliant. For each successfully completed request, compute TTFT from scheduled arrival to the first generated token, and compute ITL p95 over that request's individual consecutive output-token intervals using the nearest-rank percentile. The request is compliant only when both values meet the manifest's thresholds; for requests with fewer than two generated tokens, ITL is not applicable and the TTFT and success checks still apply. Missing required token timestamps invalidate the run; an empty trace is invalid. Compute `compliance = compliant requests / scheduled requests`, summed across the five runs for each variant and scenario. V1 passes the SLA criterion only if its compliance is at least the baseline's, with no rounding before comparison.

 **Overprovisioning.** Partition each 60-minute measured interval into 60 aligned one-minute buckets. For each bucket `t`, use the trace's offered demand, request characteristics, and burst envelope for that bucket to calculate an independent reference cost `R[t]`: the minimum over non-negative integer replica allocations that satisfy the manifest's target/role bounds, configured `DisaggregatedTarget.ratioConstraint` with the execution layer's zero-replica semantics, routing/skew constraints, profiled joint operating regions, and SLA. Use the same frozen, independently profiled capacity dataset and deterministic solver for both variants; the dataset must match the benchmark's model, hardware and serving-configuration fingerprints. Verify that the declared routing/skew constraints are actually enforced or independently established for both runs; otherwise mark the pair invalid. Do not use either variant's observed completed throughput, predictions, or decisions to derive the reference. This is an idealized capacity lower bound, not a claim that capacity can be provisioned instantaneously. If demand cannot be measured or the reference is infeasible or indeterminate, the scenario is invalid and must be fixed and rerun, not treated as a pass.

For each target or role `i`, fix a non-negative weight `w[i]` in cost units per replica-hour before either variant runs. The weight equals accelerator units reserved per replica times a fixed cost per accelerator unit-hour; use the same price basis for both variants, with a positive weight for every accelerator-bearing target/role. Sum all applicable roles, including both prefill and decode. For each bucket, `P[t]` is the time integral of `sum(w[i] * reservedReplicas[i])`, divided by one hour. If the solver selects `r[i,t]` replicas, the corresponding reference cost is `R[t] = sum(w[i] * r[i,t]) / 60`; both `P[t]` and `R[t]` are in cost units for one minute. Count accelerator reservations from allocation until release, including startup, non-ready and terminating replicas; do not substitute ready replicas or desired counts for reserved capacity. Avoid double-counting shared reservations. Costs are a normalized accounting proxy, not necessarily cloud billing. Record ready-replica time and raw replica-hours by target/role separately as diagnostics; replica counts are not added across hardware classes for the acceptance metric.

Across all 300 measured buckets in a scenario (60 per run for five runs), calculate `overprovisioningRate = sum(max(P[t] - R[t], 0)) / sum(P[t])`. If `sum(P[t]) = 0`, define the rate as zero. Clipping is per bucket, so underprovisioned time cannot cancel excess in another bucket; SLA failures are evaluated independently. The reference does not change when a variant changes hardware mix. Missing reservation data or an unverified reference makes the run invalid rather than zero.

**Oscillations.** From successful autoscaler changes to the target or role's desired replica count during the measured interval, form a chronological series per target/role; group changes with the same timestamp into one net change and discard net-zero changes. An oscillation is one adjacent pair of nonzero changes with opposite signs whose timestamps are at most five minutes apart. Count each qualifying pair once, including overlapping pairs in a sequence such as up/down/up. Count events separately by target/role, then sum across targets/roles and the five runs for each variant and scenario. Exclude warm-up changes, failed writes, and unrelated manual or rollout changes; do not compare desired replica counts across hardware classes. Missing or incomplete action logs make the run invalid.

**Pass/fail and zero baselines.** Compare unrounded aggregate scenario results. For overprovisioning or oscillations with baseline value `B > 0`, the criterion passes when V1 value `V <= 0.9 * B`. When `B = 0`, percentage reduction is undefined: require `V = 0` for non-regression, report the criterion as not applicable for that scenario, and do not claim a 10% improvement. A zero baseline is not a failure if V1 is also zero, but V1 greater than zero fails. Each of the two improvement claims additionally requires at least one valid scenario with a positive baseline that meets the 10% threshold; otherwise that claim is unproven and V1 does not meet the overall performance acceptance gate. All scenarios must satisfy SLA non-regression and all applicable improvement/non-regression checks. Invalid or missing measurements cannot pass.

Engineering criteria:

1. Feature gates provide controlled enablement and disablement.
2. Unit test coverage meets the agreed requirements for critical paths.
3. At least three end-to-end scenarios pass: traffic bursts, missing profiles, and invalid strategies.

### Risks and Mitigations

1. Risk: Incorrect strategies cause overprovisioning.
   1. Mitigation: Enforce hard constraints in the execution layer, reject low-confidence strategies, and use staged rollout.
2. Risk: Profile quality is insufficient.
   1. Mitigation: Classify profile quality, apply strategy TTLs, and require fallback when strategies expire.
3. Risk: The planning and execution layers become tightly coupled.
   1. Mitigation: Enforce separation through the ProfileBundle contract.

### Competitive Differentiation Beyond Parity

After V1 establishes the minimum parity feature set, Kthena can pursue differentiation in the following areas:

1. Unified modeling for GPUs and NPUs.
2. Coordinated optimization between Router and Autoscaler.
3. A unified strategy layer across multiple inference engines (vLLM, SGLang, and MindIE).
4. A strategy governance platform supporting replay, auditing, and A/B testing.

### Touchpoints in Current Codebase

1. Autoscaler controller execute path:
   1. pkg/autoscaler/controller/autoscale_controller.go
2. Autoscaling policy API:
   1. pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go
3. Metric and recommendation pipeline:
   1. pkg/autoscaler/autoscaler/metric_collector.go
   2. pkg/autoscaler/algorithm/recommendation.go
   3. pkg/autoscaler/algorithm/revision.go
4. Disaggregated ratio handling:
   1. pkg/autoscaler/algorithm/disaggregated_ratio.go
5. Router-side advanced signals (future collaboration):
   1. pkg/kthena-router/scheduler/plugins/kvcache_aware.go
   2. pkg/kthena-router/scheduler/plugins/prefix_cache.go

### Open Questions

1. What canonical format should V1 use to normalize and compare workload envelopes across engines?
2. What minimum sample coverage and confidence threshold should enable correction and hints?
3. What update cadence should Configurator use when consuming per-target feedback?
4. Which NPU-specific baseline datasets and hardware topology fields are required for initial support?
