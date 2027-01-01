---
title: Kthena CLI
---
## kthena describe template

Show detailed information about a template

### Synopsis

Show detailed information about a specific template.

This will display the template description, available variables,
and the full template content.

```
kthena describe template [NAME] [flags]
```

### Options

```
  -h, --help[=true|false]   help for template
```

### Options inherited from parent commands

```
      --context string      Name of the kubeconfig context to use (default: current context)
      --kubeconfig string   Path to the kubeconfig file (default: KUBECONFIG or ~/.kube/config)
  -n, --namespace string    Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

