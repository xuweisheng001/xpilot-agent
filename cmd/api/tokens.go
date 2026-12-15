package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"xtool/agent-mvp/internal/auth"
	"xtool/agent-mvp/internal/store"
)

// hashToken 计算 token 的存储哈希——DB 里只存哈希，不存明文。
func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// newToken 生成随机 token，返回 (明文, 哈希)。明文只在创建响应里出现一次。
func newToken() (string, string) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok := "xt_" + hex.EncodeToString(b)
	return tok, hashToken(tok)
}

// dynamicLookup 用 DB 的 api_tokens 解析运行时签发的 token（吊销/过期在此拦截）。
func dynamicLookup(st *store.Store) auth.DynamicLookup {
	return func(ctx context.Context, token string) (auth.Identity, bool) {
		rec, ok, err := st.LookupToken(ctx, hashToken(token))
		if err != nil || !ok || rec.Revoked {
			return auth.Identity{}, false
		}
		var scopes []string
		if rec.Scopes != "" {
			scopes = strings.Split(rec.Scopes, "|")
		}
		var exp time.Time
		if rec.ExpiresTS > 0 {
			exp = time.Unix(rec.ExpiresTS, 0)
		}
		return auth.Identity{
			Role: auth.Role(rec.Role), Subject: rec.Subject, Scopes: scopes,
			ExpiresAt: exp, Token: token, TokenID: rec.ID,
		}, true
	}
}

// tokenCreateHandler 签发一个 token（仅 admin）。
//
//	POST /admin/tokens {"role":"operator","subject":"alice","scopes":["SN-M1-0001"],"expires_in_days":30}
func tokenCreateHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Role          string   `json:"role"`
			Subject       string   `json:"subject"`
			Scopes        []string `json:"scopes"`
			ExpiresInDays int      `json:"expires_in_days"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch auth.Role(req.Role) {
		case auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin:
		default:
			http.Error(w, `{"error":"invalid_role"}`, http.StatusBadRequest)
			return
		}

		plain, hash := newToken()
		var exp int64
		if req.ExpiresInDays > 0 {
			exp = time.Now().AddDate(0, 0, req.ExpiresInDays).Unix()
		}
		id, err := st.CreateToken(r.Context(), store.APIToken{
			TokenHash: hash,
			Role:      req.Role,
			Subject:   req.Subject,
			Scopes:    strings.Join(req.Scopes, "|"),
			ExpiresTS: exp,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		audit(r, "", "token.create", strconv.FormatInt(id, 10), "ok", "role="+req.Role)
		// 明文只返回这一次
		writeJSON(w, map[string]any{"id": id, "token": plain})
	}
}

// tokenListHandler 列出 token 元数据（不含哈希/明文）。
func tokenListHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := st.ListTokens(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		type item struct {
			ID         int64    `json:"id"`
			Role       string   `json:"role"`
			Subject    string   `json:"subject"`
			Scopes     []string `json:"scopes"`
			Revoked    bool     `json:"revoked"`
			CreatedTS  int64    `json:"created_ts"`
			ExpiresTS  int64    `json:"expires_ts"`
			UseCount   int64    `json:"use_count"`
			LastUsedTS int64    `json:"last_used_ts"`
		}
		out := make([]item, 0, len(rows))
		for _, t := range rows {
			var sc []string
			if t.Scopes != "" {
				sc = strings.Split(t.Scopes, "|")
			}
			out = append(out, item{ID: t.ID, Role: t.Role, Subject: t.Subject, Scopes: sc,
				Revoked: t.Revoked, CreatedTS: t.CreatedTS, ExpiresTS: t.ExpiresTS,
				UseCount: t.UseCount, LastUsedTS: t.LastUsedTS})
		}
		writeJSON(w, out)
	}
}

// tokenRevokeHandler 吊销 token（仅 admin）。生效即时——下次请求就 401。
func tokenRevokeHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		if err := st.RevokeToken(r.Context(), id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		audit(r, "", "token.revoke", strconv.FormatInt(id, 10), "ok", "")
		writeJSON(w, map[string]any{"ok": true})
	}
}
