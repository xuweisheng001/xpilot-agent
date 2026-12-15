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
	in := "SN-M1-0001 激光不出光，功率曲线为 0"
	if got := Redact(in); got != in {
		t.Fatalf("普通文本不应被改动: %q", got)
	}
}
