package agent_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"xtool/agent-mvp/internal/agent"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/tools"
)

type fakeBackend struct{}

func (fakeBackend) DeviceLogs(_ context.Context, sn string) (tools.DeviceLog, error) {
	return tools.DeviceLog{SN: sn, PowerCurve: []float64{0}}, nil
}
func (fakeBackend) Stock(_ context.Context, sku string) ([]tools.StockInfo, error) {
	return []tools.StockInfo{{SKU: sku, StoreID: "X", Qty: 1}}, nil
}

func newRunner(spec agent.Spec) *agent.Runner {
	gw := tools.NewGateway("test", []tools.Tool{tools.DeviceLogsTool(fakeBackend{})},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return &agent.Runner{
		Completer: llm.NewMock(tools.ToolDeviceLogs, `{"sn":"SN-1"}`,
			`{"fault_code":"LASER_NO_OUTPUT","is_hardware":true,"remote_fixable":false,`+
				`"checked_nodes":["read_telemetry"],"required_bom":[],"evidence":[]}`),
		Gateway:      gw,
		Spec:         spec,
		SystemPrompt: "sys",
		OutputSchema: agent.DiagnosisSchema,
	}
}

// 正常路径：一轮工具调用 + 一次结论。
func TestRunnerToolLoop(t *testing.T) {
	out, err := newRunner(agent.DefaultSpec("t")).Run(context.Background(), "user")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Degraded {
		t.Fatalf("不应降级: %s", out.Reason)
	}
	if out.ToolCalls != 1 || out.Iterations != 2 {
		t.Fatalf("期望 1 次工具调用 / 2 轮迭代，实际 %d / %d", out.ToolCalls, out.Iterations)
	}
	if err := llm.Validate(agent.DiagnosisSchema, string(out.Structured)); err != nil {
		t.Fatalf("输出不满足 schema: %v", err)
	}
}

// 预算很小的时候也必须跑完：最新一轮永不折叠，所以模型仍能看到工具结果。
// 这条守的是"压缩不能把正在用的上下文压没"。
func TestRunnerTinyBudgetStillCompletes(t *testing.T) {
	spec := agent.DefaultSpec("t")
	spec.ContextBudget = 400 // 远小于一轮工具结果的开销

	out, err := newRunner(spec).Run(context.Background(), strings.Repeat("长描述", 50))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Degraded {
		t.Fatalf("小预算不应导致降级: %s", out.Reason)
	}
	if out.Structured == nil {
		t.Fatal("小预算下仍应产出结构化结论")
	}
}

// 固定块自己就把预算吃光时，必须报错退出而不是静默丢掉硬事实。
func TestRunnerRejectsTooSmallBudget(t *testing.T) {
	spec := agent.DefaultSpec("t")
	spec.ContextBudget = 10

	out, err := newRunner(spec).Run(context.Background(), "user")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !out.Degraded {
		t.Fatal("固定块超预算时应判降级")
	}
	if !strings.Contains(out.Reason, "context_budget") {
		t.Fatalf("降级原因应指明上下文预算，实际 %q", out.Reason)
	}
}

// 压缩行为本身的细节（摘要内容、回取指针、消息结构合法性）在
// internal/context/context_test.go 里验证；这里只保证接入后不破坏主流程。
