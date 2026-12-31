---
title: Kthena CLI
---
## kthena describe autoscaling-policy

Show detailed information about an autoscaling policy

### Synopsis

Show detailed information about a specific AutoscalingPolicy resource in the cluster.

This will display the autoscaling policy configuration and rules.

```
kthena describe autoscaling-policy [NAME] [flags]
```

### Examples

```
  kthena describe autoscaling-policy my-policy
  kthena describe asp my-policy -n production
```

### Options

```
  -h, --help[=true|false]   help for autoscaling-policy
```

### Options inherited from parent commands

```
  -n, --namespace string   Kubernetes namespace (default: current context namespace)
```

### SEE ALSO

* [kthena describe](kthena_describe.md)	 - Show detailed information about a specific resource

