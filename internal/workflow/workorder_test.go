package workflow_test

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
	"xtool/agent-mvp/internal/workflow"
)

func setup(t *testing.T) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	return setupWith(t, nil, true)
}

// setupWith 允许指定模型实现：mock=true 走离线桩，否则用传入的 Completer。
// 降级测试就是靠它注入一个"永远失败"的模型。
func setupWith(t *testing.T, completer llm.Completer, mock bool) *testsuite.TestWorkflowEnvironment {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	engine, err := rules.New()
	if err != nil {
		t.Fatalf("编译规则: %v", err)
	}
	skills, err := skill.Load()
	if err != nil {
		t.Fatalf("加载技能: %v", err)
	}

	activity.Init(activity.Deps{
		Store:    st,
		Rules:    engine,
		Skills:   skills,
		LLM:      completer,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		MockMode: mock,
	})

	env := newEnv()
	env.RegisterActivity(activity.Intake)
	env.RegisterActivity(activity.Diagnose)
	env.RegisterActivity(activity.Precheck)
	env.RegisterActivity(activity.Warranty)
	env.RegisterActivity(activity.Quote)
	env.RegisterActivity(activity.ReleaseAllocation)
	env.RegisterActivity(activity.CreateApprovalTask)
	env.RegisterActivity(activity.Settle)
	return env
}

func newEnv() *testsuite.TestWorkflowEnvironment {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflow.WorkOrder)
	return env
}

func baseInput() model.Input {
	return model.Input{
		CaseNo:      "CASE-T-001",
		SN:          "SN-M1-0001",
		Description: "laser no output",
		Locale:      "en-US",
		Channel:     "support_center",
	}
}

// 低置信度 -> 挂起 -> 收到人工复核信号 -> 继续跑完。
// 这条用例覆盖了文档 §4.2 里最容易写错的那个信号回路。
func TestWorkflow_LowConfidenceWaitsForHumanReview(t *testing.T) {
	env := setup(t)

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalHumanReview, model.ReviewDecision{
			Approved: true, Reviewer: "supervisor-1",
		})
	}, 10*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalStepAdvance, model.StepAdvance{Step: "precheck"})
	}, 20*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalPathDecision, model.PathDecision{
			Path: model.PathRepair, Reviewer: "supervisor-1",
		})
	}, 30*time.Millisecond)

	env.ExecuteWorkflow(workflow.WorkOrder, baseInput())

	if !env.IsWorkflowCompleted() {
		t.Fatal("工作流未完成（信号回路可能断了）")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("工作流失败: %v", err)
	}

	var res model.Result
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("取结果: %v", err)
	}

	if res.Node != model.NodeDone {
		t.Fatalf("期望完成，实际 %s（原因 %s）", res.Node, res.EscalationReason)
	}
	if res.Diagnosis == nil {
		t.Fatal("缺少诊断结果")
	}
	if res.Diagnosis.Confidence >= 0.85 {
		t.Fatalf("M1 应当低置信度，实际 %.3f", res.Diagnosis.Confidence)
	}
	if res.Diagnosis.NeedsHuman != true {
		t.Fatal("低置信度必须标记 NeedsHuman")
	}
	if !contains(res.History, "human_review_received") {
		t.Errorf("历史里没有人工复核记录: %v", res.History)
	}
	if res.Warranty == nil || !res.Warranty.InWarranty {
		t.Errorf("M1 授权渠道 + 100 天 + main 部件，应判保内: %+v", res.Warranty)
	}
	if res.Quote == nil || res.Quote.Total != 0 {
		t.Errorf("保内备件免费，报价应为 0: %+v", res.Quote)
	}
}

// 不发送任何信号 -> 必须在复核超时后升级，而不是静默通过。
// 这条用例防止"超时默认放行"这种把闸门废掉的实现。
func TestWorkflow_ReviewTimeoutEscalates(t *testing.T) {
	env := setup(t)

	in := baseInput()
	in.ReviewTTL = 5 * time.Second

	env.ExecuteWorkflow(workflow.WorkOrder, in)

	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("工作流失败: %v", err)
	}
	var res model.Result
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("取结果: %v", err)
	}
	if res.Node != model.NodeEscalated {
		t.Fatalf("期望升级，实际 %s", res.Node)
	}
	if res.EscalationReason != "diagnosis_review_timeout" {
		t.Fatalf("期望 diagnosis_review_timeout，实际 %s", res.EscalationReason)
	}
}

// 备件锁定后没有推进 -> 看门狗必须释放库存（补偿机制）。
func TestWorkflow_AllocationWatchdogReleases(t *testing.T) {
	env := setup(t)

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalHumanReview, model.ReviewDecision{Approved: true})
	}, 10*time.Millisecond)

	in := baseInput()
	in.LockTTL = 3 * time.Second // 短超时，让看门狗在路径决策超时前触发

	env.ExecuteWorkflow(workflow.WorkOrder, in)

	var res model.Result
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("取结果: %v", err)
	}
	if !contains(res.History, "allocation_released_by_watchdog") {
		t.Fatalf("看门狗未释放库存，历史: %v", res.History)
	}
}

// 高置信度路径：P2 的桩数据核查了全部必查节点，不应触发人工复核。
func TestWorkflow_HighConfidenceSkipsReview(t *testing.T) {
	env := setup(t)

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalStepAdvance, model.StepAdvance{Step: "precheck"})
	}, 10*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalPathDecision, model.PathDecision{Path: model.PathRepair})
	}, 20*time.Millisecond)

	in := baseInput()
	in.CaseNo = "CASE-T-003"
	in.SN = "SN-P2-0002"

	env.ExecuteWorkflow(workflow.WorkOrder, in)

	var res model.Result
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("取结果: %v", err)
	}
	if res.Node != model.NodeDone {
		t.Fatalf("期望完成，实际 %s（%s）", res.Node, res.EscalationReason)
	}
	if res.Diagnosis == nil || res.Diagnosis.Confidence < 0.85 {
		t.Fatalf("P2 应达阈值: %+v", res.Diagnosis)
	}
	if contains(res.History, "human_review_received") {
		t.Errorf("高置信度不应进人工复核: %v", res.History)
	}
	// P2：激光管 180 天保修，已收机 200 天 -> 基础保修过保；但绑定 Care -> 仍覆盖
	if res.Warranty == nil || res.Warranty.CoveredBy != "care" {
		t.Fatalf("P2 绑定 Care，应判 care 覆盖: %+v", res.Warranty)
	}
	if res.Warranty.InWarranty {
		t.Errorf("激光管 180 天、已过 200 天，基础保修不应为在保")
	}
	if res.Quote == nil || res.Quote.Total != 0 {
		t.Errorf("Care 覆盖时备件与工时免费，报价应为 0: %+v", res.Quote)
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
