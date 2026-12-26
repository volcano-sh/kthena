---
title: Kthena CLI
---
## kthena create manifest

Create resources from a manifest template

### Synopsis

Create kthena resources from predefined manifest templates.

Manifests are predefined combinations of kthena resources that can be
customized with your specific values. This command will:
1. Render the template with your provided values
2. Show you the resulting YAML
3. Ask for confirmation
4. Apply the resources to Kubernetes (unless --dry-run is specified)

Values merge in this order (highest priority first): --name and an explicit
-n/--namespace, then --set, then --values-file, then the template defaults.
Without an explicit -n, a namespace from --values-file or --set is kept.

ModelBooster is deprecated as of Kthena v1.1.
Use ModelServing, ModelServer, and ModelRoute instead.
ModelBooster remains supported during the deprecation period and will be removed no earlier than Kthena v1.5.

The bundled templates render legacy ModelBooster resources. Browse them with
"kthena get templates" and inspect one with "kthena describe template".

```
kthena create manifest [flags]
```

### Examples

```
  # Preview the rendered YAML without touching the cluster
  kthena create manifest --template Qwen/Qwen3-8B --name my-qwen --dry-run

  # Render with values from a file
  kthena create manifest --template Qwen/Qwen3-8B --values-file values.yaml --dry-run

  # Override individual template values
  kthena create manifest --template Qwen/Qwen3-8B --name my-qwen --set gpuLimit=4,workerReplicas=2 --dry-run
```

### Options

```
      --dry-run[=true|false]   Show rendered template without applying to cluster
  -h, --help[=true|false]      help for manifest
      --name string            Name for the inference workload
  -n, --namespace string       Kubernetes namespace to create resources in (default "default")
      --set stringToString     Set template values (can specify multiple or separate values with commas: key1=val1,key2=val2) (default [])
  -t, --template string        Template name to use (required)
  -f, --values-file string     YAML file containing template values
```

### SEE ALSO

* [kthena create](kthena_create.md)	 - Create kthena resources

