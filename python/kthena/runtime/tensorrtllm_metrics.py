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

"""Convert a trtllm-serve /metrics JSON array into Prometheus text.

Field selection matches parseIterStatsJSON in the router: the newest sample,
numActiveRequests, numQueuedRequests, and KV usage from usedNumBlocks or,
when that is absent, maxNumBlocks - freeNumBlocks.
"""

import json
from typing import Any, Optional

# Same gauge names as pkg/kthena-router/backend/tensorrtllm/metrics.go.
NUM_REQUESTS_RUNNING = "trtllm:num_requests_running"
NUM_REQUESTS_WAITING = "trtllm:num_requests_waiting"
KV_CACHE_USAGE = "trtllm:kv_cache_usage_perc"

_EMPTY = "# tensorrt-llm returned no iteration stats\n"


def iter_stats_to_prometheus(body: str) -> str:
    """Return Prometheus text for the newest iteration sample.

    An empty array is a normal drain and yields a comment with no samples.
    """
    text = body.strip()
    if not text:
        return _EMPTY

    try:
        payload = json.loads(text)
    except json.JSONDecodeError as exc:
        raise ValueError(f"tensorrt-llm metrics are not JSON: {exc}") from exc
    if not isinstance(payload, list):
        raise ValueError("tensorrt-llm metrics must be a JSON array")
    if not payload:
        return _EMPTY

    latest = payload[-1]
    if not isinstance(latest, dict):
        raise ValueError("tensorrt-llm metrics sample must be an object")

    lines = []
    running = _optional_number(latest, "numActiveRequests")
    if running is not None:
        lines.extend(_gauge(
            NUM_REQUESTS_RUNNING,
            "Active requests in the newest TensorRT-LLM iteration.",
            running,
        ))
    waiting = _optional_number(latest, "numQueuedRequests")
    if waiting is not None:
        lines.extend(_gauge(
            NUM_REQUESTS_WAITING,
            "Queued requests in the newest TensorRT-LLM iteration.",
            waiting,
        ))
    usage = _kv_usage_fraction(latest.get("kvCacheStats"))
    if usage is not None:
        lines.extend(_gauge(
            KV_CACHE_USAGE,
            "KV cache usage fraction in the newest TensorRT-LLM iteration.",
            usage,
        ))
    if not lines:
        return _EMPTY
    return "\n".join(lines) + "\n"


def _gauge(name: str, help_text: str, value: float) -> list[str]:
    return [
        f"# HELP {name} {help_text}",
        f"# TYPE {name} gauge",
        f"{name} {_format_value(value)}",
    ]


def _format_value(value: float) -> str:
    if value.is_integer() and abs(value) < 1e15:
        return str(int(value))
    return format(value, ".16g")


def _optional_number(sample: dict[str, Any], key: str) -> Optional[float]:
    if key not in sample or sample[key] is None:
        return None
    return _as_float(sample[key], key)


def _as_float(value: Any, key: str) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise ValueError(f"tensorrt-llm field {key} is not a number")
    return float(value)


def _kv_usage_fraction(stats: Any) -> Optional[float]:
    if stats is None:
        return None
    if not isinstance(stats, dict):
        raise ValueError("tensorrt-llm field kvCacheStats must be an object")
    if "maxNumBlocks" not in stats or stats["maxNumBlocks"] is None:
        return None
    max_blocks = _as_float(stats["maxNumBlocks"], "maxNumBlocks")
    if max_blocks <= 0:
        return None
    if "usedNumBlocks" in stats and stats["usedNumBlocks"] is not None:
        used = _as_float(stats["usedNumBlocks"], "usedNumBlocks")
    elif "freeNumBlocks" in stats and stats["freeNumBlocks"] is not None:
        used = max_blocks - _as_float(stats["freeNumBlocks"], "freeNumBlocks")
    else:
        return None
    return used / max_blocks
