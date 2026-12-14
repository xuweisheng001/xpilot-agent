package workflow_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/workflow"
)

// failingCompleter 模拟模型完全不可用（网络断了、供应商挂了、key 失效）。
type failingCompleter struct{ err error }

func (f failingCompleter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, f.err
}

// C8 是设计文档里最核心的一条降级主张：
// "LLM 不可用时降级到规则引擎 + 模板，工单流程不中断"。
// 这条测试就是那句话的证明——没有它，C8 只是纸上的。
func TestWorkflow_ModelUnavailableStillCompletes(t *testing.T) {
	env := setupWith(t, failingCompleter{err: errors.New("connection refused")}, false)

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalHumanReview, model.ReviewDecision{Approved: true})
	}, 10*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalStepAdvance, model.StepAdvance{Step: "precheck"})
	}, 20*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalPathDecision, model.PathDecision{Path: model.PathRepair})
	}, 30*time.Millisecond)

	env.ExecuteWorkflow(workflow.WorkOrder, baseInput())

	if !env.IsWorkflowCompleted() {
		t.Fatal("模型不可用时工作流不应挂起")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("模型不可用不应让工作流失败: %v", err)
	}

	var res model.Result
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("取结果: %v", err)
	}

	if res.Node != model.NodeDone {
		t.Fatalf("期望流程走完，实际 %s（%s）", res.Node, res.EscalationReason)
	}
	if res.Diagnosis == nil {
		t.Fatal("应返回一个降级的诊断对象，而不是 nil")
	}
	if !res.Diagnosis.Degraded {
		t.Error("诊断应标记 Degraded=true")
	}
	if !res.Diagnosis.NeedsHuman {
		t.Error("降级诊断必须要求人工复核")
	}
	if !contains(res.History, "diagnosis_needs_review") {
		t.Errorf("降级应触发人工复核分支: %v", res.History)
	}
	// 降级不等于跳过结算：保修与报价仍必须由确定性代码给出
	if res.Warranty == nil {
		t.Error("降级路径仍应产出保修判定")
	}
	if res.Quote == nil {
		t.Error("降级路径仍应产出报价")
	}
}

// 模型超时也算不可用，不应该把工单卡住或抛错。
func TestWorkflow_ModelTimeoutIsDegraded(t *testing.T) {
	env := setupWith(t, failingCompleter{err: context.DeadlineExceeded}, false)

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalHumanReview, model.ReviewDecision{Approved: true})
	}, 10*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalPathDecision, model.PathDecision{Path: model.PathRepair})
	}, 20*time.Millisecond)

	env.ExecuteWorkflow(workflow.WorkOrder, baseInput())

	var res model.Result
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("取结果: %v", err)
	}
	if res.Node != model.NodeDone {
		t.Fatalf("超时也应走完流程，实际 %s", res.Node)
	}
	if res.Diagnosis == nil || !res.Diagnosis.Degraded {
		t.Fatalf("超时应判降级，实际 %+v", res.Diagnosis)
	}
}
