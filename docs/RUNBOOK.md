# 运维手册（RUNBOOK）

值班时最常遇到的几件事：怎么判断、怎么止血、怎么回滚。每条都对应可执行的命令或指标。

---

## 1. 告警速查

| 告警 | 指标/日志 | 先看什么 | 止血动作 |
|---|---|---|---|
| API 5xx 飙升 | `http_requests_total{status=~"5.."}` | `docker compose logs api` | 回滚到上个镜像；摘掉该实例 |
| API 超时 | `http_request_duration_seconds_sum` 突增 | `/healthz` 是否 200 | 检查 DB 连接 / 模型超时 |
| 被限流打回 | `http_requests_total{status="429"}` | 调用方是否在刷 | 提 `RATE_LIMIT_RPS` 或封禁 key |
| 模型降级 | `diagnosis_total{result="degraded"}` | worker 日志 `diagnose_degraded` | 看 `LLM_*` 凭证 / provider 状态 |
| 预算超限 | `llm_budget_exceeded_total` | `cmd/cost` 查异常工单 | 看是否工具被拒后重试循环 |
| 缓存命中骤降 | `llm_tokens_total{kind="cached"}` 占比 | prompt 前缀是否被改（顺序变化） | 回滚 prompt 变更 |
| 工单卡住 | Temporal UI / `node` 长时间不变 | workflow history 是否在等信号 | 检查是否漏发 `human_review` / `path_decision` |
| 回写失败 | `audit_log` result=error | 下游系统可用性 | 触发重试 / 人工补偿 |

---

## 2. 三个最常见的处置流程

### 2.1 服务起不来

```bash
docker compose ps                     # 容器状态
docker compose logs --tail=100 worker # 看失败原因
curl localhost:8080/healthz           # 503 表示 DB 不可用
```

常见原因：`TEMPORAL_HOST` 填错（容器里应是 `temporal:7233`）→ 看日志 `temporal dial failed`。

### 2.2 工单卡在某个节点

1. Temporal UI 找到该 workflow（ID `wo:<case_no>`）
2. 看 history 最后一个事件：
   - 停在 `SystemEvent` 等信号 → 检查是否漏发 `human_review` / `path_decision` / `step_advance`
   - 停在 `ActivityTaskTimedOut` → 看 worker 日志里该 Activity 的错误
3. 手工补发信号：

```bash
curl -X POST localhost:8080/workorders/$CASE/signals/human_review \
  -H "Authorization: Bearer $TOKEN" -d '{"approved":true,"reviewer":"oncall"}'
```

### 2.3 发布 / 回滚

```bash
# 发布：新镜像
docker compose build && docker compose up -d

# 回滚：钉回上一个 tag
docker compose pull   # 或 docker tag old new
docker compose up -d
```

> **注意**：Temporal 工作流代码变更必须用 `workflow.GetVersion` 保护，
> 否则在途工单重放时会走新分支，可能非确定性失败。数据库 schema 变更走
> `internal/store/schema.go` 的版本化迁移（幂等，只增不改）。

---

## 2.4 数据库迁移（发布前）

```bash
# 本地 / CI：迁移幂等，可重复执行；输出当前 schema 版本
go run ./cmd/migrate

# k8s：Job xtool-migrate 先跑完，再滚动更新 api/worker
kubectl apply -f deploy/k8s.yaml
kubectl wait --for=condition=complete job/xtool-migrate --timeout=120s
kubectl rollout status deployment/xtool-api
```

## 3. 数据备份与恢复

```bash
# SQLite（本地/测试）
go run ./cmd/... # 或调用 store.Backup(dest)：VACUUM INTO 一致性快照

# PostgreSQL（生产）
pg_dump -Fc -h <host> -U temporal xtool > xtool-$(date +%F).dump
pg_restore -d xtool xtool-2026-12-15.dump
```

**演练要求**：每季度做一次恢复演练，验证备份可用、RTO 可接受。

---

## 4. 常规巡检（每天 5 分钟）

```bash
curl -s localhost:8080/healthz          # 必须 200 且 db=ok
curl -s localhost:8080/metrics | grep -E "http_requests_total|diagnosis_total|llm_tokens_total|llm_budget_exceeded"
docker compose ps                        # 4 个容器都 healthy
```

看三个数：**5xx 占比**、**degraded 占比**、**缓存命中率**。

---

## 5. 变更纪律

| 变更 | 怎么做 | 回滚 |
|---|---|---|
| 规则（skills/*.yaml） | 改 YAML → `go test ./internal/skill/` → 发布 | 回退文件 |
| Prompt（schema / 诊断 prompt） | 改 → `go run ./cmd/probe -prompt` 人工核对 → `go run ./cmd/eval` | 回退代码 |
| 工具/权限（RBAC） | `API_TOKENS` 变更，重启生效 | 改回环境变量 |
| 数据库 | 新增迁移 vN，只增不改老迁移 | 回滚镜像（迁移幂等，不删表） |

**任何变更前**：`go test ./...` + `go vet ./...` 必须绿。
