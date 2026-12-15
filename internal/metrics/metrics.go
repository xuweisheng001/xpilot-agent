// Package metrics 是一个极简的 Prometheus 文本格式指标注册表。
//
// 为什么自己写：只为暴露几个计数器/直方图就引一套 SDK 不值当，
// 而且 OTel 的导出器还需要一个 Collector。这里输出的是标准文本格式，
// Prometheus / VictoriaMetrics 都能直接抓。
//
// 指标名与标签遵循 Prometheus 约定：_total 计数器，_seconds 直方图（sum/count）。
package metrics

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Metrics 是并发安全的指标集合。
type Metrics struct {
	mu      sync.Mutex
	labels  map[string]string // 指标名 -> 帮助文本
	counter map[string]float64
	sum     map[string]float64
	count   map[string]float64
}

// Default 是进程级指标实例：API 中间件与 Activity 都能往这里记，
// 不用层层传指针。
var Default = New()

// New 构造。
func New() *Metrics {
	return &Metrics{
		labels:  map[string]string{},
		counter: map[string]float64{},
		sum:     map[string]float64{},
		count:   map[string]float64{},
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

// Add 给计数器加值（delta 可为负，用于 gauge 用法）。
func (m *Metrics) Add(name string, labels map[string]string, delta float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counter[name+formatLabels(labels)] += delta
}

// Inc 计数器 +1。
func (m *Metrics) Inc(name string, labels map[string]string) { m.Add(name, labels, 1) }

// Observe 记录一次观测（秒）。
func (m *Metrics) Observe(name string, seconds float64, labels map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := name + formatLabels(labels)
	m.sum[key] += seconds
	m.count[key]++
}

// WritePrometheus 输出 Prometheus 文本格式。
func (m *Metrics) WritePrometheus(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	writeCounters(w, m.counter)
	writeHistograms(w, m.sum, m.count)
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
	for b := range base {
		fmt.Fprintf(w, "# TYPE %s counter\n", b)
		sort.Strings(base[b])
		for _, k := range base[b] {
			fmt.Fprintf(w, "%s %g\n", k, m[k])
		}
	}
}

func writeHistograms(w io.Writer, sums, counts map[string]float64) {
	base := map[string][]string{}
	for k := range sums {
		b := k
		if i := strings.IndexByte(k, '{'); i >= 0 {
			b = k[:i]
		}
		base[b] = append(base[b], k)
	}
	for b := range base {
		fmt.Fprintf(w, "# TYPE %s summary\n", b)
		sort.Strings(base[b])
		for _, k := range base[b] {
			labels := k[len(b):]
			fmt.Fprintf(w, "%s_sum%s %g\n", b, labels, sums[k])
			fmt.Fprintf(w, "%s_count%s %g\n", b, labels, counts[k])
		}
	}
}
