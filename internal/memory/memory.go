// Package memory 是长期记忆（情景记忆）的落地：历史工单的检索与注入。
//
// 三层记忆的分工（对应设计文档 §8.1）：
//
//	工作记忆  当前工单状态机        —— 由 Temporal 持有，不在这里
//	情景记忆  历史工单与案例        —— 本包
//	语义记忆  手册 / BOM / 条款      —— 尚未实现，接口形状保持一致
//
// 一个必须正视的问题：**长期记忆会污染判断**。检索到的案例如果机型不同、
// 故障码不同，注入进去反而会把模型带偏。所以这里的做法是：
//  1. 相似度不只算文本，还带机型和故障码的先验权重
//  2. 与当前候选故障码冲突的案例降权并显式标注差异
//  3. 注入时写明"仅供参考，不要照搬结论"
package memory

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Case 是一条情景记忆。
type Case struct {
	CaseNo      string
	SN          string
	Model       string
	FaultCode   string
	Description string
	Resolution  string
	CreatedAt   time.Time

	// Vector 是预计算的向量；为 nil 时按关键词退化。
	Vector []float32
}

// Query 是一次召回请求。
type Query struct {
	Model       string
	FaultCode   string
	Description string
	// ExcludeCase 用于评测时排除"查询自己"，否则等于开卷考试。
	ExcludeCase string
}

// Hit 是召回结果。
type Hit struct {
	Case Case
	// Score 是最终排序分，已含业务先验。
	Score float64
	// TextSim 是纯文本相似度，便于解释"为什么排这个位置"。
	TextSim float64
	// Conflicting 表示该案例的故障码与当前候选不一致，参考时要谨慎。
	Conflicting bool
}

// Embedder 把文本转向量。为 nil 时退化为关键词检索。
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Index 是内存索引。规模到几万条之前不需要向量库。
type Index struct {
	cases    []Case
	embedder Embedder

	// vecByCase 是案例自带的预计算向量；vecByText 是临时文本的 embedding 缓存。
	vecByCase map[string][]float32
	vecByText map[string][]float32
}

// NewIndex 构建索引。embedder 可以为 nil（纯关键词模式）。
func NewIndex(cases []Case, embedder Embedder) *Index {
	idx := &Index{
		cases:     cases,
		embedder:  embedder,
		vecByCase: map[string][]float32{},
		vecByText: map[string][]float32{},
	}
	for _, c := range cases {
		if len(c.Vector) > 0 {
			idx.vecByCase[c.CaseNo] = c.Vector
		}
	}
	return idx
}

// Size 返回案例数。
func (i *Index) Size() int { return len(i.cases) }

// 业务先验权重：文本相似度为主，机型与故障码为辅。
//
// 只用文本相似度会踩坑：两条描述措辞很像但机型不同，故障表现可能完全不同。
const (
	wText  = 0.7
	wModel = 0.2
	wFault = 0.1
)

// Search 返回相似度最高的 k 条。
func (i *Index) Search(ctx context.Context, q Query, k int) ([]Hit, error) {
	if len(i.cases) == 0 || k <= 0 {
		return nil, nil
	}

	qvec, err := i.embedOne(ctx, q.Description)
	if err != nil {
		// 向量通道失败不应该让诊断失败：退化成关键词，照样能用
		qvec = nil
	}

	hits := make([]Hit, 0, len(i.cases))
	for _, c := range i.cases {
		if q.ExcludeCase != "" && c.CaseNo == q.ExcludeCase {
			continue
		}

		textSim := lexicalSim(q.Description, c.Description)
		if qvec != nil {
			cvec := i.vecByCase[c.CaseNo]
			if len(cvec) == 0 {
				if v, err := i.embedOne(ctx, c.Description); err == nil {
					cvec = v
				}
			}
			if len(cvec) > 0 {
				textSim = cosine(qvec, cvec)
			}
		}

		score := wText * textSim
		if q.Model != "" && c.Model == q.Model {
			score += wModel
		}
		if q.FaultCode != "" && c.FaultCode == q.FaultCode {
			score += wFault
		}

		h := Hit{
			Case:        c,
			Score:       score,
			TextSim:     textSim,
			Conflicting: q.FaultCode != "" && c.FaultCode != "" && c.FaultCode != q.FaultCode,
		}
		// 冲突案例封顶，避免"文本很像但结论不同"的案例挤掉正确参考
		if h.Conflicting && h.Score > 0.5 {
			h.Score = 0.5
		}
		hits = append(hits, h)
	}

	sort.SliceStable(hits, func(a, b int) bool { return hits[a].Score > hits[b].Score })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits, nil
}

func (i *Index) embedOne(ctx context.Context, text string) ([]float32, error) {
	if i.embedder == nil || strings.TrimSpace(text) == "" {
		return nil, nil
	}
	if v, ok := i.vecByText[text]; ok {
		return v, nil
	}
	vs, err := i.embedder.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vs) == 0 {
		return nil, fmt.Errorf("embedding 返回为空")
	}
	i.vecByText[text] = vs[0]
	return vs[0], nil
}

// Render 把召回结果渲染成 prompt 段落。
//
// 三个必须写进去的东西：
//   - 这是历史案例，不是本次结论（防照搬）
//   - 相似度与差异点（让模型知道该参考多少）
//   - 冲突标记（故障码不同的案例要显式提醒）
func Render(hits []Hit) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("参考案例（历史工单，仅供参照，不要直接照搬结论）：\n")
	for n, h := range hits {
		fmt.Fprintf(&b, "%d. [相似 %.2f] %s / %s", n+1, h.Score, h.Case.Model, h.Case.FaultCode)
		if h.Conflicting {
			b.WriteString("（故障码与本单候选不同，谨慎参考）")
		}
		fmt.Fprintf(&b, "\n   描述：%s", truncate(h.Case.Description, 60))
		if h.Case.Resolution != "" {
			fmt.Fprintf(&b, "\n   当时处理：%s", truncate(h.Case.Resolution, 40))
		}
		b.WriteString("\n")
	}
	b.WriteString("如果本单证据与案例不一致，以本单证据为准。")
	return b.String()
}

// lexicalSim 是无向量时的退化方案：字符三元组余弦。
//
// 不用分词器是因为要同时覆盖中英文；三元组对两者都能工作，
// 且完全确定（没有模型、没有随机性），便于测试。
func lexicalSim(a, b string) float64 {
	va := trigramVec(a)
	vb := trigramVec(b)
	if len(va) == 0 || len(vb) == 0 {
		return 0
	}
	var dot, na, nb float64
	for g, x := range va {
		na += x * x
		if y, ok := vb[g]; ok {
			dot += x * y
		}
	}
	for _, y := range vb {
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func trigramVec(s string) map[string]float64 {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	r := []rune(s)
	v := map[string]float64{}
	if len(r) < 3 {
		if len(r) > 0 {
			v[string(r)] = 1
		}
		return v
	}
	for i := 0; i+3 <= len(r); i++ {
		v[string(r[i:i+3])]++
	}
	return v
}

func cosine(a, b []float32) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
