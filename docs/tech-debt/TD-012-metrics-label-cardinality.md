# TD-012 指标 label 出现原始路径，基数会爆炸

| 项 | 内容 |
|---|---|
| 发现时间 | 2026-12-15 |
| 发现方式 | docker compose 起全栈后 `curl /metrics` 实测 |
| 严重级别 | P1（指标基数爆炸会把 Prometheus 拖垮） |
| 状态 | 已关闭 |

## 1. 现象

`http_requests_total` 的 `path` label 是原始路径而不是路由模板：

```
http_requests_total{method="GET",path="/workorders/CASE-20261215-081810.013",status="200"} 2
```

每条工单的 case_no 都不同 → 每个 case_no 生成一条时间序列 → 基数 = 工单数。
跑一天就是几万条序列。

## 2. 影响

- Prometheus 内存/存储随工单数线性增长；查询变慢甚至 OOM
- 这正是我在写 `Instrument` 时专门在测试里防住的问题（`TestInstrumentRecordsRequestIDAndMetrics`
  断言"指标里不应出现原始路径"），但测试是绿的、线上却漏了

## 3. 根因

`r.Pattern` 由 `http.ServeMux` 在分发前设置。但中间件链是：

```
Instrument → Timeout → RateLimit → withAuth → mux
```

`withAuth` 里用了 `r.WithContext(...)`（为了传 actor），**`WithContext` 返回的是请求的浅拷贝**。
ServeMux 把 Pattern 写在这个拷贝上，最外层的 Instrument 读到的原始 `r.Pattern` 仍然是空字符串
→ 回退到了 `r.URL.Path`（原始路径）。

测试之所以绿：单测里 `Instrument(m, log, mux)` 直接把 mux 作为下一个 handler，
没有 WithContext 那一层拷贝，`r.Pattern` 能正常读到。

## 4. 定位过程

compose 起来后 `curl localhost:8080/metrics` 一眼看到原始 case_no。

## 5. 修复

两层：

1. `Instrument` 里 `r.Pattern` 为空时，回退到 `normalizePath(r.URL.Path)`——
   把"含数字且长度≥6"的路径段替换成 `{id}`（`/workorders/CASE-...` → `/workorders/{id}`）。
2. 保留 `r.Pattern` 优先：将来若把 Instrument 挪到 mux 内侧（能拿到 Pattern），行为更准。

补了 `TestNormalizePath` 覆盖 4 种路径形态；并在 compose 里重新构建、实测 label 变成
`path="GET /workorders/{id}"`。

## 6. 验证

| 项 | 结果 |
|---|---|
| 单测 | `go test ./internal/httpmw/` 全绿 |
| compose 实测 | `http_requests_total{method="GET",path="GET /workorders/{id}",...}` |

## 7. 遗留与后续

- `normalizePath` 是启发式（含数字 + 长度），对非数字 ID（如自增 slug）会失效；
  更稳的做法是把 Instrument 放到 mux 内侧，或在路由注册处显式给出 pattern 作为 label。
- 建议给指标加一条告警：`count by (path)(http_requests_total) > 50` → 说明 label 失控。

## 8. 教训

**测试通过 ≠ 生产正确——差在中间件顺序和请求拷贝语义上。**
这个 bug 只有把整条链路（compose + 真实 HTTP）跑一遍才会暴露。

另外这条也说明：指标 label 的基数问题应该在**指标注册时就约束**（白名单/模板），
而不是指望每个中间件都记得用 r.Pattern。
