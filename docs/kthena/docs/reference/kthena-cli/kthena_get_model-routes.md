---
title: Kthena CLI
---
## kthena get model-routes

List model routes

### Synopsis

List ModelRoute resources in the cluster.

Columns: NAME, MODEL, RULES, AGE (plus NAMESPACE with --all-namespaces).
MODEL is the routed model name, or the LoRA adapters when the route only
serves adapters. RULES is the number of rules in the route.

```
kthena get model-routes [flags]
```

### Examples

```
  kthena get model-routes
  kthena get mroute -n production
  kthena get model-routes --all-namespaces
```

### Options

```
  -h, --help[=true|false]   help for model-routes
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

