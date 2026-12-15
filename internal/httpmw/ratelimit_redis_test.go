package httpmw

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newRedisLimiter(t *testing.T, rate, burst float64) (*RedisLimiter, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewRedisLimiter(client, rate, burst), mr
}

func TestRedisLimiterBurstAndRefill(t *testing.T) {
	l, _ := newRedisLimiter(t, 10, 2)
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	ctx := context.Background()

	if !l.Allow(ctx, "k") || !l.Allow(ctx, "k") {
		t.Fatal("桶容量 2，前两次应放行")
	}
	if l.Allow(ctx, "k") {
		t.Fatal("第三次应被限流")
	}

	now = now.Add(100 * time.Millisecond) // 补 1 个令牌
	if !l.Allow(ctx, "k") {
		t.Fatal("补充令牌后应放行")
	}
	if l.Allow(ctx, "k") {
		t.Fatal("刚用完应再次限流")
	}
}

// 多个 limiter 实例共享同一个 Redis 计数 —— 这就是多副本限流的核心。
func TestRedisLimiterSharedAcrossInstances(t *testing.T) {
	mr := miniredis.RunT(t)
	c1 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	c2 := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer c1.Close()
	defer c2.Close()

	now := time.Unix(0, 0)
	clock := func() time.Time { return now }

	l1 := NewRedisLimiter(c1, 1, 1)
	l2 := NewRedisLimiter(c2, 1, 1)
	l1.now, l2.now = clock, clock

	ctx := context.Background()
	if !l1.Allow(ctx, "same-key") {
		t.Fatal("实例 1 应放行")
	}
	if l2.Allow(ctx, "same-key") {
		t.Fatal("实例 2 应看到实例 1 已消耗令牌，被限流")
	}
}

// Redis 挂掉时限流放行（fail-open）—— 限流是保护不是正确性依赖。
func TestRedisLimiterFailOpen(t *testing.T) {
	l, mr := newRedisLimiter(t, 1, 1)
	mr.Close() // 让 Redis 不可用

	if !l.Allow(context.Background(), "k") {
		t.Fatal("Redis 不可用时应放行（fail-open），而不是把 API 打死")
	}
}
