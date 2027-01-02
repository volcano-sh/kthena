# Kthena CLI

The Kthena CLI provides kubectl-style commands for managing AI inference workloads on Kubernetes, featuring quick deployment via curated templates and optional integration with kubectl-ai for natural-language command generation.

:::note ModelBooster templates
ModelBooster is deprecated in v1.1; use ModelServing, ModelServer, and ModelRoute. Removal is no earlier than v1.5. CLI templates that create ModelBooster resources are retained for existing users. For new deployments, follow the [ModelServing quick start](../getting-started/quick-start.md#modelserving).
:::

This page is a practical guide to using the CLI directly. The kubectl-ai integration lives on its own page: [kubectl-ai integration](kthena-cli-kubectl-ai.md).

## Getting started

### Installation

To install the Kthena CLI, see the [Installation Guide](../getting-started/installation.md#kthena-cli).

### Kubeconfig and context

Commands that talk to the cluster load the kubeconfig with the usual kubectl precedence:

1. the files in the `KUBECONFIG` environment variable (a list of paths),
2. otherwise `~/.kube/config`.

The current context selects the cluster, the user and the default namespace. Template commands (`get templates`, `get template`, `describe template`) work without a cluster or kubeconfig.

### Namespace resolution

| Command | Precedence |
|---|---|
| `kthena get ...` / `kthena describe ...` | `-A` / `--all-namespaces` (all namespaces, adds a `NAMESPACE` column) → explicit `-n` / `--namespace` → namespace of the current kubeconfig context (falls back to `default`) |
| `kthena create manifest` | explicit `-n` / `--namespace` → `namespace` value from `--values-file` / `--set` → `default` |

### RBAC

The CLI talks to the Kthena CRDs through the Kubernetes API server. To read resources you need `get` and `list` (and `get` for `describe`) on the CRDs in the target namespace:

- `modelboosters`, `modelservings`, `autoscalingpolicies` in the `workload.serving.volcano.sh` API group,
- `modelroutes`, `modelservers` in the `networking.serving.volcano.sh` API group.

`kthena create manifest` additionally needs `create` on the kinds in the rendered manifest. You can check access with, for example:

```bash
kubectl auth can-i list modelservings.workload.serving.volcano.sh -n <namespace>
kubectl auth can-i get modelroutes.networking.serving.volcano.sh -n <namespace>
```

## Command guide

The CLI has three verbs:

| Verb | What it does |
|---|---|
| `kthena get` | Lists resources, templates or a single template |
| `kthena describe` | Shows details of one resource or template |
| `kthena create manifest` | Renders a template and applies the resources |

### Supported resources and aliases

| Resource | `get` | Aliases | `describe` | Aliases |
|---|---|---|---|---|
| Templates | `kthena get templates` | | | |
| One template | `kthena get template <name>` | | `kthena describe template <name>` | |
| ModelServing | `kthena get model-servings` | `ms`, `model-serving` | `kthena describe model-serving <name>` | `ms` |
| ModelServer | `kthena get model-servers` | `mserver`, `model-server` | `kthena describe model-server <name>` | `mserver` |
| ModelRoute | `kthena get model-routes` | `mroute`, `model-route` | `kthena describe model-route <name>` | `mroute` |
| AutoscalingPolicy | `kthena get autoscaling-policies` | `asp`, `autoscaling-policy` | `kthena describe autoscaling-policy <name>` | `asp` |
| ModelBooster (deprecated) | `kthena get model-boosters [name]` | `model-booster` | `kthena describe model-booster <name>` | |

### `kthena get`

Table output is the default. `-A` / `--all-namespaces` lists across all namespaces and prepends a `NAMESPACE` column. `-o` / `--output` accepts `yaml|json|table` and is currently honored by the template commands (`get templates`, `get template`); the cluster resource commands print the table output.

| Command | Columns | Notes |
|---|---|---|
| `get templates` | `NAME DESCRIPTION` | `-o yaml` prints the template list (name, description, filePath) as YAML |
| `get template <name>` | template YAML | default and `-o yaml` print the template file; any other `-o` value prints a `NAME DESCRIPTION` table |
| `get model-servings` | `NAME READY STATUS AGE` | `READY` is `availableReplicas/replicas`; `STATUS` is `Available`, `Updating`, `Progressing` or `Unknown`, derived from the ModelServing conditions |
| `get model-servers` | `NAME ENGINE PORT AGE` | `ENGINE` is the inference engine; `PORT` lists the unique endpoint ports (or the workload port) |
| `get model-routes` | `NAME MODEL RULES AGE` | `MODEL` is `spec.modelName`, the LoRA adapters, or `<lora>`; `RULES` is the number of rules |
| `get autoscaling-policies` | `NAME AGE` | |
| `get model-boosters [name]` | `NAME STATUS AGE` | optional `name` is a case-insensitive substring filter; `STATUS` is `Failed`, `Active`, `Initialized` or `Unknown` |

Examples:

```bash
kthena get templates
kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
kthena get model-servings
kthena get ms -n production
kthena get model-servers --all-namespaces
kthena get model-routes
kthena get autoscaling-policies
kthena get model-boosters my-deepseek
```

Sample output:

```text
$ kthena get model-servings
NAME       READY   STATUS      AGE
my-qwen    1/1     Available   3m20s

$ kthena get model-servers
NAME            ENGINE   PORT    AGE
my-qwen-server  vllm     8000    3m18s

$ kthena get model-routes
NAME        MODEL                      RULES   AGE
my-qwen     Qwen/Qwen3-8B              1       3m15s
```

### `kthena describe`

`kthena describe <resource> <name>` prints the object metadata (namespace, creation time, age) and its resource details.

```bash
kthena describe template Qwen/Qwen3-8B
kthena describe model-serving my-qwen
kthena describe model-server my-qwen-server
kthena describe model-route my-qwen
kthena describe autoscaling-policy my-policy
```

### `kthena create manifest`

Renders a template, prints the YAML, asks for confirmation and applies the resources.

| Flag | Description |
|---|---|
| `-t`, `--template` | Template name to use (required), for example `Qwen/Qwen3-8B` |
| `-f`, `--values-file` | YAML file with template values |
| `--set key=value,key2=value2` | Set template values on the command line (repeatable) |
| `--name` | Name for the inference workload |
| `-n`, `--namespace` | Namespace to create resources in (default `default`) |
| `--dry-run` | Print the rendered YAML and exit without applying |

Value precedence (highest wins):

1. `--name` (sets `name`)
2. `--set key=value`
3. `--values-file`
4. template defaults

For the namespace: an explicit `-n` overrides the `namespace` value from the values file or `--set`; otherwise that value is used; the flag default `default` applies only when no namespace was set anywhere.

The rendered manifest may contain any of the supported resource kinds: `ModelBooster` (the legacy templates shipped with the CLI), `ModelServing`, `ModelServer` and `ModelRoute`.

```bash
# Preview the rendered YAML without applying
kthena create manifest --template Qwen/Qwen3-8B --name my-qwen --dry-run

# Save it for review
kthena create manifest --template Qwen/Qwen3-8B --name my-qwen --dry-run > my-qwen.yaml

# Apply after review
kthena create manifest --template Qwen/Qwen3-8B --name my-qwen -n production
```

## Templates

Templates are curated YAML manifests bundled with the CLI.

```bash
# List all templates
kthena get templates

# Inspect one template (prints the template YAML)
kthena describe template Qwen/Qwen3-8B
kthena get template Qwen/Qwen3-8B -o yaml
```

### Template catalog

| Template | Variant | Notes |
|---|---|---|
| `deepseek-ai/DeepSeek-R1-Distill-Qwen-7B` | GPU | DeepSeek-R1 distill |
| `deepseek-ai/DeepSeek-R1-Distill-Qwen-32B` | GPU | DeepSeek-R1 distill |
| `deepseek-ai/DeepSeek-R1-Distill-Qwen-7B-NPU` | NPU | requires NPU nodes |
| `deepseek-ai/DeepSeek-R1-Distill-Qwen-32B-NPU` | NPU | requires NPU nodes |
| `Qwen/Qwen3-8B` | GPU | Qwen3 8B |
| `Qwen/Qwen3-32B` | GPU | Qwen3 32B |
| `Qwen/Qwen3-8B-NPU` | NPU | requires NPU nodes |
| `Qwen/Qwen3-32B-NPU` | NPU | requires NPU nodes |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct` | GPU | Qwen3 Coder MoE |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-NPU` | NPU | requires NPU nodes |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-PD-Disaggregated-LMCache` | GPU, PD-disaggregated | prefill/decode split with LMCache |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-PD-Disaggregated-Mooncake` | GPU, PD-disaggregated | prefill/decode split with Mooncake |
| `Qwen/Qwen3-Coder-30B-A3B-Instruct-PD-Disaggregated-NixlConnector` | GPU, PD-disaggregated | prefill/decode split with NixlConnector |

All templates currently render a legacy `ModelBooster` resource. ModelBooster is deprecated since v1.1 (removal no earlier than v1.5); for new deployments prefer `ModelServing`, `ModelServer` and `ModelRoute` directly, see the [ModelServing quick start](../getting-started/quick-start.md#modelserving).

## End-to-end workflow: inspect a running deployment

```bash
# 1. Find the serving workload
kthena get model-servings -n production

# 2. Inspect its status and conditions
kthena describe model-serving my-qwen -n production

# 3. Look at the model server and route that back it
kthena get model-servers -n production
kthena get model-routes -n production
kthena describe model-server my-qwen-server -n production
kthena describe model-route my-qwen -n production
```

If `READY` is not `replicas/replicas` or `STATUS` is `Progressing` / `Unknown`, use `describe` on the ModelServing and its ModelServer to see the conditions and events.

## Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| kubeconfig errors (for example no configuration found) | no kubeconfig in the default location | set `KUBECONFIG` or place the config in `~/.kube/config` |
| empty list / resources not found | wrong namespace | pass `-n <namespace>` or `-A` |
| `the server doesn't have a resource type ...` or 404 | Kthena CRDs not installed | install the CRDs/chart, see the [Installation Guide](../getting-started/installation.md) |
| `forbidden` / permission denied | RBAC | check `kubectl auth can-i <verb> <resource>.<group> -n <namespace>` |
| `template '...' not found` | wrong template name | run `kthena get templates`; names are `vendor/model`, for example `Qwen/Qwen3-8B` |
| resources created in the wrong namespace | template/values namespace | pass `-n` explicitly; it overrides the namespace from values |

## Further Reading

- [kubectl-ai integration](kthena-cli-kubectl-ai.md) — using the Kthena CLI as a kubectl-ai tool.
- [Kthena CLI command reference](kthena-cli/kthena) — generated reference for `kthena` commands and flags.
- [Kthena Project](https://github.com/volcano-sh/kthena) — main repository with architecture, examples, and contributing guidelines.
