package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 用本地假服务验证线上协议：system 段必须带 cache_control，user 段不能带。
// 这是"缓存真的发出去了"的唯一可靠证明——光看代码很容易漏掉序列化细节。
func TestCacheControlOnSystemOnly(t *testing.T) {
	var got map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"choices":[{"message":{"content":"ok"}}],
			"usage":{"prompt_tokens":100,"completion_tokens":5,
			         "prompt_tokens_details":{"cached_tokens":80}}
		}`)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Model: "m", HTTP: srv.Client(), SupportCacheControl: true}
	resp, err := c.Complete(context.Background(), Request{
		Messages: []Message{
			{Role: RoleSystem, Content: "稳定的系统提示"},
			{Role: RoleUser, Content: "本次工单快照"},
		},
	})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}

	msgs := got["messages"].([]any)
	sys := msgs[0].(map[string]any)
	user := msgs[1].(map[string]any)

	blocks, ok := sys["content"].([]any)
	if !ok {
		t.Fatalf("system 的 content 应该是 block 数组，实际 %T", sys["content"])
	}
	block := blocks[0].(map[string]any)
	if _, ok := block["cache_control"]; !ok {
		t.Fatal("system 段缺少 cache_control 标记")
	}
	if block["type"] != "text" || block["text"] != "稳定的系统提示" {
		t.Fatalf("block 内容不对: %+v", block)
	}

	if _, isArray := user["content"].([]any); isArray {
		t.Fatal("user 段不应被转成 block 数组——它每次都变，标了也没用")
	}

	// 顺带验证 cached_tokens 解析
	if resp.Usage.CachedTokens != 80 {
		t.Fatalf("cached_tokens 解析错误: %d", resp.Usage.CachedTokens)
	}
}

func TestCacheControlDisabled(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{}}`)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Model: "m", HTTP: srv.Client(), SupportCacheControl: false}
	if _, err := c.Complete(context.Background(), Request{
		Messages: []Message{{Role: RoleSystem, Content: "sys"}},
	}); err != nil {
		t.Fatal(err)
	}

	msgs := got["messages"].([]any)
	if _, isArray := msgs[0].(map[string]any)["content"].([]any); isArray {
		t.Fatal("关闭缓存时不应把 content 转成 block 数组")
	}
}

func TestCacheControlEnabledByProvider(t *testing.T) {
	t.Setenv("PROMPT_CACHE", "")
	if !cacheControlEnabled("https://dashscope.aliyuncs.com/compatible-mode/v1") {
		t.Error("DashScope 应默认启用显式缓存")
	}
	if cacheControlEnabled("https://api.openai.com/v1") {
		t.Error("其他 provider 默认不启用，避免被拒")
	}

	t.Setenv("PROMPT_CACHE", "on")
	if !cacheControlEnabled("https://api.openai.com/v1") {
		t.Error("PROMPT_CACHE=on 应强制启用")
	}
	t.Setenv("PROMPT_CACHE", "off")
	if cacheControlEnabled("https://dashscope.aliyuncs.com/v1") {
		t.Error("PROMPT_CACHE=off 应强制关闭")
	}
}
