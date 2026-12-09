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
from dataclasses import replace

import msgspec
import pytest

from kthena.runtime import zmq_subscriber
from kthena.runtime.vllm_config import get_vllm_config, offset_endpoint_port
from kthena.runtime.zmq_subscriber import VLLMZMQSubscriber


@pytest.mark.asyncio
async def test_vllm_subscriber_honors_configured_topic_filter(monkeypatch):
    sub = VLLMZMQSubscriber(pod_identifier="pod-a", model_name="m")
    sub.config = replace(sub.config, zmq_topic_filter="test-topic")
    processed_payloads = []

    class _FakeZMQ:
        def __init__(self):
            self.messages = [
                [b"wrong-topic", b"seq", b"wrong"],
                [b"test-topic", b"seq", b"right"],
            ]

        def socket(self, socket_type):
            return self

        def connect(self, endpoint):
            pass

        def setsockopt_string(self, option, value):
            pass

        def setsockopt(self, option, value):
            pass

        async def recv_multipart(self, flags):
            return self.messages.pop(0)

        def close(self):
            pass

        def term(self):
            pass

    fake_zmq = _FakeZMQ()
    monkeypatch.setattr(zmq_subscriber.zmq.asyncio, "Context", lambda: fake_zmq)

    async def process_message(payload, pod_identifier, model_name):
        processed_payloads.append(payload)
        sub.running = False

    sub._process_message = process_message
    sub.running = True

    await sub._run_subscriber()

    assert processed_payloads == [b"right"]


class _CapturePublisher:
    def __init__(self):
        self.events = []

    async def publish(self, event_data):
        self.events.append(event_data)


@pytest.mark.asyncio
async def test_process_message_decodes_legacy_array_format():
    sub = VLLMZMQSubscriber(pod_identifier="pod-a", model_name="m")
    publisher = _CapturePublisher()
    sub.event_publisher = publisher

    payload = msgspec.msgpack.encode(
        zmq_subscriber.KVEventBatch(
            ts=1.0,
            events=[
                zmq_subscriber.BlockStored(
                    block_hashes=[123, 456],
                    parent_block_hash=None,
                    token_ids=[1, 2, 3, 4],
                    block_size=2,
                    lora_id=None,
                )
            ],
        )
    )

    await sub._process_message(payload, "pod-a", "m")

    assert len(publisher.events) == 1
    assert publisher.events[0].vllm_event.block_hashes == [123, 456]


@pytest.mark.asyncio
async def test_process_message_decodes_new_map_format_with_bytes_hashes():
    sub = VLLMZMQSubscriber(pod_identifier="pod-a", model_name="m")
    publisher = _CapturePublisher()
    sub.event_publisher = publisher

    digest = bytes(range(32))
    # Newer vLLM: EventBatch is still an array, but each event is a tagged map
    # with sha256 bytes block hashes and extra fields the runtime must ignore.
    raw_batch = [
        2.0,
        [
            {
                "type": "BlockStored",
                "block_hashes": [digest],
                "parent_block_hash": None,
                "token_ids": [1, 2],
                "block_size": 2,
                "lora_id": None,
                "medium": "GPU",
                "lora_name": None,
                "kv_cache_spec_kind": "full_attention",
            },
            {"type": "BlockRemoved", "block_hashes": [digest], "medium": "GPU"},
            {"type": "AllBlocksCleared"},
        ],
        None,
    ]
    payload = msgspec.msgpack.encode(raw_batch)

    await sub._process_message(payload, "pod-a", "m")

    assert len(publisher.events) == 3
    expected_hash = int.from_bytes(digest, byteorder="big")
    assert publisher.events[0].vllm_event.block_hashes == [expected_hash]
    assert publisher.events[0].vllm_event.token_ids == [1, 2]
    assert publisher.events[1].vllm_event.block_hashes == [expected_hash]


@pytest.mark.asyncio
async def test_process_message_keeps_extra_keys_of_map_format():
    sub = VLLMZMQSubscriber(pod_identifier="pod-a", model_name="m")
    publisher = _CapturePublisher()
    sub.event_publisher = publisher

    # A block holding the start of an image and one holding the rest of it.
    raw_batch = [
        2.0,
        [
            {
                "type": "BlockStored",
                "block_hashes": [1, 2],
                "parent_block_hash": None,
                "token_ids": [1, 2, 9, 9, 9, 9, 3, 4],
                "block_size": 4,
                "lora_id": None,
                "extra_keys": [[["content:abc", 2]], ["my-lora", ["content:abc", -2], "salt"]],
            },
        ],
        None,
    ]
    await sub._process_message(msgspec.msgpack.encode(raw_batch), "pod-a", "m")

    assert len(publisher.events) == 1
    assert publisher.events[0].vllm_event.extra_keys == [
        [["content:abc", 2]], ["my-lora", ["content:abc", -2], "salt"]]


def test_offset_endpoint_port():
    assert offset_endpoint_port("tcp://localhost:5557", 0) == "tcp://localhost:5557"
    assert offset_endpoint_port("tcp://localhost:5557", 3) == "tcp://localhost:5560"
    assert offset_endpoint_port("ipc:///tmp/kv", 1) == "ipc:///tmp/kv_dp1"


def test_vllm_config_lists_endpoint_of_every_local_rank(monkeypatch):
    monkeypatch.setenv("VLLM_DATA_PARALLEL_SIZE_LOCAL", "2")
    monkeypatch.setenv("VLLM_DATA_PARALLEL_START_RANK", "2")

    config = get_vllm_config("pod-a", "m")

    assert config.zmq_endpoints == ["tcp://localhost:5559", "tcp://localhost:5560"]


@pytest.mark.asyncio
async def test_vllm_subscriber_connects_to_every_data_parallel_rank(monkeypatch):
    sub = VLLMZMQSubscriber(pod_identifier="pod-a", model_name="m")
    sub.config = replace(sub.config, data_parallel_size_local=2)
    connected = []

    class _FakeZMQ:
        def socket(self, socket_type):
            return self

        def connect(self, endpoint):
            connected.append(endpoint)

        def setsockopt_string(self, option, value):
            pass

        def setsockopt(self, option, value):
            pass

        async def recv_multipart(self, flags):
            sub.running = False
            raise zmq_subscriber.zmq.Again()

        def close(self):
            pass

        def term(self):
            pass

    monkeypatch.setattr(zmq_subscriber.zmq.asyncio, "Context", lambda: _FakeZMQ())
    sub.running = True

    await sub._run_subscriber()

    assert connected == ["tcp://localhost:5557", "tcp://localhost:5558"]
