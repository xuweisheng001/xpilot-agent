// Package auth 提供 API 的角色权限（RBAC）。
//
// 之前只有一个共享的 API_TOKEN——所有调用者权限相同。生产中至少要区分：
// 能读的（看工单）、能写的（建单、发信号）、能管的管理员。
//
// 配置：API_TOKENS="token1:viewer,token2:operator,token3:admin"
// 兼容旧的 API_TOKEN（视为 admin）。
package auth

import (
	"net/http"
	"strings"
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

// Policy 是 token → role 的映射。
type Policy struct {
	tokens map[string]Role
}

// New 构造策略。
func New(m map[string]Role) *Policy { return &Policy{tokens: m} }

// FromEnv 解析 API_TOKENS=token:role,...；未配置时回退到 API_TOKEN=admin。
func FromEnv(getenv func(string) string) *Policy {
	m := map[string]Role{}
	if raw := getenv("API_TOKENS"); raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			parts := strings.SplitN(strings.TrimSpace(pair), ":", 2)
			if len(parts) != 2 || parts[0] == "" {
				continue
			}
			role := Role(strings.TrimSpace(parts[1]))
			if rank(role) == 0 {
				continue
			}
			m[parts[0]] = role
		}
	}
	if legacy := getenv("API_TOKEN"); legacy != "" {
		if _, ok := m[legacy]; !ok {
			m[legacy] = RoleAdmin // 兼容：单个 token 视为管理员
		}
	}
	return &Policy{tokens: m}
}

// Enabled 返回是否配置了任何 token。false 时表示不鉴权（本地开发）。
func (p *Policy) Enabled() bool { return len(p.tokens) > 0 }

// Authenticate 从请求里提取 token 并返回角色。
func (p *Policy) Authenticate(r *http.Request) (Role, string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return "", "", false
	}
	tok := strings.TrimSpace(h[len(prefix):])
	role, ok := p.tokens[tok]
	return role, tok, ok
}

// Allow 判断角色是否满足所需最低角色。
func Allow(have, need Role) bool { return rank(have) >= rank(need) }
