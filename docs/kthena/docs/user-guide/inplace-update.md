# In-place Update

By default, a ModelServing rolling update deletes and recreates each outdated `ServingGroup` or Role. For LLM inference this means rescheduling, reloading model weights, and warming caches again.

When an update only changes container images, for example a new vLLM or SGLang version, Kthena can update the Pods in place instead. The controller patches the images on the existing Pods, and kubelet restarts only the changed containers. Pods keep their name, UID, node, IP address, and volumes.

## Enable In-place Update

Set `spec.rolloutStrategy.updateMethod` to `InPlace`:

```yaml
spec:
  rolloutStrategy:
    type: ServingGroupRollingUpdate   # or RoleRollingUpdate
    updateMethod: InPlace             # default: Recreate
    progressDeadlineSeconds: 1800     # optional, default 1800, minimum 60
    rollingUpdateConfiguration:
      maxUnavailable: 1               # must resolve to at least 1
```

The rollout still respects `maxUnavailable` and `partition`. With `RoleRollingUpdate`, configure them on each Role, and only Roles whose template changed are updated.

Pods must use `restartPolicy: Always` (the default), and containers must not set their own `restartPolicy` or `restartPolicyRules`. Otherwise kubelet would not restart the container after the image changes.

The cluster must report Pod generation tracking: Kubernetes 1.34 or later, where the `PodObservedGenerationTracking` feature gate is enabled by default (it is generally available since 1.35). Kthena relies on `status.observedGeneration` to tell that kubelet acted on the new images. On older clusters, units are recreated instead (see [Fallback to Recreate](#fallback-to-recreate)); in-place updates that an earlier Kthena release started there still finish after an upgrade.

## How It Works

Pods that move to the new revision together form an *update unit*: a whole `ServingGroup` with `ServingGroupRollingUpdate`, or one Role instance (entry Pod plus workers) with `RoleRollingUpdate`. The rollout selects outdated units within `maxUnavailable` and `partition`, and each selected unit goes through these steps:

1. **Check.** If anything other than regular-container images changed, or `recoveryPolicy` restarts a changed Pod together with other Pods, the unit is recreated instead (see [Fallback to Recreate](#fallback-to-recreate)).
2. **Patch.** Kthena patches the images on every Pod of the unit and records progress in the `modelserving.volcano.sh/inplace-update-state` Pod annotation. The API server increments the Pod's `metadata.generation`. The unit now uses one slot of `maxUnavailable`.
3. **Restart.** Kubelet reports the new generation in `status.observedGeneration` and restarts each changed container with the new image. This one restart is expected and does not trigger `recoveryPolicy`.
4. **Complete.** Once every Pod in the unit reports the new generation, runs the new image in a new container, and is Ready, Kthena switches the `modelserving.volcano.sh/revision` label of all its Pods at once, and the rollout moves on to the next unit.

```mermaid
stateDiagram-v2
    direction LR
    [*] --> Patched: selected, only images changed
    [*] --> Recreated: selected, cannot update in place
    Patched --> Completed: all Pods Ready on the new images
    Patched --> Recovered: progressDeadlineSeconds passed
    Patched --> Recreated: spec changed before all Pods finished
    Completed --> [*]
    Recovered --> [*]: as recoveryPolicy says
    Recreated --> [*]
```

A unit never finishes with mixed revisions. The update state lives on the Pods, so a restarted controller resumes unfinished updates.

## Recovery Policy and Multi-Pod Roles

A multi-node inference engine spans the entry Pod and the workers of a Role instance, and usually cannot survive one of them restarting on its own: the distributed group has to be formed again. `recoveryPolicy` expresses this. With `RoleRecreate`, a container restart recreates its whole Role instance; with `ServingGroupRecreate`, its whole `ServingGroup`.

An in-place update restarts the changed containers of each Pod separately, which would leave such a group broken. Kthena therefore updates a Pod in place only when `recoveryPolicy` lets it restart on its own:

| `recoveryPolicy` | Updated in place | Recreated instead |
|---|---|---|
| `RoleRecreate` (default) | Roles without workers | Roles with workers (`workerReplicas` greater than 0) |
| `ServingGroupRecreate` | `ServingGroups` of a single Pod | `ServingGroups` of more than one Pod |
| `None` | All Pods | None |

How the other Pods are recreated depends on the update unit:

- When every outdated unit is recreated because `recoveryPolicy` restarts its changed Pods together, `InPlace` provisions `maxSurge` just like `Recreate`, and an `InPlaceUpdateFallback` event names the policy. Under `RoleRollingUpdate` this is decided per Role, so Roles without workers are still updated in place.
- Under `ServingGroupRollingUpdate`, a `ServingGroup` whose update only changes the images of Roles without workers is updated in place without surge, even when other unchanged Roles have workers.

Set `recoveryPolicy: None` to update Roles with workers in place only if your engine recovers on its own when one of its Pods restarts. Kthena then also leaves Pods that do not become Ready on the new image alone (see [Failure Handling](#failure-handling)).

## Example

Deploy [`examples/model-serving/updateMethod/inplace-update.yaml`](https://github.com/volcano-sh/kthena/blob/main/examples/model-serving/updateMethod/inplace-update.yaml). It creates two `ServingGroups`, each with a `prefill` and a `decode` Role of one Pod, and uses `ServingGroupRollingUpdate` with `updateMethod: InPlace`. The Roles have no workers, so the default `recoveryPolicy: RoleRecreate` lets their Pods update in place:

```sh
kubectl apply -f examples/model-serving/updateMethod/inplace-update.yaml
```

After all Pods are Ready, change only the images:

```sh
kubectl patch modelserving sample-inplace --type=json -p '[
  {"op": "replace", "path": "/spec/template/roles/0/entryTemplate/spec/containers/0/image", "value": "nginx:1.27"},
  {"op": "replace", "path": "/spec/template/roles/1/entryTemplate/spec/containers/0/image", "value": "nginx:1.27"}
]'
```

With `maxUnavailable: 1`, the two `ServingGroups` are updated one after the other. When the rollout is done, the Pods have the same names and UIDs as before, run the new image, and show one restart each:

```sh
kubectl get pods -l modelserving.volcano.sh/name=sample-inplace \
  -o custom-columns='NAME:.metadata.name,UID:.metadata.uid,IMAGE:.spec.containers[0].image,RESTARTS:.status.containerStatuses[0].restartCount'
```

For `RoleRollingUpdate`, see [`role-inplace-update.yaml`](https://github.com/volcano-sh/kthena/blob/main/examples/model-serving/updateMethod/role-inplace-update.yaml). Changing only the `prefill` images there leaves the `decode` Pods untouched.

## Fallback to Recreate

`InPlace` never blocks a rollout. When a unit cannot be updated in place, it is recreated as with `Recreate`, and an `InPlaceUpdateFallback` event on the ModelServing explains why. This happens when:

- The change is not image-only. Examples include init container or sidecar images, commands, env, resources, probes, volumes, Pod labels or annotations, `workerReplicas`, `schedulerName`, `spec.plugins`, and added or removed containers.
- A Pod or container restart policy prevents kubelet from restarting the container.
- The Pod does not report `status.observedGeneration`, because the cluster runs Kubernetes 1.33 or earlier, or the `PodObservedGenerationTracking` feature gate is disabled.
- The live Pod differs from its template, for example because a webhook renamed a container or rewrote an image.
- `recoveryPolicy` restarts a changed Pod together with other Pods (see [Recovery Policy and Multi-Pod Roles](#recovery-policy-and-multi-pod-roles)).

Every outdated resource is recreated as with `Recreate`, including `maxSurge`, and with no fallback event, when:

- A plugin in `spec.plugins` does not support in-place updates. `lws-standard-labels` supports them; `headless-service` does not.
- `maxUnavailable` resolves to `0`. Under `RoleRollingUpdate`, this is decided per Role.

:::note
With a single `ServingGroup` and a single Role replica, an in-place update makes the service unavailable until the Pods are Ready on the new image. To avoid that, use `maxUnavailable: 0` and `maxSurge: 1`, which recreates the replica next to a surge replica, or run more than one `ServingGroup`.
:::

## Failure Handling

If a Pod is not Ready on the new image within `progressDeadlineSeconds` of its patch, Kthena emits a `Warning` event `InPlaceUpdateTimeout` and handles the Pod according to `recoveryPolicy`:

| `recoveryPolicy` | Result |
|---|---|
| `RoleRecreate` (default) | The Role instance is recreated after `restartGracePeriodSeconds`. |
| `ServingGroupRecreate` | The whole `ServingGroup` is recreated after `restartGracePeriodSeconds`. |
| `None`, or `restartGracePeriodSeconds: -1` | Pods are left alone; the update completes once they become Ready on the new image. |

Set the deadline longer than the time your engine needs to pull the image, load the model, and pass its readiness probe.

A crash beyond the expected restart, such as a crash loop on the new image, is handled by `recoveryPolicy` like any other failed Pod, without waiting for the deadline.

## Changing the Spec During an Update

The latest spec always wins. An update that has started is never redirected to other images, because the restarts it expects could no longer be verified. A unit that is being updated in place when you change the spec again is handled like this:

| You change | What happens to the unit |
|---|---|
| Its template (a new image, a revert, or any other change) before every Pod of the unit finished | The unit is recreated right away, and an `InPlaceUpdateFallback` event says so. The unit is already unavailable, so this uses no further `maxUnavailable`. |
| Its template after every Pod of the unit finished | The unit completes on the revision it was updated to. The rollout then updates it again like any other outdated unit, in place when only images differ. |
| `updateMethod` to `Recreate` | The rollout recreates the unit when it selects it. |

A unit the rollout does not select yet, for example one protected by `partition`, keeps the revision it completed on until the rollout updates it, just like a recreated unit keeps the revision it was created with.

## Observability

- **Events** on the ModelServing (`kubectl describe modelserving <name>`): `InPlaceUpdateStarted`, `InPlaceUpdateCompleted`, `InPlaceUpdateFallback`, and `InPlaceUpdateTimeout`.
- **Pod annotation** `modelserving.volcano.sh/inplace-update-state`: it has no `"done": true` while the Pod is being updated. Do not edit it by hand.
- **Pod label** `modelserving.volcano.sh/revision`: it switches to the new revision only after the whole unit is complete.

## Related Documentation

- [Multi-node Inference: Rolling Update](./multi-node-inference.md#rolling-update)
- [ModelServing Plugin Framework](./modelserving-plugin-framework.md#interaction-with-in-place-image-updates)
- [Workload CRD reference](../reference/crd/workload.serving.volcano.sh.md)
