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

from typing import Dict, Optional, List
from enum import Enum

from prometheus_client import Metric
from kthena.runtime.metric import MetricOperator, RenameMetric


class EngineType(Enum):
    VLLM = "vllm"
    SGLANG = "sglang"
    VLLM_DISAGGREGATED = "vllmdisaggregated"
    TENSORRTLLM = "tensorrtllm"


class StandardMetricNames:
    GENERATION_TOKENS = "kthena:generation_tokens"
    NUM_REQUESTS_WAITING = "kthena:num_requests_waiting"
    TIME_TO_FIRST_TOKEN_SECONDS = "kthena:time_to_first_token_seconds"
    TIME_PER_OUTPUT_TOKEN_SECONDS = "kthena:time_per_output_token_seconds"
    E2E_REQUEST_LATENCY_SECONDS = "kthena:e2e_request_latency_seconds"


class SGLangWaitingRequests(RenameMetric):
    """Expose a pipeline's waiting requests once even when several stages report them."""

    def process(self, origin_metric: Metric) -> Metric:
        metric = super().process(origin_metric)
        queues = {}
        for sample in metric.samples:
            # Other labels can distinguish independent queues, including attention-DP
            # shards that SGLang labels with tp_rank but no dp_rank.
            key = frozenset((name, value) for name, value in sample.labels.items() if name != "pp_rank")
            previous = queues.get(key)
            # Prefer stage zero. If it is absent, still pick a stage consistently across scrapes.
            if previous is None or sample.labels.get("pp_rank", "") < previous.labels.get("pp_rank", ""):
                queues[key] = sample
        # A queue keeps the same series when a different pipeline stage reports it.
        metric.samples = [sample._replace(labels=dict(labels)) for labels, sample in queues.items()]
        return metric


STANDARD_RULES: Dict[str, List[MetricOperator]] = {
    EngineType.VLLM.value: [
        RenameMetric(
            "vllm:generation_tokens",
            StandardMetricNames.GENERATION_TOKENS,
        ),
        RenameMetric(
            "vllm:num_requests_waiting", StandardMetricNames.NUM_REQUESTS_WAITING
        ),
        RenameMetric(
            "vllm:time_to_first_token_seconds",
            StandardMetricNames.TIME_TO_FIRST_TOKEN_SECONDS,
        ),
        # vLLM 0.10.2 added vllm:inter_token_latency_seconds as the new name of
        # this histogram, 0.12 hid the old name by default and 0.15 removed it.
        # Both rules stay, so every vLLM version maps to the same standard
        # name. A version that exposes both names still yields one standard
        # family (see MetricAdapter).
        RenameMetric(
            "vllm:time_per_output_token_seconds",
            StandardMetricNames.TIME_PER_OUTPUT_TOKEN_SECONDS,
        ),
        RenameMetric(
            "vllm:inter_token_latency_seconds",
            StandardMetricNames.TIME_PER_OUTPUT_TOKEN_SECONDS,
        ),
        RenameMetric(
            "vllm:e2e_request_latency_seconds",
            StandardMetricNames.E2E_REQUEST_LATENCY_SECONDS,
        ),
    ],
    EngineType.SGLANG.value: [
        RenameMetric(
            "sglang:generation_tokens",
            StandardMetricNames.GENERATION_TOKENS,
        ),
        # SGLang publishes priority breakdowns beside each scheduler's total.
        SGLangWaitingRequests(
            "sglang:num_queue_reqs",
            StandardMetricNames.NUM_REQUESTS_WAITING,
            sample_filter=lambda sample: not sample.labels.get("priority"),
        ),
        RenameMetric(
            "sglang:time_to_first_token_seconds",
            StandardMetricNames.TIME_TO_FIRST_TOKEN_SECONDS,
        ),
        RenameMetric(
            "sglang:inter_token_latency_seconds",
            StandardMetricNames.TIME_PER_OUTPUT_TOKEN_SECONDS,
        ),
        RenameMetric(
            "sglang:e2e_request_latency_seconds",
            StandardMetricNames.E2E_REQUEST_LATENCY_SECONDS,
        ),
    ],
    EngineType.TENSORRTLLM.value: [],
}


class UnsupportedEngineError(ValueError):
    pass


class MetricStandard:

    def __init__(self, engine: str):
        self.engine = self._get_real_engine_type(engine)
        self.metric_operators_dict = self._build_operators_dict()

    def _get_real_engine_type(self, engine: str) -> EngineType:
        if engine.lower() in {
            EngineType.VLLM.value,
            EngineType.VLLM_DISAGGREGATED.value,
        }:
            return EngineType.VLLM
        if engine.lower() == EngineType.SGLANG.value:
            return EngineType.SGLANG
        if engine.lower() == EngineType.TENSORRTLLM.value:
            return EngineType.TENSORRTLLM
        supported_engines = list(STANDARD_RULES.keys())
        raise UnsupportedEngineError(
            f"Unsupported engine: {engine}. "
            f"Supported engine: {', '.join(supported_engines)}"
        )

    def _build_operators_dict(self) -> Dict[str, MetricOperator]:
        if self.engine.value not in STANDARD_RULES:
            supported_engines = list(STANDARD_RULES.keys())
            raise UnsupportedEngineError(
                f"Unsupported engine: {self.engine.value}. "
                f"Supported engine: {', '.join(supported_engines)}"
            )

        return {
            operator.register_name(): operator
            for operator in STANDARD_RULES[self.engine.value]
        }

    def process(self, origin_metric: Metric) -> Optional[Metric]:
        if not self.metric_operators_dict:
            return None

        operator = self.metric_operators_dict.get(origin_metric.name)
        if operator is None:
            return None

        return operator.process(origin_metric)

    def is_supported_metric(self, metric_name: str) -> bool:
        return metric_name in self.metric_operators_dict

    def get_supported_metrics(self) -> List[str]:
        return list(self.metric_operators_dict.keys())
