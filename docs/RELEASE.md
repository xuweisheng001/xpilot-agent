# 部署与发布

## 1. 两种方式

### A. docker compose（推荐）

```bash
cp .env.example .env        # 可选：填 LLM_* 与 API_TOKEN
docker compose up --build   # Temporal + Postgres + worker + api

curl localhost:8080/healthz
```

起完会有：

| 服务 | 端口 | 说明 |
|---|---|---|
| api | 8080 | HTTP 接口，`/healthz` 免鉴权 |
| worker | — | Temporal worker |
| temporal | 7233 | 可本地直连调试（`TEMPORAL_HOST=127.0.0.1:7233`） |
| jaeger | 16686（UI）/ 4317（OTLP） | 打开 http://localhost:16686 看 trace：service 选 xtool-api / xtool-worker |
| postgres | — | 只给 Temporal 用（业务数据仍在 SQLite） |

不配 `LLM_*` 会自动走离线桩，整条链路仍可跑通。

### B. 直接跑二进制

```bash
go build -o bin/worker ./cmd/worker
go build -o bin/api    ./cmd/api

DB_PATH=/var/lib/xtool/xtool.db TEMPORAL_HOST=127.0.0.1:7233 ./bin/worker &
API_TOKEN=xxx ./bin/api &
```

二进制是静态的（`CGO_ENABLED=0`，SQLite 用纯 Go 实现），可以直接放进
`alpine` 或者 scratch 变体镜像。

---

## 2. 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `DB_DRIVER` | `sqlite` | `sqlite` 或 `postgres` |
| `DB_PATH` | `xtool.db` | SQLite 文件路径（`DB_DRIVER=sqlite` 时） |
| `DB_DSN` | 空 | PostgreSQL 连接串，如 `postgres://u:p@host:5432/xtool?sslmode=disable`（`DB_DRIVER=postgres` 时） |
| `TEMPORAL_HOST` | `127.0.0.1:7233` | Temporal 地址 |
| `API_ADDR` | `:8080` | API 监听地址 |
| `API_TOKEN` | 空（**不鉴权**） | 单个 token，视为 admin（兼容旧配置） |
| `API_TOKENS` | 空 | RBAC + 行级权限：`token:role[:subject[:scopes[:expiry]]]`，逗号分隔。例：`a:viewer, b:operator:alice:SN-M1-0001\|SN-P2-0002:2099-01-01T00:00:00Z`；expiry 支持 RFC3339/Unix 秒 |
| `RATE_LIMIT_RPS` | 0（关闭） | 每秒令牌数；多副本请配 `REDIS_ADDR` |
| `RATE_LIMIT_BURST` | rps×2 | 令牌桶容量 |
| `REDIS_ADDR` | 空 | 设置后限流走 Redis（多副本共享计数）；未设置用内存版 |
| `MAX_INFLIGHT` | 0（关闭） | 并发舱壁；实测拐点 50（见 CAPACITY.md §6） |
| `REQUEST_TIMEOUT_S` | 30 | 请求超时；deadline 会传给下游 |
| `ACCESS_LOG_SAMPLE_RATE` | 1.0 | 访问日志抽样率（0~1）；指标始终全量 |
| `VAULT_ADDR` | 空 | HashiCorp Vault 地址；非空时密钥优先从 Vault KV 读（`VAULT_TOKEN`、`VAULT_SECRET_PATH` 缺省 `secret/data/xtool`），读不到回退环境变量 |
| `AUDIT_RETENTION_DAYS` | `180` | 审计保留天数；`POST /admin/audit/archive` 归档更早的记录到 JSONL 并从热表搬走 |
| `AUDIT_ARCHIVE_DIR` | `audit-archive` | 审计归档文件目录 |
| `DATA_ENCRYPTION_KEY` | 空（明文） | case_memory 字段级加密（hex/base64 32 字节）；未配备打 WARN |
| `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error`；访问日志按状态码分级（5xx=error, 4xx=warn） |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | 空 | 设置后 OTel span 走 OTLP gRPC 导出（host:port） |
| `OTEL_TRACE_STDOUT` | 空 | `1` 把 span 打到 stdout（本地调试） |
| `TEMPORAL_BREAKER_FAILURES` | 0（关闭） | Temporal 连续失败 N 次后熔断 → 503 |
| `TEMPORAL_BREAKER_COOLDOWN_S` | 30 | Temporal 熔断冷却期 |
| `LLM_BREAKER_FAILURES` | 0（关闭） | 模型连续失败 N 次后熔断 |
| `LLM_BREAKER_COOLDOWN_S` | 30 | 模型熔断冷却期 |
| `LLM_FALLBACK_MODEL` | 空 | 主模型失败时降级到的模型 |
| `LLM_BASE_URL` | 空 | OpenAI 兼容端点；空则走离线桩 |
| `LLM_MODEL` | 空 | 模型名 |
| `LLM_API_KEY` | 空 | |
| `LLM_MOCK` | 空 | `1` 强制离线桩 |
| `PROMPT_CACHE` | 自动 | `on`/`off` 覆盖显式缓存开关（DashScope 默认 on） |
| `CTX_BUDGET` | `8000` | 单次请求上下文预算（token） |
| `WORKORDER_TOKEN_BUDGET` | `60000` | 单工单模型预算 |
| `RECALL` | 关 | `on` 开启情景记忆召回（A/B 结论见 README §15） |
| `EMBED_BASE_URL` / `EMBED_MODEL` / `EMBED_API_KEY` | 回退到 `LLM_*` | 向量化配置 |

---

### 2.1 Token 管理（admin）

```bash
# 签发（明文只返回一次）
curl -X POST localhost:8080/admin/tokens -H "Authorization: Bearer $ADMIN" \
  -d '{"role":"operator","subject":"alice","scopes":["SN-M1-0001"],"expires_in_days":30}'
# 列表 / 吊销（吊销后下次请求立刻 401）
curl localhost:8080/admin/tokens -H "Authorization: Bearer $ADMIN"
curl -X POST localhost:8080/admin/tokens/1/revoke -H "Authorization: Bearer $ADMIN"
```

提交前本地自检：`make check`（gofmt + vet + test + govulncheck，与 CI 一致）。

## 3. 发布前检查清单

**必须通过**

- [ ] `go vet ./...` 无输出
- [ ] `go test -race ./...` 全绿（72 个用例，全离线，不需要 secret）
- [ ] `gofmt -l .` 为空
- [ ] `go run ./cmd/simulate` 三个场景都能走到 `done`
- [ ] `curl -s localhost:8080/healthz` 返回 `{"status":"ok"}`

**配置确认**

- [ ] `API_TOKEN` 已设置（否则日志会打 WARN，接口裸奔）
- [ ] `LLM_*` 已设置，或明确知道要走离线桩
- [ ] `DB_PATH` 指向持久化卷（容器里默认 `/data/xtool.db`）

**可选验证（需要真实模型）**

- [ ] `go run ./cmd/eval` 通过
- [ ] `go run ./cmd/route` 分流正常

---

## 4. 回滚

| 层 | 做法 |
|---|---|
| 镜像 | compose 把 `image:tag` 钉回上个版本，`docker compose up -d` |
| 数据 | SQLite 单文件，备份即拷贝 `xtool.db`（注意先停 worker） |
| 流程 | Temporal 进程重启后从历史恢复；在用工作流不受影响 |

**注意**：Temporal 的 workflow 代码变更要用 `workflow.GetVersion` 保护，
不能直接改分支逻辑——否则在途工单重放会走新代码，可能非确定性失败。

---

## 5. 已知限制（上线前必须知道）

| 限制 | 影响 | 缓解 |
|---|---|---|
| **SQLite 单文件** | 只能单副本；多写会锁（TD-010 修过） | 已支持 PostgreSQL：`DB_DRIVER=postgres DB_DSN=...`，可多副本。SQLite 仅用于本地/测试 |
| **无请求限流** | 单点可被打满 | 只在可信网络暴露，或前置网关限流 |
| **`temporal server start-dev` 是开发模式** | 内存持久化，重启丢数据 | 生产用 Temporal Cloud 或自建集群（compose 里用的是 auto-setup + Postgres） |
| **无 schema 版本管理** | 建表是 `CREATE TABLE IF NOT EXISTS`，加列需手工 | 小版本够用；要演进就引入迁移工具 |
| **无 OTel** | 只有 slog 结构化日志 + trace_id | 计划内（见 README 第 7 节"已知省略"） |

---

## 6. 验证记录（本机实测，2026-12-15）

| 项 | 结果 |
|---|---|
| `docker build -t xtool-agent-mvp:dev .` | ✅ 多阶段构建成功（golang:1.26-alpine → alpine:3.20） |
| `docker compose up -d` | ✅ 四个容器起来，api / postgres `healthy` |
| `GET /healthz` | ✅ `{"db":"ok","status":"ok"}` |
| 无 token 调 `/workorders` | ✅ 401 |
| 带 token 建单 → 查询 → 发 3 个信号 | ✅ 最终 `node=done / path=repair / warranty / total=0` |

> 注：compose 里 LLM 未配置时自动走离线桩。要接真模型，在 `.env` 填 `LLM_*` 再 `docker compose up -d`。
