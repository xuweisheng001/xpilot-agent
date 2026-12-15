package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"xtool/agent-mvp/internal/metrics"
)

func TestFallbackUsesSecondWhenFirstFails(t *testing.T) {
	bad := &stubCompleter{err: errors.New("primary down")}
	good := &stubCompleter{}
	f := NewFallback(bad, good)

	resp, err := f.Complete(context.Background(), Request{})
	if err != nil {
		t.Fatalf("降级后应成功: %v", err)
	}
	if resp.Content != "ok" {
		t.Fatalf("应来自第二个 completer，实际 %q", resp.Content)
	}
	if bad.calls != 1 || good.calls != 1 {
		t.Fatalf("调用次数不对: bad=%d good=%d", bad.calls, good.calls)
	}
}

func TestFallbackAllFail(t *testing.T) {
	a := &stubCompleter{err: errors.New("a")}
	b := &stubCompleter{err: errors.New("b")}
	if _, err := NewFallback(a, b).Complete(context.Background(), Request{}); err == nil {
		t.Fatal("全部失败应返回错误")
	}
}

func TestFallbackSingle(t *testing.T) {
	a := &stubCompleter{}
	if NewFallback(a) != a {
		t.Fatal("只有一个时应原样返回")
	}
	if NewFallback(nil, nil) != nil {
		t.Fatal("全 nil 应返回 nil")
	}
}

func TestWithModelClonesClient(t *testing.T) {
	c := &Client{Model: "big"}
	c2 := c.WithModel("small")
	if c.Model != "big" || c2.Model != "small" {
		t.Fatalf("WithModel 应返回副本，不修改原 client: %q %q", c.Model, c2.Model)
	}
}

// 降级命中要记指标（按实际应答的模型）；主模型直接成功时不该记。
func TestFallbackRecordsMetric(t *testing.T) {
	old := metrics.Default
	defer func() { metrics.Default = old }()
	metrics.Default = metrics.New()

	bad := &stubCompleter{err: errors.New("primary down")}
	good := &stubCompleter{model: "qwen-turbo"}
	f := NewFallback(bad, good)
	if _, err := f.Complete(context.Background(), Request{}); err != nil {
		t.Fatal(err)
	}
	s := metrics.Default.Snapshot()
	if s[`llm_fallback_total{model="qwen-turbo"}`] != 1 {
		t.Fatalf("降级命中应记 llm_fallback_total{model=qwen-turbo}，实际 %v", s)
	}

	// 主模型成功 → 不记
	metrics.Default = metrics.New()
	ok := &stubCompleter{model: "qwen-plus"}
	if _, err := NewFallback(ok, good).Complete(context.Background(), Request{}); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Default.Snapshot()[`llm_fallback_total{model="qwen-plus"}`]; got != 0 {
		t.Fatalf("主模型成功不应记 fallback 指标: %v", got)
	}
}

// 熔断器包在每个 provider 内层：主模型熔断后 fallback 仍可用。
func TestPerProviderBreakersFallbackStillWorks(t *testing.T) {
	primary := NewBreaker(&stubCompleter{err: errors.New("down")}, 1, time.Hour)
	fallback := NewBreaker(&stubCompleter{model: "qwen-turbo"}, 1, time.Hour)
	chain := NewFallback(primary, fallback)

	for i := 0; i < 2; i++ {
		resp, err := chain.Complete(context.Background(), Request{})
		if err != nil {
			t.Fatalf("第 %d 次应降级成功: %v", i+1, err)
		}
		if resp.Model != "qwen-turbo" {
			t.Fatalf("应由 fallback 应答，实际 %q", resp.Model)
		}
	}
	if primary.(*Breaker).State() != "open" {
		t.Fatalf("主模型熔断器应已打开，实际 %s", primary.(*Breaker).State())
	}
}
