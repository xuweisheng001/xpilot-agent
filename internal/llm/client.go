// Package llm 是自研的模型网关客户端（对应架构文档 ADR-06）。
//
// MVP 只实现"OpenAI 兼容 /chat/completions"这一条协议：DeepSeek、通义、智谱、
// 硅基流动、vLLM 都兼容它。不引第三方 SDK 的原因有两个：
//  1. SDK 版本变动频繁，且各家对 tool_calls 的封装不一致；
//  2. 模型网关本来就是我们要自己控制的一层（预算、降级、审计都在这里）。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"xtool/agent-mvp/internal/secret"
)

// 消息角色。
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// ToolCall 是模型发起的一次工具调用。
type ToolCall struct {
	ID   string
	Name string
	Args string // JSON 字符串
}

// Message 是对话消息。ToolCalls 只在 assistant 消息上有值，
// ToolCallID 只在 tool 消息上有值。
type Message struct {
	Role       string
	Content    string
	ToolCalls  []ToolCall
	ToolCallID string
	Name       string
}

// ToolDef 是暴露给模型的工具定义。
type ToolDef struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

// Request 是一次模型调用请求。
type Request struct {
	Model       string
	Messages    []Message
	Tools       []ToolDef
	JSONMode    bool
	Temperature float64
}

// Usage 用于预算记账。
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	// CachedTokens 是命中 provider 侧 prompt 缓存的输入 token。
	// 这部分通常按 10%-50% 计价，是成本优化的第一个抓手——
	// 不记录它，等于把已经付过钱的折扣丢掉。
	CachedTokens int
}

// Total 返回输入+输出 token。
func (u Usage) Total() int { return u.PromptTokens + u.CompletionTokens }

// Response 是一次模型调用结果。
type Response struct {
	Content   string
	ToolCalls []ToolCall
	Usage     Usage
	// Model 是实际应答的模型名（主模型还是 fallback、以及按模型价目记账都靠它）
	Model string
}

// Completer 屏蔽"真模型"与"离线桩"的差异，便于单测和演示。
type Completer interface {
	Complete(ctx context.Context, req Request) (Response, error)
}

// Client 是一个 OpenAI 兼容的 HTTP 客户端。
type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
	// SupportCacheControl 决定是否给 system 段打 cache_control 标记。
	// 实测（qwen-plus）：显式标记后第 2 次请求即命中 99% 前缀，
	// 不标记则要等第 3 次且只命中 92%。
	SupportCacheControl bool
}

// NewClientFromEnv 从环境变量构造。缺少 key 时返回 nil，调用方据此进入离线模式。
func NewClientFromEnv() *Client {
	base := os.Getenv("LLM_BASE_URL")
	key := secret.String("LLM_API_KEY")
	model := os.Getenv("LLM_MODEL")
	if base == "" || model == "" {
		return nil
	}
	if key == "" && !strings.Contains(base, "localhost") && !strings.Contains(base, "127.0.0.1") {
		return nil
	}
	return &Client{
		BaseURL:             strings.TrimRight(base, "/"),
		APIKey:              key,
		Model:               model,
		HTTP:                &http.Client{Timeout: 60 * time.Second},
		SupportCacheControl: cacheControlEnabled(base),
	}
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"` // string 或 block 数组（显式缓存时需要）
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type wireRequest struct {
	Model          string          `json:"model"`
	Messages       []wireMessage   `json:"messages"`
	Tools          []wireTool      `json:"tools,omitempty"`
	Temperature    float64         `json:"temperature"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type wireResponse struct {
	Choices []struct {
		Message struct {
			Content   string         `json:"content"`
			ToolCalls []wireToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Complete 发起一次同步调用。
func (c *Client) Complete(ctx context.Context, req Request) (Response, error) {
	model := req.Model
	if model == "" {
		model = c.Model
	}

	wr := wireRequest{Model: model, Temperature: req.Temperature}
	for _, m := range req.Messages {
		wm := wireMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, Name: m.Name}
		// 稳定前缀打上 cache_control：system 段在一次工单的多次调用里完全一致，
		// 是唯一值得缓存的部分。user 段含工单快照，也会重复但优先级低。
		if c.SupportCacheControl && m.Role == RoleSystem && m.Content != "" && len(m.ToolCalls) == 0 {
			wm.Content = []map[string]any{{
				"type":          "text",
				"text":          m.Content,
				"cache_control": map[string]any{"type": "ephemeral"},
			}}
		}
		for _, tc := range m.ToolCalls {
			var w wireToolCall
			w.ID = tc.ID
			w.Type = "function"
			w.Function.Name = tc.Name
			w.Function.Arguments = tc.Args
			wm.ToolCalls = append(wm.ToolCalls, w)
		}
		wr.Messages = append(wr.Messages, wm)
	}
	for _, t := range req.Tools {
		var w wireTool
		w.Type = "function"
		w.Function.Name = t.Name
		w.Function.Description = t.Description
		w.Function.Parameters = t.Parameters
		wr.Tools = append(wr.Tools, w)
	}
	if req.JSONMode {
		wr.ResponseFormat = &responseFormat{Type: "json_object"}
	}

	body, err := json.Marshal(wr)
	if err != nil {
		return Response{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return Response{}, fmt.Errorf("llm: request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return Response{}, fmt.Errorf("llm: read body: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return Response{}, fmt.Errorf("llm: http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}

	var parsed wireResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Response{}, fmt.Errorf("llm: decode: %w", err)
	}
	if parsed.Error != nil {
		return Response{}, fmt.Errorf("llm: provider error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return Response{}, fmt.Errorf("llm: empty choices")
	}

	out := Response{
		Content: parsed.Choices[0].Message.Content,
		Model:   c.Model,
		Usage: Usage{
			PromptTokens:     parsed.Usage.PromptTokens,
			CompletionTokens: parsed.Usage.CompletionTokens,
			CachedTokens:     parsed.Usage.PromptTokensDetails.CachedTokens,
		},
	}
	for _, tc := range parsed.Choices[0].Message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:   tc.ID,
			Name: tc.Function.Name,
			Args: tc.Function.Arguments,
		})
	}
	return out, nil
}

// cacheControlEnabled 判断是否对当前 provider 启用显式缓存。
// DashScope 的 OpenAI 兼容模式支持 cache_control；其他 provider 走隐式缓存，
// 传这个字段可能被拒，所以默认关闭。可用 PROMPT_CACHE=on/off 覆盖。
func cacheControlEnabled(base string) bool {
	switch strings.ToLower(os.Getenv("PROMPT_CACHE")) {
	case "on":
		return true
	case "off":
		return false
	}
	return strings.Contains(strings.ToLower(base), "dashscope")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
