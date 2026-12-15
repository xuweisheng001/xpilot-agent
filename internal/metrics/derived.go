package metrics

// derived.go：从计数器派生出的"比率"类 gauge，以及 runtime 指标。
//
// 比率类指标（转人工率、降级率、缓存命中率）用 PromQL 也能算，但
// 直接暴露成 gauge 的好处是：看板/告警不需要写复杂表达式，口径统一由代码定义，
// 不会出现每个看板各算各的。

import (
	"fmt"
	"io"
	"runtime"
)

func writeGauge(w io.Writer, name string, v float64) {
	fmt.Fprintf(w, "# TYPE %s gauge\n%s %g\n", name, name, v)
}

func ratio(num, den float64) float64 {
	if den == 0 {
		return 0
	}
	return num / den
}

// sumPrefix 把 name 及其所有 name{...} 的计数加起来。
func sumPrefix(snap map[string]float64, name string) float64 {
	var total float64
	for k, v := range snap {
		if k == name || (len(k) > len(name) && k[:len(name)+1] == name+"{") {
			total += v
		}
	}
	return total
}

// WriteDerived 输出派生 gauge。
func (m *Metrics) WriteDerived(w io.Writer) {
	s := m.Snapshot()
	diagTotal := sumPrefix(s, "diagnosis_total")

	writeGauge(w, "diagnosis_human_takeover_ratio",
		ratio(s[`diagnosis_total{result="needs_human"}`], diagTotal))
	writeGauge(w, "diagnosis_degraded_ratio",
		ratio(s[`diagnosis_total{result="degraded"}`], diagTotal))
	writeGauge(w, "llm_cache_hit_ratio",
		ratio(s[`llm_tokens_total{kind="cached"}`], s[`llm_tokens_total{kind="prompt"}`]))
}

// WriteRuntime 输出 Go 运行时指标（goroutine / 内存 / GC）。
// 这些不需要注册，每次抓取现读即可——内存泄漏类问题最先在这里显现。
func WriteRuntime(w io.Writer) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	writeGauge(w, "go_goroutines", float64(runtime.NumGoroutine()))
	writeGauge(w, "go_memstats_alloc_bytes", float64(ms.Alloc))
	writeGauge(w, "go_memstats_heap_objects", float64(ms.HeapObjects))
	fmt.Fprintf(w, "# TYPE go_gc_cycles_total counter\ngo_gc_cycles_total %d\n", ms.NumGC)
}
