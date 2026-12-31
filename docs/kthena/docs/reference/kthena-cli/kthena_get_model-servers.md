---
title: Kthena CLI
---
## kthena get model-servers

List model servers

### Synopsis

List ModelServer resources in the cluster.

Columns: NAME, ENGINE, PORT, AGE (plus NAMESPACE with --all-namespaces).
ENGINE is spec.inferenceEngine. PORT is the comma-separated list of distinct
ports used by the serving instances: each endpoint's port, or
spec.workloadPort.port when an endpoint omits it. Without endpoints, PORT is
spec.workloadPort.port.

```
kthena get model-servers [flags]
```

### Examples

```
  kthena get model-servers
  kthena get mserver -n production
  kthena get model-servers --all-namespaces
```

### Options

```
  -h, --help[=true|false]   help for model-servers
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

