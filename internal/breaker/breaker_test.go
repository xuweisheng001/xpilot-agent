package breaker

import (
	"errors"
	"testing"
	"time"
)

func TestBreakerOpensAndHalfOpens(t *testing.T) {
	b := New(2, 10*time.Second)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }

	if !b.Allow() {
		t.Fatal("初始应放行")
	}
	b.Record(errors.New("e1"))
	b.Record(errors.New("e2"))
	if b.Allow() {
		t.Fatal("连续 2 次失败后应熔断")
	}
	if b.State() != "open" {
		t.Fatalf("状态应为 open，实际 %s", b.State())
	}

	now = now.Add(11 * time.Second)
	if b.State() != "half-open" {
		t.Fatalf("冷却后应为 half-open，实际 %s", b.State())
	}
	if !b.Allow() {
		t.Fatal("半开应放行一次试探")
	}
	b.Record(nil) // 试探成功
	if b.State() != "closed" {
		t.Fatalf("试探成功应闭合，实际 %s", b.State())
	}
}

func TestBreakerSuccessResets(t *testing.T) {
	b := New(2, time.Second)
	b.Record(errors.New("e1"))
	b.Record(nil)
	b.Record(errors.New("e2"))
	if !b.Allow() {
		t.Fatal("成功会清零失败计数，不应熔断")
	}
}

func TestBreakerDisabled(t *testing.T) {
	b := New(0, time.Second)
	b.Record(errors.New("e"))
	if !b.Allow() || b.State() != "disabled" {
		t.Fatal("threshold<=0 应永远放行")
	}
}
