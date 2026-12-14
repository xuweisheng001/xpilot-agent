package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"xtool/agent-mvp/internal/model"
)

// Gateway 是工具调用的唯一入口。中间件链：
//
//	白名单 -> 输入 schema -> 写闸门 -> 幂等 -> 调用 -> 输出 schema -> 审计
//
// Agent 拿到的工具集合就是它的白名单，不存在"模型编一个新工具名"的可能。
type Gateway struct {
	agent string
	tools map[string]Tool
	cache map[string]json.RawMessage
	mu    sync.Mutex
	log   *slog.Logger
	// approve 用于橙级以上操作的审批回调。返回 false 表示未获批，调用被拒绝。
	approve func(tool string, args json.RawMessage) bool
}

// NewGateway 用给定工具集构造网关。工具集即白名单。
func NewGateway(agent string, toolList []Tool, log *slog.Logger) *Gateway {
	g := &Gateway{
		agent:   agent,
		tools:   make(map[string]Tool, len(toolList)),
		cache:   make(map[string]json.RawMessage),
		log:     log,
		approve: func(string, json.RawMessage) bool { return false },
	}
	for _, t := range toolList {
		g.tools[t.Spec().Name] = t
	}
	return g
}

// SetApprover 注入审批回调（橙/红级操作使用）。
func (g *Gateway) SetApprover(fn func(tool string, args json.RawMessage) bool) { g.approve = fn }

// Def 是暴露给模型的工具定义（tools 不依赖 llm 包，由 agent 层转换）。
type Def struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// Defs 返回暴露给模型的工具定义。
func (g *Gateway) Defs() []Def {
	out := make([]Def, 0, len(g.tools))
	for _, t := range g.tools {
		s := t.Spec()
		out = append(out, Def{Name: s.Name, Description: s.Description, Parameters: s.InputSchema})
	}
	return out
}

// Invoke 走完整中间件链后调用工具。
func (g *Gateway) Invoke(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	t, ok := g.tools[name]
	if !ok {
		// 白名单外：注入攻击或模型幻觉，直接拒绝，不给任何执行机会
		return nil, &DeniedError{Tool: name, Reason: "不在该 Agent 的工具白名单内"}
	}
	spec := t.Spec()

	if err := validate(spec.Name+"-input", string(spec.InputSchema), args); err != nil {
		g.audit(name, spec.Risk, "invalid_input", err)
		return nil, fmt.Errorf("输入不满足 schema: %w", err)
	}

	if riskRank(spec.Risk) >= riskRank(model.RiskOrange) && !g.approve(name, args) {
		g.audit(name, spec.Risk, "policy_denied", nil)
		return nil, &DeniedError{Tool: name, Reason: "该操作需人工审批"}
	}

	key := g.cacheKey(spec, args)
	if spec.Idempotent {
		g.mu.Lock()
		if cached, hit := g.cache[key]; hit {
			g.mu.Unlock()
			g.audit(name, spec.Risk, "idempotent_hit", nil)
			return cached, nil
		}
		g.mu.Unlock()
	}

	out, err := t.Invoke(ctx, args)
	if err != nil {
		g.audit(name, spec.Risk, "invoke_error", err)
		return nil, err
	}

	if len(spec.OutputSchema) > 0 {
		if err := validate(spec.Name+"-output", string(spec.OutputSchema), out); err != nil {
			g.audit(name, spec.Risk, "invalid_output", err)
			return nil, fmt.Errorf("输出不满足 schema: %w", err)
		}
	}

	if spec.Idempotent {
		g.mu.Lock()
		g.cache[key] = out
		g.mu.Unlock()
	}
	g.audit(name, spec.Risk, "ok", nil)
	return out, nil
}

func (g *Gateway) cacheKey(spec Spec, args json.RawMessage) string {
	sum := sha256.Sum256(append([]byte(spec.Name+"|"), args...))
	return hex.EncodeToString(sum[:])
}

func (g *Gateway) audit(tool string, risk model.RiskLevel, status string, err error) {
	if g.log == nil {
		return
	}
	attrs := []any{"agent", g.agent, "tool", tool, "risk", string(risk), "status", status}
	if err != nil {
		attrs = append(attrs, "err", err.Error())
	}
	g.log.Info("tool_invocation", attrs...)
}

func validate(schemaID, schemaJSON string, payload []byte) error {
	schema, err := jsonschema.CompileString(schemaID, string(schemaJSON))
	if err != nil {
		return fmt.Errorf("schema 不合法: %w", err)
	}
	var v any
	if err := json.Unmarshal(payload, &v); err != nil {
		return fmt.Errorf("不是合法 JSON: %w", err)
	}
	return schema.Validate(v)
}

func riskRank(r model.RiskLevel) int {
	switch r {
	case model.RiskGreen:
		return 0
	case model.RiskTeal:
		return 1
	case model.RiskOrange:
		return 2
	case model.RiskRed:
		return 3
	}
	return 0
}
