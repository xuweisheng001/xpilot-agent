// Command simulate 用 Temporal 的进程内引擎跑完整剧本，不需要任何外部服务。
//
// 与 cmd/demo 的区别：
//   - demo 走真实 gRPC + Query 轮询，需要 `temporal server start-dev`
//   - simulate 走测试引擎 + mock clock，一条命令就能看到完整流水
//
// 两者跑的是同一份 WorkOrder 工作流代码，所以 simulate 的结论对线上同样成立。
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/testsuite"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
	"xtool/agent-mvp/internal/workflow"
)

func main() {
	// testsuite 内部用标准库 log 打 DEBUG，静音掉以免淹没演示输出
	log.SetOutput(io.Discard)

	lg := slog.New(slog.NewTextHandler(io.Discard, nil))

	dbPath := flag.String("db", "", "SQLite 路径（留空则用临时库，跑完即删）")
	flag.Parse()

	cleanup := func() {}
	if *dbPath == "" {
		dir, err := os.MkdirTemp("", "xtool-sim")
		if err != nil {
			fail("建临时目录失败", err)
		}
		cleanup = func() { os.RemoveAll(dir) }
		*dbPath = filepath.Join(dir, "sim.db")
	}
	defer cleanup()

	st, err := store.Open(*dbPath)
	if err != nil {
		fail("打开数据库失败", err)
	}
	defer st.Close()

	engine, err := rules.New()
	if err != nil {
		fail("编译规则失败", err)
	}
	skills, err := skill.Load()
	if err != nil {
		fail("加载技能失败", err)
	}

	activity.Init(activity.Deps{
		Store: st, Rules: engine, Skills: skills, Log: lg, MockMode: true, CostSink: st,
	})

	cases := []struct {
		title       string
		needsReview bool
		in          model.Input
	}{
		{
			title:       "M1 授权渠道：低置信度 → 人工复核 → 保内",
			needsReview: true,
			in: model.Input{
				CaseNo: "CASE-SIM-001", SN: "SN-M1-0001",
				Description: "laser no output, power curve is flat",
				Locale:      "en-US", Channel: "support_center",
			},
		},
		{
			title: "P2 授权渠道 + Care：高置信度 → 跳过人工",
			in: model.Input{
				CaseNo: "CASE-SIM-002", SN: "SN-P2-0002",
				Description: "laser output weak, water temperature high",
				Locale:      "de-DE", Channel: "support_center",
			},
		},
		{
			title: "F2 非授权转售：高置信度但保外，报价不为 0",
			in: model.Input{
				CaseNo: "CASE-SIM-003", SN: "SN-F2-0003",
				Description: "smoke not exhausting",
				Locale:      "en-US", Channel: "email",
			},
		},
	}

	for _, c := range cases {
		fmt.Printf("\n\033[1m════ %s ════\033[0m\n", c.title)
		runOne(c.in, c.needsReview)
	}
}

func runOne(in model.Input, needsReview bool) {
	var ts testsuite.WorkflowTestSuite
	ts.SetLogger(tlog.NewStructuredLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	env := ts.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflow.WorkOrder)
	env.RegisterActivity(activity.Intake)
	env.RegisterActivity(activity.Diagnose)
	env.RegisterActivity(activity.Precheck)
	env.RegisterActivity(activity.Warranty)
	env.RegisterActivity(activity.Quote)
	env.RegisterActivity(activity.ReleaseAllocation)
	env.RegisterActivity(activity.CreateApprovalTask)
	env.RegisterActivity(activity.Settle)

	// 人工复核：只在低置信度场景发信号，否则历史里会出现一条无意义的"已复核"
	if needsReview {
		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(workflow.SignalHumanReview, model.ReviewDecision{
				Approved: true, Reviewer: "supervisor",
			})
		}, 10*time.Millisecond)
	}

	// 备件锁定后推进：取消看门狗
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalStepAdvance, model.StepAdvance{Step: "precheck"})
	}, 20*time.Millisecond)

	// 路径决策：人工选择寄修
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.SignalPathDecision, model.PathDecision{
			Path: model.PathRepair, Reviewer: "supervisor",
		})
	}, 30*time.Millisecond)

	env.ExecuteWorkflow(workflow.WorkOrder, in)

	var res model.Result
	if err := env.GetWorkflowResult(&res); err != nil {
		fmt.Println("  工作流失败:", err)
		return
	}
	printResult(res)
}

func printResult(r model.Result) {
	if r.Diagnosis != nil {
		fmt.Printf("  诊断        : %s  置信度 %.3f（规则 %.2f / 一致 %.2f / 证据 %.2f）\n",
			r.Diagnosis.FaultCode, r.Diagnosis.Confidence,
			r.Diagnosis.Parts.RuleHitRatio, r.Diagnosis.Parts.SampleConsistency, r.Diagnosis.Parts.EvidenceCoverage)
		fmt.Printf("  排查技能    : %s v%d，自动步骤遵循 %.0f%%",
			r.Diagnosis.SkillName, r.Diagnosis.SkillVersion, r.Diagnosis.Adherence*100)
		if len(r.Diagnosis.PendingSteps) > 0 {
			fmt.Printf("，待用户确认 %v", r.Diagnosis.PendingSteps)
		}
		fmt.Println()
		if len(r.Diagnosis.RequiredBOM) > 0 {
			names := ""
			for _, p := range r.Diagnosis.RequiredBOM {
				names += p.SKU + " "
			}
			fmt.Printf("  建议备件    : %s（BOM 外 SKU 已被丢弃）\n", names)
		}
	}
	if r.Precheck != nil {
		fmt.Printf("  备件预检    : available=%v 建议锁定=%v\n", r.Precheck.Available, r.Precheck.Allocated)
	}
	if r.Warranty != nil {
		fmt.Printf("  保修判定    : in_warranty=%v covered_by=%s（%s）\n",
			r.Warranty.InWarranty, r.Warranty.CoveredBy, r.Warranty.Reason)
		fmt.Printf("  运费责任    : 寄修由 %s 承担\n", r.Warranty.ShippingResponsibility)
	}
	if r.Quote != nil {
		fmt.Printf("  报价        : %s %.2f（税 %.2f）\n", r.Quote.Currency, r.Quote.Total, r.Quote.Tax)
	}
	fmt.Printf("  最终节点    : %s / 路径 %s\n", r.Node, r.Path)
	fmt.Printf("  状态流水    : %v\n", r.History)
}

func fail(msg string, err error) {
	fmt.Printf("%s: %v\n", msg, err)
	os.Exit(1)
}
