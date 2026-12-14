// Package tools 是工具层：四要素声明 + 网关中间件。
//
// 架构文档要求"每个工具必须声明输入、输出、失败模式、权限"。这里的 Spec 就是
// 那个声明的代码形态；Gateway 是唯一调用入口，Agent 无法绕过它直接触达 ERP。
package tools

import (
	"context"
	"encoding/json"

	"xtool/agent-mvp/internal/model"
)

// FailureMode 声明工具的一种失败方式，AgentHint 会被回灌给模型指导下一步。
type FailureMode struct {
	Code      string
	When      string
	Retriable bool
	AgentHint string
}

// Spec 是工具的四要素声明。
type Spec struct {
	Name         string
	Description  string
	InputSchema  json.RawMessage
	OutputSchema json.RawMessage
	FailureModes []FailureMode
	Risk         model.RiskLevel
	Scopes       []string
	Idempotent   bool
}

// Tool 是可被 Agent 调用的原子能力。
type Tool interface {
	Spec() Spec
	Invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, error)
}

// Func 是工具的调用体。
type Func func(ctx context.Context, args json.RawMessage) (json.RawMessage, error)

type funcTool struct {
	spec Spec
	fn   Func
}

// New 构造一个工具。
func New(spec Spec, fn Func) Tool { return &funcTool{spec: spec, fn: fn} }

func (t *funcTool) Spec() Spec { return t.spec }

func (t *funcTool) Invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	return t.fn(ctx, args)
}

// DeniedError 表示被策略层拒绝（权限不足或需要人工审批）。
// 它必须是"不可重试"的，否则 Temporal 会把权限拒绝当成偶发故障反复重试。
type DeniedError struct {
	Tool   string
	Reason string
}

func (e *DeniedError) Error() string {
	return "tool " + e.Tool + " denied: " + e.Reason
}
