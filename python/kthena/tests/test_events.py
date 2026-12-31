# Copyright The Volcano Authors.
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

import pytest

from kthena.runtime.events import EventData, EventHandler, EventPublisher, EventType


@pytest.mark.asyncio
async def test_publisher_stop_delivers_queued_events():
    publisher = EventPublisher()
    delivered = []

    class RecordingHandler(EventHandler):
        async def handle(self, event_data):
            delivered.append(event_data.model_name)

    publisher.subscribe(EventType.VLLM_BLOCK_REMOVED, RecordingHandler())

    for models in (("first-model", "second-model"), ("third-model",)):
        await publisher.start()
        for model in models:
            await publisher.publish(
                EventData(EventType.VLLM_BLOCK_REMOVED, datetime.now(), model)
            )
        await publisher.stop()

    assert delivered == ["first-model", "second-model", "third-model"]


@pytest.mark.asyncio
async def test_publisher_stop_logs_queued_events_on_timeout(monkeypatch, caplog):
    publisher = EventPublisher()
    processing = asyncio.Event()

    class BlockingHandler(EventHandler):
        async def handle(self, event_data):
            processing.set()
            await asyncio.Future()

    publisher.subscribe(EventType.VLLM_BLOCK_REMOVED, BlockingHandler())
    await publisher.start()
    for model in ("in-flight", "queued"):
        await publisher.publish(
            EventData(EventType.VLLM_BLOCK_REMOVED, datetime.now(), model)
        )
    await asyncio.wait_for(processing.wait(), timeout=1.0)

    wait_for = asyncio.wait_for

    async def expire_immediately(awaitable, timeout):
        assert timeout == 2.0
        return await wait_for(awaitable, timeout=0)

    monkeypatch.setattr(asyncio, "wait_for", expire_immediately)
    await publisher.stop()

    assert "Timed out draining the KV event queue (events still queued: 1)" in caplog.text
