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

import json
from fnmatch import fnmatchcase

import msgspec
import pytest

from kthena.runtime.events import EventPublisher, EventType
from kthena.runtime.kv_cache_manager import VLLMKVCacheEventHandler, VLLMKVCacheRedisManager
from kthena.runtime.memory_kv_manager import MemoryKVCacheManager
from kthena.runtime.zmq_subscriber import VLLMZMQSubscriber

POD = "pod-1.default"
TOKENS = list(range(48))
# Standardized hashes of TOKENS in blocks of 16.
H0, H1, H2 = 6473494984593326032, 8529154092578337085, 7004526854457690277


class _FakeRedis:
    """Redis client, connection and pipeline in one, backed by a dict."""

    def __init__(self):
        self.data = {}
        self.results = []

    async def get_connection(self):
        return self

    async def _execute_with_retry(self, operation, *args):
        return await operation(*args)

    async def scan_keys(self, pattern):
        return [key for key in self.data if fnmatchcase(key, pattern)]

    async def get(self, key):
        return self.data.get(key)

    def pipeline(self):
        self.results = []
        return self

    def set(self, key, value):
        self.data[key] = value

    def expire(self, key, ttl):
        pass

    def hset(self, key, field, value):
        self.data.setdefault(key, {})[field] = value

    def hdel(self, key, field):
        fields = self.data.get(key, {})
        self.results.append(int(fields.pop(field, None) is not None))
        if not fields:
            self.data.pop(key, None)

    def delete(self, key):
        self.results.append(int(self.data.pop(key, None) is not None))

    async def execute(self):
        return self.results


class _Sidecar:
    def __init__(self, mode, redis=None):
        self.redis = redis or _FakeRedis()
        self.manager = MemoryKVCacheManager() if mode == "memory" else VLLMKVCacheRedisManager(self.redis)
        self.subscriber = VLLMZMQSubscriber(POD, "base")
        self.subscriber.event_publisher = EventPublisher()
        handler = VLLMKVCacheEventHandler(self.manager)
        for event_type in (EventType.VLLM_BLOCK_STORED, EventType.VLLM_BLOCK_REMOVED,
                           EventType.VLLM_ALL_BLOCKS_CLEARED):
            self.subscriber.event_publisher.subscribe(event_type, handler)

    async def send(self, event):
        await self.subscriber._process_message(msgspec.msgpack.encode([1.0, [event], None]), POD, "base")

    async def store(self, hashes, tokens, parent=None, **fields):
        await self.send({"type": "BlockStored", "block_hashes": hashes, "parent_block_hash": parent,
                         "token_ids": tokens, "block_size": 16, **fields})

    async def remove(self, *hashes):
        await self.send({"type": "BlockRemoved", "block_hashes": hashes})

    def index(self, pod=POD):
        """The (model, standardized hash) pairs a router finds for the pod."""
        if isinstance(self.manager, MemoryKVCacheManager):
            return {(model, h) for model, blocks in self.manager._blocks.items() for h in blocks}
        pairs = set()
        for key, fields in self.redis.data.items():
            if key.startswith("matrix:kv:block:") and pod in fields:
                model, _, std_hash = key.removeprefix("matrix:kv:block:").rpartition("@")
                pairs.add((model, int(std_hash)))
        return pairs


@pytest.mark.asyncio
@pytest.mark.parametrize("mode", ["redis", "memory"])
async def test_lora_blocks_are_indexed_under_the_adapter_name(mode):
    sidecar = _Sidecar(mode)
    base = {("base", H0), ("base", H1)}

    await sidecar.store([11, 12], TOKENS[:32])
    await sidecar.store([21, 22], TOKENS[:32], lora_id=1, lora_name="lora-a")
    await sidecar.store([23], TOKENS[32:], parent=22, lora_id=1, lora_name="lora-a")
    await sidecar.store([31], TOKENS[:16], lora_id=2, lora_name="org/lora@b")
    lora_a = {("lora-a", H0), ("lora-a", H1), ("lora-a", H2)}
    assert sidecar.index() == base | lora_a | {("org/lora@b", H0)}

    await sidecar.remove(22, 23, 31)
    assert sidecar.index() == base | {("lora-a", H0)}

    await sidecar.remove(12, 21)
    assert sidecar.index() == {("base", H0)}
    assert sidecar.manager.lora_names == {}


@pytest.mark.asyncio
async def test_array_format_lora_name():
    sidecar = _Sidecar("memory")
    await sidecar.send(["BlockStored", [21], None, TOKENS[:16], 16, 1, "GPU", "lora-a", [["lora-a"]]])
    assert sidecar.index() == {("lora-a", H0)}


@pytest.mark.asyncio
@pytest.mark.parametrize("mode", ["redis", "memory"])
async def test_lora_blocks_without_adapter_name_are_not_indexed(mode):
    sidecar = _Sidecar(mode)
    await sidecar.store([11], TOKENS[:16])
    await sidecar.store([21], TOKENS[:16], lora_id=1)
    await sidecar.store([22], TOKENS[16:32], parent=21, lora_id=1)
    await sidecar.remove(21, 22)
    assert sidecar.index() == {("base", H0)}


@pytest.mark.asyncio
async def test_lora_blocks_after_sidecar_restart():
    before = _Sidecar("redis")
    await before.store([11], TOKENS[:16])
    await before.store([21, 22], TOKENS[:32], lora_id=1, lora_name="lora@a")

    after = _Sidecar("redis", before.redis)
    await after.store([23], TOKENS[32:], parent=22, lora_id=1, lora_name="lora@a")
    await after.remove(21, 22)
    assert after.index() == {("base", H0), ("lora@a", H2)}


@pytest.mark.asyncio
@pytest.mark.parametrize("restarted", [False, True])
async def test_redis_clear_removes_lora_blocks_of_the_pod(restarted):
    sidecar = _Sidecar("redis")
    await sidecar.store([11], TOKENS[:16])
    await sidecar.store([21], TOKENS[:16], lora_id=1, lora_name="lora-a")
    sidecar.redis.hset(f"matrix:kv:block:lora-a@{H0}", "pod-2.default", "1")

    if restarted:
        sidecar = _Sidecar("redis", sidecar.redis)
    await sidecar.send({"type": "AllBlocksCleared"})
    assert sidecar.redis.data == {f"matrix:kv:block:lora-a@{H0}": {"pod-2.default": "1"}}


@pytest.mark.asyncio
async def test_memory_stream_carries_the_adapter_name():
    sidecar = _Sidecar("memory")
    stream = sidecar.manager.open_stream("router-a")

    def queued():
        messages = []
        while not stream.queue.empty():
            message = json.loads(stream.queue.get_nowait())
            (event,) = message["events"]
            messages.append((message["model_name"], event["type"], event.get("block_hashes")))
        return sorted(messages)

    await sidecar.store([11, 12], TOKENS[:32])
    await sidecar.store([21, 22], TOKENS[:32], lora_id=1, lora_name="lora-a")
    assert queued() == [("base", "stored", [H0, H1]), ("lora-a", "stored", [H0, H1])]

    await sidecar.remove(12, 22)
    assert queued() == [("base", "removed", [H1]), ("lora-a", "removed", [H1])]

    await sidecar.send({"type": "AllBlocksCleared"})
    assert queued() == [("base", "cleared", None), ("lora-a", "cleared", None)]
    assert sidecar.index() == set()
    assert sidecar.manager.lora_names == {}
