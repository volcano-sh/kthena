---
title: Kthena CLI
---
## kthena get

Display one or many resources

### Synopsis

Display one or many resources.

Supported resources:
  templates              List the bundled manifest templates
  template NAME          Show one bundled manifest template
  model-servings         List ModelServing resources (alias: ms, model-serving)
  model-servers          List ModelServer resources (alias: mserver, model-server)
  model-routes           List ModelRoute resources (alias: mroute, model-route)
  autoscaling-policies   List AutoscalingPolicy resources (alias: asp, autoscaling-policy)
  model-boosters         List deprecated ModelBooster resources (alias: model-booster)

The namespace comes from -n/--namespace and falls back to the current
kubeconfig context. For cluster resources, -A/--all-namespaces lists
across every namespace and adds a NAMESPACE column. Templates are local
and ignore both flags.

### Examples

```
  # Browse and inspect bundled templates
  kthena get templates
  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B -o yaml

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

### Options

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -h, --help[=true|false]             help for get
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena](kthena.md)	 - Kthena CLI for managing AI inference workloads
* [kthena get autoscaling-policies](kthena_get_autoscaling-policies.md)	 - List autoscaling policies
* [kthena get model-boosters](kthena_get_model-boosters.md)	 - List registered models
* [kthena get model-routes](kthena_get_model-routes.md)	 - List model routes
* [kthena get model-servers](kthena_get_model-servers.md)	 - List model servers
* [kthena get model-servings](kthena_get_model-servings.md)	 - List model serving workloads
* [kthena get template](kthena_get_template.md)	 - Get a specific template
* [kthena get templates](kthena_get_templates.md)	 - List available manifest templates

