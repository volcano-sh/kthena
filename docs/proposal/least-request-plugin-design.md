# Proposal: Least Request Plugin for Kthena Router Scheduler

## Summary

`least-request` keeps requests away from busy pods. The Filter removes pods with too many waiting requests. The Score prefers the pod with the least work.

This document explains how it counts requests and why. For setup, see the [user guide](../kthena/docs/user-guide/least-request.md).

## Goals

- Send requests to the least busy pods.
- Let routers share their request counts without slowing down requests.
- Remove wrong counts after a router crash or a Redis error.

## 1. Why Filter and Score Use Different Numbers

**The Filter uses `waiting` from the engine.** If the Filter removes every pod, the request fails, so it uses the number of waiting requests that the engine reports. The downside is that this number can be up to 1 second old.

**The Score uses `onFlight`, the number of requests sent to the pod that have not finished.** It estimates the waiting requests as `max(onFlight - running, 0)`. If it used `waiting`, all requests within the same second would go to the same pod. `onFlight` changes with every request, so the router can spread them out.

The estimate can be wrong, because `running` is older than `onFlight`. A pod that has just received requests can look busier than it is. This can change which pod is chosen, but it never makes a request fail. Users can lower `waitingRequestWeight` to reduce the effect.

## 2. When a Request Is Counted

The router adds 1 just before it sends a request to a pod, and subtracts 1 when that request succeeds, fails or is cancelled. A retry is counted on the next pod.

- **Pods that run both prefill and decode**: counted until the full response has been sent back.
- **Prefill pods**: counted until prefill is done.
- **Decode pods**: counted from the end of prefill until the full response has been sent back. With SGLang, they are counted from the start, because prefill and decode run at the same time.

## 3. How Routers Share Counts

```mermaid
flowchart LR
    A["Router 1"] -- "writes its own counts" --> Redis[("Redis")]
    B["Router 2"] -- "writes its own counts" --> Redis
    Redis -- "counts of the others" --> A
    Redis -- "counts of the others" --> B
```

Each router writes its own counts to its own Redis key every 100ms, and reads the keys of the other routers. `onFlight` is the sum of all of them. A key expires 3 seconds after its last write.

| Key                                     | Content                                   |
| --------------------------------------- | ----------------------------------------- |
| `kthena:{on-flight}:router:<router-id>` | One router's counts, one field per pod    |
| `kthena:{on-flight}:routers`            | The list of routers                       |

In v1.1.0, all routers changed one shared key with `+1` and `-1`. If a router crashed before the `-1`, the count could stay wrong until the pod was removed ([#2160](https://github.com/volcano-sh/kthena/issues/2160)). With one key per router, wrong counts expire.

Requests never wait for Redis. In return, the counts of other routers can be about 200ms old.

## 4. When Something Fails

| What happens                        | Result                                                                      |
| ----------------------------------- | --------------------------------------------------------------------------- |
| A router crashes                    | Its counts expire after 3 seconds                                           |
| Redis goes down                     | After 3 seconds, each router uses only its own counts until Redis is back   |
| Redis is down when a router starts  | The router uses only its own counts until it restarts                       |
| A pod is not ready for a moment     | Its counts are kept                                                         |
| A pod is replaced with the same name | The new pod starts at 0, because counts use the pod name and UID           |

Old counts are removed because they would keep requests away from idle pods.

## 5. Known Limitations

- Requests that arrive at the same moment see the same counts and can choose the same pod.
- Except with SGLang, a decode pod is not counted during prefill, so several long prompts can choose the same one.
