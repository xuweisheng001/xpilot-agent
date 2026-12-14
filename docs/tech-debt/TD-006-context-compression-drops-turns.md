# TD-006 上下文压缩把正在用的轮次压掉了

| 项 | 内容 |
|---|---|
| 发现时间 | 2026-12-14 |
| 发现方式 | 接入压缩后，原有的工具循环测试立刻变红 |
| 严重级别 | P0（模型行为退化，且极难归因） |
| 状态 | 已关闭 |

## 1. 现象

接入上下文压缩后，所有诊断都变成 `iteration_limit`：

```
--- FAIL: TestRunnerToolLoop
    不应降级: iteration_limit
```

模型反复调用同一个工具，直到迭代上限。

## 2. 影响

这是**最危险的一类故障**：系统不报错、不降级，只是"变笨了"。
线上表现会是"模型怎么最近老是重复调用工具"，而错误率、延迟指标都正常。

## 3. 根因

两个独立 bug，症状完全相同。

### Bug A：预算充足时反而丢掉全部轮次

```go
cut := len(turns)
for i := len(turns) - 1; i >= 0; i-- {
    ...
    cut = i          // 全部装得下时 cut 会一路减到 0
}
if cut > 0 {
    keep = turns[cut:]   // cut == 0 表示"全装得下"，却被当成"全不要"
}
```

`cut == 0` 的语义是"从第 0 轮开始全部保留"，但代码把它当成了"没有可保留的轮次"。

### Bug B：折叠范围包含最新一轮

第二版写的是"从新到旧装满为止"，最新一轮也可能被折掉。
而最新一轮里有**刚刚拿到的工具结果**——模型看不到它，只能再调一次。

## 4. 定位过程

1. 测试报 `iteration_limit`
2. 加日志看每次装配后的消息数：第一轮 2 条（system+user），第二轮仍然是 2 条
   → 说明追加的工具轮次根本没进去
3. 手算 `cut`：只有 1 轮且能装下时 `cut` 变成 0，命中 Bug A
4. 修完 A 再跑，压缩场景仍失败 → 发现 Bug B

## 5. 修复

**A：无条件保留 `turns[cut:]`**，并把这个语义写进注释：

```go
// cut 为 0 表示"全部装得下"，此时保留全部。
// 写成 if cut > 0 会在预算充足时反而丢掉所有轮次。
keep := turns[cut:]
```

**B：最新一轮永不折叠**，即使超预算也保留，并记录超支：

```go
isLatest := i == len(turns)-1
if !isLatest && cost > remain { cut = i + 1; break }
if !isLatest { remain -= cost } else if cost > remain {
    overshoot = cost - remain   // 记录超支，不静默丢弃
}
```

**额外加一条硬约束**：固定块（system + 快照 + 技能）超过预算 90% 时直接报错，
而不是悄悄丢掉——丢掉的可能是设备型号或保修状态。

## 6. 验证

`internal/context/context_test.go` 8 条，每条对应一种"压缩不能破坏正确性"的场景：

| 测试 | 守什么 |
|---|---|
| `TestNoCompressionWhenBudgetIsEnough` | Bug A 的回归 |
| `TestCompressOldTurnsKeepLatest` | Bug B 的回归 |
| `TestPinnedAlwaysKept` | 硬事实不丢 |
| `TestLatestTurnOvershootIsKept` | 超预算也保留最新轮 |
| `TestCompressedMessagesStayWellFormed` | tool_calls 与 tool 消息成对，否则请求 400 |
| `TestPinnedOverBudgetFails` | 固定块超预算要报错 |
| `TestSummaryCarriesRefs` | 摘要里必须有回取指针 |

另外 `cmd/ctxdemo` 用 8 轮合成会话把边界摆出来：

```
预算    保留轮次  折叠轮次  实际token  超支
20000   8        0        685       0
600     7        1        672       0
120     1        7        270       19
```

## 7. 遗留与后续

- 摘要目前是"规则生成"（列出调用过什么工具），没有用模型做摘要。
  模型摘要更自然但更贵，且会引入不确定性，暂不做
- 压缩粒度是"整轮"，如果某一轮的工具结果特别大（比如完整设备日志），
  目前只能整轮折叠，不能只截断结果内容。真实系统需要"轮内压缩"

## 8. 教训

**压缩最容易犯的错，是把"正在用的上下文"压没了。**
判断标准很简单：压缩后模型是否还拥有"继续推理所需的直接依据"。
最新一轮工具结果就是这样的依据。

更普适的一条：**这类 bug 不报错，只让系统变笨**。所以必须有测试盯住行为，
而不是盯住"有没有抛异常"。`TestRunnerToolLoop` 原本是一条很普通的冒烟测试，
却成了发现这个 P0 的唯一手段。
