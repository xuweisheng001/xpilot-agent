// Command demo 跑一个完整的端到端剧本：
//
//	建单 -> 受理 -> 诊断 -> 低置信度挂起 -> 人工复核 -> 备件预检
//	-> 锁定看门狗 -> 路径决策 -> 保修/报价 -> 结算
//
// 这个脚本的价值在于它把"信号挂起与恢复"和"补偿定时器"两条最容易写错的路径
// 都真实跑了一遍。面试时讲它比讲设计文档更有说服力。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"go.temporal.io/sdk/client"

	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/workflow"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	env, err := app.Setup(log, "file:xtool.db?_pragma=busy_timeout(5000)")
	if err != nil {
		fmt.Println("setup failed:", err)
		os.Exit(1)
	}
	defer env.Close()

	host := "127.0.0.1:7233"
	if h := os.Getenv("TEMPORAL_HOST"); h != "" {
		host = h
	}
	c, err := client.Dial(client.Options{HostPort: host})
	if err != nil {
		fmt.Println("连接 Temporal 失败:", err)
		fmt.Println("提示：先另开终端运行  temporal server start-dev")
		os.Exit(1)
	}
	defer c.Close()

	sn := os.Getenv("DEMO_SN")
	if sn == "" {
		sn = "SN-M1-0001"
	}
	desc := os.Getenv("DEMO_DESC")
	if desc == "" {
		desc = "laser no output, power curve is flat"
	}

	ctx := context.Background()
	caseNo := "CASE-" + time.Now().Format("20060102-150405")
	in := model.Input{
		CaseNo:      caseNo,
		SN:          sn,
		Description: desc,
		Locale:      "en-US",
		Channel:     "support_center",
	}

	header("启动工单", caseNo+" / "+sn)
	we, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        "wo:" + caseNo,
		TaskQueue: app.TaskQueue,
	}, workflow.WorkOrder, in)
	if err != nil {
		fmt.Println("启动失败:", err)
		os.Exit(1)
	}

	// 1) 等诊断闸门
	// 只认 AwaitingReview 与更后面的节点：NodePrecheck 在"诊断已落库、复核未开始"
	// 的瞬间也会出现，拿它当判据会漏发复核信号。
	res, err := waitFor(ctx, c, we.GetID(), 90*time.Second, func(r model.Result) bool {
		return r.AwaitingReview || r.Node == model.NodePathDecide || r.Node == model.NodeDone
	})
	if err != nil {
		fmt.Println("等待诊断失败:", err)
		os.Exit(1)
	}

	if res.AwaitingReview {
		header("置信度低于阈值，进入人工复核")
		fmt.Printf("故障码候选 : %s\n", faultCode(res))
		fmt.Printf("置信度     : %.3f （阈值 0.85）\n", confidence(res))
		if res.Diagnosis != nil {
			fmt.Printf("拆解       : 规则覆盖 %.2f / 采样一致 %.2f / 证据覆盖 %.2f\n",
				res.Diagnosis.Parts.RuleHitRatio, res.Diagnosis.Parts.SampleConsistency, res.Diagnosis.Parts.EvidenceCoverage)
		}
		fmt.Println("→ 发送 human_review 信号（人工一键确认）")
		if err := c.SignalWorkflow(ctx, we.GetID(), "", workflow.SignalHumanReview, model.ReviewDecision{
			Approved: true, Reviewer: "demo-supervisor",
		}); err != nil {
			fmt.Println("信号失败:", err)
			os.Exit(1)
		}
	} else {
		header("置信度达阈值，跳过人工复核", fmt.Sprintf("%.3f", confidence(res)))
	}

	// 2) 等备件预检完成（Node 进入 path_decision 说明预检已回）
	res, err = waitFor(ctx, c, we.GetID(), 90*time.Second, func(r model.Result) bool {
		return r.Node == model.NodePathDecide || r.Node == model.NodeDone
	})
	if err != nil {
		fmt.Println("等待预检失败:", err)
		os.Exit(1)
	}
	if res.Precheck != nil && len(res.Precheck.Allocated) > 0 {
		header("备件预检：有货，进入锁定看门狗")
		fmt.Printf("建议锁定 : %v\n", res.Precheck.Allocated)
		fmt.Println("→ 发送 step_advance 信号，取消 2h 看门狗（不发送则超时自动释放）")
		_ = c.SignalWorkflow(ctx, we.GetID(), "", workflow.SignalStepAdvance, model.StepAdvance{Step: "precheck"})
	} else {
		header("备件预检：无现货", "需走调拨或换机")
	}

	// 3) 路径决策
	res, err = waitFor(ctx, c, we.GetID(), 90*time.Second, func(r model.Result) bool {
		return r.AwaitingPath || r.Node == model.NodeDone
	})
	if err != nil {
		fmt.Println("等待路径决策失败:", err)
		os.Exit(1)
	}
	if res.AwaitingPath {
		header("路径决策：等待人工选择")
		fmt.Println("→ 发送 path_decision 信号：repair")
		if err := c.SignalWorkflow(ctx, we.GetID(), "", workflow.SignalPathDecision, model.PathDecision{
			Path: model.PathRepair, Reviewer: "demo-supervisor",
		}); err != nil {
			fmt.Println("信号失败:", err)
			os.Exit(1)
		}
	}

	// 4) 等结束
	if err := we.Get(ctx, &res); err != nil {
		fmt.Println("工作流结束异常:", err)
		os.Exit(1)
	}

	header("完成")
	printResult(res)
}

func waitFor(ctx context.Context, c client.Client, workflowID string, timeout time.Duration, pred func(model.Result) bool) (model.Result, error) {
	deadline := time.Now().Add(timeout)
	var last model.Result
	for time.Now().Before(deadline) {
		resp, err := c.QueryWorkflow(ctx, workflowID, "", workflow.QueryState)
		if err == nil {
			var r model.Result
			if err := resp.Get(&r); err == nil {
				last = r
				if pred(r) {
					return r, nil
				}
			}
		}
		time.Sleep(120 * time.Millisecond)
	}
	return last, fmt.Errorf("超时（最后状态 node=%s）", last.Node)
}

func header(title string, sub ...string) {
	fmt.Printf("\n\033[1m── %s ──\033[0m\n", title)
	if len(sub) > 0 && sub[0] != "" {
		fmt.Printf("   %s\n", sub[0])
	}
}

func printResult(r model.Result) {
	fmt.Printf("最终节点  : %s\n", r.Node)
	fmt.Printf("服务路径  : %s\n", r.Path)
	if r.Diagnosis != nil && r.Diagnosis.SkillName != "" {
		fmt.Printf("排查技能  : %s v%d，遵循 %.0f%%",
			r.Diagnosis.SkillName, r.Diagnosis.SkillVersion, r.Diagnosis.Adherence*100)
		if len(r.Diagnosis.PendingSteps) > 0 {
			fmt.Printf("，待确认 %v", r.Diagnosis.PendingSteps)
		}
		fmt.Println()
	}
	if r.Warranty != nil {
		fmt.Printf("保修判定  : in_warranty=%v covered_by=%s （%s）\n",
			r.Warranty.InWarranty, r.Warranty.CoveredBy, r.Warranty.Reason)
		fmt.Printf("运费责任  : %s\n", r.Warranty.ShippingResponsibility)
	}
	if r.Quote != nil {
		fmt.Printf("报价      : %s %.2f（税 %.2f，hash=%s）\n",
			r.Quote.Currency, r.Quote.Total, r.Quote.Tax, r.Quote.Hash)
	}
	fmt.Printf("状态流水  : %v\n", r.History)

	// 顺手把最终结果打一份 JSON，方便对照
	b, _ := json.MarshalIndent(r, "", "  ")
	fmt.Printf("\n最终快照：\n%s\n", string(b))
}

func faultCode(r model.Result) string {
	if r.Diagnosis == nil {
		return "-"
	}
	return r.Diagnosis.FaultCode
}

func confidence(r model.Result) float64 {
	if r.Diagnosis == nil {
		return 0
	}
	return r.Diagnosis.Confidence
}
