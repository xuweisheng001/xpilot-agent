# 技术债务与缺陷记录

本目录记录项目里**每一个被处理掉的缺陷与技术债务**，按统一模板写闭环：
发生了什么 → 怎么定位 → 怎么处理 → 结果如何 → 遗留什么。

不是变更日志（changelog），而是**决策与教训的沉淀**。写下来的目的是：
下次遇到同类问题时不用重新踩一遍，以及在任何时候都能回答"当时为什么这么改"。

## 索引

| 编号 | 标题 | 严重级别 | 状态 | 一句话结论 |
|---|---|---|---|---|
| [TD-001](tech-debt/TD-001-signal-to-external-workflow.md) | 人工复核信号发给了外部工作流，工单静默挂死 | P0 | 已关闭 | 信号必须发给自己，`Await` 的条件要由接收方置位 |
| [TD-002](tech-debt/TD-002-diagnosis-saved-after-review.md) | 诊断结论在人工复核之后才落库 | P1 | 已关闭 | 先落状态再等人审，否则审批人看到空白 |
| [TD-003](tech-debt/TD-003-prompt-schema-drift.md) | 模型看不到 schema，输出契约没写进 prompt | P1 | 已关闭 | Prompt 与 Schema 必须同源，类型表达式对模型不够 |
| [TD-004](tech-debt/TD-004-serial-sampling-timeout.md) | 3 次采样串行跑爆 Activity 超时 | P1 | 已关闭 | 独立采样应并发，单次预算要单独设 |
| [TD-005](tech-debt/TD-005-localhost-ipv6.md) | `localhost` 解析到 `::1`，gRPC 握手超时 | P2 | 已关闭 | 本地默认地址写死 `127.0.0.1` |
| [TD-006](tech-debt/TD-006-context-compression-drops-turns.md) | 上下文压缩把正在用的轮次压掉了 | P0 | 已关闭 | 最新一轮永不折叠；预算充足时不能压缩 |
| [TD-007](tech-debt/TD-007-skill-metric-penalized-honesty.md) | 技能遵循率指标在惩罚模型的诚实行为 | P1 | 已关闭 | 指标定义错了会让系统越优化越糟 |
| [TD-008](tech-debt/TD-008-recall-no-measurable-gain.md) | 情景记忆召回无收益，成本 +17.5% | — | 待决策 | 负向结论也要记录：没有证据的优化不该默认开启 |
| [TD-009](tech-debt/TD-009-gitignore-bare-patterns.md) | `.gitignore` 裸模式误伤 `cmd/` 目录 | P2 | 已关闭 | 忽略规则要锚定根目录，否则会吞掉同名目录 |
| [TD-010](tech-debt/TD-010-cost-ledger-silently-lost-rows.md) | 成本台账静默丢数据（并发写 SQLite + 忽略错误） | P1 | 已关闭 | 可观测性设施本身也要被验证，`_ =` 会让失败无声 |
| [TD-011](tech-debt/TD-011-eval-cost-ignored-cache.md) | 评测的成本算法漏掉缓存折扣，与台账口径分叉 | P1 | 已关闭 | 同一指标只能有一处算法；数字过于一致是可疑信号 |
| [TD-012](tech-debt/TD-012-metrics-label-cardinality.md) | 指标 label 出现原始路径（r.Pattern 被 WithContext 拷贝截断） | P1 | 已关闭 | 测试通过 ≠ 生产正确，差在中间件顺序与请求拷贝语义 |

## 统计

- 已关闭：11
- 待决策：1
- 其中由**跑起来才暴露**的：TD-002、TD-003、TD-004、TD-005、TD-006、TD-007（6 条）
- 其中由**单元测试发现**的：TD-006（两条子问题）
- 其中由**代码评审/自查发现**的：TD-001、TD-009

这个分布本身就是结论：**设计文档审不出来的问题，跑一遍就出来了**。所以项目的验证策略是
"先能跑、再测、再测量"，而不是"先写完再想怎么验"。

## 写作约定

每个文档固定包含八节：

1. **现象** —— 外部可观察的表现（用户/运维视角）
2. **影响** —— 不修的后果，以及影响面
3. **根因** —— 机制层面为什么错
4. **定位过程** —— 怎么从现象找到根因（可复现的步骤）
5. **修复** —— 改了什么，为什么这么改
6. **验证** —— 用什么证明修好了（测试名/命令/数据）
7. **遗留与后续** —— 没解决的部分、风险、需要谁决策
8. **教训** —— 可以迁移到其他系统的经验

数字一律标注来源：`【实测】` / `【假设】` / `【源】`（引自需求文档）。

---

## 生产化文档

| 文档 | 内容 |
|---|---|
| [RELEASE.md](RELEASE.md) | 部署方式、环境变量表、发布检查清单、回滚、已知限制 |
| [RUNBOOK.md](RUNBOOK.md) | 告警速查、高频处置流程、备份恢复、巡检、变更纪律 |
| [DRILL.md](DRILL.md) | 6 个故障演练场景（注入方式 + 预期行为 + 对应测试） |
| [CAPACITY.md](CAPACITY.md) | 压测基线、瓶颈分析、扩容路径 |
| [EVAL.md](EVAL.md) | 评测集格式/标注规则、指标口径、`make eval-gate` 门禁、结果入档 |
| [INTERVIEW.md](INTERVIEW.md) | 面试数字卡：关键指标、三个深挖故事、高频追问、已知局限、演示路径 |

## 生产化八个维度（执行记录）

| # | 维度 | 做了什么 | 对应代码/文档 |
|---|---|---|---|
| 1 | 数据层 | PostgreSQL 双驱动 + schema 迁移版本 + 备份 | `internal/store/schema.go` |
| 2 | 可靠性 | 令牌桶限流、请求超时、LLM 熔断器 | `internal/httpmw`、`internal/llm/breaker.go` |
| 3 | 可观测 | `/metrics`（counter + histogram 分桶 + 派生比率 + runtime + Temporal 队列）、8 条告警 + Grafana 看板、OTel trace（HTTP→Temporal→Activity）+ Jaeger、访问日志分级/采样、admin 专属 pprof | `internal/metrics`、`internal/httpmw`、`internal/tracing`、`deploy/prometheus-rules.yml`、`deploy/grafana-dashboard.json` |
| 4 | 安全合规 | RBAC（viewer/operator/admin）、PII 脱敏、审计日志 | `internal/auth`、`internal/redact` |
| 5 | 成本 | token 指标、预算超限指标、模型降级链 | `metrics.Default`、`llm.Fallback` |
| 6 | 质量 | 评测集 16→60 + 标注规范、`make eval-gate` 真实模型门禁（结果入档 `docs/eval-results/`）、`scripts/drill.sh` + `cmd/chaos` 自动故障演练 | `testdata/`、`docs/EVAL.md`、`cmd/chaos`、`cmd/eval`、`docs/DRILL.md` |
| 7 | 运维 | RUNBOOK + K8s 清单（迁移 Job、HPA、PDB、NetworkPolicy）+ `cmd/migrate` | `docs/RUNBOOK.md`、`deploy/k8s.yaml`、`cmd/migrate` |
| 8 | 容量 | 压测工具 + 基线数据 + 扩容路径 | `cmd/load`、`docs/CAPACITY.md` |
