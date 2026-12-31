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

import hashlib
import logging
import time
from typing import Any, List, Optional, Dict, Set, Tuple

from kthena.runtime.events import (
    EventHandler, EventType, EventData, VLLMEventData,
    VLLMBlockStoredEvent, VLLMBlockRemovedEvent,
    SGLangEventData, SGLangBlockStoredEvent, SGLangBlockRemovedEvent,
)
from kthena.runtime.redis_client import RedisClient, get_redis_client

logger = logging.getLogger(__name__)


def get_matrix_key_prefix() -> str:
    return "matrix:kv:block"


def get_vllm_mapping_key_prefix() -> str:
    return "vllm:kv:block"


def get_sglang_mapping_key_prefix() -> str:
    return "sglang:kv:block"


# TTL of the per-pod engine-hash to standardized-hash mapping key. It is
# independent of the router's kvCacheFieldFreshDuration: the router keeps the
# blocks a live pod stored since its containers last started, however old they
# are, while this key is the durable fallback used when the sidecar's in-memory
# mapping no longer has an engine hash (for example after a restart).
MAPPING_KEY_TTL_SECONDS = 86400

# Removes evicted blocks in one atomic step, so a failure cannot leave the pod
# in the matrix after its mapping is gone. Each block passes three KEYS: its
# mapping key, its ref set and its matrix key. ARGV[1] is the pod and ARGV[i + 1]
# the engine hash of block i. Blocks stored before the ref sets existed have no
# set, so SCARD is 0 and the pod is dropped as before.
REMOVE_BLOCKS_SCRIPT = """
local dropped = 0
for i = 1, #KEYS / 3 do
    local ref_key = KEYS[3 * i - 1]
    redis.call('DEL', KEYS[3 * i - 2])
    redis.call('SREM', ref_key, ARGV[i + 1])
    if redis.call('SCARD', ref_key) == 0 then
        redis.call('HDEL', KEYS[3 * i], ARGV[1])
        dropped = dropped + 1
    end
end
return dropped
"""


def compute_standardized_hash(token_ids: List[int],
                              mm_keys: Optional[List[Tuple[str, int]]] = None,
                              parent_std_hash: Optional[int] = None) -> int:
    """Hash a block of tokens the way the router does.

    The hashed bytes are parent_std_hash, the standardized hash of the block
    before it, if any, as a big-endian uint64, then the tokens, then the media
    items in the block, if any, each as the big-endian uint32 byte length of
    its identifier, the identifier and its offset relative to the block as a
    big-endian int64.
    computeStandardizedHashWithParent in pkg/kthena-router/scheduler/plugins/kvcache_aware.go
    must hash the same way; change both together.
    """
    if not token_ids:
        return 0
    token_bytes = b''.join(token_id.to_bytes(4, byteorder='big') for token_id in token_ids)
    for identifier, offset in mm_keys or ():
        encoded = identifier.encode()
        token_bytes += len(encoded).to_bytes(4, byteorder='big') + encoded
        token_bytes += offset.to_bytes(8, byteorder='big', signed=True)
    hash_obj = hashlib.sha256()
    if parent_std_hash is not None:
        hash_obj.update(parent_std_hash.to_bytes(8, byteorder='big'))
    hash_obj.update(token_bytes)
    full_hash = int.from_bytes(hash_obj.digest()[:8], byteorder='big')
    result = full_hash & 0x7FFFFFFFFFFFFFFF
    # Token ids are detokenizable prompt content, so they must never reach the logs.
    logger.debug(f"KVCacheManager: compute standardized hash={result}, tokens={len(token_ids)}")
    return result


def multimodal_block_keys(block_extra_keys: Optional[List[Any]]) -> List[Tuple[str, int]]:
    """Return the (identifier, offset) pairs of the media items among the extra
    keys vLLM reports for a block, in order, skipping other keys such as a
    LoRA name or a cache salt."""
    keys: List[Tuple[str, int]] = []
    for key in block_extra_keys or ():
        if not isinstance(key, (list, tuple)):
            continue
        # vLLM tags media keys as ("mm", identifier, offset) internally and
        # publishes them untagged; accept both.
        if len(key) == 3 and key[0] == "mm":
            key = key[1:]
        if (len(key) == 2 and isinstance(key[0], str)
                and isinstance(key[1], int) and not isinstance(key[1], bool)):
            keys.append((key[0], key[1]))
    return keys


def standardize_block_hashes(engine_hashes: List[int],
                             token_ids: List[int],
                             extra_keys: Optional[List[Any]] = None,
                             parent_std_hash: Optional[int] = None
                             ) -> Optional[List[Tuple[int, int]]]:
    """Split token_ids evenly across engine_hashes and pair each engine hash
    with its standardized prefix hash, continuing from parent_std_hash and
    covering the media items the engine reports in its extra keys.

    Returns None when the token count does not divide evenly across the hashes,
    or when the extra keys are not one entry per hash.
    """
    if not engine_hashes or not token_ids:
        return None

    block_size = len(token_ids) // len(engine_hashes)
    if block_size == 0 or len(token_ids) % len(engine_hashes) != 0:
        logger.error(
            f"Token count ({len(token_ids)}) cannot match block size with "
            f"{len(engine_hashes)} hashes")
        return None
    if extra_keys is not None and len(extra_keys) != len(engine_hashes):
        logger.error(
            f"Extra keys count ({len(extra_keys)}) does not match "
            f"{len(engine_hashes)} hashes")
        return None

    pairs: List[Tuple[int, int]] = []
    for i, engine_hash in enumerate(engine_hashes):
        block_tokens = token_ids[i * block_size:(i + 1) * block_size]
        mm_keys = multimodal_block_keys(extra_keys[i]) if extra_keys else None
        parent_std_hash = compute_standardized_hash(block_tokens, mm_keys, parent_std_hash=parent_std_hash)
        pairs.append((engine_hash, parent_std_hash))
    return pairs


class VLLMKVCacheRedisManager:

    MAPPING_KEY_PREFIX: str = "vllm:kv:block"
    # Set of the engine hashes a pod currently holds for one standardized hash.
    # The same blocks under another LoRA adapter or cache salt have different
    # engine hashes but the same standardized hash, so the pod may only leave
    # the matrix with the last one.
    # The sets are reset when a new engine event stream starts (reset_block_refs).
    REF_KEY_PREFIX: str = "vllm:kv:ref"

    def __init__(self, redis_client: Optional[RedisClient] = None):
        self.redis_client = redis_client or get_redis_client()
        self.hash_mapping: Dict[int, int] = {}

    @staticmethod
    def _get_matrix_block_key(model_name: str, chunk_hash: int) -> str:
        return f"{get_matrix_key_prefix()}:{model_name}@{chunk_hash}"

    @classmethod
    def _get_hash_mapping_key(cls, engine_hash: int, pod_identifier: str) -> str:
        return f"{cls.MAPPING_KEY_PREFIX}:{pod_identifier}@{engine_hash}"

    @classmethod
    def _get_ref_key(cls, std_hash: int, pod_identifier: str) -> str:
        return f"{cls.REF_KEY_PREFIX}:{pod_identifier}@{std_hash}"

    async def add_blocks(self, model_name: str, block_hashes: List[int],
                         pod_identifier: str, token_ids: Optional[List[int]] = None,
                         extra_keys: Optional[List[Any]] = None,
                         parent_block_hash: Optional[int] = None) -> bool:
        if not block_hashes or not model_name or not pod_identifier:
            return not block_hashes

        if not token_ids:
            return True

        try:
            client = await self.redis_client.get_connection()
            parent_std_hash = None
            if parent_block_hash is not None:
                parent_std_hash = await self._get_std_hash(
                    parent_block_hash, pod_identifier)
                if parent_std_hash is None:
                    logger.warning("Skipping BlockStored for %s on %s: unknown parent %s",
                                   model_name, pod_identifier, parent_block_hash)
                    return False
            pipe = client.pipeline()
            timestamp = str(int(time.time()))

            success = await self._process_token_blocks_with_mapping(
                model_name, block_hashes, token_ids, pod_identifier, timestamp, pipe,
                extra_keys, parent_std_hash=parent_std_hash)

            if not success:
                return False

            await pipe.execute()

            logger.info(
                f"Runtime Redis Write - Model: {model_name}, Pod: {pod_identifier}, "
                f"Count: {len(block_hashes)}")
            return True

        except Exception as e:
            logger.error(f"Error adding blocks to Redis: {e}")
            return False

    async def _process_token_blocks_with_mapping(self, model_name: str, engine_hashes: List[int],
                                                 token_ids: List[int], pod_identifier: str,
                                                 timestamp: str, pipe,
                                                 extra_keys: Optional[List[Any]] = None,
                                                 parent_std_hash: Optional[int] = None) -> bool:
        pairs = standardize_block_hashes(engine_hashes, token_ids, extra_keys, parent_std_hash=parent_std_hash)
        if pairs is None:
            return False

        for engine_hash, std_hash in pairs:
            matrix_block_key = self._get_matrix_block_key(model_name, std_hash)
            self.hash_mapping[engine_hash] = std_hash
            mapping_key = self._get_hash_mapping_key(engine_hash, pod_identifier)
            pipe.set(mapping_key, str(std_hash))
            pipe.expire(mapping_key, MAPPING_KEY_TTL_SECONDS)
            pipe.hset(matrix_block_key, pod_identifier, timestamp)
            ref_key = self._get_ref_key(std_hash, pod_identifier)
            pipe.sadd(ref_key, str(engine_hash))
            pipe.expire(ref_key, MAPPING_KEY_TTL_SECONDS)
        return True

    async def remove_blocks(self, model_name: str, block_hashes: List[int],
                            pod_identifier: str) -> int:
        if not block_hashes:
            return 0

        if not model_name or not pod_identifier:
            return 0

        try:
            # (engine hash, standardized hash) of every block that resolved.
            removals: List[Tuple[int, int]] = []
            unresolved = 0

            for engine_hash in block_hashes:
                std_hash = await self._get_std_hash(engine_hash, pod_identifier)

                if std_hash is None:
                    unresolved += 1
                    continue

                removals.append((engine_hash, std_hash))

                self.hash_mapping.pop(engine_hash, None)

            if unresolved:
                # The owner field stays in the block hash on purpose: without
                # the standardized hash it cannot be addressed. Warn instead of
                # leaving it behind silently, because the router keeps crediting
                # this pod for blocks the engine has already dropped.
                logger.warning(
                    "Could not resolve %d/%d removed blocks for model %s, pod %s",
                    unresolved, len(block_hashes), model_name, pod_identifier)

            if not removals:
                return 0

            # DEL, SREM and HDEL are idempotent and SCARD is read again, so
            # running the script again after a connection error is safe.
            await self.redis_client._execute_with_retry(
                self._apply_removals, model_name, pod_identifier, removals)

            removed_count = len(block_hashes) - unresolved
            logger.info(f"Removed {removed_count} blocks for model {model_name}, pod {pod_identifier}")
            return removed_count

        except Exception as e:
            logger.error(f"Error removing blocks from Redis: {e}")
            return 0

    async def _apply_removals(self, model_name: str, pod_identifier: str,
                              removals: List[Tuple[int, int]]) -> None:
        keys = []
        args = [pod_identifier]
        for engine_hash, std_hash in removals:
            keys.append(self._get_hash_mapping_key(engine_hash, pod_identifier))
            keys.append(self._get_ref_key(std_hash, pod_identifier))
            keys.append(self._get_matrix_block_key(model_name, std_hash))
            args.append(str(engine_hash))
        client = await self.redis_client.get_connection()
        await client.eval(REMOVE_BLOCKS_SCRIPT, len(keys), *keys, *args)

    async def _get_mapping_value(self, key: str) -> Optional[str]:
        """Read one mapping key, retrying a failed read like a failed write.

        Resolution runs before the deletion batch, so a read that gives up
        after one attempt drops the whole batch, and the engine does not resend
        a BlockRemoved event.
        """
        async def get_once():
            client = await self.redis_client.get_connection()
            return await client.get(key)

        return await self.redis_client._execute_with_retry(get_once)

    async def _get_std_hash(self, engine_hash: int, pod_identifier: str = None) -> Optional[int]:
        std_hash = self.hash_mapping.get(engine_hash)

        if std_hash is None:
            if pod_identifier:
                std_hash_str = await self._get_mapping_value(
                    self._get_hash_mapping_key(engine_hash, pod_identifier))
                if std_hash_str:
                    std_hash = int(std_hash_str)
                    self.hash_mapping[engine_hash] = std_hash
            else:
                pattern = f"{self.MAPPING_KEY_PREFIX}:*@{engine_hash}"
                keys = await self.redis_client.scan_keys(pattern)
                if keys:
                    std_hash_str = await self._get_mapping_value(keys[0])
                    if std_hash_str:
                        std_hash = int(std_hash_str)
                        self.hash_mapping[engine_hash] = std_hash

        return std_hash

    @staticmethod
    async def get_standardized_hashes(token_blocks: List[List[int]]) -> List[int]:
        std_hashes = []
        parent_std_hash = None
        for token_block in token_blocks:
            if len(token_block) > 0:
                parent_std_hash = compute_standardized_hash(token_block, parent_std_hash=parent_std_hash)
                std_hashes.append(parent_std_hash)

        return std_hashes

    async def check_blocks_exist(self, model_name: str, std_hashes: List[int]) -> List[bool]:
        if not std_hashes:
            return []

        try:
            client = await self.redis_client.get_connection()
            pipe = client.pipeline()

            for std_hash in std_hashes:
                matrix_block_key = self._get_matrix_block_key(model_name, std_hash)
                pipe.exists(matrix_block_key)

            results = await pipe.execute()
            return [bool(result) for result in results]

        except Exception as e:
            logger.error(f"Error checking block existence: {e}")
            return [False] * len(std_hashes)

    async def clear_all_blocks(self, model_name: str, pod_identifier: str) -> int:
        if not model_name or not pod_identifier:
            return 0

        try:
            pod_field = pod_identifier
            matrix_pattern = f"{get_matrix_key_prefix()}:{model_name}@*"
            mapping_pattern = f"{self.MAPPING_KEY_PREFIX}:{pod_identifier}@*"
            ref_pattern = f"{self.REF_KEY_PREFIX}:{pod_identifier}@*"

            matrix_keys = await self.redis_client.scan_keys(matrix_pattern)
            mapping_keys = await self.redis_client.scan_keys(mapping_pattern)
            ref_keys = await self.redis_client.scan_keys(ref_pattern)

            if not matrix_keys:
                if mapping_keys or ref_keys:
                    client = await self.redis_client.get_connection()
                    pipe = client.pipeline()
                    for key in mapping_keys + ref_keys:
                        pipe.delete(key)
                    await pipe.execute()
                    logger.info(f"Cleared {len(mapping_keys)} mapping keys for pod {pod_identifier}")
                return 0

            client = await self.redis_client.get_connection()
            pipe = client.pipeline()

            for key in matrix_keys:
                pipe.hdel(key, pod_field)

            for key in mapping_keys + ref_keys:
                pipe.delete(key)

            results = await pipe.execute()
            deleted_count = sum(1 for result in results[:len(matrix_keys)] if result > 0)

            logger.info(
                f"Cleared {deleted_count} matrix blocks and {len(mapping_keys)} mapping keys "
                f"for model {model_name}, pod {pod_identifier}")
            return deleted_count

        except Exception as e:
            logger.error(f"Error clearing blocks from Redis: {e}")
            return 0

    async def reset_block_refs(self, pod_identifier: str) -> int:
        """Delete the pod's ref sets when a new engine event stream starts.

        An engine that restarts loses its cache without sending removal events,
        so the members from before would keep the pod in the matrix after its
        last real copy of a block is evicted. Blocks stored before the reset are
        then dropped on their first eviction, as before the ref sets existed.
        """
        if not pod_identifier:
            return 0

        try:
            ref_keys = await self.redis_client.scan_keys(f"{self.REF_KEY_PREFIX}:{pod_identifier}@*")
            if ref_keys:
                client = await self.redis_client.get_connection()
                pipe = client.pipeline()
                for key in ref_keys:
                    pipe.delete(key)
                await pipe.execute()

            logger.info(f"Reset {len(ref_keys)} block ref sets for pod {pod_identifier}")
            return len(ref_keys)

        except Exception as e:
            logger.error(f"Error resetting block refs in Redis: {e}")
            return 0


class VLLMKVCacheEventHandler(EventHandler):

    # kv_manager may be any object implementing add_blocks / remove_blocks /
    # clear_all_blocks, e.g. VLLMKVCacheRedisManager or MemoryKVCacheManager.
    def __init__(self, kv_manager=None):
        self.kv_manager = kv_manager or VLLMKVCacheRedisManager()

    async def handle(self, event_data: EventData) -> None:
        if not event_data:
            return

        try:
            if not isinstance(event_data, VLLMEventData):
                return

            logger.info(
                f"Handling vLLM event: {event_data.event_type.value} "
                f"for model={event_data.model_name}, pod={event_data.pod_identifier}")

            if event_data.event_type == EventType.VLLM_BLOCK_STORED:
                await self._handle_block_stored(event_data)
            elif event_data.event_type == EventType.VLLM_BLOCK_REMOVED:
                await self._handle_block_removed(event_data)
            elif event_data.event_type == EventType.VLLM_ALL_BLOCKS_CLEARED:
                await self._handle_all_blocks_cleared(event_data)
            elif event_data.event_type == EventType.VLLM_STREAM_STARTED:
                await self._handle_stream_started(event_data)

            logger.info(f"Successfully handled vLLM event: {event_data.event_type.value}")

        except Exception as e:
            event_type = getattr(event_data, 'event_type', 'unknown')
            logger.error(f"Error handling vLLM event {event_type}: {e}")

    async def _handle_block_stored(self, event_data: VLLMEventData) -> None:
        if not isinstance(event_data.vllm_event, VLLMBlockStoredEvent):
            return

        block_event = event_data.vllm_event
        await self.kv_manager.add_blocks(
            model_name=event_data.model_name,
            block_hashes=block_event.block_hashes,
            pod_identifier=event_data.pod_identifier,
            token_ids=block_event.token_ids,
            extra_keys=block_event.extra_keys,
            parent_block_hash=block_event.parent_block_hash,
        )

    async def _handle_block_removed(self, event_data: VLLMEventData) -> None:
        if not isinstance(event_data.vllm_event, VLLMBlockRemovedEvent):
            return

        block_event = event_data.vllm_event
        await self.kv_manager.remove_blocks(
            model_name=event_data.model_name,
            block_hashes=block_event.block_hashes,
            pod_identifier=event_data.pod_identifier
        )

    async def _handle_all_blocks_cleared(self, event_data: VLLMEventData) -> None:
        await self.kv_manager.clear_all_blocks(
            model_name=event_data.model_name,
            pod_identifier=event_data.pod_identifier
        )

    async def _handle_stream_started(self, event_data: VLLMEventData) -> None:
        # Only the Redis manager keeps ref sets outside the sidecar process.
        if isinstance(self.kv_manager, VLLMKVCacheRedisManager):
            await self.kv_manager.reset_block_refs(event_data.pod_identifier)


def get_vllm_kv_cache_handler(kv_manager=None) -> VLLMKVCacheEventHandler:
    return VLLMKVCacheEventHandler(kv_manager)


class SGLangKVCacheRedisManager(VLLMKVCacheRedisManager):
    "KV cache Redis manager for SGLang. Reuses the vLLM logic."

    MAPPING_KEY_PREFIX: str = "sglang:kv:block"
    REF_KEY_PREFIX: str = "sglang:kv:ref"


class SGLangKVCacheEventHandler(EventHandler):

    # kv_manager may be any object implementing add_blocks / remove_blocks /
    # clear_all_blocks, e.g. SGLangKVCacheRedisManager or MemoryKVCacheManager.
    def __init__(self, kv_manager=None):
        self.kv_manager = kv_manager or SGLangKVCacheRedisManager()
        # Engine hashes of salted blocks that were kept out of the index, so
        # that their removal is not reported as a block that cannot be resolved.
        self._salted_hashes: Set[int] = set()

    async def handle(self, event_data: EventData) -> None:
        if not event_data:
            return

        try:
            if not isinstance(event_data, SGLangEventData):
                return

            logger.info(
                f"Handling SGLang event: {event_data.event_type.value} "
                f"for model={event_data.model_name}, pod={event_data.pod_identifier}")

            if event_data.event_type == EventType.SGLANG_BLOCK_STORED:
                await self._handle_block_stored(event_data)
            elif event_data.event_type == EventType.SGLANG_BLOCK_REMOVED:
                await self._handle_block_removed(event_data)
            elif event_data.event_type == EventType.SGLANG_ALL_BLOCKS_CLEARED:
                await self._handle_all_blocks_cleared(event_data)
            elif event_data.event_type == EventType.SGLANG_STREAM_STARTED:
                await self._handle_stream_started(event_data)

            logger.info(f"Successfully handled SGLang event: {event_data.event_type.value}")

        except Exception as e:
            event_type = getattr(event_data, 'event_type', 'unknown')
            logger.error(f"Error handling SGLang event {event_type}: {e}")

    async def _handle_block_stored(self, event_data: SGLangEventData) -> None:
        if not isinstance(event_data.sglang_event, SGLangBlockStoredEvent):
            return

        block_event = event_data.sglang_event
        if block_event.cache_salt is not None:
            # SGLang reuses a salted block only for requests with the same
            # salt. The standardized hash is computed from the tokens and the
            # parent only, and the router does not match salts, so an indexed
            # salted block would look reusable by any request with the same
            # tokens. Keep it out of the index.
            self._salted_hashes.update(block_event.block_hashes)
            return

        await self.kv_manager.add_blocks(
            model_name=event_data.model_name,
            block_hashes=block_event.block_hashes,
            pod_identifier=event_data.pod_identifier,
            token_ids=block_event.token_ids,
            parent_block_hash=block_event.parent_block_hash,
        )

    async def _handle_block_removed(self, event_data: SGLangEventData) -> None:
        if not isinstance(event_data.sglang_event, SGLangBlockRemovedEvent):
            return

        block_event = event_data.sglang_event
        # Salted blocks were never indexed, so there is nothing to remove.
        block_hashes = [h for h in block_event.block_hashes if h not in self._salted_hashes]
        self._salted_hashes.difference_update(block_event.block_hashes)
        if not block_hashes:
            return

        await self.kv_manager.remove_blocks(
            model_name=event_data.model_name,
            block_hashes=block_hashes,
            pod_identifier=event_data.pod_identifier,
        )

    async def _handle_all_blocks_cleared(self, event_data: SGLangEventData) -> None:
        self._salted_hashes.clear()
        await self.kv_manager.clear_all_blocks(
            model_name=event_data.model_name,
            pod_identifier=event_data.pod_identifier,
        )

    async def _handle_stream_started(self, event_data: SGLangEventData) -> None:
        if isinstance(self.kv_manager, VLLMKVCacheRedisManager):
            await self.kv_manager.reset_block_refs(event_data.pod_identifier)


def get_sglang_kv_cache_handler(kv_manager=None) -> SGLangKVCacheEventHandler:
    return SGLangKVCacheEventHandler(kv_manager)
