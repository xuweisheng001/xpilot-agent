package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"xtool/agent-mvp/internal/secret"
	"xtool/agent-mvp/internal/store"
)

// auditArchiveHandler 把超过保留期的审计记录归档到文件并从热表搬走（仅 admin）。
//
//	POST /admin/audit/archive {"before_days":180}
//
// 不给 before_days 时读 AUDIT_RETENTION_DAYS（缺省 180）。
// 归档目录读 AUDIT_ARCHIVE_DIR（缺省 audit-archive）。
func auditArchiveHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			BeforeDays int `json:"before_days"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req) // body 可为空
		days := req.BeforeDays
		if days <= 0 {
			if v := secret.String("AUDIT_RETENTION_DAYS"); v != "" {
				days, _ = strconv.Atoi(v)
			}
		}
		if days <= 0 {
			days = 180
		}
		before := time.Now().AddDate(0, 0, -days).Unix()
		res, err := st.ArchiveAudit(r.Context(), before, secret.String("AUDIT_ARCHIVE_DIR"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		audit(r, "", "audit.archive", res.File, "ok", fmt.Sprintf("archived=%d", res.Archived))
		writeJSON(w, res)
	}
}
