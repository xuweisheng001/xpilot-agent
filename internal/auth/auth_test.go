package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func req(auth string) *http.Request {
	r, _ := http.NewRequest("GET", "/", nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

func TestFromEnv(t *testing.T) {
	p := FromEnv(env(map[string]string{
		"API_TOKENS": "t1:viewer,t2:operator,t3:admin,bad:unknown,",
	}))
	if !p.Enabled() {
		t.Fatal("应启用鉴权")
	}
	if id, ok := p.Authenticate(req("Bearer t1")); !ok || id.Role != RoleViewer {
		t.Fatalf("t1 应是 viewer")
	}
	if id, ok := p.Authenticate(req("Bearer t2")); !ok || id.Role != RoleOperator {
		t.Fatalf("t2 应是 operator")
	}
	if _, ok := p.Authenticate(req("Bearer bad")); ok {
		t.Fatal("未知角色应被忽略")
	}
}

func TestLegacyTokenIsAdmin(t *testing.T) {
	p := FromEnv(env(map[string]string{"API_TOKEN": "legacy"}))
	id, ok := p.Authenticate(req("Bearer legacy"))
	if !ok || id.Role != RoleAdmin || id.Token != "legacy" {
		t.Fatalf("旧的 API_TOKEN 应视为 admin，实际 %+v ok=%v", id, ok)
	}
}

// 扩展格式：token:role:subject:scopes:expiry
func TestScopedTokenAndSubject(t *testing.T) {
	p := FromEnv(env(map[string]string{
		"API_TOKENS": "tok1:operator:alice:SN-M1-0001|SN-P2-0002:2099-01-01T00:00:00Z",
	}))
	id, ok := p.Authenticate(req("Bearer tok1"))
	if !ok {
		t.Fatal("应鉴权通过")
	}
	if id.Role != RoleOperator || id.Subject != "alice" {
		t.Fatalf("身份解析不对: %+v", id)
	}
	if id.Actor() != "alice" {
		t.Fatalf("有 subject 时 actor 应为 alice，实际 %s", id.Actor())
	}
	if !id.CanAccessSN("SN-M1-0001") || !id.CanAccessSN("SN-P2-0002") {
		t.Fatal("范围内的 S/N 应允许")
	}
	if id.CanAccessSN("SN-F2-0003") {
		t.Fatal("范围外的 S/N 应拒绝")
	}
}

func TestUnscopedTokenCanAccessAll(t *testing.T) {
	p := FromEnv(env(map[string]string{"API_TOKENS": "t:viewer"}))
	id, _ := p.Authenticate(req("Bearer t"))
	if !id.CanAccessSN("ANY-SN") {
		t.Fatal("没配 scopes 应不限范围")
	}
	if id.Actor() == "anonymous" || id.Actor() == "" {
		t.Fatalf("无 subject 时 actor 应为 role:token前缀，实际 %q", id.Actor())
	}
}

func TestExpiredTokenRejected(t *testing.T) {
	past := time.Now().Add(-time.Hour).Unix()
	p := FromEnv(env(map[string]string{
		"API_TOKENS": "old:viewer:::" + itoa(past) + ", ok:viewer:::" + itoa(time.Now().Add(time.Hour).Unix()),
	}))
	if _, ok := p.Authenticate(req("Bearer old")); ok {
		t.Fatal("过期 token 应被拒绝")
	}
	if _, ok := p.Authenticate(req("Bearer ok")); !ok {
		t.Fatal("未过期 token 应通过")
	}
}

func TestInvalidExpiryIgnored(t *testing.T) {
	p := FromEnv(env(map[string]string{"API_TOKENS": "t:viewer:::not-a-time"}))
	if _, ok := p.Authenticate(req("Bearer t")); ok {
		t.Fatal("过期时间解析失败的条目应被忽略")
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
	if _, ok := p.Authenticate(req("")); ok {
		t.Fatal("没有 Authorization 头应失败")
	}
	if _, ok := p.Authenticate(req("Basic abc")); ok {
		t.Fatal("非 Bearer 应失败")
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func TestDynamicLookup(t *testing.T) {
	p := FromEnv(env(map[string]string{"API_TOKENS": "envtok:viewer"}))
	p.SetDynamic(func(_ context.Context, tok string) (Identity, bool) {
		if tok == "dbtok" {
			return Identity{Role: RoleOperator, Subject: "db-user", Token: tok}, true
		}
		return Identity{}, false
	})
	if id, ok := p.Authenticate(req("Bearer dbtok")); !ok || id.Role != RoleOperator || id.Subject != "db-user" {
		t.Fatalf("动态 token 应通过: %+v ok=%v", id, ok)
	}
	if _, ok := p.Authenticate(req("Bearer nope")); ok {
		t.Fatal("都没有命中应拒绝")
	}
	// env 里的仍然优先
	if id, ok := p.Authenticate(req("Bearer envtok")); !ok || id.Role != RoleViewer {
		t.Fatal("env token 应仍有效")
	}
}
