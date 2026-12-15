package llm

import (
	"context"
	"fmt"

	"xtool/agent-mvp/internal/metrics"
)

// Fallback 依次尝试多个 Completer：前一个失败就换下一个。
//
// 用途：主模型限流/不可用时自动降级到轻量模型（如 qwen-plus → qwen-turbo），
// 而不是直接把整个诊断判失败。降级链是成本与可用性之间的折中——
// 宁可回复质量降一档，也不要整单转人工。
type Fallback struct {
	list []Completer
}

// NewFallback 构造降级链。少于两个时原样返回第一个。
func NewFallback(cs ...Completer) Completer {
	var out []Completer
	for _, c := range cs {
		if c != nil {
			out = append(out, c)
		}
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	}
	return &Fallback{list: out}
}

// Complete 实现 Completer。
func (f *Fallback) Complete(ctx context.Context, req Request) (Response, error) {
	var lastErr error
	for i, c := range f.list {
		resp, err := c.Complete(ctx, req)
		if err == nil {
			if i > 0 {
				// 降级命中：记指标（按实际应答的模型），否则"悄悄降级"无法被发现
				model := resp.Model
				if model == "" {
					model = "unknown"
				}
				metrics.Default.Inc("llm_fallback_total", map[string]string{"model": model})
			}
			return resp, nil
		}
		lastErr = err
		// 上下文已取消就没必要再试下一个
		if ctx.Err() != nil {
			break
		}
	}
	return Response{}, fmt.Errorf("llm: all %d providers failed, last: %w", len(f.list), lastErr)
}

// WithModel 返回一个使用指定模型的副本（复用同一个 HTTP client 与配置）。
func (c *Client) WithModel(model string) *Client {
	clone := *c
	clone.Model = model
	return &clone
}
