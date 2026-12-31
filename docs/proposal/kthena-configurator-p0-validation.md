---
title: Kthena Configurator Phase 0 Validation Report
creation-date: 2026-12-31
---

# Phase 0 验证报告

## 范围和结论

本文记录针对 [Phase 0 工作计划](kthena-configurator-mvp-v1-workbreakdown.md)执行的验证，不代表 V1 功能或整项 Phase 0 已获批准。字段及行为见[待评审的 API 契约草案](kthena-configurator-p0-api-contract.md)，以 [V1 proposal](kthena-configurator.md) 为准。

此前已完成 feature gate 骨架及当时行为的有限自动化验证、Configurator 文件加载和占位服务测试，并形成 API 契约草案。**Phase 0 尚不能宣布验收完成**：设计尚无人工评审记录。P0 工作树已移除与 proposal 不符的 name-only policy API 字段及对应 webhook 草案，与基线的 API 类型及验证器一致；对应 Go 单元回归已重跑，集群回归尚未重跑。正式 API 和生成物仍待后续评审实现，草案不可作为正式接口发布。

## 移除草案后的回归（2026-12-31）

| 检查 | 结果与范围 |
| --- | --- |
| 六个相关包非缓存 Go 测试 | 通过；包含三条扩缩容路径 × 四种 gate 组合的 12 个子用例，以及无 policy、flag 和文件加载边界。使用 fake client，不证明真实集群行为。 |
| controller-manager、Configurator、autoscaler controller、webhook 的 race 测试 | 通过。 |
| 全仓库非 E2E、非 client-go 包非缓存测试 | 通过；无测试文件的包仅完成构建。 |
| `make lint`、两入口 `go build`、相关包 `go vet` | 通过；`make lint` 0 issues。 |
| 与 `autoscaler-proposal` 比较 API 类型、policy webhook 和相关测试 | 无差异；不是 `make generate` 或 `make gen-check` 的替代。 |

当前提交候选未重新运行 Kind、完整 E2E、`make test`、`make build`、`make generate` 或 `make gen-check`。先前 Kind 测试的版本及限制见下方历史记录。

## PR 审查修复回归（2026-12-31）

- 当前工作树的 Configurator 子进程测试在单次和循环模式下，等待测试 loader 进入后发送真实 SIGTERM，均正常退出；同时验证加载错误及取消与真实错误并存时返回失败。该测试使用生产 `signalContext` 和 `Service.Run`，不经过 CLI `main` 本身。
- 定向非缓存测试、Configurator、controller-manager、autoscaler controller 和 webhook 的 race 测试通过；全仓库非 E2E、非 client-go 包非缓存测试通过，两个入口构建及相关包 vet 通过；`make lint` 0 issues。
- 本轮未运行完整 `make test`、`make build`、生成检查或 Kind/E2E；此前 Kind 结果仍为移除 API 草案前的历史结果。

## 已执行用例

下表为移除 name-only 草案前的历史结果，含当时存在的占位字段和校验；不能作为移除后代码状态的测试结果。

| 用例 | 验证点 | 结果与限制 |
| --- | --- | --- |
| `TestConfiguratorFeatureGateFlags` | 默认关闭；显式 false；两个开关分别开启、一起开启和独立组合 | 7 个子用例通过；只验证参数注册和解析。 |
| `TestConfiguratorGatesReconcileWithoutPolicies` | 两个开关的 4 种组合；空 policy 列表，无新增 API 操作 | 4 个子用例通过，使用 fake client 和 lister。 |
| `TestConfiguratorGatesReconcileExistingScalingPaths` | homogeneous、heterogeneous、disaggregated × 4 种开关组合 × 原有 policy/带占位 profile 字段；检查预期副本、状态及 API 操作 | 24 个子用例通过；使用 fake client 和本地 HTTP 指标服务，不证明 API server、实际 CRD 或 webhook 行为。 |
| `TestValidateAutoscalingPolicy_ProfileRefValidation` | 当时 name-only 引用合法/空 name 失败 | 通过；仅记录移除前的骨架行为，**不是**精确 bundle 准入测试。 |
| `TestValidateAutoscalingPolicy_EmptyObjectiveAndFallbackPolicyAllowed` | 空目标和 fallback 对象当时的 webhook 行为 | 通过；不代表字段的最终语义已经确定。 |
| `TestFileLoaderLoad` | 正常 JSON、空对象、空/空白路径、缺文件、无效或空 JSON、null、已取消上下文 | 9 个子用例通过；JSON 解析成功不代表 strategy 有效。 |
| `TestServiceRunOnce` | dry-run 和非 dry-run、加载错误、nil bundle、加载前/加载中取消 | 8 个子用例通过；两种模式都不发布策略。 |
| `TestNewServiceDefaults` | 默认加载器、零/负间隔和显式间隔 | 3 个子用例通过。 |
| `TestServiceRunLoop`、`TestServiceRunLoopStopsAfterPass`、`TestServiceRunLoopRepeats` | 单次模式错误、加载失败、取消、运行结束与多轮执行 | 全部通过；不存在真实策略发布。 |

以上只覆盖当时骨架的具体输入和路径，不证明移除后的行为、所有生产工作负载的行为等价或后续设计特性已实现。

## 实际运行的检查

以下历史检查针对移除草案前的代码，不能用于证明移除后的状态。运行环境为 Linux，Go 1.27.0（`/usr/local/go/bin/go`）。系统默认 Go 1.18 不支持当前模块版本；首次以默认 Go 执行测试失败，改用 Go 1.27 后重试成功。

| 检查 | 结果 |
| --- | --- |
| 受影响包非缓存单元测试及覆盖率 | 通过；Configurator 语句覆盖率 98.0%，autoscaler controller 82.4%，webhook 89.2%，controller-manager 10.2%，controller 装配包 0.0%。包级覆盖率不代表功能验收覆盖率。 |
| 受影响的 controller-manager、Configurator、autoscaler controller 和 webhook 的 `go test -race -count=1` | 通过；只能覆盖测试实际执行的并发路径。 |
| 全仓库非 E2E、非 client-go 包的 `go test -count=1` | 通过；其中无测试文件的包仅完成构建。未运行 `make test` 的生成步骤。 |
| `make lint` | 通过，0 issues；首次暴露既有骨架格式问题，修正后重跑通过。 |
| Configurator 和 controller-manager 的 `go build`、相关包 `go vet` | 通过；未执行会先运行生成的完整 `make build`。 |
| `git diff --check` | 通过。 |

未运行 `make generate`、`make gen-check`、`make test`、`make build`、文档站构建或仓库的集群 E2E 测试套件；不应将以上替代检查描述为这些目标通过。生成步骤可能改写已有用户工作区且当前 API 契约尚未评审；正式 API 实现后必须正常生成并核对所有分发物。

## 是否需要本机部署

本阶段的草案审查、开关默认值、原路径单测和占位服务测试不依赖部署；上述历史测试在本机进程内执行。但 fake client 不覆盖 Kubernetes API server、schema、准入、RBAC 和 chart 升级，因此不能替代后续真实集群验证。

2026-12-31 已在本机创建独立单节点 Kind 集群进行下述移除前的部署验证，并在结束后删除集群；本机原有 Kubernetes 工作负载未参与测试。这些历史观察不代表移除后的代码状态或回归结果。Kind 可以验证真实 API server、CRD、admission、Helm 安装和控制器启动，但不能替代 GPU/NPU 性能、真实流量及生产规模验证。执行仓库完整 E2E 时，需按仓库 E2E 指南串行执行 setup/test/cleanup（脚本共享 `/tmp/kubeconfig-e2e`），并避免影响共享环境；其他具备相同能力的隔离测试集群也可使用，不强制必须是本机。

## 本机 Kind 部署验证（2026-12-31）

环境为 Kind v0.29.0、Kubernetes v1.31.0、Helm v3.18.6，独立 kubeconfig；通过仓库 Helm chart 安装 workload/controller-manager，`networking.enabled=false`、自动 webhook 证书。镜像由当时移除草案前的工作区源码用 Go 1.27.0、`CGO_ENABLED=0` 在主机编译，再封装到与仓库 Dockerfile 同类的 distroless nonroot 镜像并加载进 Kind。仓库 Dockerfile 的两次常规构建均因构建容器无法访问 Go 模块代理超时，故**未验证该 Dockerfile 的完整构建链**。

| 检查 | 实际结果 |
| --- | --- |
| 节点、Helm release、controller-manager | 节点 Ready；release 部署成功；控制器 1/1 Ready，自动证书已注入，启动日志中两个开关默认均为 false。 |
| 现有 policy 生命周期片段 | 不带 profile 的 `AutoscalingPolicy` 创建成功；依次在仅 hints、仅 feedback、两个开关开启时完成 Helm 升级、查看启动参数并更新 policy；最终删除成功。目标 ModelServing 不存在，因此这**不是**扩缩容决策验证。 |
| 现有 admission 和 schema | 重复指标被 `validate-autoscalingpolicy` webhook 拒绝；minReplicas 大于 maxReplicas 被 CRD schema 拒绝。 |
| 草案 `profileRef` | 宽松 merge patch 收到 unknown-field 警告且字段未持久化；严格 replace 被 API server 以 unknown-field 拒绝。这是移除前旧草案字段与生成物不一致的历史复现，不是对移除后状态的验证。 |
| 现有 policy webhook 不可用 | 将隔离测试 deployment 暂时缩至零时，policy 更新因 mutating webhook 不可用失败；对象未被修改。恢复副本并 Ready 后更新成功。仅证明既有 webhook 的此故障路径，不证明尚未实现的 bundle admission。 |
| 卸载与清理 | 删除 policy 并 Helm uninstall 成功；观察到 Helm 保留原有 CRD；随后删除了本次 Kind 集群和本地测试镜像。未测试 bundle/finalizer 卸载。 |

上述是移除前的手工集群冒烟检查，不是仓库 `make test-e2e-controller-manager` 套件，也不能作为移除后的回归证据；未验证真实目标的扩缩容、Configurator 独立服务部署、跨版本升级或未来 `ProfileBundle`/`ProfileFeedback` 功能。

## 后续必须验证的用例（未执行）

1. 在当前代码上重新运行真实集群回归，验证既有 policy、gate 关闭和 API 行为；Phase 1 正式 API/生成物完成后，再在真实 API server 上验证旧 policy 兼容、CRD 持久化和升级、完整身份、spec 不可变、webhook 不可用 fail-closed、RBAC 和生成物一致性；补充 DeepCopy 独立性回归。
2. 验证引用先通过准入而删除后落盘、UID 重建、finalizer 防护；维护围栏、在途写入排空、live 引用及反馈保留期检查、同 namespace admission 服务的安全卸载和 namespace 删除。围栏及排空机制尚待评审，不能将当前草案当作已验证实现。
3. 后续实现后验证三路径的真实 hint 应用、whole-policy fallback、200 rps 路由与 skew 保障、readiness/缩容重新验证、显式 canary 和 rollback。
4. 验证真实指标的窗口与样本覆盖、曲线操作点插值、无效值和越界 skip、latest-only 反馈资源版本冲突及旧 generation 隔离；完成 proposal 中的 E2E 和五组配对 benchmark。