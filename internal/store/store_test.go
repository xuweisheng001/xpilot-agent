package store_test

import (
	"context"
	"path/filepath"
	"testing"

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
