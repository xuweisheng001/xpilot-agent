package activity

// activity 层之前没有测试——它是最重逻辑的一层（诊断、预检、保修、报价、回写），
// 但依赖 store / rules / skills / llm 四个东西，需要先装配再测。
//
// Deps.LLM 本来就是 llm.Completer 接口，所以注 llm.NewMock 就能完全离线跑。

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/metrics"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
)

func setup(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "act.db"))
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	eng, err := rules.New()
	if err != nil {
		t.Fatalf("编译规则: %v", err)
	}
	sk, err := skill.Load()
	if err != nil {
		t.Fatalf("加载技能: %v", err)
	}
	Init(Deps{
		Store:    st,
		Rules:    eng,
		Skills:   sk,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		MockMode: true,
	})
	return st
}

// ---- 受理 ----

func TestIntake_KnownDevice(t *testing.T) {
	setup(t)
	res, err := Intake(context.Background(), model.Input{
		CaseNo: "C1", SN: "SN-M1-0001", Description: "laser no output", Locale: "en-US",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "M1" {
		t.Fatalf("应识别出型号 M1，实际 %q", res.Model)
	}
	if !res.NeedDiagnosis {
		t.Fatal("应进入诊断")
	}
	if len(res.FaultCodeCandidates) == 0 || res.FaultCodeCandidates[0] != "LASER_NO_OUTPUT" {
		t.Fatalf("故障码候选不对: %v", res.FaultCodeCandidates)
	}
}

func TestIntake_UnknownSN(t *testing.T) {
	setup(t)
	res, err := Intake(context.Background(), model.Input{
		CaseNo: "C2", SN: "SN-NOPE-9999", Description: "laser no output", Locale: "en-US",
	})
	if err != nil {
		t.Fatalf("未知设备不应报错: %v", err)
	}
	if res.SN != "SN-NOPE-9999" || !res.NeedDiagnosis {
		t.Fatalf("未知设备也要建单并进诊断: %+v", res)
	}
}

func TestCandidatesFromText(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"laser no output", "LASER_NO_OUTPUT"},
		{"maybe weak output", "LASER_NO_OUTPUT"},
		{"不出光", "LASER_NO_OUTPUT"},
		{"engraving blurry", "MIRROR_DIRTY"},
		{"边缘模糊", "MIRROR_DIRTY"},
		{"gantry stuck", "AXIS_STUCK"},
		{"定位不准", "AXIS_STUCK"},
		{"smoke not exhausting", "EXHAUST_FAIL"},
		{"排烟不畅", "EXHAUST_FAIL"},
	}
	for _, tc := range cases {
		got := candidatesFromText(tc.text)
		if len(got) == 0 || got[0] != tc.want {
			t.Errorf("%q 应映射到 %s，实际 %v", tc.text, tc.want, got)
		}
	}
	if got := candidatesFromText("hello world"); len(got) != 0 {
		t.Errorf("无关描述不应产生候选: %v", got)
	}
}

// ---- 诊断 ----

func TestDiagnose_Mock(t *testing.T) {
	st := setup(t)
	Init(Deps{
		Store: st, Rules: nil, Skills: nil, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		MockMode: true, CostSink: st,
	})
	// 重新装入规则与技能（上面为了挂 CostSink 重设了 Deps）
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{
		Store: st, Rules: eng, Skills: sk, CostSink: st,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MockMode: true,
	})

	snap := model.Snapshot{
		CaseNo: "C-DIAG", SN: "SN-M1-0001", Model: "M1",
		Description: "laser no output", FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	}
	diag, err := Diagnose(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}

	if diag.FaultCode != "LASER_NO_OUTPUT" {
		t.Fatalf("故障码不对: %s", diag.FaultCode)
	}
	if diag.SkillName != "激光不出光排查" {
		t.Fatalf("没匹配到专属技能: %q", diag.SkillName)
	}
	if diag.Confidence <= 0 || diag.Confidence >= 0.85 {
		t.Fatalf("M1 只核查了 2/3 个自动步骤，置信度应低于阈值: %.3f", diag.Confidence)
	}
	if !diag.NeedsHuman {
		t.Fatal("低置信度必须标记 NeedsHuman")
	}
	if diag.Usage.Total() == 0 {
		t.Fatal("应记录 token 用量")
	}

	// BOM 校验：mock 里故意塞了 NOT_IN_BOM，必须被主数据过滤掉
	for _, p := range diag.RequiredBOM {
		if p.SKU == "NOT_IN_BOM" {
			t.Fatal("BOM 主数据外的 SKU 必须被丢弃")
		}
	}
	if len(diag.RequiredBOM) != 1 || diag.RequiredBOM[0].SKU != "PSU_500W" {
		t.Fatalf("应只保留 PSU_500W，实际 %+v", diag.RequiredBOM)
	}

	// 3 采样 × 2 轮 = 6 条账目
	if entries, _ := st.CostEntries(context.Background()); len(entries) != 6 {
		t.Fatalf("应记 6 条成本账目，实际 %d", len(entries))
	}
}

// 未知故障码有两道防线：
//  1. DiagnosisSchema 的 enum 直接不允许（模型输出会被校验打回，修复两次仍不过 → 降级）
//  2. 真漏进来了，Diagnose 里的 known 检查还会兜底转人工
//
// 这里验的是第一道：绕过 schema 是不可能的，所以"模型给了不存在的码"最终表现为降级。
func TestDiagnose_SchemaRejectsUnknownFaultCode(t *testing.T) {
	st := setup(t)
	bogus := llm.NewMock("device.logs", `{"sn":"SN-M1-0001"}`,
		`{"fault_code":"BOGUS_CODE","is_hardware":true,"remote_fixable":false,`+
			`"checked_nodes":["read_telemetry"],"required_bom":[],"evidence":[]}`)
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{
		Store: st, Rules: eng, Skills: sk, LLM: bogus, MockMode: false,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	diag, err := Diagnose(context.Background(), model.Snapshot{
		CaseNo: "C-BOGUS", SN: "SN-M1-0001", Model: "M1", Description: "something odd",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !diag.Degraded {
		t.Fatalf("枚举外的故障码应被 schema 拦下并降级: %+v", diag)
	}
	if !diag.NeedsHuman {
		t.Fatal("降级必须转人工")
	}
}

// ---- 备件预检 ----

func TestPrecheck(t *testing.T) {
	setup(t)

	snap := model.Snapshot{
		CaseNo: "C-PRE", SN: "SN-M1-0001",
		Diagnosis: &model.DiagnosisResult{
			FaultCode:   "LASER_NO_OUTPUT",
			RequiredBOM: []model.PartRef{{SKU: "PSU_500W", Qty: 1}},
		},
	}
	res, err := Precheck(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Available {
		t.Fatalf("PSU_500W 有货，应判可用: %+v", res)
	}
	if len(res.Allocated) != 1 || res.Allocated[0] != "PSU_500W" {
		t.Fatalf("应建议锁定 PSU_500W，实际 %v", res.Allocated)
	}
}

func TestPrecheck_NoBOM(t *testing.T) {
	setup(t)
	res, _ := Precheck(context.Background(), model.Snapshot{CaseNo: "C", SN: "SN-M1-0001"})
	if !res.Unknown {
		t.Fatal("没有 BOM 时应标记 Unknown")
	}
}

func TestPrecheck_UnknownSKU(t *testing.T) {
	setup(t)
	res, _ := Precheck(context.Background(), model.Snapshot{
		CaseNo: "C", SN: "SN-M1-0001",
		Diagnosis: &model.DiagnosisResult{RequiredBOM: []model.PartRef{{SKU: "NOPE", Qty: 1}}},
	})
	if res.Available || len(res.Allocated) != 0 || !res.Unknown {
		t.Fatalf("查不到的 SKU 不应判为可用: %+v", res)
	}
}

// ---- 保修判定 ----

func TestWarranty(t *testing.T) {
	setup(t)

	cases := []struct {
		name        string
		sn          string
		part        model.PartRef
		wantIn      bool
		wantCovered string
	}{
		{"M1 主件在保（100 天 / 365 天）", "SN-M1-0001",
			model.PartRef{SKU: "PSU_500W", Category: "main"}, true, "warranty"},
		{"M1 耗材不保", "SN-M1-0001",
			model.PartRef{SKU: "MIRROR_KIT", Category: "mirror", Consumable: true}, false, "none"},
		{"F2 非授权渠道", "SN-F2-0003",
			model.PartRef{SKU: "EXHAUST_FAN", Category: "main"}, false, "none"},
		{"P2 激光管过保但 Care 覆盖", "SN-P2-0002",
			model.PartRef{SKU: "LASER_TUBE_M1", Category: "laser_tube"}, false, "care"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := Warranty(context.Background(), model.Snapshot{
				CaseNo: "C-W", SN: tc.sn,
				Diagnosis: &model.DiagnosisResult{RequiredBOM: []model.PartRef{tc.part}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if w.InWarranty != tc.wantIn {
				t.Fatalf("in_warranty 期望 %v，实际 %v（%s）", tc.wantIn, w.InWarranty, w.Reason)
			}
			if w.CoveredBy != tc.wantCovered {
				t.Fatalf("covered_by 期望 %s，实际 %s（%s）", tc.wantCovered, w.CoveredBy, w.Reason)
			}
		})
	}
}

// 保修矩阵里没有的组合，必须转人工，不能猜。
func TestWarranty_UnknownCategoryNeedsManualReview(t *testing.T) {
	setup(t)
	w, err := Warranty(context.Background(), model.Snapshot{
		CaseNo: "C-W2", SN: "SN-M1-0001",
		Diagnosis: &model.DiagnosisResult{
			RequiredBOM: []model.PartRef{{SKU: "X", Category: "weird_category"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !w.NeedManualReview || w.CoveredBy != "manual_review" {
		t.Fatalf("矩阵缺组合时应转人工: %+v", w)
	}
}

// ---- 报价 ----

func TestQuote_CoveredIsZero(t *testing.T) {
	setup(t)
	snap := model.Snapshot{
		CaseNo: "C-Q1",
		Diagnosis: &model.DiagnosisResult{RequiredBOM: []model.PartRef{
			{SKU: "PSU_500W", Name: "500W 电源", Qty: 1, UnitPrice: 129},
		}},
	}
	q, err := Quote(context.Background(), snap, model.WarrantyDecision{InWarranty: true})
	if err != nil {
		t.Fatal(err)
	}
	if q.Total != 0 {
		t.Fatalf("保内应免费，实际 %.2f", q.Total)
	}
}

func TestQuote_NotCovered(t *testing.T) {
	setup(t)
	snap := model.Snapshot{
		CaseNo: "C-Q2",
		Diagnosis: &model.DiagnosisResult{RequiredBOM: []model.PartRef{
			{SKU: "EXHAUST_FAN", Name: "排风扇", Qty: 1, UnitPrice: 25},
		}},
	}
	w := model.WarrantyDecision{InWarranty: false}
	q, err := Quote(context.Background(), snap, w)
	if err != nil {
		t.Fatal(err)
	}
	// 25 备件 + 60 上门 + 90 工时 = 175，税 19% = 33.25，合计 208.25
	if q.Subtotal != 175 || q.Tax != 33.25 || q.Total != 208.25 {
		t.Fatalf("报价算错: %+v", q)
	}

	// 同样的输入必须得到同样的 hash（否则无法做幂等/对账）
	q2, _ := Quote(context.Background(), snap, w)
	if q.Hash != q2.Hash {
		t.Fatalf("报价 hash 不稳定: %s vs %s", q.Hash, q2.Hash)
	}
}

// ---- 结算回写情景记忆 ----

func TestSettle_WritesCaseMemory(t *testing.T) {
	st := setup(t)
	snap := model.Snapshot{
		CaseNo: "C-S1", SN: "SN-M1-0001", Model: "M1", Description: "laser no output",
		Diagnosis: &model.DiagnosisResult{
			FaultCode:   "LASER_NO_OUTPUT",
			RequiredBOM: []model.PartRef{{SKU: "PSU_500W", Name: "500W 电源", Qty: 1}},
		},
	}
	if err := Settle(context.Background(), snap, model.Quote{}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListCaseMemory(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.CaseNo == "C-S1" {
			found = true
			if !strings.Contains(r.Resolution, "更换") || !strings.Contains(r.Resolution, "500W 电源") {
				t.Fatalf("结案摘要应写明故障码与更换件: %q", r.Resolution)
			}
		}
	}
	if !found {
		t.Fatal("结算后应把工单写入情景记忆")
	}
}

func TestSettle_SkipsDegraded(t *testing.T) {
	st := setup(t)
	snap := model.Snapshot{
		CaseNo: "C-S2", SN: "SN-M1-0001",
		Diagnosis: &model.DiagnosisResult{FaultCode: "LASER_NO_OUTPUT", Degraded: true},
	}
	if err := Settle(context.Background(), snap, model.Quote{}); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListCaseMemory(context.Background(), 50)
	for _, r := range rows {
		if r.CaseNo == "C-S2" {
			t.Fatal("降级工单不应写入情景记忆（等于让下一单参考没有结论的案例）")
		}
	}
}

// 成本指标：诊断后应能看到 token 分项与诊断结果分布。
func TestDiagnoseRecordsMetrics(t *testing.T) {
	st := setup(t)
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{
		Store: st, Rules: eng, Skills: sk,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MockMode: true,
	})
	metrics.Default = metrics.New()

	if _, err := Diagnose(context.Background(), model.Snapshot{
		CaseNo: "C-M", SN: "SN-M1-0001", Model: "M1", Description: "laser no output",
		FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	metrics.Default.WritePrometheus(&buf)
	out := buf.String()
	// 注：llm_budget_exceeded_total 只在超限时才出现——未超限时不存在是正常的
	for _, want := range []string{"llm_tokens_total", `kind="prompt"`, "diagnosis_total"} {
		if !strings.Contains(out, want) {
			t.Errorf("指标缺少 %q:\n%s", want, out)
		}
	}
}

// trace_id 从 Input 一路带到 activity 日志里（用于从工单反查请求）。
func TestTraceIDInLogs(t *testing.T) {
	st := setup(t)
	var buf bytes.Buffer
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{
		Store: st, Rules: eng, Skills: sk,
		Log: slog.New(slog.NewTextHandler(&buf, nil)), MockMode: true,
	})

	// 用未知 SN 触发 intake_sn_unknown 日志（已知设备走成功路径不打印）
	_, err := Intake(context.Background(), model.Input{
		CaseNo: "C-TRACE", TraceID: "trace-abc", SN: "SN-NOPE-9999", Description: "laser no output",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "trace_id=trace-abc") {
		t.Fatalf("日志里应带 trace_id:\n%s", buf.String())
	}
	buf.Reset()

	if _, err := Diagnose(context.Background(), model.Snapshot{
		CaseNo: "C-TRACE", TraceID: "trace-abc", SN: "SN-M1-0001", Model: "M1",
		Description: "laser no output", FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "trace_id=trace-abc") {
		t.Fatalf("诊断日志里应带 trace_id:\n%s", buf.String())
	}
}

// 模型输出回显过滤：证据 ref 里若回显了 PII，出诊断前必须脱敏。
func TestDiagnoseRedactsEvidence(t *testing.T) {
	st := setup(t)
	withPII := llm.NewMock("device.logs", `{"sn":"SN-M1-0001"}`,
		`{"fault_code":"LASER_NO_OUTPUT","is_hardware":true,"remote_fixable":false,`+
			`"checked_nodes":["read_telemetry","power_supply"],`+
			`"required_bom":[],`+
			`"evidence":[{"kind":"log","ref":"user email zhangsan@example.com, sn SN-M1-0001"}]}`)
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{Store: st, Rules: eng, Skills: sk, LLM: withPII, MockMode: false,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})

	diag, err := Diagnose(context.Background(), model.Snapshot{
		CaseNo: "C-PII", TraceID: "t1", SN: "SN-M1-0001", Model: "M1",
		Description: "laser no output", FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(diag.Evidence) != 1 {
		t.Fatalf("应有 1 条证据，实际 %d", len(diag.Evidence))
	}
	ref := diag.Evidence[0].Ref
	if strings.Contains(ref, "zhangsan@example.com") || strings.Contains(ref, "SN-M1-0001") {
		t.Fatalf("证据里不应含 PII: %s", ref)
	}
	if !strings.Contains(ref, "[EMAIL]") || !strings.Contains(ref, "[SN]") {
		t.Fatalf("应替换为占位符: %s", ref)
	}
}

// 单工单预算超限：usage 超过 WorkOrderTokenBudget 时 llm_budget_exceeded_total 应 +1。
func TestDiagnoseBudgetExceededMetric(t *testing.T) {
	st := setup(t)
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{
		Store: st, Rules: eng, Skills: sk,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MockMode: true,
		// 均摊到 3 个采样后仍够跑完（>1240），但 3 个采样合计 9780 > 4000 → 超限
		WorkOrderTokenBudget: 4000,
	})
	metrics.Default = metrics.New()

	if _, err := Diagnose(context.Background(), model.Snapshot{
		CaseNo: "C-B", SN: "SN-M1-0001", Model: "M1", Description: "laser no output",
		FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Default.Snapshot()["llm_budget_exceeded_total"]; got != 1 {
		t.Fatalf("超限应记 1 次 llm_budget_exceeded_total，实际 %v", got)
	}
}

// 成本台账应带上应答模型名（按模型价目 + 看出是否发生了降级）。
func TestRunnerRecordsModelInLedger(t *testing.T) {
	st := setup(t)
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{
		Store: st, Rules: eng, Skills: sk,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MockMode: true,
		CostSink: st,
	})
	if _, err := Diagnose(context.Background(), model.Snapshot{
		CaseNo: "C-MODEL", SN: "SN-M1-0001", Model: "M1", Description: "laser no output",
		FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := st.CostEntries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.CaseNo != "C-MODEL" {
			continue
		}
		found = true
		if e.Model != "mock" {
			t.Fatalf("台账应记录应答模型名，实际 %q", e.Model)
		}
	}
	if !found {
		t.Fatal("应有 C-MODEL 的台账记录")
	}
}

// 模型全挂（提前 return 的降级路径）也必须记 diagnosis_total{result="degraded"}。
func TestDiagnoseAllSamplesFailedRecordsDegradedMetric(t *testing.T) {
	st := setup(t)
	eng, _ := rules.New()
	sk, _ := skill.Load()
	Init(Deps{
		Store: st, Rules: eng, Skills: sk,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MockMode: false,
		LLM: errCompleter{},
	})
	old := metrics.Default
	defer func() { metrics.Default = old }()
	metrics.Default = metrics.New()

	diag, err := Diagnose(context.Background(), model.Snapshot{
		CaseNo: "C-DOWN", SN: "SN-M1-0001", Model: "M1", Description: "laser no output",
		FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !diag.Degraded || !diag.NeedsHuman {
		t.Fatalf("应降级转人工: %+v", diag)
	}
	if got := metrics.Default.Snapshot()[`diagnosis_total{result="degraded"}`]; got != 1 {
		t.Fatalf("全失败路径应记 degraded 指标，实际 %v", metrics.Default.Snapshot())
	}
}

type errCompleter struct{}

func (errCompleter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, errors.New("model down")
}
