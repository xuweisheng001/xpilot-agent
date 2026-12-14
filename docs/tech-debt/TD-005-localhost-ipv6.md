# TD-005 `localhost` 解析到 `::1`，gRPC 握手超时

| 项 | 内容 |
|---|---|
| 发现时间 | 2026-12-14 |
| 发现方式 | 真机跑 `cmd/demo` |
| 严重级别 | P2（仅本地开发，但阻塞全部真机验证） |
| 状态 | 已关闭 |

## 1. 现象

worker 能正常连上 Temporal，但 `cmd/demo` 直接失败：

```
连接 Temporal 失败: failed reaching server: context deadline exceeded
```

同一个客户端库、同一台机器、同一个服务，一个能连一个不能。

## 2. 影响

- 阻塞了全部真机端到端验证（只能退回进程内测试引擎）
- 报错信息完全指向"服务没起来"，容易误判成环境问题，浪费排查时间

## 3. 根因

`client.DefaultHostPort` 是 `localhost:7233`。在同时有 IPv4/IPv6 的机器上，
`localhost` 优先解析到 `::1`，而本地 Temporal dev server 只监听 IPv4。

worker 之所以能连上，是因为它的连接重试里先尝试了 IPv4；
demo 的首连直接超时，看起来就像服务没起来。

## 4. 定位过程

1. `temporal operator namespace describe --address 127.0.0.1:7233` 能通 → 服务是好的
2. 换成 `127.0.0.1` 显式地址，demo 立刻正常
3. 反推：默认值 `localhost` 走了 IPv6

## 5. 修复

三个入口（worker / api / demo）的默认地址统一改为显式 IPv4：

```go
host := "127.0.0.1:7233"
if h := os.Getenv("TEMPORAL_HOST"); h != "" { host = h }
```

## 6. 验证

`cmd/demo` 在真实 Temporal 上完整跑通：

```
启动工单 → 置信度低于阈值进入人工复核 → 备件锁定看门狗 → 路径决策 → 完成
最终节点: done / 保修判定: warranty / 报价: USD 0.00
```

## 7. 遗留与后续

- 生产环境应连 Temporal Cloud 或集群域名，不受此影响
- 如果将来要在 IPv6-only 环境部署，需要反过来显式用 `[::1]`；建议改为
  "按环境变量配置，默认 IPv4"

## 8. 教训

**"连不上"的第一件事是确认解析到了哪个地址**，而不是怀疑服务。
`localhost` 在双栈机器上是一个不确定的指向，本地开发的默认值不应该用它。

另外：这条也说明**真机验证不可替代**。进程内测试引擎不会经过网络栈，
所以这类问题在单测里 100% 不会暴露。
