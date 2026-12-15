package store

import (
	"context"
	"time"
)

// APIToken 是运行时签发的 API token 记录（只存哈希，不存明文）。
type APIToken struct {
	ID         int64
	TokenHash  string
	Role       string
	Subject    string
	Scopes     string // "|" 分隔的 S/N 列表；空 = 不限
	ExpiresTS  int64  // 0 = 不过期
	Revoked    bool
	CreatedTS  int64
	UseCount   int64
	LastUsedTS int64
}

// CreateToken 写入一条 token 记录，返回自增 ID。
func (s *Store) CreateToken(ctx context.Context, t APIToken) (int64, error) {
	if t.CreatedTS == 0 {
		t.CreatedTS = time.Now().Unix()
	}
	res, err := s.exec(ctx,
		`INSERT INTO api_tokens(token_hash,role,subject,scopes,expires_ts,revoked,created_ts)
		 VALUES(?,?,?,?,?,?,?)`,
		t.TokenHash, t.Role, t.Subject, t.Scopes, t.ExpiresTS, boolInt(t.Revoked), t.CreatedTS)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// LookupToken 按哈希查 token（包含已吊销的记录，由调用方判断 Revoked）。
func (s *Store) LookupToken(ctx context.Context, hash string) (APIToken, bool, error) {
	var t APIToken
	var revoked int
	err := s.queryRow(ctx,
		`SELECT id,token_hash,role,subject,scopes,expires_ts,revoked,created_ts,use_count,last_used_ts
		 FROM api_tokens WHERE token_hash=?`, hash).
		Scan(&t.ID, &t.TokenHash, &t.Role, &t.Subject, &t.Scopes, &t.ExpiresTS, &revoked, &t.CreatedTS, &t.UseCount, &t.LastUsedTS)
	if err != nil {
		return APIToken{}, false, nil
	}
	t.Revoked = revoked == 1
	return t, true, nil
}

// ListTokens 列出全部 token 记录（按创建时间倒序）。
func (s *Store) ListTokens(ctx context.Context) ([]APIToken, error) {
	rows, err := s.query(ctx,
		`SELECT id,token_hash,role,subject,scopes,expires_ts,revoked,created_ts,use_count,last_used_ts
		 FROM api_tokens ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []APIToken
	for rows.Next() {
		var t APIToken
		var revoked int
		if err := rows.Scan(&t.ID, &t.TokenHash, &t.Role, &t.Subject, &t.Scopes, &t.ExpiresTS, &revoked, &t.CreatedTS, &t.UseCount, &t.LastUsedTS); err != nil {
			return nil, err
		}
		t.Revoked = revoked == 1
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken 吊销指定 id 的 token。
func (s *Store) RevokeToken(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `UPDATE api_tokens SET revoked=1 WHERE id=?`, id)
	return err
}

// TouchToken 记录一次成功使用（调用次数 +1，更新最近使用时间）。
func (s *Store) TouchToken(ctx context.Context, id int64) error {
	_, err := s.exec(ctx,
		`UPDATE api_tokens SET use_count=use_count+1, last_used_ts=? WHERE id=?`,
		time.Now().Unix(), id)
	return err
}
