package cost

import "testing"

func TestPriceFor(t *testing.T) {
	if p := PriceFor("qwen-turbo"); p != ModelPrices["qwen-turbo"] {
		t.Fatalf("已知模型应取覆盖价目，实际 %+v", p)
	}
	if p := PriceFor(""); p != DefaultPrices {
		t.Fatalf("空模型应回退 DefaultPrices，实际 %+v", p)
	}
	if p := PriceFor("unknown-model"); p != DefaultPrices {
		t.Fatalf("未知模型应回退 DefaultPrices，实际 %+v", p)
	}
}

// 按模型价目：同样 token 数，贵模型成本高于便宜模型；合计等于两者之和。
func TestAggregateUsesModelPrices(t *testing.T) {
	rep := Aggregate([]Entry{
		{CaseNo: "C1", Agent: "diag", Model: "qwen-plus", Prompt: 1_000_000, Complete: 1_000_000},
		{CaseNo: "C1", Agent: "diag", Model: "qwen-turbo", Prompt: 1_000_000, Complete: 1_000_000},
	})
	plus := ModelPrices["qwen-plus"]
	turbo := ModelPrices["qwen-turbo"]
	want := (plus.InPerM + plus.OutPerM) + (turbo.InPerM + turbo.OutPerM)
	if diff := rep.Total.Cost - want; diff > 1e-6 || diff < -1e-6 {
		t.Fatalf("合计应为 %v（按模型取价），实际 %v", want, rep.Total.Cost)
	}
	if rep.Total.Cost <= 2*DefaultPrices.InPerM {
		t.Fatalf("qwen-plus 应比默认价贵: %v", rep.Total.Cost)
	}
}

// 空模型（老账目/评测聚合）走 DefaultPrices，不报错。
func TestAggregateFallsBackToDefaultPrices(t *testing.T) {
	rep := Aggregate([]Entry{{CaseNo: "C1", Agent: "diag", Prompt: 1_000_000}})
	if diff := rep.Total.Cost - DefaultPrices.InPerM; diff > 1e-6 || diff < -1e-6 {
		t.Fatalf("空模型应按 DefaultPrices: %v vs %v", rep.Total.Cost, DefaultPrices.InPerM)
	}
}
