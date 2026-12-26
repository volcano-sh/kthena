---
title: Making ModelServing stateless
authors:
- "@LiZhenCheng9527"
reviewers:
- TBD
approvers:
- TBD

creation-date: 2026-12-22

---

## Making ModelServing stateless

### Summary

This proposal adds an opt-in stateless replica management mode to `ModelServing`. In this mode, both the ServingGroup and the Role are treated as stateless workloads. ModelServing will use the new Reconcile to handle stateless workloads. Workloads that were originally ordinal will be handled using the existing Reconcile.

Here, **stateless** means that replicas of the same Role and version are interchangeable within a ServingGroup, and equivalent ServingGroups are interchangeable within a ModelServing. It does not mean that workers can change ranks or that a distributed inference engine can recover by restarting an arbitrary Pod.

### Motivation

ModelServing currently assigns numbered positions to ServingGroups and to copies of each Role within a group. Some applications rely on those positions for stable addresses. Others discover replicas through labels and Services and can use any healthy replica of the required version. For these applications, a replica's position is not part of its identity from the application's perspective.

Consider a ModelServing that needs three equivalent ServingGroup. If one ServingGroup disappears, the service needs a third healthy group, not a particular group number. The same distinction applies when a group needs another copy of its `decode` Role. In both cases, the controller should be able to assign a fresh identity without disturbing the surviving replicas. 

This flexibility enables rapid scale-up. Previously, when a terminating replica existed, it was necessary to wait for it to be completely deleted before creating a new workload with the same sequence number. However, stateless workloads can create new replicas immediately, and no gaps are left once the terminating replica has been deleted.

See [#2439](https://github.com/volcano-sh/kthena/issues/2439) for the identity problem and [#2148](https://github.com/volcano-sh/kthena/issues/2148) for how scaling, recovery and rollout decisions interact.

#### Goals

- Making ServingGroup and Role stateless.
- Reconcile scaling, rolling updates and rollback by version counts rather than ordinal positions, subject to availability and capacity budgets.
- Preserve the identities of retained replicas without requiring replacements to reuse vacated positions.
- Clarifying the handling of Rolling Updates, scaling and recovery following the transition to a stateless architecture

#### Non-Goals

- Change existing workloads, convert a running object between identity modes, or change the LeaderWorkerSet (LWS) adapter's identity contract.

### Proposal

Offer two identity modes. **Index** preserves the existing ordinal behavior. **Hash** assigns each group and each copy of a Role an independent identity. The choice applies to both levels for the lifetime of the ModelServing. Users still choose whether to update entire groups or individual Roles.

#### User Stories

##### Story 1: Roll out a new model without discarding a warm replica

An operator runs three groups with `maxSurge: 1` and `maxUnavailable: 0`. Lowercase letters below identify groups, not slots. Each row shows the state after the new group is Ready and the retiring group has disappeared.

| Step | Version A | Version B | Action |
| --- | --- | --- | --- |
| Start | a, b, c | — | Publish B |
| 1 | a, b | u | Start u, then retire c |
| 2 | a | u, v | Start v, then retire b |
| 3 | — | u, v, w | Start w, then retire a |

Group u keeps its identity. The rollout starts exactly three B replicas instead of starting a fourth B to restore the original positions. This avoids loading weights and warming up an inference engine only to discard an already serving replica.

##### Story 2: Scale down without evicting a healthy group

Three groups run the same version. Groups a and c are Ready; b cannot be scheduled. When the desired count drops to two, remove b if eligible. On the next scale-up, create a new group without moving a or c. New groups can be created even whilst B is in the `Terminating` state. Furthermore, no holes will remain after B is deleted.

#### Notes/Constraints/Caveats

Keep Index if clients require stable replica names, predictable ordinal DNS addresses or ordinal partition protection. 

#### Risks and Mitigations

| Risk | Mitigation |
| --- | --- |
| A leader change during initial creation causes an extra cold start. | Confirm missing members after cache sync and a live recheck. Exclude known planned operations and report the fallback scope in an Event. |
| Independent Role updates reduce capacity in several groups at once. | Document the per-group budget scope. Use whole-group rollouts when the required availability unit is a group. |
|At most two versions are retained within the same workload group when the system is in a steady state.|Versions within a group will be updated incrementally as the partition changes.|

### Design Details

#### API and compatibility

Add an optional, immutable `spec.replicaIdentity` enum to `ModelServing`:

```yaml
# Fragment of a new ModelServing
spec:
  replicaIdentity: Hash
  replicas: 3
  rolloutStrategy:
    type: ServingGroupRollingUpdate
```

An omitted value means `Index`, including for previously stored objects. Admission compares effective values on update and rejects dropping `Hash`. Admission also rejects `Hash` for `ModelServing` objects owned by a `LeaderWorkerSet` or `Model` (ModelBooster), or configured with the `lws-standard-labels` plugin. Scaling to zero and back, changing templates and restarting the controller never select a new mode. The LWS adapter continues to use Index.

Use one event entry point. Read the current object, verify its UID and dispatch to exactly one of the Index or Hash reconcilers. Neither falls back to the other. For Hash, serialize decisions per ModelServing UID so that concurrent Role changes cannot spend the same capacity twice. Protect controller-managed Hash identity labels, the scale representative label and Hash `ModelServing` status with a validating admission webhook restricted to the controller manager, and recheck constraints during reconciliation in case `/scale` updates bypass the main webhook. Recheck destructive actions against current objects. Just because the kube-apiserver has accepted it does not mean there are no residual resources in the cluster.

#### Identity and resource ownership

Replacing one copy of `decode` should not change the identity of its ServingGroup(SG), interrupt discovery for other copies or recreate the group's scheduling resources. Hash therefore assigns identities at two levels: one per SG and one per copy of a named Role within that SG. Only the Pods within a copy have ordered ranks.

##### How to identify a replica

Hash Pod names follow `msName-servinggroupHash-roleHash-roleindex`. For example, these Pods belong to two copies of `decode` in the same group:

```text
deepseek-v3-gx7k2p-rh4q2m-0  first copy, entry
deepseek-v3-gx7k2p-rh4q2m-1  first copy, worker
deepseek-v3-gx7k2p-rb3n6w-0  second copy, entry
deepseek-v3-gx7k2p-rb3n6w-1  second copy, worker
```

| Name component | Meaning |
| --- | --- |
| `msName` | ModelServing Name |
| `servinggroupHash` | Random ID unique within the ModelServing. All Pods in the SG share `msName-servinggroupHash` as their `group-name`, which is also the Volcano PodGroup name. |
| `roleHash` | Random ID of one Role copy, stored as `role-id`. It must be unique across the SG, even across different Role names. |
| `roleindex` | Pod rank within that copy, equal to `WORKER_INDEX`: 0 for the entry and 1 through W for W workers. It is not the ordinal of the Role copy. |

The hashes are the replica IDs, not abbreviations of separate IDs or hashes of the template. For example, the first `decode` entry has these identity and discovery labels:

```yaml
metadata:
  name: deepseek-v3-gx7k2p-rh4q2m-0
  labels:
    modelserving.volcano.sh/name: deepseek-v3
    modelserving.volcano.sh/group-name: deepseek-v3-gx7k2p
    modelserving.volcano.sh/role: decode
    modelserving.volcano.sh/role-id: rh4q2m
    modelserving.volcano.sh/rank: "0"
    modelserving.volcano.sh/entry: "true"
```

##### What survives a replacement

The ModelServing remains the direct Kubernetes controller owner of Pods, managed headless Services, PodGroups and ControllerRevisions. SG and Role state live in controller memory, not in additional custom resources. While the MS exists, the controller uses that state to decide which resources to retain.

| Operation | Identity changes | Resources retained |
| --- | --- | --- |
| Refill a missing rank in a retained copy | Same Pod name and rank, new Pod UID | Group ID, Role copy ID, sibling Pods, both Services and PodGroup |
| Replace one copy of `decode` | New Role copy ID, Pod names and dedicated Services | Group ID, PodGroup, `prefill` and other `decode` copies |
| Replace an entire SG | New group ID and new IDs for all its Role copies | Other SGs and their resources |

##### When to create and remove supporting resources

**Scheduling.** When Volcano PodGroups are enabled, ensure the shared PodGroup exists before creating the first Pod in the SG. Update its scheduling requirements as membership changes. Keep it during creation retries and while replacing the only Role copy in a retained group, even if there are temporarily no Pods.

**Discovery.** When the headless-service plugin applies and the Role has a `workerTemplate`, the controller ensures both Services during `OnRoleSync` before creating Pods. If only one Service was created, retry the missing one before proceeding.

| Headless Service | Selector and purpose |
| --- | --- |
| Entry | Selects only the entry of this copy. Its name matches the rank-0 Pod and supplies `ENTRY_ADDRESS`. |
| Discovery | Selects all members of this copy. Its name supplies the default Pod subdomain, using the [short-name fallback](../../../pkg/model-serving-controller/plugins/headless_service_plugin.go#L67-L79) when necessary. |

Both Services publish not-ready addresses. Their lifetime follows the in-memory Role state, not the entry Pod UID. For example, while a missing entry is being refilled, the Entry Service can have no endpoints while the Discovery Service still resolves the surviving workers.

**Cleanup.** Once a Role copy is retiring, stop creating members. Wait for all its Pods, including terminating Pods, to disappear and for outstanding creates and references to clear before deleting its dedicated Services. Delete the PodGroup only after the SG itself has retired and all member and Service cleanup has finished. Use UID preconditions for deletes. Deleting the MS itself relies on Kubernetes garbage collection, without assuming a deletion order.

**Controller handoff.** An empty cache or a missing entry is not proof of retirement. After cache sync, reconstruct membership from owned Pods, PodGroups and Services. If only auxiliary resources remain and no active operation or reference can be established, verify their UIDs and ownership, remove orphaned Services before the PodGroup, then satisfy any remaining replica deficit with new identities. Defer cleanup on incomplete reads or conflicting ownership. See [lifecycle and recovery cases](https://github.com/VanderChen/kthena/blob/e90d07c4811f30a8eda6bbadf29f0aa3d5e9fc1c/docs/proposal/modelserving-deployment/lifecycle.md#role-sync).

**Shared history.** Retiring a Role does not retire its ControllerRevision. Keep revisions referenced by the stable or target version, surviving copies of intermediate versions and unfinished operations. Apply history retention only after those references are gone.

#### Scale and roll out by version counts

For `ServingGroupRollingUpdate`, count groups across the MS. For `RoleRollingUpdate`, count copies of each named Role separately in each retained group. Only the selected level performs template replacement.

Let `N` be the desired count, `P` the resolved partition (percentages round up), A the last fully successful version and B the target. With distinct versions, retain `P` copies of A and `N - P` copies of B. On first creation without a stable version, use B for all copies. Equivalent templates share one count. Scaling to zero does not promote a version.

1. Count existing and in-flight copies once. Handle net scaling before starting new replacements. An existing surge replica can satisfy a scale-up.
2. Select removals only from versions above their targets. Exclude protected dependencies and unsafe exits. Prefer unschedulable, then other unready, then healthy candidates. Apply deletion cost and bin-packing preferences within eligible candidates.
3. Respect `maxSurge` and `maxUnavailable` against the full desired count. Terminating copies occupy space until gone. Wait when no safe action exists.

Increasing P from 2 to 3 at `2A + 3B` replaces one B with A. This changes the mix, not the desired template: scaling from 5 to 6 with fixed P=3 targets `3A + 3B`. After B is promoted, restoring A requires publishing its template again. If C supersedes B before promotion, only A and C have targets. At `3A + 1B + 2C` with P=2, replace one A and the intermediate B, keeping both C.

#### Coordinate Role updates and rollbacks with `maxSkew`

With Hash identity and coordinated `RoleRollingUpdate`, `partition` determines how many copies of each version a Role should have. `maxSkew` determines how far one Role can advance while another catches up **within the same ServingGroup**. The controller measures progress toward the version it needs to add, not the version it is removing.

| Direction | Version to add | Target count `d` | Ready progress |
| --- | --- | --- | --- |
| Rolling update (A → B) | Target B | `N - P` | `min(ReadyB, d) / d` |
| Rolling back (B → A) | Stable A | `P` | `min(ReadyA, d) / d` |

Only complete, Ready copies advance progress. Copies already started or reserved consume the allowance even before they become Ready. For each direction, find the lowest Ready progress among participating Roles with changed templates and a positive target count, then calculate each Role's allowance:

```text
ordinary start limit = min(d, ceil((slowest progress + maxSkew) × d))
additional starts = max(0, ordinary start limit − copies already started or reserved)
```

##### Rolling update: wait for the slower Role to catch up

Suppose `prefill` and `decode` each have 12 copies, `partition: 2` and `maxSkew: 10%`. Each Role should reach 2A + 10B. Assume all copies are Ready, no starts are pending, and the other rollout budgets and dependencies allow the next replacement.

| Role | Current mix | Progress toward B | Cumulative B limit | Next action |
| --- | --- | --- | --- | --- |
| prefill | 7A + 5B | 5/10 = 50% | 5 | Wait |
| decode | 8A + 4B | 4/10 = 40% | 5 | Start one B |

The slower Role is `decode`, so both Roles may start up to `ceil((40% + 10%) × 10) = 5` copies of B. Starting the fifth decode copy consumes its last allowance. Only when that copy becomes Ready does the limit rise to six for both Roles.

##### Rolling back: measure progress toward the stable version

Now suppose the operator raises `partition` from 2 to 10 **before** the fifth decode copy starts. The same replicas are still running, but each Role now needs 10A + 2B. Existing Ready copies of A count toward that target; progress does not restart at zero.

| Role | Current mix | Progress toward A | Cumulative A limit | Next action |
| --- | --- | --- | --- | --- |
| prefill | 7A + 5B | 7/10 = 70% | 8 | Restore one A |
| decode | 8A + 4B | 8/10 = 80% | 8 | Wait |

`prefill` is now the slower Role. The limit is `ceil((70% + 10%) × 10) = 8` copies of A. Once the eighth prefill copy of A is Ready, both Roles can advance to nine. Continuing to measure B would hold back the wrong Role.

##### Boundaries

- Recompute progress when `N` or `P` changes. Count a reservation and its resulting copy once. If a Role is already ahead, block further starts rather than deleting copies to enforce skew.
- Skip the cross-Role limit when fewer than two Roles participate in a direction. A Role with `d = 0` is excluded from that calculation but still participates in dependency checks.
- Rounding up allows a small Role to advance by one whole copy. `maxSkew` limits new replacement starts, not the instantaneous gap between Ready percentages. It does not override `maxSurge`, `maxUnavailable` or dependency checks. The [full-rollout tail exception](../coordinated-role-rolling-update.md#full-rollout-terminal-rounding) does not apply to partial rollouts or rollbacks.
- Index retains its [existing progress calculation](../coordinated-role-rolling-update.md#progress-and-partitions), which includes partition-protected copies in the denominator.

#### Recover missing members

Check the previously observed Role state **before** marking an incomplete Role as creating. A group scaling up can still contain a running Role that lost a worker. Known planned creates, replacements and deletions take priority.

| Observation | Hash behavior |
| --- | --- |
| Known `Creating` in the current controller term | Continue creating missing members. |
| Role or parent group is exiting | Continue the authorized cleanup, without replacing departing members. |
| Previously `Running`, unexpected member loss confirmed | Apply `recoveryPolicy`. |
| Restart or leader change, previous state unknown | Wait for cache sync, recompute desired counts and version quotas first so surplus incomplete copies finish retiring, then apply `recoveryPolicy` to any retained copy with an unexplained missing member. |

After a restart or leader change, the controller does not rely on a separate durable deletion marker. Instead, it follows a fixed decision order: (1) wait for informer sync and rebuild membership from owned Pods, Services and PodGroups; (2) recompute scaling, partition and rollout targets from the current spec, prioritizing eligible incomplete copies for removal so a scale-down interrupted mid-delete continues retiring rather than recreating; (3) respect any remaining planned operations; and (4) apply `recoveryPolicy` only to copies that must be retained and still have verified missing ranks. This accepts an extra rebuild if a leader change occurs mid-creation or races with an unobserved delete, in exchange for keeping the state model stateless and simple.

`None` fills the missing rank, `RoleRecreate` (default) replaces that copy of the Role, and `ServingGroupRecreate` replaces the group where supported. An incomplete read is not a missing member. A Failed Pod still follows the failure and grace-period rules. If the entire identity is gone, reconcile the count deficit instead of inferring an old identity. See the [recovery cases](https://github.com/VanderChen/kthena/blob/e90d07c4811f30a8eda6bbadf29f0aa3d5e9fc1c/docs/proposal/modelserving-deployment/lifecycle.md#2-跨重启的恢复边界).

#### Status and discovery

Keep group-level status and `scale`, and add `status.roleCurrentRevisions` (map of Role name to `ControllerRevision`) so that under `RoleRollingUpdate`, a Role that completes an update independently records its own stable rollback baseline before the whole ModelServing promotes `status.currentRevision`. `replicas` includes groups with remaining Pods; `availableReplicas` counts complete serviceable groups. A mixed group can be available without counting toward either full-version count.

Because Hash copies do not share an ordinal like `role-0`, a plain `role` + `entry` label selector would match every copy in a group and distort HPA/KEDA scaling. Instead, the controller marks at most one non-exiting entry Pod per ServingGroup with `modelserving.volcano.sh/scale-owner: <msUID>` and publishes `status.labelSelector` matching `modelserving.volcano.sh/name`, `modelserving.volcano.sh/scale-owner` and `modelserving.volcano.sh/entry=true`. Keep an existing valid representative unchanged; when switching representatives (for example, as the current one exits), remove the label from the old Pod before labeling the replacement so a group does not expose duplicate scale targets. After a controller restart, reconcile existing labels to repair missing or duplicate representatives.

Hash mode reports `Progressing`, `UpdateInProgress` or `Available` for the observed goal. A completed partition or scale-to-zero can be `Available`; check `observedGeneration`, `availableReplicas` and endpoints before routing traffic. Report coordination blockers with the affected group, Role and limit. Additional [Role and version summaries](https://github.com/VanderChen/kthena/blob/e90d07c4811f30a8eda6bbadf29f0aa3d5e9fc1c/docs/proposal/modelserving-deployment/states.md#status-options) remain separate API discussions.

#### Test Plan

- **Unit:** Cover count differences, candidate selection, partition rounding, forward and reverse skew limits, pending starts and name collisions.
- **Integration:** Exercise admission, mode isolation, partial Service creation, PodGroup retention, UID-safe cleanup, leader handoff during initial creation and worker loss under each supported recovery policy.
- **End to end:** Record Pod UIDs and cold starts for both user stories. Verify the first warm B survives, an eligible Pending group is removed first, and a controller upgrade causes no additional Index replacements. Exercise HPA selection, DNS, mixed-version status and scale-to-zero with both modes present.

### Alternatives

- **Keep ordinals and optimize temporary replicas.** This preserves predictable names but still requires restoring positions for clients that depend on them.
- **Delegate to Deployment and ReplicaSet.** LWS uses this approach for Hash leaders. ModelServing also coordinates named Roles within groups and supports nonzero partitions at the active rollout level. Adding a resource tree per version would not remove those responsibilities.
- **Introduce a ServingGroup CR now.** It could persist membership and simplify ownership, but requires a new API and a migration plan. This proposal keeps the existing owner graph and explicitly accepts the restart trade-off.
