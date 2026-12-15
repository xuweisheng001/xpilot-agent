package tracing

import (
	"log/slog"

	tempostel "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
)

// TemporalInterceptor 返回 Temporal SDK 的 OTel 拦截器：
// 把 client 调用 / worker 执行挂到当前 span 下，并通过 header 把 trace 上下文
// 传进 workflow 与 activity。构造失败返回 nil（调用方跳过）。
func TemporalInterceptor(log *slog.Logger) interceptor.Interceptor {
	ti, err := tempostel.NewTracingInterceptor(tempostel.TracerOptions{})
	if err != nil {
		if log != nil {
			log.Warn("temporal tracing interceptor disabled", "err", err)
		}
		return nil
	}
	return ti
}
