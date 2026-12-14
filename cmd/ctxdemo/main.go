// Command ctxdemo 演示上下文装配在预算变化时的行为，不调用模型。
//
// 用途：把"压缩"从概念变成可观察的边界——给不同预算，看保留多少轮、
// 折叠多少轮、摘要里留下哪些回取指针。
//
// 注意：诊断这类**两轮短会话永远触发不了压缩**，最新一轮是硬保留的。
// 压缩是为长会话（多轮排查、多工具调用）准备的，这也是它必须被单独
// 演示而不是顺带跑出来的原因。
package main

import (
	"fmt"
	"strings"

	"xtool/agent-mvp/internal/context"
	"xtool/agent-mvp/internal/llm"
)

func main() {
	const turnContent = "功率曲线 [0,0,0,0]，错误码 E-LASER-01，固件 v1.8.2，" +
		"水温 24.1℃，排气正常。请结合设备型号与使用时长判断是电源还是激光管。"

	turns := make([]context.Turn, 0, 8)
	for i := 1; i <= 8; i++ {
		turns = append(turns, context.Turn{
			Assistant: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID:   fmt.Sprintf("call_%d", i),
					Name: "device.logs",
					Args: fmt.Sprintf(`{"sn":"SN-M1-%04d"}`, i),
				}},
			},
			Follow: []llm.Message{{
				Role:       llm.RoleTool,
				ToolCallID: fmt.Sprintf("call_%d", i),
				Name:       "device.logs",
				Content:    fmt.Sprintf("第 %d 次返回：%s", i, turnContent),
			}},
		})
	}

	system := "系统提示：硬规则 + 输出契约（由 schema 生成，永不压缩）"
	user := "工单快照：sn=SN-M1-0001 / 故障码 LASER_NO_OUTPUT / 排查技能 v3（永不压缩）"

	fmt.Printf("会话轮次：%d（每轮 ≈ %d token）\n", len(turns), context.Estimate(turnContent))
	fmt.Printf("固定块  ：%d token（system + 快照 + 技能，永不压缩）\n\n",
		context.Estimate(system)+context.Estimate(user))

	fmt.Printf("%-8s %-10s %-10s %-10s %-8s %s\n",
		"预算", "保留轮次", "折叠轮次", "实际token", "超支", "摘要中的回取指针")
	fmt.Println(strings.Repeat("─", 96))

	for _, budget := range []int{20000, 4000, 2000, 1200, 600, 120} {
		res, err := context.Assemble(system, user, turns, budget)
		if err != nil {
			fmt.Printf("%-8d 装配失败：%v\n", budget, err)
			continue
		}
		kept := len(turns) - res.DroppedTurns
		refs := "-"
		if len(res.Refs) > 0 {
			refs = strings.Join(res.Refs, ", ")
			if len(refs) > 46 {
				refs = refs[:46] + "…"
			}
		}
		fmt.Printf("%-8d %-10d %-10d %-10d %-8d %s\n",
			budget, kept, res.DroppedTurns, res.Tokens, res.Overshoot, refs)
	}

	fmt.Println()
	fmt.Println("读法：")
	fmt.Println("  · 预算充足时一轮都不折叠（曾经有 bug 会在此处把全部轮次丢掉）")
	fmt.Println("  · 预算收紧时优先折叠最旧的轮次，最新一轮永远保留")
	fmt.Println("  · 超支列非 0 表示连最新一轮都装不下——此时保留并记录，不静默丢弃")
	fmt.Println("  · 回取指针让「压缩」可逆：模型可以重新调用工具拿回原文")
}
