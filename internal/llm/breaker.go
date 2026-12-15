package llm

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrCircuitOpen 表示模型网关处于熔断状态，请求被快速拒绝。
var ErrCircuitOpen = errors.New("llm: circuit breaker open")

// Breaker 是包在 Completer 外面的熔断器。
//
// 为什么需要：模型供应商抖动时，每次调用都要等满超时（几十秒），
// 上游的 Temporal activity 会被拖住。熔断后直接快速失败，
// 让 runner 走已有的降级路径（返回 Degraded → 转人工），而不是慢慢等。
type Breaker struct {
	inner     Completer
	threshold int
	cooldown  time.Duration
	now       func() time.Time

	mu       sync.Mutex
	failures int
	openedAt time.Time
	open     bool
}

// NewBreaker 构造熔断器。threshold<=0 时不生效（返回 inner）。
func NewBreaker(inner Completer, threshold int, cooldown time.Duration) Completer {
	if inner == nil || threshold <= 0 {
		return inner
	}
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	return &Breaker{inner: inner, threshold: threshold, cooldown: cooldown, now: time.Now}
}

// Complete 实现 Completer。
func (b *Breaker) Complete(ctx context.Context, req Request) (Response, error) {
	b.mu.Lock()
	if b.open {
		// 冷却期已过 → 半开，放一个请求试探
		if b.now().Sub(b.openedAt) < b.cooldown {
			b.mu.Unlock()
			return Response{}, ErrCircuitOpen
		}
		b.open = false
	}
	b.mu.Unlock()

	resp, err := b.inner.Complete(ctx, req)

	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.failures++
		if b.failures >= b.threshold {
			b.open = true
			b.openedAt = b.now()
		}
		return resp, err
	}
	// 成功即清零（半开试探成功 → 完全关闭）
	b.failures = 0
	return resp, nil
}

// State 返回当前状态，供 /healthz 或指标使用：closed / open / half-open。
func (b *Breaker) State() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return "closed"
	}
	if b.now().Sub(b.openedAt) >= b.cooldown {
		return "half-open"
	}
	return "open"
}
