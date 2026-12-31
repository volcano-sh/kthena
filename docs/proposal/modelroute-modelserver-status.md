---
title: Status for ModelRoute and ModelServer
authors:
- "@iamtanishqjain"
reviewers:
- "@YaoZengzeng"
- "@hzxuzhonghu"
- TBD
approvers:
- TBD

creation-date: 2026-12-27

---

## Status for ModelRoute and ModelServer

### Summary

Fill in the status of `ModelRoute` and `ModelServer`, so a user can see whether a route points at backends that exist and how many of the pods behind a ModelServer are ready, without reading router logs. This answers [#648](https://github.com/volcano-sh/kthena/issues/648) and continues the work of @StLeoX in [#1257](https://github.com/volcano-sh/kthena/issues/1257) and [#1292](https://github.com/volcano-sh/kthena/pull/1292).

### Motivation

`ModelRouteStatus` is an empty struct. `ModelServerStatus` only has the conditions list that was added for SchedulerProfile. When something is wrong, the first sign is a failed request:

- A ModelRoute that names a ModelServer that does not exist is accepted, and its requests fail with `404 can't find model server`.
- A ModelServer whose selector matches no pod looks the same as a healthy one in `kubectl get`.
- With PD disaggregation, a ModelServer can have many ready pods and still serve nothing, because all of them are prefill.
- `kubectl wait --for=condition=Ready` never succeeds, so scripts and e2e tests poll with `curl`.

#### Goals

- `kubectl wait --for=condition=Ready` works for both resources.
- Status names the missing backend of a route, and shows ready and total pods of a ModelServer, split by role for PD.
- The result is the same whichever router replica writes it.
- A slow or failing status write never delays routing.

#### Non-Goals

- Runtime data such as load, latency or in-flight requests. It changes all the time and belongs in metrics.
- Using status for routing decisions. The router keeps using its own store.
- Status per Gateway for `parentRefs`. It can be added later without changing the fields below.
- Standalone mode (`--config-source=file`). There is no API server to write to.

### Proposal

A route with a wrong backend name:

```yaml
status:
  observedGeneration: 2
  conditions:
  - type: Ready
    status: "False"
    reason: BackendNotFound
    message: 'ModelServer "qwen-v2" not found'
    observedGeneration: 2
```

A PD ModelServer where no decode pod is ready:

```yaml
status:
  observedGeneration: 1
  replicas: 4
  readyReplicas: 2
  prefill:
    replicas: 2
    readyReplicas: 2
  decode:
    replicas: 2
    readyReplicas: 0
  conditions:
  - type: Ready
    status: "False"
    reason: NoReadyPDGroup
    message: No PD group has both a ready prefill pod and a ready decode pod
    observedGeneration: 1
```

#### What Ready means

| Resource | Ready is True when | Reasons when False |
| -------- | ------------------ | ------------------ |
| ModelRoute | Every ModelServer and ExternalModelProvider in its rules exists | `BackendNotFound` |
| ModelServer with `workloadSelector` | At least one selected pod is ready | `NoMatchedPods`, `NoReadyPods` |
| ModelServer with `pdGroup` | At least one PD group has a ready prefill pod and a ready decode pod | `NoMatchedPods`, `NoReadyPDGroup` |
| ModelServer with `endpoints` | Always, with reason `StaticEndpoints` | none |

A pod is ready by the same check the router uses to pick pods today.

#### Notes/Constraints/Caveats (Optional)

- A ready ModelRoute does not mean its backends are ready. That is the job of the ModelServer condition. Mixing the two would rewrite the route each time the last pod of a backend restarts. To know that requests will work, wait for both.
- One missing backend makes the whole route not ready, even when other rules still work. The message lists what is missing.
- There is no "registered in the router" condition. Adding a route to the store cannot fail, so it would always be True.
- The router does not check the health of static `endpoints`, so status cannot either. The replica counts are left out for them.

#### Risks and Mitigations

- **More API server writes.** A ModelServer is written when a count or a condition changes, so a rollout of N pods can cause up to about 2N writes. Events are queued by ModelServer key, so events that arrive close together become one write. Nothing is written when the new status equals the old one.
- **Several router replicas.** See below.
- **Old CRDs.** Helm does not upgrade CRDs. With an old CRD the API server drops the new fields, so status stays empty and the router tries again only on the next event. Routing is not affected. The release note should say to update the CRDs.

### Design Details

```go
// ModelRouteStatus defines the observed state of ModelRoute.
type ModelRouteStatus struct {
	// ObservedGeneration is the generation the status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// ModelServerStatus defines the observed state of ModelServer.
type ModelServerStatus struct {
	// ObservedGeneration is the generation the status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Replicas is the number of pods selected by workloadSelector.
	// Unset for static endpoints.
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// ReadyReplicas is the number of selected pods that are ready.
	// Unset for static endpoints.
	// +optional
	ReadyReplicas *int32 `json:"readyReplicas,omitempty"`
	// Prefill counts the prefill pods. Set only when pdGroup is set.
	// +optional
	Prefill *RoleReplicas `json:"prefill,omitempty"`
	// Decode counts the decode pods. Set only when pdGroup is set.
	// +optional
	Decode *RoleReplicas `json:"decode,omitempty"`
	// Conditions already exists and also holds SchedulerProfileResolved.
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

type RoleReplicas struct {
	Replicas      int32 `json:"replicas"`
	ReadyReplicas int32 `json:"readyReplicas"`
}
```

Condition types and reasons are constants in the API package, like the ones of ExternalModelProvider. `kubectl get` gets a `Ready` column for both resources.

#### Where it runs

A new status controller in the router, with its own work queue, that reads only the informer caches. The existing ModelRoute and ModelServer controllers do not change.

- They run one worker each and feed the routing store. A status write in the same worker would make routing wait for the API server.
- The store belongs to one router process. The informer caches hold the same objects in every replica.

What triggers a sync:

| Event | Synced object |
| ----- | ------------- |
| ModelRoute or ModelServer added, or its generation changed | The object itself |
| ModelServer or ExternalModelProvider added or deleted | ModelRoutes in the namespace that name it |
| Pod added or deleted, or its readiness or labels changed | ModelServers in the namespace that select it, by the old or the new labels |

Status writes do not change the generation, so they do not trigger another sync.

#### Several router replicas

Every replica computes the status and writes it if it differs from what it sees in its cache. They all compute the same value, so the first write wins. The others get a conflict, retry, find nothing to change and stop. `ExternalModelProvider` status already works without a leader today.

The write uses the `resourceVersion` of the object the status was computed from. A stale replica gets a conflict instead of overwriting a newer status, and the `SchedulerProfileResolved` condition from [#2378](https://github.com/volcano-sh/kthena/pull/2378) is not lost.

#### Scoped routers

- The Role in `rbac/watch.yaml` allows a scoped router to update only `externalmodelproviders/status`. It needs `modelroutes/status` and `modelservers/status` too. The cluster-wide router already has both.
- Two routers with different scopes can disagree. A router that selects by label sees a backend without the label as missing, while a cluster-wide router finds it. The watch scope guide already warns that such routers can overwrite each other's ExternalModelProvider status and recommends disjoint scopes. The same applies here. Because status writes do not trigger a sync, the two do not keep rewriting each other.

#### Implementation plan

1. ModelRoute: API fields, status controller, `Ready` column, RBAC for scoped routers.
2. ModelServer: replica counts, PD counts, `Ready`.
3. E2E tests use `kubectl wait` semantics instead of polling requests, and the user guides show how to read the status.

#### Test Plan

- Table-driven unit tests for the computed status: missing and present backends, no pods, no ready pods, PD with one role missing, PD with ready prefill and decode in different groups, static endpoints.
- Unit tests with a fake client that an unchanged status is not written, that a conflict is retried, and that other conditions are kept.
- E2E: create a ModelRoute before its ModelServer, see `Ready` go from False to True, then scale the backend to 0 and see the ModelServer go to False.

### Alternatives

- **Write status in the existing controllers**, as #1292 does. Less code, but it puts API server latency into the routing path.
- **Leader election for status.** Fewer conflicts, but scoped routers would each need a lease and its permissions, and a conflict here costs one retry.
- **Compute status in the controller-manager.** It has one leader, but router-only installs do not run it, and it knows nothing about the router's watch scope.
- **One replica count for PD.** Hides the case where only one role is ready.
- **An `AllPodsReady` condition**, as in #1292. `readyReplicas` and `replicas` already say it.
