package metrics

import (
	"bytes"
	"strings"
	"testing"
)

func TestHistogramBuckets(t *testing.T) {
	m := New()
	l := map[string]string{"method": "GET", "path": "/x"}
	m.Observe("http_request_duration_seconds", 0.003, l) // ≤0.005
	m.Observe("http_request_duration_seconds", 0.2, l)   // ≤0.25
	m.Observe("http_request_duration_seconds", 30, l)    // >10 → +Inf

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	for _, want := range []string{
		"# TYPE http_request_duration_seconds histogram",
		`http_request_duration_seconds_bucket{method="GET",path="/x",le="0.005"} 1`,
		`http_request_duration_seconds_bucket{method="GET",path="/x",le="0.25"} 2`,
		`http_request_duration_seconds_bucket{method="GET",path="/x",le="10"} 2`,
		`http_request_duration_seconds_bucket{method="GET",path="/x",le="+Inf"} 3`,
		`http_request_duration_seconds_sum{method="GET",path="/x"} 30.203`,
		`http_request_duration_seconds_count{method="GET",path="/x"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q\n实际:\n%s", want, out)
		}
	}
}

func TestHistogramNoLabels(t *testing.T) {
	m := New()
	m.Observe("op_seconds", 0.01, nil)
	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `op_seconds_bucket{le="0.01"} 1`) {
		t.Fatalf("无标签时 le 也要正确拼接:\n%s", buf.String())
	}
}

func TestSnapshot(t *testing.T) {
	m := New()
	m.Inc("x_total", map[string]string{"a": "1"})
	m.Inc("x_total", map[string]string{"a": "1"})
	s := m.Snapshot()
	if s[`x_total{a="1"}`] != 2 {
		t.Fatalf("Snapshot 不对: %v", s)
	}
}

func TestDerivedRatios(t *testing.T) {
	m := New()
	m.Inc("diagnosis_total", map[string]string{"result": "ok"})
	m.Inc("diagnosis_total", map[string]string{"result": "needs_human"})
	m.Inc("diagnosis_total", map[string]string{"result": "degraded"})
	m.Inc("diagnosis_total", map[string]string{"result": "ok"})
	m.Inc("diagnosis_total", map[string]string{"result": "ok"})
	m.Add("llm_tokens_total", map[string]string{"kind": "prompt"}, 1000)
	m.Add("llm_tokens_total", map[string]string{"kind": "cached"}, 600)

	var buf bytes.Buffer
	m.WriteDerived(&buf)
	out := buf.String()

	for _, want := range []string{
		"diagnosis_human_takeover_ratio 0.2",
		"diagnosis_degraded_ratio 0.2",
		"llm_cache_hit_ratio 0.6",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q\n实际:\n%s", want, out)
		}
	}
}

func TestWriteRuntime(t *testing.T) {
	var buf bytes.Buffer
	WriteRuntime(&buf)
	out := buf.String()
	for _, want := range []string{"go_goroutines", "go_memstats_alloc_bytes", "go_gc_cycles_total"} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q", want)
		}
	}
}
