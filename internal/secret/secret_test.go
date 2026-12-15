package secret

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeProvider struct {
	vals map[string]string
	err  error
}

func (f fakeProvider) Get(_ context.Context, key string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.vals[key], nil
}

func TestEnvProvider(t *testing.T) {
	t.Setenv("SECRET_TEST_KEY", "abc")
	if got := String("SECRET_TEST_KEY"); got != "abc" {
		t.Fatalf("期望 abc，实际 %q", got)
	}
	if got := String("NOT_SET_KEY"); got != "" {
		t.Fatalf("未设置应返回空串，实际 %q", got)
	}
}

func TestSetDefaultOverride(t *testing.T) {
	old := defaultProvider
	defer SetDefault(old)

	SetDefault(fakeProvider{vals: map[string]string{"K": "from-vault"}})
	if got := String("K"); got != "from-vault" {
		t.Fatalf("应走自定义 Provider，实际 %q", got)
	}

	SetDefault(fakeProvider{err: errors.New("vault down")})
	if got := String("K"); got != "" {
		t.Fatalf("Provider 出错应返回空串（按未配置降级），实际 %q", got)
	}

	SetDefault(nil) // 回退到环境变量
	t.Setenv("K2", "env-val")
	if got := String("K2"); got != "env-val" {
		t.Fatalf("nil 应回退 Env，实际 %q", got)
	}
}

// VaultProvider：KV v2 响应解析 + 404 视为未配置 + token 头。
func TestVaultProvider(t *testing.T) {
	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Vault-Token")
		switch r.URL.Path {
		case "/v1/secret/data/xtool":
			w.Write([]byte(`{"data":{"data":{"LLM_API_KEY":"from-vault","N":123}}}`))
		case "/v1/secret/data/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/secret/data/boom":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	v := NewVault(srv.URL, "tok-1", "secret/data/xtool")
	if got, err := v.Get(context.Background(), "LLM_API_KEY"); err != nil || got != "from-vault" {
		t.Fatalf("应读到 from-vault，实际 %q err=%v", got, err)
	}
	if gotToken != "tok-1" {
		t.Fatalf("应带 X-Vault-Token，实际 %q", gotToken)
	}
	if got, err := v.Get(context.Background(), "N"); err != nil || got != "" {
		t.Fatalf("非字符串值应视为未配置: %q err=%v", got, err)
	}
	if got, err := v.Get(context.Background(), "ABSENT"); err != nil || got != "" {
		t.Fatalf("缺 key 应返回空串: %q err=%v", got, err)
	}

	miss := NewVault(srv.URL, "", "secret/data/missing")
	if got, err := miss.Get(context.Background(), "K"); err != nil || got != "" {
		t.Fatalf("404 应视为未配置: %q err=%v", got, err)
	}
	boom := NewVault(srv.URL, "", "secret/data/boom")
	if _, err := boom.Get(context.Background(), "K"); err == nil {
		t.Fatal("500 应报错")
	}
}

// Chain：Vault 出错/为空时回退到 Env。
func TestChainFallbackToEnv(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	t.Setenv("CHAIN_FALLBACK_KEY", "from-env")
	old := defaultProvider
	defer SetDefault(old)

	SetDefault(Chain{NewVault(srv.URL, "", "secret/data/x"), Env{}})
	if got := String("CHAIN_FALLBACK_KEY"); got != "from-env" {
		t.Fatalf("Vault 挂掉应回退 env，实际 %q", got)
	}
}

func TestFromEnvVault(t *testing.T) {
	p := FromEnv(func(k string) string {
		if k == "VAULT_ADDR" {
			return "http://127.0.0.1:8200"
		}
		return ""
	})
	if _, ok := p.(Chain); !ok {
		t.Fatalf("VAULT_ADDR 非空应返回 Chain，实际 %T", p)
	}
	if _, ok := FromEnv(func(string) string { return "" }).(Env); !ok {
		t.Fatal("无 VAULT_ADDR 应返回 Env")
	}
}
