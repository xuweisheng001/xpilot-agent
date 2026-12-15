// Package breaker 是通用的熔断器（不依赖具体客户端）。
//
// llm.Breaker 是专给模型网关用的；这个版本给 Temporal 客户端等下游用：
// 连续失败达到阈值后快速失败，避免每个请求都等满超时。
package breaker

import (
	"errors"
	"sync"
	"time"
)

// ErrOpen 表示熔断中。
var ErrOpen = errors.New("breaker: circuit open")

// Breaker 是并发安全的熔断器。
type Breaker struct {
	threshold int
	cooldown  time.Duration
	now       func() time.Time

	mu       sync.Mutex
	failures int
	openedAt time.Time
	open     bool
}

// New 构造。threshold<=0 时返回一个永远放行的-breaker（用 Allow 恒 true）。
func New(threshold int, cooldown time.Duration) *Breaker {
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	return &Breaker{threshold: threshold, cooldown: cooldown, now: time.Now}
}

// Allow 判断是否放行。熔断中返回 false。
func (b *Breaker) Allow() bool {
	if b == nil || b.threshold <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return true
	}
	if b.now().Sub(b.openedAt) < b.cooldown {
		return false
	}
	b.open = false // 半开：放一次试探
	return true
}

// Record 记录一次结果：err==nil 清零失败计数，否则累计并在达阈值时打开。
func (b *Breaker) Record(err error) {
	if b == nil || b.threshold <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		b.failures = 0
		return
	}
	b.failures++
	if b.failures >= b.threshold {
		b.open = true
		b.openedAt = b.now()
	}
}

// State 返回 closed / open / half-open。
func (b *Breaker) State() string {
	if b == nil || b.threshold <= 0 {
		return "disabled"
	}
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
