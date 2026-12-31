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

from kthena.runtime.events import EventType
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


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("base_path", "configured_path", "expected_path"),
    [
        ("", None, "/kv_cache_events"),
        ("", "", "/kv_cache_events"),
        ("", "custom/events", "/custom/events"),
        ("/engine/", "/custom/events", "/engine/custom/events"),
        ("/engine/", "custom/events", "/engine/custom/events"),
    ],
)
async def test_poll_joins_engine_base_url_and_events_path(
    monkeypatch, base_path, configured_path, expected_path
):
    if configured_path is None:
        monkeypatch.delenv("TRTLLM_KV_EVENTS_PATH", raising=False)
    else:
        monkeypatch.setenv("TRTLLM_KV_EVENTS_PATH", configured_path)

    requests = []

    def handle(request):
        requests.append(request)
        return httpx.Response(200, json=[])

    async def stop_after_first_poll(_delay):
        poller.running = False

    monkeypatch.setattr(asyncio, "sleep", stop_after_first_poll)
    async with httpx.AsyncClient(transport=httpx.MockTransport(handle)) as client:
        poller = TensorRTLLMKVEventPoller(
            f"http://127.0.0.1:8000{base_path}", "pod-a", "model", client=client
        )
        await poller.start()

    assert [(request.method, str(request.url)) for request in requests] == [
        ("POST", f"http://127.0.0.1:8000{expected_path}")
    ]
