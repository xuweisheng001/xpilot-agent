// Package cost 是模型调用的成本台账。
//
// 存在的理由：面试/线上都绕不开"token 涨了三倍怎么查"。只在事后翻日志是查不出来的——
// 归因的本质是**在写入时就把维度打进去**：哪张工单、哪个 Agent、第几轮、什么用途。
//
// 本包只做三件事：定义条目、定义聚合、算钱。不依赖 store / agent，
// 便于任何地方复用（日志、ClickHouse、单测的内存实现）。
package cost

import (
	"context"
	"sort"
	"time"
)

// 用途分类。修复重试单独成类，因为它是最容易被忽视的成本放大器：
// 一次 schema 不合规会触发两次额外调用，而它看起来只是"一次诊断"。
const (
	PurposeToolLoop = "tool_loop"
	PurposeRepair   = "repair"
)

// Entry 是一次模型调用的账目。
type Entry struct {
	CaseNo    string    `json:"case_no"`
	Agent     string    `json:"agent"`
	Purpose   string    `json:"purpose"`
	Sample    int       `json:"sample"`
	Iteration int       `json:"iteration"`
	Model     string    `json:"model"`
	Prompt    int       `json:"prompt_tokens"`
	Complete  int       `json:"completion_tokens"`
	Cached    int       `json:"cached_tokens"`
	LatencyMS int64     `json:"latency_ms"`
	At        time.Time `json:"at"`
}

// Total 返回该次调用的总 token。
func (e Entry) Total() int { return e.Prompt + e.Complete }

// Sink 接收账目。store 与内存实现都满足它。
type Sink interface {
	AddCost(ctx context.Context, e Entry) error
}

// Prices 是计价参数【假设】：随供应商浮动，换成实际价目后绝对金额才有意义。
type Prices struct {
	InPerM     float64 // 未命中缓存的输入
	OutPerM    float64 // 输出
	CachedPerM float64 // 命中缓存的输入
}

// DefaultPrices 取主流模型中档的公开价量级（未知模型的兜底价目）。
var DefaultPrices = Prices{InPerM: 0.40, OutPerM: 1.20, CachedPerM: 0.08}

// ModelPrices 按模型覆盖价目（每百万 token，美元）。
// 同样是【假设】量级——换供应商/调价时只改这里，公式不用动。
var ModelPrices = map[string]Prices{
	"qwen-plus":     {InPerM: 0.80, OutPerM: 2.00, CachedPerM: 0.16},
	"qwen-turbo":    {InPerM: 0.30, OutPerM: 0.60, CachedPerM: 0.06},
	"qwen-max":      {InPerM: 2.40, OutPerM: 9.60, CachedPerM: 0.48},
	"deepseek-chat": {InPerM: 0.27, OutPerM: 1.10, CachedPerM: 0.07},
}

// PriceFor 返回指定模型的价目；空或未知模型回退 DefaultPrices。
func PriceFor(model string) Prices {
	if p, ok := ModelPrices[model]; ok {
		return p
	}
	return DefaultPrices
}

// Sum 是一组账目的合计。
type Sum struct {
	Calls    int
	Prompt   int
	Complete int
	Cached   int
	Cost     float64
}

// Add 累加一条。
func (s *Sum) Add(e Entry, p Prices) {
	s.Calls++
	s.Prompt += e.Prompt
	s.Complete += e.Complete
	s.Cached += e.Cached
	uncached := e.Prompt - e.Cached
	if uncached < 0 {
		uncached = 0
	}
	s.Cost += float64(uncached)/1e6*p.InPerM +
		float64(e.Cached)/1e6*p.CachedPerM +
		float64(e.Complete)/1e6*p.OutPerM
}

// Total 返回总 token。
func (s Sum) Total() int { return s.Prompt + s.Complete }

// CacheRate 返回缓存命中率（占输入 token）。
func (s Sum) CacheRate() float64 {
	if s.Prompt == 0 {
		return 0
	}
	return float64(s.Cached) / float64(s.Prompt) * 100
}

// CaseStat 是单工单的消耗。
type CaseStat struct {
	CaseNo string
	Sum    Sum
}

// Report 是聚合结果。
type Report struct {
	Total     Sum
	ByAgent   map[string]Sum
	ByPurpose map[string]Sum
	Cases     []CaseStat
	Median    int
	P95       int
	// Outliers 是消耗超过中位数 2 倍的工单——排查的第一步就看这里。
	Outliers []CaseStat
}

// Aggregate 聚合账目。entries 为空时返回零值，不报错。
// 每条账目按自己的 Model 取价目（PriceFor），所以主模型和 fallback 模型的
// 成本不会混在一起算——降级到便宜模型时金额会正确下降。
func Aggregate(entries []Entry) Report {
	r := Report{
		ByAgent:   map[string]Sum{},
		ByPurpose: map[string]Sum{},
	}

	perCase := map[string]*Sum{}
	for _, e := range entries {
		p := PriceFor(e.Model)
		r.Total.Add(e, p)

		a := r.ByAgent[e.Agent]
		a.Add(e, p)
		r.ByAgent[e.Agent] = a

		purpose := e.Purpose
		if purpose == "" {
			purpose = "unknown"
		}
		pu := r.ByPurpose[purpose]
		pu.Add(e, p)
		r.ByPurpose[purpose] = pu

		if e.CaseNo == "" {
			continue
		}
		if _, ok := perCase[e.CaseNo]; !ok {
			perCase[e.CaseNo] = &Sum{}
		}
		perCase[e.CaseNo].Add(e, p)
	}

	for c, s := range perCase {
		r.Cases = append(r.Cases, CaseStat{CaseNo: c, Sum: *s})
	}
	sort.Slice(r.Cases, func(i, j int) bool { return r.Cases[i].Sum.Total() > r.Cases[j].Sum.Total() })

	if len(r.Cases) == 0 {
		return r
	}

	totals := make([]int, 0, len(r.Cases))
	for _, c := range r.Cases {
		totals = append(totals, c.Sum.Total())
	}
	sort.Ints(totals)
	r.Median = percentile(totals, 0.50)
	r.P95 = percentile(totals, 0.95)

	threshold := r.Median * 2
	for _, c := range r.Cases {
		if threshold > 0 && c.Sum.Total() > threshold {
			r.Outliers = append(r.Outliers, c)
		}
	}
	return r
}

func percentile(sorted []int, p float64) int {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}
