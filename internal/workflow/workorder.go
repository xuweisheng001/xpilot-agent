package workflow

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/model"
)

// WorkOrder 是 8 节点状态机。
//
// 关键点（也是评审时最容易被问的三处）：
//  1. 信号通道在接任何挂起逻辑之前就注册好——之后到达的信号才会被缓冲。
//  2. Await 的条件必须由信号接收方置位，否则条件永远为假、工作流静默挂死。
//  3. 超时必须升级（Escalate），不能默认放行，否则置信度闸门等于被废掉。
func WorkOrder(ctx workflow.Context, input model.Input) (model.Result, error) {
	in := input.WithDefaults()
	st := newState(in)
	logger := workflow.GetLogger(ctx)

	// ---- 信号通道：先注册，再干活 ----
	reviewCh := workflow.GetSignalChannel(ctx, SignalHumanReview)
	pathCh := workflow.GetSignalChannel(ctx, SignalPathDecision)
	advanceCh := workflow.GetSignalChannel(ctx, SignalStepAdvance)

	workflow.Go(ctx, func(g workflow.Context) {
		for {
			var v model.ReviewDecision
			reviewCh.Receive(g, &v)
			st.HumanReviewed = true
			st.Review = v
			st.record("human_review_received")
		}
	})
	workflow.Go(ctx, func(g workflow.Context) {
		for {
			var v model.PathDecision
			pathCh.Receive(g, &v)
			st.PathDecided = true
			st.PathDecision = v
			st.record("path_decision_received")
		}
	})

	if err := workflow.SetQueryHandler(ctx, QueryState, func() (model.Result, error) {
		return st.Result(), nil
	}); err != nil {
		return model.Result{}, err
	}

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3,
			// 权限拒绝与参数错误重试不会变好，只会放大副作用
			NonRetryableErrorTypes: []string{"DeniedError", "InvalidInput"},
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	// ---- 1 受理 ----
	var intake model.IntakeResult
	if err := workflow.ExecuteActivity(ctx, activity.Intake, in).Get(ctx, &intake); err != nil {
		logger.Warn("intake degraded, falling back", "err", err)
		intake = model.IntakeResult{SN: in.SN, Locale: in.Locale, NeedDiagnosis: true, Degraded: true}
	}
	st.applyIntake(intake)

	// ---- 2 远程诊断（含置信度闸门） ----
	if intake.NeedDiagnosis {
		// 诊断要跑 3 次采样 + 多轮工具调用，给它单独的超时预算
		diagCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 90 * time.Second,
			RetryPolicy: &temporal.RetryPolicy{
				MaximumAttempts:        2,
				NonRetryableErrorTypes: []string{"DeniedError", "InvalidInput"},
			},
		})
		var diag model.DiagnosisResult
		err := workflow.ExecuteActivity(diagCtx, activity.Diagnose, st.Snapshot()).Get(ctx, &diag)
		diag.CaseNo = st.CaseNo

		needReview := err != nil || diag.Degraded || diag.Confidence < in.ConfidenceThreshold

		// 先落状态再等人审：人工复核的对象是这个诊断结论本身，
		// 如果等复核完才落库，审批人在界面上什么也看不到（这是真实踩到的 bug）。
		st.applyDiagnosis(diag)
		st.record("diagnosis_done")

		if needReview {
			st.record("diagnosis_needs_review")
			// 注意：标记必须在任何"会让出执行权"的调用（这里是 CreateApprovalTask
			// 这个 Activity）之前设置。否则外部 Query 会看到"诊断已完成但还没在等人审"
			// 的中间态，演示脚本据此判断就会漏发复核信号、把工单卡死。
			st.AwaitingReview = true

			reason := "诊断置信度低于阈值"
			if err != nil {
				reason = "诊断 Activity 失败: " + err.Error()
			} else if diag.Degraded {
				reason = "诊断降级"
			}
			// 青级操作：创建审批单，异步审计
			_ = workflow.ExecuteActivity(ctx, activity.CreateApprovalTask, activity.ApprovalTask{
				CaseNo:    st.CaseNo,
				Action:    "diagnosis_review",
				Risk:      model.RiskTeal,
				Rationale: reason,
			}).Get(ctx, nil)

			// 置信度闸门：卡在诊断出口，而不是等到路径决策
			ok, aerr := workflow.AwaitWithTimeout(ctx, in.ReviewTTL, func() bool {
				return st.HumanReviewed
			})
			st.AwaitingReview = false
			if aerr != nil {
				return st.escalate("diagnosis_review_cancelled"), nil
			}
			if !ok {
				// 超时必须升级，不能默认放行——否则置信度闸门等于被废掉
				return st.escalate("diagnosis_review_timeout"), nil
			}
		}
		if st.Review.FaultCodeOverride != "" {
			st.Diagnosis.FaultCode = st.Review.FaultCodeOverride
			st.record("fault_code_overridden")
		}
	}

	// ---- 3 备件预检 ----
	var pre model.PrecheckResult
	if err := workflow.ExecuteActivity(ctx, activity.Precheck, st.Snapshot()).Get(ctx, &pre); err != nil {
		logger.Warn("precheck degraded", "err", err)
		pre = model.PrecheckResult{Unknown: true}
	}
	st.applyPrecheck(pre)

	// ---- 3.5 备件锁定看门狗（补偿机制） ----
	if len(st.Locked) > 0 {
		st.record("allocation_watchdog_started")
		waitAllocation(ctx, st, advanceCh, in.LockTTL)
	}

	// ---- 4 路径决策（人工，可挂起） ----
	st.AwaitingPath = true
	pathOK, aerr := workflow.AwaitWithTimeout(ctx, in.PathTTL, func() bool {
		return st.PathDecided
	})
	st.AwaitingPath = false
	if aerr != nil {
		return st.escalate("path_decision_cancelled"), nil
	}
	if !pathOK {
		return st.escalate("path_decision_timeout"), nil
	}
	st.Path = st.PathDecision.Path
	st.record("path_decided:" + string(st.Path))

	// ---- 5/6 预约与维修：MVP 只做状态推进，等待外部完成信号 ----
	st.Node = model.NodeAppointment
	st.record("appointment_placeholder")
	st.Node = model.NodeRepair
	st.record("repair_placeholder")

	// ---- 7 质检回访 ----
	st.Node = model.NodeQA
	st.record("qa_placeholder")

	// ---- 8 保修判定 + 结算归档 ----
	var warranty model.WarrantyDecision
	if err := workflow.ExecuteActivity(ctx, activity.Warranty, st.Snapshot()).Get(ctx, &warranty); err != nil {
		logger.Warn("warranty failed", "err", err)
		warranty = model.WarrantyDecision{CoveredBy: "manual_review", NeedManualReview: true}
	}
	st.Warranty = &warranty

	var quote model.Quote
	if err := workflow.ExecuteActivity(ctx, activity.Quote, st.Snapshot(), warranty).Get(ctx, &quote); err != nil {
		logger.Warn("quote failed", "err", err)
	}
	st.Quote = &quote

	if err := workflow.ExecuteActivity(ctx, activity.Settle, st.Snapshot(), quote).Get(ctx, nil); err != nil {
		logger.Warn("settle failed", "err", err)
	}

	st.Node = model.NodeDone
	st.record("settled")

	return st.Result(), nil
}

// waitAllocation 用 Selector 竞争"推进信号"与"锁定超时"，先到者结束等待。
//
// 不用 goroutine + Sleep 的写法：cancel 必须在主 goroutine 可见的作用域，
// 否则外面拿不到句柄，"推进时取消"根本无法实现。
func waitAllocation(ctx workflow.Context, st *State, advanceCh workflow.ReceiveChannel, ttl time.Duration) {
	timerCtx, cancelTimer := workflow.WithCancel(ctx)
	defer cancelTimer()

	sel := workflow.NewSelector(ctx)

	sel.AddFuture(workflow.NewTimer(timerCtx, ttl), func(f workflow.Future) {
		if err := f.Get(ctx, nil); err == nil {
			_ = workflow.ExecuteActivity(ctx, activity.ReleaseAllocation, st.CaseNo, st.Locked).Get(ctx, nil)
			st.LockReleased = true
			st.record("allocation_released_by_watchdog")
		}
	})

	sel.AddReceive(advanceCh, func(c workflow.ReceiveChannel, _ bool) {
		var v model.StepAdvance
		c.Receive(ctx, &v)
		cancelTimer()
		st.record("step_advance:" + v.Step)
	})

	sel.Select(ctx)
}
