// Package tracing 是 OpenTelemetry 的接入层。
//
// 之前只有 request_id（字符串）串日志——那不是分布式 trace：
// 跨 Temporl/跨服务时上下文会断。这里用 W3C traceparent 做真正的 span 传播。
//
// 配置：
//
//	OTEL_EXPORTER_OTLP_ENDPOINT=host:port   OTLP gRPC 导出（生产）
//	OTEL_TRACE_STDOUT=1                     打到 stdout（本地调试）
//	都没设                                   只建 span 不导出（默认，零开销）
package tracing

import (
	"context"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Setup 初始化全局 TracerProvider 与 W3C 传播器，返回 shutdown 函数。
func Setup(ctx context.Context, serviceName string) (func(context.Context) error, error) {
	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(resource.NewSchemaless(
			attribute.String("service.name", serviceName),
		)),
	}

	var shutdown []func(context.Context) error

	if ep := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); ep != "" {
		ep = strings.TrimPrefix(strings.TrimPrefix(ep, "http://"), "https://")
		ep = strings.TrimSuffix(ep, "/")
		exp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpoint(ep), otlptracegrpc.WithInsecure())
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdktrace.WithBatcher(exp))
		shutdown = append(shutdown, exp.Shutdown)
	} else if os.Getenv("OTEL_TRACE_STDOUT") == "1" {
		exp, err := stdouttrace.New()
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdktrace.WithBatcher(exp))
		shutdown = append(shutdown, exp.Shutdown)
	}

	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))

	return func(ctx context.Context) error {
		var firstErr error
		for _, fn := range shutdown {
			if err := fn(ctx); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if err := tp.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
		return firstErr
	}, nil
}
