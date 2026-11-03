---
title: Kthena Configurator MVP V1 Agent Launch Playbook
creation-date: 2026-11-03
---

## Agent 并行启动手册

本手册用于按 [docs/proposal/kthena-configurator-mvp-v1-agents.yaml](docs/proposal/kthena-configurator-mvp-v1-agents.yaml) 启动多 Agent 并行开发。

## 1. 启动前准备

1. 锁定方案基线：
   1. [docs/proposal/kthena-configurator-mvp-v1.md](docs/proposal/kthena-configurator-mvp-v1.md)
   2. [docs/proposal/kthena-configurator-mvp-v1-workbreakdown.md](docs/proposal/kthena-configurator-mvp-v1-workbreakdown.md)
2. 所有开发统一基线分支: `aiconfigurator`。
3. 每个 Agent 在 `aiconfigurator` 基础上创建独立子分支进行开发。
4. 涉及同一热点文件时先认领文件锁，再开始编码。
5. 建议每个 Agent 只负责一个主任务包，避免交叉改动。

建议分支命名（从 `aiconfigurator` 切出）：

1. feat/a1-api-crd
2. feat/a2-gates-controller
3. feat/a3-configurator-skeleton
4. feat/a4-strategy-engine
5. feat/a5-autoscaler-integration
6. feat/a6-correction-feedback
7. feat/a7-qa-e2e
8. feat/a8-release-benchmark

文件锁约定（示例）：

1. `pkg/autoscaler/controller/autoscale_controller.go`: A2 -> A5 -> A6
2. `pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go`: A1 优先

## 2. 各 Agent 开发任务

### A1 API/CRD Agent

目标：完成 API 扩展与 ProfileBundle 资源定义。

任务：

1. 扩展 AutoscalingPolicy 字段：profileRef/objectivePolicy/fallbackPolicy。
2. 定义 ProfileBundle 资源模型及最小校验。
3. 更新 webhook validator/mutator。
4. 更新 CRD 文档。

主要文件：

1. [pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go](pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go)
2. [pkg/autoscaler/webhook/autoscalingpolicy_validator.go](pkg/autoscaler/webhook/autoscalingpolicy_validator.go)
3. [pkg/autoscaler/webhook/autoscalingpolicy_mutator.go](pkg/autoscaler/webhook/autoscalingpolicy_mutator.go)

完成标准：

1. 无 profileRef 时与现状兼容。
2. 非法配置被正确拒绝。

---

### A2 FeatureGate/Controller Agent

目标：增加 gate 并完成控制器空路径接入。

任务：

1. 增加 ConfiguratorHintsEnabled 与 CorrectionFeedbackEnabled。
2. 控制器路径识别策略包但默认不改变行为。
3. 打通配置项到 controller 装配链路。

主要文件：

1. [cmd/kthena-controller-manager/main.go](cmd/kthena-controller-manager/main.go)
2. [pkg/controller/config.go](pkg/controller/config.go)
3. [pkg/controller/controller.go](pkg/controller/controller.go)
4. [pkg/autoscaler/controller/autoscale_controller.go](pkg/autoscaler/controller/autoscale_controller.go)

完成标准：

1. gate 关闭行为一致。
2. gate 开启但无策略时稳定回退。

---

### A3 Configurator Skeleton Agent

目标：实现 configurator 服务最小可运行版本。

任务：

1. 建立服务骨架与配置管理。
2. 接入输入读取（policy + profile data）。
3. 生成并发布 ProfileBundle。
4. 输出基本日志和指标。

完成标准：

1. 可用固定样本生成策略包。
2. 异常输入有错误分类。

---

### A4 Strategy Engine Agent

目标：实现规则+插值+置信度输出。

任务：

1. SLA 紧张度分级规则。
2. 硬件候选裁剪规则。
3. TTFT/ITL/吞吐插值估计。
4. 输出 reason code 与 confidence。

完成标准：

1. 输出可解释。
2. 单测覆盖关键边界。

---

### A5 Autoscaler Integration Agent

目标：三路径接入 hints 并实现保护回退。

任务：

1. doScale 接 hints。
2. doOptimize 接 hints。
3. doDisaggregatedScale 接 hints。
4. 增加低置信、过期、缺失策略的回退逻辑。
5. status 输出策略版本与来源。

主要文件：

1. [pkg/autoscaler/controller/autoscale_controller.go](pkg/autoscaler/controller/autoscale_controller.go)
2. [pkg/autoscaler/autoscaler/scaler.go](pkg/autoscaler/autoscaler/scaler.go)
3. [pkg/autoscaler/autoscaler/optimizer.go](pkg/autoscaler/autoscaler/optimizer.go)
4. [pkg/autoscaler/autoscaler/disaggregated_scaler.go](pkg/autoscaler/autoscaler/disaggregated_scaler.go)

完成标准：

1. 三路径可消费策略包。
2. 不突破硬约束。
3. 回退路径稳定。

---

### A6 Correction Feedback Agent

目标：打通 correction 反馈最小闭环。

任务：

1. 计算 prefill/decode correction。
2. 回写 correction 摘要到状态。
3. Configurator 在下一轮读取 correction prior。

完成标准：

1. correction 可观测。
2. correction 异常不影响主流程。

---

### A7 QA/E2E Agent

目标：完成 V1 质量门禁验证。

任务：

1. 单测补齐。
2. E2E 三场景：突发流量、画像缺失、策略失效。
3. gate 关闭一致性回归。

主要文件：

1. [test/e2e/controller-manager/autoscaling_test.go](test/e2e/controller-manager/autoscaling_test.go)

完成标准：

1. make test 通过。
2. make lint 通过。
3. E2E 三场景通过。

---

### A8 Release/Benchmark Agent

目标：形成对标报告与发布材料。

任务：

1. baseline vs v1 效果报告。
2. 灰度发布手册。
3. 回滚手册。

完成标准：

1. SLA 达标率 >= baseline。
2. 过度扩容率下降 >= 10%。
3. 抖动次数下降 >= 10%。

## 3. 并行阶段建议

1. P0 并行：A1 + A2 + A3
2. P1 并行：A4 + A5
3. P2 并行：A6 + A7
4. P3 收敛：A8

P0 正式启动顺序（建议）：

1. A1 先提交 API 字段草案 PR（冻结 schema）。
2. A2、A3 同时启动，A2 只做 gate 框架，A3 只做 service skeleton。
3. A1 合并后，A2/A3 同步 rebase 到最新 `aiconfigurator`。

## 4. 每个 Agent 的提交要求

1. 每次提交附测试证据。
2. 每个 PR 说明：改动范围、风险、回退方法。
3. 不允许跨 Agent 擅自扩大范围。

## 5. 建议的 Agent 启动提示词模板

用于启动单个 Agent 的 prompt 模板：

1. 你的角色: <Agent 名称>
2. 目标: <对应目标>
3. 仅修改文件: <scope_files>
4. 必须满足: <done_criteria>
5. 禁止事项:
   1. 不改无关文件
   2. 不移除回退机制
   3. 不破坏 gate 关闭兼容
6. 输出:
   1. 代码改动
   2. 测试结果
   3. 风险与回退说明

示例（A5）：

你的角色: Agent Autoscaler Integration
目标: 接入 ProfileBundle hints 到三条扩缩容路径并保证回退
仅修改文件:
- pkg/autoscaler/controller/autoscale_controller.go
- pkg/autoscaler/autoscaler/scaler.go
- pkg/autoscaler/autoscaler/optimizer.go
- pkg/autoscaler/autoscaler/disaggregated_scaler.go
必须满足:
- 三路径可读取 hints
- 不突破硬约束
- 策略缺失或低置信自动回退
输出:
- 代码改动与测试结果
- 风险与回退说明

## 6. 快速执行清单

1. 先创建 8 个 Epic（A1-A8）。
2. 按 P0-P3 顺序启动 Agent。
3. 每周至少两次同步依赖阻塞。
4. P2 结束后冻结功能，仅修复缺陷并做发布准备。
