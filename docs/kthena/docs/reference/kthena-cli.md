# Kthena CLI

`kthena` is a kubectl-style command-line tool for Kthena, a Kubernetes-native
LLM inference platform. Use it to browse the bundled deployment templates,
inspect `ModelServing`, `ModelServer`, `ModelRoute`, `AutoscalingPolicy`, and
legacy `ModelBooster` resources, and create resources from templates.

If you are new to Kthena, start with the
[ModelServing quick start](../getting-started/quick-start.md#modelserving) and
come back here for the command details.

:::note ModelBooster is deprecated
ModelBooster is deprecated in v1.1; use ModelServing, ModelServer, and
ModelRoute. Removal is no earlier than v1.5. The bundled CLI templates still
render legacy ModelBooster resources for existing users. For new deployments,
follow the [ModelServing quick start](../getting-started/quick-start.md#modelserving).
:::

## Installation

Download the latest binary from the
[releases page](https://github.com/volcano-sh/kthena/releases), or build from
source:

```bash
# Latest release
go install github.com/volcano-sh/kthena/cli/kthena@latest

# Build matching this guide (current main)
go install github.com/volcano-sh/kthena/cli/kthena@main
```

Verify the installation:

```bash
kthena --help
```

:::note Version-specific behavior
This page describes the current `main` branch. Where behavior changed after the
latest release, the affected sections call out the difference. Install `@main`
(or build from source) to match every example on this page.
:::

See [Installation](../getting-started/installation.md#kthena-cli) for the full
setup, including the CRDs the CLI talks to.

## Connecting to a cluster

The CLI uses the same client configuration as `kubectl`:

- **Kubeconfig loading** follows kubectl's precedence: the `KUBECONFIG`
  environment variable (a path list) first, then `~/.kube/config`.
- **Context** comes from the active kubeconfig context. Switch between existing
  contexts with `kubectl config use-context`, or point `KUBECONFIG` at another
  file for one command. If you have no kubeconfig yet, obtain one from your
  cluster administrator or provider first.
- **Namespace** resolution for `get` is, in order:
  1. `-A`/`--all-namespaces` — list across every namespace.
  2. `-n`/`--namespace` — the namespace you pass.
  3. The kubeconfig context namespace (falls back to `default`).
- **`describe`** resolves the namespace from `-n`/`--namespace`, then the
  kubeconfig context. It has no `-A`/`--all-namespaces` flag.
- **Templates** (`get templates`, `get template`, `describe template`) are
  read from bundled files and ignore namespace flags.
- **`create manifest`** uses `-n`/`--namespace` with a `default` default. On
  current `main`, an explicit `-n` overrides a `namespace` value from
  `--values-file` or `--set`; otherwise a namespace from those values is kept.
  In v1.1.0 and earlier, `-n` only applies when those values do not set
  `namespace`, so `--set namespace=prod -n dev` renders `prod` there.

The CLI authenticates as your kubeconfig identity:

- Reading namespaced resources needs `get`/`list` in the target namespaces. A
  namespaced Role/RoleBinding is enough.
- `-A`/`--all-namespaces` lists across every namespace, so it needs a
  cluster-wide `list` (a ClusterRole/ClusterRoleBinding).
- `create manifest` (without `--dry-run`) needs `create` on the rendered
  kinds in the target namespace.

## Command overview

| Command | Purpose |
|---------|---------|
| `kthena get` | List resources, or print a template |
| `kthena describe` | Show a resource (or template) in detail as YAML |
| `kthena create manifest` | Render a template and create the resources |
| `kthena completion` | Generate shell completion scripts |

Run `kthena <command> --help` for flags, or see the generated
[command reference](#command-reference).

## `kthena get`

`kthena get` takes one resource verb:

| Resource | Aliases | What it lists |
|----------|---------|---------------|
| `templates` | — | Bundled manifest templates |
| `template NAME` | — | One bundled template |
| `model-servings` | `ms`, `model-serving` | ModelServing workloads |
| `model-servers` | `mserver`, `model-server` | ModelServer backends |
| `model-routes` | `mroute`, `model-route` | ModelRoute traffic rules |
| `autoscaling-policies` | `asp`, `autoscaling-policy` | AutoscalingPolicy resources |
| `model-boosters` | `model-booster` | Deprecated ModelBooster resources |

```bash
# Browse and inspect bundled templates
kthena get templates
kthena describe template Qwen/Qwen3-8B
kthena get template Qwen/Qwen3-8B -o yaml

# List resources in the current namespace
kthena get model-servings
kthena get model-servers
kthena get model-routes
kthena get autoscaling-policies

# Pick a namespace or list across all namespaces
kthena get model-servings -n production
kthena get model-servers --all-namespaces

# Resource aliases are accepted
kthena get ms
kthena get mserver
kthena get mroute
```

### Output formats

The `-o`/`--output` flag is currently honored by the template commands:

- `kthena get templates -o yaml` prints the template list as YAML with `Name`,
  `Description`, and `FilePath` fields. With no `-o`, it prints a table.
- `kthena get template NAME` prints the raw template content. `-o yaml` is
  equivalent.
- The resource list commands always print a table. YAML and JSON output for
  those lists is tracked in
  [#1888](https://github.com/volcano-sh/kthena/issues/1888).

### Table columns

| Command | Columns |
|---------|---------|
| `get templates` | `NAME`, `DESCRIPTION` |
| `get model-servings` | `NAME`, `READY`, `STATUS`, `AGE` |
| `get model-servers` | `NAME`, `ENGINE`, `PORT`, `AGE` |
| `get model-routes` | `NAME`, `MODEL`, `RULES`, `AGE` |
| `get autoscaling-policies` | `NAME`, `AGE` |
| `get model-boosters` | `NAME`, `STATUS`, `AGE` |

`-A`/`--all-namespaces` is available on `get` and adds a leading `NAMESPACE`
column to the cluster resource tables. The template listings are local and do
not gain one.

- `READY` is `availableReplicas/replicas` for the ModelServing.
- `STATUS` for a ModelServing is derived from its conditions: `Available`,
  `Updating`, `Progressing`, or `Unknown`. For a ModelBooster it is `Failed`,
  `Active`, `Initialized`, or `Unknown`.
- `ENGINE` is `spec.inferenceEngine`, one of `vLLM`, `SGLang`, or
  `TensorRTLLM`. `PORT` lists the distinct ports of the serving instances,
  comma-separated: each endpoint's `port`, or `spec.workloadPort.port` when an
  endpoint omits it. Without `endpoints`, it is `spec.workloadPort.port`.
- `MODEL` is `spec.modelName`. When a route only serves LoRA adapters, it lists
  them comma-separated, or prints `<lora>` when none are set. `RULES` is the
  number of rules in the route.

## `kthena describe`

`kthena describe <resource> NAME` prints a short header (name, namespace,
creation time, age) followed by the full resource as YAML. It is useful for
inspecting the exact spec and status:

```bash
kthena describe model-serving my-serving
kthena describe model-server my-server
kthena describe model-route my-route
kthena describe autoscaling-policy my-policy
kthena describe template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
```

Describe uses the singular resource name (`model-serving`, `model-server`,
`model-route`, `autoscaling-policy`, `model-booster`) and accepts the short
aliases `ms`, `mserver`, `mroute`, and `asp`. Unlike `get`, the plural forms
are not registered, and `describe` has no `-A`/`--all-namespaces` flag.

## `kthena create manifest`

`kthena create manifest` renders one bundled template and, after you confirm,
creates the resulting resources:

```bash
# Preview only: prints the rendered YAML and does not touch the cluster
kthena create manifest --template Qwen/Qwen3-8B --name my-qwen --dry-run

# Apply after an interactive [y/N] confirmation
kthena create manifest --template Qwen/Qwen3-8B --name my-qwen
```

With `--dry-run`, the rendered YAML goes to standard output without any
progress banners. Redirect it to a file to inspect it before applying:

```bash
kthena create manifest --template Qwen/Qwen3-8B --name my-qwen --dry-run > my-qwen.yaml
```

### Values and precedence

Template values come from `--values-file`, `--set`, `--name`, and
`-n`/`--namespace`. They merge in this order (highest priority first):

1. `--name` and an explicit `-n`/`--namespace`.
2. `--set key=value` (repeatable; comma-separated pairs are also accepted).
3. `--values-file` (a single YAML mapping).
4. Template defaults.

Without an explicit `-n`, a `namespace` from `--values-file` or `--set` is
kept; otherwise the flag default `default` is used. On v1.1.0 and earlier, an
explicit `-n` also does not override a `namespace` from `--values-file` or
`--set`.

For the Qwen3-8B template, common values include `name`, `namespace`,
`modelName`, `owner`, `backendName`, `backendType`, `modelURI`, `cacheURI`,
`minReplicas`, `maxReplicas`, `workerType`, `workerImage`, `workerReplicas`,
`workerPods`, `tensorParallelSize`, and `gpuLimit`:

```bash
kthena create manifest --template Qwen/Qwen3-8B --name my-qwen \
  --set gpuLimit=4,workerReplicas=2 --dry-run
```

### Applying

Without `--dry-run`, the command prints the rendered YAML, asks
`Do you want to apply these resources to the cluster? [y/N]`, and creates the
resources when you answer `y` or `yes`. The apply path supports
`ModelServing`, `ModelBooster`, `AutoscalingPolicy`, `ModelRoute`, and
`ModelServer` kinds.

## Template catalog

List the templates and inspect any of them:

```bash
kthena get templates
kthena describe template Qwen/Qwen3-8B
kthena get template Qwen/Qwen3-8B -o yaml
```

All bundled templates currently render a legacy `ModelBooster` resource and
are marked deprecated. Template names use the `vendor/model` form; the bare
model name also works as a fallback.

| Template | Hardware | Notes |
|----------|----------|-------|
| `Qwen/Qwen3-8B`, `Qwen/Qwen3-32B` | NVIDIA GPU | vLLM backend |
| `Qwen/Qwen3-8B-NPU`, `Qwen/Qwen3-32B-NPU` | Ascend NPU | `huawei.com/ascend-1980` |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct` | NVIDIA GPU | vLLM backend |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-NPU` | Ascend NPU | `huawei.com/ascend-1980` |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-PD-Disaggregated-LMCache` | NVIDIA GPU | Prefill/decode, `LMCacheConnectorV1` |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-PD-Disaggregated-Mooncake` | NVIDIA GPU | Prefill/decode, `MooncakeConnector` |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-PD-Disaggregated-NixlConnector` | NVIDIA GPU | Prefill/decode, `NixlConnector` |
| `deepseek-ai/DeepSeek-R1-Distill-Qwen-7B`, `deepseek-ai/DeepSeek-R1-Distill-Qwen-32B` | NVIDIA GPU | vLLM backend |
| `deepseek-ai/DeepSeek-R1-Distill-Qwen-7B-NPU`, `deepseek-ai/DeepSeek-R1-Distill-Qwen-32B-NPU` | Ascend NPU | `huawei.com/ascend-1980` |

The PD-disaggregated templates deploy separate prefill and decode workers that
exchange KV cache through the named connector. Pick the connector that matches
your runtime and infrastructure.

## End-to-end workflows

### Inspect a running deployment

A ModelServing usually has a matching ModelServer and ModelRoute. Inspect the
three together to see what is deployed, which engine and port serve it, and how
traffic reaches it:

```bash
kthena get model-servings
kthena describe model-serving my-serving

kthena get model-servers
kthena describe model-server my-server

kthena get model-routes
kthena describe model-route my-route
```

Use `-A` on any of the `get` commands to find a workload when you do not know
its namespace.

### Troubleshoot a deployment

Start broad, then narrow down with `describe`:

```bash
# 1. Find the workload and note its namespace
kthena get model-servings --all-namespaces

# 2. Use that namespace for the remaining commands
kthena describe model-serving my-serving -n <namespace>
kthena get model-servers -n <namespace>
kthena get model-routes -n <namespace>
```

## Troubleshooting

| Symptom | Likely cause | Fix |
|---------|--------------|-----|
| `failed to load kubeconfig` | No kubeconfig, or `KUBECONFIG` points at a missing file | Obtain a valid kubeconfig from your cluster administrator or provider and save it to `~/.kube/config`, or point `KUBECONFIG` at it. Use `kubectl config use-context` only to switch between existing contexts. |
| `No ModelServings found in namespace X` | Wrong namespace | Pass the right `-n`, or use `-A` to search all namespaces |
| List returns a `forbidden` or `permission denied` error | The kubeconfig identity cannot `get`/`list` the resource | Grant the RBAC permissions described in [Connecting to a cluster](#connecting-to-a-cluster) |
| List returns `the server could not find the requested resource` | Kthena CRDs are not installed | Install the CRDs or the Helm chart (see [Installation](../getting-started/installation.md)) |
| `create manifest` reports `template '...' not found` | Template name is wrong | Run `kthena get templates` and copy the `vendor/model` name |

## Command reference

The generated per-command reference pages list every flag:

- [kthena](kthena-cli/kthena.md) — global options
- [kthena get](kthena-cli/kthena_get.md) — list resources
- [kthena describe](kthena-cli/kthena_describe.md) — inspect a resource
- [kthena create manifest](kthena-cli/kthena_create_manifest.md) — render and create

:::tip Keeping this page in sync
The per-command pages under `reference/kthena-cli/` are generated from the
cobra `Long`/`Example` text in `cli/kthena/cmd/*.go`. When a CLI change
affects user-visible behavior, update that help text and run `make gen-docs`
(or `go run ./cli/kthena/internal/tools/docgen/main.go`) instead of editing
the generated pages by hand. `make gen-check` in CI regenerates the pages and
fails if the tracked tree is stale.
:::

## Integrating with kubectl-ai

**[kubectl-ai](https://github.com/GoogleCloudPlatform/kubectl-ai)** is an
open-source plugin that uses large language models to interpret
natural-language prompts and generate appropriate Kubernetes commands. It ships
with built-in tools such as `kubectl` and `bash`, but can be extended with
custom tools.

By adding Kthena as a custom tool, you enable kubectl-ai to perform advanced
AI-serving operations—such as deploying DeepSeek or Qwen models, managing
scaling policies, and inspecting running workloads—using simple English
prompts.

### Prerequisites

- [kubectl-ai](https://github.com/GoogleCloudPlatform/kubectl-ai) installed and configured
- [Kthena CLI](https://github.com/volcano-sh/kthena/releases) installed and available in your `PATH`
- A Kubernetes cluster with Kthena CRDs installed (if you intend to apply resources)

### Quick start

1. **Install kubectl-ai**
   Follow the [official installation guide](https://github.com/GoogleCloudPlatform/kubectl-ai#installation).

2. **Install the Kthena CLI**
   See [Installation](../getting-started/installation.md#kthena-cli).

3. **Place the Kthena tool configuration**
   By default, kubectl-ai looks for tool configurations in
   `~/.config/kubectl-ai/tools.yaml`. Copy the following `tools.yaml` content
   to that location:

    <details>
    <summary>
    <b>tools.yaml</b>
    </summary>

    ```yaml
    - name: kthena
      description: "A CLI tool for managing Kthena AI inference workloads. Its ModelBooster deployment templates are deprecated; use ModelServing, ModelServer, and ModelRoute for new deployments."
      command: "kthena"
      command_desc: |
        The kthena command-line interface for AI inference workload management.

        For detailed documentation and advanced usage examples, visit https://kthena.volcano.sh/

        ## Deployment Guidance
        ModelBooster is deprecated in v1.1; use ModelServing, ModelServer, and ModelRoute. Removal is no earlier than v1.5.
        For new deployments, create and manage these resources directly using kubectl and reviewed YAML manifests.
        Follow the ModelServing quick start: https://kthena.volcano.sh/docs/next/getting-started/quick-start#modelserving
        The templates listed below create legacy ModelBooster resources. Use the template creation workflow only
        when the user explicitly requests a legacy ModelBooster deployment.

        Core subcommands and usage patterns:

        ## Template Management
        - `kthena get templates`: List templates, including deprecation markers for legacy ModelBooster templates
        - `kthena describe template <template-name>`: Show detailed template content and parameters
        - `kthena get template <template-name> -o yaml`: Get template in YAML format

        ## Creating Legacy ModelBooster Deployments (Deprecated)
        These commands are retained for existing users of ModelBooster templates.
        - `kthena create manifest --template <template> --name <name>`: Create and deploy a legacy ModelBooster from template
        - `kthena create manifest --template <template> --name <name> --dry-run`: Preview template rendering without applying
        - `kthena create manifest --template <template> --values-file values.yaml`: Create with custom values from file
        - `kthena create manifest --template <template> --name <name> --set key1=value1,key2=value2`: Set template values directly

        ## Resource Management
        - `kthena get model-boosters`: Inspect existing deprecated ModelBooster resources (requires Kubernetes connection)
        - `kthena get model-servings`: List model serving workloads (requires Kubernetes connection)
        - `kthena get model-servers`: List model server backends (requires Kubernetes connection)
        - `kthena get model-routes`: List model routes (requires Kubernetes connection)
        - `kthena get autoscaling-policies`: List autoscaling policies
        - `kthena describe model-booster <name>`: Inspect an existing deprecated ModelBooster
        - `kthena describe model-serving <name>`: Show detailed serving workload information
        - `kthena describe model-server <name>`: Show detailed model server information
        - `kthena describe model-route <name>`: Show detailed model route information

        ## Common Legacy Templates (Deprecated)
        These templates create ModelBooster resources and are retained for existing users:
        - deepseek-ai/DeepSeek-R1-Distill-Qwen-7B
        - deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
        - Qwen/Qwen3-8B
        - Qwen/Qwen3-32B

        ## Key Parameters for create manifest
        - `--template`: Template name (required)
        - `--name`: Name for the inference workload
        - `--namespace`: Kubernetes namespace (default: default)
        - `--dry-run`: Preview without applying
        - `--set`: Set template values (key=value pairs)
        - `--values-file`: YAML file with template values

        Legacy ModelBooster workflow (only when explicitly requested):
        1. `kthena get templates` - Browse templates and their deprecation markers
        2. `kthena describe template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B` - View template details
        3. `kthena create manifest --template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B --name my-deepseek --dry-run` - Preview
        4. `kthena create manifest --template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B --name my-deepseek` - Deploy a legacy ModelBooster
    ```
    </details>

4. **Start using kubectl-ai with Kthena**
   Run kubectl-ai with a prompt that references Kthena operations:
   ```bash
   kubectl-ai "List all available model templates using kthena"
   ```

### Tool configuration explained

The `tools.yaml` file defines how kubectl-ai invokes the `kthena` command. It
includes:

- **Command description**: A detailed overview of Kthena's capabilities and subcommands.
- **Deployment guidance**: Recommend ModelServing, ModelServer, and ModelRoute for new deployments.
- **Common usage patterns**: Examples for inspecting resources and managing legacy ModelBooster templates.
- **Available templates**: A list of deprecated ModelBooster templates (DeepSeek-R1, Qwen, etc.).
- **Key parameters**: Flags like `--template`, `--name`, `--dry-run`, and `--values-file`.

When kubectl-ai processes a prompt, it matches the intent to one of the
described subcommands and generates the appropriate `kthena` invocation.

### Example workflows

Template creation and preview examples below are legacy workflows for users
explicitly working with ModelBooster. For new deployments, use the
[ModelServing quick start](../getting-started/quick-start.md#modelserving).

#### Browse available model templates

```
kubectl-ai "Show me all model templates that kthena can deploy"
```

*Expected output:* `kthena get templates`

#### Deploy a DeepSeek model

Legacy ModelBooster workflow (deprecated):

```
kubectl-ai "Explicitly use the legacy ModelBooster workflow to create my-deepseek with the DeepSeek-R1-Distill-Qwen-32B template in the default namespace"
```

*Expected output:* `kthena create manifest --template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B --name my-deepseek`

#### Preview a deployment (dry-run)

Legacy ModelBooster template preview (deprecated):

```
kubectl-ai "Preview the legacy Qwen3-8B ModelBooster template without applying it"
```

*Expected output:* `kthena create manifest --template Qwen/Qwen3-8B --name my-qwen --dry-run`

#### Inspect running model servings

```
kubectl-ai "List all model serving workloads in the cluster using kthena"
```

*Expected output:* `kthena get model-servings --all-namespaces`

#### Get detailed template information

```
kubectl-ai "Describe the DeepSeek-R1-Distill-Qwen-7B template"
```

*Expected output:* `kthena describe template deepseek-ai/DeepSeek-R1-Distill-Qwen-7B`
