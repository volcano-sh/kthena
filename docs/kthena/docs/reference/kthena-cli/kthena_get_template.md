---
title: Kthena CLI
---
## kthena get template

Get a specific template

### Synopsis

Get a specific template by name.

Use -o yaml flag to output the template content in YAML format.

```
kthena get template [NAME] [flags]
```

### Options

```
  -h, --help[=true|false]   help for template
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

