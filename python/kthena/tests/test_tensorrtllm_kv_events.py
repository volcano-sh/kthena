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
from datetime import datetime
from unittest.mock import AsyncMock

import httpx
import pytest

from kthena.runtime.events import EventPublisher, EventType
from kthena.runtime.kv_cache_manager import VLLMKVCacheEventHandler
from kthena.runtime.memory_kv_manager import MemoryKVCacheManager
from kthena.runtime.tensorrtllm_kv_events import (
    TensorRTLLMKVEventPoller,
    _token_ids_from_block,
)


def test_token_ids_from_block():
    block = {
        "tokens": [
            {"type": "unique_token", "token_id": 1, "token_extra_id": 0},
            {"type": "unique_token", "token_id": 2, "token_extra_id": 0},
        ]
    }
    assert _token_ids_from_block(block) == [1, 2]


@pytest.mark.asyncio
async def test_publish_stored_events():
    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://127.0.0.1:9",
        pod_identifier="pod-a",
        model_name="TinyLlama-1.1B-Chat-v1.0",
        client=AsyncMock(),
    )
    published = []

    async def fake_publish(event):
        published.append(event)

    poller.event_publisher = AsyncMock()
    poller.event_publisher.publish = fake_publish

    sample = {
        "type": "stored",
        "parent_hash": 11,
        "blocks": [
            {
                "type": "stored_block",
                "block_hash": 101,
                "tokens": [{"token_id": 7}, {"token_id": 8}],
            },
            {
                "type": "stored_block",
                "block_hash": 102,
                "tokens": [{"token_id": 9}],
            },
        ],
    }
    await poller._publish_stored(sample, datetime.now())
    assert len(published) == 2
    assert published[0].event_type == EventType.VLLM_BLOCK_STORED
    assert published[0].vllm_event.block_hashes == [101]
    assert published[0].vllm_event.token_ids == [7, 8]
    assert published[0].vllm_event.parent_block_hash == 11
    assert published[1].vllm_event.block_hashes == [102]
    assert published[1].vllm_event.parent_block_hash is None


def _stored(parent_hash, *blocks):
    """A TRT-LLM stored event; each block is (block_hash, token_ids)."""
    return {
        "type": "stored",
        "parent_hash": parent_hash,
        "blocks": [
            {
                "type": "stored_block",
                "block_hash": block_hash,
                "tokens": [{"type": "unique_token", "token_id": t, "token_extra_id": 0}
                           for t in token_ids],
            }
            for block_hash, token_ids in blocks
        ],
    }


@pytest.mark.asyncio
async def test_publish_stored_chains_blocks_of_one_event():
    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://127.0.0.1:9",
        pod_identifier="pod-a",
        model_name="TinyLlama-1.1B-Chat-v1.0",
        client=AsyncMock(),
    )
    published = []

    async def fake_publish(event):
        published.append(event)

    poller.event_publisher = AsyncMock()
    poller.event_publisher.publish = fake_publish

    # Three full blocks and a short last one, then a short block on its own.
    await poller._publish_stored(
        _stored(11, (101, [1, 2]), (102, [3, 4]), (103, [5, 6]), (104, [7])),
        datetime.now())
    await poller._publish_stored(_stored(103, (105, [8])), datetime.now())

    parents = {p.vllm_event.block_hashes[0]: p.vllm_event.parent_block_hash for p in published}
    assert parents == {101: 11, 102: 101, 103: 102, 104: None, 105: None}


@pytest.mark.asyncio
async def test_short_block_before_any_full_block_keeps_its_parent():
    """The block size is only known once a full block was seen.

    A short block that arrives first is the longest one so far, so it is
    stored as a full block, with its parent. The same block after a full
    one is stored without it.
    """
    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://127.0.0.1:9",
        pod_identifier="pod-a",
        model_name="TinyLlama-1.1B-Chat-v1.0",
        client=AsyncMock(),
    )
    published = []

    async def fake_publish(event):
        published.append(event)

    poller.event_publisher = AsyncMock()
    poller.event_publisher.publish = fake_publish

    await poller._publish_stored(_stored(11, (101, [1])), datetime.now())
    await poller._publish_stored(_stored(12, (102, [2, 3])), datetime.now())
    await poller._publish_stored(_stored(11, (103, [1])), datetime.now())

    parents = [(p.vllm_event.block_hashes[0], p.vllm_event.parent_block_hash) for p in published]
    assert parents == [(101, 11), (102, 12), (103, None)]


@pytest.mark.asyncio
async def test_stored_event_indexes_the_hashes_the_router_looks_up():
    # Same vector as TestTokenBlockProcessor_ChainedHashGolden in the router:
    # tokens 0..63 in blocks of 16.
    golden = [6473494984593326032, 8529154092578337085, 7004526854457690277, 6210590132355917408]
    manager = MemoryKVCacheManager()
    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://127.0.0.1:9",
        pod_identifier="pod-a",
        model_name="tiny",
        client=AsyncMock(),
    )
    poller.event_publisher = EventPublisher()
    poller.event_publisher.subscribe(EventType.VLLM_BLOCK_STORED, VLLMKVCacheEventHandler(manager))

    blocks = [(100 + i, list(range(i * 16, (i + 1) * 16))) for i in range(4)]
    await poller._handle_events([{"event_id": 0, "data": _stored(None, *blocks)}])

    assert sorted(manager._blocks["tiny"]) == sorted(golden)


@pytest.mark.asyncio
async def test_handle_events_wraps_created_and_stored():
    """Matches trtllm-serve POST /kv_cache_events envelope."""
    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://127.0.0.1:9",
        pod_identifier="pod-a",
        model_name="TinyLlama-1.1B-Chat-v1.0",
        client=AsyncMock(),
    )
    published = []

    async def fake_publish(event):
        published.append(event)

    poller.event_publisher = AsyncMock()
    poller.event_publisher.publish = fake_publish

    envelope = [
        {
            "event_id": 0,
            "data": {"type": "created", "num_blocks_per_cache_level": [1, 0]},
            "window_size": 2049,
        },
        {
            "event_id": 1,
            "data": {
                "type": "stored",
                "parent_hash": None,
                "blocks": [
                    {
                        "type": "stored_block",
                        "block_hash": 4565548111910448042,
                        "tokens": [
                            {"type": "unique_token", "token_id": i, "token_extra_id": 0}
                            for i in range(32)
                        ],
                    }
                ],
            },
            "window_size": 2049,
        },
    ]
    await poller._handle_events(envelope)
    assert len(published) == 1
    assert published[0].vllm_event.block_hashes == [4565548111910448042]
    assert len(published[0].vllm_event.token_ids) == 32


def test_dynamo_style_backoff_defaults():
    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://127.0.0.1:9",
        pod_identifier="pod-a",
        model_name="m",
        client=AsyncMock(),
    )
    assert poller.min_sleep == 0.005
    assert poller.max_sleep == 0.02
    assert poller.backoff_factor == 1.5
    assert poller._next_idle_sleep(0.005) == pytest.approx(0.0075)
    assert poller._next_idle_sleep(0.02) == pytest.approx(0.02)


@pytest.mark.asyncio
async def test_run_backoff_resets_on_data(monkeypatch):
    """Idle grows sleep; a non-empty drain resets to min_sleep (Dynamo)."""
    sleeps: list[float] = []

    async def fake_sleep(delay):
        sleeps.append(delay)
        if len(sleeps) >= 4:
            poller.running = False

    monkeypatch.setattr(asyncio, "sleep", fake_sleep)

    responses = [
        [],  # idle -> sleep 0.005, grow to 0.0075
        [],  # idle -> sleep 0.0075, grow to 0.01125
        [{"event_id": 1, "data": {"type": "created"}}],  # data -> reset to 0.005
        [],  # idle -> sleep 0.005
    ]

    class FakeResp:
        def __init__(self, payload):
            self._payload = payload

        def raise_for_status(self):
            return None

        def json(self):
            return self._payload

    client = AsyncMock()

    async def fake_post(*_a, **_k):
        return FakeResp(responses.pop(0) if responses else [])

    client.post = fake_post

    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://127.0.0.1:9",
        pod_identifier="pod-a",
        model_name="m",
        client=client,
        min_sleep=0.005,
        max_sleep=0.02,
        backoff_factor=1.5,
    )
    poller.event_publisher = AsyncMock()
    poller.running = True
    await poller._run()
    assert sleeps[0] == pytest.approx(0.005)
    assert sleeps[1] == pytest.approx(0.0075)
    assert sleeps[2] == pytest.approx(0.005)
    assert sleeps[3] == pytest.approx(0.005)


@pytest.mark.asyncio
@pytest.mark.parametrize("malformed", [None, {"data": ["invalid"]}])
async def test_poll_keeps_valid_events_after_malformed_entry(monkeypatch, malformed):
    client = AsyncMock()
    client.post.return_value = httpx.Response(
        200,
        request=httpx.Request("POST", "http://engine.local/kv_cache_events"),
        json=[
            {"data": {"type": "removed", "block_hashes": [10]}},
            malformed,
            {"data": {"type": "removed", "block_hashes": [11]}},
        ],
    )
    poller = TensorRTLLMKVEventPoller(
        engine_base_url="http://engine.local",
        pod_identifier="pod-a",
        model_name="m",
        client=client,
    )
    poller.event_publisher = AsyncMock()

    async def stop_after_batch(_delay):
        poller.running = False

    monkeypatch.setattr(asyncio, "sleep", stop_after_batch)
    await poller.start()

    client.post.assert_awaited_once_with("http://engine.local/kv_cache_events", json={})
    published = poller.event_publisher.publish.await_args_list
    assert [call.args[0].vllm_event.block_hashes for call in published] == [[10], [11]]
