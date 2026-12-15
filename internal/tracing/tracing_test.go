package tracing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func setupMem(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	oldTP := otel.GetTracerProvider()
	oldProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}))
	t.Cleanup(func() {
		otel.SetTracerProvider(oldTP)
		otel.SetTextMapPropagator(oldProp)
		_ = tp.Shutdown(context.Background())
	})
	return exp
}

func TestMiddlewareStartsSpanAndReturnsTraceID(t *testing.T) {
	exp := setupMem(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/workorders/C1", nil))

	traceID := rec.Header().Get("X-Trace-Id")
	if traceID == "" {
		t.Fatal("应返回 X-Trace-Id")
	}
	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("应有 1 个 span，实际 %d", len(spans))
	}
	if spans[0].Name != "GET /workorders/C1" {
		t.Fatalf("span 名称不对: %s", spans[0].Name)
	}
	if spans[0].SpanContext.TraceID().String() != traceID {
		t.Fatalf("响应头的 trace id 应与 span 一致")
	}
}

// 收到上游 traceparent 时应沿用它的 trace id（跨服务链路连起来）。
func TestMiddlewareContinuesIncomingTrace(t *testing.T) {
	exp := setupMem(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))

	const upstream = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("traceparent", upstream)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("X-Trace-Id"); got != "0af7651916cd43dd8448eb211c80319c" {
		t.Fatalf("应沿用上游 trace id，实际 %s", got)
	}
	spans := exp.GetSpans()
	if len(spans) != 1 || spans[0].SpanContext.TraceID().String() != "0af7651916cd43dd8448eb211c80319c" {
		t.Fatalf("span 应挂在同一 trace 下")
	}
}

func TestMiddlewareMarksErrorStatus(t *testing.T) {
	exp := setupMem(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))

	spans := exp.GetSpans()
	if spans[0].Status.Code.String() != "Error" {
		t.Fatalf("5xx 应把 span 标成 Error，实际 %s", spans[0].Status.Code)
	}
}
