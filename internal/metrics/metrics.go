// Package metrics 是一个极简的 Prometheus 文本格式指标注册表。
//
// 为什么自己写：只为暴露几个计数器/直方图就引一套 SDK 不值当，
// 而且 OTel 的导出器还需要一个 Collector。这里输出的是标准文本格式，
// Prometheus / VictoriaMetrics 都能直接抓。
//
// 指标名与标签遵循 Prometheus 约定：_total 计数器，_seconds 直方图（分桶）。
// 直方图用 bucket（而不是只有 sum/count）才能让 Prometheus 算 P95/P99——
// 只有 sum/count 只能算平均值。
package metrics

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// defaultBuckets 是延迟观测的默认分桶（秒），覆盖 5ms ~ 10s。
// Prometheus 的 histogram_quantile 依赖这些桶。
var defaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// histData 是一个 label 组合下的直方图数据。
type histData struct {
	buckets []float64 // 非累积计数，长度 = len(defaultBuckets)+1（最后一个是 +Inf）
	sum     float64
	count   uint64
}

// Metrics 是并发安全的指标集合。
type Metrics struct {
	mu      sync.Mutex
	counter map[string]float64
	hist    map[string]map[string]*histData // 指标名 -> label 串 -> 数据
}

// Default 是进程级指标实例：API 中间件与 Activity 都能往这里记，
// 不用层层传指针。
var Default = New()

// New 构造。
func New() *Metrics {
	return &Metrics{
		counter: map[string]float64{},
		hist:    map[string]map[string]*histData{},
	}
}

func formatLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+strconv.Quote(labels[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// withLE 把 le 标签并进已有的 label 串。
func withLE(labels, le string) string {
	if labels == "" {
		return `{le="` + le + `"}`
	}
	return strings.TrimSuffix(labels, "}") + `,le="` + le + `"}`
}

// Add 给计数器加值（delta 可为负，用于 gauge 用法）。
func (m *Metrics) Add(name string, labels map[string]string, delta float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counter[name+formatLabels(labels)] += delta
}

// Inc 计数器 +1。
func (m *Metrics) Inc(name string, labels map[string]string) { m.Add(name, labels, 1) }

// Observe 记录一次观测（秒），落进对应的直方图桶。
func (m *Metrics) Observe(name string, seconds float64, labels map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	byLabels, ok := m.hist[name]
	if !ok {
		byLabels = map[string]*histData{}
		m.hist[name] = byLabels
	}
	key := formatLabels(labels)
	h, ok := byLabels[key]
	if !ok {
		h = &histData{buckets: make([]float64, len(defaultBuckets)+1)}
		byLabels[key] = h
	}
	idx := len(defaultBuckets) // 默认落 +Inf
	for i, ub := range defaultBuckets {
		if seconds <= ub {
			idx = i
			break
		}
	}
	h.buckets[idx]++
	h.sum += seconds
	h.count++
}

// WritePrometheus 输出 Prometheus 文本格式。
func (m *Metrics) WritePrometheus(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	writeCounters(w, m.counter)
	writeHistograms(w, m.hist)
}

func writeCounters(w io.Writer, m map[string]float64) {
	base := map[string][]string{}
	for k := range m {
		b := k
		if i := strings.IndexByte(k, '{'); i >= 0 {
			b = k[:i]
		}
		base[b] = append(base[b], k)
	}
	names := sortedKeysOf(base)
	for _, b := range names {
		fmt.Fprintf(w, "# TYPE %s counter\n", b)
		sort.Strings(base[b])
		for _, k := range base[b] {
			fmt.Fprintf(w, "%s %g\n", k, m[k])
		}
	}
}

func writeHistograms(w io.Writer, hists map[string]map[string]*histData) {
	for _, name := range sortedHistNames(hists) {
		fmt.Fprintf(w, "# TYPE %s histogram\n", name)
		byLabels := hists[name]
		keys := make([]string, 0, len(byLabels))
		for k := range byLabels {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, labels := range keys {
			h := byLabels[labels]
			var cum float64
			for i, ub := range defaultBuckets {
				cum += h.buckets[i]
				fmt.Fprintf(w, "%s_bucket%s %g\n", name, withLE(labels, strconv.FormatFloat(ub, 'g', -1, 64)), cum)
			}
			cum += h.buckets[len(defaultBuckets)]
			fmt.Fprintf(w, "%s_bucket%s %g\n", name, withLE(labels, "+Inf"), cum)
			fmt.Fprintf(w, "%s_sum%s %g\n", name, labels, h.sum)
			fmt.Fprintf(w, "%s_count%s %d\n", name, labels, h.count)
		}
	}
}

func sortedKeysOf(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedHistNames(m map[string]map[string]*histData) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Snapshot 返回所有计数器的当前值（用于派生比率指标，如缓存命中率）。
// key 是 "name{labels}" 形式。
func (m *Metrics) Snapshot() map[string]float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]float64, len(m.counter))
	for k, v := range m.counter {
		out[k] = v
	}
	return out
}
