# Copyright The Volcano Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import logging
from functools import partial
from datetime import datetime, timezone
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import msgspec
from redis.exceptions import ConnectionError as RedisConnectionError
import pytest

from kthena.runtime.events import (
    EventPublisher,
    EventType,
    SGLangEventData,
    SGLangBlockStoredEvent,
    SGLangBlockRemovedEvent,
    SGLangAllBlocksClearedEvent,
)
from kthena.runtime.kv_cache_manager import (
    SGLangKVCacheEventHandler,
    SGLangKVCacheRedisManager,
    MAPPING_KEY_TTL_SECONDS,
    VLLMKVCacheRedisManager,
    compute_standardized_hash,
)
from kthena.runtime.memory_kv_manager import MemoryKVCacheManager
from kthena.runtime.redis_client import RedisClient
from kthena.runtime.sglang_zmq_subscriber import SGLangZMQSubscriber


class _FakePipeline:
    """Captures every call so tests can assert what was written to Redis.

    scard_results holds the values returned for scard calls, in order. When it
    runs out, scard returns 0 (no engine hash left for that block).
    """

    def __init__(self, scard_results=None):
        self.calls = []
        self.scard_results = list(scard_results or [])
        self._executed = 0

    def set(self, key, value):
        self.calls.append(("set", key, value))

    def expire(self, key, ttl):
        self.calls.append(("expire", key, ttl))

    def hset(self, key, field, value):
        self.calls.append(("hset", key, field, value))

    def hdel(self, key, field):
        self.calls.append(("hdel", key, field))

    def delete(self, key):
        self.calls.append(("delete", key))

    def exists(self, key):
        self.calls.append(("exists", key))

    def sadd(self, key, member):
        self.calls.append(("sadd", key, member))

    def srem(self, key, member):
        self.calls.append(("srem", key, member))

    def scard(self, key):
        self.calls.append(("scard", key))

    async def execute(self):
        # Like a real pipeline, return results only for the calls queued since
        # the last execute.
        pending = self.calls[self._executed:]
        self._executed = len(self.calls)
        results = []
        for call in pending:
            if call[0] == "scard":
                results.append(self.scard_results.pop(0) if self.scard_results else 0)
            else:
                results.append(1)
        return results


class _FakeRedisConn:
    def __init__(self, pipeline: _FakePipeline, get_results=None):
        self._pipeline = pipeline
        self._get_results = get_results or {}

    def pipeline(self):
        return self._pipeline

    async def get(self, key):
        return self._get_results.get(key)


def _make_redis_client(pipeline: _FakePipeline, keys_result=None, get_results=None):
    """Build a mock RedisClient compatible with kv_cache_manager."""
    conn = _FakeRedisConn(pipeline, get_results=get_results)
    client = MagicMock()
    client.get_connection = AsyncMock(return_value=conn)
    client.scan_keys = AsyncMock(return_value=keys_result or [])

    async def _run_once(operation, *args, **kwargs):
        return await operation(*args, **kwargs)

    # Removals go through the retry helper; run the operation once here.
    client._execute_with_retry = AsyncMock(side_effect=_run_once)
    return client


@pytest.mark.asyncio
async def test_block_stored_writes_matrix_and_mapping_keys():
    pipeline = _FakePipeline()
    redis_client = _make_redis_client(pipeline)
    manager = SGLangKVCacheRedisManager(redis_client=redis_client)
    handler = SGLangKVCacheEventHandler(kv_manager=manager)

    token_ids = list(range(32))  # 2 blocks of 16
    sglang_block_hashes = [111, 222]
    expected_std_hashes = [6473494984593326032, 8529154092578337085]

    event_data = SGLangEventData(
        event_type=EventType.SGLANG_BLOCK_STORED,
        timestamp=datetime.now(timezone.utc),
        model_name="qwen",
        pod_identifier="pod-1",
        attn_dp_rank=0,
        sglang_event=SGLangBlockStoredEvent(
            block_hashes=sglang_block_hashes,
            parent_block_hash=None,
            token_ids=token_ids,
            block_size=16,
            lora_id=None,
            medium="GPU",
        ),
    )

    await handler.handle(event_data)

    # Mapping keys written under the SGLang namespace, not vLLM's.
    set_calls = [c for c in pipeline.calls if c[0] == "set"]
    assert len(set_calls) == 2
    for (_, key, value), sglang_hash, std_hash in zip(
        set_calls, sglang_block_hashes, expected_std_hashes
    ):
        assert key == f"sglang:kv:block:pod-1@{sglang_hash}"
        assert value == str(std_hash)

    # The per-pod key is the durable fallback after a sidecar restart.
    ttl_by_key = {c[1]: c[2] for c in pipeline.calls if c[0] == "expire"}
    assert ttl_by_key == {
        "sglang:kv:block:pod-1@111": MAPPING_KEY_TTL_SECONDS,
        "sglang:kv:block:pod-1@222": MAPPING_KEY_TTL_SECONDS,
        "sglang:kv:ref:pod-1@6473494984593326032": MAPPING_KEY_TTL_SECONDS,
        "sglang:kv:ref:pod-1@8529154092578337085": MAPPING_KEY_TTL_SECONDS,
    }
    # Pod registered against each matrix block (engine-agnostic namespace).
    hset_calls = [c for c in pipeline.calls if c[0] == "hset"]
    assert len(hset_calls) == 2
    for (_, key, field, _), std_hash in zip(hset_calls, expected_std_hashes):
        assert key == f"matrix:kv:block:qwen@{std_hash}"
        assert field == "pod-1"

    # Each engine hash is recorded under its standardized hash for this pod.
    sadd_calls = [c for c in pipeline.calls if c[0] == "sadd"]
    assert sadd_calls == [
        ("sadd", f"sglang:kv:ref:pod-1@{std_hash}", str(sglang_hash))
        for sglang_hash, std_hash in zip(sglang_block_hashes, expected_std_hashes)
    ]


@pytest.mark.asyncio
@pytest.mark.parametrize("parent_source", ["local", "redis", "unknown"])
async def test_redis_block_stored_parent(parent_source, caplog):
    pipeline = _FakePipeline()
    manager = SGLangKVCacheRedisManager(_make_redis_client(pipeline))

    async def store(block_hashes, token_ids, parent=None):
        subscriber = SGLangZMQSubscriber("pod-1", "qwen")
        subscriber.event_publisher = EventPublisher()
        subscriber.event_publisher.subscribe(EventType.SGLANG_BLOCK_STORED, SGLangKVCacheEventHandler(manager))
        event = ["BlockStored", block_hashes, parent, token_ids, 16, None, "GPU"]
        await subscriber._process_message(msgspec.msgpack.encode([1.0, [event], 0]), "pod-1", "qwen")

    await store([111, 0], list(range(32)))

    if parent_source == "redis":
        # A restarted sidecar can recover only the mappings written by the first event.
        persisted = {call[1]: call[2] for call in pipeline.calls if call[0] == "set"}
        manager = SGLangKVCacheRedisManager(_make_redis_client(pipeline, get_results=persisted))
    pipeline.calls.clear()
    parent = 999 if parent_source == "unknown" else 0
    await store([333], list(range(32, 48)), parent)

    if parent_source == "unknown":
        assert 333 not in manager.hash_mapping
        assert pipeline.calls == []
        assert "unknown parent" in caplog.text
    else:
        third = 7004526854457690277  # third block of the Go/Python golden vector
        assert manager.hash_mapping[333] == third
        assert ("set", "sglang:kv:block:pod-1@333", str(third)) in pipeline.calls
        assert [c[:3] for c in pipeline.calls if c[0] == "hset"] == [
            ("hset", f"matrix:kv:block:qwen@{third}", "pod-1")]


@pytest.mark.asyncio
async def test_block_removed_uses_in_memory_mapping():
    pipeline = _FakePipeline()
    redis_client = _make_redis_client(pipeline)
    manager = SGLangKVCacheRedisManager(redis_client=redis_client)

    # Pre-populate the mapping (would normally come from a previous BlockStored).
    manager.hash_mapping[111] = 999
    manager.hash_mapping[222] = 888

    handler = SGLangKVCacheEventHandler(kv_manager=manager)
    event_data = SGLangEventData(
        event_type=EventType.SGLANG_BLOCK_REMOVED,
        timestamp=datetime.now(timezone.utc),
        model_name="qwen",
        pod_identifier="pod-1",
        attn_dp_rank=None,
        sglang_event=SGLangBlockRemovedEvent(
            block_hashes=[111, 222], medium="DISK"
        ),
    )

    await handler.handle(event_data)

    hdel_calls = [c for c in pipeline.calls if c[0] == "hdel"]
    delete_calls = [c for c in pipeline.calls if c[0] == "delete"]
    assert {(c[1], c[2]) for c in hdel_calls} == {
        ("matrix:kv:block:qwen@999", "pod-1"),
        ("matrix:kv:block:qwen@888", "pod-1"),
    }
    assert {c[1] for c in delete_calls} == {
        "sglang:kv:block:pod-1@111",
        "sglang:kv:block:pod-1@222",
    }


@pytest.mark.asyncio
async def test_block_removed_keeps_pod_while_same_tokens_are_cached():
    # Same tokens under two LoRA adapters: two engine hashes, one
    # standardized hash. Evicting one copy must keep the pod in the matrix.
    pipeline = _FakePipeline(scard_results=[1])
    manager = VLLMKVCacheRedisManager(redis_client=_make_redis_client(pipeline))
    manager.hash_mapping[111] = 999
    manager.hash_mapping[222] = 999

    assert await manager.remove_blocks("qwen", [111], "pod-1") == 1
    assert ("srem", "vllm:kv:ref:pod-1@999", "111") in pipeline.calls
    assert ("delete", "vllm:kv:block:pod-1@111") in pipeline.calls
    assert [c for c in pipeline.calls if c[0] == "hdel"] == []

    # The last copy is gone, so now the pod leaves the matrix.
    assert await manager.remove_blocks("qwen", [222], "pod-1") == 1
    assert [c for c in pipeline.calls if c[0] == "hdel"] == [
        ("hdel", "matrix:kv:block:qwen@999", "pod-1"),
    ]


@pytest.mark.asyncio
async def test_block_removed_drops_shared_block_once_when_both_copies_go():
    pipeline = _FakePipeline(scard_results=[1, 0])
    manager = VLLMKVCacheRedisManager(redis_client=_make_redis_client(pipeline))
    manager.hash_mapping[111] = 999
    manager.hash_mapping[222] = 999

    assert await manager.remove_blocks("qwen", [111, 222], "pod-1") == 2
    assert [c for c in pipeline.calls if c[0] == "hdel"] == [
        ("hdel", "matrix:kv:block:qwen@999", "pod-1"),
    ]


@pytest.mark.asyncio
async def test_all_blocks_cleared_clears_pod_from_matrix():
    pipeline = _FakePipeline()
    matrix_keys = ["matrix:kv:block:qwen@1", "matrix:kv:block:qwen@2"]
    mapping_keys = ["sglang:kv:block:pod-1@111", "sglang:kv:block:pod-1@222"]
    ref_keys = ["sglang:kv:ref:pod-1@1", "sglang:kv:ref:pod-1@2"]
    redis_client = _make_redis_client(
        pipeline,
        keys_result=matrix_keys + mapping_keys + ref_keys,
    )

    # `scan_keys()` is called three times (matrix, mapping, then ref). Stub it to
    # return each set in order.
    redis_client.scan_keys = AsyncMock(side_effect=[matrix_keys, mapping_keys, ref_keys])

    manager = SGLangKVCacheRedisManager(redis_client=redis_client)
    handler = SGLangKVCacheEventHandler(kv_manager=manager)
    event_data = SGLangEventData(
        event_type=EventType.SGLANG_ALL_BLOCKS_CLEARED,
        timestamp=datetime.now(timezone.utc),
        model_name="qwen",
        pod_identifier="pod-1",
        attn_dp_rank=None,
        sglang_event=SGLangAllBlocksClearedEvent(),
    )

    await handler.handle(event_data)

    hdel_calls = [c for c in pipeline.calls if c[0] == "hdel"]
    delete_calls = [c for c in pipeline.calls if c[0] == "delete"]
    assert {(c[1], c[2]) for c in hdel_calls} == {
        ("matrix:kv:block:qwen@1", "pod-1"),
        ("matrix:kv:block:qwen@2", "pod-1"),
    }
    assert {c[1] for c in delete_calls} == set(mapping_keys + ref_keys)


def test_sglang_and_vllm_managers_use_distinct_namespaces():
    """Regression: a shared Redis must keep engine namespaces separated."""
    assert VLLMKVCacheRedisManager.MAPPING_KEY_PREFIX == "vllm:kv:block"
    assert SGLangKVCacheRedisManager.MAPPING_KEY_PREFIX == "sglang:kv:block"
    assert (
        VLLMKVCacheRedisManager.MAPPING_KEY_PREFIX
        != SGLangKVCacheRedisManager.MAPPING_KEY_PREFIX
    )
    assert VLLMKVCacheRedisManager.REF_KEY_PREFIX == "vllm:kv:ref"
    assert SGLangKVCacheRedisManager.REF_KEY_PREFIX == "sglang:kv:ref"


class _FakeScanClient:
    """Serves SCAN batches and records the cursors it was called with."""

    def __init__(self, batches):
        self._batches = list(batches)
        self.cursors = []

    async def scan(self, cursor=0, match=None, count=None):
        self.cursors.append(cursor)
        return self._batches.pop(0)


def _make_scanning_redis_client(batches):
    from kthena.runtime.redis_client import RedisClient

    client = RedisClient()
    client._client = _FakeScanClient(batches)
    client._connected = True
    return client


@pytest.mark.asyncio
async def test_scan_keys_walks_cursor_until_exhausted():
    """A single SCAN round only covers part of the keyspace, so it must be followed."""
    client = _make_scanning_redis_client(
        [(7, ["matrix:kv:block:qwen@1"]), (0, ["matrix:kv:block:qwen@2"])]
    )

    keys = await client.scan_keys("matrix:kv:block:qwen@*")

    assert keys == ["matrix:kv:block:qwen@1", "matrix:kv:block:qwen@2"]
    assert client._client.cursors == [0, 7]


@pytest.mark.asyncio
async def test_scan_keys_dedupes_repeated_keys():
    """SCAN may report the same key in more than one round."""
    client = _make_scanning_redis_client(
        [(3, ["matrix:kv:block:qwen@1"]), (0, ["matrix:kv:block:qwen@1"])]
    )

    assert await client.scan_keys("matrix:kv:block:qwen@*") == ["matrix:kv:block:qwen@1"]


@pytest.mark.asyncio
async def test_scan_keys_returns_empty_on_redis_error():
    """Matches the previous keys() behaviour so callers need no new error handling."""
    from redis.exceptions import RedisError

    client = _make_scanning_redis_client([])

    async def failing_scan(cursor=0, match=None, count=None):
        raise RedisError("boom")

    client._client.scan = failing_scan

    assert await client.scan_keys("matrix:kv:block:qwen@*") == []


@pytest.mark.asyncio
async def test_scan_keys_handles_empty_round_before_cursor_returns_to_zero():
    """SCAN may return nothing for a round while the cursor is still non-zero."""
    client = _make_scanning_redis_client([(9, []), (0, ["matrix:kv:block:qwen@1"])])

    assert await client.scan_keys("matrix:kv:block:qwen@*") == [
        "matrix:kv:block:qwen@1"
    ]
    assert client._client.cursors == [0, 9]


def test_standardized_hash_keeps_token_ids_out_of_info_logs(caplog):
    """Token ids detokenize back to prompt text, so INFO must never carry them."""
    with caplog.at_level(logging.INFO, logger="kthena.runtime.kv_cache_manager"):
        compute_standardized_hash([101, 202, 303])
    assert caplog.records == []

    caplog.clear()
    with caplog.at_level(logging.DEBUG, logger="kthena.runtime.kv_cache_manager"):
        compute_standardized_hash([101, 202, 303])
    assert len(caplog.records) == 1
    message = caplog.records[0].getMessage()
    assert "tokens=3" in message
    assert "token_ids" not in message
    assert "101" not in message


def _make_retrying_client(conn):
    """A stand-in client that runs operations through the real retry helper.

    Only what the helper touches is provided, so the tests cover the
    exceptions it really retries.
    """
    client = SimpleNamespace(
        config=SimpleNamespace(max_retries=3, retry_delay=0),
        _connected=True,
        get_connection=AsyncMock(return_value=conn),
    )
    client._ensure_connected = AsyncMock()
    client._execute_with_retry = partial(RedisClient._execute_with_retry, client)
    return client


@pytest.mark.asyncio
async def test_block_removed_resolves_after_restart_via_per_pod_key():
    """A block stored before a restart must still be removable after it."""
    pipeline = _FakePipeline()
    handler = SGLangKVCacheEventHandler(
        SGLangKVCacheRedisManager(redis_client=_make_redis_client(pipeline)))

    await handler.handle(SGLangEventData(
        event_type=EventType.SGLANG_BLOCK_STORED,
        timestamp=datetime.now(timezone.utc),
        model_name="qwen",
        pod_identifier="pod-1",
        attn_dp_rank=0,
        sglang_event=SGLangBlockStoredEvent(
            block_hashes=[111],
            parent_block_hash=None,
            token_ids=list(range(16)),
            block_size=16,
            lora_id=None,
            medium="GPU",
        ),
    ))

    # The per-pod key is in Redis; the restarted manager's in-memory cache is
    # empty, so the removal resolves through that key.
    pod_keys = {c[1]: c[2] for c in pipeline.calls
                if c[0] == "set" and c[1].startswith("sglang:kv:block:pod-1@")}
    assert len(pod_keys) == 1
    redis_client = _make_redis_client(pipeline, get_results=pod_keys)

    restarted = SGLangKVCacheEventHandler(SGLangKVCacheRedisManager(redis_client=redis_client))
    assert restarted.kv_manager.hash_mapping == {}

    await restarted.handle(SGLangEventData(
        event_type=EventType.SGLANG_BLOCK_REMOVED,
        timestamp=datetime.now(timezone.utc),
        model_name="qwen",
        pod_identifier="pod-1",
        attn_dp_rank=0,
        sglang_event=SGLangBlockRemovedEvent(block_hashes=[111]),
    ))

    std_hash = int(next(iter(pod_keys.values())))
    assert ("hdel", f"matrix:kv:block:qwen@{std_hash}", "pod-1") in pipeline.calls
    assert ("delete", "sglang:kv:block:pod-1@111") in pipeline.calls


@pytest.mark.asyncio
async def test_block_removed_warns_when_hash_cannot_be_resolved(caplog):
    """Without any mapping the removal cannot address the block: say so."""
    pipeline = _FakePipeline()
    handler = SGLangKVCacheEventHandler(
        SGLangKVCacheRedisManager(redis_client=_make_redis_client(pipeline, get_results={})))

    with caplog.at_level(logging.WARNING, logger="kthena.runtime.kv_cache_manager"):
        await handler.handle(SGLangEventData(
            event_type=EventType.SGLANG_BLOCK_REMOVED,
            timestamp=datetime.now(timezone.utc),
            model_name="qwen",
            pod_identifier="pod-1",
            attn_dp_rank=0,
            sglang_event=SGLangBlockRemovedEvent(block_hashes=[999]),
        ))

    assert "Could not resolve 1/1 removed blocks" in caplog.text
    assert [c for c in pipeline.calls if c[0] in ("hdel", "delete")] == []


@pytest.mark.asyncio
async def test_block_removed_retries_a_failed_resolution_read():
    """A Redis connection error during resolution is retried by the real helper.

    The engine does not resend a BlockRemoved event, so a read that gave up
    would drop the whole removal.
    """
    pipeline = _FakePipeline()
    std_hash = 6473494984593326032
    reads = {"n": 0}

    class _FlakyConn:
        def pipeline(self):
            return pipeline

        async def get(self, key):
            reads["n"] += 1
            if reads["n"] == 1:
                raise RedisConnectionError("connection reset by peer")
            return str(std_hash)

    client = _make_retrying_client(_FlakyConn())
    handler = SGLangKVCacheEventHandler(SGLangKVCacheRedisManager(redis_client=client))
    await handler.handle(SGLangEventData(
        event_type=EventType.SGLANG_BLOCK_REMOVED,
        timestamp=datetime.now(timezone.utc),
        model_name="qwen",
        pod_identifier="pod-1",
        attn_dp_rank=0,
        sglang_event=SGLangBlockRemovedEvent(block_hashes=[111]),
    ))

    assert reads["n"] == 2
    assert ("hdel", f"matrix:kv:block:qwen@{std_hash}", "pod-1") in pipeline.calls
    assert ("delete", "sglang:kv:block:pod-1@111") in pipeline.calls
@pytest.mark.asyncio
async def test_block_removed_retries_a_failed_deletion_write():
    """A Redis connection error while writing the deletions is retried.

    The engine does not resend a BlockRemoved event, so a write that gave up
    would leave the pod listed as an owner of the block.
    """
    std_hash = 6473494984593326032
    pipelines = []

    def new_pipeline():
        # redis-py hands out a new pipeline on every call, so each attempt
        # gets its own record of what was sent.
        pipeline = _FakePipeline()
        pipelines.append(pipeline)

        async def execute():
            if len(pipelines) == 1:
                raise RedisConnectionError("connection reset by peer")
            if pipeline.calls[-1][0] == "scard":
                # No other copy of the block is left.
                return [1, 1, 0]
            return [1] * len(pipeline.calls)

        pipeline.execute = execute
        return pipeline

    manager = SGLangKVCacheRedisManager(
        redis_client=_make_retrying_client(SimpleNamespace(pipeline=new_pipeline)))
    manager.hash_mapping[111] = std_hash

    handler = SGLangKVCacheEventHandler(kv_manager=manager)
    await handler.handle(SGLangEventData(
        event_type=EventType.SGLANG_BLOCK_REMOVED,
        timestamp=datetime.now(timezone.utc),
        model_name="qwen",
        pod_identifier="pod-1",
        attn_dp_rank=0,
        sglang_event=SGLangBlockRemovedEvent(block_hashes=[111]),
    ))

    removal = [
        ("delete", "sglang:kv:block:pod-1@111"),
        ("srem", f"sglang:kv:ref:pod-1@{std_hash}", "111"),
        ("scard", f"sglang:kv:ref:pod-1@{std_hash}"),
    ]
    # The first attempt failed, the second one carried the same removal and
    # then dropped the pod, because no other copy of the block was left.
    assert [pipeline.calls for pipeline in pipelines] == [
        removal,
        removal,
        [("hdel", f"matrix:kv:block:qwen@{std_hash}", "pod-1")],
    ]


def _map_stored(block_hash, cache_salt=None):
    """A map-format BlockStored for one root block; the tokens never change."""
    event = {
        "type": "BlockStored",
        "block_hashes": [block_hash],
        "parent_block_hash": None,
        "token_ids": list(range(16)),
        "block_size": 16,
        "lora_id": None,
        "medium": "GPU",
    }
    if cache_salt is not None:
        event["cache_salt"] = cache_salt
    return event


@pytest.mark.asyncio
@pytest.mark.parametrize("mode", ["redis", "memory"])
async def test_salted_blocks_stay_out_of_the_index(mode, caplog):
    """Same tokens under different salts give the same standardized hash.

    The router cannot tell the salts apart, so a salted block must not be
    indexed, and its removal must not touch the unsalted block.
    """
    pipeline = _FakePipeline()
    if mode == "redis":
        manager = SGLangKVCacheRedisManager(_make_redis_client(pipeline))
    else:
        manager = MemoryKVCacheManager()
    handler = SGLangKVCacheEventHandler(manager)
    subscriber = SGLangZMQSubscriber("pod-1", "qwen")
    subscriber.event_publisher = EventPublisher()
    for event_type in (EventType.SGLANG_BLOCK_STORED, EventType.SGLANG_BLOCK_REMOVED):
        subscriber.event_publisher.subscribe(event_type, handler)

    async def send(*events):
        payload = msgspec.msgpack.encode([1.0, list(events), 0])
        await subscriber._process_message(payload, "pod-1", "qwen")

    def indexed():
        """What the index holds for pod-1 after the events sent so far."""
        if mode == "memory":
            return set(manager._blocks.get("qwen", {}))
        keys = set()
        for call in pipeline.calls:
            if call[0] == "hset":
                keys.add(call[1])
            elif call[0] == "hdel":
                keys.discard(call[1])
        return keys

    await send(_map_stored(222, "tenant-a"), _map_stored(333, "tenant-b"))
    assert indexed() == set()
    assert manager.hash_mapping == {}

    await send(_map_stored(111))
    unsalted = indexed()
    assert len(unsalted) == 1

    with caplog.at_level(logging.WARNING, logger="kthena.runtime.kv_cache_manager"):
        await send({"type": "BlockRemoved", "block_hashes": [222], "medium": "GPU"})
    assert indexed() == unsalted
    assert "Could not resolve" not in caplog.text

    await send({"type": "BlockRemoved", "block_hashes": [111], "medium": "GPU"})
    assert indexed() == set()
