# TD-002 诊断结论在人工复核之后才落库

| 项 | 内容 |
|---|---|
| 发现时间 | 2026-12-13 |
| 发现方式 | 真机跑 `cmd/demo` 时空指针崩溃 |
| 严重级别 | P1（功能不可用 + 演示直接崩溃） |
| 状态 | 已关闭 |

## 1. 现象

低置信度工单进入人工复核后，通过 Query 读到的 `Diagnosis` 是 `null`：

```
node= diagnosis  awaitingReview= true  fault= (空)  conf= 0.000
```

演示脚本读 `res.Diagnosis.Parts` 直接 panic：

```
panic: runtime error: invalid memory address or nil pointer dereference
```

## 2. 影响

- **审批人打开工单看到的是空白**，无从判断该不该批——复核流程实际上无法使用
- 外部查询（前端、演示脚本、监控）拿到的是不一致的中间态
- 演示/验收直接失败

## 3. 根因

第一版的顺序是：

```go
err := workflow.ExecuteActivity(ctx, activity.Diagnose, ...).Get(ctx, &diag)
if needReview {
    st.AwaitingReview = true
    // 创建审批单、等待信号……
}
st.applyDiagnosis(diag)   // ← 在复核之后才写进状态
```

复核期间状态里没有诊断结论。而人工复核的对象**恰恰就是这个结论**。

还有一个更隐蔽的时序问题：`AwaitingReview` 标记最初写在
`CreateApprovalTask` 这个 Activity **之后**。Activity 调用会让出执行权，
外部 Query 完全可能落在这个窗口里，看到"诊断已完成但还没在等人审"的中间态——
演示脚本据此判断，就会漏发复核信号，把工单卡死。

## 4. 定位过程

1. demo 报空指针 → 定位到 `printResult` 读 `res.Diagnosis.Parts`
2. Query 返回的 JSON 里 `Diagnosis` 为 null → 说明状态里确实没有
3. 回看工作流：`applyDiagnosis` 在 `Await` 之后
4. 修完顺序后，demo 仍偶发"等不到复核信号"——对照 Temporal history 发现
   Query 在 `CreateApprovalTask` 期间被处理，此时 `AwaitingReview` 还是 false

## 5. 修复

两处调整，顺序问题比第一处更关键：

```go
// 1) 先落状态再等人审：审批的对象就是这条已记录的结论
st.applyDiagnosis(diag)
st.record("diagnosis_done")

if needReview {
    st.record("diagnosis_needs_review")
    // 2) 标记必须在任何会让出执行权的调用之前设置
    st.AwaitingReview = true

    _ = workflow.ExecuteActivity(ctx, activity.CreateApprovalTask, ...).Get(ctx, nil)

    ok, aerr := workflow.AwaitWithTimeout(ctx, in.ReviewTTL, func() bool { return st.HumanReviewed })
    st.AwaitingReview = false
    ...
}
```

## 6. 验证

| 验证项 | 方式 | 结果 |
|---|---|---|
| 复核时能读到诊断结论 | `cmd/demo` 真实 Temporal | `node=precheck awaitingReview=True fault=LASER_NO_OUTPUT conf=0.75` |
| HTTP 链路一致 | `curl /workorders/{no}` | 同上 |
| 低置信度仍触发复核 | `TestWorkflow_LowConfidenceWaitsForHumanReview` | 通过 |

## 7. 遗留与后续

- `AwaitingReview` / `AwaitingPath` 这类"过程标记"目前手工维护，容易漏。
  更稳的做法是把它们变成由 `Node` 派生的状态，而不是并行维护的布尔量。
  现在只有两处，先不动。

## 8. 教训

**状态的写入顺序 = 外部世界的可见顺序**。凡是"外部要对某个对象做决策"的场景，
对象必须先落库再进入等待，否则决策者面对的是空白。

第二条教训更通用：**在工作流里，任何赋值都要考虑"它和让出执行权之间的距离"**。
Activity、Timer、Signal 接收都会让出执行权，Query 可以在这些点上被处理。
