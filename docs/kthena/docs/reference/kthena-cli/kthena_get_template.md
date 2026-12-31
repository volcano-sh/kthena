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

### Examples

```
  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
  kthena get template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B -o yaml
```

### Options

```
  -h, --help[=true|false]   help for template
```

### Options inherited from parent commands

```
  -A, --all-namespaces[=true|false]   List resources across all namespaces
  -n, --namespace string              Kubernetes namespace (default: current context namespace)
  -o, --output string                 Output format (yaml|json|table)
```

### SEE ALSO

* [kthena get](kthena_get.md)	 - Display one or many resources

