---
title: Kthena CLI
---
## kthena describe model-route

Show detailed information about a model route

### Synopsis

Show detailed information about a specific ModelRoute resource in the cluster.

This will display the model route configuration including rules, target models, and rate limits.

```
kthena describe model-route [NAME] [flags]
```

### Options

```
  -h, --help[=true|false]   help for model-route
```

### Options inherited from parent commands

```
      --context string      Name of the kubeconfig context to use (default: current context)
      --kubeconfig string   Path to the kubeconfig file (default: KUBECONFIG or ~/.kube/config)
  -n, --namespace string    Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

