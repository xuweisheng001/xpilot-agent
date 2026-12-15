# xtool-agent-mvp

xTool 工单售后 Agent 层的**可运行切片**。目的不是做成产品，而是验证三件事真的能跑：

1. **8 节点状态机 + 人工信号挂起/恢复**（Temporal durable execution）
2. **有界 ReAct 循环 + 结构化输出校验 + 置信度三因子合成**
3. **确定性规则引擎**（CEL 保修判定 + 运费责任矩阵）

设计文档见上一级目录的 `Agent 技术栈选型与技术设计.md`。

---

## 1. 它证明什么

| 文档里的主张 | 代码里的落点 | 验证方式 |
|---|---|---|
| 编排层与 Agent 运行时必须是两个东西 | `internal/workflow` vs `internal/agent` | `workflow_test.go` |
| 信号回路写错会让工单静默挂死 | `internal/workflow/workorder.go` 先注册通道再 Await | 4 条工作流测试 |
| 备件锁定要有 TTL 补偿 | Selector 竞争（timer vs 推进信号） | `TestWorkflow_AllocationWatchdogReleases` |
| 置信度不能取模型自报 | `internal/agent/confidence.go` 三因子 | `confidence_test.go` |
| 保修/金额只能确定性计算 | `internal/rules/*.cel` | `engine_test.go` |
| 写闸门必须硬隔离，不能靠提示词 | `internal/tools/gateway.go` 白名单 + 风险分级 | `gateway_test.go` |
| BOM 外备件不得推测 | `Diagnose` 里按主数据丢弃未知 SKU | 桩数据含 `NOT_IN_BOM` 被丢弃 |
| **LLM 挂了工单不能停（C8）** | `Diagnose` 返回 `Degraded`，编排层转人工继续 | `degrade_test.go` 注入永远失败的模型 |
| **Prompt 与 Schema 不漂移** | `internal/agent/schema.go` 由 schema 渲染 prompt | `schema_test.go` 7 条守卫 |
| **准确率是可测量的** | `cmd/eval` + 16 条标注用例 | 见第 11 节 |
| **程序性记忆（Skill）可执行、可验证** | `internal/skill` + `skills/*.yaml` | `skill_test.go` 13 条 + 步骤遵循率指标 |
| **上下文可压缩且不丢关键信息** | `internal/context` 分层装配 + 回取指针 | `context_test.go` 8 条，含"最新一轮永不折叠" |
| **长期记忆可检索且不污染判断** | `internal/memory` 向量/关键词双通道 + 冲突降权 | `memory_test.go` 8 条；A/B 见第 15 节 |
| **Token 花在哪能查清（归因）** | `internal/cost` 台账 + `cmd/cost` | 按 Agent/用途/工单三维拆解 + 异常工单 |
| **简单查询不触发模型（分流）** | `internal/router` 规则直达 + `/ask` | 20 条用例：分流 60%、误分流 0 |

## 2. 目录

```
cmd/worker      Temporal worker（注册工作流 + Activity）
cmd/api         建单 / 查询 / 发信号的 HTTP 入口（已实测）
cmd/demo        端到端剧本，打印可读的流程流水
cmd/simulate    零依赖剧本（进程内引擎，不需要 Temporal 服务）
cmd/eval        离线评测：top-1 准确率 / 转人工率 / 延迟 / token 成本
cmd/ctxdemo     上下文装配演示：不同预算下保留/折叠多少轮（不调用模型）
cmd/cost        token 台账归因：按 Agent / 用途 / 工单拆解，找异常工单
Dockerfile      多阶段构建（静态二进制 + alpine），worker/api 共用一个镜像
docker-compose  一键起 Temporal + Postgres + worker + api
.github/        CI：gofmt + vet + test -race + build + 镜像构建
docs/RELEASE.md 部署、环境变量、发布检查清单、回滚、已知限制
cmd/route       意图分流评测：分流比、意图准确率、误分流数
docs/           技术债务与缺陷的闭环记录（每个问题一份，见 docs/README.md）
cmd/probe       模型调试探针：打印原始输出与 schema 校验结果
internal/
  workflow      8 节点状态机、信号定义、状态
  activity      能力层：受理/诊断/预检/保修/报价/补偿
  agent         有界 ReAct 循环、置信度合成、诊断 prompt 与 schema
  llm           自研模型网关（OpenAI 兼容）+ 离线桩 + 预算 + schema 校验
  tools         工具四要素声明 + 网关中间件链 + mock ERP
  rules         CEL 规则引擎与 .cel 源文件
  store         SQLite：设备档案 / 保修矩阵 / 备件主数据 / 库存
  app           进程装配
```

## 3. 快速开始

**零依赖看效果**（不需要装任何东西）：

```bash
go run ./cmd/simulate
```

它用 Temporal 的进程内引擎跑三个场景，打印完整状态流水。跑的是同一份 `WorkOrder` 工作流代码，所以结论对线上同样成立。

**跑真实服务**：

```bash
# 1) 启动本地 Temporal（单二进制 + SQLite 后端，不需要 docker-compose）
temporal server start-dev

# 2) 另开终端，启动 worker
go run ./cmd/worker

# 3) 第三个终端，跑端到端剧本
go run ./cmd/demo
```

默认走**离线桩**，不需要任何 API Key。想接真模型：

```bash
cp .env.example .env
# 填 LLM_BASE_URL / LLM_API_KEY / LLM_MODEL，然后
export $(grep -v '^#' .env | xargs)
go run ./cmd/worker
```

## 4. HTTP 接口（已实测）

完整链路验证过：建单 → 查询到 `AwaitingReview=true` → 复核 → 推进 → 路径决策 → `node=done`。

```bash
# 建单
curl -X POST localhost:8080/workorders \
  -d '{"sn":"SN-M1-0001","description":"laser no output","locale":"en-US"}'

# 查状态
curl localhost:8080/workorders/CASE-xxx

# 人工复核
curl -X POST localhost:8080/workorders/CASE-xxx/signals/human_review \
  -d '{"approved":true,"reviewer":"supervisor"}'

# 路径决策
curl -X POST localhost:8080/workorders/CASE-xxx/signals/path_decision \
  -d '{"path":"repair","reviewer":"supervisor"}'
```

## 5. 演示数据

| S/N | 机型 | 渠道 | 预期行为 |
|---|---|---|---|
| `SN-M1-0001` | M1 | 授权 DTC | 核查 1/4 节点 → 置信度 0.425 → **挂起等人工**；保内，报价 0 |
| `SN-P2-0002` | P2 | 授权 Amazon | 核查 4/4 + 有证据 → 0.9 → 跳过人工；Care 绑定 |
| `SN-F2-0003` | F2 | 非授权转售 | 高置信度但**保外**；验证渠道校验 |

```bash
DEMO_SN=SN-P2-0002 go run ./cmd/demo
```

## 6. 测试

```bash
go test ./...          # 全绿
go test ./internal/workflow -v
```

工作流测试用的是 Temporal 的 `testsuite`（进程内、mock clock），**不需要起服务**，所以 CI 里能直接跑。

## 7. 已知省略（不是遗漏，是刻意）

- 预约/维修/质检三个节点只做状态推进，没有真实排期与派单
- 备件预测未实现（属 P2，且它不是 LLM 问题）
- 检索层（pgvector / Neo4j）未接入，故障树用一张表代替
- 前端审批台未做，审批单只落日志
- 真实 ERP / 设备云 / 物流全部为 SQLite + 桩
- OTel 未接入，用 `log/slog` 结构化日志代替 trace

这些省略不影响上面那张"它证明什么"的表——**证明的每一条都在 `go test` 里有对应用例**。

## 8. 真机验证记录（Temporal 1.10.2 / Server 1.32.3）

用 `temporal server start-dev` 起真实服务，worker + demo 全链路跑通，三个场景结果与 simulate 一致：

| 场景 | 置信度 | 是否人审 | 保修 | 报价 |
|---|---|---|---|---|
| M1 授权渠道 | 0.425 | 是 | warranty（365 天内） | USD 0.00 |
| P2 授权 + Care | 0.900 | 否 | care（激光管 180 天已过，Care 延保生效） | USD 0.00 |
| F2 非授权转售 | 1.000 | 否 | none（渠道校验不通过） | USD 208.25 |

### 跑真服务才暴露的三个问题

这三个都是设计文档审不出来、单元测试也测不出来的，值得单独记一笔：

**① `localhost:7233` 在 macOS 上解析到 `::1`，gRPC 握手超时**

`client.DefaultHostPort` 是 `localhost:7233`。worker 能连上（它先尝试 IPv4），demo 直接报
`failed reaching server: context deadline exceeded`。改成显式 `127.0.0.1:7233` 立刻正常。
**教训**：本地开发环境的默认地址不要用 `localhost`，尤其在同时装了 v4/v6 栈的机器上。

**② 诊断结论在人工复核之后才落库，审批人看到的是空的**

第一版把 `st.applyDiagnosis(diag)` 写在复核 `Await` 之后。结果是 `AwaitingReview=true` 时
`Diagnosis == nil`——审批人打开工单什么也看不到，演示脚本也因此空指针崩溃。
正确顺序是**先落状态，再等人审**：人工复核的对象就是那条已经记录在案的结论。

顺带发现第三个更隐蔽的时序问题：`AwaitingReview` 这个标记如果放在 `CreateApprovalTask`
这个 Activity **之后**设置，外部 Query 会看到一个"诊断已完成但还没在等人审"的中间态。
Activity 调用会让出执行权，Query 完全可能落在这个窗口里。所以标记必须设置在**任何会让出
执行权的调用之前**。

**③ 超时默认放行的诱惑**

写复核超时分支时最容易顺手写 `if !ok { continue }`（超时就继续往下走）。这等于把置信度闸门
完全废掉——低置信度的工单会静默进入维修流程。代码里强制走 `escalate`，并有
`TestWorkflow_ReviewTimeoutEscalates` 盯着。

### 接真模型（通义 qwen-plus）后暴露的三个问题

**④ 模型看不到我们用来校验的 schema —— 输出契约必须写在 prompt 里**

第一版 system prompt 只写了规则（"只用 BOM 里的 SKU""不要输出金额"），没写字段清单。
schema 只存在于校验代码里，模型根本不知道。结果 qwen-plus 返回：

```json
{"fault_code":"LASER_NO_OUTPUT","checked_nodes":[...],
 "required_bom":["PSU-M1-24V-5A","LT-M1-80W-FC"]}
```

漏了 `is_hardware` / `remote_fixable` / `evidence` 三个必填字段，`required_bom` 还是字符串数组
而不是对象数组。修复重试两次仍然失败，最终 `output_schema_invalid` 降级。

**教训**：JSON Schema 是兜底，不是沟通手段。prompt 里要有完整的字段清单、类型、示例，
schema 只在模型违约时负责拦下。修完 prompt 一次通过。

**⑤ 3 次采样串行会打爆 Activity 超时**

一次诊断 = 3 次采样 × 2 轮（工具调用 + 出结论）= 6 次模型调用。串行跑在 qwen-plus 上
经常超过 30s，`StartToCloseTimeout` 直接超时，工单卡在 diagnosis 节点。

改成并发执行（采样之间彼此独立，且每个采样用独立网关实例避免幂等缓存串味），
延迟降到单次调用的量级，同时把 Diagnose 的超时预算单独提到 90s。

**⑥ 用 `lsof -ti:7233 | kill` 会杀掉 Temporal 服务端**

调试时想停 worker，结果 `lsof -ti:7233` 命中的是服务端。worker 不监听 7233，
它只是客户端。停 worker 请按 task id 或进程名。

`cmd/probe` 就是排查这类问题的工具：它用真实模型跑两轮诊断（工具调用 + 出结论），
打印原始输出与 schema 校验结果，比在 app 里加日志快得多。

## 9. 关于模型接入

`internal/llm` 实现的是 **OpenAI 兼容协议**（`POST /chat/completions`），DeepSeek / 通义 /
智谱 / 硅基流动 / vLLM / OpenAI 都能直接用。

**Command Code 的 API Key 不能用在这里**，实测结论：

| 尝试 | 结果 |
|---|---|
| `POST /v1/messages`（Anthropic 协议，x-api-key 与 Bearer 都试过） | `404 not a registered API route` |
| `POST /v1/chat/completions`（OpenAI 协议） | 同上 404 |
| `POST /v1/generate`（可用，但需 `x-command-code-version` 头） | 400：要求 `config.workingDir` / `config.date` / `config.environment` 等 CLI 会话上下文 |

也就是说它暴露的是 CLI 自己的 Agent 执行协议，不是通用模型接口。要用真模型，换任意一家
OpenAI 兼容的 key 填进 `.env` 即可，代码不用改。

## 10. Prompt 与 Schema 同源（防漂移）

第 8 节问题 ④ 的根因是"schema 在代码里、prompt 在文本里，两份各自维护"。修法不是把
字段清单再抄一遍到 prompt，而是**让 prompt 从 schema 生成**：

```
model.FaultTree ──┬─▶ schema 的 fault_code.enum
model.KnownParts ─┘        │
                           ▼
                   DiagnosisSchema ──┬─▶ 运行时校验（jsonschema）
                                     └─▶ 结构示例 + 字段说明 ──▶ DiagnosisSystemPrompt
```

现在字段名、类型、必填标记、枚举、对象数组的形状都只有一份来源。新增字段只改 schema，
prompt 自动跟着变。

### 七条守卫（`internal/agent/schema_test.go`）

| 测试 | 守的是什么 |
|---|---|
| `TestSkeletonValidatesAgainstSchema` | 生成的示例必须通过 schema 自身校验——最硬的一条自洽检查 |
| `TestContractCoversEverySchemaProperty` | 每个字段都出现在 prompt 里 |
| `TestContractMarksRequiredFields` | 必填字段没有被标成可选 |
| `TestSchemaEnumMatchesFaultTree` | schema 枚举与 `FaultTree` 完全一致 |
| `TestPromptListsKnownParts` | 已知备件清单与 `KnownParts` 一致 |
| `TestRenderRejectsUnsupportedType` | 遇到不支持的 schema 类型直接报错，不静默渲染成 unknown |
| `TestPromptIsDeterministic` | prompt 逐字节稳定（map 遍历必须排序，否则 prompt 缓存失效） |

`TestPromptIsDeterministic` 这条容易被忽略但直接影响成本：system prompt 是稳定前缀，
一旦顺序抖动，provider 侧的缓存命中率归零。

### 调试入口

```bash
go run ./cmd/probe -prompt     # 打印由 schema 生成的 system prompt，人工核对
go run ./cmd/probe             # 用真模型跑两轮，打印原始输出与 schema 校验结果
```

### 实测：形状说明是必要的

只给出类型表达式 `array<object{sku: string, qty: integer}>` 时，qwen-plus 仍会把
`required_bom` 写成 `["PSU_500W"]`（4/4 复现）。在字段说明里补一句由 schema 生成的
`元素必须是对象，形如 {"sku": string, "qty": integer}，不接受字符串数组` 之后，
降到约 1/3 失败，剩余靠修复重试兜住。

**结论**：类型表达式对人清楚，对模型不够；"正例 + 反例"才够。修复重试是第二道防线，
不能当主防线。

## 11. 评测结果（2026-12-14，qwen-plus）

```bash
go run ./cmd/eval        # 真模型，16 条标注用例
go run ./cmd/eval -mock  # 验证评测链路本身，不花钱
```

| 指标 | 结果 |
|---|---|
| top-1 准确率 | **16/16 = 100%** |
| 分类准确率 | AXIS_STUCK 4/4、EXHAUST_FAIL 3/3、LASER_NO_OUTPUT 5/5、MIRROR_DIRTY 4/4 |
| 转人工率 | 8/16 = **50%**（阈值 0.85） |
| 降级率 | 0% |
| 延迟 | p50 3.8s / p95 5.1s（3 采样并发） |
| token | 平均 6279 in / 420 out，单次 $0.0030 |

### 不要把这个 100% 当成能力结论

评测集只有 16 条、4 个故障码、描述都带明显关键词。它是**冒烟级**的，用来证明
"评测链路能跑、指标能测量"，不是 benchmark。真实评测集需要几百条脱敏历史工单，
还要覆盖口语化描述、多语言、错别字、以及描述与遥测矛盾的情况。

面试时如果被问准确率，正确说法是：

> "我搭了评测链路，16 条冒烟用例 top-1 是 16/16，但这个数字只能说明链路通。
> 真正有意义的数字需要几百条历史工单，那部分我还没做。"

**这比报一个漂亮的 100% 可信得多。**

### 这轮评测真正暴露的问题：转人工率 50% 过高

一半的工单被打回人工，说明阈值 0.85 配合当前权重 (0.5, 0.3, 0.2) 过于保守：
要让置信度过线，需要"4 个必查节点全覆盖 + 证据齐"，而模型通常只核查 2-3 个。

这不是 bug，是权重没校准——正好对应设计文档 §20 未决问题 1（是否按故障大类差异化）。
继续往下走应该做的：
1. 用标注样本做逻辑回归拟合三因子权重，而不是继续用手拍的 (0.5, 0.3, 0.2)
2. 按故障大类分别定阈值（电源类误判成本远高于光学类）
3. 把"转人工"拆成"低置信"与"降级"两个独立指标，现在混在一起看

## 12. 降级测试：证明 C8 不是纸上的

`internal/workflow/degrade_test.go` 注入一个永远返回错误的 Completer，断言：

- 工作流**仍然走到 `node=done`**，不挂起、不报错
- 诊断标记 `Degraded=true` 且 `NeedsHuman=true`
- 走人工复核分支，但**保修判定与报价仍然产出**（这部分是确定性代码，不该受模型影响）

这是整个项目里最值得在面试里讲的一条测试：它验证的不是"正常情况能跑"，
而是"坏的时候仍然正确"。

## 13. Skill：程序性记忆是怎么落地的

### 为什么不是"更长的 prompt"

| 类型 | 存什么 | 能否验证执行 |
|---|---|---|
| Tool | 一个原子动作 | ✅ 有返回值与 schema |
| Knowledge | 模糊知识（手册/条款） | ❌ 只能验证"召回到没有" |
| **Skill** | **有顺序的业务流程** | ✅ 能算"步骤遵循率" |

判据只有一条：**能不能机器验证 Agent 真的按步骤做了**。能，才是 Skill。

### 结构

```yaml
# internal/skill/skills/laser_no_output.yaml
name: 激光不出光排查
version: 3
match:
  fault_codes: [LASER_NO_OUTPUT]
steps:
  - id: read_telemetry
    tool: device.logs
    expect: 先读功率曲线与错误码，没看日志之前不要向用户提问
  - id: power_supply
    expect: 功率曲线恒为 0 且无报错 → 电源嫌疑
  - id: laser_tube
    kind: user            # 需要用户配合才能确认
    expect: 输出非 0 但明显偏弱 → 查激光管寿命
min_evidence: 2
min_adherence: 0.8
```

### 三个关键设计

**① 匹配用受理初判，不是诊断结论**

技能按 `Snapshot.FaultCodeCandidates`（受理阶段的关键词/分类器初判）匹配。
如果等诊断出故障码再匹配，就是**先射箭再画靶**——技能会永远"命中"。

**② 启动时三重交叉校验**

`step.tool` 必须在工具注册表里、`fault_codes` 必须在 `model.FaultTree` 里、
步骤数不能超上限、id 不能重复。任何一条不合法直接启动失败。
配置化的代价必须用校验补回来。

**③ 步骤分 auto / user，遵循率只对 auto 计算**

这是踩出来的：第一版所有步骤一视同仁，结果模型诚实地说"还没问用户"、
不写那些步骤，遵循率只有 **31%**，置信度被压到全部转人工。

**指标在惩罚正确行为。** 区分之后遵循率升到 **89.6%**，转人工率从
100% 降到 **31.2%**，准确率不变。

这条值得单独记：**设计指标前先想清楚"什么叫好"**，否则越优化越糟。

### 评测结果（同第 11 节的 16 条用例，qwen-plus）

| 指标 | 数值 |
|---|---|
| 技能覆盖率 | 16/16 = **100%**（命中专属技能，非兜底） |
| 平均步骤遵循率 | **89.6%** |
| 转人工率 | 5/16 = 31.2% |
| top-1 准确率 | 16/16 = 100% |

剩 5 条转人工的都是 `LASER_NO_OUTPUT`，遵循率 67%——模型查了遥测和电源，
但没明确排除散热（`water_flow`）。这是个**可解释的缺口**，不是噪声。

### 权衡清单

| 权衡点 | 结论 | 理由 |
|---|---|---|
| 什么做成 Skill | 确定性流程 + 可验证步骤 | 模糊知识走 RAG，原子能力走 Tool |
| 步骤粒度 | 一步 = 一个可独立验证的判断 | 太细 token 爆炸，太粗无法定位失败 |
| 配置还是代码 | YAML + 启动校验 | 运营能改不发版，校验挡住写坏 |
| 会不会僵化 Agent | 只约束"必须覆盖"，不约束顺序执行 | Agent 仍可额外探索 |
| 技能不匹配 | fail-open 到 `_default.yaml` | 不能因配置缺失让工单停摆 |
| 步骤没走完 | 降置信度 → 转人工 | 证据不足 ≠ 结论错误 |

### 技能覆盖率暴露的上游问题

技能覆盖率 = 受理初判命中专属技能的比例。当前 `candidatesFromText` 是关键词
映射，**而且是照着这 16 条评测集写的**，所以 100% 不能外推。真实系统里这一步
应该是分类器（历史工单训练）。这个指标的作用就是盯着上游：覆盖率掉，说明
技能写得再好也用不上。

## 14. 上下文压缩：分层，而不是截断字符串

```bash
go run ./cmd/ctxdemo     # 不调用模型，直接看不同预算下的装配行为
```

### 为什么要压缩，以及为什么不能简单截断

多轮排查会把工具结果越堆越多，而窗口和成本都有限。但**上下文不是等价的**：

| 层 | 内容 | 压缩策略 | 丢了会怎样 |
|---|---|---|---|
| 固定块 | system 提示、工单快照、技能步骤 | **永不压缩** | 设备型号/故障码丢了就是事故 |
| 工具轮次 | 每次 `device.logs` 的返回 | 旧轮折叠成摘要 + 回取指针 | 无伤，可重新取回 |
| 对话 | 确认与寒暄 | 最先折叠 | 无影响 |

所以压缩是**按层降级**：原文 → 摘要 → 指针。指针让"丢掉"变成可逆的。

### 两个必须遵守的约束

**① 压缩粒度是"轮"，不是"消息"**

OpenAI 协议要求 `tool` 消息必须紧跟对应 assistant 的 `tool_calls`。只删半轮，请求直接 400。
所以 `Turn` 的定义是"一条 assistant + 它触发的全部后续消息"，要么整轮留，要么整轮折叠。

**② 最新一轮永不折叠**

我在调试时踩过这个：折叠逻辑写成"从新到旧装满为止"，最新一轮也可能被折掉。
表现是**模型反复调用同一个工具直到迭代上限**——看起来像"模型变笨了"，其实是装配 bug。

同类 bug 还有一个更隐蔽的：`if cut > 0 { keep = turns[cut:] }`，当 `cut == 0`
（表示全部装得下）时反而把**所有轮次**丢掉。预算充足时压缩，正是最不该发生的事。

这两条都写成了测试（`TestNoCompressionWhenBudgetIsEnough`、`TestCompressOldTurnsKeepLatest`）。

### 丢了关键信息怎么补救

三层保障：

1. **硬事实不参与压缩**。固定块超预算时直接报错返回，而不是悄悄丢掉——
   成立的前提是"固定块足够小"，一旦违反说明提示词设计有问题，应该暴露。
2. **摘要必须写清"做过什么 + 怎么拿回来"**。只写"之前有 N 轮对话"是废的，
   模型和人无法据此判断。摘要里保留 `device.logs({"sn":"SN-M1-0001"})` 这类指针。
3. **可观测**。压缩发生时打 `context_compressed` 日志，`DiagnosisResult` 带
   `ContextCompressed` / `ContextTokens`，`cmd/eval` 汇总压缩次数。

### 实测：短会话永远触发不了

16 条评测用例的上下文压缩次数是 **0**。这不是 bug——诊断只有 2 轮，
而最新一轮是硬保留的，所以 2 轮会话在数学上不可能触发压缩。

**这个"0"本身就是结论**：压缩是为长会话（多轮追问、反复取日志）准备的。
反过来也说明一件事——**不要为了指标好看去压缩短会话**，那只会降低质量。

`cmd/ctxdemo` 用 8 轮合成会话把边界摆出来：

```
预算    保留轮次  折叠轮次  实际token  超支  摘要中的回取指针
20000   8        0        685       0     -
600     7        1        672       0     device.logs({"sn":"SN-M1-0001"})
120     1        7        270       19    device.logs(...), device.logs(...)
```

最后一行的"超支 19"是诚实的选择：连最新一轮都装不下时保留它并记录超支，
而不是丢掉它让模型失去继续推理的依据。

## 15. 长期记忆：情景记忆检索（以及一个负向结论）

```bash
go run ./cmd/eval                 # 默认配置
go run ./cmd/eval -recall=false   # 关闭召回做 A/B
```

### 结构

```
internal/memory/
  memory.go      Case / Index / 双通道打分 / Render
  seed.go        8 条内置历史案例（与评测集刻意不同）
  memory_test.go 8 条守卫
```

**两路检索**：有 Embedder 走向量（`text-embedding-v3`，1024 维），
没有或调用失败自动退化为字符三元组余弦——**召回失败不能让诊断失败**。

**打分不是纯文本相似度**：

```
score = 0.7 × 文本相似度 + 0.2 × 同机型 + 0.1 × 同故障码
```

只用文本会踩坑：两条描述措辞很像但机型不同，故障表现可能完全不同。

### 防污染的三个措施

长期记忆最大的风险是**把模型带偏**，所以：

1. **冲突案例封顶**：故障码与当前候选不一致的案例，得分上限 0.5 并显式标注
2. **注入时写明用途**：`历史工单，仅供参照，不要直接照搬结论`、
   `如果本单证据与案例不一致，以本单证据为准`
3. **阈值过滤**：得分 < 0.35 的案例不注入——宁可没有参考，也不要塞噪声

### 一个必须说的负向结论

16 条用例 A/B【实测】：

| 指标 | 关闭召回 | 开启召回 |
|---|---|---|
| top-1 准确率 | 100% | 100% |
| 转人工率 | 25.0% | 25.0% |
| 输入 token | 7097 | **8336（+17.5%）** |
| 单次成本 | $0.00333 | **$0.00385（+15.6%）** |

**召回没有带来任何质量提升，只增加了 15% 成本。**

原因不是实现错了，是**评测集没有区分度**：基线已经 100%，天花板效应下
任何优化都测不出收益；而且这批用例的关键词足够明显，本来就不需要历史经验。

完整分析见 [docs/tech-debt/TD-008](docs/tech-debt/TD-008-recall-no-measurable-gain.md)。
后续要做的是造"需要历史经验"的难例集，而不是继续优化召回本身。

## 16. 文档约定

每个处理掉的技术债务都在 `docs/tech-debt/` 下有一份闭环记录：
现象 → 影响 → 根因 → 定位 → 修复 → 验证 → 遗留 → 教训。

索引见 [docs/README.md](docs/README.md)。目前 9 份，其中 6 条是**跑起来才暴露**的。

## 17. Token 优化：计量 → 归因 → 分流 → 预算

这道题最容易答成"我会看日志"。真正的答案是四个层次，缺一层就查不清。

### 层次一：计量

每次诊断带 `TokenUsage{Prompt, Completion, Cached}`。
**缓存 token 必须单独记**——DashScope 返回里有 `prompt_tokens_details.cached_tokens`，
丢了它等于把已经付过钱的折扣数据扔掉。

### 层次二：归因（这是查"涨得快"的关键）

```bash
go run ./cmd/simulate -db file:sim.db   # 产生数据
go run ./cmd/cost -db file:sim.db
```

输出：

```
账目 18 条，涉及 3 张工单

按 Agent：
  diagnosis        18 次    27000 in      0 cached   2340 out  100.0%  $0.0136

按用途：
  tool_loop        18 次    27000 in      0 cached   2340 out  100.0%  $0.0136

按工单：中位数 9780 token，P95 9780 token
缓存命中率：0.0%
```

**归因的本质是写入时就把维度打进去**：`case_no / agent / purpose / sample / iteration`。
事后翻日志是凑不出这四个维度的。

`purpose` 特意区分 `tool_loop` 与 `repair`：**修复重试是最容易被忽视的成本放大器**，
一次 schema 不合规会多两次调用，但在"一次诊断"的视角里完全看不见。

排查顺序（写在 `cmd/cost` 的输出里）：

1. 先看**用途** —— repair 占比高说明输出契约有问题，不是模型贵
2. 再看**异常工单** —— 通常是工具被拒或迭代次数异常导致的重复调用
3. 最后看**缓存命中率** —— 低于 50% 说明稳定前缀被破坏了

### 层次三：分流

```bash
go run ./cmd/route
```

20 条用例：**分流 12/20 = 60%，意图准确率 12/12，误分流 0**。

分流判据刻意保守：**意图明确 + 抽到 S/N** 才直达。所以

- `"SN-M1-0001 的保修期到什么时候？"` → 直达，零 token，日期算自数据库
- `"保修期内换激光管要多少钱"` → 意图匹配了但**没有 S/N**，交回模型
- `"雕刻边缘模糊是什么原因"` → 交回模型

**误分流的代价远高于多花一次 token**：给用户一个基于错误设备的确定答案是事故，
多调一次模型只是花钱。

### 层次四：预算

| 层级 | 机制 | 位置 |
|---|---|---|
| 单次调用 | `Spec.TokenBudget`，超限判降级 | `internal/agent` |
| 上下文 | `ContextBudget`，折叠旧轮次 | `internal/context` |
| 单工单 | 60000 token 均摊到 3 个采样 | `internal/activity` |

单工单为什么用"均摊"而不是"边跑边扣"：三个采样是并发的，没有共享计数器；
均摊是并发下唯一可 enforce 的做法。超限会打 `workorder_budget_exceeded` 日志。

### 缓存：先做实验，再接代码

不猜文档，直接测。同一段 2088 token 的前缀连发三次：

| 方式 | 第 1 次 | 第 2 次 | 第 3 次 |
|---|---|---|---|
| 隐式（不设参数） | 0 | 0 | 1920 / 2088（92%） |
| 显式 `cache_control: ephemeral` | 0 | 2074 / 2088（99%） | 2074 / 2088（99%） |

结论：两种都可用，**显式标记命中更早、覆盖更全**。于是给 system 段打标记
（`internal/llm/client.go`，只标 system，user 段带工单快照不标）。

`TestCacheControlOnSystemOnly` 用本地假服务断言线上报文：system 必须是
block 数组且带 `cache_control`，user 必须还是字符串。

实测收益【实测，16 条用例】：

| | 关闭显式缓存 | 开启显式缓存 |
|---|---|---|
| 缓存命中率 | 47.8% | **60.3%** |
| 单次成本 | $0.00258 | **$0.00224（-13%）** |
| 输入 token | 8336 | 8336（不变） |

注意：关闭后仍有 47.8% 命中，因为 DashScope 有**隐式缓存**——
"关掉缓存"在这家 provider 上并不等于零命中。这也是为什么必须做 A/B 而不是看文档。

**过程中还修了一个计价 bug**（[TD-011](docs/tech-debt/TD-011-eval-cost-ignored-cache.md)）：
两次 A/B 的成本一模一样，命中率却差 18pp——查出来评测自己写了一套计价、
没读 `cached_tokens`，而台账那套是对的。同一指标两处算法，必然分叉。

## 18. 部署

```bash
cp .env.example .env         # 可选：填 LLM_* 和 API_TOKEN
docker compose up --build    # Temporal + Postgres + worker + api
curl localhost:8080/healthz  # {"status":"ok","db":"ok"}
```

不配 `LLM_*` 会自动走离线桩，整条链路仍然能跑。

**上线相关的最小能力**（本轮补齐）：

| 能力 | 实现 |
|---|---|
| 健康检查 | `GET /healthz`（免鉴权，含 DB ping） |
| 鉴权 | `API_TOKEN` → 所有业务端点要求 `Authorization: Bearer <token>` |
| 优雅关闭 | 收到 SIGTERM 后 `srv.Shutdown(10s)`，等在飞请求结束 |
| 静态二进制 | `CGO_ENABLED=0`，SQLite 是纯 Go 实现，能直接跑在 alpine |
| 配置外置 | `DB_PATH` / `TEMPORAL_HOST` / `LLM_*` / `API_TOKEN` 全部走环境变量 |

完整的环境变量表、发布检查清单、回滚方式、已知限制见 [docs/RELEASE.md](docs/RELEASE.md)。

## 19. 生产化（八个维度）

```bash
# 1 数据层：PostgreSQL（DB_DRIVER=postgres）+ 版本化迁移 + 备份
# 2 可靠性：限流（RATE_LIMIT_RPS）+ 请求超时 + LLM 熔断（LLM_BREAKER_FAILURES）
# 3 可观测：GET /metrics（Prometheus 文本）+ 访问日志 + X-Request-Id
# 4 安全：RBAC（API_TOKENS="tok:role,..."）+ PII 脱敏 + 审计（GET /audit）
# 5 成本：token 指标 / 预算超限告警 / LLM_FALLBACK_MODEL 降级链
# 6 质量：评测集 40 条 + -min-accuracy 门禁 + docs/DRILL.md 故障演练
# 7 运维：docs/RUNBOOK.md + deploy/k8s.yaml
# 8 容量：cmd/load 压测 + docs/CAPACITY.md 基线
```

细节见 [docs/README.md](docs/README.md) 的「生产化八个维度」表。
