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
		"# TYPE http_request_duration_seconds histogram",
		`http_request_duration_seconds_bucket{method="GET",path="/x",le="0.5"} 1`,
		`http_request_duration_seconds_bucket{method="GET",path="/x",le="+Inf"} 1`,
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

// Instrument 生成的 request id 要能从 handler 里取到（供写进 workflow 输入）。
func TestInstrumentPutsRequestIDInContext(t *testing.T) {
	m := metrics.New()
	var got string
	h := Instrument(m, slog.New(slog.NewTextHandler(io.Discard, nil)),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = RequestID(r)
		}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	if got == "" {
		t.Fatal("handler 里应能取到 request id")
	}
	if RequestID(httptest.NewRequest("GET", "/x", nil)) != "" {
		t.Fatal("没走中间件时应返回空串")
	}
}

// 日志采样：指标始终全量，只有日志抽样（基于 request id 的哈希，确定性的）。
func TestInstrumentSampling(t *testing.T) {
	countLogs := func(rate float64) int {
		var buf bytes.Buffer
		lg := slog.New(slog.NewTextHandler(&buf, nil))
		m := metrics.New()
		h := InstrumentWithSampling(m, lg, rate, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		for i := 0; i < 50; i++ {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
		}
		return strings.Count(buf.String(), "http_request")
	}

	if n := countLogs(0); n != 0 {
		t.Fatalf("采样率 0 不应打访问日志，实际 %d 条", n)
	}
	if n := countLogs(1); n != 50 {
		t.Fatalf("采样率 1 应全量打日志，实际 %d 条", n)
	}
	if n := countLogs(0.2); n == 0 || n >= 50 {
		t.Fatalf("采样率 0.2 应有部分日志（不是 0 也不是全量），实际 %d", n)
	}
}

// 访问日志按状态码分级：5xx → ERROR，4xx → WARN，其余 INFO。
func TestAccessLogLevelByStatus(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{200, "level=INFO"},
		{404, "level=WARN"},
		{500, "level=ERROR"},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		lg := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		h := Instrument(metrics.New(), lg, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
		if !strings.Contains(buf.String(), tc.want) {
			t.Errorf("status %d 应打 %s，实际: %s", tc.status, tc.want, buf.String())
		}
	}
}
