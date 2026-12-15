// Package agent 实现有界的 ReAct 循环。
//
// 这里刻意不用 Eino：MVP 只有一个线性循环，手写一遍才能看清框架抽象在哪里
// 对不上业务。ADR-03 里写的"自研 Graph 作为退路"就是这条路径。
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	agentctx "xtool/agent-mvp/internal/context"
	"xtool/agent-mvp/internal/cost"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/tools"
)

// Spec 声明一个 Agent 的运行边界。
type Spec struct {
	Name          string
	MaxIterations int
	MaxToolCalls  int
	TokenBudget   int
	// ContextBudget 是单次请求的上下文预算（token）。<=0 表示不限。
	// 超出后按"从旧到新"折叠工具轮次，硬事实（system + 快照 + 技能）永不压缩。
	ContextBudget int
	Walls         int // 保留字段：真实实现用 ctx 超时表达
}

// DefaultSpec 返回常用边界值（对应文档"迭代上限 6 / 工具上限 8"）。
func DefaultSpec(name string) Spec {
	return Spec{Name: name, MaxIterations: 6, MaxToolCalls: 8, TokenBudget: 14000, ContextBudget: 8000}
}

// Output 是 Agent 运行的结构化产出。任何退出路径都必须给出它。
type Output struct {
	Structured json.RawMessage
	Iterations int
	ToolCalls  int
	Degraded   bool
	Reason     string
	Usage      llm.Usage
	Repairs    int
	// 上下文装配情况
	ContextCompressed bool
	CompressedTurns   int
	ContextTokens     int
}

// Runner 跑一个有界的工具调用循环。
type Runner struct {
	Completer    llm.Completer
	Gateway      *tools.Gateway
	Spec         Spec
	SystemPrompt string
	OutputSchema string
	Log          *slog.Logger

	// 成本台账：每次模型调用记一条，带工单/Agent/轮次/用途四个维度。
	// 归因必须发生在写入时，事后翻日志是查不出"哪一段在涨"的。
	Sink   cost.Sink
	CaseNo string
	Sample int
}

// Run 执行循环。返回 error 表示不可恢复的编程错误；业务失败一律走 Degraded。
func (r *Runner) Run(ctx context.Context, userPrompt string) (Output, error) {
	if r.Completer == nil || r.Gateway == nil {
		return Output{Degraded: true, Reason: "no_completer"}, nil
	}

	var turns []agentctx.Turn
	defs := toDefs(r.Gateway.Defs())
	budget := llm.NewBudget(r.Spec.TokenBudget)

	out := Output{}
	repairs := 0
	afterRepair := false

	for i := 0; i < r.Spec.MaxIterations; i++ {
		out.Iterations = i + 1

		if budget.Exhausted() {
			out.Degraded = true
			out.Reason = "token_budget_exhausted"
			return out, nil
		}

		// 每次调用前按预算重新装配：长会话下旧轮次会被折叠成摘要 + 回取指针，
		// 硬事实（system 段、工单快照、技能步骤）永远保留。
		asm, aerr := agentctx.Assemble(r.SystemPrompt, userPrompt, turns, r.Spec.ContextBudget)
		if aerr != nil {
			out.Degraded = true
			out.Reason = "context_budget: " + aerr.Error()
			return out, nil
		}
		if asm.Compressed {
			out.ContextCompressed = true
			out.CompressedTurns = asm.DroppedTurns
			if r.Log != nil {
				r.Log.Warn("context_compressed", "agent", r.Spec.Name,
					"dropped_turns", asm.DroppedTurns, "tokens", asm.Tokens)
			}
		}
		out.ContextTokens = asm.Tokens

		callStart := time.Now()
		resp, err := r.Completer.Complete(ctx, llm.Request{
			Messages:    asm.Messages,
			Tools:       defs,
			Temperature: 0,
		})
		latency := time.Since(callStart)
		if err != nil {
			// C8：模型不可用时降级，而不是把错误抛给编排层让工单卡住
			out.Degraded = true
			out.Reason = "model_unavailable: " + err.Error()
			out.Usage = budgetUsage(budget)
			return out, nil
		}
		r.record(ctx, resp, latency, afterRepair)
		out.Usage.PromptTokens += resp.Usage.PromptTokens
		out.Usage.CompletionTokens += resp.Usage.CompletionTokens
		out.Usage.CachedTokens += resp.Usage.CachedTokens
		budget.Add(resp.Usage)

		if len(resp.ToolCalls) == 0 {
			if verr := llm.Validate(r.OutputSchema, resp.Content); verr == nil {
				out.Structured = json.RawMessage(resp.Content)
				return out, nil
			} else {
				repairs++
				out.Repairs = repairs
				if repairs > 2 {
					out.Degraded = true
					out.Reason = "output_schema_invalid"
					return out, nil
				}
				afterRepair = true
				turns = append(turns, agentctx.Turn{
					Assistant: llm.Message{Role: llm.RoleAssistant, Content: resp.Content},
					Follow: []llm.Message{{
						Role:    llm.RoleUser,
						Content: "上一条输出不满足 schema：" + verr.Error() + "。请只返回符合 schema 的 JSON。",
					}},
				})
				continue
			}
		}

		turn := agentctx.Turn{
			Assistant: llm.Message{Role: llm.RoleAssistant, ToolCalls: resp.ToolCalls},
		}
		for _, tc := range resp.ToolCalls {
			out.ToolCalls++
			if out.ToolCalls > r.Spec.MaxToolCalls {
				out.Degraded = true
				out.Reason = "tool_call_limit"
				return out, nil
			}
			result, err := r.Gateway.Invoke(ctx, tc.Name, json.RawMessage(tc.Args))
			content := string(result)
			if err != nil {
				// 错误回灌给模型，让它自己换个参数；但由 MaxToolCalls 兜住死循环
				content = fmt.Sprintf(`{"error":%q}`, err.Error())
			}
			turn.Follow = append(turn.Follow, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    content,
			})
		}
		turns = append(turns, turn)
	}

	out.Degraded = true
	out.Reason = "iteration_limit"
	return out, nil
}

// record 写一条成本账目。Sink 为空时静默跳过（测试与离线场景）。
func (r *Runner) record(ctx context.Context, resp llm.Response, latency time.Duration, afterRepair bool) {
	if r.Sink == nil {
		return
	}
	purpose := cost.PurposeToolLoop
	if afterRepair {
		purpose = cost.PurposeRepair
	}
	if err := r.Sink.AddCost(ctx, cost.Entry{
		CaseNo:    r.CaseNo,
		Agent:     r.Spec.Name,
		Purpose:   purpose,
		Sample:    r.Sample,
		Iteration: 0,
		Model:     resp.Model,
		Prompt:    resp.Usage.PromptTokens,
		Complete:  resp.Usage.CompletionTokens,
		Cached:    resp.Usage.CachedTokens,
		LatencyMS: latency.Milliseconds(),
		At:        time.Now(),
	}); err != nil && r.Log != nil {
		// 记账失败不能让诊断失败，但必须留痕——否则台账会静默缺数据，
		// 归因结论就是错的。
		r.Log.Warn("cost_record_failed", "agent", r.Spec.Name, "err", err.Error())
	}
}

func budgetUsage(b *llm.Budget) llm.Usage { return llm.Usage{PromptTokens: b.Used()} }

func toDefs(ds []tools.Def) []llm.ToolDef {
	out := make([]llm.ToolDef, 0, len(ds))
	for _, d := range ds {
		out = append(out, llm.ToolDef{Name: d.Name, Description: d.Description, Parameters: d.Parameters})
	}
	return out
}
