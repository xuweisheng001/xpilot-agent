package httpmw

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"xtool/agent-mvp/internal/metrics"
)

func TestMetricsFormat(t *testing.T) {
	m := metrics.New()
	m.Inc("http_requests_total", map[string]string{"method": "GET", "path": "/x", "status": "200"})
	m.Inc("http_requests_total", map[string]string{"method": "GET", "path": "/x", "status": "200"})
	m.Observe("http_request_duration_seconds", 0.5, map[string]string{"method": "GET", "path": "/x"})

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	for _, want := range []string{
		"# TYPE http_requests_total counter",
		`http_requests_total{method="GET",path="/x",status="200"} 2`,
		"# TYPE http_request_duration_seconds summary",
		`http_request_duration_seconds_sum{method="GET",path="/x"} 0.5`,
		`http_request_duration_seconds_count{method="GET",path="/x"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q\n实际:\n%s", want, out)
		}
	}
}

func TestNormalizePath(t *testing.T) {
	cases := map[string]string{
		"/workorders/CASE-20261215-081810.013":    "/workorders/{id}",
		"/workorders/CASE-1/signals/human_review": "/workorders/{id}/signals/human_review",
		"/healthz":       "/healthz",
		"/workorders/42": "/workorders/{id}",
	}
	for in, want := range cases {
		if got := normalizePath(in); got != want {
			t.Errorf("%q → %q，期望 %q", in, got, want)
		}
	}
}

func TestInstrumentRecordsRequestIDAndMetrics(t *testing.T) {
	m := metrics.New()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Instrument(m, log, mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/items/42", nil))

	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d", rec.Code)
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatal("应返回 X-Request-Id")
	}

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	// label 用路由模板而不是原始路径（否则 case_no 会把基数打爆）
	if !strings.Contains(out, `path="GET /items/{id}"`) {
		t.Fatalf("指标 label 应使用路由模板，实际:\n%s", out)
	}
	if strings.Contains(out, "/items/42") {
		t.Fatal("指标里不应出现原始路径（高基数）")
	}
	if !strings.Contains(out, `status="201"`) {
		t.Fatalf("应记录状态码 201:\n%s", out)
	}
}
