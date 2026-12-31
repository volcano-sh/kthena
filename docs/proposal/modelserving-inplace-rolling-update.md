---
title: ModelServing In-Place Rolling Update
authors:
  - "@kube-gopher"
reviewers:
  - TBD
approvers:
  - TBD

creation-date: 2026-08-14
---

## ModelServing In-Place Rolling Update

### Summary

This proposal adds an in-place update method to `ModelServing` rollouts. When an update only changes regular-container images, Kthena patches `spec.containers[*].image` on the existing Pods instead of deleting and recreating them. Kubelet restarts only the changed containers. Pod names, UIDs, IPs, node assignments, Pod-scoped volumes, Services, and PodGroups are preserved.

The update method is a new field, `rolloutStrategy.updateMethod`, that is independent of the rollout granularity in `rolloutStrategy.type`. Under `ServingGroupRollingUpdate` the unit of update is a ServingGroup; under `RoleRollingUpdate` it is a single Role instance.

`InPlace` means "in place when possible". The controller decides per unit: a unit whose change is image-only is patched, and any other unit is recreated exactly as under `Recreate`, with an `InPlaceUpdateFallback` event that explains why.

All in-progress state lives in one annotation on the Pods being updated. The Pods keep their source revision labels until the whole unit is Ready on the new images, so the rest of the controller keeps seeing the unit as outdated until then. Every step is level-triggered and derived from observed Pod state, so a restarted controller resumes by running the same reconciliation. `ModelServing.status` gains no new fields.

### Motivation

`ServingGroupRollingUpdate` and `RoleRollingUpdate` replace outdated resources. Replacement is necessary for immutable Pod changes, but it is unnecessarily expensive when only a container image changes. Recreating a ServingGroup or Role can lose:

- Pod identity, IP, and node placement;
- accelerator and topology assignments;
- Pod-scoped data such as downloaded models or caches in `emptyDir`;
- existing Services and PodGroups; and
- scheduling and gang-admission work already completed for the workload.

Large inference workloads are particularly sensitive to rescheduling, image distribution, model initialization, and cache warm-up. An in-place update still restarts the affected process and does not preserve process memory, but it avoids repeating unrelated scheduling and data-preparation work.

Directly patching images is not enough:

- The controller treated any container with `restartCount > 0` as an error Pod and applied the recovery policy, so the expected restart would recreate the Role or ServingGroup.
- The in-memory datastore derives a unit's revision from Pod labels, so a unit must not look updated before all its Pods run the new image.
- A change that is not image-only, or a Pod that drifted from its template, cannot be applied by an image patch.

The in-place method therefore needs a per-unit eligibility check, restart attribution, a resumable per-Pod protocol, and completion tracking.

#### Goals

- Add an opt-in update method that patches images when only images change, and preserves Pod identity and placement.
- Support it at both existing granularities: ServingGroup and Role.
- Reuse the existing rolling-update flow: the same `maxUnavailable` budget, `partition`, ordering, and candidate selection as `Recreate`.
- Recreate a unit as under `Recreate` when it cannot be updated in place, and report why.
- Keep all in-progress state on the Pods, so that every step is idempotent and resumable after a controller restart.
- Tell the restart caused by the image change apart from restarts for other reasons.
- Detect an update that does not finish with a progress deadline, as Deployment does.
- Let the spec change again during an unfinished update, and always converge to the latest spec.

#### Non-Goals

- Refreshing an unchanged mutable image tag.
- Updating init-container images or non-image Pod fields, including in-place resource resize.
- Surging while units are updated in place. A Pod that is updated in place is not a new Pod, so there is nothing to surge.
- Automatically rolling back a failed update.
- Withdrawing traffic from a unit before its containers restart. This is planned through the Kthena Router; see [Future work](#future-work).
- Installing OpenKruise controllers, CRDs, webhooks, or node components.

### Proposal

Users select the update method with `spec.rolloutStrategy.updateMethod`. The granularity stays in `spec.rolloutStrategy.type`.

```yaml
apiVersion: workload.serving.volcano.sh/v1alpha1
kind: ModelServing
metadata:
  name: llama
spec:
  replicas: 4
  rolloutStrategy:
    type: ServingGroupRollingUpdate
    updateMethod: InPlace
    progressDeadlineSeconds: 1800
    rollingUpdateConfiguration:
      maxUnavailable: 1
  template:
    roles:
      - name: server
        replicas: 1
        workerReplicas: 2
        entryTemplate:
          spec:
            containers:
              - name: inference
                image: example.com/inference:v2
```

A single-ServingGroup deployment with several Role replicas uses Role granularity, so only one Role instance is out of service at a time:

```yaml
spec:
  replicas: 1
  rolloutStrategy:
    type: RoleRollingUpdate
    updateMethod: InPlace
  template:
    roles:
      - name: decode
        replicas: 4
        maxUnavailable: 1
        # ...
```

Omitting `updateMethod`, or setting it to `Recreate`, keeps the existing replacement behavior of either `type`. Existing manifests do not change.

| `type`                      | `updateMethod`        | Behavior                                                              |
| --------------------------- | --------------------- | --------------------------------------------------------------------- |
| `ServingGroupRollingUpdate` | omitted or `Recreate` | Replace outdated ServingGroups (existing)                             |
| `ServingGroupRollingUpdate` | `InPlace`             | Patch images per ServingGroup, or recreate a ServingGroup that cannot |
| `RoleRollingUpdate`         | omitted or `Recreate` | Replace outdated Role instances (existing)                            |
| `RoleRollingUpdate`         | `InPlace`             | Patch images per Role instance, or recreate an instance that cannot   |

#### Architecture at a glance

```mermaid
flowchart LR
  User["ModelServing spec<br/>updateMethod: InPlace"] --> Rollout

  subgraph CP["ModelServing controller"]
    Complete["Continue and complete<br/>unfinished units"]
    Rollout["Existing rolling-update flow<br/>budget, partition, ordering"]
    Decide["Per-unit decision<br/>source vs target revision"]
    Start["Patch images + state"]
    Recreate["Recreate the unit"]
    Complete --> Rollout
    Rollout -->|selected unit| Decide
    Decide -->|image-only| Start
    Decide -->|anything else| Recreate
  end

  Revisions["ControllerRevisions<br/>source and target templates"] --> Decide

  subgraph Unit["Update unit: ServingGroup or Role instance"]
    Pods["Entry and worker Pods<br/>inplace-update-state annotation"]
    Kubelet["Kubelet"]
  end

  Start -->|"one preconditioned patch per Pod"| Pods
  Complete -->|"flip revision labels<br/>once the unit is Ready"| Pods
  Pods -->|"state, labels,<br/>container status"| Complete
  Pods -->|image changed| Kubelet
  Kubelet -->|restart, status| Pods
```

| Component | Responsibility |
| --------- | -------------- |
| ModelServing controller | Completes or continues unfinished units, selects new units with the existing rolling-update flow, and decides per unit between an in-place update and a recreate |
| ControllerRevisions | Hold the source and target templates that the per-unit eligibility check compares |
| Pod annotation | The only in-progress state: the per-Pod update state |
| Pod labels | Keep the source revision and Role template hash until the whole unit completes |
| Kubelet | Restarts only the containers whose image changed, and reports the running container, image, and restart counts |

#### Update units

| `type`                      | Unit of update                                                   | Budget and partition                                                     |
| --------------------------- | ---------------------------------------------------------------- | ------------------------------------------------------------------------ |
| `ServingGroupRollingUpdate` | One ServingGroup: every entry and worker Pod in it               | `rolloutStrategy.rollingUpdateConfiguration`, counted in ServingGroups   |
| `RoleRollingUpdate`         | One Role instance (one `role-id`): its entry Pod and its workers | The Role's own `maxUnavailable` and `partition`, counted in Role instances |

The unit is the smallest set of Pods that must move together:

- Inside a Role instance, the entry and worker processes form one distributed engine. They must run the same image, and their restarts are coupled. A Role instance is therefore never split.
- Across Role instances there is no such coupling at the process level. Updating one Role instance while others keep serving has the same cross-Role effect as `RoleRollingUpdate` replacement has today.
- Users who need prefill and decode to switch versions together choose `ServingGroupRollingUpdate`.
- Under `RoleRollingUpdate`, only Roles whose template changed are updated. Pods of other Roles are not patched and get no update state.

#### User Stories

##### Story 1: Patch-release engine upgrade on a multi-node deployment

An operator runs a large model with one entry Pod and several worker Pods per ServingGroup. The weights are downloaded into an `emptyDir` by an init container, and gang scheduling took minutes to place the group. A patch release of the inference engine only changes the image. With `ServingGroupRollingUpdate` and `updateMethod: InPlace`, each group's entry and worker containers restart with the new image on the same nodes, the downloaded weights are reused, and the group counts as updated once every Pod is Ready on the new image.

##### Story 2: Single ServingGroup with replicated Roles

A deployment has one ServingGroup with a `prefill` Role (2 replicas) and a `decode` Role (4 replicas). With `RoleRollingUpdate` and `updateMethod: InPlace`, Kthena updates Role instances within each Role's `maxUnavailable`. The service keeps serving throughout the update.

##### Story 3: A change that is not image-only

The operator changes an image and an environment variable together. The controller recreates each unit as under `Recreate`, within the same `maxUnavailable` budget, and emits one `InPlaceUpdateFallback` event per unit that names the reason. No request is rejected.

#### Notes/Constraints/Caveats

- A unit counts as unavailable from the moment it is patched until it completes. If a unit is the only one serving, for example `replicas: 1` under `ServingGroupRollingUpdate`, the service is unavailable until it is Ready on the new image. To avoid this, set `maxUnavailable: 0` and `maxSurge: 1`, which makes the whole ModelServing fall back to `Recreate` with surge.
- Traffic is not withdrawn before the containers restart. Requests in flight on a restarting container fail, and kubelet removes the Pod from Service endpoints only once it reports NotReady.
- `RoleRollingUpdate` acts on all ServingGroups at the same time, as it does today.
- Init-container images and unchanged mutable tags are not updated. An omitted `imagePullPolicy` is not re-resolved: a Pod keeps its admitted pull policy after its image tag changes.
- Unchanged containers keep their container IDs, but applications must tolerate independent restarts of their peers.
- Stable Pod identity does not preserve process memory. Router state keyed by Pod, such as the KV-cache-aware plugin's block index, may still describe the pre-restart cache.
- After an in-place update, container restart counts stay above zero. The controller compares against a recorded allowance instead of `restartCount > 0`; see [Restart attribution](#restart-attribution).
- The Pod's `modelserving.volcano.sh/revision` label switches to the new revision only after the whole unit is complete. Tools that read the label see the old revision while the new image is already running.

#### Risks and Mitigations

| Risk | Mitigation |
| ---- | ---------- |
| A crash between steps leaves the Pods of one unit in different states | Every step is idempotent and derived from the Pods' own state, and a half-patched unit is resumed outside the budget; see [Controller restart and crash points](#controller-restart-and-crash-points) |
| A unit looks updated before all its Pods run the new image | Pods keep the source revision and Role template hash labels until every Pod of the unit is verified, so the datastore needs no special handling |
| A change cannot be applied by an image patch | The unit is recreated as under `Recreate`, within the same budget, and an event reports why |
| A Pod's live image differs from both the source and the target template, for example after a webhook rewrote it | The patch never overwrites it: the unit is recreated as drift |
| A bad target image crash-loops or never becomes ready | A restart beyond the expected one follows the `RecoveryPolicy` at once. A unit that is not Ready on the target image within `progressDeadlineSeconds` has its unfinished Pods follow the `RecoveryPolicy`. A unit never takes more than its one budget slot |
| The ControllerRevision of a unit's source or unfinished target is deleted by history cleanup | Cleanup keeps every revision referenced by a Pod's revision label or by an unfinished update state. If history still cannot be read, the unit waits and is retried; it is never recreated or completed on a guess |
| Concurrent writers, or a stale informer cache, change a Pod between the decision and the patch | Every patch is pinned to the observed Pod UID and resource version, and a conflict is retried from fresh state |
| Events on the ModelServing are rate-limited by the client to 25 per object and type | Only `InPlaceUpdateStarted`, `InPlaceUpdateCompleted`, `InPlaceUpdateFallback`, and the `InPlaceUpdateTimeout` Warning are emitted; per-Pod patches are only logged |
| Controller downgrade during or after an in-place update | See [Version skew](#version-skew) |

### Design Details

#### API

```go
type RolloutStrategy struct {
    Type RolloutStrategyType `json:"type"`

    // UpdateMethod selects how outdated ServingGroups or Roles are moved to the desired revision.
    // Supported values are Recreate (default) and InPlace.
    //
    // InPlace patches container images on existing Pods when only regular-container images change.
    // Otherwise the ServingGroup, or the Role instance under RoleRollingUpdate, is recreated, and an InPlaceUpdateFallback event reports why.
    //
    // +kubebuilder:default=Recreate
    // +kubebuilder:validation:Enum={Recreate,InPlace}
    // +optional
    UpdateMethod UpdateMethod `json:"updateMethod,omitempty"`

    // ProgressDeadlineSeconds is the maximum time for a ServingGroup or Role instance updated in place to become ready on the target image.
    // After it passes, unfinished Pods are handled according to RecoveryPolicy.
    // It only applies to in-place updates, and defaults to 1800 seconds.
    // +kubebuilder:validation:Minimum=60
    // +optional
    ProgressDeadlineSeconds *int32 `json:"progressDeadlineSeconds,omitempty"`

    RollingUpdateConfiguration *RollingUpdateConfiguration `json:"rollingUpdateConfiguration,omitempty"`
    // ...
}

// UpdateMethod defines how outdated Pods are moved to the desired revision.
type UpdateMethod string

const (
    // RecreateUpdateMethod deletes outdated Pods and creates new ones.
    RecreateUpdateMethod UpdateMethod = "Recreate"

    // InPlaceUpdateMethod patches container images on existing Pods when possible, and recreates them otherwise.
    InPlaceUpdateMethod UpdateMethod = "InPlace"
)
```

`updateMethod` has the CRD default `Recreate`, which applies only to objects that set `rolloutStrategy`; the controller treats an empty value as `Recreate` as well (`inplace.UpdateMethodOf`). `progressDeadlineSeconds` has no CRD default; the controller applies the 1800-second default at runtime, which is longer than Deployment's 600 seconds because loading a large model routinely takes several minutes. No status fields are added.

#### When in-place updates are used

In-place updates are used for a ModelServing only when all of these hold (`updatesInPlace`):

- `updateMethod` is `InPlace`;
- the plugin chain can be built, and every configured plugin supports in-place updates (see [Plugin semantics](#plugin-semantics)); and
- under `ServingGroupRollingUpdate`, `maxUnavailable` resolves to at least 1, because an in-place update takes its unit out of service.

Under `RoleRollingUpdate`, a Role whose configured `maxUnavailable` resolves to 0 is recreated in the same way, while other Roles are still updated in place.

When any of these does not hold, the ModelServing (or Role) behaves exactly as under `Recreate`, including `maxSurge`. This fallback is only logged, without an event, because it is a property of the configuration and not of one unit.

While in-place updates are used, `maxSurge` is not applied: no surge ServingGroups or Role instances are created for the rollout, and none are kept when scaling down.

#### Eligibility

The rolling-update flow calls `updateServingGroup` or `updateRole` for each unit it selects, instead of deleting the unit. `decideInPlace` checks every Pod of the unit and returns one of three decisions: update in place, wait, or recreate.

The revision comparison uses the unit's actual source revision, which is the revision label of its Pods, and the target revision, which is the ModelServing's current revision:

- **ServingGroup units.** `inplace.OnlyImagesChanged` copies the target's regular-container images into the source ModelServing by Role and container name, and compares the result with the target using the canonical revision data (`utils.BuildRevisionData`). The comparison covers exactly the fields that define a revision's Pods: the Roles' entry and worker templates, `workerReplicas`, `spec.schedulerName`, and plugins, after the same normalization the revision hash uses. Scaling and rollout fields, `gangPolicy`, and `networkTopology` are not part of the revision data, so they never block an in-place update.
- **Role instance units.** `inplace.OnlyRoleImagesChanged` makes the same copy and compares the effective revision inputs of that one Role (`utils.EqualRoleRevisions`), including the scheduler and the plugins that apply to it.

Copying images by container name means that any other difference, such as a renamed or added container, a changed argument, an init-container image, or a Pod template label, still makes the comparison fail. Source revisions and verdicts are memoized per reconciliation (`inPlaceRound`), keyed by source revision and, in Role mode, by Role name, because all units of a rollout share them.

For each Pod, in order:

1. A terminating Pod makes the unit **wait** for the next reconciliation.
2. The Pod must have `restartPolicy: Always`, and no regular container may set its own `restartPolicy` or `restartPolicyRules`, because kubelet restarts a container on a new image only then.
3. A Pod already labelled with the target revision needs no further checks.
4. The Pod must have every container of the target template (`inplace.MissingContainers`), for example none was renamed at admission.
5. The revision comparison above must report an image-only change.
6. No container may drift (`inplace.ImagesToPatch`). A container is patched when its live image is the source template's image, or the image a previous in-place patch of the unfinished update wrote. A container whose live image matches neither is left alone when the template does not change it, and is drift otherwise, because overwriting it would be a guess. A container that already shows the target image without an in-place patch is also drift: the runtime may still run the old image, and nothing would verify the switch.

A unit with no Pods, or a failed check at steps 2, 4, 5, or 6, is **recreated**, and an `InPlaceUpdateFallback` event names the unit and the reason:

| Cause | Example reason in the event |
| ----- | --------------------------- |
| The change is not image-only | `changes other than container images` |
| The restart behavior prevents kubelet from restarting a container | `pod <pod> restartPolicy is not Always`, `container <c> of pod <pod> has restartPolicyRules` |
| The live Pod lacks a container of the target template | `pod <pod> has no container [<c>] of the target template` |
| A live image matches neither the source nor the target template | `pod <pod> runs images of containers [<c>] that match neither the old nor the new template` |
| The unit has no Pods | `no pods found` |

A failure to read a source revision is not a fallback. The unit waits and the reconciliation is retried, because unknown history must not authorize a recreate, nor adopt the current spec as a guess for the source template.

#### Revisions

Before the first Pod of a rollout is patched, the controller makes sure the target revision's ControllerRevision exists (`ensureTargetRevision`) and that its stored template equals the desired spec, so a later step never depends on the mutable spec. The revision name excludes Role replicas and rolling-update settings, so an existing ControllerRevision of the same name already holds the same Pod templates and is reused instead of being rewritten.

A unit's source template is read from the ControllerRevision named by its Pods' revision label, through the per-reconciliation revision history cache.

History cleanup keeps every ControllerRevision that is referenced by the revision label of a Pod the ModelServing controls, or by the target of an unfinished in-place update on such a Pod. It lists the Pods from the API server, not the informer cache, so a cache gap cannot drop a revision that is still in use.

#### Pod state

Each Pod being updated carries one controller-owned annotation:

```text
modelserving.volcano.sh/inplace-update-state
```

Its value is JSON:

```json
{
  "revision": "<target revision>",
  "startedAt": "<RFC3339>",
  "patched": {
    "<changed container name>": {
      "image": "<target image>",
      "prevContainerID": "<container ID before the patch>",
      "prevImageID": "<image ID before the patch>"
    }
  },
  "expected": {
    "<container name>": 1
  },
  "done": false
}
```

- `revision` is the revision the Pod is being updated to. `startedAt` is the time of the latest patch and is used for the progress deadline.
- `patched` identifies, for each container whose image the unfinished update changed, the target image and the container instance that was running before the patch. `prevContainerID` and `prevImageID` are empty when the container had never started.
- `expected` is the number of restarts of each container that in-place updates account for. It accumulates over successive updates; any restart above it is unexpected. See [Restart attribution](#restart-attribution).
- A Pod has an **unfinished update** while it has a state without `done: true`. A unit is **in update** while any of its Pods has one.
- On completion, `done` is set, `patched` is cleared, and `expected` is kept as the restart allowance of the Pod.
- The state is the only annotation this feature writes. A malformed annotation is treated as absent, so it can never exempt a restart from recovery.

#### Update flow

```mermaid
sequenceDiagram
  participant C as Controller
  participant P as Unit Pods
  participant K as Kubelet

  C->>C: Decide for the unit and check every Pod
  C->>P: Patch changed images + state, one preconditioned patch per Pod
  C->>C: Mark the Pods unavailable in the store
  P->>K: Image fields changed
  K-->>P: Restart the changed containers on the new image
  C->>C: Wait until every Pod of the unit is verified
  C->>P: Flip revision and Role template hash labels, set done
  C->>C: Record the unit's new revision in the store
```

1. **Start.** After every Pod of the unit passes the checks under [Eligibility](#eligibility), each Pod that is not yet at the target revision gets one strategic merge patch (`inplace.Start`) that:
   - is pinned to the observed Pod with `metadata.uid` and `metadata.resourceVersion`, so a concurrent change conflicts;
   - replaces only the container images selected by `inplace.ImagesToPatch`; and
   - writes the update state, with the previous container and image IDs of each changed container and its restart allowance raised by one.

   Because the images and the state change in one request, each Pod is either fully patched or untouched. A Pod whose images do not change still gets a state, so the whole unit completes together. `Start` is a no-op for a Pod that already has an unfinished update to the same revision. Each Pod is marked unavailable in the in-memory store right after its patch, so the rollout budget accounts for the unit before kubelet has restarted anything. One `InPlaceUpdateStarted` event is emitted per unit.
2. **Verify.** A Pod with an unfinished update is on target (`State.OnTarget`) when it is `Running` and `PodReady`, which also covers readiness gates, and every patched container:
   - is still requested with the target image by the live Pod spec;
   - runs a new container instance, whose container ID differs from the one before the patch; and
   - runs the target image, which means its reported image matches under OCI normalization, or its image ID differs from the one before the patch, which covers runtimes that report a digest instead of the name.

   Comparing container instances, not restart counts, rejects the stale Ready condition kept until kubelet notices the patch and a crash of the old container, and also covers a container that never started before. A Pod is finished (`State.Completed`) when it is on target and has no unexpected restart. When recovery is disabled, being on target is enough, because a crash is never recovered and must not keep the update from finishing.
3. **Complete.** A unit completes only when:
   - every Pod with an unfinished update is finished, and every other Pod already carries the target revision; and
   - every member of the unit is observed and not terminating: the entry and all workers of each Role instance, and under `ServingGroupRollingUpdate` every Role instance of the group (`inPlaceMembersPresent`). A successful create may not yet be in the informer, and completing only the visible Pods would strand a late one on the old revision.

   Each Pod then gets one patch (`inplace.Complete`), pinned to its UID and resource version, that sets the revision and Role template hash labels to the target and marks the state done. The unit's revision is recorded in the store, an `InPlaceUpdateCompleted` event is emitted, and the ModelServing is requeued so the next unit can start.

A unit therefore never finishes with mixed revisions.

#### Reconciliation

Every rolling-update reconciliation first runs `completeInPlaceUpdates` over every ServingGroup that is not being deleted, and only then selects new units. This runs whatever the current update method is, so a unit left unfinished after a switch to `Recreate` still completes or reaches its deadline. Each unit is handled by `reconcileInPlaceUnit`:

| Observed unit | Action |
| ------------- | ------ |
| No unfinished update | Nothing, unless every Pod already carries the target revision and some Pod completed to it, in which case the store is repaired; see [crash points](#controller-restart-and-crash-points) |
| A member is terminating | Wait |
| A member's revision history cannot be read | Pause only this unit and retry; other units continue |
| The spec reverted to the revision the Pods are labelled with, or under `RoleRollingUpdate` the Role reverted to its source template | Recreate the unit; see [Retarget and rollback](#retarget-and-rollback) |
| Some Pods are patched and some are still outdated | Resume the start, outside the budget and `partition`, and enforce the deadline |
| The target moved on since the Pods were patched | Do not complete; enforce the deadline while the rollout re-patches the unit |
| Patched Pods are not all finished, or not every member is observed | Enforce the deadline |
| Every member is finished and observed | Complete the unit |

In-place updates otherwise reuse the existing rolling-update flow. Traversal, partition, the `maxUnavailable` budget, the ordering (unavailable outdated units first, then the highest ordinals), and candidate selection are the same as under `Recreate`. The update method only changes what happens to each selected unit.

- **Units in update count as unavailable.** Their Pods are marked unavailable in the store at patch time, and Pod events of a Pod mid-update keep them so. Because their labels still show the source revision, the rollout keeps treating them as unavailable outdated units and selects them first. For a unit that is already patched for the target, the selection only keeps its Pods accounted as unavailable and makes no API call. A unit therefore holds one budget slot from its patch until its completion.
- **Partition.** `partition` prevents starting an update on protected units, as under `Recreate`. A unit that is already half patched is resumed even when it is protected, so it never stays half updated.
- **Coordinated Role rollouts.** With `rolloutStrategy.roleCoordination` (see [Coordinated Role rolling updates](./coordinated-role-rolling-update.md)), the availability observation and the rollout policy are resolved again after completion, because completion flips labels and can release budget. A Role instance with an unfinished update to the target, even a partially patched one, counts as having used its target start, because its labels alone still show the source revision.

#### Progress deadline

A unit whose update does not finish within `progressDeadlineSeconds` of the earliest `startedAt` of its unfinished Pods times out. The controller requeues the ModelServing for the moment the deadline passes, because no Pod event may arrive before then. On timeout, an `InPlaceUpdateTimeout` Warning event names the ServingGroup, the deadline, and the recovery policy, and the unfinished Pods follow the `RecoveryPolicy` (`handleInPlaceTimeout`):

| `RecoveryPolicy` | Result |
| ---------------- | ------ |
| `RoleRecreate` (default) or `ServingGroupRecreate` | Patched Pods that are not finished go through the regular error-Pod path: after `restartGracePeriodSeconds`, a Pod that is still not Ready, or still mid-update, is deleted, and the Role instance or ServingGroup is recreated. Pods of the unit that were never patched are deleted directly, with a UID precondition, because they are healthy and the error-Pod path would keep them. Finished Pods are left alone |
| `None`, or `restartGracePeriodSeconds: -1` | No Pod is deleted. The update completes once the Pods are on the target image, and a half-patched unit keeps being resumed |

#### Controller restart and crash points

Every action is idempotent, and every precondition is observable on the Pods. A restarted controller rebuilds its datastore from the informers, sees units in update at their source revision because their labels were not flipped yet, and runs the same reconciliation.

| Crash after | Restarted controller observes | Result |
| ----------- | ----------------------------- | ------ |
| Patching k of N Pods | k Pods with an unfinished state, all N Pods at the source revision label | The unit is resumed outside the budget, and the remaining Pods are patched. Already patched Pods are not patched again |
| A patch that the API server applied but the controller did not see acknowledged | An unfinished state for the target revision | `Start` is a no-op for that Pod |
| Completing k of N Pods | k Pods with target labels and `done`, N−k finished Pods with source labels | Both labels are accepted as members of the unit, and the remaining Pods are completed |
| Completing all Pods, before the store was updated | All Pods at the target revision, some with `done` for it, none unfinished | The store is repaired (`repairInPlaceRevision`) |
| Switching to `Recreate` mid-update | Pods with an unfinished state under `Recreate` | See [Switching back to Recreate](#switching-back-to-recreate) |

A conflict on any preconditioned patch fails the reconciliation, which is retried from fresh state; a Pod is never patched from a stale decision. Pods owned by another incarnation of the ModelServing, with a different UID, are never patched.

#### Restart attribution

The controller does not classify a restart from `restartCount > 0` alone, because counts are cumulative and a completed in-place update leaves them above zero. `State.UnexpectedRestart` compares each container against its allowance in `expected`, which is zero for a Pod without state, so any restart of a Pod that was never updated in place is unexpected.

- When a container is patched, its allowance is raised to its current restart count if that is higher, so restarts before the patch stay behind the allowance, and then raised by one for the update restart.
- On completion, the allowance of each patched container is lowered to its actual restart count, so an allowance the update did not use, such as for a container that had never started, cannot hide a later crash.

A Running or Pending Pod has an unexpected restart when:

- a regular container's restart count is above its allowance;
- a patched container used up its allowance but runs a new instance that does not run the target image, which means the old container crashed instead of being replaced; or
- an init container restarted while the Pod is Running and did not exit cleanly.

Pod update events are handled in this order:

| Pod | Handling |
| --- | -------- |
| Unfinished update, and failed or with an unexpected restart | Error Pod: follows the `RecoveryPolicy` |
| Unfinished update, not yet finished | Kept unavailable in the store and never recovered for it; the ModelServing is requeued |
| Running and Ready | Ready Pod; with an unfinished update, the ModelServing is requeued so the unit can complete |
| Failed, or with an unexpected restart | Error Pod: follows the `RecoveryPolicy`, as before |

- After the recovery grace period, a Pod that is still mid-update counts as not recovered and is deleted.
- Pod deletion, eviction, and `PodFailed` follow the `RecoveryPolicy` in all cases.
- Other readiness consumers treat a Pod mid-update as not Ready: the Role completeness check used by revision history, and the check in auxiliary cleanup that surviving capacity fills an orphaned slot.
- The autoscaler's metric collector uses the same classification, so an expected restart does not mark a Pod as failed.

```mermaid
flowchart TD
  Observe["Pod update event"] --> Loss{"PodFailed, or a restart<br/>above the allowance?"}
  Loss -->|yes| Recovery["Apply RecoveryPolicy"]
  Loss -->|no| Window{"Unfinished update<br/>not yet finished?"}
  Window -->|yes| Unavailable["Keep unavailable, requeue"]
  Window -->|no| Ready{"Running and Ready?"}
  Ready -->|yes| Complete["Ready Pod;<br/>requeue to complete the unit"]
  Ready -->|no| Default["Record in the store"]
```

#### Retarget and rollback

The latest spec always wins.

- **The target moves on.** If the target revision changes from B to C while a unit is still updating to B, the unit is never completed towards C on B's images. The rollout selects the unit again and compares its source revision A with C. If A to C is image-only, the Pods are patched again: containers patched for B stay in `patched` and must still be verified, the allowances accumulate, and `startedAt` is renewed. Otherwise the unit is recreated with a fallback event. The deadline keeps running meanwhile, so a unit that the rollout does not select again, for example because `partition` was raised, still ends.
- **Revert to the source.** If the spec reverts to the revision the Pods are labelled with, the rollout would treat the unit as up to date although its images were already patched away. The unit is therefore recreated. Under `RoleRollingUpdate`, the same applies when the Role's template reverts to its source while other Roles changed.
- **Rollback of completed units.** Reverting the image in the spec is an ordinary image-only change, so completed units are updated back in place.

#### Switching back to Recreate

Switching `updateMethod` to `Recreate` needs no extra state. A unit with an unfinished update still carries its source revision labels, so the normal `Recreate` path replaces it within the existing budget, and the state disappears with the Pods. Completion keeps running before the rollout, so a unit that has already finished completes instead. Units whose Pods are all done are left alone.

#### Component Changes

ModelServing controller:

- **Eligibility** (`inplace/eligibility.go`). `UpdateMethodOf`, `OnlyImagesChanged`, and `OnlyRoleImagesChanged`.
- **Pod state** (`inplace/state.go`). `State` and its predicates (`InProgress`, `OnTarget`, `Completed`, `Updating`, `UnexpectedRestart`), `TargetImages`, `ImagesToPatch`, `MissingContainers`, and the two Pod writes, `Start` and `Complete`.
- **Rollout** (`controller/inplace_update.go`). `updateServingGroup` and `updateRole` replace the deletion of a selected unit; `completeInPlaceUpdates` runs at the start of each rolling-update reconciliation; the progress deadline and its recovery.
- **Surge.** `maxSurge` is not applied while in-place updates are used for the ModelServing or Role.
- **Pod events and recovery.** Restart attribution in the Pod update handler, and an unfinished update counts as not recovered after the grace period.
- **Revision history.** Cleanup keeps revisions referenced by unfinished in-place updates; Pods mid-update are not Ready for Role completeness.
- **Coordinated Role rollouts.** A Role instance with an unfinished update to the target holds its target start.
- **Pod creation.** A Pod that already exists after completing an in-place update to the target is accepted as the expected Pod.
- **RBAC.** The controller manager's ClusterRole gains `patch` on `pods`. It does not need `pods/status`.

Autoscaler:

- **Metric collection.** The expected restart of an in-place update does not count as a failed Pod.

#### Status, Events, and Diagnostics

No status fields are added. Existing counters keep their meaning: a ServingGroup with an unfinished in-place update is not counted as updated, because its Pods keep the source revision label until it completes.

| Event | Type | Emitted when |
| ----- | ---- | ------------ |
| `InPlaceUpdateStarted` | Normal | Pods of a unit are patched |
| `InPlaceUpdateCompleted` | Normal | A unit completes its update |
| `InPlaceUpdateFallback` | Normal | A unit is recreated instead, with the reason |
| `InPlaceUpdateTimeout` | Warning | A unit does not finish within `progressDeadlineSeconds`; the event names the recovery policy that is applied |

Each per-Pod patch, and a fallback of the whole ModelServing or a Role, is logged at level 2 instead, to stay within the client's event rate limit. A Pod's progress is visible in its `modelserving.volcano.sh/inplace-update-state` annotation.

#### Plugin semantics

Plugins mutate Pods only at creation (`OnPodCreate`), so an image patch does not run them again. A plugin supports in-place updates when it implements:

```go
// InPlaceUpdatePlugin is implemented by plugins whose Pod mutations stay valid after an in-place image patch.
// Without it, outdated ServingGroups are recreated instead.
type InPlaceUpdatePlugin interface {
    SupportsInPlaceUpdate() bool
}
```

If any configured plugin does not implement it, or returns false (`Chain.PluginWithoutInPlaceUpdate`), the whole ModelServing falls back to `Recreate`. The built-in `lws-standard-labels` plugin supports in-place updates; `headless-service` does not. A change to the plugin configuration is part of the revision data, so it is never applied in place.

#### Version skew

- **New CRD not applied.** The API server prunes the unknown `updateMethod` field, and the object is updated by replacement. Helm does not update CRDs during `helm upgrade`, so operators must apply the new CRDs.
- **New CRD, older controller.** The older controller ignores `updateMethod` and updates by replacement.
- **Downgrade.** A controller without this feature does not understand the update state and treats any `restartCount > 0` as an error. Pods that were updated in place are then recreated under their `RecoveryPolicy`. To control when that happens, switch to `updateMethod: Recreate` and roll them out (for example with a template annotation change) before downgrading.

### Test Plan

Unit tests in `pkg/model-serving-controller/inplace/`, `pkg/model-serving-controller/controller/`, and `pkg/autoscaler/autoscaler/` cover:

| Area | Coverage |
| ---- | -------- |
| Eligibility | Image-only changes at ServingGroup and Role level; scaling and rollout fields changing with the image; non-image changes, init containers, labels, renamed containers, added and removed Roles, `workerReplicas`, scheduler, and plugins; scheduler and plugin inputs taken from trusted history |
| Pod state | State predicates; allowances across successive updates and earlier restarts; dropping unused allowances on completion; init-container restarts; `ImagesToPatch` and drift; a live spec edited after the patch |
| Update flow | In place or recreate per ServingGroup and per Role; an already started unit makes no API calls; a partially started unit is resumed; completion requires the whole unit to be observed and rejects substitute members; a lost `Complete` response; an image rewritten after creation |
| Rollout | Surge disabled while updating in place; the full rollout end to end; unknown source history pausing only its unit; resolved history across a controller restart; shared revision lookups per reconciliation |
| Restart attribution | A Pod mid-update is not recovered; a crash during an update is recovered; the autoscaler's failure detection |
| Progress deadline | Each `RecoveryPolicy`; half-patched units; retargeted units, including half-patched ones |
| Retarget and switching | Revert to the source revision and Role-level revert recreate the unit; completion still runs after switching to `Recreate` |
| Coordinated Role rollouts | Reservations limit starts; a partially patched instance holds its reservation; complete runtime readiness; Pod UIDs preserved across the expected restart; fallback and independent budgets |

Kind-based E2E tests in `test/e2e/controller-manager/` cover:

- `TestModelServingInPlaceUpdateServingGroup`: four ServingGroups with `maxUnavailable: 2` are updated in steps of at most two, every Pod keeps its UID, restarts once, and runs the new image, and the revisions converge.
- `TestModelServingInPlaceUpdateRole`: only the Role whose image changed is updated, within its budget; Pods of the other Role keep their image, restart count, and have no update state.
- `TestModelServingInPlaceUpdateFallsBackToRecreate`: an image change together with an environment change recreates the Pods under both rollout types.
- `TestModelServingCoordinatedInPlaceProgress`: under coordinated Role rollouts, a patched instance that keeps its source labels does not grant another target start while its worker is not Ready.

### Alternatives

#### A new `RolloutStrategyType` value

An `InPlaceRollingUpdate` value next to `ServingGroupRollingUpdate` and `RoleRollingUpdate` would mix two independent choices, the unit of update and the update method, and would need yet another value for Role-level in-place updates. It would also be unsafe under version skew: an older controller sends every value other than `ServingGroupRollingUpdate` down the Role replacement path. A separate field keeps the two choices orthogonal, and an older controller simply ignores it.

#### Admission webhook for eligibility

Rejecting at admission any change that is not image-only while `InPlace` is in effect would need further rules for `maxSurge`, `maxUnavailable`, plugins, switching from `Recreate`, and changes during an unfinished update. It is not used because:

- the controller has to repeat every check against the live Pods and the stored revisions anyway, so the webhook would duplicate the safety boundary;
- several rules would block legitimate changes, for example a rollback while an update is stuck; and
- recreating a unit that cannot be updated in place is the behavior users already get from `Recreate`, so falling back is safe.

#### Use OpenKruise

OpenKruise provides mature in-place update utilities and workload resources such as CloneSet and Advanced StatefulSet. Importing its Pod updater would couple Kthena to OpenKruise API types, state keys, readiness behavior, and fallback semantics. Adopting its workloads would add CRDs and controllers whose ownership and status models do not understand ServingGroups, Roles, PodGroups, plugins, or recovery policy. Kthena therefore owns a narrow image-only updater; its per-Pod state annotation follows the same approach as OpenKruise's `apps.kruise.io/inplace-update-state`.
