# Kthena Autoscaler

## Overview

The Kthena Autoscaler dynamically adjusts serving instances based on real-time workload metrics to ensure optimal performance and resource utilization. It supports two distinct configuration modes:

- **Homogeneous Target**: Manages serving instances with identical configurations, ensuring stable performance while optimizing resource utilization
- **Heterogeneous Target**: Optimizes across multiple instance types with different resource requirements and capabilities, achieving cost-efficiency through intelligent scheduling algorithms

Both modes use the same core autoscaling mechanisms but differ in their resource targeting and management approaches.

## Configuration Guide

The autoscaler is configured through a single custom resource:

- **[`AutoscalingPolicy`](../reference/crd/workload.serving.volcano.sh.md#autoscalingpolicy)**: Defines the core autoscaling strategy, metrics, behavior parameters, and the scaling target (with its scaling boundaries) in one place

### AutoscalingPolicy Configuration

The [`AutoscalingPolicy`](../reference/crd/workload.serving.volcano.sh.md#autoscalingpolicy) resource defines the core autoscaling strategy and behavior parameters.

#### Metrics Configuration
- **name**: Name of the metric to monitor (e.g., `kthena:num_requests_waiting`). The values under `metricSources` are keyed by this name.
- **targetValue**: Target value for the specified metric, serving as the scaling threshold
  - *Example*: Setting `targetValue: 10.0` for `kthena:num_requests_waiting` means the autoscaler aims to maintain no more than 10 waiting requests per instance

When a direct pod scrape yields `NaN`, `+Inf`, or `-Inf` for a configured metric, the autoscaler treats that pod's value for that metric as missing. It applies the existing missing-data behavior to the recommendation and can still use finite values from the other pods.

#### Tolerance Configuration
- **tolerancePercent**: Defines the tolerance range around the target value before scaling actions are triggered
- **Purpose**: Prevents frequent scaling (thrashing) due to minor metric fluctuations
- *Example*: With `tolerancePercent: 10` and a target value of 10.0, scaling occurs only if the actual metric value exceeds 11.0 (target + 10%) or falls below 9.0 (target - 10%)

#### Behavior Configuration

Controls detailed scaling behavior for both **scale-up** and **scale-down** operations:

| Policy | Parameter | Description | Example | Purpose/Rationale |
|--------|-----------|-------------|---------|-------------------|
| Scale-Up (Panic) | `panicThresholdPercent` | Percentage above target that triggers panic mode | `150` triggers when metrics reach 150% of target | Accelerates scaling during sudden traffic spikes to prevent service degradation |
| Scale-Up (Panic) | `panicModeHold` | Duration to remain in panic mode | `5m` keeps panic mode active for 5 minutes | Ensures panic mode persists long enough to handle spike |
| Scale-Up (Stable) | `stabilizationWindow` | Time window to observe metrics before making scaling decisions | `1m` waits 1 minute of sustained high load before scaling | Ensures scaling decisions are based on stable load patterns rather than transient spikes |
| Scale-Up (Stable) | `period` | Interval between scaling evaluations | `30s` checks conditions every 30 seconds | Regular assessment of load conditions |
| Scale-Down | `stabilizationWindow` | Longer time window to observe decreased load before scaling down | `5m` requires 5 minutes of sustained low load | Typically set longer than scale-up to ensure system stability and avoid premature capacity reduction |
| Scale-Down | `period` | Interval between scale-down evaluations | `1m` checks conditions every minute | Regular assessment of load conditions |

These configuration parameters work together to create a responsive yet stable autoscaling system that balances resource utilization with performance requirements.

### Target Configuration

An `AutoscalingPolicy` declares exactly one scaling target directly in its `spec`. Choose one of the following mutually exclusive modes:

#### Configuration Structure

```yaml
spec:
  # ... metrics, tolerancePercent, behavior ...

  # Select EITHER homogeneousTarget OR heterogeneousTarget mode, not both
  homogeneousTarget:
    # Homogeneous Target mode configuration
  heterogeneousTarget:
    # Heterogeneous Target mode configuration
```

#### Homogeneous Target Mode

Configures autoscaling for a single instance type:

- **target**:
  - **targetRef**: References the target serving instance
    - **kind**: Only supported value is `ModelServing`
    - **name**: For `ModelServing`, use the serving name, e.g. `example-model-serving`
  - **metricSources**: Map of metric name to its collection source (`Pod` or `Prometheus`). The map keys must match the metric names declared in `spec.metrics`.
- **minReplicas**: Minimum number of instances to maintain, ensuring baseline availability
  - Must be greater than or equal to 1
  - Sets a floor on scaling operations to prevent scaling down below this threshold
- **maxReplicas**: Maximum number of instances allowed, controlling resource consumption
  - Must be greater than or equal to 1
  - Sets a ceiling on scaling operations to prevent excessive resource allocation

#### Heterogeneous Target Mode

Configures autoscaling across multiple instance types with cost optimization:

**Cost Optimization**:
- **costExpansionRatePercent**: Maximum acceptable cost increase percentage (default: 200)
  - When scaling, the algorithm considers instance combinations that don't exceed the base cost plus this percentage
  - Higher values allow more flexibility in instance selection for better performance
  - Lower values prioritize strict cost control

**Instance Type Parameters** (array, at least 1 required):
- **params**: Array of configuration parameters for each instance type (at least 1 required):
  - **target**:
    - **targetRef**: References the specific instance type
      - **kind**: Only supported value is `ModelServing`
      - **name**: For `ModelServing`, use the serving name, e.g. `example-model-serving`
    - **metricSources**: Map of metric name to its collection source (`Pod` or `Prometheus`). The map keys must match the metric names declared in `spec.metrics`.
  - **minReplicas**: Minimum number of instances for this specific type
    - Ensures availability of this instance type regardless of load conditions
    - Supports 0
  - **maxReplicas**: Maximum number of instances for this specific type
    - Caps resource allocation for this particular instance type
  - **cost**: Relative or actual cost metric for this instance type
    - Used by the optimization algorithm to balance performance and cost
    - Higher values represent more expensive instance types

The heterogeneous mode's optimization algorithm automatically determines the optimal combination of instance types to balance performance requirements against cost constraints, always respecting the defined minReplicas and maxReplicas boundaries for each instance type.

### Configuration Examples

#### Homogeneous Target Example

This example demonstrates homogeneous scaling for a single instance type:

```yaml showLineNumbers
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: AutoscalingPolicy
metadata:
  name: scaling-policy
spec:
  metrics:
  - name: num_requests_waiting
    targetValue: 10.0
  tolerancePercent: 10
  behavior:
    scaleUp:
      panicPolicy:
        period: 5s
        panicThresholdPercent: 150
        panicModeHold: 5m
      stablePolicy:
        stabilizationWindow: 1m
        period: 30s
    scaleDown:
      stabilizationWindow: 5m
      period: 1m
  homogeneousTarget:
    target:
      targetRef:
        kind: ModelServing
        name: example-model-serving
      metricSources:
        # The key must match a metric name declared in spec.metrics above.
        num_requests_waiting:
          pod:
            name: kthena:num_requests_waiting
            uri: /metrics
            port: 8000
    minReplicas: 2
    maxReplicas: 10
```

#### Heterogeneous Target Example

This example demonstrates cost-optimized scaling across multiple instance types:

```yaml showLineNumbers
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: AutoscalingPolicy
metadata:
  name: optimizer-policy
spec:
  metrics:
  - name: num_requests_waiting
    targetValue: 10.0
  tolerancePercent: 10
  behavior:
    scaleUp:
      panicPolicy:
        period: 5s
        panicThresholdPercent: 150
        panicModeHold: 5m
      stablePolicy:
        stabilizationWindow: 1m
        period: 30s
    scaleDown:
      stabilizationWindow: 5m
      period: 1m
  heterogeneousTarget:
    costExpansionRatePercent: 20
    params:
    - target:
        targetRef:
          kind: ModelServing
          name: gpu-serving-instance
        metricSources:
          # The key must match a metric name declared in spec.metrics above.
          num_requests_waiting:
            pod:
              name: kthena:num_requests_waiting
              uri: /metrics
              port: 8000
      minReplicas: 1
      maxReplicas: 5
      cost: 100
    - target:
        targetRef:
          kind: ModelServing
          name: cpu-serving-instance
        metricSources:
          num_requests_waiting:
            pod:
              name: kthena:num_requests_waiting
              uri: /metrics
              port: 8000
      minReplicas: 2
      maxReplicas: 8
      cost: 30
```

## Monitoring and Verification

This section describes how to monitor and verify that your autoscaling configurations are working correctly.

### Verification Steps

#### 1. Check Custom Resource Status

After applying your configuration, verify that the custom resources are created successfully:

```bash
# Check AutoscalingPolicy status
kubectl get autoscalingpolicies.workload.serving.volcano.sh
```

#### 2. Verify Instance Count Changes

For scaling configurations, check if the target instance's replica count is being adjusted:

```bash
# For ModelServing instances - check current replicas
kubectl get modelservings.workload.serving.volcano.sh <target-name> -o jsonpath='{.spec.replicas}'

# For detailed role including replica counts
kubectl get modelservings.workload.serving.volcano.sh <target-name> -o jsonpath='{range .spec.template.roles[*]}{.name}: {.replicas}{"\n"}{end}'

# For ModelBooster instances - check current replicas per backend
kubectl get modelboosters.workload.serving.volcano.sh <target-name> -o jsonpath='{.status.backendStatuses[*].replicas}'

# For detailed backend status including replica counts
kubectl get modelboosters.workload.serving.volcano.sh <target-name> -o jsonpath='{range .status.backendStatuses[*]}{.name}: {.replicas}{"\n"}{end}'
```

#### 3. Check Metrics Collection

Verify that metrics are being collected correctly by examining controller logs:

```bash
kubectl logs -n <namespace> -l app.kubernetes.io/component=kthena-controller-manager -c kthena-controller-manager
```

### Key Performance Indicators

Monitor these critical metrics to assess autoscaling effectiveness:

- **Metric Performance**: Compare current metric values against configured targets
- **Replica Count Trends**: Track instance count adjustments in response to load changes
- **Scaling Frequency**: Identify excessive scaling (thrashing) or insufficient responsiveness
- **Panic Mode Usage**: Monitor how often panic mode activates during traffic spikes

### Troubleshooting Guide

If your autoscaling configuration doesn't behave as expected:

1. **Verify Metric Availability**: Ensure target metrics are properly collected and exposed
2. **Check Target Configuration**: Confirm the [`AutoscalingPolicy`](../reference/crd/workload.serving.volcano.sh.md#autoscalingpolicy) correctly references the target resource and that `metricSources` keys match the declared `spec.metrics`
3. **Examine Controller Logs**: Look for error messages or warnings in autoscaler controller logs
4. **Review Scaling Boundaries**: Ensure `minReplicas` and `maxReplicas` values are appropriately set
5. **Test Load Patterns**: Gradually increase or decrease load to observe scaling behavior across different conditions
6. **Check Resource Availability**: Verify cluster has sufficient resources for scaling operations

#### Replicas stay unchanged when a metric is unavailable

If an autoscaling target is within its replica bounds and a configured metric
cannot produce a recommendation, the autoscaler holds a scale-down recommendation
from the remaining metrics at the current replica count. An available metric can
still recommend scale-up. If no metric produces a recommendation, the autoscaler
skips the recommendation for that reconcile. Replica bounds still apply.

For example, a target has four replicas and uses both queue depth and cache
utilization. If queue depth recommends one replica but cache utilization is
unavailable, the recommendation stays at four. If queue depth recommends six,
the autoscaler can still recommend six. Scaling behavior settings can further
limit the resulting replica change.

Look for `Holding scale-down because a configured metric is unavailable` in the
controller-manager logs. Check each configured metric and its `metricSources`
entry to find which source failed to supply a usable sample. For a Pod source,
check that the selected Pods are ready and the configured endpoint returns the
expected metric. For a Prometheus source, run the configured query and check that
it returns a sample for the target.

By following these monitoring and verification practices, you can ensure your autoscaling configurations work correctly and optimize workload resource usage efficiently.

## Summary

The Kthena Autoscaler provides powerful, flexible autoscaling capabilities for your serving workloads:

- **Dual Modes**: Choose between homogeneous scaling (single instance type) or heterogeneous optimization (multiple instance types)
- **Precise Control**: Fine-tune scaling behavior with panic thresholds, stabilization windows, and tolerance ranges
- **Cost Optimization**: Automatically balance performance and cost across different instance types
- **Single-Resource UX**: Define the strategy, metrics, behavior, and target in one `AutoscalingPolicy`
- **Custom Metrics**: Configure custom metric sources for specialized monitoring needs

For more advanced configurations and use cases, refer to the [Kthena CLI reference](../reference/kthena-cli/kthena.md) and [CRD documentation](../reference/crd/workload.serving.volcano.sh.md).
