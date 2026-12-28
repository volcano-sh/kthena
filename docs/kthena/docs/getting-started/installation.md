---
sidebar_position: 1
---

# Installation

This guide will help you install Kthena on your Kubernetes cluster.

## Prerequisites

Before installing Kthena, ensure you have the following:

### Required Prerequisites

- **Kubernetes cluster** (version 1.28 or later)
- **kubectl** configured to access your cluster
- **Helm** (version 3.0 or later)
- Cluster admin permissions

### Optional Prerequisites

- **[cert-manager](https://cert-manager.io/docs/installation/)** - Required only if using the `cert-manager` certificate management mode (see [Certificate Management](../general/cert-manager.md) for details)

## Installation Methods

### Method 1: Helm Installation (Recommended)

Kthena Helm charts are published to the GitHub Container Registry (GHCR).

1. **Install Kthena:**

   ```bash
   helm install kthena oci://ghcr.io/volcano-sh/charts/kthena --version v1.1.0 --namespace kthena-system --create-namespace
   ```

   Chart versions on GHCR have a `v` prefix (for example, `--version v1.1.0`), and `--version` is required.

:::note
Starting with v1.2.0, charts will be published to the [volcano-sh Helm repository](https://github.com/volcano-sh/helm-charts) in addition to GHCR.
:::

### Method 2: Manual Installation with GitHub Release Manifests

Kthena provides all necessary components in a single manifest file for easy installation from GitHub Releases.

1. **Apply the Kthena manifest:**

   ```bash
   kubectl apply --server-side -f https://github.com/volcano-sh/kthena/releases/latest/download/kthena-install.yaml
   ```

   To install a specific version, replace `latest` with the desired release tag (e.g., `v1.2.3`):

   ```bash
   kubectl apply --server-side -f https://github.com/volcano-sh/kthena/releases/download/vX.Y.Z/kthena-install.yaml
   ```

### Method 3: Helm Installation from GitHub Release Package

You can also download the Helm chart package from [GitHub releases](https://github.com/volcano-sh/kthena/releases) and install it locally.

1. **Download the Helm chart package:**

   For the latest version:
   ```bash
   curl -L -o kthena.tgz https://github.com/volcano-sh/kthena/releases/latest/download/kthena.tgz
   ```

   For a specific version (replace `vX.Y.Z` with the desired release tag):
   ```bash
   curl -L -o kthena.tgz https://github.com/volcano-sh/kthena/releases/download/vX.Y.Z/kthena.tgz
   ```

2. **Install from the downloaded package:**

   ```bash
   helm install kthena kthena.tgz --namespace kthena-system --create-namespace
   ```

## Configuration Options

### Component-Scoped Installation

Kthena is modular: the **workload** controllers and the **networking** router are separate Helm subcharts with separate CRD groups, and neither depends on the other at runtime. Install only what you need — a component-scoped install brings in just that component's CRDs, RBAC, and webhooks.

| Subchart     | Component                                                  | CRDs installed                                       |
| :----------- | :--------------------------------------------------------- | :--------------------------------------------------- |
| `workload`   | `kthena-controller-manager` (model lifecycle, autoscaling) | `ModelServing`, `ModelBooster`, `AutoscalingPolicy`  |
| `networking` | `kthena-router` (inference traffic routing)                | `ModelRoute`, `ModelServer`, `ExternalModelProvider` |

**Workload controllers only** — manage model workloads with Kthena while keeping your existing gateway for traffic:

```bash
helm install kthena oci://ghcr.io/volcano-sh/charts/kthena --version v1.1.0 \
  --namespace kthena-system --create-namespace \
  --set networking.enabled=false
```

**Router only** — use Kthena Router as a standalone, model-aware LLM gateway in front of pods managed by Deployments, StatefulSets, another operator, or external providers:

```bash
helm install kthena oci://ghcr.io/volcano-sh/charts/kthena --version v1.1.0 \
  --namespace kthena-system --create-namespace \
  --set workload.enabled=false
```

:::note
The deprecated `ModelBooster` API requires **both** subcharts. It remains available in v1.1, with removal no earlier than v1.5. For new deployments, use `ModelServing`, `ModelServer`, and `ModelRoute` directly; with a component-scoped install, use that component's CRDs. See the [deprecation details](../user-guide/model-deployment.md#modelbooster-deprecation).
:::

You can enable the other component later with `helm upgrade --set <subchart>.enabled=true`. Note that Helm does not install files under a chart's `crds/` directory during an upgrade, so apply the newly enabled component's CRDs yourself first:

```bash
# 1. Fetch and unpack the chart. Replace <chart-version> with the chart version
#    you have installed — `helm list -n kthena-system` shows it.
helm pull oci://ghcr.io/volcano-sh/charts/kthena --version <chart-version> --untar

# 2. Apply the CRDs of the subchart you are enabling: use `networking` for the
#    router, or `workload` for the controllers.
kubectl apply --server-side -f kthena/charts/<subchart>/crds/

# 3. Enable the subchart. This example turns on the router; use
#    `--set workload.enabled=true` to turn on the controllers instead.
helm upgrade kthena oci://ghcr.io/volcano-sh/charts/kthena --version v1.1.0 \
  --namespace kthena-system --reuse-values \
  --set networking.enabled=true
```

### Helm Values

You can customize the installation by providing values:

```bash
helm install kthena oci://ghcr.io/volcano-sh/charts/kthena --version v1.1.0 \
  --namespace kthena-system \
  --create-namespace \
  --set workload.controllerManager.replicas=2 \
  --set global.certManagementMode=cert-manager \
  --set networking.kthenaRouter.tls.enabled=true
```

This example requires [cert-manager](https://cert-manager.io/docs/installation/) in the cluster. Router TLS is not available in the default `auto` certificate management mode. See [Certificate Management](../general/cert-manager.md).

### Common Configuration Parameters

| Parameter                             | Description                                                    | Default |
| :------------------------------------ | :------------------------------------------------------------- | :------ |
| `workload.enabled`                    | Install the workload controllers and their CRDs                | `true`  |
| `networking.enabled`                  | Install the Kthena Router and its CRDs                         | `true`  |
| `workload.controllerManager.replicas` | Number of controller manager replicas                          | `1`     |
| `networking.kthenaRouter.replicas`    | Number of router replicas                                      | `1`     |
| `networking.kthenaRouter.tls.enabled` | Enable TLS for the router (`cert-manager` or `manual` mode)    | `false` |
| `global.certManagementMode`           | Certificate management mode (`auto`, `cert-manager`, `manual`) | `auto`  |

### Full Values Reference

For a complete list of all configurable Helm values, see the [Helm Chart Values Reference](../reference/helm-chart-values.md).

## Upgrade CRDs before Helm

Helm installs CRDs from a chart during the first installation, but `helm upgrade` does not update them. Apply the CRDs from the target Kthena version before upgrading the release:

```bash
helm show crds oci://ghcr.io/volcano-sh/charts/kthena \
  --version vX.Y.Z \
  | kubectl apply --server-side -f -

helm upgrade kthena oci://ghcr.io/volcano-sh/charts/kthena \
  --version vX.Y.Z \
  --namespace kthena-system
```

This order is required for releases that add a CRD, including the release that introduces `ExternalModelProvider`. If the Router starts before that CRD exists, its informer cannot finish its initial sync and the Router does not begin serving requests.

## Verification

After installation, verify that all components are running:

```bash
# Check all pods are running
kubectl get pods -n kthena-system

# Check CRDs are installed (CRDs are included in the main manifest/chart)
kubectl get crd | grep serving.volcano.sh

# Check services
kubectl get svc -n kthena-system
```

## Optional Components

### Gang Scheduling

Kthena leverages **Volcano** (a high-performance batch system for Kubernetes) to provide gang scheduling capabilities.

If you need gang scheduling capabilities, you can install Volcano by following the official installation guide of [Volcano](https://volcano.sh/en/docs/installation/).

### Kthena CLI

The Kthena CLI provides kubectl‑style commands for managing AI inference workloads on Kubernetes, featuring quick deployment via curated templates and optional integration with kubectl‑ai for natural‑language command generation.

#### Installation

Download the latest binary from the [releases page](https://github.com/volcano-sh/kthena/releases) or build from source:

```bash
go install github.com/volcano-sh/kthena/cli/kthena@latest
```

Please see [Kthena CLI Documentation](../reference/kthena-cli.md) for more details.
