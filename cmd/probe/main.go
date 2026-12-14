// Command probe 用真实模型跑一次诊断，打印原始输出，用于排查 schema 校验失败。
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"xtool/agent-mvp/internal/agent"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/skill"
)

func main() {
	// -prompt：只打印由 schema 生成的 system prompt，用于人工核对
	// -skill：只打印本次匹配到的技能，用于核对技能是否命中
	if len(os.Args) > 1 && os.Args[1] == "-prompt" {
		fmt.Println(agent.DiagnosisSystemPrompt)
		return
	}

	c := llm.NewClientFromEnv()
	if c == nil {
		fmt.Println("未配置 LLM_BASE_URL / LLM_MODEL / LLM_API_KEY")
		os.Exit(1)
	}

	reg, err := skill.Load()
	if err != nil {
		fmt.Println("加载技能失败:", err)
		os.Exit(1)
	}

	snap := model.Snapshot{
		CaseNo: "CASE-PROBE", SN: "SN-M1-0001", Model: "M1",
		Locale: "en-US", Description: "laser no output, power curve is flat",
		FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	}
	sk := reg.Match("LASER_NO_OUTPUT", snap.Model)
	if len(os.Args) > 1 && os.Args[1] == "-skill" {
		fmt.Println(sk.Render())
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: agent.DiagnosisSystemPrompt},
		{Role: llm.RoleUser, Content: agent.BuildDiagnosisPrompt(snap, sk.Render(), "")},
	}
	tools := []llm.ToolDef{{
		Name:        "device.logs",
		Description: "读取设备遥测与错误码",
		Parameters:  []byte(`{"type":"object","properties":{"sn":{"type":"string"}},"required":["sn"]}`),
	}}

	resp, err := c.Complete(ctx, llm.Request{Messages: msgs, Tools: tools, Temperature: 0})
	if err != nil {
		fmt.Println("调用失败:", err)
		os.Exit(1)
	}
	fmt.Printf("第 1 轮 tool_calls=%d usage=%+v\n", len(resp.ToolCalls), resp.Usage)
	for _, tc := range resp.ToolCalls {
		fmt.Printf("  tool=%s args=%s\n", tc.Name, tc.Args)
	}

	// 回灌假的设备日志，模拟工具执行结果
	msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, ToolCalls: resp.ToolCalls})
	for _, tc := range resp.ToolCalls {
		msgs = append(msgs, llm.Message{
			Role:       llm.RoleTool,
			ToolCallID: tc.ID,
			Name:       tc.Name,
			Content:    `{"sn":"SN-M1-0001","firmware":"v1.8.2","power_curve":[0,0,0,0],"error_codes":["E-LASER-01"],"exhaust_ok":true,"water_temp_c":24.1}`,
		})
	}

	resp2, err := c.Complete(ctx, llm.Request{Messages: msgs, Tools: tools, Temperature: 0})
	if err != nil {
		fmt.Println("第 2 轮调用失败:", err)
		os.Exit(1)
	}
	fmt.Printf("\n第 2 轮 tool_calls=%d usage=%+v\n", len(resp2.ToolCalls), resp2.Usage)
	for _, tc := range resp2.ToolCalls {
		fmt.Printf("  tool=%s args=%s\n", tc.Name, tc.Args)
	}
	fmt.Println("---- 原始 content ----")
	fmt.Println(resp2.Content)
	fmt.Println("---- schema 校验 ----")
	if err := llm.Validate(agent.DiagnosisSchema, resp2.Content); err != nil {
		fmt.Println("FAIL:", err)
	} else {
		fmt.Println("OK")
	}
}
