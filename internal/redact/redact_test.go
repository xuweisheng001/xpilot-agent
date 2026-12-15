package redact

import "testing"

func TestRedact(t *testing.T) {
	in := "联系我 zhangsan@example.com 或 +86 138-0013-8000，激光不出光"
	out := Redact(in)
	if out != "联系我 [EMAIL] 或 [PHONE]，激光不出光" {
		t.Fatalf("脱敏结果不对: %q", out)
	}
	if !HasPII(in) {
		t.Fatal("原文本应判定含 PII")
	}
	if HasPII(out) {
		t.Fatal("脱敏后不应再含 PII")
	}
}

func TestRedactKeepsNormalText(t *testing.T) {
	in := "激光不出光，功率曲线为 0"
	if got := Redact(in); got != in {
		t.Fatalf("普通文本不应被改动: %q", got)
	}
}

func TestRedactExtendedPatterns(t *testing.T) {
	cases := map[string]string{
		"设备 SN-M1-0001 报修":               "设备 [SN] 报修",
		"广东省深圳市南山区科技园路1号":                "[ADDR]",
		"ship to 123 Main Street please": "ship to [ADDR] please",
		"姓名：张三 电话 13800138000":           "姓名:[NAME] 电话 [PHONE]",
		"收件人: John":                      "收件人:[NAME]",
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, 期望 %q", in, got, want)
		}
	}
	// 幂等
	if got := Redact("[SN] [ADDR] [PHONE]"); got != "[SN] [ADDR] [PHONE]" {
		t.Errorf("已脱敏文本再脱敏应不变: %q", got)
	}
}
