---
title: Kthena CLI
---
## kthena get model-boosters

List registered models

### Synopsis

List Model resources in the cluster. 

If NAME is provided, only models containing the specified name will be displayed.

```
kthena get model-boosters [NAME] [flags]
```

### Options

```
  -h, --help[=true|false]   help for model-boosters
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
      --context string                Name of the kubeconfig context to use (default: current context)
      --kubeconfig string             Path to the kubeconfig file (default: KUBECONFIG or ~/.kube/config)
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

