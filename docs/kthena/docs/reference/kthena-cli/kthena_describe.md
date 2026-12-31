---
title: Kthena CLI
---
## kthena describe

Show detailed information about a specific resource

### Synopsis

Show detailed information about a specific resource.

describe prints a short header (name, namespace, creation time, age) followed
by the full resource as YAML. It resolves the namespace from -n/--namespace,
then the kubeconfig context; it has no -A/--all-namespaces flag.

Supported resources:
  template NAME          Show one bundled manifest template
  model-serving          Describe a ModelServing (alias: ms)
  model-server           Describe a ModelServer (alias: mserver)
  model-route            Describe a ModelRoute (alias: mroute)
  autoscaling-policy     Describe an AutoscalingPolicy (alias: asp)
  model-booster          Describe a deprecated ModelBooster

Unlike get, describe uses the singular resource name; the plural forms are
not registered.

### Examples

```
  kthena describe template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
  kthena describe model-serving my-serving
  kthena describe model-server my-server
  kthena describe model-route my-route
  kthena describe asp my-policy
  kthena describe model-serving my-serving -n production
```

### Options

```
  -h, --help[=true|false]   help for describe
  -n, --namespace string    Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena](kthena.md)	 - Kthena CLI for managing AI inference workloads
* [kthena describe autoscaling-policy](kthena_describe_autoscaling-policy.md)	 - Show detailed information about an autoscaling policy
* [kthena describe model-booster](kthena_describe_model-booster.md)	 - Show detailed information about a model booster
* [kthena describe model-route](kthena_describe_model-route.md)	 - Show detailed information about a model route
* [kthena describe model-server](kthena_describe_model-server.md)	 - Show detailed information about a model server
* [kthena describe model-serving](kthena_describe_model-serving.md)	 - Show detailed information about a model serving workload
* [kthena describe template](kthena_describe_template.md)	 - Show detailed information about a template

