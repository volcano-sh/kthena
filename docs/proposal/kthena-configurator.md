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

This proposal defines the design and minimum viable development plan for the first version of Kthena's planning layer, using Dynamo's [AI Configurtator](https://github.com/ai-dynamo/aiconfigurator/tree/main) capabilities as a reference.

Rather than attempting to surpass all of Dynamo's capabilities at once, the goal is to introduce an independent planning component, Kthena Configurator, without compromising the stability of the existing Kthena autoscaler. It will enable the following feedback loop:

1. Accept SLA requirements and workload assumptions.
2. Generate candidate configurations using historical profiles and fast estimates.
3. Produce actionable strategy bundles for the autoscaler to execute.
4. Apply online corrections in the autoscaler and feed execution results back to Configurator.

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

V1 introduces ProfileBundle, represented as either a CRD or a ConfigMap. A CRD is recommended.

Minimum fields:

1. modelIdentity
2. backend
3. hardwareClass
4. slaTarget
5. baselineCurve
6. correctionPrior
7. scalingPolicyHints
8. confidence
9. version
10. expiry

At a minimum, scalingPolicyHints includes:

1. Recommended minReplicas and maxReplicas.
2. Recommended scaleUp and scaleDown behavior.
3. Recommended allocation weights for heterogeneous targets.
4. Recommended ratio ranges for disaggregated targets.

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

1. Integrate homogeneous hints into doScale.
2. Integrate heterogeneous hints into doOptimize.
3. Integrate role ratio and boundary hints into doDisaggregatedScale.

Safeguards:

1. Hints are advisory and must never override hard constraints.
2. Low-confidence strategies automatically fall back to the existing algorithms.
3. Missing or invalid strategies trigger seamless fallback.

#### 5. Online Correction Feedback

V1 uses a single correction layer with the following factors:

1. prefill correction = actual TTFT / expected TTFT
2. decode correction = actual ITL / expected ITL

Correction summaries are written to the strategy status for Configurator to consume on its next run.

### API and Integration Plan

#### 1. Minimum API Extensions

Extend AutoscalingPolicy with the following optional fields:

1. profileRef
2. objectivePolicy
3. fallbackPolicy

If profileRef is not configured, existing behavior remains unchanged.

#### 2. Feature Gate

Introduce the following feature gates:

1. ConfiguratorHintsEnabled
2. CorrectionFeedbackEnabled

Both gates are disabled by default and enabled through staged rollout.

### Development Plan (MVP)

#### Phase 0: Design and Skeleton (1–2 Weeks)

1. Define the ProfileBundle schema.
2. Define the autoscaler interface contract.
3. Produce an end-to-end sequence diagram and an error fallback matrix.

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

Performance criteria (proposed thresholds):

1. SLA compliance is no worse than the baseline.
2. The overprovisioning rate is reduced by at least 10% relative to the baseline.
3. Scaling oscillations are reduced by at least 10% relative to the baseline.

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

1. Should the initial ProfileBundle implementation use a CRD or a ConfigMap?
2. What update interval and observation window should correction feedback use?
3. Should heterogeneous hints provide discrete replica recommendations or cost curves?
4. Should V1 include an NPU-specific baseline dataset?
