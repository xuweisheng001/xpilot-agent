// Package context 是有预算的上下文装配器。
//
// 为什么需要压缩：多轮排查会把工具结果越堆越多，而模型的上下文窗口和成本
// 都是有限的。但**压缩的前提是分层**——不是所有上下文等价：
//
//	固定块（Pinned）  设备档案、保修、已确认故障码、技能步骤 —— 丢了就是事故
//	工具结果（Turn）  每一次 device.logs 的返回 —— 可以摘要，也可以回取
//	对话轮次          寒暄与确认 —— 丢了无所谓
//
// 所以这里的压缩不是"截断字符串"，而是按层降级：原文 → 摘要 → 指针（Ref）。
// 指针让"丢掉"变成可逆的：模型需要时可以调工具重新取。
//
// 另一个容易被忽略的约束：压缩必须保持消息结构合法。OpenAI 协议要求
// tool_result 必须紧跟对应 assistant 的 tool_calls，所以压缩的粒度是"整轮"，
// 不能只删半轮——否则请求直接 400。
package context

import (
	"fmt"
	"strings"

	"xtool/agent-mvp/internal/llm"
)

// Turn 是一次完整的模型往返：一条 assistant 消息 + 它触发的后续消息（工具结果或修复提示）。
// 压缩以 Turn 为单位，保证 tool_calls 与 tool 消息成对出现。
type Turn struct {
	Assistant llm.Message
	Follow    []llm.Message
}

// Result 是装配结果。
type Result struct {
	Messages   []llm.Message
	Tokens     int
	Compressed bool
	// DroppedTurns 是被压成摘要的轮次数。
	DroppedTurns int
	// Refs 是被压缩内容的回取指针（工具名+参数摘要），
	// 模型可以据此重新调用工具拿回原文。
	Refs []string
	// Overshoot 是最新一轮无法被折叠、导致超出预算的 token 数。
	// 它不是错误，但应该被记录和告警——说明预算本身设小了。
	Overshoot int
}

// 固定块的预留比例：pinned 超过预算的这个比例时直接报错，
// 而不是悄悄丢掉硬事实。
const pinnedHardLimit = 0.9

// Estimate 粗估 token 数。
// ASCII 约 4 字符 1 token，非 ASCII（中文等）约 1 字符 1 token。
// 不需要精确——它的用途是"决定压不压缩"，不是"算钱"。
func Estimate(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	n := (ascii+3)/4 + other
	if n == 0 && s != "" {
		n = 1
	}
	return n
}

func messagesTokens(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += Estimate(m.Content) + 4 // 角色与结构的固定开销
		for _, tc := range m.ToolCalls {
			total += Estimate(tc.Name) + Estimate(tc.Args) + 4
		}
	}
	return total
}

func turnTokens(t Turn) int {
	return messagesTokens([]llm.Message{t.Assistant}) + messagesTokens(t.Follow)
}

// Assemble 在预算内装配消息。
//
// 策略：pinned 永远保留；轮次从**最新往最旧**累加，放不下的旧轮次压成一条摘要
// 放在最前面。这样"最近发生了什么"永远是完整的，"很久以前"降级成指针。
func Assemble(system, user string, turns []Turn, budget int) (Result, error) {
	pinned := []llm.Message{
		{Role: llm.RoleSystem, Content: system},
		{Role: llm.RoleUser, Content: user},
	}
	pinnedTokens := messagesTokens(pinned)

	if budget <= 0 {
		// 不设预算：全量拼装，但仍然统计 token
		res := Result{Messages: pinned, Tokens: pinnedTokens}
		for _, t := range turns {
			res.Messages = append(res.Messages, t.Assistant)
			res.Messages = append(res.Messages, t.Follow...)
			res.Tokens += turnTokens(t)
		}
		return res, nil
	}

	if float64(pinnedTokens) > float64(budget)*pinnedHardLimit {
		// 硬事实本身就把预算吃掉了，说明提示词或快照设计有问题。
		// 这里宁可报错，也不能悄悄丢——丢掉的可能是设备型号或保修状态。
		return Result{}, fmt.Errorf("固定块 %d token 超出预算 %d 的 %.0f%%，请先精简系统提示或快照",
			pinnedTokens, budget, pinnedHardLimit*100)
	}

	remain := budget - pinnedTokens
	overshoot := 0

	// 从最新往回装。
	//
	// 硬约束：**最新一轮永不折叠**。它是模型继续推理的直接依据，丢掉它模型会
	// 看不到刚才的工具结果、反复调用同一个工具直到迭代上限——这个现象在调试
	// 时看起来像"模型变笨了"，实际是上下文装配的 bug。
	kept := 0
	cut := len(turns)
	for i := len(turns) - 1; i >= 0; i-- {
		cost := turnTokens(turns[i])
		isLatest := i == len(turns)-1
		if !isLatest && cost > remain {
			cut = i + 1
			break
		}
		if !isLatest {
			remain -= cost
		} else if cost > remain {
			// 最新一轮都装不下：保留它并超出预算，同时记录超支，
			// 让调用方能看见（而不是悄悄丢）。
			overshoot = cost - remain
		}
		kept += cost
		cut = i
	}

	// 注意：cut 为 0 表示"全部装得下"，此时保留全部。
	// 写成 if cut > 0 会在预算充足时反而丢掉所有轮次——这个 bug 会让
	// 模型看不到上一轮的工具结果，表现为反复调同一个工具直到迭代上限。
	keep := turns[cut:]

	res := Result{
		Messages:     pinned,
		Tokens:       pinnedTokens + kept,
		Compressed:   cut > 0,
		DroppedTurns: cut,
		Overshoot:    overshoot,
	}
	if cut > 0 {
		res.Refs = refsOf(turns[:cut])
		summary := summaryMessage(turns[:cut], res.Refs)
		// 摘要插在 pinned 之后、保留轮次之前，保持时间序
		res.Messages = append(res.Messages, summary)
		res.Tokens += messagesTokens([]llm.Message{summary})
	}
	for _, t := range keep {
		res.Messages = append(res.Messages, t.Assistant)
		res.Messages = append(res.Messages, t.Follow...)
	}
	return res, nil
}

// refsOf 提取被压缩轮次的回取指针。
func refsOf(turns []Turn) []string {
	var refs []string
	seen := map[string]bool{}
	for _, t := range turns {
		for _, tc := range t.Assistant.ToolCalls {
			ref := tc.Name + "(" + compactArgs(tc.Args) + ")"
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
	}
	return refs
}

// summaryMessage 把被压缩的轮次变成一条可读摘要。
//
// 摘要里必须保留两样东西：**做过什么**（工具调用）和**怎么拿回来**（Ref）。
// 只写"之前有 N 轮对话"是没用的——模型和人都无法据此判断。
func summaryMessage(turns []Turn, refs []string) llm.Message {
	var b strings.Builder
	fmt.Fprintf(&b, "[上下文压缩] 之前的 %d 轮交互已折叠为摘要：", len(turns))
	for _, t := range turns {
		if len(t.Assistant.ToolCalls) > 0 {
			for _, tc := range t.Assistant.ToolCalls {
				fmt.Fprintf(&b, "\n- 调用 %s(%s)", tc.Name, compactArgs(tc.Args))
			}
			continue
		}
		if t.Assistant.Content != "" {
			fmt.Fprintf(&b, "\n- 说明：%s", truncateRunes(t.Assistant.Content, 80))
		}
	}
	if len(refs) > 0 {
		b.WriteString("\n需要原文时可以重新调用上述工具获取，不要凭记忆编造返回内容。")
	}
	return llm.Message{Role: llm.RoleUser, Content: b.String()}
}

func compactArgs(args string) string {
	s := strings.TrimSpace(args)
	if len(s) > 60 {
		s = s[:60] + "…"
	}
	return s
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
