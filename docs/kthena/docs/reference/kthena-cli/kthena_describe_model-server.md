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

### Options

```
  -h, --help[=true|false]   help for model-server
```

### Options inherited from parent commands

```
      --context string      Name of the kubeconfig context to use (default: current context)
      --kubeconfig string   Path to the kubeconfig file (default: KUBECONFIG or ~/.kube/config)
  -n, --namespace string    Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

