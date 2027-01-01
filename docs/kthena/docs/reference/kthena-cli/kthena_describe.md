---
title: Kthena CLI
---
## kthena describe

Show detailed information about a specific resource

### Synopsis

Show detailed information about a specific resource.

You can describe templates and other kthena resources.

Examples:
  kthena describe template DeepSeek-R1-Distill-Qwen-32B
  kthena describe model-booster my-model
  kthena describe model-serving my-serving
  kthena describe autoscaling-policy my-policy

### Options

```
  -h, --help[=true|false]   help for describe
  -n, --namespace string    Kubernetes namespace (default: current context namespace)
```

### Options inherited from parent commands

```
      --context string      Name of the kubeconfig context to use (default: current context)
      --kubeconfig string   Path to the kubeconfig file (default: KUBECONFIG or ~/.kube/config)
```

### SEE ALSO

* [kthena](kthena.md)	 - Kthena CLI for managing AI inference workloads
* [kthena describe autoscaling-policy](kthena_describe_autoscaling-policy.md)	 - Show detailed information about an autoscaling policy
* [kthena describe model-booster](kthena_describe_model-booster.md)	 - Show detailed information about a model booster
* [kthena describe model-route](kthena_describe_model-route.md)	 - Show detailed information about a model route
* [kthena describe model-server](kthena_describe_model-server.md)	 - Show detailed information about a model server
* [kthena describe model-serving](kthena_describe_model-serving.md)	 - Show detailed information about a model serving workload
* [kthena describe template](kthena_describe_template.md)	 - Show detailed information about a template

