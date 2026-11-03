---
title: Kthena Configurator MVP V1 Work Breakdown List
authors:
- @TBD
reviewers:
- TBD
approvers:
- TBD
creation-date: 2026-11-03
---

## Kthena Configurator MVP V1 可执行拆工清单

本文是 [docs/proposal/kthena-configurator-mvp-v1.md](docs/proposal/kthena-configurator-mvp-v1.md) 的执行拆工版本，目标是可直接进入研发排期与任务分派。

## 0. 角色建议与并行原则

建议角色：

1. Tech Lead (TL)
2. API/Controller Engineer
3. Configurator Engineer
4. QA/E2E Engineer
5. DevOps/Release Engineer

并行原则：

1. Phase 0 的 API 草案与 feature gate 框架优先。
2. Configurator 服务与 autoscaler 接入并行开发。
3. E2E/基准在 Phase 2 后半段提前介入，避免最后堆积。

## 1. 里程碑与排期（建议 8-10 周）

1. M0 (第 1-2 周): 设计冻结
2. M1 (第 3-5 周): Configurator 最小闭环可运行
3. M2 (第 6-8 周): Autoscaler 三路径接入完成
4. M3 (第 9-10 周): correction + 验收 + 灰度发布材料

## 2. 工作分解结构（WBS）

### WP-01 设计冻结与契约定义

Owner: TL + API/Controller Engineer

估算: 5 人日

输入:

1. [docs/proposal/kthena-configurator-mvp-v1.md](docs/proposal/kthena-configurator-mvp-v1.md)
2. [pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go](pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go)
3. [pkg/autoscaler/controller/autoscale_controller.go](pkg/autoscaler/controller/autoscale_controller.go)

任务:

1. 冻结 V1 范围与非目标。
2. 冻结 ProfileBundle schema v1（字段、默认值、TTL、版本语义）。
3. 冻结 autoscaler 读取策略的输入输出契约。
4. 冻结 feature gate 开关策略与默认值。

交付物:

1. 设计评审记录。
2. schema 草案文档。
3. 风险清单与回退策略文档。

DoD:

1. 评审会议通过，结论可追踪。
2. 契约可被开发直接实现，无待定字段。

---

### WP-02 API 与数据模型扩展

Owner: API/Controller Engineer

估算: 8 人日

任务:

1. 在 AutoscalingPolicy 增加可选字段:
   1. profileRef
   2. objectivePolicy
   3. fallbackPolicy
2. 定义 ProfileBundle 资源（CRD 优先）。
3. 增加 webhook validator/mutator 最小校验与默认值处理。

代码触点:

1. [pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go](pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go)
2. [pkg/autoscaler/webhook/autoscalingpolicy_validator.go](pkg/autoscaler/webhook/autoscalingpolicy_validator.go)
3. [pkg/autoscaler/webhook/autoscalingpolicy_mutator.go](pkg/autoscaler/webhook/autoscalingpolicy_mutator.go)

交付物:

1. API 代码提交。
2. CRD 生成与文档更新。

DoD:

1. 无配置时行为与现网一致。
2. 非法配置被 webhook 拒绝并给出可读错误。
3. make test / make lint 通过。

---

### WP-03 Feature Gate 与空路径接入

Owner: API/Controller Engineer

估算: 4 人日

任务:

1. 新增开关:
   1. ConfiguratorHintsEnabled
   2. CorrectionFeedbackEnabled
2. 在 controller 各路径打桩，不改变当前默认行为。

代码触点:

1. [cmd/kthena-controller-manager/main.go](cmd/kthena-controller-manager/main.go)
2. [pkg/controller/config.go](pkg/controller/config.go)
3. [pkg/controller/controller.go](pkg/controller/controller.go)
4. [pkg/autoscaler/controller/autoscale_controller.go](pkg/autoscaler/controller/autoscale_controller.go)

DoD:

1. gate 关闭时与 baseline 行为一致。
2. gate 开启但无 profileRef 时不报错，安全回退。

---

### WP-04 Configurator 服务骨架

Owner: Configurator Engineer

估算: 10 人日

任务:

1. 新增 configurator service（建议目录: pkg/configurator 或独立 cmd）。
2. 实现输入读取:
   1. AutoscalingPolicy（含 SLA 与目标）
   2. 历史画像（先用文件/ConfigMap 适配器）
3. 实现输出发布:
   1. ProfileBundle v1
4. 增加基本观测指标与日志。

交付物:

1. 可运行服务。
2. ProfileBundle 样例对象。

DoD:

1. 给定输入可稳定生成策略包。
2. 失败路径有明确错误分类与日志。

---

### WP-05 策略生成算法 V1（规则+插值）

Owner: Configurator Engineer

估算: 12 人日

任务:

1. 规则层:
   1. SLA 紧张度分级
   2. 硬件候选裁剪
2. 插值层:
   1. 基于历史点估算 TTFT/ITL/吞吐
   2. 输出副本区间与行为建议
3. 置信度计算:
   1. 覆盖度
   2. 漂移风险

DoD:

1. 算法输出可解释（每项建议有 reason code）。
2. 单测覆盖主要分支与边界值。

---

### WP-06 Autoscaler 执行层接入（三路径）

Owner: API/Controller Engineer

估算: 14 人日

任务:

1. homogeneous 路径消费 hints。
2. heterogeneous 路径消费 hints。
3. disaggregated 路径消费 hints（含 ratio 建议）。
4. 执行保护:
   1. 不突破硬约束
   2. 低置信禁用
   3. 策略过期回退

代码触点:

1. [pkg/autoscaler/controller/autoscale_controller.go](pkg/autoscaler/controller/autoscale_controller.go)
2. [pkg/autoscaler/autoscaler/scaler.go](pkg/autoscaler/autoscaler/scaler.go)
3. [pkg/autoscaler/autoscaler/optimizer.go](pkg/autoscaler/autoscaler/optimizer.go)
4. [pkg/autoscaler/autoscaler/disaggregated_scaler.go](pkg/autoscaler/autoscaler/disaggregated_scaler.go)

DoD:

1. 三路径都可识别并消费策略包。
2. 失效策略触发安全回退。
3. status 可见策略版本与来源。

---

### WP-07 correction feedback 最小闭环

Owner: API/Controller Engineer + Configurator Engineer

估算: 8 人日

任务:

1. 计算 correction 因子：
   1. prefill = actual_ttft / expected_ttft
   2. decode = actual_itl / expected_itl
2. 将 correction 摘要回写到策略状态。
3. Configurator 下一轮读取 correction prior。

DoD:

1. correction 回写稳定且可观测。
2. correction 不可用时不影响执行链路。

---

### WP-08 测试体系与质量门禁

Owner: QA/E2E Engineer

估算: 10 人日

任务:

1. 单元测试:
   1. schema 校验
   2. 算法输出
   3. 回退逻辑
2. E2E 最小场景:
   1. 突发流量
   2. 画像缺失
   3. 策略失效
3. 回归:
   1. gate 关闭行为一致性

代码触点:

1. [test/e2e/controller-manager/autoscaling_test.go](test/e2e/controller-manager/autoscaling_test.go)

DoD:

1. make test 通过。
2. make lint 通过。
3. E2E 最小 3 场景通过。

---

### WP-09 基准对标与发布准备

Owner: QA/E2E Engineer + DevOps/Release Engineer

估算: 6 人日

任务:

1. 与 baseline 对比:
   1. SLA 达标率
   2. 过度扩容率
   3. 抖动次数
2. 形成灰度发布手册与回滚手册。
3. 输出版本发布 checklist。

DoD:

1. 对比报告可复现。
2. 灰度/回滚步骤可执行。

## 3. 依赖关系

1. WP-01 是 WP-02/03/04 前置。
2. WP-02/03 完成后，WP-06 可进入主开发。
3. WP-04/05 完成后，WP-06 才能联调。
4. WP-06 完成后，WP-07/08/09 才能收敛。

建议并行图:

1. 先做: WP-01
2. 并行: WP-02 + WP-03 + WP-04
3. 并行: WP-05 + WP-06
4. 最后并行: WP-07 + WP-08 + WP-09

## 4. 人日预算汇总

1. WP-01: 5
2. WP-02: 8
3. WP-03: 4
4. WP-04: 10
5. WP-05: 12
6. WP-06: 14
7. WP-07: 8
8. WP-08: 10
9. WP-09: 6

总计: 77 人日

4 人并行（有效产能约 14-16 人日/周）预计 5-6 周开发 + 2-3 周联调验收。

## 5. 可直接创建的 Issue 模板

每个 WP 建议创建 1 个 Epic + 3-6 个子任务，模板如下：

1. 背景
2. 目标
3. 非目标
4. 任务项 checklist
5. 验收标准
6. 风险与回退
7. 关联 PR 与测试结果

## 6. 每周执行检查点（建议）

1. 周一: 范围与风险同步
2. 周三: 中期演示（可运行证据）
3. 周五: 验收与阻塞清单更新

强制证据：

1. 本周新增测试
2. 本周失败用例与处置
3. gate 关闭回归结果

## 7. 发布前硬门槛

1. 功能门槛:
   1. 三路径可消费 hints
   2. 无 hints 可回退
2. 质量门槛:
   1. make test 绿
   2. make lint 绿
3. 结果门槛:
   1. SLA 达标率 >= baseline
   2. 过度扩容率下降 >= 10%
   3. 抖动次数下降 >= 10%

## 8. 立即开工建议（本周）

1. 先开 3 个 P0 任务:
   1. WP-01 设计冻结
   2. WP-02 API 草案 PR
   3. WP-04 Configurator skeleton
2. 本周目标:
   1. 能提交一个 ProfileBundle 样例
   2. autoscaler 能识别 profileRef 但不改变行为

## 9. 多 Agent 协作协议（正式开发）

分支策略：

1. 统一基线分支：aiconfigurator。
2. 每个 Agent 从 aiconfigurator 切独立子分支开发。
3. 子分支仅合并回 aiconfigurator，不直接进 main。

热点文件锁：

1. pkg/apis/workload/v1alpha1/autoscalingpolicy_types.go：A1 优先认领。
2. pkg/autoscaler/controller/autoscale_controller.go：A2 -> A5 -> A6 顺序认领。
3. 后续 Agent 开工前必须 rebase 到最新 aiconfigurator。

PR 准入规则：

1. 必须附测试证据。
2. 必须附回退说明。
3. 必须声明是否影响 gate 关闭路径。
