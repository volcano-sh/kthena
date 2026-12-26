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

### Examples

```
  kthena describe model-route my-route
  kthena describe mroute my-route -n production
```

### Options

```
  -h, --help[=true|false]   help for model-route
```

### Options inherited from parent commands

```
  -n, --namespace string   Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

