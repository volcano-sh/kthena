---
title: Kthena Configurator Phase 0 API and Behavior Contract Draft
creation-date: 2026-12-31
reviewers:
- TBD
approvers:
- TBD
---

# Configurator Phase 0：API 与行为契约草案

## 状态、范围与优先级

**状态：草案，待评审，未批准，未冻结。** 本文是 [V1 proposal](kthena-configurator.md) 和 [WP-01/02 工作分解](kthena-configurator-mvp-v1-workbreakdown.md) 的字段级评审材料；冲突时以 V1 proposal 为准。表中的字段名、编码及条件名均为候选，不是已发布 API，也不是 CRD 已实现的声明。Phase 0 仅形成设计和无行为变化的骨架；**Phase 1 必须实现并验证安全 admission、API、RBAC 和生成物，之后才能发布 bundle**。Phase 2/3 分别实现安全消费和反馈，不能把草案当作已有能力。

先前仅含 name 的 `profileRef`、其他占位字段及对应 webhook 是未发布的本地草案，已从 P0 分支移除，并非既有 API 或迁移基线。移除后的 Go 回归结果见[验证报告](kthena-configurator-p0-validation.md)；集群回归尚未重跑。本文的精确引用、安全生命周期和正式 API/生成物仍须评审后实现和验证；既有 policy 与 gate 关闭行为的兼容方案必须在实现前评审。

## 阅读约定与通用类型

- `R` 为所在对象存在时必需；`O` 为可省略；`C` 为条件必需。除显式说明外，不设置默认值，缺失不能解释成零、无上限或验证通过。非负实数均要求有限；持续时间必须大于零；时间为带时区的 RFC 3339 时间。具体数值编码、精度与上限待评审。
- `[]` 为列表。列表的逻辑键及重复项验证见各表；顺序不影响身份，状态快照整体替换。所有嵌套对象的子字段同样受 R/O/C 约束。
- `TargetKey` = 精确 `ModelServing` 的命名空间、名称及可选 role；省略 role 表示整个 deployment，而不是所有 role 的通配符。与 policy 目标引用解析到同一对象后比较；namespace 默认规则须与既有 API 一致并在实现前明确，不能猜测跨命名空间权限。若运行时无法证明目标身份匹配则不适用。
- `ExactBundleRef` 的 `namespace`、`name`、`uid`、`version` 均为 R、非空；`uid` 是 Kubernetes 对象 UID，`version` 是该不可变 spec 的版本标识。重建同名对象不继承旧身份。版本仅用于相等性判断，不按字符串或数值排序。
- `Statistic`：`definition`（R，非空、含计数边界和重试口径）、`unit`（R）、`windowDuration`（R）、`aggregation`（R，含时间及空间聚合）、`normalization`（R，policy-total、target-total、per-replica 或明确的 per-role 基准）、`source`（R，指标/测量来源）。可比性要求语义一致，而不是仅字符串或名义窗口相同；精确标准化与允许转换方式待评审。
- `Distribution`：`statistic`（R，token 数量及分布口径）、`p50`、`p90`、`p99`（均 R，有限非负，依次不递减）。测量/声明的统计窗口与所比较 profile 兼容；绝不能用全局分位数推断各 target 的分位数。
- `Demand`：`offeredRate`（R，非负，requests/second）、`activeConcurrency`（R，非负，requests）、`bursts[]`（R，至少包含适用窗口；每项有 `duration`、`magnitude`、`unit`、`statistic`；单位和基准必须明确）、`isl`、`osl`（均 R，`Distribution`）、`rateStatistic`、`concurrencyStatistic`（均 R，`Statistic`）。总量或每副本由 statistic 的 normalization 指定；burst 的 magnitude 具体是请求数还是速率必须由 unit 和定义区分，不可混用。
- `Interval`：`start`、`end`（均 R，实际时间，`start < end`）。假设和路由上界携带有效期；观测携带真实窗口。不能用 nominal 60 秒替代实际持续时间。

## ProfileBundle：不可变策略修订

候选为 namespaced CRD；每次发布创建独立对象。`metadata.uid` 由 API server 生成，创建时必须有保护 finalizer，`spec` 创建后不可变；finalizer 字符串、API group/version 和 size 限制待评审。对象身份是 `(namespace, name, UID, spec.version)`，不是 name 或版本单独标识。创建者是 Configurator 或经授权的发布者；不将在线反馈写入 bundle，不提供 ConfigMap 路径。

| 字段 | 必需 | 类型、约束与含义 |
| --- | --- | --- |
| `metadata.finalizers` | R | 包含保护 finalizer；除经授权的维护协议外不得移除。 |
| `spec.version` | R | 非空字符串；不可变的修订标签。 |
| `spec.expiry` | R | 绝对时间；到期后不可使用 hints，保留对象不延长有效期。 |
| `spec.entries[]` | R | 至少一项；按 `(targetRef, role)` 唯一，完整承载一个 policy 使用的目标/role 集合。 |
| `spec.entries[].targetRef` | R | `TargetKey` 中的 namespaced `ModelServing` 引用，kind 必须解析为 `ModelServing`。 |
| `spec.entries[].role` | O | 非空 role 名；省略代表整个 deployment。 |
| `spec.entries[].modelIdentity` | R | `name` 和不可变 `revision` 或 `digest`，均非空；不得仅用可变标签。 |
| `spec.entries[].backend` | R | `name`、`engine`、`engineVersion`，均非空；标识影响画像的推理后端和引擎。 |
| `spec.entries[].hardwareClass` | R | `acceleratorType` 及影响曲线的 `topology` 描述；具体拓扑字段和规范化待评审。 |
| `spec.entries[].servingConfigFingerprint` | R | 非空；算法/规范化版本及摘要，覆盖模型制品和修订、引擎镜像/版本、并行度、量化、KV-cache、batching、queue 等有效配置。格式和跨组件产生一致值的办法待评审。 |
| `spec.entries[].workloadEnvelope` | R | 包含下表的统计定义、ISL/OSL 范围和联合工作区域；不将单维最大值的笛卡尔积视为已画像。 |
| `spec.entries[].slaTarget` | R | `ttft`、`itl` 各含有限非负 `value` 和 `Statistic`；声明延迟单位、统计量及范围，不能用 SLA 代替身份或 envelope 验证。 |
| `spec.entries[].baselineCurve` | R | 包含下表的坐标、统计、点、插值维度和边界；每个点对应同一 entry 的配置。 |
| `spec.entries[].correctionPrior` | R | 先验及来源/版本的结构；无可信先验时显式表示不可用，不暗示可复用在线因子；数值编码待评审。 |
| `spec.entries[].scalingPolicyHints` | R | 带上下界和来源的建议；可显式为空，任何建议均不能覆盖现有副本、行为或 role ratio 硬约束。具体建议字段待评审。 |
| `spec.entries[].confidence` | R | `value` 为有限数且在 `[0,1]`；`method`、`version` 描述计算方法。启用阈值待评审，不能由高 confidence 绕过匹配。 |

### 联合 envelope 与曲线的候选结构

| 字段（相对于 entry） | 必需 | 约束 |
| --- | --- | --- |
| `workloadEnvelope.islRanges`、`oslRanges` | R | 各自包含 p50/p90/p99 的有限非负闭区间，以及对应 `Statistic`；每一声明分位数都须落入相应范围。 |
| `workloadEnvelope.regions[]` | R | 非空的已画像联合区域；每个区域带可判定的边界表示、适用配置和覆盖证明/来源，约束同时出现的 rate、concurrency、各 burst duration/magnitude 与 ISL/OSL。区域表达式及边界编码待评审；未知区域不得放行。 |
| `workloadEnvelope.rateStatistic`、`concurrencyStatistic`、`burstStatistics[]` | R | 明确 per-replica 归一化、单位、统计、窗口及 burst 时长；与 policy 数据的来源、聚合和时间口径兼容。 |
| `baselineCurve.metrics.ttft`、`itl` | R | 各为 `Statistic`，记录 p95、单位、滚动窗口、target/role、pod 选择与跨 pod 聚合方法；修正比较使用相同定义。 |
| `baselineCurve.dimensions[]` | R | 列明坐标名称、单位、统计、归一化、有效闭区间和是否允许插值；至少覆盖 per-replica offered rate、active concurrency、ISL/OSL 分布。不可插值维度须精确匹配；区间不等于任意组合均有覆盖。 |
| `baselineCurve.points[]` | R | 非空；每项有唯一 `id`、完整坐标、replica 数、并行度/serving 配置和有限的基准 TTFT/ITL、容量及其单位；点必须属于已声明覆盖。用于除法的基准延迟必须严格大于零。 |
| `baselineCurve.interpolation` | R | 列出允许的维度、算法/版本、有效 bracket 和覆盖判定；不支持的维度不插值，不得外推或跨配置插值。几何表示和多维插值算法待评审，无法验证时跳过。 |

## AutoscalingPolicy：可选增量及状态

以下仅列增量，不改变现有目标、指标、缩放行为和硬约束。两个 feature gate 均默认关闭；未配置 `profileRef` 时保留现有路径。`profileRef` 已配置且 hints 启用时没有可用 `workloadAssumptions`，应报告不适用并回退，而不是假定无负载。字段的 admission 验证不能因 gate 关闭而被误认为不存在。

| 字段 | 必需 | 类型、默认/验证及语义 |
| --- | --- | --- |
| `spec.profileRef` | O | `ExactBundleRef`；四个成员均必需。单次 policy 更新固定整个目标/role 集合到同一修订；禁止浮动 latest。 |
| `spec.objectivePolicy` | O | 拟新增的候选字段，可包含 `mode` 可选字符串；空对象表示无额外目标。枚举、验证及语义待评审，不得改变硬约束或擅自宣称已支持。 |
| `spec.fallbackPolicy` | O | 拟新增的候选字段，可包含 `strategy` 可选字符串；空对象使用现有 fallback 行为。可选枚举和兼容语义待评审，任何取值不得关闭本契约的安全回退。 |
| `spec.objectivePolicy` | O | 候选保留现有 `mode` 可选字符串；空对象表示无额外目标。枚举、验证及语义待评审，不得改变硬约束或擅自宣称已支持。 |
| `spec.fallbackPolicy` | O | 候选保留现有 `strategy` 可选字符串；空对象使用现有 fallback 行为。可选枚举和迁移待评审，任何取值不得关闭本契约的安全回退。 |
| `spec.workloadAssumptions` | O/C | `profileRef` 存在且启用 hints 时为消费前置；包括下述 aggregate、有效期、routing bounds 和所需 target/role 数据。缺失时回退，不要求为了兼容而拒绝旧 policy。 |
| `spec.workloadAssumptions.validity` | C | `Interval`；使用时须覆盖被验证的时间范围，过期或不能证明覆盖则回退。 |
| `spec.workloadAssumptions.aggregate` | C | `Demand`，policy-total：路由前 offered arrivals，包含排队、拒绝及无法路由的请求，不用完成吞吐代替；重试口径一致且不重复计数。 |
| `spec.workloadAssumptions.routingBounds[]` | C | 按 `TargetKey` 唯一；heterogeneous 对每目标提供 `targetRef`、`rateUpperBound`、`concurrencyUpperBound`、各 `burstUpperBounds[]`、对应 `Statistic`、`validity`、`source` 和实际约束/已验证运营契约的证据引用；均为非负 target-total 上界，单目标独立安全。来源新鲜且契约覆盖当前区间；历史 share 不构成保障。skew 上界或经验证的最坏每副本上界及其范围/有效期也须可验证；证据编码待评审。 |
| `spec.workloadAssumptions.targetDistributions[]` | C | 按 `TargetKey` 唯一；声明或测量每 target 的 `isl`、`osl` 和来源/有效期；heterogeneous 不得以 policy-wide 分布替代。 |
| `spec.workloadAssumptions.roleDemand[]` | C | disaggregated 时按 `TargetKey` 唯一；每 role 的 `Demand`、来源和有效期独立声明或测量，基准须与对应 role 曲线一致。 |
| `status.observedGeneration` | O | 已有字段；使用现有 status subresource，表示对应观测的 policy generation。 |
| `status.profileDecision` | O | 候选字段：`resolvedRef`（成功解析时的 `ExactBundleRef`）、`decision`（候选 `Applied`/`Fallback`/`NotConfigured`）、`reason`、`message`、`observedGeneration`；未解析时不得伪造 resolved UID。具体 condition/type/reason 命名待评审。 |

### 需求分配、ready 与 joint 验证

1. 每次以同一 policy generation、同一 bundle 修订验证完整候选 tuple：每目标候选副本数及带时效的需求分配；现行 generation/reference 已变化时丢弃该决策并重算。目标上界不必和 aggregate 精确相加，但已验证路由契约和候选必须共同覆盖完整 offered demand，包含不可路由、排队、拒绝和一致计数的重试；仅证明数学上有解不够。
2. homogeneous 将 aggregate 分配给唯一 target；heterogeneous 为每个 `params[].target.targetRef` 找到各自 entry 和分布；disaggregated 按 `(targetRef, role)` 独立检查 role 需求，prefill/decode 是顺序阶段，不将其作为独立后端流量份额相加。任一必需项缺失或不兼容，整策略不使用 hints。
3. 使用正的 **ready** 副本数和经验证的 routing/skew 契约，将 target-total rate、concurrency、burst 同时归一到 per-replica 基准；无法证明均分时须使用已验证的最坏 per-replica 上界，否则回退。零 ready 不接收需求、不除零。计划中的副本只能评估未来分配，未 ready 前不证明当前容量。
4. 同时检查 ISL/OSL、rate、concurrency、每个 burst、joint region、曲线、SLA 和全部硬约束。hint 缩容前还须验证移除后的 ready 容量及路由界；readiness、路由、需求或副本变化后及后续使用前重新验证。fallback 仍执行原有算法，但不保证 SLA。
5. 例：aggregate 200 requests/second，两个各 1 ready、副本画像各 100 requests/second，只有经验证的 100/100 目标及每副本上界，加上其他联合条件均成立才可通过；未知或失效 split 不通过。不得把 200 分别比较到每个目标，也不得假设当前 Router 强制执行优化器分配。

## ProfileFeedback：latest-only 状态快照

候选为 policy 同 namespace 的 namespaced CRD；每个 `(policy UID, targetRef, role)` 一个对象，名称由该键确定性派生，算法、碰撞处理及合法长度待评审。创建和复用时必须验证完整键，不能仅凭名称接受碰撞；owner reference 指向 policy 的真实 UID，policy 删除时由 Kubernetes 回收。跨 namespace owner 不允许。Autoscaler 是唯一 status writer，Configurator 只读；对象创建权限及防伪校验需配套 RBAC/admission。没有历史、确认、重放或逐窗口投递保证。

| 字段 | 必需 | 类型、约束与含义 |
| --- | --- | --- |
| `metadata.ownerReferences` | R | 指向同 namespace 的 `AutoscalingPolicy` name/UID；身份与 spec 一致。 |
| `spec.policyRef` | R | policy `namespace`、`name`、`uid`，均非空；UID 是对象身份，name 重建不复用。 |
| `spec.targetRef`、`spec.role` | R/O | `TargetKey`；role 省略表示整个 deployment。spec 身份创建后不变。 |
| `status.snapshot` | O | 未采集时可缺失；存在时一个完整快照，以 resourceVersion 条件整体替换，不能逐字段拼接不同窗口或版本。 |
| `status.snapshot.policyGeneration` | R | 正整数；观测所属 policy generation。 |
| `status.snapshot.bundleRef` | R | `ExactBundleRef`；此快照唯一所属 bundle 修订。 |
| `status.snapshot.window` | R | `Interval`；实际测量起止及实测持续时间，非名义配置值。 |
| `status.snapshot.operatingPoint` | C | `Demand` 中的可测 per-replica rate、concurrency、ISL/OSL 坐标及 replica 数、并行度和采集口径；计算成功时全部必需，skip 时保留已知值并说明缺失原因。 |
| `status.snapshot.servingConfigFingerprint` | C | 成功计算时必需；skip 时若不可得则省略并记录原因。 |
| `status.snapshot.curveLookup` | C | 成功时必需：曲线身份、点 ID 或各维 bracket 点 ID、插值维度/算法和权重；skip 时记录已知信息，不伪造查找结果。 |
| `status.snapshot.coverage` | R | 实际采样数、期望或所需覆盖量、覆盖时间、缺口/累计 warm-up 标记及其定义；最小覆盖阈值待评审。 |
| `status.snapshot.metrics.ttft`、`itl` | C | 每个结果记录 `Statistic`、`actual`、`expected`、`factor` 或 `skipReason`；数值有限，缺指标或不匹配时对应结果 skip，不保留旧因子。快照总状态须明确成功或 skip。 |
| `status.snapshot.skipReason` | C | 整体不能计算时必需；具体可机器读取的 reason 枚举待评审。单指标失败也必须留下对应 reason。 |

### 曲线匹配与 correction

1. 先确认 policy UID/generation、精确 bundle 和 target/role、实际配置 fingerprint、profile 有效性、指标定义及测量窗口。测量起止、覆盖、pod 选择和聚合须与曲线兼容；累计 warm-up、缺直方图、覆盖不足、不同 p95/单位/范围均 skip。现有 collector 名义 60 秒但可能选更旧快照或累计值，不能以配置值证明可比。
2. 再将观测的 offered rate、concurrency、ISL/OSL 与 replica/并行配置按曲线定义匹配。所有必需坐标存在、统计与归一化一致，实际点落入 joint 覆盖和曲线边界时，才在允许维度和有效 bracket 中插值；不外推、不跨配置、不代用均值或其他百分位。记录观测坐标和实际点/bracket。
3. 最后分别计算 TTFT p95 与 ITL p95 的 `observed / matched baseline`。baseline 必须有限且严格大于零，observed 有限且非负，因子有限；否则对对应结果 skip 并记录原因。同一曲线不同负载处，观测等于各自匹配基准时因子均为 1；不得用固定基准把负载变化解释为模型误差。

### 并发写入与读取比较顺序

写入者对同一反馈对象读取 resourceVersion 后整体写入；冲突则重新读取、比较并决定是否重试，绝不盲写。比较顺序：

1. 先验证反馈键/owner；键不匹配拒绝。比较 generation：更高者胜出，较低者丢弃，不论 bundle 是否回滚。
2. generation 相同且 bundle UID/version 相同，比较 window end：较晚者胜出；同一窗口的重试幂等，不合并内容；较旧或顺序不明确（例如相同 end 但不同 start）丢弃。更新的 skip 覆盖旧成功。
3. 同 generation 但 bundle UID/version 不同，不能仅按时间或版本排序；属于不一致/不可比较状态，丢弃候选并记录原因、重新读取当前 policy 后重算。policy 变更可与写入并发，不能假设跨资源原子性。
4. Configurator 读取时重新核对当前 policy UID/generation 和完整 bundle 身份、target/role、当前 workload 与候选 entry 的 fingerprint，并以 window end 验证配置的最大时效。缺失、过期、skip、身份或配置不匹配均忽略该 correction，按无该 correction 生成；不可复用其他版本或旧观测。最大时效和部分指标 skip 的消费规则待评审，缺规则时不复用不确定因子。

## Admission、删除竞态与维护 teardown

### 常规操作和竞态

- Bundle 创建必须携带保护 finalizer；admission 拒绝 spec 更新、拒绝普通用户及 controller 移除 finalizer，并以 fail-closed 配置处理 webhook 不可用。RBAC 限制特权维护路径；资源的所有创建/更新路径及 webhook 的 `failurePolicy`、匹配规则、身份认证和权限均须覆盖，不能仅靠客户端约定。
- 新增或更改 policy 引用时，admission 对 API server 做 live read，拒绝对象不存在、正在删除、UID/version 不符或读取失败。是否及如何允许保留原引用的无关更新须在评审中明确，不能削弱清引用或旧 policy 兼容性。
- Admission 的读取与 policy 持久化并非原子。时间线：引用请求先通过 live read → 删除开始并设置 `deletionTimestamp` → 引用写入才持久化。V1 **绝不自动移除**保护 finalizer，因此即使出现该次序，对象仍被保护；reconcile 再查 UID/version、删除状态、过期和适用性，对 terminating bundle 报原因并回退，而不是消费它。删除请求不表示立即完成删除。
- 管理员若绕过协议强制移除 finalizer，仍可能令引用失效；consumer 必须识别缺失或同名重建后的 UID 不符并回退。这是异常兜底，不是允许在线安全回收的证明。

### 手工回收和 teardown 的顺序

1. 停止受影响 bundle 的发布/推广；清除或迁移所有受影响 policy 的引用，覆盖所有可引用它的 namespace 和写入路径。保持 admission 及依赖可用。若要删除 namespace 或卸载，先完成其全部 bundle 的本流程，不得先移除 webhook。
2. 建立并确认覆盖所有引用获取/变更及推广路径的**引用写入 fence**；允许必要的清引用操作但不能借此获取目标引用。fence 必须对所有相关 API 写入者生效，包括已有权限的 controller 和管理员；具体实施与可证明生效的机制待评审，单纯停止 Configurator、检查一次列表或依赖 RBAC 变更立即传播均不足以证明 fence。
3. fence 保持生效，排空所有 fence 生效前已准入及在途的 policy 写入，并证明无此类写入可在检查之后落盘；仅等待任意固定时间、缓存同步或一次 live list 不是排空证明。排空机制、观测点和失败恢复方式是 Phase 1 发布前阻塞项。
4. 使用 live API reads 在完整引用范围检查**无 policy 引用该 bundle UID**，并核验该 bundle 的反馈保留期已届满；保留期的定义、起点、数据来源和检查方式待评审。任一检查失败或不能证明静默状态时停止，保留 finalizer 和 fence，不得改用缓存判断。
5. 经授权的维护者才可移除 finalizer；持续保持 fence 直至确认对象删除完成。对每个受影响 bundle 重复该过程，之后才允许关闭 admission 服务/依赖或完成 namespace 删除、卸载。服务与 bundle 同 namespace 时也须先在服务存活期间完成清理；中断或失败时恢复安全 fence 并重试，不得为完成 teardown 绕过检查。

这不是自动 GC 协议。未来自动回收必须将引用获取与 finalizer 移除串行化，不能使用 check-then-delete 代替。Phase 1 必须以可执行机制和测试证明 fence、排空、live 检查和 fail-closed 安全性质；如果做不到，不得宣称支持该维护/发布路径。

## Rollout、rollback 与 fallback 矩阵

| 场景 | admission / 操作结果 | 消费或反馈结果 |
| --- | --- | --- |
| 两 gate 关闭或无 `profileRef` | 现有 policy 保持原行为；已配置字段仍受适用的 API 校验 | 不应用 hints、不产生 correction；现有算法负责缩放。 |
| 发布新 bundle | 创建新不可变对象并携带 finalizer；不修改 policy | 活动版本不变，候选不会自动生效。 |
| 显式 canary 后推广 | 操作者以 resourceVersion 冲突处理更新精确引用，不覆盖无关字段；单 policy 全目标同时切换 | 逐次重新验证整个 revision；状态显示已解析身份及 Applied/Fallback。 |
| 请求回滚到缺失、terminating、UID/version 不符的旧对象，或 live read 不可用 | admission 拒绝更新；原引用保持不变 | 按原引用重新校验并执行；不能声称回滚成功。 |
| 回滚被接受，但旧 revision 过期、身份/配置/需求不兼容 | 引用已更新，保留该事实 | 状态记录具体原因，整 policy 不应用旧 hints，走原算法；选择/生成兼容 revision。 |
| 对象被删或同名重建、目标/role 缺失、fingerprint/model/backend/hardware 不符 | 引用获取时能发现则拒绝；已有引用可能因竞态或特权操作失效 | reconcile 诊断并整 policy 回退，不使用部分或错误 revision。 |
| 缺 workload、低 confidence、过期、缺联合覆盖、SLA/硬约束不满足 | 不把 admission 成功视为适用性证明 | 状态说明原因，整 policy 走现有算法。阈值未定时不能将未知信心判为通过。 |
| 路由/每副本 skew 无保证、上界失效、零 ready 接收需求或缩容后容量不足 | 可持久化不等于运行时验证通过 | 禁用该轮全部 hints；计划副本不替代 ready；原算法不保证 SLA。 |
| feedback gate 关闭 | 不改 bundle 和 policy 引用 | 不执行 correction 相关采集或写入 `ProfileFeedback`；不使用该 gate 产生新的 correction。 |
| feedback gate 开启但观测/窗口/曲线/指标不可比 | 不改 bundle 和 policy 引用 | 跳过相应 correction，并写可诊断的 skip；不能沿用旧因子。 |
| 反馈缺失、覆盖不足、过期、乱序、旧 generation/版本或 fingerprint 不符 | 冲突后重读；过时/不可比较快照不覆盖较新快照 | Configurator 忽略不匹配因子；latest-only 可丢失未读窗口。 |
| admission 不可用、fence/排空/引用/保留期无法确认 | fail closed；维护和 teardown 停止，保留 finalizer | 已有引用仍须按 reconcile 的实际可验证状态决定；无法验证时回退。 |

## 待评审问题与验收证据

以下均**未决**；负责人、评审意见、决定、日期和链接待真实评审后补充，不代表已通过。

| 议题 | 需要的决定或证据 | 状态 |
| --- | --- | --- |
| API 兼容与编码 | group/version、namespaced 范围和跨 namespace 授权；既有 policy 的兼容、升级和回滚；数值、单位、列表 map key、size 和 fingerprint 的规范化 | 待评审 |
| envelope/曲线 | joint region 的可判定表示与来源；多维插值/bracket、coverage 与统计窗口转换规则；不支持时如何诊断 | 待评审 |
| 路由和 skew | 哪些实际约束或经验证运营契约能覆盖所有 offered demand、重试、每副本 skew 及有效期；如何验证和失效 | 待评审 |
| 生命周期 | fence 全写入路径的实施及 fail-closed 证明、在途写入排空屏障、跨 namespace live 查找、反馈保留期；同 namespace webhook teardown | 待评审，Phase 1 安全出口阻塞 |
| 反馈 | 确定性名称及碰撞处理、状态 writer 身份、同窗口幂等、部分指标 skip、最大 age 和最小样本覆盖 | 待评审 |
| 策略与质量 | confidence 方法/阈值、objective/fallback 字段兼容语义、NPU 硬件拓扑和初始数据、Configurator 消费频率 | 待评审 |
| 状态与运维 | condition/reason 枚举、权限分离、审计与故障恢复、具体 promotion/rollback 操作 | 待评审 |

Phase 1 至少需证明：不可变与 finalizer 强制、webhook 不可用 fail-closed、精确身份及同名重建、引用先准入后删除的竞态、fence/排空/live 检查/保留期、同 namespace admission 服务的 namespace 删除和卸载，以及旧 policy 和 gate 关闭兼容。后续阶段还需按原 proposal 验证三路径整体回退、200 requests/second 路由案例、ready/缩容、不同负载曲线匹配、反馈冲突/乱序与 canary/rollback。上述均是**待执行的验收要求**，不是已完成测试或实现的记录。