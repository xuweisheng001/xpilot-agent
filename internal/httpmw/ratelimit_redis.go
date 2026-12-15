package httpmw

// Redis 版的令牌桶限流。
//
// 内存版（RateLimiter）的问题是**每个副本各自计数**——部署 3 个 api 副本时，
// 实际允许的速率是配置值的 3 倍。多副本场景必须把计数放到共享存储里。

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// tokenBucketLua 是原子化的令牌桶：读 → 按时间补令牌 → 消耗 → 写回。
// 用 Lua 是为了避免"读-改-写"在并发下竞态（Redis 单线程执行整段脚本）。
const tokenBucketLua = `
local key = KEYS[1]
local rate = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local now_ms = tonumber(ARGV[3])

local data = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(data[1])
local ts = tonumber(data[2])
if tokens == nil then
  tokens = burst
  ts = now_ms
end
local elapsed = (now_ms - ts) / 1000.0
if elapsed < 0 then elapsed = 0 end
tokens = math.min(burst, tokens + elapsed * rate)
local allowed = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
end
redis.call('HSET', key, 'tokens', tostring(tokens), 'ts', tostring(now_ms))
-- key 的过期时间：桶装满后闲置一段时间就该回收
redis.call('PEXPIRE', key, math.ceil((burst / rate) * 2000))
return allowed
`

// RedisLimiter 是基于 Redis 的令牌桶，多副本共享计数。
type RedisLimiter struct {
	client *redis.Client
	rate   float64
	burst  float64
	now    func() time.Time
}

// NewRedisLimiter 构造。rate<=0 时返回 nil（表示不限制）。
func NewRedisLimiter(client *redis.Client, rate, burst float64) *RedisLimiter {
	if client == nil || rate <= 0 {
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	return &RedisLimiter{
		client: client,
		rate:   rate,
		burst:  burst,
		now:    time.Now,
	}
}

// Allow 判断这个 key 这次请求是否放行。
// Redis 出错时**放行**（fail-open）——限流是保护，不是正确性依赖，
// 不能在 Redis 挂掉时把整个 API 打死。
func (l *RedisLimiter) Allow(ctx context.Context, key string) bool {
	if l == nil {
		return true
	}
	allowed, err := l.client.Eval(ctx, tokenBucketLua,
		[]string{"ratelimit:" + key},
		l.rate, l.burst, l.now().UnixMilli()).Int()
	if err != nil {
		return true
	}
	return allowed == 1
}

// Middleware 返回限流中间件。key 规则与内存版一致：Bearer token 优先，其次 RemoteAddr。
func (l *RedisLimiter) Middleware(log *slog.Logger, next http.Handler) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 探针与指标抓取免限流
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		key := r.Header.Get("Authorization")
		if key == "" {
			key = r.RemoteAddr
		}
		if !l.Allow(r.Context(), key) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"rate_limited"}`, http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RedisFromEnv 按 REDIS_ADDR 建客户端；未配置返回 nil。
func RedisFromEnv(getenv func(string) string) *redis.Client {
	addr := getenv("REDIS_ADDR")
	if addr == "" {
		return nil
	}
	return redis.NewClient(&redis.Options{
		Addr:     addr,
		Password: getenv("REDIS_PASSWORD"),
		DB:       0,
	})
}

// EnvRedisLimiter 读 RATE_LIMIT_RPS / RATE_LIMIT_BURST / REDIS_ADDR。
// 返回 nil 表示不启用（或 Redis 不可用）。
func EnvRedisLimiter(getenv func(string) string) *RedisLimiter {
	rps, _ := strconv.ParseFloat(getenv("RATE_LIMIT_RPS"), 64)
	burst, _ := strconv.ParseFloat(getenv("RATE_LIMIT_BURST"), 64)
	if rps <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = rps * 2
	}
	return NewRedisLimiter(RedisFromEnv(getenv), rps, burst)
}
