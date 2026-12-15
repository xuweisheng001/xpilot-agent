// Package auth 提供 API 的角色权限（RBAC）、身份与行级范围（scopes）。
//
// 之前只有一个共享的 API_TOKEN——所有调用者权限相同。现在：
//
//	API_TOKENS="token1:viewer, token2:operator:alice:SN-M1-0001|SN-P2-0002, token3:admin:root::2099-01-01T00:00:00Z"
//
// 每项格式：token:role[:subject[:scopes[:expiry]]]
//   - subject 身份名（缺省时用 role:token前4位）
//   - scopes  允许访问的 S/N，`|` 分隔；空或 `*` = 不限（行级权限）
//   - expiry  RFC3339 或 Unix 秒；过期后鉴权失败（401）
//
// 兼容旧的 API_TOKEN（视为 admin，不过期）。
package auth

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Role 是角色。权限按角色等级比较：viewer < operator < admin。
type Role string

const (
	RoleViewer   Role = "viewer"
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
)

func rank(r Role) int {
	switch r {
	case RoleViewer:
		return 1
	case RoleOperator:
		return 2
	case RoleAdmin:
		return 3
	}
	return 0
}

// Identity 是鉴权通过后的调用方身份。
type Identity struct {
	Role      Role
	Subject   string
	Scopes    []string // 空 = 不限
	ExpiresAt time.Time
	Token     string
	TokenID   int64 // 运行时签发的 token 的 id（DB 记录）；env token 为 0
}

// Expired 判断是否过期（零值表示不过期）。
func (i Identity) Expired(now time.Time) bool {
	return !i.ExpiresAt.IsZero() && now.After(i.ExpiresAt)
}

// Actor 返回落审计用的主体名：优先 subject，否则 role:token前4位。
func (i Identity) Actor() string {
	if i.Subject != "" {
		return i.Subject
	}
	tok := i.Token
	if len(tok) > 4 {
		tok = tok[:4]
	}
	return string(i.Role) + ":" + tok
}

// CanAccessSN 是行级权限：scopes 为空表示不限；否则 S/N 必须在范围内。
func (i Identity) CanAccessSN(sn string) bool {
	if len(i.Scopes) == 0 {
		return true
	}
	for _, s := range i.Scopes {
		if s == "*" || s == sn {
			return true
		}
	}
	return false
}

type entry struct {
	role    Role
	subject string
	scopes  []string
	expires time.Time
}

// DynamicLookup 是运行时 token 查找（由 DB 签发的 token 走这里）。
type DynamicLookup func(ctx context.Context, token string) (Identity, bool)

// Policy 是 token → 身份 的映射。env 里的 API_TOKENS 是引导用；
// 日常签发/吊销走 SetDynamic 注入的查找（DB 表 api_tokens）。
type Policy struct {
	tokens  map[string]entry
	dynamic DynamicLookup
}

// SetDynamic 注入运行时 token 查找（env 里找不到时才会调）。
func (p *Policy) SetDynamic(fn DynamicLookup) { p.dynamic = fn }

// New 构造策略（兼容旧调用：token→role，全部不过期、不限范围）。
func New(m map[string]Role) *Policy {
	out := make(map[string]entry, len(m))
	for k, v := range m {
		out[k] = entry{role: v}
	}
	return &Policy{tokens: out}
}

// FromEnv 解析 API_TOKENS；未配置时回退到 API_TOKEN=admin。
func FromEnv(getenv func(string) string) *Policy {
	m := map[string]entry{}
	if raw := getenv("API_TOKENS"); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			tok, e, ok := parseEntry(strings.TrimSpace(item))
			if !ok {
				continue
			}
			m[tok] = e
		}
	}
	if legacy := getenv("API_TOKEN"); legacy != "" {
		if _, ok := m[legacy]; !ok {
			m[legacy] = entry{role: RoleAdmin}
		}
	}
	return &Policy{tokens: m}
}

// parseEntry 解析 "token:role[:subject[:scopes[:expiry]]]"。
func parseEntry(s string) (string, entry, bool) {
	parts := strings.SplitN(s, ":", 5)
	if len(parts) < 2 || parts[0] == "" {
		return "", entry{}, false
	}
	role := Role(strings.TrimSpace(parts[1]))
	if rank(role) == 0 {
		return "", entry{}, false
	}
	e := entry{role: role}
	if len(parts) >= 3 {
		e.subject = strings.TrimSpace(parts[2])
	}
	if len(parts) >= 4 && strings.TrimSpace(parts[3]) != "" {
		for _, sc := range strings.Split(parts[3], "|") {
			if sc = strings.TrimSpace(sc); sc != "" {
				e.scopes = append(e.scopes, sc)
			}
		}
	}
	if len(parts) >= 5 && strings.TrimSpace(parts[4]) != "" {
		t, ok := parseExpiry(strings.TrimSpace(parts[4]))
		if !ok {
			return "", entry{}, false
		}
		e.expires = t
	}
	return parts[0], e, true
}

func parseExpiry(s string) (time.Time, bool) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// Enabled 返回是否配置了任何 token。false 时表示不鉴权（本地开发）。
func (p *Policy) Enabled() bool { return len(p.tokens) > 0 }

// Authenticate 从请求里提取 token 并返回身份。过期视为无效。
func (p *Policy) Authenticate(r *http.Request) (Identity, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return Identity{}, false
	}
	tok := strings.TrimSpace(h[len(prefix):])

	if e, ok := p.tokens[tok]; ok {
		id := Identity{
			Role:      e.role,
			Subject:   e.subject,
			Scopes:    e.scopes,
			ExpiresAt: e.expires,
			Token:     tok,
		}
		if id.Expired(time.Now()) {
			return Identity{}, false
		}
		return id, true
	}

	// env 引导 token 没命中 → 查运行时签发的 token（DB）
	if p.dynamic != nil {
		if id, ok := p.dynamic(r.Context(), tok); ok && !id.Expired(time.Now()) {
			return id, true
		}
	}
	return Identity{}, false
}

// Allow 判断角色是否满足所需最低角色。
func Allow(have, need Role) bool { return rank(have) >= rank(need) }
