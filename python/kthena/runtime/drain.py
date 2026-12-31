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
import logging
from pathlib import Path

import httpx
from prometheus_client.parser import text_string_to_metric_families

from kthena.runtime.standard import EngineType, MetricStandard, StandardMetricNames

logger = logging.getLogger(__name__)
POLL_SECONDS = 5
SCRAPE_SECONDS = 2
TERMINATION_LOG = Path("/dev/termination-log")


def _record_drain_result(result: str) -> None:
    """Keep only the latest drain failure across in-place engine restarts."""
    prefix = b"Kthena drain incomplete: "
    try:
        with TERMINATION_LOG.open("r+b") as log:
            previous = log.read(len(prefix))
            if previous and previous != prefix:
                return  # Preserve diagnostics from other Runtime components.
            log.seek(0)
            if result != "drained":
                log.write(prefix + result.encode())
            log.truncate()
    except FileNotFoundError:
        # Kubernetes mounts this file only when using the default termination path.
        return
    except OSError as exc:
        logger.warning("Could not record drain result in %s: %s", TERMINATION_LOG, exc)


def is_idle(text: str, standards: list[MetricStandard]) -> bool:
    """Require a complete pair of zero gauges for each reported engine instance."""
    required = {StandardMetricNames.NUM_REQUESTS_RUNNING, StandardMetricNames.NUM_REQUESTS_WAITING}
    seen = {}
    for family in text_string_to_metric_families(text):
        for standard in standards:
            metric = standard.process(family)
            if metric is None or metric.name not in required:
                continue
            for sample in metric.samples:
                if sample.value != 0:
                    return False
                key = (standard.engine, frozenset(sample.labels.items()))
                seen.setdefault(key, set()).add(metric.name)
    if not seen or any(names != required for names in seen.values()):
        raise ValueError("incomplete running/waiting metrics")
    return True


class DrainManager:
    """Share only the active wait; a restarted engine needs a fresh sample."""

    def __init__(self, url: str, standard: MetricStandard | None, budget: int, buffer: int):
        self.url = url
        self.standards = [standard] if standard else [
            MetricStandard(EngineType.VLLM.value), MetricStandard(EngineType.SGLANG.value)
        ]
        self.budget = budget
        self.buffer = buffer
        self.task: asyncio.Task | None = None

    async def drain(self, client: httpx.AsyncClient) -> str:
        if self.task is None or self.task.done():
            self.task = asyncio.create_task(self._run(client))
        return await asyncio.shield(self.task)

    async def _run(self, client: httpx.AsyncClient) -> str:
        result = await self._wait(client)
        _record_drain_result(result)
        return result

    async def _poll(self, client: httpx.AsyncClient) -> None:
        while True:
            try:
                response = await client.get(self.url, timeout=SCRAPE_SECONDS)
                response.raise_for_status()
                if await asyncio.to_thread(is_idle, response.text, self.standards):
                    return
            except (httpx.HTTPError, ValueError) as exc:
                logger.warning("Drain metrics unavailable (%s); retrying", type(exc).__name__)
            await asyncio.sleep(POLL_SECONDS)

    async def _wait(self, client: httpx.AsyncClient) -> str:
        loop = asyncio.get_running_loop()
        deadline = loop.time() + self.budget
        try:
            await asyncio.wait_for(self._poll(client), timeout=self.budget)
        except asyncio.TimeoutError:
            logger.warning("Drain timed out after %ss", self.budget)
            return "timeout"

        remaining = max(0, deadline - loop.time())
        await asyncio.sleep(min(self.buffer, remaining))
        if self.buffer > remaining:
            logger.warning("Drain KV buffer truncated from %ss to %.2fs", self.buffer, remaining)
            return "buffer_truncated"
        logger.info("Drain completed")
        return "drained"
