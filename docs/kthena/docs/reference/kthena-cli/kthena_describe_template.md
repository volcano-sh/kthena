---
title: Kthena CLI
---
## kthena describe template

Show detailed information about a template

### Synopsis

Show detailed information about a specific template.

This will display the template description, available variables,
and the full template content. Use the vendor/model name shown by
"kthena get templates".

```
kthena describe template [NAME] [flags]
```

### Examples

```
  kthena describe template deepseek-ai/DeepSeek-R1-Distill-Qwen-32B
  kthena describe template Qwen/Qwen3-8B
```

### Options

```
  -h, --help[=true|false]   help for template
```

### Options inherited from parent commands

```
  -n, --namespace string   Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

