# 容量与压测

> 环境：本机（Apple Silicon）+ `temporal server start-dev` + SQLite + 离线桩模型（mock）。
> **这是"单机基线"，不是生产容量承诺**——真实模型延迟是数量级差异，见 §3。

## 1. 怎么复现

```bash
# 终端 1
temporal server start-dev

# 终端 2
DB_PATH=/tmp/load.db LLM_MOCK=1 go run ./cmd/worker

# 终端 3
DB_PATH=/tmp/load.db LLM_MOCK=1 API_TOKEN=tok RATE_LIMIT_RPS=1000 go run ./cmd/api

# 终端 4
go run ./cmd/load -url http://localhost:8080 -token tok -n 100 -c 20
go run ./cmd/load -url http://localhost:8080 -method GET -path /healthz -body '' -n 500 -c 50
```

## 2. 实测结果【实测】

| 场景 | 请求 / 并发 | 耗时 | QPS | p50 | p95 | p99 |
|---|---|---|---|---|---|---|
| `POST /workorders`（Temporal 启动，异步） | 100 / 20 | 170ms | **588** | 24.6ms | 58.1ms | 79.9ms |
| `GET /healthz`（纯 HTTP + DB ping） | 500 / 50 | 40ms | **12654** | 2.9ms | 10.2ms | 11.0ms |

**读法**：

- 建单接口是"写 Temporal 启动指令后立即返回"——所以 588 QPS 不是端到端处理能力，
  是 API 层吞吐上限的粗测。
- healthz 12.6k QPS 说明 API 进程本身（Go + SQLite ping）不是瓶颈。

## 3. 真正的瓶颈在 worker（诊断）

一次诊断 = **3 次采样 × 2 轮模型调用** = 6 次模型请求（并发 3 路）。

| 模型 | 单次调用 | 一次诊断耗时 | 单 worker 吞吐 |
|---|---|---|---|
| mock（本项目） | ~0ms | ~1ms | 测不出上限 |
| 真实（qwen-plus） | ~3-4s | 3-5s（3 采样并发） | **≈ 0.2 单/秒** |

**估算**：单 worker 能同时跑 1 个诊断（3 采样并发，共享 worker 的 goroutine），
按 4s/单 → 0.25 单/秒 → **约 2.1 万单/天 / worker**。
按设计的目标峰值（5 倍峰值 × 3k 单/天 = 15000 单/天）**单 worker 不够，需要 2-3 个 worker**。

> 这个数是假设推算，不是实测；实测需要真模型 + 多副本压测。
> 但量级判断是可靠的：**瓶颈在模型调用，不在 API，也不在 DB**。

## 4. 扩容路径

| 组件 | 是否无状态 | 怎么扩 |
|---|---|---|
| api | ✅ | 直接加副本（前面挂 LB）；`/healthz` 已做探针 |
| worker | ✅ | 加副本；Temporal 任务队列自动分配，无需协调 |
| PostgreSQL | — | 读写分离；单库在 40 万 token/天级别（~100 张工单/天）绰绰有余 |
| Temporal | — | 用 Cloud 或集群（dev server 内存持久化，不适合生产） |

**单点排查**：

| 单点 | 现状 | 结论 |
|---|---|---|
| SQLite | 已支持 PG（维度 1） | ✅ 可多副本 |
| 单 worker | 无 | 加副本即可 |
| Temporal dev server | 内存存储，重启丢 | ❌ 生产必须换集群/Cloud（在 RELEASE 已知限制里） |
| 模型供应商 | 单 provider | 有熔断 + 降级链（维度 2/5） |

## 5. 还没做的容量工作

- 真模型下的 worker 吞吐实测（需要真实 key 跑长时间）
- 大促 5 倍峰值的限流/排队验证（`RATE_LIMIT_RPS` 已有，未压到阈值）
- 长时间稳定性（连接池/内存泄漏，4h+ 运行）
- Temporal 扫描/定时任务场景的压测（本 MVP 没有定时任务）

---

## 6. 阈值校准（2026-12-15 实测）

逐级加并发找拐点（`POST /workorders`，n=200 每轮）：

| 并发 | QPS | p50 | p95 | p99 |
|---|---|---|---|---|
| 1 | 85 | 3.5ms | 30ms | 235ms |
| 5 | 154 | 7.5ms | 71ms | 762ms |
| 10 | 313 | 17ms | 124ms | 136ms |
| 20 | 366 | 38ms | 147ms | 176ms |
| **50** | **576** | 63ms | **158ms** | 168ms |
| 100 | 228 | 218ms | **832ms** | 864ms |

**拐点在并发 50 附近**：QPS 576、p95 158ms；再往上 QPS 反而掉到 228、p95 飙到 832ms
（Temporal 客户端/连接池饱和）。

**据此定阈值**（单副本）：

| 配置 | 建议值 | 依据 |
|---|---|---|
| `MAX_INFLIGHT` | **50** | 拐点；再高只是排队，不如直接 503 快速失败 |
| `RATE_LIMIT_RPS` | **400** | 拐点 QPS 的 ~70%，留余量给突发 |
| `RATE_LIMIT_BURST` | 800 | 2×RPS |

多副本部署时按副本数线性放大限流阈值（Redis 版是全局计数；内存版是每副本独立计数）。
