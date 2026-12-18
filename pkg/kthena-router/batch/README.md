# Batch API

This package is the OpenAI-compatible batch API of kthena-router. The design is in
[the proposal](../../../docs/proposal/kthena-router-batch-api.md).

So far a client can upload, list, read and delete files, and create, list, read and cancel batches, which
every router replica runs.

## How a request gets here

The router sends everything under `/v1` to one catch-all handler. That handler asks an
`APIExtension` first (see `pkg/kthena-router/router`), and `Service` in this package is that
extension: `Handles` claims the paths under `/v1/files` and `/v1/batches`, and `Serve` answers them.
Every other path stays a model request. The access log and authentication run before it, as for any
`/v1` request. Like `/v1/models`, it answers on every listener and host the router serves, before any
route matching, so with authentication off every Gateway shares the one `anonymous` tenant.

`cmd/kthena-router/app/batch.go` builds the `Service` when `BATCH_ENABLED` is true. The Helm
chart sets that from `networking.kthenaRouter.batch.enabled`. `Start` checks the storage in the
background, every 5 seconds while it is not ready and every minute while it is. The router's
listeners never wait for the volume or Redis, the API comes back by itself, and a check that fails
later closes it again until a check passes.

## How a batch runs

1. `POST /v1/batches` checks the input file and holds it, writes the batch and queues it, all in one
   Redis step. The batch remembers who created it.
2. Every replica runs a worker with two runners. While the storage is ready, a runner takes the oldest
   queued batch, stamps it with a new random fence and starts its lease; every later Redis write of that
   run checks the fence. From then on the batch counts as one that ran: it is `in_progress`, even when it
   goes back to the queue before a line was sent.
3. The run reads the batch's checkpoint and counts the lines that are not blank. A batch with more than
   50,000 of them ends without result files, with `too_many_requests` in its `errors`: it is `failed`, or
   `cancelled` when a cancel came first. The lines that are not done yet are sent in order, eight at a
   time, through an in-process copy of the router's request handling. The batch's owner travels in the Go
   context, never in a header, so a line is routed, rate limited and logged like a request from its owner.
   A line carries no session key, so session stickiness does not apply to it, and it counts in the router's
   request metrics like any request. It carries none of the client's headers either, so a ModelRoute rule
   that matches on headers does not match it.
4. Answers go to two segments, files that only grow: `<batch id>-out-<fence>` for output lines and
   `<batch id>-err-<fence>` for error lines. Every 200 lines and every 5 seconds the run syncs its
   segments to disk and then writes a checkpoint to Redis: the counts, the lines that are done, and how
   many bytes of each segment count. When every line is done the batch becomes `finalizing`. The run
   copies the counted bytes of all segments into a new output file and a new error file and makes them
   durable. Then one Redis step records them with purpose `batch_output` and moves the batch to
   `completed`, so a client never lists result files of a batch that has not ended.
5. `POST /v1/batches/{id}/cancel` ends a queued batch that never ran at once: it is `cancelled`, without
   result files. A batch that ran becomes `cancelling`. Its run learns that from its next checkpoint, so it
   normally stops within about 5 seconds: the lines in flight are aborted, the answers it has stay, and
   every line not answered gets a `batch_cancelled` line in the error file. Then the files are published as
   above and the batch is `cancelled`. A cancel that comes while result files are built does not change
   them: a `finalizing` batch refuses it with 400, and one that was expiring or failing ends `cancelled`
   with the error lines it already has.
6. A batch has 24 hours from its creation, its `completion_window`. A queued batch that never ran is
   `expired` without result files when a runner reaches it in the queue, or by the scan of step 8 when
   every runner is busy. A running batch learns it from its next checkpoint and ends the way a cancel
   ends it, with a `batch_expired` line for every line not answered; the batch is then `expired`.
7. On shutdown a run stops, writes a last checkpoint and hands the batch back to the queue at its old
   place; the router waits up to 15 seconds for that. The next run, on any replica, skips the lines that
   the checkpoint marks done and adds segments of its own, so the counts go on from that checkpoint. A
   batch handed back while `cancelling`, or past its window, is ended by the next run without sending a
   line, and keeps the answers that the checkpoint counts. A batch found `finalizing` only gets its result
   files built.

   When the next run sends lines, it also sends every line again whose answer is not in the last
   checkpoint that Redis has. Such a line was in flight when the run stopped or its router died, or its
   answer came after that checkpoint and the replica, the volume or Redis failed before the next one. The
   first answer is never read, because the checkpoint does not count its bytes, so the result files have
   each line of the input once.

   That is true for lines, not for IDs. Nothing refuses a repeated `custom_id` yet, so two lines with the
   same ID give two results with that ID, even without a crash. Until an input check refuses such a file,
   clients must give every line its own ID, as
   [OpenAI asks too](https://developers.openai.com/api/docs/guides/batch), or they cannot tell which
   result belongs to which line.
8. The lease of a running batch lasts 30 seconds (`worker.leaseTTL`). Its run renews it every third of
   that, and sooner after a renew that failed. Every 30 seconds each replica whose storage is ready looks
   for batches whose lease ran out, and puts them back in the queue at their old place and without their
   fence, so the old run can change nothing in Redis any more. That is how a batch goes on after its pod
   died, after its run could not reach Redis for a whole lease and stopped, and after its run failed. A
   failed run saves the answers it still can and then leaves the batch to this scan, so an outage of a few
   seconds does not use up its attempts. The same scan expires the queued batches that never ran and are
   past their window, 100 at a time. It finds them in an index of their own, so batches that ran and wait
   in the queue cannot hold them up.
9. Every claim counts as an attempt. A hand-back at shutdown gives the attempt back, and a checkpoint with
   a new line done sets the count to zero. After 5 runs in a row without progress (`worker.maxAttempts`),
   the next run gives the batch up instead of sending lines: every line not answered gets a `batch_failed`
   line, the files are published as above, and the batch is `failed` with `too_many_attempts` in its
   `errors`. A batch whose lines are all done is completed instead, one found `cancelling` ends
   `cancelled`, and one past its window ends `expired`. If 5 runs cannot do that either, for example on a
   full volume, the batch ends without result files.

Not there yet: the input check. A repeated `custom_id` is not refused, and a bad line becomes an error line
instead of failing the whole batch. In Gateway API mode creating a batch is refused: a line does not carry
the Gateway listener its batch came in on, so it would skip the namespace check that requests through a
Gateway get.

## Files

| File | What it does |
| --- | --- |
| `api_files.go` | HTTP handlers for `/v1/files`: upload, list, get, download and delete, and the routing between them. An upload that sends nothing for a minute is cut off with 408. |
| `api_batches.go` | HTTP handlers for `/v1/batches`: create, list, get and cancel, with the OpenAI limits on the request and the OpenAI batch object. A create that sends nothing for a minute is cut off with 408, as an upload is. |
| `tenant.go` | Works out who owns a request from the verified token's issuer and subject. A verified token without a subject is refused, since all such tokens would share one owner. Without authentication every caller is `anonymous`. |
| `errors.go` | Writes errors in the OpenAI error shape. |
| `types.go` | The file and batch records, the batch statuses and the constants for purposes. |
| `store.go` | `Store`, the interface for the records that router replicas share. |
| `redis_store.go` | `RedisStore`, the Redis implementation of `Store`, for files and the volume. |
| `redis_batches.go` | The batch part of `RedisStore`: create, read, list, cancel, claim, renew, takeover, checkpoints, the next status, and handing a batch back. |
| `scripts/` | Lua scripts for the Redis steps that must happen at once, one file each. Every one is safe to run twice, because go-redis retries a command whose answer was lost. |
| `files.go` | `FileStore`, the interface for file bytes, and `FSStore`, which keeps them on a mounted volume. A file appears under its ID only once it is on disk, except a segment, which is appended to in place. |
| `ready.go` | The readiness gate: every request answers 503, and no batch is taken, while the volume does not work or is not the one the Redis records belong to. Also the volume ID, and `Start`. |
| `worker.go` | The runners that take queued batches, run them, renew their leases, and hand them back on shutdown. Also the takeover of batches whose lease ran out. |
| `exec.go` | Runs one batch: counts the lines, sends the ones the checkpoint does not mark done, appends the answers to segments, writes checkpoints, and builds and publishes the result files. A cancel ends it early: the lines in flight are aborted and every line not answered gets an error line. |
| `dispatch.go` | Sends one line through the router's request handling inside the process, with its batch's identity in the Go context. |

## Where the data lives

- Records are in Redis under the prefix `kthena:batch:{b}:`: files under `file:`, batches under `job:`, the
  queue of waiting batches under `queue`, the running batches under `active`, each with the time its
  lease ends, the queued batches that never ran under `unstarted`, each with the end of its window, and
  the checkpoint of a batch under `ckpt:`. Each tenant has an index for listing its files and one for its
  batches.
  The records cannot be rebuilt from the volume, so Redis must keep its data, with AOF and
  `maxmemory-policy noeviction` as the proposal says. A Redis that loses them lists no files, while
  the bytes stay on the volume until the cleanup.
- Bytes are on the volume at `<storage path>/<tenant>/<file id>`, result files too; they expire after
  30 days, like uploads. The segments of a batch are in the same directory and have no record, so no
  request can read them. Segments and checkpoints stay after their batch ends, until the cleanup in a
  later PR. The directory `.kthena` is reserved for the store's own files.
- The volume has an ID in `.kthena/volume-id`, written once and published with a hard link, so the
  volume must support rename and hard links. The first router to start records it
  in Redis under `kthena:batch:{b}:volume`. A router whose volume has another ID answers 503 and
  logs both IDs, because the records point at bytes that are not on its volume. To start over on a
  new volume on purpose, delete the records under the prefix, including that key.

Another tenant's file or batch answers 404, the same as a missing one, and so does a file past its
`expires_at`, which is no longer listed either; removing its record and bytes comes with the
cleanup in a later PR. Redis or the volume being down answers 503.

## Upgrading from an older build

No release has the batch API yet, but builds of main have run batches since
[#2154](https://github.com/volcano-sh/kthena/pull/2154). The workers of a build from before
[#2366](https://github.com/volcano-sh/kthena/pull/2366) must stop before the first newer worker starts.
Both take batches from the same queue, and an old worker cannot continue what a newer one left there:

- It drops a **finalizing** batch, and a build from before
  [#2339](https://github.com/volcano-sh/kthena/pull/2339) drops a **cancelling** one too: it takes the
  batch out of the queue and does nothing with it. No worker finds that batch again, so it keeps that
  status forever, also after the upgrade.
- It does not read the checkpoint of any other batch. A running batch starts again at its first line, and
  one that is being cancelled or is past its window can end without the answers it already had.

An old worker also takes no lease. When its router is killed, or cannot reach Redis while it stops, no
worker finds its batch again. That batch never ends, also after the upgrade, and must be created again.

Two rollouts stop the old workers first, while model requests go on:

1. Turn **networking.kthenaRouter.batch.enabled** off on the old build, and wait until every pod that ran
   with it on has exited. The old workers put their batches back in the queue when they stop. Until the
   next step every request to the batch API fails, and the 24 hours of each batch go on.
2. Upgrade to the new build with it on. The new workers take the waiting batches. An old build saves no
   answers, so a batch that had started begins again at its first line. One that was being cancelled, or
   is past its window, ends without sending a line once a runner reaches it, and one with more than 50,000
   lines fails.

One rollout is enough when **networking.kthenaRouter.strategy.type** is **Recreate**, because then
[the old pods are gone before the new ones start](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#recreate-deployment).
No router answers model requests in between.
If that rollout also switches the strategy to **Recreate**, Helm 4 needs **--server-side=false**. Without
it the default **rollingUpdate** stays in the Deployment, and Kubernetes refuses the change.

Before going back to an old build, stop creating batches and wait until every batch has ended, because an
old worker cannot continue them.
