package httpmw

import (
	"fmt"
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

func TestRateLimiterSweepsIdleBuckets(t *testing.T) {
	l := NewRateLimiter(10, 10)
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }

	for i := 0; i < 5; i++ {
		l.Allow(fmt.Sprintf("k%d", i))
	}
	if len(l.buckets) != 5 {
		t.Fatalf("应有 5 个桶，实际 %d", len(l.buckets))
	}

	// 11 分钟后：全部桶都超过 idleTTL，下一次 Allow 会触发清扫
	now = now.Add(11 * time.Minute)
	l.Allow("fresh")
	if _, stale := l.buckets["k0"]; stale {
		t.Fatal("空闲超过 idleTTL 的桶应被清理")
	}
	if len(l.buckets) != 1 {
		t.Fatalf("清扫后应只剩 1 个桶，实际 %d", len(l.buckets))
	}
}

func TestEnvRateLimiterDisabled(t *testing.T) {
	l := EnvRateLimiter(func(string) string { return "" })
	if l != nil {
		t.Fatal("未配置 RATE_LIMIT_RPS 时应返回 nil（不限制）")
	}
}

// 超时中间件必须把 deadline 传给 handler（这样下游调用能感知并取消）。
func TestTimeoutPropagatesDeadline(t *testing.T) {
	var hasDeadline bool
	h := Timeout(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasDeadline = r.Context().Deadline()
	}), 2*time.Second)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if !hasDeadline {
		t.Fatal("handler 的 ctx 应带 deadline")
	}
}

func TestBulkhead(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	h := Bulkhead(1, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(entered)
			<-release
		}
		w.WriteHeader(http.StatusOK)
	}))

	// 第一个请求占住唯一的槽位
	go h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/slow", nil))
	<-entered

	// 第二个请求应立刻 503
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/workorders", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("舱壁打满应 503，实际 %d", rec.Code)
	}

	// 探针不占舱壁
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz 应免舱壁，实际 %d", rec.Code)
	}

	close(release)
}

func TestSecurityHeaders(t *testing.T) {
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))

	for _, k := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Content-Security-Policy"} {
		if rec.Header().Get(k) == "" {
			t.Errorf("缺少安全头 %s", k)
		}
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Error("明文请求不应加 HSTS")
	}

	// 反代终止 TLS 时：X-Forwarded-Proto=https → 加 HSTS
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("X-Forwarded-Proto=https 时应加 HSTS")
	}
}
