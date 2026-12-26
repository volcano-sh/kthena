---
title: Kthena CLI
---
## kthena describe model-booster

Show detailed information about a model booster

### Synopsis

Show detailed information about a specific ModelBooster resource in the cluster.

ModelBooster is deprecated in v1.1; prefer model-serving and model-server.
This will display the model booster configuration, status, and resource details.

```
kthena describe model-booster [NAME] [flags]
```

### Examples

```
  kthena describe model-booster my-model
  kthena describe model-booster my-model -n production
```

### Options

```
  -h, --help[=true|false]   help for model-booster
```

### Options inherited from parent commands

```
  -n, --namespace string   Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

