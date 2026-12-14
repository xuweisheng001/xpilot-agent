package llm

// Budget 做单次 Agent 运行的 token 记账。
//
// 超预算不是"报错"，而是"降级"：Agent 层返回 Degraded=true，编排层据此转人工。
// 这是 C6（单工单 token 预算）在代码里的落点。
type Budget struct {
	Limit int
	used  int
}

// NewBudget 构造预算。limit<=0 表示不限。
func NewBudget(limit int) *Budget { return &Budget{Limit: limit} }

// Add 记账，返回是否已超限。
func (b *Budget) Add(u Usage) bool {
	b.used += u.Total()
	return b.Exhausted()
}

// Used 返回累计消耗。
func (b *Budget) Used() int { return b.used }

// Exhausted 返回是否超限。
func (b *Budget) Exhausted() bool {
	return b.Limit > 0 && b.used >= b.Limit
}
