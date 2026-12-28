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

from datetime import datetime
from unittest.mock import AsyncMock, MagicMock

import pytest

from kthena.runtime.events import (
    EventType,
    VLLMAllBlocksClearedEvent,
    VLLMBlockStoredEvent,
    VLLMEventData,
)
from kthena.runtime.kv_cache_manager import VLLMKVCacheEventHandler, VLLMKVCacheRedisManager


@pytest.mark.asyncio
@pytest.mark.parametrize("redis_has_keys", [True, False], ids=["with-keys", "without-keys"])
async def test_clear_event_invalidates_local_hash_mappings(redis_has_keys, caplog):
    redis_client = MagicMock()
    connection = MagicMock()
    pipeline = connection.pipeline.return_value
    pipeline.execute = AsyncMock(return_value=[1, 1])
    redis_client.get_connection = AsyncMock(return_value=connection)
    redis_client._execute_with_retry = AsyncMock(return_value=None)
    manager = VLLMKVCacheRedisManager(redis_client)
    handler = VLLMKVCacheEventHandler(manager)
    model = "demo"
    pod = "pod-a.default"

    async def send(event_type, payload):
        await handler.handle(VLLMEventData(
            event_type, datetime.now(), model, pod_identifier=pod, vllm_event=payload
        ))

    await send(EventType.VLLM_BLOCK_STORED, VLLMBlockStoredEvent([101], token_ids=[1, 2]))
    old_hash = manager.hash_mapping[101]
    matrix_key = manager._get_matrix_block_key(model, old_hash)
    mapping_key = manager._get_hash_mapping_key(101, pod)
    redis_client.scan_keys = AsyncMock(
        side_effect=[[matrix_key], [mapping_key]] if redis_has_keys else [[], []]
    )

    await send(EventType.VLLM_ALL_BLOCKS_CLEARED, VLLMAllBlocksClearedEvent())
    assert manager.hash_mapping == {}
    if redis_has_keys:
        pipeline.hdel.assert_called_once_with(matrix_key, pod)
        pipeline.delete.assert_called_once_with(mapping_key)

    with caplog.at_level("WARNING"):
        await send(EventType.VLLM_BLOCK_STORED, VLLMBlockStoredEvent(
            [102], parent_block_hash=101, token_ids=[3, 4]
        ))
    assert "unknown parent 101" in caplog.text
    assert manager.hash_mapping == {}

    await send(EventType.VLLM_BLOCK_STORED, VLLMBlockStoredEvent([103], token_ids=[5, 6]))
    await send(EventType.VLLM_BLOCK_STORED, VLLMBlockStoredEvent(
        [104], parent_block_hash=103, token_ids=[7, 8]
    ))
    assert set(manager.hash_mapping) == {103, 104}
