package secret

import (
	"context"
	"errors"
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
