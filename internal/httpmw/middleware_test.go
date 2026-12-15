package httpmw

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRateLimiterBurstAndRefill(t *testing.T) {
	l := NewRateLimiter(10, 2) // 每秒补 10 个，桶容量 2
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }

	if !l.Allow("k") || !l.Allow("k") {
		t.Fatal("桶容量 2，前两次应放行")
	}
	if l.Allow("k") {
		t.Fatal("第三次应被限流")
	}
	// 过 0.1 秒 → 补 1 个令牌
	now = now.Add(100 * time.Millisecond)
	if !l.Allow("k") {
		t.Fatal("补充令牌后应放行")
	}
	if l.Allow("k") {
		t.Fatal("刚用完应再次限流")
	}
}

func TestRateLimiterPerKey(t *testing.T) {
	l := NewRateLimiter(1, 1)
	if !l.Allow("a") {
		t.Fatal("a 应放行")
	}
	if !l.Allow("b") {
		t.Fatal("不同 key 应独立计数")
	}
	if l.Allow("a") {
		t.Fatal("a 已用完")
	}
}

func TestRateLimiterMiddleware(t *testing.T) {
	l := NewRateLimiter(0.001, 1)
	h := l.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// 第一次放行
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/workorders", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("首次应 200，实际 %d", rec.Code)
	}

	// 同 key 第二次 429
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/workorders", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("应被限流 429，实际 %d", rec.Code)
	}

	// /healthz 免限流
	for i := 0; i < 3; i++ {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("healthz 应免限流，实际 %d", rec.Code)
		}
	}
}

func TestTimeout(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	})
	h := Timeout(slow, 50*time.Millisecond)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/slow", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("超时应 503，实际 %d", rec.Code)
	}
}

func TestEnvRateLimiterDisabled(t *testing.T) {
	l := EnvRateLimiter(func(string) string { return "" })
	if l != nil {
		t.Fatal("未配置 RATE_LIMIT_RPS 时应返回 nil（不限制）")
	}
}
