---
title: Kthena CLI
---
## kthena get model-boosters

List registered models

### Synopsis

List Model resources in the cluster. 

ModelBooster is deprecated in v1.1; prefer ModelServing and ModelServer.
If NAME is provided, only models containing the specified name will be displayed.

```
kthena get model-boosters [NAME] [flags]
```

### Examples

```
  kthena get model-boosters
  kthena get model-boosters my-model
  kthena get model-boosters --all-namespaces
```

### Options

```
  -h, --help[=true|false]   help for model-boosters
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

