# 故障演练（Chaos Drill）

生产级不是"不出故障"，是"故障时行为符合预期"。本文列出 6 个必须演练的场景，
每个都有注入方式、预期行为、对应测试。

演练频率：上线前全量跑一遍，之后每次大版本前重跑。

## 自动演练

场景 1-5 可在进程内自动注入（真实代码路径 + 临时 SQLite，不依赖外部服务）：

```bash
./scripts/drill.sh              # 全部 6 个场景，任一失败退出码非 0
./scripts/drill.sh breaker      # 只跑一个：model-down|breaker|db-down|rate-limit|bad-output|replay
go run ./cmd/chaos -scenario breaker   # 单独跑某个进程内场景
```

- `cmd/chaos`：场景 1-5 的故障注入与预期校验（退出码反映结果）
- 场景 3 的 `/healthz 503` 与场景 6（Temporal 状态机重复/乱序事件）依赖
  HTTP 层测试 / Temporal testsuite，由 `scripts/drill.sh` 用 `go test` 触发
- 建议上线前与每次大版本前在 CI 之外跑一遍，把输出贴进演练记录

---

## 1. 模型不可用 / 超时

**注入**

```bash
LLM_BASE_URL=http://127.0.0.1:1 LLM_MODEL=x go run ./cmd/worker   # 连不上
# 或：把 LLM_API_KEY 改成错的
```

**预期**
- worker 日志 `model_unavailable`，诊断返回 `Degraded=true`
- 工作流仍走完：`node=done`，进人工复核分支（`diagnosis_needs_review`）
- 保修判定与报价照常产出（确定性代码，不依赖模型）
- `/metrics` 的 `diagnosis_total{result="degraded"}` 增长

**对应测试**：`internal/workflow/degrade_test.go`（持续失败 / 超时两种）

---

## 2. 模型连续失败 → 熔断

**注入**

```bash
LLM_BREAKER_FAILURES=3 LLM_BREAKER_COOLDOWN_S=30 ...
```

**预期**
- 连续 3 次失败后 `Breaker.State() == "open"`，后续调用立即返回 `ErrCircuitOpen`
  （不再等满 60s 超时）
- 30 秒后半开：放一次试探，成功则闭合，失败重新熔断
- 熔断期间诊断走 `Degraded` 降级路径

**对应测试**：`internal/llm/breaker_test.go`（4 条）

---

## 3. 数据库不可用

**注入** 停掉 postgres 容器，或把 `DB_DSN` 指向错误端口。

**预期**
- `GET /healthz` → **503** `{"status":"degraded","db":"unreachable"}`（k8s 会摘掉这个实例）
- 已连接的进程在查询时报错，但 HTTP 层返回 500 而不是 panic
- Temporal 工作流的重试策略会重试 Activity，DB 恢复后自动继续

**对应测试**：`cmd/api` 的 `TestHealthzDegradedWhenDBClosed`

---

## 4. 客户端打满（限流）

**注入**

```bash
RATE_LIMIT_RPS=1 RATE_LIMIT_BURST=2 ...
for i in $(seq 1 10); do curl -s -o /dev/null -w "%{http_code} " -X POST localhost:8080/workorders -H "Authorization: Bearer $TOKEN" -d '{}'; done
```

**预期**
- 前 2 次 200，之后 **429** + `Retry-After: 1`
- `/healthz`、`/metrics` 不受限流影响（探针/抓取不会被误杀）

**对应测试**：`internal/httpmw/middleware_test.go`

---

## 5. 模型返回不合规输出

**注入** 把 prompt 改坏，或用一个固定返回非 JSON 的 stub（测试里用 `llm.NewMock` 传坏 JSON）。

**预期**
- 修复重试 ≤ 2 次 → 仍失败则 `Degraded=true`（`output_schema_invalid`）
- **绝不**把未校验的输出传给下游

**对应测试**：`internal/agent/runner_test.go`、TD-003 的记录

---

## 6. 状态机收到乱序 / 重复事件

**注入** 同一事件重放 10 次；或构造超前/回退事件。

**预期**
- 重复事件不产生重复状态（幂等）
- 回退且时间戳更早 → 忽略；时间戳更新 → 判异常并挂起
- 超前 → 接受并标记补偿路径

**对应测试**：`internal/store`（upsert）、状态机迁移矩阵用例（`internal/activity` / `internal/workflow`）

---

## 演练记录模板

| 日期 | 场景 | 注入命令 | 实际表现 | 与预期一致？ | 跟进项 |
|---|---|---|---|---|---|
| | | | | | |
