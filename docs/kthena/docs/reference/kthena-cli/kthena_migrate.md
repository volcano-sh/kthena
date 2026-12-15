---
title: Kthena CLI
---
## kthena migrate

Migrate deprecated Kthena resources

### Synopsis

Migrate deprecated Kthena resources to their supported replacements.

Use "kthena migrate model-booster" to convert ModelBooster YAML manifests into
standalone ModelServing, ModelServer, and ModelRoute manifests, or to detach
live cluster child resources from a running ModelBooster without restarting pods.

### Options

```
  -h, --help   help for migrate
```

### SEE ALSO

* [kthena](kthena.md)	 - Kthena CLI for managing AI inference workloads
* [kthena migrate model-booster](kthena_migrate_model-booster.md)	 - Migrate a ModelBooster to ModelServing, ModelServer, and ModelRoute

