---
title: Kthena CLI
---
## kthena get templates

List available manifest templates

### Synopsis

List all available manifest templates that can be used with kthena commands.

Templates are predefined combinations of kthena resources that can be
customized with your specific values.

```
kthena get templates [flags]
```

### Examples

```
  kthena get templates
  kthena get templates -o yaml
```

### Options

```
  -h, --help[=true|false]   help for templates
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

