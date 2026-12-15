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

// Embedder 调用 OpenAI 兼容的 /embeddings 端点。
//
// 不定义接口在这里：memory 包声明它需要的能力（Embed(ctx, []string)），
// 本类型在结构上满足即可，两个包互不依赖。
type Embedder struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

// NewEmbedderFromEnv 从环境变量构造。未配置时返回 nil，调用方退化为关键词检索。
func NewEmbedderFromEnv() *Embedder {
	base := os.Getenv("EMBED_BASE_URL")
	if base == "" {
		base = os.Getenv("LLM_BASE_URL")
	}
	model := os.Getenv("EMBED_MODEL")
	if model == "" {
		model = "text-embedding-v3"
	}
	key := secret.String("EMBED_API_KEY")
	if key == "" {
		key = secret.String("LLM_API_KEY")
	}
	if base == "" || model == "" {
		return nil
	}
	if key == "" && !strings.Contains(base, "localhost") && !strings.Contains(base, "127.0.0.1") {
		return nil
	}
	return &Embedder{
		BaseURL: strings.TrimRight(base, "/"),
		APIKey:  key,
		Model:   model,
		HTTP:    &http.Client{Timeout: 30 * time.Second},
	}
}

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Embed 批量转向量。
func (e *Embedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(embedRequest{Model: e.Model, Input: texts})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.BaseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.APIKey)
	}

	resp, err := e.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding 请求失败: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("embedding http %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}

	var parsed embedResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("解析 embedding 响应: %w", err)
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("embedding 服务返回错误: %s", parsed.Error.Message)
	}

	out := make([][]float32, len(texts))
	for _, d := range parsed.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	if len(out) > 0 && len(out[0]) == 0 {
		return nil, fmt.Errorf("embedding 返回为空")
	}
	return out, nil
}
