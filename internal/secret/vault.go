package secret

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Chain 依次询问多个 Provider，第一个返回非空值的胜出。
// 典型用法：Chain{Vault, Env}——Vault 里有就用 Vault，没有就回退环境变量。
type Chain []Provider

// Get 实现 Provider。
func (c Chain) Get(ctx context.Context, key string) (string, error) {
	var firstErr error
	for _, p := range c {
		if p == nil {
			continue
		}
		v, err := p.Get(ctx, key)
		if err == nil && v != "" {
			return v, nil
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return "", firstErr
}

// VaultProvider 从 HashiCorp Vault 的 KV 引擎读密钥（KV v2: GET /v1/<mount>/data/<path>）。
//
// 只用 net/http，不引 SDK——读单个 KV 路径不需要整个 Vault 客户端。
// 也兼容 KV v1 的响应形状（{"data":{key:val}}）。
type VaultProvider struct {
	Addr   string
	Token  string
	Path   string // 含 data 段，如 "secret/data/xtool"
	Client *http.Client
}

// NewVault 构造 VaultProvider。
func NewVault(addr, token, path string) *VaultProvider {
	if path == "" {
		path = "secret/data/xtool"
	}
	return &VaultProvider{Addr: addr, Token: token, Path: path, Client: &http.Client{Timeout: 5 * time.Second}}
}

// Get 实现 Provider。404 视为"没这个路径"返回空串；其他非 200 报错。
func (v *VaultProvider) Get(ctx context.Context, key string) (string, error) {
	if v.Addr == "" {
		return "", nil
	}
	url := strings.TrimRight(v.Addr, "/") + "/v1/" + strings.TrimLeft(v.Path, "/")
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	if v.Token != "" {
		req.Header.Set("X-Vault-Token", v.Token)
	}
	client := v.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vault: GET %s -> %d", v.Path, resp.StatusCode)
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	data := body.Data
	if inner, ok := data["data"].(map[string]any); ok {
		data = inner // KV v2
	}
	if s, ok := data[key].(string); ok {
		return s, nil
	}
	return "", nil
}

// FromEnv 按环境变量组装 Provider：
//   - VAULT_ADDR 非空 → Chain{Vault, Env}（VAULT_TOKEN、VAULT_SECRET_PATH 缺省 secret/data/xtool）
//   - 否则 Env
func FromEnv(getenv func(string) string) Provider {
	if addr := getenv("VAULT_ADDR"); addr != "" {
		return Chain{
			NewVault(addr, getenv("VAULT_TOKEN"), getenv("VAULT_SECRET_PATH")),
			Env{},
		}
	}
	return Env{}
}
