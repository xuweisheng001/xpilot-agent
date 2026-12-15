package llm

import (
	"context"
	"errors"
	"testing"
	"time"
)

type stubCompleter struct {
	err   error
	model string
	calls int
}

func (s *stubCompleter) Complete(context.Context, Request) (Response, error) {
	s.calls++
	if s.err != nil {
		return Response{}, s.err
	}
	return Response{Content: "ok", Model: s.model}, nil
}

func TestBreakerOpensAfterThreshold(t *testing.T) {
	inner := &stubCompleter{err: errors.New("boom")}
	b := NewBreaker(inner, 2, 30*time.Second).(*Breaker)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }

	// 前两次失败：透传错误，还在闭合态
	for i := 0; i < 2; i++ {
		if _, err := b.Complete(context.Background(), Request{}); !errors.Is(err, inner.err) {
			t.Fatalf("第 %d 次应透传原始错误，实际 %v", i+1, err)
		}
	}
	if b.State() != "open" {
		t.Fatalf("连续 2 次失败后应熔断，实际 %s", b.State())
	}

	// 熔断期间快速失败，不再打到底层
	before := inner.calls
	if _, err := b.Complete(context.Background(), Request{}); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("熔断期间应返回 ErrCircuitOpen，实际 %v", err)
	}
	if inner.calls != before {
		t.Fatal("熔断期间不应调用底层模型")
	}
}

func TestBreakerHalfOpenRecovers(t *testing.T) {
	inner := &stubCompleter{err: errors.New("boom")}
	b := NewBreaker(inner, 1, 10*time.Second).(*Breaker)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }

	_, _ = b.Complete(context.Background(), Request{}) // 触发熔断

	now = now.Add(11 * time.Second) // 冷却期过
	if b.State() != "half-open" {
		t.Fatalf("冷却后应为 half-open，实际 %s", b.State())
	}

	inner.err = nil // 底层恢复
	if _, err := b.Complete(context.Background(), Request{}); err != nil {
		t.Fatalf("半开试探成功应返回 nil，实际 %v", err)
	}
	if b.State() != "closed" {
		t.Fatalf("试探成功应闭合，实际 %s", b.State())
	}
}

func TestBreakerHalfOpenReopensOnFailure(t *testing.T) {
	inner := &stubCompleter{err: errors.New("boom")}
	b := NewBreaker(inner, 1, 10*time.Second).(*Breaker)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }

	_, _ = b.Complete(context.Background(), Request{})
	now = now.Add(11 * time.Second)

	// 仍然是失败 → 重新熔断
	if _, err := b.Complete(context.Background(), Request{}); err == nil {
		t.Fatal("底层仍失败应返回错误")
	}
	if b.State() != "open" {
		t.Fatalf("试探失败应重新熔断，实际 %s", b.State())
	}
}

func TestBreakerDisabled(t *testing.T) {
	inner := &stubCompleter{}
	if got := NewBreaker(inner, 0, time.Second); got != inner {
		t.Fatal("threshold<=0 时应原样返回 inner")
	}
}
