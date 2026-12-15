package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// AuditArchiveResult 是一次归档的结果。
type AuditArchiveResult struct {
	Archived int    `json:"archived"`
	File     string `json:"file"`
	LastHash string `json:"last_hash"`
}

// auditArchiveLine 是 JSONL 归档文件里的一行——保留原 id 与链上字段，便于回放校验。
type auditArchiveLine struct {
	ID int64 `json:"id"`
	AuditEntry
	PrevHash string `json:"prev_hash"`
	Hash     string `json:"hash"`
}

func (s *Store) execTx(ctx context.Context, tx *sql.Tx, q string, args ...any) (sql.Result, error) {
	if s.driver == "postgres" {
		q = rebind(q)
	}
	return tx.ExecContext(ctx, q, args...)
}

const sqliteNoDeleteTrigger = `CREATE TRIGGER IF NOT EXISTS audit_log_no_delete BEFORE DELETE ON audit_log
BEGIN SELECT RAISE(ABORT, 'audit_log is append-only'); END;`

// ArchiveAudit 把 at_ts < beforeTS 的审计记录导出到 dir 下的 JSONL 文件，再从热表删掉。
//
//   - 归档文件按被归档的 id 区间命名：audit-<fromID>-<toID>.jsonl
//   - 删除只在事务内临时关掉 append-only 触发器，删完立刻恢复（DDL 也在事务里）
//   - 删掉的最后一条 hash 写进 audit_archive_meta 锚点，VerifyAuditChain 从锚点继续校验
//
// 没有任何可归档的行时返回零值，不产生文件。
func (s *Store) ArchiveAudit(ctx context.Context, beforeTS int64, dir string) (AuditArchiveResult, error) {
	rows, err := s.query(ctx,
		`SELECT id,actor,action,resource,result,COALESCE(meta,''),at_ts,COALESCE(prev_hash,''),COALESCE(hash,''),
		        COALESCE(ip,''),COALESCE(ua,''),COALESCE(request_id,'')
		 FROM audit_log WHERE at_ts < ? ORDER BY id`, beforeTS)
	if err != nil {
		return AuditArchiveResult{}, err
	}
	var lines []auditArchiveLine
	for rows.Next() {
		var l auditArchiveLine
		if err := rows.Scan(&l.ID, &l.Actor, &l.Action, &l.Resource, &l.Result, &l.Meta, &l.AtTS,
			&l.PrevHash, &l.Hash, &l.IP, &l.UA, &l.RequestID); err != nil {
			rows.Close()
			return AuditArchiveResult{}, err
		}
		lines = append(lines, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return AuditArchiveResult{}, err
	}
	rows.Close()
	if len(lines) == 0 {
		return AuditArchiveResult{}, nil
	}

	if dir == "" {
		dir = "audit-archive"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return AuditArchiveResult{}, err
	}
	file := filepath.Join(dir, fmt.Sprintf("audit-%d-%d.jsonl", lines[0].ID, lines[len(lines)-1].ID))
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return AuditArchiveResult{}, err
	}
	enc := json.NewEncoder(f)
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			f.Close()
			return AuditArchiveResult{}, err
		}
	}
	if err := f.Close(); err != nil {
		return AuditArchiveResult{}, err
	}

	last := lines[len(lines)-1]
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AuditArchiveResult{}, err
	}
	defer tx.Rollback()

	switch s.driver {
	case "postgres":
		if _, err := s.execTx(ctx, tx, `ALTER TABLE audit_log DISABLE TRIGGER audit_log_immutable_trg`); err != nil {
			return AuditArchiveResult{}, err
		}
	default:
		if _, err := s.execTx(ctx, tx, `DROP TRIGGER IF EXISTS audit_log_no_delete`); err != nil {
			return AuditArchiveResult{}, err
		}
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM audit_log WHERE at_ts < ?`, beforeTS); err != nil {
		return AuditArchiveResult{}, err
	}
	if _, err := s.execTx(ctx, tx,
		`INSERT INTO audit_archive_meta(id,last_id,last_hash,updated_ts) VALUES(1,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET last_id=excluded.last_id, last_hash=excluded.last_hash, updated_ts=excluded.updated_ts`,
		last.ID, last.Hash, time.Now().Unix()); err != nil {
		return AuditArchiveResult{}, err
	}
	switch s.driver {
	case "postgres":
		if _, err := s.execTx(ctx, tx, `ALTER TABLE audit_log ENABLE TRIGGER audit_log_immutable_trg`); err != nil {
			return AuditArchiveResult{}, err
		}
	default:
		if _, err := s.execTx(ctx, tx, sqliteNoDeleteTrigger); err != nil {
			return AuditArchiveResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AuditArchiveResult{}, err
	}
	return AuditArchiveResult{Archived: len(lines), File: file, LastHash: last.Hash}, nil
}
