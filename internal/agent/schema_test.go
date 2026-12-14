package agent

// 这些测试守的是"schema 与 prompt 不漂移"。
// 它们跑在 CI 里，任何人改了 schema 却忘了同步 prompt（或反过来）都会红。

import (
	"strings"
	"testing"

	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/model"
)

// 最强的自洽检查：从 schema 生成的示例，必须能通过 schema 自身的校验。
// 如果谁把示例写错了、或者加了必填字段却没给示例，这里立刻炸。
func TestSkeletonValidatesAgainstSchema(t *testing.T) {
	doc, err := parseSchema(DiagnosisSchema)
	if err != nil {
		t.Fatalf("解析 schema: %v", err)
	}
	skeleton, err := renderSkeleton(doc)
	if err != nil {
		t.Fatalf("渲染示例: %v", err)
	}
	if err := llm.Validate(DiagnosisSchema, skeleton); err != nil {
		t.Fatalf("生成的示例通不过自身 schema 校验: %v\n示例:\n%s", err, skeleton)
	}
}

// 每个字段都必须在 prompt 的字段说明里出现，否则模型根本不知道有这个字段。
func TestContractCoversEverySchemaProperty(t *testing.T) {
	doc, err := parseSchema(DiagnosisSchema)
	if err != nil {
		t.Fatalf("解析 schema: %v", err)
	}
	contract, err := renderContract(doc)
	if err != nil {
		t.Fatalf("渲染字段说明: %v", err)
	}
	for name := range doc.Properties {
		if !strings.Contains(contract, "- "+name+" ") {
			t.Errorf("字段 %s 没有出现在 prompt 的字段说明里", name)
		}
	}
}

// 必填清单必须被如实标注，避免"必填字段被写成可选"这种静默降级。
func TestContractMarksRequiredFields(t *testing.T) {
	doc, err := parseSchema(DiagnosisSchema)
	if err != nil {
		t.Fatalf("解析 schema: %v", err)
	}
	contract, err := renderContract(doc)
	if err != nil {
		t.Fatalf("渲染字段说明: %v", err)
	}
	for _, name := range doc.Required {
		want := "- " + name + " ("
		idx := strings.Index(contract, want)
		if idx < 0 {
			t.Errorf("必填字段 %s 未出现在字段说明里", name)
			continue
		}
		line := contract[idx:]
		if nl := strings.IndexByte(line, '\n'); nl >= 0 {
			line = line[:nl]
		}
		if !strings.Contains(line, "必填") {
			t.Errorf("字段 %s 应标为必填，实际：%s", name, line)
		}
	}
}

// schema 的故障码枚举必须与 model.FaultTree 完全一致——
// 否则会出现"模型给出一个故障树里没有的码"，置信度必然崩到 0。
func TestSchemaEnumMatchesFaultTree(t *testing.T) {
	doc, err := parseSchema(DiagnosisSchema)
	if err != nil {
		t.Fatalf("解析 schema: %v", err)
	}
	enum := doc.Properties["fault_code"].Enum
	if len(enum) != len(model.FaultTree) {
		t.Fatalf("枚举数量 %d 与 FaultTree 条目 %d 不一致", len(enum), len(model.FaultTree))
	}
	for _, code := range enum {
		if _, ok := model.FaultTree[code]; !ok {
			t.Errorf("枚举里的 %s 不在 FaultTree 中", code)
		}
	}
	for code := range model.FaultTree {
		if !strings.Contains(DiagnosisSystemPrompt, code) {
			t.Errorf("故障码 %s 没有出现在 prompt 里", code)
		}
	}
}

// 备件清单同样不能漂移：prompt 里必须列出每个已知 SKU。
func TestPromptListsKnownParts(t *testing.T) {
	for _, p := range model.KnownParts {
		if !strings.Contains(DiagnosisSystemPrompt, p.SKU) {
			t.Errorf("已知备件 %s 没有出现在 prompt 里", p.SKU)
		}
	}
}

// 遇到不认识的 schema 类型必须报错，而不是渲染成 unknown 混过去。
// 这样新增字段类型时会立刻在 CI 里暴露，而不是等线上模型输出乱套。
func TestRenderRejectsUnsupportedType(t *testing.T) {
	doc, err := parseSchema(`{
		"type":"object",
		"properties":{"weird":{"type":"null"}}
	}`)
	if err != nil {
		t.Fatalf("解析 schema: %v", err)
	}
	if _, err := renderType(doc.Properties["weird"]); err == nil {
		t.Fatal("不支持的 schema 类型应当报错")
	}
	if _, err := renderContract(doc); err == nil {
		t.Fatal("含不支持类型时 renderContract 应当报错")
	}
}

// prompt 必须逐字节稳定：map 迭代顺序随机会让每次请求的 system 段都不同，
// provider 侧的 prompt 缓存直接失效（这部分是成本大头）。
func TestPromptIsDeterministic(t *testing.T) {
	first, err := BuildDiagnosisSystemPrompt()
	if err != nil {
		t.Fatalf("渲染 prompt: %v", err)
	}
	for i := 0; i < 5; i++ {
		next, err := BuildDiagnosisSystemPrompt()
		if err != nil {
			t.Fatalf("渲染 prompt: %v", err)
		}
		if next != first {
			t.Fatal("prompt 渲染结果不稳定，检查是否有未排序的 map 遍历")
		}
	}
	if DiagnosisSystemPrompt != first {
		t.Fatal("包级 DiagnosisSystemPrompt 与重新渲染的结果不一致")
	}
}
