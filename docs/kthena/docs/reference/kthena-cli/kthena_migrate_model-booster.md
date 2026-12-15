---
title: Kthena CLI
---
## kthena migrate model-booster

Migrate a ModelBooster to ModelServing, ModelServer, and ModelRoute

### Synopsis

Migrate a deprecated ModelBooster resource to standalone ModelServing,
ModelServer, and ModelRoute resources.

Two migration modes are supported:
  1. Offline manifest conversion (-f/--file):
     Converts one or more ModelBooster YAML manifests into standalone
     ModelServing, ModelServer, and ModelRoute manifests without ModelBooster
     ownerReferences or controller labels.

  2. Live cluster detachment (NAME):
     Safely removes ModelBooster ownerReferences and controller ownership labels
     from the generated ModelServing, ModelServer, and ModelRoute resources
     without modifying workload specs or restarting inference pods.

Examples:
  # Convert a local ModelBooster YAML file to standalone manifests
  kthena migrate model-booster -f examples/model-booster/Qwen2.5-0.5B-Instruct.yaml -o migrated.yaml

  # Preview live detachment of an existing cluster ModelBooster
  kthena migrate model-booster my-model -n default --dry-run

  # Detach child resources in place and keep the ModelBooster until verified
  kthena migrate model-booster my-model -n default

  # Detach child resources and delete the ModelBooster with orphan propagation
  kthena migrate model-booster my-model -n default --delete-model-booster

```
kthena migrate model-booster [NAME] [flags]
```

### Options

```
      --delete-model-booster   Delete the ModelBooster with orphan propagation after detaching all child resources
      --dry-run                Preview live detachment actions without modifying cluster resources
  -f, --file string            Path to a ModelBooster YAML file to convert offline (use '-' for stdin)
  -h, --help                   help for model-booster
  -n, --namespace string       Kubernetes namespace for live migration (default: current context namespace)
  -o, --output string          Output file path for offline conversion (defaults to stdout)
```

### SEE ALSO

* [kthena migrate](kthena_migrate.md)	 - Migrate deprecated Kthena resources

