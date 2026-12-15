package store_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xtool/agent-mvp/internal/encrypt"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/store"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatalf("打开数据库: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// 备件种子必须来自 model.KnownParts（诊断 prompt 与 BOM 校验用的是同一份），
// 否则会出现"prompt 说有这个 SKU，库里查不到"，模型给出的备件被静默丢弃。
func TestSeedMatchesCatalog(t *testing.T) {
	s := open(t)

	for _, want := range model.KnownParts {
		got, ok, err := s.Part(context.Background(), want.SKU)
		if err != nil {
			t.Fatalf("查 %s: %v", want.SKU, err)
		}
		if !ok {
			t.Errorf("备件 %s 在库里不存在，但它在 model.KnownParts 里", want.SKU)
			continue
		}
		if got.Name != want.Name || got.Category != want.Category || got.UnitPrice != want.UnitPrice {
			t.Errorf("备件 %s 与目录不一致: 库内 %+v / 目录 %+v", want.SKU, got, want)
		}
		if got.Consumable != want.Consumable || got.Accessory != want.Accessory {
			t.Errorf("备件 %s 的耗材/附件标记与目录不一致", want.SKU)
		}
	}
}

// BOM 校验依赖"库里没有就查不到"这个语义，这里显式钉住。
func TestUnknownPartIsReportedMissing(t *testing.T) {
	s := open(t)
	if _, ok, err := s.Part(context.Background(), "NOT_IN_BOM"); err != nil || ok {
		t.Fatalf("不存在的 SKU 应返回 ok=false, err=nil；实际 ok=%v err=%v", ok, err)
	}
}

// 设备与保修矩阵的种子必须存在，否则整条链路跑不起来。
func TestSeedHasDevicesAndWarranty(t *testing.T) {
	s := open(t)

	dev, err := s.Device(context.Background(), "SN-M1-0001")
	if err != nil {
		t.Fatalf("读设备: %v", err)
	}
	if dev.Model != "M1" || dev.PurchaseChannel != "authorized_dtc" {
		t.Errorf("设备档案与预期不符: %+v", dev)
	}

	days, ok, err := s.WarrantyDays(context.Background(), "M1", "laser_tube")
	if err != nil || !ok {
		t.Fatalf("激光管保修天数缺失: ok=%v err=%v", ok, err)
	}
	if days != 180 {
		t.Errorf("M1 激光管应为 180 天，实际 %d", days)
	}

	// 同一机型不同部件保修期必须不同（颗粒化判定的前提）
	mainDays, ok, _ := s.WarrantyDays(context.Background(), "M1", "main")
	if !ok || mainDays == days {
		t.Errorf("main 与 laser_tube 应分级，实际 main=%d laser_tube=%d", mainDays, days)
	}
}

// ctx 取消后查询应立即失败 —— 证明 deadline/取消真的传到了数据库层。
func TestContextCancelledStopsQuery(t *testing.T) {
	s := open(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.Device(ctx, "SN-M1-0001"); err == nil {
		t.Fatal("已取消的 ctx 下查询应报错")
	}
	if _, err := s.ListAudits(ctx, 10); err == nil {
		t.Fatal("ListAudits 应尊重 ctx 取消")
	}
}

// 审计不可篡改：append-only 触发器拒绝 UPDATE/DELETE；哈希链能发现被改过的记录。
func TestAuditAppendOnlyAndChain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if err := s.AddAudit(ctx, store.AuditEntry{Actor: "a", Action: "act", Resource: "r", Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.VerifyAuditChain(ctx); err != nil || n != 0 {
		t.Fatalf("哈希链应完整，实际 n=%d err=%v", n, err)
	}

	// 用独立连接直接改库：触发器必须拒绝
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE audit_log SET result='tampered' WHERE id=1`); err == nil {
		t.Fatal("UPDATE 应被 append-only 触发器拒绝")
	}
	if _, err := db.Exec(`DELETE FROM audit_log WHERE id=1`); err == nil {
		t.Fatal("DELETE 应被 append-only 触发器拒绝")
	}

	// 绕过触发器（drop trigger）篡改一条 → 哈希链应发现第 2 行不对
	if _, err := db.Exec(`DROP TRIGGER audit_log_no_update`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE audit_log SET result='tampered' WHERE id=2`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.VerifyAuditChain(ctx); err != nil || n != 2 {
		t.Fatalf("应检测到第 2 行被篡改，实际 n=%d err=%v", n, err)
	}
}

func TestTokensCRUD(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	id, err := s.CreateToken(ctx, store.APIToken{TokenHash: "h1", Role: "viewer", Subject: "bob", Scopes: "SN-1|SN-2", ExpiresTS: 0})
	if err != nil || id == 0 {
		t.Fatalf("CreateToken: id=%d err=%v", id, err)
	}
	rec, ok, err := s.LookupToken(ctx, "h1")
	if err != nil || !ok || rec.Role != "viewer" || rec.Subject != "bob" || rec.Scopes != "SN-1|SN-2" || rec.Revoked {
		t.Fatalf("LookupToken 不对: %+v ok=%v err=%v", rec, ok, err)
	}
	if _, ok, _ := s.LookupToken(ctx, "nope"); ok {
		t.Fatal("不存在的 hash 应返回 ok=false")
	}
	if err := s.RevokeToken(ctx, id); err != nil {
		t.Fatal(err)
	}
	rec, _, _ = s.LookupToken(ctx, "h1")
	if !rec.Revoked {
		t.Fatal("吊销后 Revoked 应为 true")
	}
	if err := s.TouchToken(ctx, id); err != nil {
		t.Fatal(err)
	}
	rec, _, _ = s.LookupToken(ctx, "h1")
	if rec.UseCount != 1 || rec.LastUsedTS == 0 {
		t.Fatalf("TouchToken 后应有使用统计: %+v", rec)
	}
	rows, err := s.ListTokens(ctx)
	if err != nil || len(rows) != 1 || rows[0].UseCount != 1 {
		t.Fatalf("ListTokens: %v len=%d", err, len(rows))
	}
}

// 列级加密：description/resolution 落库是密文，读出来恢复明文。
func TestCaseMemoryEncryptedAtRest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "enc.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	box, err := encrypt.New("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	encrypt.SetDefault(box)
	defer encrypt.SetDefault(nil)

	ctx := context.Background()
	plain := "张三 电话13800138000 收件地址朝阳区"
	if err := s.SaveCaseMemory(ctx, store.CaseMemory{
		CaseNo: "C-ENC", SN: "SN-M1-0001", Model: "M1", FaultCode: "X",
		Description: plain, Resolution: "更换 PSU",
	}); err != nil {
		t.Fatal(err)
	}

	// 直接读库：应是密文，不含明文
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var raw string
	if err := db.QueryRow(`SELECT description FROM case_memory WHERE case_no='C-ENC'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(raw, "enc:v1:") || strings.Contains(raw, "张三") {
		t.Fatalf("落库应是密文: %q", raw)
	}

	// 通过 store 读：应解密回明文
	rows, err := s.ListCaseMemory(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Description != plain {
		t.Fatalf("读出来应恢复明文: %+v", rows)
	}
}

// 审计归档：旧行导出 JSONL 并从热表删除，哈希链从锚点继续校验，删完触发器恢复。
func TestAuditArchiveAndRetention(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "arch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	base := time.Now().Unix()
	for i := 0; i < 5; i++ {
		if err := s.AddAudit(ctx, store.AuditEntry{
			Actor: "a", Action: "act", Resource: "r", Result: "ok",
			AtTS: base - int64(10-i)*1000, // 最早在前
		}); err != nil {
			t.Fatal(err)
		}
	}
	// cutoff 落在第 3 条（base-8000）与第 4 条（base-7000）之间 → 归档前 3 条
	res, err := s.ArchiveAudit(ctx, base-7500, filepath.Join(dir, "archive"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Archived != 3 {
		t.Fatalf("应归档 3 条，实际 %d", res.Archived)
	}
	data, err := os.ReadFile(res.File)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.TrimSpace(string(data)), "\n") + 1; n != 3 {
		t.Fatalf("归档文件应 3 行，实际 %d: %s", n, data)
	}
	left, err := s.ListAudits(ctx, 10)
	if err != nil || len(left) != 2 {
		t.Fatalf("热表应剩 2 条，实际 %d err=%v", len(left), err)
	}
	if n, err := s.VerifyAuditChain(ctx); err != nil || n != 0 {
		t.Fatalf("归档后哈希链应仍校验通过，实际 n=%d err=%v", n, err)
	}
	// 重复归档同一切点 → 0 条
	if res2, err := s.ArchiveAudit(ctx, base-7500, filepath.Join(dir, "archive")); err != nil || res2.Archived != 0 {
		t.Fatalf("重复归档应为 0 条，实际 %+v err=%v", res2, err)
	}
	// 触发器已恢复：DELETE 仍被拒
	db, err := sql.Open("sqlite", filepath.Join(dir, "arch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM audit_log`); err == nil {
		t.Fatal("归档后 DELETE 仍应被 append-only 触发器拒绝")
	}
}
