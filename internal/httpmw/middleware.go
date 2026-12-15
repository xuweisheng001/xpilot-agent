// Package httpmw 是 API 层的最小中间件：限流、请求超时。
//
// 生产化要解决的是"单点可以被一个客户端打满"——没有限流时，一个脚本
// 就能把 worker 的 Temporal 和模型预算吃光。
package httpmw

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"xtool/agent-mvp/internal/metrics"
)

// ---- 限流：按 key 的令牌桶 ----

type bucket struct {
	tokens float64
	last   time.Time
}

// RateLimiter 是按 key 的令牌桶。key 取 Authorization 头或用 client IP。
type RateLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*bucket
	rate      float64 // 每秒补充多少 token
	burst     float64 // 桶容量（允许的突发）
	now       func() time.Time
	lastSweep time.Time
}

// 空闲桶的回收条件：超过 idleTTL 没被访问过的 key 会被清掉。
// 不清理的话，长期运行后 map 会随 key 数无限增长（每个不同 token/IP 一条）。
const (
	bucketIdleTTL  = 10 * time.Minute
	bucketSweepGap = time.Minute
)

// NewRateLimiter 构造限流器。rate/ burst 为 0 时返回 nil（表示不限制）。
func NewRateLimiter(rate, burst float64) *RateLimiter {
	if rate <= 0 {
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	return &RateLimiter{
		buckets: map[string]*bucket{},
		rate:    rate,
		burst:   burst,
		now:     time.Now,
	}
}

// Allow 消耗一个令牌；返回 false 表示应拒绝（429）。
func (l *RateLimiter) Allow(key string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	if l.lastSweep.IsZero() {
		l.lastSweep = now
	}
	// 定期清扫：只在有请求时顺带做，不需要额外 goroutine
	if now.Sub(l.lastSweep) >= bucketSweepGap {
		l.lastSweep = now
		for k, bb := range l.buckets {
			if now.Sub(bb.last) > bucketIdleTTL {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	// 补充令牌
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// Middleware 返回限流中间件。key 优先用 Bearer token，其次 RemoteAddr。
func (l *RateLimiter) Middleware(next http.Handler) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 探针必须免限流：k8s 探活频率固定，限流会导致容器被误杀
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		key := r.Header.Get("Authorization")
		if key == "" {
			key = r.RemoteAddr
		}
		if !l.Allow(key) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"rate_limited"}`, http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// EnvRateLimiter 从环境变量读限流配置：RATE_LIMIT_RPS / RATE_LIMIT_BURST。
func EnvRateLimiter(getenv func(string) string) *RateLimiter {
	rps, _ := strconv.ParseFloat(getenv("RATE_LIMIT_RPS"), 64)
	burst, _ := strconv.ParseFloat(getenv("RATE_LIMIT_BURST"), 64)
	if rps <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = rps * 2
	}
	return NewRateLimiter(rps, burst)
}

// Timeout 给整个 handler 包一层请求超时：超时返回 503。
func Timeout(h http.Handler, d time.Duration) http.Handler {
	if d <= 0 {
		return h
	}
	return http.TimeoutHandler(h, d, `{"error":"request_timeout"}`)
}

// normalizePath 把路径里的 ID 段替换成 {id}，避免指标 label 基数爆炸。
// 例：/workorders/CASE-20261215-081810.013 → /workorders/{id}
func normalizePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if looksLikeID(s) {
			segs[i] = "{id}"
		}
	}
	return strings.Join(segs, "/")
}

func looksLikeID(s string) bool {
	if s == "" {
		return false
	}
	hasDigit := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			hasDigit = true
			break
		}
	}
	// 数字段，或"长度≥6 且含数字"的混合串（如 CASE-2026...、uuid 片段）
	return hasDigit && (len(s) >= 6 || allDigits(s))
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// shouldLog 按 request id 的哈希做确定性抽样。
func shouldLog(id string, sampleRate float64) bool {
	if sampleRate >= 1 {
		return true
	}
	if sampleRate <= 0 {
		return false
	}
	var h uint32 = 2166136261
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return float64(h%1000)/1000.0 < sampleRate
}

// ---- 可观测：访问日志 + 指标 + 请求 ID ----

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

type requestIDKey struct{}

// RequestID 取出 Instrument 生成的 request id（没走中间件时返回空串）。
func RequestID(r *http.Request) string {
	if v, ok := r.Context().Value(requestIDKey{}).(string); ok {
		return v
	}
	return ""
}

// Instrument 记录每个请求的指标与结构化访问日志，并返回 X-Request-Id。
//
// 全量记录（采样率 1.0）。需要采样时用 InstrumentWithSampling。
//
// 指标 label 用 r.Pattern（Go 1.22+ 的路由模板，如 "GET /workorders/{no}"），
// 而不是原始路径——原始路径含 case_no，会把指标基数打爆。
func Instrument(m *metrics.Metrics, log *slog.Logger, next http.Handler) http.Handler {
	return InstrumentWithSampling(m, log, 1.0, next)
}

// InstrumentWithSampling 按 sampleRate 抽样输出访问日志（0~1）。
//
// 指标始终全量记录；只有访问日志抽样——高 QPS 时日志量是大头。
// 采样基于 request id 的哈希，结果稳定可复现（同一个 id 永远同样结果）。
func InstrumentWithSampling(m *metrics.Metrics, log *slog.Logger, sampleRate float64, next http.Handler) http.Handler {
	if sampleRate < 0 {
		sampleRate = 0
	}
	if sampleRate > 1 {
		sampleRate = 1
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.NewString()
		w.Header().Set("X-Request-Id", id)

		// 把 request id 放进 ctx：handler 可以带到 workflow 输入里，
		// 之后 activity 日志都带上 trace_id → 能从工单反查请求。
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))

		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		dur := time.Since(start)

		// r.Pattern 由 ServeMux 设置，但中间件链里的 r.WithContext 会拷贝请求，
		// 外层中间件拿不到（实测 compose 里 label 变成了含 case_no 的原始路径）。
		// 兜底做一个归一化：把看起来像 ID 的段替换掉，避免基数爆炸。
		pattern := r.Pattern
		if pattern == "" {
			pattern = r.Method + " " + normalizePath(r.URL.Path)
		}
		labels := map[string]string{
			"method": r.Method,
			"path":   pattern,
			"status": strconv.Itoa(rec.status),
		}
		if m != nil {
			m.Inc("http_requests_total", labels)
			m.Observe("http_request_duration_seconds",
				dur.Seconds(), map[string]string{"method": r.Method, "path": pattern})
		}
		if log != nil && shouldLog(id, sampleRate) {
			// 访问日志按状态码分级：5xx error、4xx warn、其余 info
			logFn := log.Info
			switch {
			case rec.status >= 500:
				logFn = log.Error
			case rec.status >= 400:
				logFn = log.Warn
			}
			logFn("http_request",
				"request_id", id, "method", r.Method, "path", r.URL.Path,
				"status", rec.status, "dur_ms", dur.Milliseconds())
		}
	})
}

// ---- 并发舱壁（bulkhead） ----

// Bulkhead 限制同时在处理的请求数：满了直接 503，而不是让请求无限堆积。
//
// 和限流（速率）的区别：限流管"每秒多少"，舱壁管"同时多少"。
// 慢请求占满 goroutine 时，两者都需要。
// /healthz 与 /metrics 不占舱壁——否则打满时探针失败会被 k8s 重启。
func Bulkhead(max int, next http.Handler) http.Handler {
	if max <= 0 {
		return next
	}
	sem := make(chan struct{}, max)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			next.ServeHTTP(w, r)
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"too_many_inflight"}`, http.StatusServiceUnavailable)
		}
	})
}

// ---- 安全响应头 ----

// SecurityHeaders 给所有响应加基础安全头。
//
// CSP 设成 default-src 'none'：这是个 JSON API，不需要加载任何资源。
// HSTS 只在 TLS 下加（直连或 X-Forwarded-Proto=https），明文请求上加它无效且会误导。
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'")
		h.Set("Cache-Control", "no-store")
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}
