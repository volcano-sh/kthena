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

import pytest

from kthena.runtime.collect import MetricAdapter
from kthena.runtime.standard import MetricStandard, UnsupportedEngineError

SGLANG_PROMETHEUS_METRICS = """
# HELP sglang:cache_hit_rate The cache hit rate
# TYPE sglang:cache_hit_rate gauge
sglang:cache_hit_rate{model_name="meta-llama/Llama-3.1-8B-Instruct"} 0.007507552643049313
# HELP sglang:time_to_first_token_seconds Histogram of time to first token in seconds.
# TYPE sglang:time_to_first_token_seconds histogram
sglang:time_to_first_token_seconds_sum{model_name="meta-llama/Llama-3.1-8B-Instruct"} 2.3518979474117756e+06
sglang:time_to_first_token_seconds_bucket{le="0.001",model_name="meta-llama/Llama-3.1-8B-Instruct"} 0.0
sglang:time_to_first_token_seconds_bucket{le="0.005",model_name="meta-llama/Llama-3.1-8B-Instruct"} 0.0
sglang:time_to_first_token_seconds_bucket{le="0.08",model_name="meta-llama/Llama-3.1-8B-Instruct"} 6.0
sglang:time_to_first_token_seconds_bucket{le="+Inf",model_name="meta-llama/Llama-3.1-8B-Instruct"} 11008.0
sglang:time_to_first_token_seconds_count{model_name="meta-llama/Llama-3.1-8B-Instruct"} 11008.0
""".strip()


def test_build_operators_dict_with_valid_engine():
    engine_name = "sglang"
    metric_standard1 = MetricStandard(engine_name)
    assert isinstance(metric_standard1.metric_operators_dict, dict)

    engine_name = "sglang"
    metric_standard2 = MetricStandard(engine_name)
    assert (
        metric_standard1.metric_operators_dict == metric_standard2.metric_operators_dict
    )


def test_build_operators_dict_with_invalid_engine():
    invalid_engine_name = "invalid_engine"

    with pytest.raises(
        UnsupportedEngineError,
        match=r"Unsupported engine: invalid_engine.*Supported engine: vllm, sglang"
              r"|Supported engine: \['vllm', 'sglang'\]",
    ):
        MetricStandard(invalid_engine_name)


@pytest.fixture
def mock_metric_standard():
    # Assuming MetricStandard requires an engine parameter
    return MetricStandard("sglang")


def test_metric_adapter_initialization_with_valid_input():
    standard = MetricStandard("sglang")
    adapter = MetricAdapter(SGLANG_PROMETHEUS_METRICS, standard)
    assert len(adapter.metrics) == 3


def test_metric_adapter_initialization_with_invalid_metric_text():
    invalid_metric_text = """
    # HELP invalid_metric Invalid metric format
    INVALID_TYPE invalid_metric 1
    """
    standard = MetricStandard("sglang")

    with pytest.raises(ValueError):
        MetricAdapter(invalid_metric_text, standard)


def test_metric_adapter_initialization_with_exception_in_standard():
    class FailingMetricStandard(MetricStandard):
        def process(self, origin_metric):
            raise RuntimeError("Processing error")

    standard = FailingMetricStandard("sglang")

    with pytest.raises(RuntimeError):
        MetricAdapter(SGLANG_PROMETHEUS_METRICS, standard)


def test_metric_adapter_handles_empty_metrics():
    empty_metric_text = ""
    standard = MetricStandard("sglang")

    adapter = MetricAdapter(empty_metric_text, standard)
    assert len(adapter.metrics) == 0
VLLM_COUNTER_METRICS = """
# HELP vllm:generation_tokens_total Number of generation tokens processed.
# TYPE vllm:generation_tokens_total counter
vllm:generation_tokens_total{model_name="m"} 42.0
""".strip()

SGLANG_COUNTER_METRICS = """
# HELP sglang:generation_tokens_total Number of generation tokens processed.
# TYPE sglang:generation_tokens_total counter
sglang:generation_tokens_total{model_name="m"} 7.0
""".strip()


def _standardized(adapter, name):
    return [m for m in adapter.metrics if m.name == name]


def test_vllm_counter_rename_survives_parser_family_munging():
    # The parser strips _total from a counter FAMILY name, so the rule must
    # match the munged family and the samples must come back out with _total.
    standard = MetricStandard("vllm")
    adapter = MetricAdapter(VLLM_COUNTER_METRICS, standard)

    twins = _standardized(adapter, "kthena:generation_tokens")
    assert len(twins) == 1, [m.name for m in adapter.metrics]
    twin = twins[0]
    assert twin.type == "counter"
    sample_names = [s.name for s in twin.samples]
    assert "kthena:generation_tokens_total" in sample_names
    total = next(s for s in twin.samples if s.name == "kthena:generation_tokens_total")
    assert total.value == 42.0
    assert total.labels == {"model_name": "m"}


def test_sglang_counter_rename_survives_parser_family_munging():
    standard = MetricStandard("sglang")
    adapter = MetricAdapter(SGLANG_COUNTER_METRICS, standard)

    twins = _standardized(adapter, "kthena:generation_tokens")
    assert len(twins) == 1, [m.name for m in adapter.metrics]
    sample_names = [s.name for s in twins[0].samples]
    assert "kthena:generation_tokens_total" in sample_names


def test_process_metrics_exposes_documented_counter_series():
    import asyncio

    from kthena.runtime.collect import process_metrics

    standard = MetricStandard("vllm")
    output = asyncio.run(process_metrics(VLLM_COUNTER_METRICS, standard))
    assert b'kthena:generation_tokens_total{model_name="m"} 42.0' in output


def _vllm_histogram(name):
    return f"""
# HELP {name} Histogram of time per output token in seconds.
# TYPE {name} histogram
{name}_bucket{{le="0.01",model_name="m"}} 3.0
{name}_bucket{{le="+Inf",model_name="m"}} 5.0
{name}_count{{model_name="m"}} 5.0
{name}_sum{{model_name="m"}} 0.25
""".strip()


# vLLM up to 0.10.1 has only this name. 0.12 hid it and 0.15 removed it.
VLLM_OLD_TPOT_METRICS = _vllm_histogram("vllm:time_per_output_token_seconds")
# vLLM 0.10.2 and later.
VLLM_NEW_TPOT_METRICS = _vllm_histogram("vllm:inter_token_latency_seconds")


@pytest.mark.parametrize(
    "metric_text",
    [
        VLLM_OLD_TPOT_METRICS,
        VLLM_NEW_TPOT_METRICS,
        # vLLM 0.10.2 to 0.11 expose both names, with the same observations.
        VLLM_OLD_TPOT_METRICS + "\n" + VLLM_NEW_TPOT_METRICS,
    ],
    ids=["old-name", "new-name", "both-names"],
)
def test_vllm_time_per_output_token_is_standardized_once(metric_text):
    adapter = MetricAdapter(metric_text, MetricStandard("vllm"))

    twins = _standardized(adapter, "kthena:time_per_output_token_seconds")
    assert len(twins) == 1, [m.name for m in adapter.metrics]
    twin = twins[0]
    assert twin.type == "histogram"
    values = {
        (s.name, s.labels.get("le")): s.value for s in twin.samples
    }
    assert values == {
        ("kthena:time_per_output_token_seconds_bucket", "0.01"): 3.0,
        ("kthena:time_per_output_token_seconds_bucket", "+Inf"): 5.0,
        ("kthena:time_per_output_token_seconds_count", None): 5.0,
        ("kthena:time_per_output_token_seconds_sum", None): 0.25,
    }


def test_process_metrics_exposes_time_per_output_token_for_current_vllm():
    import asyncio

    from kthena.runtime.collect import process_metrics

    standard = MetricStandard("vllm")
    output = asyncio.run(process_metrics(VLLM_NEW_TPOT_METRICS, standard))
    assert b'kthena:time_per_output_token_seconds_count{model_name="m"} 5.0' in output
    # The engine's own series is still passed through.
    assert b'vllm:inter_token_latency_seconds_count{model_name="m"} 5.0' in output


def test_sglang_standardized_waiting_metric_excludes_priority_breakdown():
    import asyncio

    from prometheus_client.parser import text_string_to_metric_families

    from kthena.runtime.collect import process_metrics

    scrape = """\
# TYPE sglang:num_queue_reqs gauge
sglang:num_queue_reqs{dp_rank="0",priority=""} 6
sglang:num_queue_reqs{dp_rank="0",priority="1"} 4
sglang:num_queue_reqs{dp_rank="0",priority="2"} 2
sglang:num_queue_reqs{dp_rank="1"} 3
"""
    output = asyncio.run(process_metrics(scrape, MetricStandard("sglang")))
    families = {
        family.name: family.samples
        for family in text_string_to_metric_families(output.decode())
    }
    assert sum(sample.value for sample in families["kthena:num_requests_waiting"]) == 9
    assert len(families["sglang:num_queue_reqs"]) == 4


@pytest.mark.parametrize("reverse", [False, True], ids=["forward", "reverse"])
def test_sglang_waiting_requests_count_each_pipeline_once(reverse):
    # Stages of a pipeline can report at different times. Prefer stage zero
    # when available, and keep independent data and attention shards.
    rows = [
        ('dp_rank="0",tp_rank="0",pp_rank="0"', 3),
        ('dp_rank="0",tp_rank="0",pp_rank="1"', 4),
        ('dp_rank="1",tp_rank="0",pp_rank="0"', 13),
        ('dp_rank="1",tp_rank="0",pp_rank="1"', 13),
        ('tp_rank="0",pp_rank="1"', 5),
        ('tp_rank="0",pp_rank="2"', 6),
        ('tp_rank="1",pp_rank="1"', 7),
    ]
    if reverse:
        rows.reverse()
    name = "sglang:num_queue_reqs"
    lines = [f"# TYPE {name} gauge"]
    lines.extend(f"{name}{{{labels}}} {count}" for labels, count in rows)
    adapter = MetricAdapter("\n".join(lines), MetricStandard("sglang"))
    raw = _standardized(adapter, name)[0].samples
    waiting = _standardized(adapter, "kthena:num_requests_waiting")[0].samples

    assert [sample.value for sample in raw] == [count for _, count in rows]
    counts = {(s.labels.get("dp_rank"), s.labels["tp_rank"]): s.value for s in waiting}
    assert len(waiting) == len(counts)
    assert all("pp_rank" not in sample.labels for sample in waiting)
    assert counts == {
        (None, "0"): 5,
        (None, "1"): 7,
        ("0", "0"): 3,
        ("1", "0"): 13,
    }


def test_sglang_waiting_queue_keeps_its_labels_when_stage_zero_disappears():
    import asyncio

    from prometheus_client.parser import text_string_to_metric_families

    from kthena.runtime.collect import process_metrics

    raw_name = "sglang:num_queue_reqs"
    standard = MetricStandard("sglang")
    for stages, expected in [([(0, 3), (1, 4)], 3), ([(1, 5)], 5)]:
        lines = [f"# TYPE {raw_name} gauge"]
        lines.extend(
            f'{raw_name}{{model_name="m",dp_rank="2",pp_rank="{rank}"}} {value}'
            for rank, value in stages
        )
        output = asyncio.run(process_metrics("\n".join(lines), standard))
        families = {f.name: f.samples for f in text_string_to_metric_families(output.decode())}
        waiting = families["kthena:num_requests_waiting"]
        assert [(s.labels, s.value) for s in waiting] == [({"model_name": "m", "dp_rank": "2"}, expected)]
        assert [(s.labels["pp_rank"], s.value) for s in families[raw_name]] == [
            (str(rank), value) for rank, value in stages
        ]
