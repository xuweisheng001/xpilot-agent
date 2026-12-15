package auth

import (
	"net/http"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestFromEnv(t *testing.T) {
	p := FromEnv(env(map[string]string{
		"API_TOKENS": "t1:viewer,t2:operator,t3:admin,bad:unknown,",
	}))
	if !p.Enabled() {
		t.Fatal("应启用鉴权")
	}
	if r, _, ok := p.Authenticate(req("Bearer t1")); !ok || r != RoleViewer {
		t.Fatalf("t1 应是 viewer")
	}
	if r, _, ok := p.Authenticate(req("Bearer t2")); !ok || r != RoleOperator {
		t.Fatalf("t2 应是 operator")
	}
	if _, _, ok := p.Authenticate(req("Bearer bad")); ok {
		t.Fatal("未知角色应被忽略")
	}
}

func TestLegacyTokenIsAdmin(t *testing.T) {
	p := FromEnv(env(map[string]string{"API_TOKEN": "legacy"}))
	role, tok, ok := p.Authenticate(req("Bearer legacy"))
	if !ok || role != RoleAdmin || tok != "legacy" {
		t.Fatalf("旧的 API_TOKEN 应视为 admin，实际 %v %v %v", role, tok, ok)
	}
}

func TestAllowHierarchy(t *testing.T) {
	cases := []struct {
		have, need Role
		want       bool
	}{
		{RoleViewer, RoleViewer, true},
		{RoleViewer, RoleOperator, false},
		{RoleOperator, RoleViewer, true},
		{RoleOperator, RoleAdmin, false},
		{RoleAdmin, RoleOperator, true},
		{RoleAdmin, RoleAdmin, true},
	}
	for _, tc := range cases {
		if got := Allow(tc.have, tc.need); got != tc.want {
			t.Errorf("%s -> %s 期望 %v，实际 %v", tc.have, tc.need, tc.want, got)
		}
	}
}

func TestAuthenticateMissingHeader(t *testing.T) {
	p := FromEnv(env(map[string]string{"API_TOKENS": "t1:viewer"}))
	if _, _, ok := p.Authenticate(req("")); ok {
		t.Fatal("没有 Authorization 头应失败")
	}
	if _, _, ok := p.Authenticate(req("Basic abc")); ok {
		t.Fatal("非 Bearer 应失败")
	}
}

func req(auth string) *http.Request {
	r, _ := http.NewRequest("GET", "/", nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}
