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
import asyncio
from dataclasses import replace
from unittest.mock import AsyncMock

import msgspec
import pytest
import zmq

from kthena.runtime import sglang_zmq_subscriber

from kthena.runtime.events import (
    EventType,
    SGLangEventData,
    SGLangBlockStoredEvent,
    SGLangBlockRemovedEvent,
    SGLangAllBlocksClearedEvent,
)
from kthena.runtime.sglang_zmq_subscriber import (
    AllBlocksCleared,
    BlockRemoved,
    BlockStored,
    KVEventBatch,
    SGLangZMQSubscriber,
)


def test_sglang_event_types_exist():
    assert EventType.SGLANG_BLOCK_STORED.value == "sglang_block_stored"
    assert EventType.SGLANG_BLOCK_REMOVED.value == "sglang_block_removed"
    assert EventType.SGLANG_ALL_BLOCKS_CLEARED.value == "sglang_all_blocks_cleared"


def test_sglang_block_stored_event_has_medium_default_none():
    ev = SGLangBlockStoredEvent(block_hashes=[1, 2])
    assert ev.medium is None
    ev2 = SGLangBlockStoredEvent(block_hashes=[1], medium="GPU")
    assert ev2.medium == "GPU"


def test_sglang_block_removed_event_has_medium_default_none():
    ev = SGLangBlockRemovedEvent(block_hashes=[1, 2])
    assert ev.medium is None


def test_msgspec_roundtrip_with_medium_and_attn_dp_rank():
    batch = KVEventBatch(
        ts=123.456,
        events=[
            BlockStored(
                block_hashes=[10, 11, 12],
                parent_block_hash=9,
                token_ids=[1, 2, 3, 4],
                block_size=16,
                lora_id=None,
                medium="GPU",
            ),
            BlockRemoved(block_hashes=[10], medium="DISK"),
            AllBlocksCleared(),
        ],
        attn_dp_rank=2,
    )
    payload = msgspec.msgpack.encode(batch)
    decoded = msgspec.msgpack.Decoder(type=KVEventBatch).decode(payload)

    assert decoded.ts == 123.456
    assert decoded.attn_dp_rank == 2
    assert len(decoded.events) == 3

    stored = decoded.events[0]
    assert isinstance(stored, BlockStored)
    assert stored.block_hashes == [10, 11, 12]
    assert stored.medium == "GPU"

    removed = decoded.events[1]
    assert isinstance(removed, BlockRemoved)
    assert removed.medium == "DISK"

    assert isinstance(decoded.events[2], AllBlocksCleared)


def test_msgspec_decodes_block_stored_without_medium():
    batch = KVEventBatch(
        ts=1.0,
        events=[
            BlockStored(
                block_hashes=[1],
                parent_block_hash=None,
                token_ids=[1],
                block_size=16,
                lora_id=None,
            )
        ],
        attn_dp_rank=None,
    )
    payload = msgspec.msgpack.encode(batch)
    decoded = msgspec.msgpack.Decoder(type=KVEventBatch).decode(payload)
    assert decoded.events[0].medium is None
    assert decoded.attn_dp_rank is None


@pytest.mark.asyncio
async def test_process_event_block_stored_publishes_correct_type():
    sub = SGLangZMQSubscriber(pod_identifier="pod-a", model_name="m")
    sub.event_publisher = AsyncMock()
    event = BlockStored(
        block_hashes=[1, 2],
        parent_block_hash=None,
        token_ids=[1, 2],
        block_size=16,
        lora_id=None,
        medium="GPU",
    )
    await sub._process_event(event, timestamp=10.0,
                             pod_identifier="pod-a", model_name="m",
                             attn_dp_rank=3)

    sub.event_publisher.publish.assert_awaited_once()
    published: SGLangEventData = sub.event_publisher.publish.await_args.args[0]
    assert isinstance(published, SGLangEventData)
    assert published.event_type == EventType.SGLANG_BLOCK_STORED
    assert published.pod_identifier == "pod-a"
    assert published.model_name == "m"
    assert published.attn_dp_rank == 3
    assert isinstance(published.sglang_event, SGLangBlockStoredEvent)
    assert published.sglang_event.medium == "GPU"
    assert published.sglang_event.block_hashes == [1, 2]


@pytest.mark.asyncio
async def test_process_event_block_removed_with_medium():
    sub = SGLangZMQSubscriber(pod_identifier="pod-a", model_name="m")
    sub.event_publisher = AsyncMock()
    await sub._process_event(
        BlockRemoved(block_hashes=[7], medium="DISK"),
        timestamp=1.0, pod_identifier="pod-a", model_name="m", attn_dp_rank=0,
    )

    published = sub.event_publisher.publish.await_args.args[0]
    assert published.event_type == EventType.SGLANG_BLOCK_REMOVED
    assert isinstance(published.sglang_event, SGLangBlockRemovedEvent)
    assert published.sglang_event.medium == "DISK"


@pytest.mark.asyncio
async def test_process_event_all_blocks_cleared():
    sub = SGLangZMQSubscriber(pod_identifier="pod-a", model_name="m")
    sub.event_publisher = AsyncMock()
    await sub._process_event(
        AllBlocksCleared(),
        timestamp=1.0, pod_identifier="pod-a", model_name="m", attn_dp_rank=None,
    )

    published = sub.event_publisher.publish.await_args.args[0]
    assert published.event_type == EventType.SGLANG_ALL_BLOCKS_CLEARED
    assert isinstance(published.sglang_event, SGLangAllBlocksClearedEvent)


@pytest.mark.asyncio
async def test_process_event_unknown_type_is_dropped():
    sub = SGLangZMQSubscriber(pod_identifier="pod-a", model_name="m")
    sub.event_publisher = AsyncMock()

    class _Mystery:
        pass

    await sub._process_event(
        _Mystery(),
        timestamp=1.0, pod_identifier="pod-a", model_name="m", attn_dp_rank=None,
    )
    sub.event_publisher.publish.assert_not_awaited()


@pytest.mark.asyncio
async def test_process_message_decodes_and_dispatches():
    batch = KVEventBatch(
        ts=42.0,
        events=[
            BlockStored(
                block_hashes=[1],
                parent_block_hash=None,
                token_ids=[1],
                block_size=16,
                lora_id=None,
                medium="GPU",
            ),
            BlockRemoved(block_hashes=[2], medium=None),
        ],
        attn_dp_rank=1,
    )
    payload = msgspec.msgpack.encode(batch)

    sub = SGLangZMQSubscriber(pod_identifier="pod-x", model_name="qwen")
    sub.event_publisher = AsyncMock()
    await sub._process_message(payload, "pod-x", "qwen")

    assert sub.event_publisher.publish.await_count == 2
    types = [c.args[0].event_type for c in sub.event_publisher.publish.await_args_list]
    assert types == [EventType.SGLANG_BLOCK_STORED, EventType.SGLANG_BLOCK_REMOVED]


@pytest.mark.asyncio
async def test_process_message_decodes_map_format():
    # SGLang v0.5.20 and later: EventBatch is still an array, but each event
    # is a tagged map, may carry fields the runtime does not read, and block
    # hashes namespaced by a cache salt are signed int64.
    raw_batch = [
        7.0,
        [
            {
                "type": "BlockStored",
                "block_hashes": [11, -12],
                "parent_block_hash": 10,
                "token_ids": [1, 2, 3, 4],
                "block_size": 2,
                "lora_id": None,
                "medium": "GPU",
                "cache_salt": "salt",
                "session_id": "s-1",
                "lora_name": None,
            },
            {"type": "BlockRemoved", "block_hashes": [-12], "medium": "GPU"},
            {"type": "AllBlocksCleared"},
        ],
        1,
    ]
    payload = msgspec.msgpack.encode(raw_batch)

    sub = SGLangZMQSubscriber(pod_identifier="pod-x", model_name="qwen")
    sub.event_publisher = AsyncMock()
    await sub._process_message(payload, "pod-x", "qwen")

    published = [c.args[0] for c in sub.event_publisher.publish.await_args_list]
    assert [p.event_type for p in published] == [
        EventType.SGLANG_BLOCK_STORED,
        EventType.SGLANG_BLOCK_REMOVED,
        EventType.SGLANG_ALL_BLOCKS_CLEARED,
    ]
    assert all(p.attn_dp_rank == 1 for p in published)

    stored = published[0].sglang_event
    assert stored.block_hashes == [11, -12]
    assert stored.parent_block_hash == 10
    assert stored.token_ids == [1, 2, 3, 4]
    assert stored.block_size == 2
    assert stored.medium == "GPU"
    assert stored.cache_salt == "salt"

    assert published[1].sglang_event.block_hashes == [-12]
    assert isinstance(published[2].sglang_event, SGLangAllBlocksClearedEvent)


@pytest.mark.asyncio
async def test_sglang_subscriber_waits_for_rcvtimeo_and_delivers_events(monkeypatch):
    pub_ctx = zmq.asyncio.Context()
    pub = pub_ctx.socket(zmq.PUB)
    port = pub.bind_to_random_port("tcp://127.0.0.1")
    sub = sglang_zmq_subscriber.SGLangZMQSubscriber(pod_identifier="pod-a", model_name="m")
    sub.config = replace(sub.config, zmq_endpoint=f"tcp://127.0.0.1:{port}",
                         zmq_topic_filter="", zmq_poll_timeout=100)
    received = asyncio.Event()
    sub.event_publisher = AsyncMock()
    sub.event_publisher.publish.side_effect = lambda _: received.set()
    flags_seen, real_ctx = [], sglang_zmq_subscriber.zmq.asyncio.Context

    class _CountingContext(real_ctx):
        def socket(self, socket_type, **kwargs):
            sock = super().socket(socket_type, **kwargs)
            orig = sock.recv_multipart
            async def recv(flags=0):
                flags_seen.append(flags)
                return await orig(flags)
            sock.recv_multipart = recv
            return sock

    monkeypatch.setattr(sglang_zmq_subscriber.zmq.asyncio, "Context", _CountingContext)
    sub.running = True
    task = asyncio.create_task(sub._run_subscriber())
    try:
        await asyncio.sleep(0.35)
        assert all(not (f & zmq.NOBLOCK) for f in flags_seen), "must not pass zmq.NOBLOCK"
        assert len(flags_seen) <= 10, f"expected RCVTIMEO waits while idle, got {len(flags_seen)} recv calls"
        await pub.send_multipart([b"", b"1", msgspec.msgpack.encode(KVEventBatch(1.0, [AllBlocksCleared()]))])
        await asyncio.wait_for(received.wait(), timeout=1.0)
        assert sub.event_publisher.publish.await_args.args[0].event_type == EventType.SGLANG_ALL_BLOCKS_CLEARED
    finally:
        await sub.stop()
        await asyncio.wait_for(task, timeout=1.0)
        pub.close()
        pub_ctx.term()
