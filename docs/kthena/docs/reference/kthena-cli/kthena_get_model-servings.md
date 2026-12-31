---
title: Kthena CLI
---
## kthena get model-servings

List model serving workloads

### Synopsis

List ModelServing resources in the cluster.

Columns: NAME, READY, STATUS, AGE (plus NAMESPACE with --all-namespaces).

```
kthena get model-servings [flags]
```

### Examples

```
  kthena get model-servings
  kthena get model-servings -n production
  kthena get model-servings --all-namespaces
```

### Options

```
  -h, --help[=true|false]   help for model-servings
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

