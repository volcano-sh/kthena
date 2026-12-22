---
title: Kthena Configurator MVP V1 (Parity-Oriented)
authors:
- @TBD
reviewers:
- TBD
approvers:
- TBD
creation-date: 2026-11-03
---

## Kthena Configurator MVP V1 (Parity-Oriented)

### Summary

本文给出 Kthena 第一版本对标 Dynamo 思考层能力的最小可行开发计划与设计。

目标不是一次性超过 Dynamo 全量能力，而是在不破坏现有 Kthena autoscaler 稳定性的前提下，新增独立思考组件 Kthena Configurator，实现以下闭环：

1. 输入 SLA 与负载假设。
2. 基于历史画像和快速估计生成候选配置。
3. 输出可执行策略包给 autoscaler 执行。
4. autoscaler 在线校正并反馈执行结果给 Configurator。

V1 定位为 parity-oriented minimal set，覆盖 Dynamo AI Configurator + SLA Planner 的关键最小能力路径，并为 GPU + NPU 混合场景预留演进接口。

### Motivation

当前 Kthena 在执行层已经具备较成熟的扩缩容能力：

1. 多形态目标支持：homogeneous / heterogeneous / disaggregated。
2. 指标采集与行为修正链路完整。
3. 控制器周期性执行和状态回写机制完善。

但仍缺少独立思考层：

1. 缺少标准化的离线/近线画像产物。
2. 缺少基于画像的策略生成器。
3. 缺少策略版本化、灰度和回滚治理闭环。

Dynamo 将思考和执行分离：AIC 负责策略建议，Planner 负责在线执行与校正。Kthena V1 应借鉴这一模式，但做成面向多硬件多引擎的开放方案。

### Goals

1. 引入独立组件 Kthena Configurator，作为思考层。
2. 实现 V1 最小对标能力：
   1. SLA 输入。
   2. 快速离线估计路径。
   3. 策略包输出。
   4. autoscaler 执行侧接入。
   5. 在线 correction 反馈。
3. 保持现有 AutoscalingPolicy 向后兼容。
4. 支持 feature gate 灰度开启与一键回退。

### Non-Goals (V1)

1. 不做全自动机器学习优化器。
2. 不做全量多目标全局最优求解。
3. 不在 V1 引入复杂跨集群编排。
4. 不重写现有 autoscaler 核心执行算法。

### Capability Parity Matrix (V1)

| 能力项 | Dynamo 参考 | Kthena V1 对标范围 | 备注 |
| --- | --- | --- | --- |
| SLA 输入 (TTFT/ITL/ISL/OSL) | 支持 | 支持 | 同等入口能力 |
| 快速离线估计 (AIC 类路径) | 支持 | 支持 | V1 先规则+插值，不做重模型 |
| 真实在线 Profiling | 支持 | 部分支持 | V1 先对接已有 benchmark 与历史数据 |
| 策略产物版本化 | 支持 | 支持 | ProfileBundle 版本化 |
| Planner 在线扩缩容执行 | 支持 | 支持 | 复用现有 autoscaler 执行层 |
| correction factor | 支持 | 支持 | V1 先单层 correction |
| 多硬件 (GPU/NPU) | 受支持矩阵约束 | 支持（抽象层） | V1 保证接口与回退 |
| Router 协同信号 | 非核心 | 部分支持 | 作为 Kthena 差异点预埋 |

### High-Level Architecture

1. Configurator (思考层)
   1. 读取用户意图与历史画像。
   2. 生成策略包 ProfileBundle。
   3. 发布策略版本。
2. Autoscaler (执行层)
   1. 拉取 ProfileBundle。
   2. 按策略执行扩缩容。
   3. 产出在线观测和 correction。
3. Data Plane
   1. Prometheus 指标。
   2. Runtime 指标。
   3. Router 指标（可选）。

### V1 Core Design

#### 1. 独立项目边界

Configurator 独立仓或子模块均可，推荐先放置在 Kthena 仓内独立目录，后续可拆仓。

职责边界：

1. Configurator 只做策略计算与发布，不直接改副本。
2. Autoscaler 只做执行与保护，不直接做复杂离线搜索。
3. 两者通过策略工件解耦。

#### 2. 策略工件模型

V1 新增 ProfileBundle（CRD 或 ConfigMap 形态，建议 CRD）。

最小字段：

1. modelIdentity
2. backend
3. hardwareClass
4. slaTarget
5. baselineCurve
6. correctionPrior
7. scalingPolicyHints
8. confidence
9. version
10. expiry

其中 scalingPolicyHints 最小包含：

1. minReplicas / maxReplicas 建议。
2. scaleUp / scaleDown 行为建议。
3. heterogeneous 分配权重建议。
4. disaggregated ratio 建议区间。

#### 3. Configurator 算法最小集

V1 算法不追求复杂，追求可解释和稳态收益：

1. 规则引擎：
   1. SLA 紧张度分级。
   2. 硬件候选裁剪。
2. 插值估计：
   1. 根据历史点估算 TTFT/ITL 与吞吐。
   2. 给出建议并行度或副本区间。
3. 置信度输出：
   1. 数据覆盖度。
   2. 漂移风险。

#### 4. 执行层接入方式

在 autoscaler controller 增加可选读取策略包逻辑：

1. doScale 接入 homogeneous hints。
2. doOptimize 接入 heterogeneous hints。
3. doDisaggregatedScale 接入 role ratio 与边界 hints。

保护原则：

1. hints 仅作为建议，不得突破硬约束。
2. 低置信策略自动降级为现有算法。
3. 策略失效或缺失时无缝回退。

#### 5. 在线 correction 回馈

V1 correction 采用单层因子：

1. prefill correction = actual TTFT / expected TTFT
2. decode correction = actual ITL / expected ITL

并将 correction 摘要写入策略状态，供下次 Configurator 运行读取。

### API and Integration Plan

#### 1. API 扩展最小集

扩展 AutoscalingPolicy 可选字段：

1. profileRef
2. objectivePolicy
3. fallbackPolicy

如果不配置 profileRef，维持现有行为。

#### 2. Feature Gate

新增 feature gate：

1. ConfiguratorHintsEnabled
2. CorrectionFeedbackEnabled

默认关闭，灰度开启。

### Development Plan (MVP)

#### Phase 0: Design and Skeleton (1-2 周)

1. 确定 ProfileBundle schema。
2. 确定 autoscaler 接口契约。
3. 产出端到端时序图与错误回退矩阵。

交付物：

1. API 草案。
2. 设计评审记录。
3. 空实现 feature gate。

#### Phase 1: Strategy Generation Minimal Loop (2-3 周)

1. 实现 Configurator 输入解析。
2. 实现规则+插值最小策略生成。
3. 发布 ProfileBundle v1。

交付物：

1. 可运行的 configurator service。
2. ProfileBundle 样例。
3. 单元测试覆盖核心策略逻辑。

#### Phase 2: Autoscaler Integration (2-3 周)

1. controller 三路径接入 hints。
2. 加入置信度判定和回退逻辑。
3. status 输出策略版本和执行来源。

交付物：

1. 执行链路接入 PR。
2. 回退保护测试。
3. e2e 冒烟验证。

#### Phase 3: Correction Feedback and Validation (2 周)

1. 汇总观测指标形成 correction。
2. 回写并驱动下一轮策略。
3. 完成基准对比与发布建议。

交付物：

1. correction 实现与测试。
2. 对标报告（Kthena baseline vs V1）。
3. 灰度发布手册。

### Acceptance Criteria (V1)

功能性验收：

1. 可创建 ProfileBundle 并被 autoscaler 读取。
2. homogeneous / heterogeneous / disaggregated 三路径均可消费 hints。
3. 策略不可用时自动回退且不中断扩缩容。

效果验收（建议门槛）：

1. SLA 达标率不低于 baseline。
2. 过度扩容率较 baseline 降低 10% 以上。
3. 扩缩容抖动次数较 baseline 降低 10% 以上。

工程验收：

1. feature gate 可控。
2. 关键路径单测覆盖率达标。
3. 至少 3 个 e2e 场景通过：突发流量、画像缺失、策略失效。

### Risks and Mitigations

1. 风险：策略错误导致过度扩容。
   1. 缓解：执行侧硬约束 + 低置信禁用 + 灰度发布。
2. 风险：画像质量不足。
   1. 缓解：质量分级、策略 TTL、强制过期回退。
3. 风险：执行层耦合过深。
   1. 缓解：严格通过 ProfileBundle 契约解耦。

### Competitive Differentiation Beyond Parity

V1 完成 parity 后，Kthena 的下一步优势方向：

1. GPU + NPU 统一建模。
2. Router + Autoscaler 协同优化。
3. 多引擎统一策略层（vLLM / SGLang / MindIE）。
4. 可回放、可审计、可 A/B 的策略治理平台。

### Touchpoints in Current Codebase

1. Autoscaler controller execute path:
   1. pkg/autoscaler/controller/autoscale_controller.go
2. Autoscaling policy API:
   1. pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go
3. Metric and recommendation pipeline:
   1. pkg/autoscaler/autoscaler/metric_collector.go
   2. pkg/autoscaler/algorithm/recommendation.go
   3. pkg/autoscaler/algorithm/revision.go
4. Disaggregated ratio handling:
   1. pkg/autoscaler/algorithm/disaggregated_ratio.go
5. Router-side advanced signals (future collaboration):
   1. pkg/kthena-router/scheduler/plugins/kvcache_aware.go
   2. pkg/kthena-router/scheduler/plugins/prefix_cache.go

### Open Questions

1. ProfileBundle 首版采用 CRD 还是 ConfigMap。
2. correction 的更新周期与窗口长度。
3. heterogeneous hints 是输出离散副本建议还是成本曲线建议。
4. V1 是否纳入 NPU 专项基线数据集。
