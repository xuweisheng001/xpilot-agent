# TD-001 人工复核信号发给了外部工作流，工单静默挂死

| 项 | 内容 |
|---|---|
| 发现时间 | 2026-12-13 |
| 发现方式 | 编写实现时自查设计文档中的示例代码 |
| 严重级别 | P0（工单永远卡住，且日志无异常） |
| 状态 | 已关闭 |

## 1. 现象

按设计文档写出第一版工作流后，低置信度的工单进入"等待人工复核"分支，
然后**永远不出来**。Temporal UI 里工作流状态一直是 Running，日志没有任何错误，
没有重试、没有超时告警，看起来像"什么都没发生"。

## 2. 影响

- 所有低于置信度阈值（0.85）的工单全部积压，且不会自动升级
- 因为是静默挂起，监控（错误率、重试次数）完全发现不了
- 线上表现是"客服说工单不动了"，而工程侧查日志查不到任何东西

## 3. 根因

设计文档里的示例代码是：

```go
workflow.SignalExternalWorkflow(ctx, ..., "humanReview", diag).Get(ctx, nil)
if err := workflow.Await(ctx, func() bool { return wo.HumanReviewed }); err != nil {
    return wo.Result(), err
}
```

两个错误叠在一起：

1. **信号发给了"外部工作流"**，但这里就是当前工作流自己。信号被投递到一个不存在或无关的
   workflow id，当前工作流的信号通道永远收不到。
2. **`Await` 的条件 `wo.HumanReviewed` 永远无人置位**——本应有一个信号接收方把它设为 true，
   但接收方根本不存在。

`workflow.Await` 的语义是"阻塞直到条件为真"。条件恒假 = 永久阻塞。它不会超时，
不会报错，这正是它危险的地方。

## 4. 定位过程

1. `temporal workflow list` 看到工单停在 running
2. 看 workflow history：`WorkflowTaskScheduled` 之后没有任何新事件，也没有 `TimerStarted`
3. 对照信号名：history 里完全没有 `WorkflowExecutionSignaled` 事件
4. 回看代码，发现信号投递目标是外部工作流，且当前工作流没有任何接收方

**关键观察**：如果是"信号发了但没被处理"，history 里会有 signal 事件；
完全没有 signal 事件，说明信号根本没到本工作流。

## 5. 修复

`internal/workflow/workorder.go`——先注册通道与接收方，再接任何挂起逻辑：

```go
reviewCh := workflow.GetSignalChannel(ctx, SignalHumanReview)

workflow.Go(ctx, func(g workflow.Context) {
    for {
        var v model.ReviewDecision
        reviewCh.Receive(g, &v)
        st.HumanReviewed = true
        st.Review = v
        st.record("human_review_received")
    }
})
```

并且把 `Await` 改成带超时的版本，超时走升级而不是继续等待：

```go
ok, aerr := workflow.AwaitWithTimeout(ctx, in.ReviewTTL, func() bool { return st.HumanReviewed })
if aerr != nil { return st.escalate("diagnosis_review_cancelled"), nil }
if !ok        { return st.escalate("diagnosis_review_timeout"), nil }
```

三个约束写进了代码注释：

1. 信号通道必须在任何"会让出执行权"的调用之前注册，否则早期到达的信号会丢
2. `Await` 的条件必须由接收方置位
3. 超时必须升级，不能默认放行

## 6. 验证

| 验证项 | 方式 | 结果 |
|---|---|---|
| 挂起后能被信号唤醒 | `TestWorkflow_LowConfidenceWaitsForHumanReview` | 通过 |
| 超时必须升级而不是放行 | `TestWorkflow_ReviewTimeoutEscalates` | 升级为 `diagnosis_review_timeout` |
| 真机链路 | `cmd/demo` + 真实 Temporal | 建单 → 挂起 → 复核 → 完成 |

## 7. 遗留与后续

- 接收方 goroutine 是 `for` 循环，工作流结束才退出；如果将来同一信号有多种语义，
  需要改成带类型的多路复用
- 未实现"重复信号去重"：人工如果点了两次确认，目前第二次会被静默忽略（可接受，
  但如果将来信号带副作用就需要幂等处理）

## 8. 教训

**`Await` 的静默阻塞是这类系统里最难查的故障**：它不报错、不告警、不留痕。
凡是"等待某个外部事件"的地方，都应该：

1. 有明确的超时
2. 超时的行为是**升级**而不是**放行**
3. 在类型层面把信号名集中成常量（字符串契约写错不会编译报错）

这也是为什么本项目所有信号名都收在 `internal/workflow/signals.go`。
