package llm

import (
	"context"
	"fmt"
)

// Mock 是离线桩，用来在没有 API Key 的环境里跑通完整链路。
//
// 行为刻意做成"第一次返回工具调用，第二次返回结构化结论"，这样 ReAct 循环、
// 工具网关、结构化校验三条路径都会被真实执行到，而不是被跳过。
type Mock struct {
	ToolName string
	ToolArgs string
	// Finals 按次序循环返回。至少一个。多于一个时用于模拟采样不一致。
	Finals []string
	calls  int
}

// NewMock 构造离线桩。
func NewMock(toolName, toolArgs string, finals ...string) *Mock {
	return &Mock{ToolName: toolName, ToolArgs: toolArgs, Finals: finals}
}

// Complete 实现 Completer。
func (m *Mock) Complete(_ context.Context, req Request) (Response, error) {
	if len(m.Finals) == 0 {
		return Response{}, fmt.Errorf("llm/mock: no finals configured")
	}

	// 已经收到过工具结果 -> 给最终答案
	for _, msg := range req.Messages {
		if msg.Role == RoleTool {
			idx := 0
			if len(m.Finals) > 1 {
				idx = m.calls % len(m.Finals)
				m.calls++
			}
			content := m.Finals[idx]
			return Response{
				Content: content,
				Model:   "mock",
				Usage:   Usage{PromptTokens: 1800, CompletionTokens: 220},
			}, nil
		}
	}

	// 第一轮：让模型"先查设备日志"
	return Response{
		ToolCalls: []ToolCall{{ID: "call_mock_1", Name: m.ToolName, Args: m.ToolArgs}},
		Model:     "mock",
		Usage:     Usage{PromptTokens: 1200, CompletionTokens: 40},
	}, nil
}
