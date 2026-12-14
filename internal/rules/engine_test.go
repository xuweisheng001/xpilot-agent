package rules_test

import (
	"context"
	"testing"

	"xtool/agent-mvp/internal/rules"
)

func engine(t *testing.T) *rules.Engine {
	t.Helper()
	e, err := rules.New()
	if err != nil {
		t.Fatalf("编译规则: %v", err)
	}
	return e
}

func warrantyVars(over map[string]any) map[string]any {
	v := map[string]any{
		"channel":       "authorized_dtc",
		"model":         "M1",
		"category":      "main",
		"receive_ts":    int64(1_700_000_000),
		"now_ts":        int64(1_700_000_000 + 100*86400),
		"consumable":    false,
		"accessory":     false,
		"warranty_days": map[string]map[string]int64{"M1": {"main": 365, "laser_tube": 180, "mirror": 90}},
	}
	for k, val := range over {
		v[k] = val
	}
	return v
}

func TestWarranty_InWarranty(t *testing.T) {
	got, err := engine(t).EvalBool(context.Background(), "warranty", warrantyVars(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !got {
		t.Fatal("授权渠道 + 100 天 + main 365 天，应判保内")
	}
}

func TestWarranty_ExpiredByPart(t *testing.T) {
	// 同一台机器，反射镜只有 90 天，100 天时已过保
	got, err := engine(t).EvalBool(context.Background(), "warranty", warrantyVars(map[string]any{"category": "mirror"}))
	if err != nil {
		t.Fatal(err)
	}
	if got {
		t.Fatal("反射镜 90 天，第 100 天应判保外")
	}
}

func TestWarranty_NonAuthorizedChannel(t *testing.T) {
	got, err := engine(t).EvalBool(context.Background(), "warranty",
		warrantyVars(map[string]any{"channel": "non_authorized_resale"}))
	if err != nil {
		t.Fatal(err)
	}
	if got {
		t.Fatal("非授权渠道不应在保修范围")
	}
}

func TestWarranty_ConsumableAndAccessory(t *testing.T) {
	e := engine(t)
	for _, tc := range []map[string]any{
		{"consumable": true},
		{"accessory": true},
	} {
		got, err := e.EvalBool(context.Background(), "warranty", warrantyVars(tc))
		if err != nil {
			t.Fatal(err)
		}
		if got {
			t.Fatalf("耗材/附件不应保修: %v", tc)
		}
	}
}

func TestShipping_Matrix(t *testing.T) {
	e := engine(t)
	cases := []struct {
		name string
		vars map[string]any
		want string
	}{
		{"care 覆盖全部", map[string]any{"care_bound": true, "has_quality_issue": true, "in_warranty": false, "purchased_in_china_and_exported": false}, "xtool"},
		{"保内质量问题", map[string]any{"care_bound": false, "has_quality_issue": true, "in_warranty": true, "purchased_in_china_and_exported": false}, "xtool"},
		{"中国购买带出国", map[string]any{"care_bound": false, "has_quality_issue": true, "in_warranty": true, "purchased_in_china_and_exported": true}, "customer"},
		{"无质量问题退换", map[string]any{"care_bound": false, "has_quality_issue": false, "in_warranty": true, "purchased_in_china_and_exported": false}, "customer"},
	}
	for _, tc := range cases {
		got, err := e.EvalString(context.Background(), "shipping", tc.vars)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !startsWith(got, tc.want+":") {
			t.Errorf("%s: 期望寄修责任 %s，实际 %s", tc.name, tc.want, got)
		}
	}
}

func startsWith(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}
