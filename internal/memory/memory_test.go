package memory

import (
	"context"
	"strings"
	"testing"
	"time"
)

func seed() []Case {
	return []Case{
		{CaseNo: "A", Model: "M1", FaultCode: "LASER_NO_OUTPUT",
			Description: "开机后完全看不到光，蜂鸣器正常", Resolution: "更换 PSU"},
		{CaseNo: "B", Model: "M1", FaultCode: "MIRROR_DIRTY",
			Description: "雕刻深浅不均，边缘发虚", Resolution: "清洁镜片"},
		{CaseNo: "C", Model: "P2", FaultCode: "LASER_NO_OUTPUT",
			Description: "加工到一半熄火，水温偏高", Resolution: "清理水路"},
	}
}

func TestSearchKeywordRanksRelevantFirst(t *testing.T) {
	idx := NewIndex(seed(), nil)
	hits, err := idx.Search(context.Background(), Query{
		Model: "M1", Description: "雕刻深浅不均，边缘发虚",
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("应有召回结果")
	}
	if hits[0].Case.CaseNo != "B" {
		t.Fatalf("最相似的应是 B，实际 %s（score=%.2f）", hits[0].Case.CaseNo, hits[0].Score)
	}
}

// 机型一致应该加分：相同描述、不同机型时，同机型应排前面。
func TestModelPriorBoosts(t *testing.T) {
	cases := []Case{
		{CaseNo: "X1", Model: "M1", Description: "完全一样的一句话"},
		{CaseNo: "X2", Model: "F2", Description: "完全一样的一句话"},
	}
	idx := NewIndex(cases, nil)
	hits, _ := idx.Search(context.Background(), Query{Model: "M1", Description: "完全一样的一句话"}, 2)
	if hits[0].Case.CaseNo != "X1" {
		t.Fatalf("同机型应优先，实际 %s", hits[0].Case.CaseNo)
	}
}

// 故障码冲突的案例必须被降权并标注，否则会把模型带偏。
func TestConflictingCaseCappedAndFlagged(t *testing.T) {
	idx := NewIndex(seed(), nil)
	hits, _ := idx.Search(context.Background(), Query{
		Model: "M1", FaultCode: "MIRROR_DIRTY", Description: "开机后完全看不到光，蜂鸣器正常",
	}, 3)

	var a *Hit
	for i := range hits {
		if hits[i].Case.CaseNo == "A" {
			a = &hits[i]
		}
	}
	if a == nil {
		t.Fatal("应召回案例 A")
	}
	if !a.Conflicting {
		t.Fatal("A 的故障码与候选不同，应标记冲突")
	}
	if a.Score > 0.5 {
		t.Fatalf("冲突案例应封顶 0.5，实际 %.2f", a.Score)
	}
}

// 评测时排除"查询自己"，否则等于开卷考试。
func TestExcludeCase(t *testing.T) {
	idx := NewIndex(seed(), nil)
	hits, _ := idx.Search(context.Background(), Query{
		Model: "M1", Description: "开机后完全看不到光，蜂鸣器正常", ExcludeCase: "A",
	}, 3)
	for _, h := range hits {
		if h.Case.CaseNo == "A" {
			t.Fatal("被排除的案例不应出现在结果里")
		}
	}
}

func TestEmptyIndex(t *testing.T) {
	idx := NewIndex(nil, nil)
	hits, err := idx.Search(context.Background(), Query{Description: "任意"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatal("空索引应返回空结果")
	}
	if Render(hits) != "" {
		t.Fatal("空召回不应渲染任何内容")
	}
}

func TestRenderWarnsAgainstBlindCopy(t *testing.T) {
	idx := NewIndex(seed(), nil)
	hits, _ := idx.Search(context.Background(), Query{Model: "M1", Description: "雕刻深浅不均"}, 2)
	out := Render(hits)

	if out == "" {
		t.Fatal("应渲染内容")
	}
	for _, must := range []string{"历史工单", "不要直接照搬", "以本单证据为准"} {
		if !strings.Contains(out, must) {
			t.Errorf("渲染结果缺少提示语 %q：\n%s", must, out)
		}
	}
	if !strings.Contains(out, "相似") {
		t.Error("渲染结果应包含相似度")
	}
}

// 向量通道不可用时必须退化为关键词，而不是让召回整体失败。
func TestEmbedderFailureFallsBackToKeyword(t *testing.T) {
	idx := NewIndex(seed(), failingEmbedder{})
	hits, err := idx.Search(context.Background(), Query{
		Model: "M1", Description: "雕刻深浅不均，边缘发虚",
	}, 2)
	if err != nil {
		t.Fatalf("embedding 失败不应让检索报错: %v", err)
	}
	if len(hits) == 0 || hits[0].Case.CaseNo != "B" {
		t.Fatalf("应退化为关键词并排对，实际 %+v", hits)
	}
}

func TestSeedCasesAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range SeedCases() {
		if seen[c.CaseNo] {
			t.Fatalf("重复的 case_no: %s", c.CaseNo)
		}
		seen[c.CaseNo] = true
		if c.Description == "" || c.FaultCode == "" {
			t.Fatalf("种子案例缺字段: %+v", c)
		}
		if c.CreatedAt.IsZero() {
			c.CreatedAt = time.Now()
		}
	}
}

type failingEmbedder struct{}

func (failingEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	return nil, context.DeadlineExceeded
}
