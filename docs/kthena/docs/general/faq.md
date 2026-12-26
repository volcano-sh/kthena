# FAQ

This page contains answers to frequently asked questions about Kthena.

## General Questions

### What is Kthena and which inference engines does it support?

Kthena is a lightweight, Kubernetes-native LLM inference platform split into two decoupled components: `kthena-controller-manager` (workload lifecycle and autoscaling) and `kthena-router` (request routing and traffic control). It supports **vLLM**, **SGLang**, and **TensorRT-LLM**, including prefill-decode (PD) disaggregation.

### Can I try Kthena without GPUs or NPUs?

Yes. Follow the [GPU-Free Quick Start](../getting-started/gpu-free-quick-start.md) to deploy the `LLM-Mock` inference backend on a CPU-only cluster (such as Kind) and send test requests through `kthena-router`.

### Is `ModelBooster` still supported?

`ModelBooster` is deprecated as of v1.1.0 (with removal no earlier than v1.5.0). Existing `ModelBooster` deployments remain supported in v1.1, but new deployments should use `ModelServing`, `ModelServer`, and `ModelRoute` directly. See [ModelBooster deprecation](../user-guide/model-deployment.md#modelbooster-deprecation).

## Installation Questions

### What are the minimum Kubernetes and Helm versions?

Kthena requires **Kubernetes 1.28+** (with CRD support) and **Helm 3.0+**. See the [Installation Guide](../getting-started/installation.md#prerequisites) for details.

### Can I install only the workload controllers or only the router?

Yes. The `workload` and `networking` Helm subcharts are independent and have no runtime coupling:

- **Workload controllers only:** pass `--set networking.enabled=false`
- **Router only:** pass `--set workload.enabled=false`

Note that the deprecated `ModelBooster` API requires both subcharts. See [Component-Scoped Installation](../getting-started/installation.md#component-scoped-installation).

### Why didn't `helm upgrade` update my CRDs?

Helm installs CRDs on the first `helm install`, but does not update files under a chart's `crds/` directory during `helm upgrade`. Apply the target version's CRDs with `kubectl apply --server-side` before running `helm upgrade`. See [Upgrade CRDs before Helm](../getting-started/installation.md#upgrade-crds-before-helm).

## Configuration Questions

### Do I need `cert-manager` to install Kthena?

No. `global.certManagementMode` defaults to `auto`, where webhook servers automatically generate self-signed certificates. `cert-manager` and `manual` modes are optional. See [Certificate Management](./cert-manager.md).

### Can Kthena Router route to external LLM APIs?

Yes. Use the `ExternalModelProvider` CRD (Alpha in v1.1.0) to route `ModelRoute` traffic to OpenAI-compatible and Anthropic APIs with shared authentication, rate limiting, and metrics. See [External Model Providers](../user-guide/external-model-provider.md).

### Can Kthena Router run without a Kubernetes cluster?

Yes. In standalone mode (`--config-source=file`, Alpha in v1.1.0), `kthena-router` reads `ModelRoute`, `ModelServer`, `ExternalModelProvider`, and `Secret` manifests from a local directory without requiring a Kubernetes API server. See [Standalone Router](../user-guide/standalone-router.md).

## Troubleshooting

### Why does the `kthena-router` Service stay `<pending>` on Kind?

The router `Service` defaults to type `LoadBalancer`. On local clusters without a load-balancer implementation (such as a default Kind cluster), its external IP remains `<pending>`. Use port-forwarding for local access:

```bash
kubectl port-forward -n kthena-system svc/kthena-router 8080:80
```

### What if local port `8080` is already in use during port-forwarding?

If another tool (such as Podman) occupies port `8080`, forward a different local port instead, for example:

```bash
kubectl port-forward -n kthena-system svc/kthena-router 18080:80
```

### Why are `/metrics` not returned on the router inference port in v1.1.0?

Starting in v1.1.0, `/metrics` moved off the public inference listener to a dedicated metrics port (`--metrics-port`, default `9090`), exposed via the `kthena-router-metrics` ClusterIP `Service`. Update your Prometheus scrape target, or set `networking.kthenaRouter.metrics.exposeOnRouterPort: true` for legacy compatibility.
