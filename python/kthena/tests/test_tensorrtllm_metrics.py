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

import pytest
from prometheus_client.parser import text_string_to_metric_families

from kthena.runtime.collect import process_metrics
from kthena.runtime.standard import MetricStandard

# Same payload as TestParseIterStatsJSON. The newest sample is the second object.
REAL_TRTLLM_METRICS = """
[
  {
    "numActiveRequests": 1,
    "numQueuedRequests": 2,
    "kvCacheStats": {
      "freeNumBlocks": 97,
      "maxNumBlocks": 100,
      "usedNumBlocks": 3
    }
  },
  {
    "numActiveRequests": 4,
    "numQueuedRequests": 0,
    "kvCacheStats": {
      "freeNumBlocks": 50,
      "maxNumBlocks": 100,
      "usedNumBlocks": 50
    }
  }
]
""".strip()

VLLM_GAUGE = """
# HELP vllm:num_requests_waiting Number of requests waiting.
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting 3
""".strip()


def _families(body: str, engine: str = "tensorrtllm"):
    output = asyncio.run(process_metrics(body, MetricStandard(engine)))
    return {
        metric.name: metric.samples[0].value
        for metric in text_string_to_metric_families(output.decode())
    }


def test_real_trtllm_payload_uses_newest_sample():
    got = _families(REAL_TRTLLM_METRICS)
    assert got["trtllm:num_requests_running"] == 4
    assert got["trtllm:num_requests_waiting"] == 0
    assert got["trtllm:kv_cache_usage_perc"] == 0.5
    assert got["kthena:num_requests_waiting"] == 0
    assert 1 not in got.values()


def test_empty_trtllm_list_has_no_samples():
    got = _families("[]")
    assert got == {}


def test_missing_fields_omit_those_gauges():
    got = _families('[{"numActiveRequests": 2, "kvCacheStats": {}}]')
    assert got == {"trtllm:num_requests_running": 2}


def test_null_fields_are_omitted():
    body = """[{
        "numActiveRequests": null,
        "numQueuedRequests": 5,
        "kvCacheStats": null
    }]"""
    got = _families(body)
    assert got == {
        "trtllm:num_requests_waiting": 5,
        "kthena:num_requests_waiting": 5,
    }


def test_kv_usage_uses_free_blocks_when_used_is_missing():
    body = """[{
        "kvCacheStats": {"freeNumBlocks": 25, "maxNumBlocks": 100}
    }]"""
    got = _families(body)
    assert got == {"trtllm:kv_cache_usage_perc": 0.75}


def test_non_positive_max_blocks_omits_kv_usage():
    body = """[{
        "numQueuedRequests": 1,
        "kvCacheStats": {"usedNumBlocks": 3, "maxNumBlocks": 0}
    }]"""
    got = _families(body)
    assert "trtllm:kv_cache_usage_perc" not in got
    assert got["kthena:num_requests_waiting"] == 1


def test_vllm_prometheus_text_is_unchanged():
    got = _families(VLLM_GAUGE, engine="vllm")
    assert got["vllm:num_requests_waiting"] == 3
    assert got["kthena:num_requests_waiting"] == 3
    assert "trtllm:num_requests_running" not in got


def test_vllm_still_rejects_tensorrtllm_json():
    with pytest.raises(ValueError, match="Failed to parse metric text"):
        _families(REAL_TRTLLM_METRICS, engine="vllm")
