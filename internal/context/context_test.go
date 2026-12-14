package context

// 上下文装配的守卫测试。
//
// 重点不是"能压缩"，而是"压缩不会破坏正确性"：
//  1. 硬事实（pinned）永不丢
//  2. 最新一轮永不折叠，否则模型会重复调用工具
//  3. 被折叠的内容必须留下可回取的指针
//  4. 压缩后消息结构仍然合法（tool_calls 与 tool 消息成对）

import (
	"fmt"
	"strings"
	"testing"

	"xtool/agent-mvp/internal/llm"
)

func turn(toolName, args, result string) Turn {
	return Turn{
		Assistant: llm.Message{
			Role:      llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{ID: "c1", Name: toolName, Args: args}},
		},
		Follow: []llm.Message{{
			Role: llm.RoleTool, ToolCallID: "c1", Name: toolName, Content: result,
		}},
	}
}

func bigTurn(i int) Turn {
	// 结果里也带上 SN，便于断言"某一轮是否还在"
	return turn("device.logs", fmt.Sprintf(`{"sn":"SN-%d"}`, i),
		fmt.Sprintf("sn=SN-%d 的日志：", i)+strings.Repeat("日志内容", 100))
}

// 预算充足时不得压缩——这条曾经有 bug：cut 为 0 表示"全装得下"，
// 但代码写成了 if cut > 0，反而把全部轮次丢掉，模型看不到工具结果后
// 会重复调用同一个工具直到迭代上限。
func TestNoCompressionWhenBudgetIsEnough(t *testing.T) {
	turns := []Turn{bigTurn(1), bigTurn(2)}
	res, err := Assemble("sys", "user", turns, 100000)
	if err != nil {
		t.Fatal(err)
	}
	if res.Compressed {
		t.Fatal("预算充足不应压缩")
	}
	if len(res.Messages) != 2+len(turns)*2 {
		t.Fatalf("消息数应为 2 + 2 轮 × 2，实际 %d", len(res.Messages))
	}
}

// 超出预算时压缩旧轮次，但要保留最新的。
func TestCompressOldTurnsKeepLatest(t *testing.T) {
	turns := []Turn{bigTurn(1), bigTurn(2), bigTurn(3), bigTurn(4)}

	latestCost := turnTokens(turns[3])
	budget := messagesTokens([]llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "user"},
	}) + latestCost*2

	res, err := Assemble("sys", "user", turns, budget)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Compressed {
		t.Fatal("应当触发压缩")
	}
	if res.DroppedTurns == 0 {
		t.Fatal("应记录被折叠的轮次数")
	}

	// 最新一轮必须完整保留：assistant(tool_calls) + tool 结果
	if !containsToolResult(res.Messages, "SN-4") {
		t.Fatal("最新一轮的工具结果必须保留，否则模型会重复调用")
	}
	if containsToolResult(res.Messages, "SN-1") {
		t.Fatal("最旧一轮应被折叠")
	}
}

// 硬事实永不压缩。
func TestPinnedAlwaysKept(t *testing.T) {
	system := "系统提示：硬规则"
	user := "工单快照：sn=SN-M1-0001，故障码=LASER_NO_OUTPUT"

	res, err := Assemble(system, user, []Turn{bigTurn(1), bigTurn(2), bigTurn(3)}, 500)
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	joined := joinContent(res.Messages)
	if !strings.Contains(joined, "硬规则") {
		t.Fatal("system 段被丢掉了")
	}
	if !strings.Contains(joined, "LASER_NO_OUTPUT") {
		t.Fatal("工单快照被丢掉了")
	}
}

// 摘要必须写出"做过什么"和"怎么拿回来"，否则等于丢失。
func TestSummaryCarriesRefs(t *testing.T) {
	turns := []Turn{bigTurn(1), bigTurn(2), bigTurn(3)}
	res, err := Assemble("sys", "user", turns, 600)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Refs) == 0 {
		t.Fatal("应产生可回取指针")
	}

	summary := findSummary(res.Messages)
	if summary == "" {
		t.Fatal("应插入一条压缩摘要")
	}
	if !strings.Contains(summary, "device.logs") {
		t.Fatalf("摘要应说明调用过什么工具，实际：%s", summary)
	}
	if !strings.Contains(summary, "重新调用") {
		t.Fatalf("摘要应提示可回取，实际：%s", summary)
	}
}

// 固定块自己就超预算时，宁可报错也不静默丢硬事实。
func TestPinnedOverBudgetFails(t *testing.T) {
	_, err := Assemble(strings.Repeat("很长", 500), "user", nil, 100)
	if err == nil {
		t.Fatal("固定块超预算应报错")
	}
	if !strings.Contains(err.Error(), "固定块") {
		t.Fatalf("错误信息应指明是固定块超预算，实际：%v", err)
	}
}

// 最新一轮本身就超预算时：保留它、记录超支，不能丢。
func TestLatestTurnOvershootIsKept(t *testing.T) {
	turns := []Turn{bigTurn(1)}
	pinned := messagesTokens([]llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "user"},
	})
	res, err := Assemble("sys", "user", turns, pinned+10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Overshoot <= 0 {
		t.Fatalf("应记录超支，实际 %d", res.Overshoot)
	}
	if !containsToolResult(res.Messages, "SN-1") {
		t.Fatal("最新一轮必须保留，即使超出预算")
	}
}

// 压缩后消息结构必须合法：每个 tool 消息都有对应的 tool_call。
func TestCompressedMessagesStayWellFormed(t *testing.T) {
	turns := []Turn{bigTurn(1), bigTurn(2), bigTurn(3), bigTurn(4)}
	res, err := Assemble("sys", "user", turns, 700)
	if err != nil {
		t.Fatal(err)
	}

	pending := map[string]bool{}
	for _, m := range res.Messages {
		for _, tc := range m.ToolCalls {
			pending[tc.ID] = true
		}
		if m.Role == llm.RoleTool {
			if !pending[m.ToolCallID] {
				t.Fatalf("tool 消息 %s 没有对应的 tool_call，请求会被拒", m.ToolCallID)
			}
			delete(pending, m.ToolCallID)
		}
	}
	if len(pending) > 0 {
		t.Fatalf("存在没有结果的 tool_call: %v", pending)
	}
}

func containsToolResult(msgs []llm.Message, needle string) bool {
	for _, m := range msgs {
		if m.Role == llm.RoleTool && strings.Contains(m.Content, needle) {
			return true
		}
	}
	return false
}

func findSummary(msgs []llm.Message) string {
	for _, m := range msgs {
		if strings.Contains(m.Content, "[上下文压缩]") {
			return m.Content
		}
	}
	return ""
}

func joinContent(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return b.String()
}
