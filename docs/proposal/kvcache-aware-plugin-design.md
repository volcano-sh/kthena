# Proposal: KV Cache Aware Plugin for Kthena Router Scheduler

## Summary

The `kvcache-aware` plugin is a `ScorePlugin` for the Kthena Router scheduler that routes LLM inference requests to the backend pod most likely to reuse an already-computed KV cache prefix. Rather than approximating cache state from request history alone (as byte-based prefix caching does), `kvcache-aware` tracks **real KV-cache lifecycle events** emitted by inference engines (vLLM and SGLang) through the Kthena Runtime sidecar and matches incoming prompts against those cached blocks using **standardized, prefix-chained token-block hashes**.

Since its initial Redis-only prototype, the plugin has evolved substantially across four dimensions:

1. **Dual Coordination Backends**: Supports both a shared **Redis** block matrix (`indexMode: redis`, default) and a zero-dependency **in-memory** index (`indexMode: memory`) fed by long-lived NDJSON event streams from runtime sidecars.
2. **Expanded Tokenization & Multimodal Rendering**: Supports engine-side `/tokenize` (vLLM and SGLang), an optional **dedicated tokenizer service** with automatic engine fallback, and vLLM `/render` endpoints for **multimodal prompts** (images, audio, video) across Chat Completions, Responses, and Anthropic Messages APIs.
3. **Standardized Prefix-Chained Block Hashing**: Replaced independent per-block hashes with **parent-chained SHA-256 hashes** that also bind overlapping multimodal item identifiers and relative offsets, eliminating false prefix hits under causal attention.
4. **Production Safety & Lifecycle Hygiene**: Adds container-restart freshness filtering, bounded per-pod memory quotas with oldest-first eviction, stale-entry garbage collection, request-scoped hash memoization, and fail-open degradation.

---

## Goals

- **Ground Routing in Real Engine Cache State**: Track actual `BlockStored`, `BlockRemoved`, and `AllBlocksCleared` events from vLLM and SGLang pods instead of relying solely on router-side heuristics.
- **Offer Flexible Coordination Topologies**: Support both centralized Redis coordination and direct sidecar-to-router in-memory streaming so operators can choose between shared state and zero external infrastructure.
- **Ensure Exact Prompt-to-Cache Alignment**: Match engine tokenization semantics—including chat templates and special tokens on the text path, and full request rendering (tools, template kwargs, and multimodal placeholder expansion) on the vLLM multimodal render path.
- **Prevent False Cache Hits**: Chain block hashes to their preceding prefix and include multimodal identifiers/offsets so identical token chunks under different prefixes never collide.
- **Stay Safe on the Hot Path**: Bound memory, filter out stale ownership after engine restarts, and fail open to other scheduler plugins on any tokenization or backend failure.

---

## 1. Architecture & Operation Mechanism

The `kvcache-aware` plugin does not maintain KV-cache state in isolation. Instead, it operates through the collaboration of four components across two decoupled planes:

1. **Indexing Plane (Write Path — Engine -> Runtime Sidecar -> Redis / Router Memory)**:
   - Each inference engine pod (**vLLM** or **SGLang**) publishes KV-cache lifecycle events (`BlockStored`, `BlockRemoved`, `AllBlocksCleared`) over ZeroMQ (ZMQ) as blocks are allocated, evicted, or cleared.
   - A co-located **Kthena Runtime sidecar** subscribes to these ZMQ events, converts engine-internal block hashes into **standardized prefix-chained hashes**, and synchronizes block ownership (`{model}@{std_hash} -> {podName}.{namespace}`) via either:
     - **Redis mode (`KV_EVENT_SYNC_MODE=redis`)**: writes ownership into a shared Redis hash matrix and maintains engine-to-standardized hash mapping keys in Redis.
     - **Memory mode (`KV_EVENT_SYNC_MODE=memory`)**: keeps the pod's authoritative block set in sidecar memory and streams an initial snapshot plus live deltas directly to every registered router replica.
2. **Scheduling Plane (Read / Score Path — Router `ScorePlugin` <-> Tokenizer / Backend Index)**:
   - When an inference request enters the router scheduler, `KVCacheAware.Score` converts the prompt into token IDs (plus multimodal placeholder metadata for multimodal requests) via `TokenizerManager`, calling either the optional dedicated tokenizer service or a backend engine pod.
   - `TokenBlockProcessor` chunks the token sequence and computes the same **standardized prefix-chained block hashes** (memoized on `framework.Context` for multi-stage PD scheduling).
   - `KVCacheAware.Score` queries block ownership from either **Redis** (pipelined `HGETALL`) or its local **`KVBlockMemoryIndex`**, drops stale entries written before a candidate pod's latest container restart (`freshOwners`), filters to current candidate pods, and scores each pod (`0–100`) by its **longest consecutive prefix match**.

```mermaid
flowchart TB
    subgraph EnginePod["Inference Pod (vLLM / SGLang + Kthena Runtime Sidecar)"]
        Engine["Inference Engine<br/>(vLLM / SGLang)"]
        ZMQ["ZMQ KV Event Subscriber"]
        Pub["EventPublisher<br/>(Async Queue)"]
        HashPy["Standardized Prefix-Chained Hasher"]
        RedisMgr["Redis KV Manager<br/>(KV_EVENT_SYNC_MODE=redis)"]
        MemMgr["MemoryKVCacheManager<br/>(KV_EVENT_SYNC_MODE=memory)"]

        Engine -- "ZMQ: BlockStored /<br/>BlockRemoved / AllBlocksCleared" --> ZMQ
        ZMQ --> Pub
        Pub --> HashPy
        HashPy --> RedisMgr
        HashPy --> MemMgr
    end

    Redis[("Redis<br/>matrix:kv:block:{model}@{hash}<br/>{engine}:kv:block:{pod}@{eng_hash}")]

    subgraph Router["Kthena Router"]
        Req["Incoming Request<br/>(Completion / Chat / Responses / Messages)"]
        TokMgr["TokenizerManager<br/>(Service / Engine /tokenize / vLLM /render)"]
        HashGo["TokenBlockProcessor<br/>(Prefix-Chained SHA-256)"]
        Score["KVCacheAware.Score<br/>(Freshness Filter + Longest Prefix Match)"]
        Sub["kvEventSubscriber<br/>(Pod Watch + 10s Resync)"]
        MemIdx[("KVBlockMemoryIndex<br/>(Forward + Reverse Maps)")]

        Req --> TokMgr
        TokMgr --> HashGo
        HashGo --> Score
        Sub --> MemIdx
        Score -. "memory mode" .-> MemIdx
    end

    TokSvc["Dedicated Tokenizer Service<br/>(Optional, vLLM-compatible /tokenize)"]

    RedisMgr -- "Pipelined SET / HSET / HDEL" --> Redis
    Score -. "redis mode:<br/>Pipelined HGETALL" .-> Redis
    Sub -- "POST /kvcache/routers/register<br/>(Long-lived NDJSON Stream)" --> MemMgr
    TokMgr -. "Optional primary path" .-> TokSvc
    TokMgr -. "Default / fallback /<br/>remote media render" .-> Engine
```

### Core Components

| Layer | Component | Responsibility |
| --- | --- | --- |
| **Runtime Sidecar** | ZMQ Subscribers | Receive `BlockStored`, `BlockRemoved`, and `AllBlocksCleared` events from vLLM or SGLang over ZMQ. |
| **Runtime Sidecar** | Event Publisher | Asynchronous queue decoupling ZMQ ingestion from KV-cache state handlers. |
| **Runtime Sidecar** | Redis KV Manager | Computes standardized chained hashes and writes `matrix:kv:block:*` and engine-hash mapping keys to Redis. |
| **Runtime Sidecar** | Memory KV Manager | Maintains authoritative per-pod `_blocks` state (with standardized-hash ref-counting) and streams snapshots + deltas over `POST /kvcache/routers/register`. |
| **Router Plugin** | `KVCacheAware` | Implements `framework.ScorePlugin`; coordinates tokenization/rendering, block hashing, backend lookup, freshness filtering, scoring, and Redis GC. |
| **Router Plugin** | `TokenBlockProcessor` | Chunks token sequences and computes standardized prefix-chained SHA-256 block hashes (including multimodal block keys). |
| **Router Plugin** | `TokenizerManager` | Resolves token IDs via dedicated tokenizer service, engine `/tokenize` (vLLM/SGLang), or vLLM `/render` for multimodal prompts. |
| **Router Plugin** | `KVBlockMemoryIndex` | Thread-safe in-memory index with forward/reverse maps, per-pod block caps, oldest-first eviction, and hourly GC. |
| **Router Plugin** | `kvEventSubscriber` | Reconciles datastore pods, maintains one long-lived HTTP stream per pod, handles heartbeats, idle timeouts, and backoff reconnects. |

---

## 2. Engine KV Events, Runtime Conversion & Dual Coordination Backends

This section explains the full indexing pipeline from engine event emission to router-side availability across both coordination backends (`redis` and `memory`).

### 2.1 Engine KV-Cache Events & Runtime Conversion

Inference engines emit three event types over ZMQ, which the Kthena Runtime sidecar subscribes to and dispatches asynchronously via `EventPublisher`:

| Event | vLLM Payload Fields | SGLang Payload Fields | Runtime Action |
| --- | --- | --- | --- |
| **`BlockStored`** | `block_hashes`, `parent_block_hash`, `token_ids`, `block_size`, `lora_id`, `extra_keys` (one entry per block, carrying media items, LoRA names, etc.) | `block_hashes`, `parent_block_hash`, `token_ids`, `block_size`, `lora_id`, `medium` | Resolve parent standardized hash, compute chained standardized hashes, record `engine_hash -> std_hash` mapping, and publish ownership (`stored`). |
| **`BlockRemoved`** | `block_hashes` | `block_hashes`, `medium` | Translate each `engine_hash` back to its `std_hash` via local/Redis mapping and remove ownership (`removed`). |
| **`AllBlocksCleared`** | *(none)* | *(none)* | Clear all indexed blocks owned by this pod for the model (`cleared`) and drop mappings. |

#### How the Runtime Converts `BlockStored` Events

Because each inference engine computes its own internal `block_hashes` (with engine-specific hash algorithms and salts), the sidecar translates them into router-compatible **standardized hashes** via `standardize_block_hashes`:

1. **Parent Hash Resolution**: If `parent_block_hash` is present, the sidecar resolves it to `parent_std_hash` using its in-memory `hash_mapping` (falling back to the Redis mapping key in Redis mode). If the parent is unknown (for example, an event missed before sidecar startup), the `BlockStored` event is skipped to avoid indexing a broken hash chain.
   - **SGLang Version Requirement**: Prefix-chained matching requires **SGLang v0.5.6 or later**. From v0.4.7.post1 through v0.5.5, SGLang emits `parent_block_hash = None` for the first page of every radix tree node (fixed in `sgl-project/sglang#13488`), which causes the sidecar to start a fresh chain at each node so only the first radix node of a prompt can match.
2. **Multimodal Key Extraction**: For each block, `multimodal_block_keys` extracts `(identifier, offset)` pairs from `extra_keys` (accepting both tagged `("mm", identifier, offset)` and untagged `(identifier, offset)` formats while ignoring non-media keys such as LoRA names or cache salts).
3. **Chained Standardization & Mapping**: `standardize_block_hashes` splits `token_ids` evenly across `engine_hashes`, computes the chained `std_hash` for each block (Section 3), and records `engine_hash -> std_hash` so subsequent continuations and `BlockRemoved` events can be translated cleanly.

Both coordination backends below expose the exact same ownership shape (`blockHash -> owner(podName.namespace) -> unixSeconds`) to the router's scoring path, so freshness filtering and scoring logic are completely shared.

---

### 2.2 Redis Mode (`indexMode: "redis"`, Default)

In Redis mode (`KV_EVENT_SYNC_MODE=redis` on the sidecar), Redis acts as the shared, authoritative block ownership matrix across all inference pods and router replicas.

#### Redis Data Structures

1. **Block Ownership Matrix (Redis Hash)** — read by routers, written by runtime sidecars:
   - **Key**: `matrix:kv:block:{model}@{std_hash}`
   - **Fields**: `{podName}.{namespace}` -> `"{unix_timestamp_seconds}"`
   - **Example**:
     ```text
     Key: "matrix:kv:block:deepseek-ai/DeepSeek-R1-Distill-Qwen-7B@4829103847192837461"
     Fields: {
       "vllm-pod-0.default": "1733192400",
       "vllm-pod-1.default": "1733192415"
     }
     ```
2. **Engine-to-Standardized Hash Mapping (Redis String, TTL = 24h / `86400s`)** — private to the runtime sidecar (routers never read these keys; they only query `matrix:kv:block:*`):
   - **vLLM Key**: `vllm:kv:block:{pod_identifier}@{engine_hash}` -> `"{std_hash}"`
   - **SGLang Key**: `sglang:kv:block:{pod_identifier}@{engine_hash}` -> `"{std_hash}"`
   - **Why this mapping is needed**: Engines only report their internal `engine_hash` in subsequent events, not the full token history:
     - On **`BlockRemoved`**, the engine sends only `block_hashes` (no `token_ids`), so the sidecar cannot recompute `std_hash` and must look it up to `HDEL` the pod from `matrix:kv:block:{model}@{std_hash}`.
     - On **`BlockStored`** continuations, the engine sends `parent_block_hash` as an `engine_hash`, which the sidecar must translate to `parent_std_hash` to continue the prefix hash chain.
   - **Why it is also stored in Redis (not just sidecar memory)**: During normal operation the sidecar reads from its in-memory `hash_mapping`. Persisting a copy in Redis (24h TTL) lets the sidecar recover if the **sidecar container restarts while the inference engine container keeps running** with its warm KV cache—the sidecar's `_get_std_hash` falls back to Redis and can still resolve `BlockRemoved` and `parent_block_hash` for pre-existing cached blocks.

#### Operations & Garbage Collection

- **Write Path (Sidecar)**:
  - `BlockStored`: Single Redis pipeline executing `SET` + `EXPIRE 86400` on mapping keys and `HSET` on matrix keys.
  - `BlockRemoved`: Resolves each `engine_hash` to `std_hash` and pipelines `HDEL` (matrix) + `DEL` (mapping).
  - `AllBlocksCleared`: Scans `matrix:kv:block:{model}@*` and removes the pod's field via `HDEL`.
- **Read Path (Router)**:
  - `queryRedisForBlocks` executes a single Redis pipeline of `HGETALL` commands for all prompt block hashes with a `5s` timeout.
- **Stale Field GC (Router)**:
  - A background goroutine runs every `1h` (`kvCacheGCInterval`) and executes a single `SCAN` with `COUNT 100` per tick (advancing a persistent cursor across `matrix:kv:block:*`), pipelining `HDEL` for any pod field whose timestamp is older than `24h` (`kvCacheFieldFreshDuration`). **Known limitation**: matrix keys themselves carry no Redis TTL, and because GC scans only ~100 keys per hour, stale fields from deleted pods can persist far longer than `24h` once the keyspace grows large.

---

### 2.3 Memory Mode (`indexMode: "memory"`)

Memory mode (`KV_EVENT_SYNC_MODE=memory` on the sidecar) eliminates the external Redis dependency and removes network latency from the scheduling hot path. Instead of writing to a central store, each runtime sidecar retains its pod's authoritative block set (`_blocks`) and streams snapshots and live deltas directly to every registered router replica over a long-lived HTTP NDJSON stream.

```mermaid
sequenceDiagram
    autonumber
    participant Pod as "Inference Pod<br/>(Kthena Runtime :9000)"
    participant Sub as "Router kvEventSubscriber"
    participant Idx as "Router KVBlockMemoryIndex"

    Note over Sub: Datastore Pod Added/Updated<br/>(or 10s periodic resync)
    Sub->>Pod: POST /kvcache/routers/register<br/>{"router_id": "ns/router-pod-0"}
    Note over Pod: Atomically snapshot _blocks<br/>& attach bounded delta queue (1024)
    Pod-->>Sub: HTTP 200 (NDJSON stream)<br/>Initial snapshot chunks (<= 4096 hashes/msg,<br/>preserving original per-block timestamps)
    Sub->>Idx: Apply(owner, snapshot)

    loop Live KV Mutations & Heartbeats
        Pod-->>Sub: NDJSON delta: {"model_name", "events": [stored/removed/cleared]}
        Sub->>Idx: Apply(owner, delta)<br/>(clamp ts <= now, enforce maxBlocksPerPod)
        Pod-->>Sub: Empty line heartbeat (every 10s when idle)
    end

    Note over Sub,Pod: Disconnect / 30s Idle Timeout / Pod IP or UID Change
    Sub->>Idx: RemoveOwner(owner)
    Note over Sub: Exponential backoff (1s -> 30s)<br/>New stream waits for old stream's done channel
    Sub->>Pod: Re-register POST /kvcache/routers/register
```

#### Key Design Properties of Memory Mode

1. **Pull-Initiated Streaming & Strict Attribution**:
   - The router initiates connections *outbound* to `http://{podIP}:{runtimePort}/kvcache/routers/register` (default `runtimePort: 9000`, `CheckRedirect` disabled, `DisableKeepAlives: true`) and exposes **no inbound push endpoint**.
   - Every event arriving on a stream is attributed strictly to the pod (`{podName}.{namespace}`) whose IP the router dialed—never trusting an owner field in the payload. If multiple running pods share the same IP, the subscriber skips them to prevent misattribution.
   - Each router identifies itself with `router_id` (`{POD_NAMESPACE}/{POD_NAME}` or hostname). Re-registering with the same `router_id` cleanly replaces the router's previous stream on the sidecar.

2. **Lossless Snapshot + Delta Handover**:
   - `MemoryKVCacheManager.open_stream` snapshots `_blocks` and registers the stream's `asyncio.Queue` atomically on the event loop, ensuring no KV mutation is missed or duplicated between snapshot and live deltas.
   - Initial snapshots carry per-block `timestamps` (chunked at `MAX_BLOCKS_PER_MESSAGE = 4096`) so original store times are preserved rather than re-stamped—keeping container-restart freshness filtering intact.

3. **Backpressure, Bounds & Fault Isolation**:
   - **Sidecar side**: Per-stream bounded queue (`STREAM_QUEUE_MAXSIZE = 1024`) ensures a slow router never blocks other routers or ZMQ ingestion; on overflow, the slow stream is closed and aborted (with `STREAM_ABORT_GRACE_SECONDS = 1s`), prompting the router to reconnect for a fresh snapshot. Concurrent streams per sidecar are capped at `MAX_ROUTER_STREAMS = 128`.
   - **Router side**: Idle streams with no data or heartbeat (`STREAM_HEARTBEAT_SECONDS = 10s`) for `30s` (`kvStreamIdleTimeout`) are closed. Each NDJSON line is capped at `4 MiB` (`kvStreamMaxLineBytes`). On stream end, `RemoveOwner(owner)` drops the pod's blocks immediately, and reconnection uses exponential backoff (`1s` to `30s`). When a pod's UID or IP changes, the replacement stream waits on the old stream's `done` channel before starting so teardown cannot delete newly streamed blocks.

4. **In-Memory Index Structure & Memory Cap (`KVBlockMemoryIndex`)**:
   - **Forward index**: `blocks[model][std_hash][owner] = unix_ts` for fast scoring lookups.
   - **Reverse index**: `ownerBlocks[{owner, model}][std_hash] = unix_ts` for fast `cleared`, pod removal, and eviction.
   - **Timestamp Clamping**: `clampStoreTime` caps incoming timestamps at router receive time (`now`) to bound future retention so a skewed or future timestamp cannot pin entries past the 24h GC window. Note that clamping is a retention bound rather than a restart-safety guarantee: if an old block is reported after a restart with a future timestamp, clamping replaces it with `now`, which still satisfies `now > startedAt` in `freshOwners`.
   - **Per-Pod Cap & Oldest-First Eviction**: `ownerTotals[owner]` is bounded by `maxBlocksPerPod` (default `1,048,576` = $2^{20}$ blocks, ~16.7M tokens at block size 16). At capacity, `evictOldestLocked` evicts the oldest 10% (`max(1, cap/10)`) across all models for that pod in a single pass.
   - **LoRA Known Limitation (Both Modes)**: Although `MemoryKVCacheManager._std_refs` reference-counts engine hashes per `(model, std_hash)` so overlapping prefixes are not removed prematurely on eviction, LoRA-aware KV routing is currently a **known limitation** in both Redis and memory modes:
     - The runtime sidecar indexes every block under `state.model_name` (the base model) and ignores `lora_id`.
     - For LoRA requests, the router queries the index with `UpstreamModel` set to the LoRA adapter name, so LoRA requests never match and always score `0`.
     - Conversely, blocks cached by LoRA requests are indexed under the base model with an adapter-agnostic hash even though vLLM keys them by LoRA adapter name, so base-model requests can match LoRA-cached blocks as false hits.
   - **Hourly GC**: `runGC` sweeps entries older than `24h` every `1h`, pruning emptied inner maps.

### 2.4 Redis Mode vs. Memory Mode Comparison

| Dimension | Redis Mode (`indexMode: redis`) | Memory Mode (`indexMode: memory`) |
| --- | --- | --- |
| **External Dependency** | Requires Redis deployment & HA management | None (direct router <-> sidecar HTTP streams) |
| **Scheduling Lookup Latency** | 1 pipelined Redis network RTT (5s timeout) | Sub-millisecond local Go map read (`RLock`) |
| **Multi-Router Scaling** | Shared central index; sidecar writes once | Each router holds its own index; sidecar fans out up to 128 streams |
| **Router Memory Footprint** | Minimal (index lives in Redis) | Bounded by `pods × maxBlocksPerPod` (default cap 1Mi blocks/pod) |
| **Pod / Sidecar Disconnect** | Entries persist until `BlockRemoved`, restart freshness filter, or incremental hourly `SCAN` GC (~100 matrix keys/hour; matrix keys have no TTL) | Blocks dropped immediately on stream close; resynced via full snapshot on reconnect |
| **Sidecar State** | Stateless cache + Redis mapping keys (24h TTL) | Authoritative `_blocks` + `_std_refs` in sidecar memory |
| **Best Fit** | Large router fleets, memory-constrained routers, or existing shared Redis | Low-latency routing, simpler operations without Redis |

---

## 3. Standardized Prefix-Chained Block Hashing

### 3.1 Why Prefix Chaining and Standardization Matter

Two design lessons from iterative production testing shaped the current hashing scheme:

1. **Why prefix chaining is mandatory**: In an autoregressive transformer with causal attention, the KV tensors for token block $B_i$ depend on *every preceding token* in blocks $B_0, B_1, \dots, B_{i-1}$. If two prompts share an identical 16-token chunk at Block 2 but differ at Block 0, their Block 2 KV caches are completely incompatible. Hashing blocks independently can match Block 2 falsely; **chaining each block's hash to its parent block's hash** guarantees that two blocks share a hash if and only if their entire prefix from Block 0 is identical—matching how vLLM and SGLang prefix caches work internally.
2. **Why a standardized hash is needed**: vLLM, SGLang, and different engine versions use different internal block-hash algorithms and salts. Rather than coupling the router to engine-internal hashing, both the **Go router** (`computeStandardizedHashWithParent`) and the **Python runtime sidecar** (`compute_standardized_hash`) run the **exact same SHA-256 algorithm** over the token IDs, parent standardized hash, and multimodal keys.

### 3.2 Block Chunking & Chaining Flow

```mermaid
flowchart LR
    T["Token Sequence<br/>(with MM placeholders)<br/>capped at maxBlocksToMatch"] --> C0["Chunk 0<br/>(16 tokens)"]
    T --> C1["Chunk 1<br/>(16 tokens)"]
    T --> C2["Chunk 2<br/>(16 tokens + MM item)"]
    T --> C3["Chunk 3<br/>(short tail: 7 tokens)"]

    C0 --> H0["H0 = SHA256(tokens_0)<br/>(no parent)"]
    H0 -- "parentHash = H0" --> H1["H1 = SHA256(H0 || tokens_1)"]
    H1 -- "parentHash = H1" --> H2["H2 = SHA256(H1 || tokens_2 || mm_keys_2)"]
    C3 -. "short tail (< blockSize):<br/>hashed without parent" .-> H3["H3 = SHA256(tokens_3)"]
```

- **Chunking**: Tokens are divided into fixed-size chunks of `blockSizeToHash` (default `16`), up to `maxBlocksToMatch` (default `128`).
- **Root Block (`i == 0`)**: Hashed with `parentHash = nil`.
- **Full Continuation Blocks (`i > 0` and `len(chunk) == blockSize`)**: Hashed with `parentHash = &hashes[i-1]`.
- **Short Trailing Chunk (`len(chunk) < blockSize`)**: Engines only cache full blocks. A partial trailing chunk is hashed **without** `parentHash` so its byte input can never collide with a full cached block.

### 3.3 Exact Binary Layout (Go & Python Must Stay Identical)

Every block hash is computed by feeding the following big-endian byte sequence into SHA-256:

| Order | Field | Encoding | Condition |
| --- | --- | --- | --- |
| 1 | `parentHash` | `uint64` (8 bytes, big-endian) | Included when `parentHash != nil` (full blocks with `i > 0`). |
| 2 | `tokenIds` | Repeated `uint32` (4 bytes each, big-endian) | Always included for every token in the chunk. |
| 3 | `mmKeys` (per overlapping media item, sorted by offset) | `uint32(len(identifier))` (4 bytes, big-endian)<br/>+ UTF-8 `identifier` bytes<br/>+ `int64(item.Offset - blockStart)` (8 bytes, big-endian, signed) | Included for every media item whose placeholder span `[offset, offset+length)` overlaps `[blockStart, blockEnd)`. Offset is negative if the media item started in an earlier block. |

The first 8 bytes of the SHA-256 digest are interpreted as a big-endian `uint64` and masked with `0x7FFFFFFFFFFFFFFF` (clearing the MSB) to yield a **63-bit positive integer** safe for Redis, JSON, and signed 64-bit integer storage.

---

## 4. Tokenization & Multimodal Prompt Rendering

For KV-cache matching to work, the router must reproduce the **exact token IDs** that the inference engine creates after applying chat templates, special tokens, and—on the multimodal `/render` path—additional request fields such as tool definitions and multimodal placeholder expansion. A mismatch of even a single leading token invalidates the entire prefix hash chain.

`TokenizerManager` handles this through two distinct paths depending on whether the prompt contains multimodal inputs (`ctx.Prompt.HasMultiModal()`).

```mermaid
flowchart TD
    Start["Prompt enters KVCacheAware.Score"]
    Memo{"ctx.KVCacheBlockHashesComputed?"}
    Reuse["Reuse cached ctx.KVCacheBlockHashes"]
    MM{"ctx.Prompt.HasMultiModal()?"}

    %% Text / Text-only Chat path
    SvcEnabledText{"tokenizerService.enabled?"}
    SvcTok["Call Dedicated Tokenizer Service<br/>(vLLM-compatible /tokenize)"]
    SvcTokOK{"Success?"}
    FallbackText{"fallbackToEngine?"}
    EngTok["Select first constructible pod from random start<br/>(vLLM :8000 / SGLang :30000)<br/>POST /tokenize (no HTTP failover)"]

    %% Multimodal path
    SvcEnabledMM{"tokenizerService.enabled?"}
    RemoteMedia{"referencesRemoteMedia(prompt)?<br/>(non-data: URL in media part)"}
    FallbackRemote{"fallbackToEngine?"}
    SvcRender["Call Tokenizer Service<br/>/v1/{api}/render (mm_payload=none)"]
    SvcRenderOK{"Success?"}
    FallbackMM{"fallbackToEngine &&<br/>ctx not canceled?"}
    VLLMRender["Pick random vLLM pod<br/>/v1/{api}/render (mm_payload=none)"]

    Hash["MultiModalTokensToBlockHashes<br/>(Prefix-Chained SHA-256)"]
    Fail["Record tokenize error metric<br/>Return nil (fail-open)"]

    Start --> Memo
    Memo -- "Yes" --> Reuse
    Memo -- "No" --> MM

    MM -- "No (Text / Text-only Chat)" --> SvcEnabledText
    SvcEnabledText -- "Yes" --> SvcTok
    SvcTok --> SvcTokOK
    SvcTokOK -- "Yes" --> Hash
    SvcTokOK -- "No" --> FallbackText
    FallbackText -- "Yes" --> EngTok
    FallbackText -- "No" --> Fail
    SvcEnabledText -- "No" --> EngTok
    EngTok -- "Success" --> Hash
    EngTok -- "No usable pod or HTTP failed" --> Fail

    MM -- "Yes (Multimodal)" --> SvcEnabledMM
    SvcEnabledMM -- "Yes" --> RemoteMedia
    RemoteMedia -- "No (inline data: URLs only)" --> SvcRender
    RemoteMedia -- "Yes (keep remote fetches off service)" --> FallbackRemote
    FallbackRemote -- "Yes" --> VLLMRender
    FallbackRemote -- "No" --> Fail
    SvcRender --> SvcRenderOK
    SvcRenderOK -- "Yes" --> Hash
    SvcRenderOK -- "No" --> FallbackMM
    FallbackMM -- "Yes" --> VLLMRender
    FallbackMM -- "No" --> Fail
    SvcEnabledMM -- "No" --> VLLMRender
    VLLMRender -- "Success" --> Hash
    VLLMRender -- "Failed" --> Fail
```

### 4.1 Text and Text-Only Chat Tokenization (`TokenizePrompt`)

1. **Dedicated Tokenizer Service (Optional)**:
   - Configured via `tokenizerService.enabled: true` and `tokenizerService.endpoint` (e.g., `http://127.0.0.1:8100` as a router sidecar or a standalone Kubernetes Service).
   - Offloads CPU tokenization from GPU inference pods and avoids extra load on backend engines.
   - `TokenizerManager` caches one vLLM-compatible remote tokenizer per model (`serviceTokenizers`), all sharing a single `retryablehttp.Client` connection pool.
   - If the tokenizer service is unreachable or does not have a tokenizer loaded for the requested model, `fallbackToEngine` (default `true`) automatically falls back to engine-side tokenization.

2. **Engine-Side Remote Tokenization (Default / Fallback)**:
   - Picks a random starting index across candidate pods and wraps around only during tokenizer construction (`newEngineTokenizer`), skipping pods with nil state, unsupported engines, or invalid ports. Once a pod is selected, `TokenizePrompt` sends the HTTP `/tokenize` request to that single pod without failing over to other pods on an HTTP error—if the call fails, KV-cache scoring is skipped even if other pods are healthy.
   - Detects each pod's inference engine (`vllm` or `sglang`) from `PodInfo` and routes to the corresponding port (`vllmTokenizerPort`, default `8000`; `sglangTokenizerPort`, default `30000`) via engine-specific adapters.
   - Sends only minimal fields on the text `/tokenize` path: raw completions send `model`, `prompt`, and `add_special_tokens`; chat completions send `model`, `messages`, `add_special_tokens`, and (for vLLM) `add_generation_prompt`, plus `tools` when a Chat Completions request sets them. **Known limitation**: other prompt-shaping fields such as `chat_template_kwargs` or `instructions` are not forwarded on the text path, and neither are `tools` for SGLang or for the Responses and Messages APIs, whose tools have other formats (only the multimodal `/render` path forwards the full original request), so text-only requests that set them produce tokens that diverge from the engine's and miss the prefix chain.
   - With the vLLM flag `--exclude-tools-when-tool-choice-none` (off by default), the engine renders a Chat Completions request with `tool_choice: "none"` without its tools. `/tokenize` has no `tool_choice` field and still renders them, so these requests miss the prefix chain.
   - If every candidate pod uses an unsupported engine, emits an unsupported-engine Prometheus metric and fails open.

### 4.2 Multimodal Prompt Rendering (`RenderPrompt`)

For multimodal prompts (images, audio, or video), calling `/tokenize` is insufficient because inference engines expand each media item into a sequence of placeholder tokens and key the overlapping KV blocks by a media identifier and relative offset.

- **API-Specific Render Endpoints**: When `ctx.Prompt.HasMultiModal()` is true, `TokenizerManager.RenderPrompt` forwards the original request payload (preserving `tools`, `instructions`, `chat_template_kwargs`, `mm_processor_kwargs`, etc.) with `mm_payload: "none"` to the matching vLLM render endpoint:

  | API | Render Endpoint |
  | --- | --- |
  | Chat Completions | `/v1/chat/completions/render` |
  | Responses API | `/v1/responses/render` |
  | Anthropic Messages API | `/v1/messages/render` |

- **Lightweight Response**: Setting `mm_payload: "none"` instructs vLLM to omit processed media tensors and return only `token_ids` along with `features.mm_hashes` and `features.mm_placeholders` (`{offset, length}`), which are parsed into offset-sorted `MultiModalPlaceholder` records.
- **Remote Media Isolation (`referencesRemoteMedia`)**: Even when `tokenizerService.enabled` is `true`, the router recursively inspects prompt fields (`messages`, `input`, `system`) for non-`data:` remote URLs (`image_url`, `audio_url`, `video_url`, `input_image`, and Anthropic `image` parts with `source.type == "url"`). Prompts referencing remote media never call the dedicated tokenizer service (preventing external URL fetches from executing inside the shared service): when `fallbackToEngine` is `true`, they are rendered directly on a vLLM pod; when `fallbackToEngine` is `false`, `RenderPrompt` rejects them without calling either endpoint and KV-cache scoring is skipped.
- **Cancellation & Timeout**: Render calls inherit `ctx.RequestContext` (aborting immediately if the client disconnects) and are bounded by `renderTimeout = 10s`.

---

## 5. Freshness Filtering, Scoring Algorithm & Context Memoization

### 5.1 Container-Restart Freshness Filter

If an inference engine container crashes and restarts inside the same Pod, its GPU KV cache is empty even though its pod identifier (`{podName}.{namespace}`) has not changed and stale ownership records may still exist in Redis or an in-flight snapshot.

To prevent routing to an empty cache:

1. `ownerStartTimes` reads `podLastContainerStartUnix` for every candidate pod (the newest `Running.StartedAt` across the pod's containers). Pod Readiness is deliberately **not** used because transient probe failures do not clear GPU KV cache.
2. `freshOwners` drops any block ownership entry whose `written <= startedAt` (both sides are truncated to Unix seconds, so same-second writes are conservatively dropped).

### 5.2 Candidate Filtering & Consecutive Prefix Scoring

```mermaid
flowchart LR
    Q["Block Ownership Hits<br/>(from Redis or Memory Index)"] --> F1["freshOwners()<br/>Drop entries written <= container StartedAt"]
    F1 --> F2["Filter to Current<br/>Candidate Pods<br/>({podName}.{namespace})"]
    F2 --> S["calculatePodScores()<br/>Single-Pass Consecutive Prefix Match"]
    S --> Out["Per-Pod Score [0, 100]<br/>+ longestMatch metric"]
```

`calculatePodScores` evaluates prompt block hashes $H_0, H_1, \dots, H_{n-1}$ sequentially without allocating per-block intersection sets:

1. **First Block Gate**: Look up pods owning $H_0$. If none exist, return empty scores immediately (all pods effectively score `0`). Initialize `podScores[pod] = 1` for each pod holding $H_0$.
2. **Consecutive Advancement**: For each block index $i = 1 \dots n-1$:
   - If $H_i$ has no owners, terminate early.
   - For each pod owning $H_i$: if `podScores[pod] == i` (meaning it matched every block $0 \dots i-1$), increment `podScores[pod]` to $i+1$.
   - If zero pods advance at block $i$, terminate early.
3. **Score Normalization**: For each matched pod with consecutive match length $m$:
   $$\text{score} = \left\lfloor \frac{m}{n} \times 100 \right\rfloor \in [0, 100]$$
   The longest match length across all candidates ($m_{\max} / n$) is recorded in `kthena_router_kvcache_aware_match_ratio`.

### 5.3 Request-Scoped Block Hash Memoization

`KVCacheAware.Score` caches computed block hashes on `framework.Context` (`ctx.KVCacheBlockHashes` and `ctx.KVCacheBlockHashesComputed`). If the scheduler invokes `Score` more than once for the same request (for example, PD scheduling scores decode and prefill pods separately), tokenization/rendering and SHA-256 hashing are skipped on subsequent calls.

---

## 6. Configuration Reference

### 6.1 Router Plugin Arguments (`KVCacheAwareArgs`)

| Parameter | Type | Default | Applies To | Description |
| --- | --- | --- | --- | --- |
| `blockSizeToHash` | `int` | `16` | Both | Number of tokens per block; must match the inference engine's KV block size. |
| `maxBlocksToMatch` | `int` | `128` | Both | Maximum number of leading blocks hashed and queried per request. |
| `indexMode` | `string` | `"redis"` | Both | Coordination backend: `"redis"` or `"memory"`. Invalid values fail router startup. |
| `runtimePort` | `int` | `9000` | Memory | HTTP port of the Kthena Runtime sidecar serving `/kvcache/routers/register`. Must be in `[1, 65535]`. |
| `maxBlocksPerPod` | `int` | `1048576` | Memory | Per-pod cap on indexed blocks across all models in router memory; evicts oldest 10% when reached. |
| `vllmTokenizerPort` | `int` | `8000` | Both | Port used for vLLM `/tokenize` and `/render` calls. |
| `sglangTokenizerPort` | `int` | `30000` | Both | Port used for SGLang `/tokenize` calls. |
| `tokenizerService.enabled` | `bool` | `false` | Both | Enable routing tokenization (and inline-media rendering) through a dedicated tokenizer service. |
| `tokenizerService.endpoint` | `string` | `""` | Both | Base URL of the dedicated tokenizer service (e.g., `http://127.0.0.1:8100`). |
| `tokenizerService.fallbackToEngine` | `*bool` | `true` | Both | Fall back to backend engine pods if the tokenizer service fails or lacks the model's tokenizer. |

### 6.2 Runtime Sidecar Environment Variable

| Environment Variable | Values | Default | Description |
| --- | --- | --- | --- |
| `KV_EVENT_SYNC_MODE` | `redis`, `memory` | `redis` | Selects whether Kthena Runtime writes KV events to Redis or streams them via `MemoryKVCacheManager`. Must match router `indexMode`. |

### 6.3 Example Router Configurations

**Redis Mode with Dedicated Tokenizer Service:**

```yaml
scheduler:
  pluginConfig:
    - name: kvcache-aware
      args:
        indexMode: redis
        blockSizeToHash: 16
        maxBlocksToMatch: 128
        tokenizerService:
          enabled: true
          endpoint: "http://127.0.0.1:8100"
          fallbackToEngine: true
  plugins:
    Score:
      enabled:
        - name: kvcache-aware
          weight: 50
        - name: least-request
          weight: 50
```

**Memory Mode (No Redis Required):**

```yaml
scheduler:
  pluginConfig:
    - name: kvcache-aware
      args:
        indexMode: memory
        runtimePort: 9000
        maxBlocksPerPod: 1048576
        blockSizeToHash: 16
        maxBlocksToMatch: 128
  plugins:
    Score:
      enabled:
        - name: kvcache-aware
          weight: 50
        - name: least-request
          weight: 50
```

---

## 7. Observability & Fail-Open Behavior

### 7.1 Prometheus Metrics

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kthena_router_kvcache_aware_match_ratio` | Histogram | `model` | Fraction of prompt blocks matched by the best candidate pod (`0` = miss, `1` = full prefix hit). |
| `kthena_router_kvcache_aware_tokenize_duration_seconds` | Histogram | `model` | Latency spent tokenizing or rendering the prompt. |
| `kthena_router_kvcache_aware_redis_duration_seconds` | Histogram | `model` | Latency spent querying the block index backend during scoring. |
| `kthena_router_kvcache_aware_errors_total` | Counter | `model`, `stage` | Count of aborted match attempts by failing stage (`tokenize` or `redis`). |

Additionally, `TokenizerManager` emits an unsupported-engine failure metric when all candidate pods run an engine without a registered tokenizer adapter.

### 7.2 Fail-Open Behavior (Graceful Degradation)

`kvcache-aware` is designed to **fail open**—errors in cache metadata lookup or tokenization never fail the inference request itself, because returning `nil` lets the remaining enabled score plugins (such as `least-request` or `least-latency`) select a pod:

- **Empty prompt / missing model**: Returns `nil` immediately.
- **Tokenization or render failure**: Records `stage="tokenize"` error metric and returns `nil`.
- **Redis unreachable / timeout (`5s`) / uninitialized index**: Records `stage="redis"` error metric and returns `nil`.
- **Pod without runtime sidecar in memory mode**: Reconnects quietly with exponential backoff (`1s`–`30s`) at verbose log level (`V(4)`), leaving other pods unaffected.

**Latency note (fail-open vs. non-blocking)**: Failing open is *not* non-blocking. `RunScorePlugins` invokes `Score` synchronously on the request path, and `Score` waits for tokenization/rendering (up to `10s`) and the Redis lookup (up to `5s`) before returning `nil` on failure. An unreachable tokenizer service or Redis backend can therefore add seconds of scheduling latency until its timeout fires.

---

## 8. Future Enhancements

- **SGLang Multimodal Rendering**: Extend `RenderPrompt` beyond vLLM once SGLang exposes an equivalent prompt-rendering API with multimodal placeholder metadata.
- **LoRA-Aware Block Indexing and Hashing**: Currently a known limitation in both Redis and memory modes—the sidecar indexes all blocks under the base model name while ignoring `lora_id`, so LoRA requests (queried under the adapter name) always score `0` and base-model requests can falsely hit LoRA-cached blocks. Keying indexed blocks by adapter identity (or incorporating adapter identity into the standardized hash and aligning the lookup model name) is needed to support LoRA workloads accurately.
- **Text-Path Prompt-Shaping Fields**: Forward `chat_template_kwargs` and related prompt-shaping fields on the text `/tokenize` path, and `tools` for SGLang and for the Responses and Messages APIs (or route such text requests through `/render`), so text-only requests using them align with engine tokenization.
- **Faster Redis Matrix GC**: Add key-level TTL renewal or scan more aggressively per GC tick so stale Redis matrix fields from deleted pods are reclaimed predictably at scale.
- **Incremental Memory-Index GC**: The hourly memory-index GC currently holds the write lock for a full in-memory map sweep (milliseconds at typical scale). If router memory indexes ever grow to tens of millions of entries, this can be evolved to an incremental or sharded sweep.
