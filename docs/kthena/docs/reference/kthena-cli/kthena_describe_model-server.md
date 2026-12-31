---
title: Kthena CLI
---
## kthena describe model-server

Show detailed information about a model server

### Synopsis

Show detailed information about a specific ModelServer resource in the cluster.

This will display the model server configuration including inference engine, workload selector, and traffic policy.

```
kthena describe model-server [NAME] [flags]
```

### Examples

```
  kthena describe model-server my-server
  kthena describe mserver my-server -n production
```

### Options

```
  -h, --help[=true|false]   help for model-server
```

### Options inherited from parent commands

```
  -n, --namespace string   Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

