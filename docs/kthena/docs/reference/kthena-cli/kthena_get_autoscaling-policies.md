---
title: Kthena CLI
---
## kthena get autoscaling-policies

List autoscaling policies

### Synopsis

List AutoscalingPolicy resources in the cluster.

Columns: NAME, AGE (plus NAMESPACE with --all-namespaces).

```
kthena get autoscaling-policies [flags]
```

### Examples

```
  kthena get autoscaling-policies
  kthena get autoscaling-policies -n production
```

### Options

```
  -h, --help[=true|false]   help for autoscaling-policies
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

