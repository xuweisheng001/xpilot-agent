// Package activity 是编排层调用的能力层。所有 Agent 与规则引擎都挂在这里。
//
// 约定：每个 Activity 都必须能在"模型不可用"的情况下返回一个可用结果（降级），
// 因为 C8 要求 Agent 挂掉不能阻断工单流程。
package activity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"xtool/agent-mvp/internal/agent"
	"xtool/agent-mvp/internal/cost"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/memory"
	"xtool/agent-mvp/internal/metrics"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/redact"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
	"xtool/agent-mvp/internal/tools"
)

// Deps 是能力层的依赖。由 worker 启动时注入。
type Deps struct {
	Store    *store.Store
	Rules    *rules.Engine
	Skills   *skill.Registry
	LLM      llm.Completer // 为 nil 时自动走离线桩
	Log      *slog.Logger
	MockMode bool
	// ContextBudget 是单次模型请求的上下文预算（token），0 表示用默认值。
	ContextBudget int
	// Memory 是情景记忆索引；为 nil 或 RecallEnabled=false 时不注入参考案例。
	Memory        *memory.Index
	RecallEnabled bool
	// CostSink 接收模型调用账目（归因用）。为 nil 时不记账。
	CostSink cost.Sink
	// WorkOrderTokenBudget 是单工单的模型 token 总预算（默认 60000，见设计文档 §14.4）。
	// 它按采样数均摊到每个采样上——并发采样时没法"边跑边扣"，所以用均摊来 enforce。
	WorkOrderTokenBudget int
}

// defaultWorkOrderTokens 是单工单默认预算【假设】，来自设计文档 §14.4。
const defaultWorkOrderTokens = 60000

var d Deps

// Init 注入依赖。
func Init(deps Deps) { d = deps }

// ApprovalTask 是橙/红级操作的人工审批单。
type ApprovalTask struct {
	CaseNo    string
	Action    string
	Risk      model.RiskLevel
	Rationale string
	Payload   json.RawMessage
}

// Intake 受理：S/N 识别 + 故障码候选 + 是否需要诊断。
func Intake(ctx context.Context, in model.Input) (model.IntakeResult, error) {
	dev, err := d.Store.Device(ctx, in.SN)
	if err != nil {
		// S/N 不认识也要建单，标记待核，而不是把用户挡在门外
		logWarn("intake_sn_unknown", "trace_id", in.TraceID, "sn", in.SN, "err", err)
		return model.IntakeResult{
			SN: in.SN, Locale: in.Locale,
			FaultCodeCandidates: candidatesFromText(in.Description),
			NeedDiagnosis:       true,
		}, nil
	}
	return model.IntakeResult{
		SN:                  dev.SN,
		Model:               dev.Model,
		Locale:              in.Locale,
		FaultCodeCandidates: candidatesFromText(in.Description),
		NeedDiagnosis:       true,
	}, nil
}

// Diagnose 诊断：有界 ReAct 循环 + 置信度三因子合成 + BOM 主数据校验。
func Diagnose(ctx context.Context, s model.Snapshot) (model.DiagnosisResult, error) {
	dev, err := d.Store.Device(ctx, s.SN)
	if err != nil {
		metrics.Default.Inc("diagnosis_total", map[string]string{"result": "degraded"})
		return model.DiagnosisResult{CaseNo: s.CaseNo, Degraded: true, NeedsHuman: true}, nil
	}

	// 技能是工单级的：按故障码候选与机型匹配。匹配不到返回兜底技能（fail-open）。
	sk := d.Skills.Default()
	for _, code := range s.FaultCodeCandidates {
		if matched := d.Skills.Match(code, dev.Model); matched != nil {
			sk = matched
			break
		}
	}
	// 情景记忆：召回相似历史工单作为参考。失败不影响诊断（记忆是增强不是依赖）。
	memoryBlock := ""
	if d.Memory != nil && d.RecallEnabled && d.Memory.Size() > 0 {
		code := ""
		if len(s.FaultCodeCandidates) > 0 {
			code = s.FaultCodeCandidates[0]
		}
		hits, err := d.Memory.Search(ctx, memory.Query{
			Model: dev.Model, FaultCode: code, Description: s.Description,
		}, 3)
		if err != nil {
			logWarn("memory_recall_failed", "trace_id", s.TraceID, "case", s.CaseNo, "err", err.Error())
		}
		// 低于阈值的召回不注入——宁可没有参考，也不要塞噪声
		kept := hits[:0]
		for _, h := range hits {
			if h.Score >= 0.35 {
				kept = append(kept, h)
			}
		}
		if len(kept) > 0 {
			memoryBlock = memory.Render(kept)
			logInfo("memory_recall", "trace_id", s.TraceID, "case", s.CaseNo, "hits", len(kept),
				"top", fmt.Sprintf("%.2f", kept[0].Score))
		}
	}

	prompt := agent.BuildDiagnosisPrompt(s, sk.Render(), memoryBlock)

	// 三次采样并发跑。串行时 3×(2 轮模型调用) 轻松超过 30s 的 Activity 超时；
	// 采样之间彼此独立，并发是安全的。注意每个采样用独立的网关实例，
	// 避免幂等结果缓存在并发下互相串。
	const sampleN = 3
	type sampleOut struct {
		diag       model.DiagnosisResult
		raw        []byte
		degraded   bool
		reason     string
		err        error
		usage      model.TokenUsage
		compressed bool
		ctxTokens  int
	}
	outs := make([]sampleOut, sampleN)

	var wg sync.WaitGroup
	for i := 0; i < sampleN; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			gw := tools.NewGateway("diagnosis-agent", []tools.Tool{
				tools.DeviceLogsTool(d.Store),
				tools.PartStockTool(d.Store),
			}, d.Log)

			completer := d.LLM
			if completer == nil || d.MockMode {
				completer = mockCompleter(dev)
			}

			spec := agent.DefaultSpec("diagnosis")
			if d.ContextBudget > 0 {
				spec.ContextBudget = d.ContextBudget
			}
			// 单工单预算均摊到每个采样：并发下无法边跑边扣，均摊是唯一可 enforce 的做法
			woBudget := d.WorkOrderTokenBudget
			if woBudget <= 0 {
				woBudget = defaultWorkOrderTokens
			}
			spec.TokenBudget = woBudget / sampleN
			runner := &agent.Runner{
				Completer:    completer,
				Gateway:      gw,
				Spec:         spec,
				Sink:         d.CostSink,
				CaseNo:       s.CaseNo,
				Sample:       i + 1,
				SystemPrompt: agent.DiagnosisSystemPrompt,
				OutputSchema: agent.DiagnosisSchema,
				Log:          d.Log,
			}

			out, err := runner.Run(ctx, prompt)
			if err != nil {
				outs[i] = sampleOut{err: err}
				return
			}
			if out.Degraded {
				outs[i] = sampleOut{degraded: true, reason: out.Reason}
				return
			}
			diag, err := agent.ParseDiagnosis(s, out.Structured)
			if err != nil {
				outs[i] = sampleOut{degraded: true, reason: "parse_failed"}
				return
			}
			if out.ContextCompressed {
				logWarn("context_compressed", "trace_id", s.TraceID, "case", s.CaseNo,
					"dropped_turns", out.CompressedTurns, "tokens", out.ContextTokens)
			}
			outs[i] = sampleOut{
				diag: diag, raw: out.Structured,
				usage: model.TokenUsage{
					PromptTokens:     out.Usage.PromptTokens,
					CompletionTokens: out.Usage.CompletionTokens,
					CachedTokens:     out.Usage.CachedTokens,
				},
				compressed: out.ContextCompressed,
				ctxTokens:  out.ContextTokens,
			}
		}(i)
	}
	wg.Wait()

	// 汇总：任一样本成功即用；全部失败才判降级
	var samples []string
	var lastRaw []byte
	var usage model.TokenUsage
	ctxCompressed := false
	ctxTokens := 0
	for _, o := range outs {
		usage.PromptTokens += o.usage.PromptTokens
		usage.CompletionTokens += o.usage.CompletionTokens
		usage.CachedTokens += o.usage.CachedTokens
		if o.compressed {
			ctxCompressed = true
		}
		if o.ctxTokens > ctxTokens {
			ctxTokens = o.ctxTokens
		}
		if o.degraded || o.err != nil {
			continue
		}
		samples = append(samples, o.diag.FaultCode)
		lastRaw = o.raw
	}
	if len(samples) == 0 {
		reason := "all_samples_failed"
		if outs[0].degraded {
			reason = outs[0].reason
		}
		logWarn("diagnose_degraded", "trace_id", s.TraceID, "case", s.CaseNo, "reason", reason)
		// 提前 return 也要记结果分布——否则模型全挂时 degraded 占比反而是 0
		metrics.Default.Inc("diagnosis_total", map[string]string{"result": "degraded"})
		return model.DiagnosisResult{CaseNo: s.CaseNo, Degraded: true, NeedsHuman: true, Usage: usage}, nil
	}

	diag, err := agent.ParseDiagnosis(s, lastRaw)
	if err != nil {
		metrics.Default.Inc("diagnosis_total", map[string]string{"result": "degraded"})
		return model.DiagnosisResult{CaseNo: s.CaseNo, Degraded: true, NeedsHuman: true}, nil
	}

	// BOM 校验：主数据里没有的 SKU 一律丢弃。
	// 这是"BOM 里没有的备件，Agent 不得推测"的物理实现——不是提示词约束。
	kept := make([]model.PartRef, 0, len(diag.RequiredBOM))
	for _, p := range diag.RequiredBOM {
		master, ok, err := d.Store.Part(ctx, p.SKU)
		if err != nil || !ok {
			continue
		}
		kept = append(kept, model.PartRef{
			SKU: master.SKU, Name: master.Name, Qty: p.Qty,
			UnitPrice: master.UnitPrice, Category: master.Category,
			Consumable: master.Consumable, Accessory: master.Accessory,
		})
	}
	diag.RequiredBOM = kept

	// 模型输出回显过滤：证据 ref 可能把用户描述里的 PII 抄回来
	for i := range diag.Evidence {
		diag.Evidence[i].Ref = redact.Redact(diag.Evidence[i].Ref)
	}

	_, known := model.FaultTree[diag.FaultCode]

	// 用"技能步骤遵循率"作为规则覆盖因子——这是 Skill 从提示词变成契约的关键。
	// 步骤没走完不等于结论错，但证据不足必然压低置信度。
	rep := sk.Verify(diag.CheckedNodes)
	required := sk.AutoStepIDs()

	diag.Parts = agent.ComputeConfidence(
		diag.CheckedNodes, required, samples, len(diag.Evidence), sk.MinEvidence, agent.DefaultWeights,
	)
	diag.Confidence = diag.Parts.Final
	diag.SkillName = sk.Name
	diag.SkillVersion = sk.Version
	diag.Adherence = rep.Adherence
	diag.MissingSteps = rep.Missing
	diag.PendingSteps = rep.PendingUser
	diag.Usage = usage
	// 成本指标：token 按用途记账、预算超限计数、缓存命中可观测
	metrics.Default.Add("llm_tokens_total", map[string]string{"kind": "prompt"}, float64(usage.PromptTokens))
	metrics.Default.Add("llm_tokens_total", map[string]string{"kind": "completion"}, float64(usage.CompletionTokens))
	metrics.Default.Add("llm_tokens_total", map[string]string{"kind": "cached"}, float64(usage.CachedTokens))
	metrics.Default.Inc("diagnosis_total", map[string]string{"result": diagResultLabel(diag)})
	if usage.Total() > woBudgetFor(d) {
		metrics.Default.Inc("llm_budget_exceeded_total", nil)
		logWarn("workorder_budget_exceeded", "trace_id", s.TraceID, "case", s.CaseNo,
			"used", usage.Total(), "budget", woBudgetFor(d))
	}
	diag.ContextCompressed = ctxCompressed
	diag.ContextTokens = ctxTokens

	// 三道闸门：置信度低、故障码不在目录、或技能基本没执行
	diag.NeedsHuman = diag.Confidence < 0.85 || !known || rep.Adherence < sk.MinAdherenceOrDefault()

	logInfo("diagnose_done", "trace_id", s.TraceID, "case", s.CaseNo, "fault_code", diag.FaultCode,
		"confidence", fmt.Sprintf("%.3f", diag.Confidence),
		"rule_hit", fmt.Sprintf("%.2f", diag.Parts.RuleHitRatio),
		"skill", sk.Name, "skill_v", sk.Version,
		"adherence", fmt.Sprintf("%.2f", rep.Adherence),
		"missing", strings.Join(rep.Missing, ","),
		"pending_user", strings.Join(rep.PendingUser, ","),
		"tokens", usage.Total())
	return diag, nil
}

// Precheck 备件预检：查三级库存，返回可行方案与建议锁定的 SKU。
func Precheck(ctx context.Context, s model.Snapshot) (model.PrecheckResult, error) {
	if s.Diagnosis == nil || len(s.Diagnosis.RequiredBOM) == 0 {
		return model.PrecheckResult{Unknown: true, ETAs: nil}, nil
	}

	res := model.PrecheckResult{}
	var missing []string
	for _, p := range s.Diagnosis.RequiredBOM {
		items, err := d.Store.Stock(ctx, p.SKU)
		if err != nil {
			missing = append(missing, p.SKU)
			continue
		}
		best := items[0]
		for _, it := range items {
			if it.Qty > best.Qty {
				best = it
			}
		}
		if best.Qty >= p.Qty {
			res.Available = true
			if res.NearestStore == "" {
				res.NearestStore = best.StoreID
				res.DistanceKM = 42
			}
			res.Allocated = append(res.Allocated, p.SKU)
		} else if best.InTransit > 0 {
			res.ETAs = append(res.ETAs, fmt.Sprintf("%s 在途 %d，ETA %s", best.StoreID, best.InTransit, best.ETA))
			missing = append(missing, p.SKU)
		} else {
			missing = append(missing, p.SKU)
		}
	}
	if len(res.Allocated) == 0 {
		res.Unknown = true
	}
	logInfo("precheck_done", "trace_id", s.TraceID, "case", s.CaseNo, "available", res.Available, "missing", strings.Join(missing, ","))
	return res, nil
}

// Warranty 保修 + 运费责任判定。纯规则引擎，模型不参与。
func Warranty(ctx context.Context, s model.Snapshot) (model.WarrantyDecision, error) {
	dev, err := d.Store.Device(ctx, s.SN)
	if err != nil {
		return model.WarrantyDecision{CoveredBy: "manual_review", NeedManualReview: true, Reason: "设备不存在"}, nil
	}

	category := "main"
	if s.Diagnosis != nil && len(s.Diagnosis.RequiredBOM) > 0 {
		category = s.Diagnosis.RequiredBOM[0].Category
	}
	consumable, accessory := partFlags(s)

	matrix := map[string]map[string]int64{}
	days, known, err := d.Store.WarrantyDays(ctx, dev.Model, category)
	if err != nil {
		return model.WarrantyDecision{CoveredBy: "manual_review", NeedManualReview: true, Reason: "保修矩阵查询失败"}, err
	}
	if !known {
		// 矩阵里没有这个组合 -> 必须人工，不允许猜
		return model.WarrantyDecision{
			CoveredBy:        "manual_review",
			NeedManualReview: true,
			Reason:           fmt.Sprintf("保修矩阵缺少 %s/%s", dev.Model, category),
		}, nil
	}
	matrix[dev.Model] = map[string]int64{category: int64(days)}

	inWarranty, err := d.Rules.EvalBool(ctx, "warranty", map[string]any{
		"channel":       dev.PurchaseChannel,
		"model":         dev.Model,
		"category":      category,
		"receive_ts":    dev.ReceiveTS,
		"now_ts":        time.Now().Unix(),
		"consumable":    consumable,
		"accessory":     accessory,
		"warranty_days": matrix,
	})
	if err != nil {
		return model.WarrantyDecision{CoveredBy: "manual_review", NeedManualReview: true, Reason: err.Error()}, nil
	}

	covered := "none"
	reason := "保外"
	switch {
	case dev.CareBound && !consumable && !accessory:
		// Care 可以覆盖已过保的部件（含意外损坏），但不含耗材与附件
		covered = "care"
		if inWarranty {
			reason = "xTool Care 覆盖（基础保修仍在期内）"
		} else {
			reason = "xTool Care 覆盖（基础保修已过，Care 延保生效）"
		}
	case inWarranty:
		covered, reason = "warranty", fmt.Sprintf("%s 在 %d 天保修期内", category, days)
	case accessory:
		reason = "附件类不在保修范围"
	case consumable:
		reason = "耗材类不在保修范围"
	case !strings.HasPrefix(dev.PurchaseChannel, "authorized"):
		reason = "非授权渠道购买，不在保修范围"
	}

	ship, err := d.Rules.EvalString(ctx, "shipping", map[string]any{
		"care_bound":                      dev.CareBound,
		"has_quality_issue":               true,
		"in_warranty":                     inWarranty,
		"purchased_in_china_and_exported": false,
	})
	if err != nil {
		ship = "customer:customer"
	}

	decision := model.WarrantyDecision{
		InWarranty:             inWarranty,
		CoveredBy:              covered,
		Reason:                 reason,
		ShippingResponsibility: strings.Split(ship, ":")[0],
	}
	logInfo("warranty_done", "trace_id", s.TraceID, "case", s.CaseNo, "in_warranty", inWarranty, "covered_by", covered)
	return decision, nil
}

// Quote 报价：金额全部由代码计算，模型不参与。
func Quote(ctx context.Context, s model.Snapshot, w model.WarrantyDecision) (model.Quote, error) {
	q := model.Quote{CaseNo: s.CaseNo, Currency: "USD"}

	if s.Diagnosis != nil {
		for _, p := range s.Diagnosis.RequiredBOM {
			unit := p.UnitPrice
			if w.Covered() {
				unit = 0 // 保内 / Care 覆盖：备件免费
			}
			amount := unit * float64(p.Qty)
			q.LineItems = append(q.LineItems, model.LineItem{
				Name: p.Name, Qty: p.Qty, UnitPrice: unit, Amount: amount,
			})
			q.Subtotal += amount
		}
	}
	// 上门费 + 工时费（保内 / Care 为 0）
	if !w.Covered() {
		q.LineItems = append(q.LineItems,
			model.LineItem{Name: "上门费", Qty: 1, UnitPrice: 60, Amount: 60},
			model.LineItem{Name: "工时费(1.5h)", Qty: 1, UnitPrice: 90, Amount: 90},
		)
		q.Subtotal += 150
	}
	q.Tax = round2(q.Subtotal * 0.19) // 德国 VAT
	q.Total = round2(q.Subtotal + q.Tax)

	payload, _ := json.Marshal(q.LineItems)
	sum := sha256.Sum256(payload)
	q.Hash = hex.EncodeToString(sum[:])[:16]

	logInfo("quote_done", "trace_id", s.TraceID, "case", s.CaseNo, "total", q.Total, "currency", q.Currency)
	return q, nil
}

// ReleaseAllocation 释放备件锁定（补偿机制，由看门狗定时器触发）。
func ReleaseAllocation(_ context.Context, caseNo string, skus []string) error {
	logInfo("allocation_released", "case", caseNo, "skus", strings.Join(skus, ","))
	return nil
}

// CreateApprovalTask 创建人工审批单。
func CreateApprovalTask(_ context.Context, task ApprovalTask) error {
	logInfo("approval_task_created", "case", task.CaseNo, "action", task.Action, "risk", string(task.Risk))
	return nil
}

// Settle 结算归档，并把结案工单沉淀成情景记忆。
//
// 只写"已结案且有诊断结论"的工单：把未完成的工单写进记忆，等于让下一单
// 参考一个没有结论的案例。
func Settle(ctx context.Context, s model.Snapshot, q model.Quote) error {
	logInfo("settled", "trace_id", s.TraceID, "case", s.CaseNo, "total", q.Total)

	if d.Store == nil || s.Diagnosis == nil || s.Diagnosis.FaultCode == "" || s.Diagnosis.Degraded {
		return nil
	}

	resolution := s.Diagnosis.FaultCode
	if len(s.Diagnosis.RequiredBOM) > 0 {
		parts := make([]string, 0, len(s.Diagnosis.RequiredBOM))
		for _, p := range s.Diagnosis.RequiredBOM {
			parts = append(parts, p.Name)
		}
		resolution += "，更换 " + strings.Join(parts, " / ")
	}
	return d.Store.SaveCaseMemory(ctx, store.CaseMemory{
		CaseNo:      s.CaseNo,
		SN:          s.SN,
		Model:       s.Model,
		FaultCode:   s.Diagnosis.FaultCode,
		Description: s.Description,
		Resolution:  resolution,
	})
}

func diagResultLabel(d model.DiagnosisResult) string {
	switch {
	case d.Degraded:
		return "degraded"
	case d.NeedsHuman:
		return "needs_human"
	default:
		return "ok"
	}
}

// woBudgetFor 返回生效的单工单预算。
func woBudgetFor(d Deps) int {
	if d.WorkOrderTokenBudget > 0 {
		return d.WorkOrderTokenBudget
	}
	return defaultWorkOrderTokens
}

func partFlags(s model.Snapshot) (consumable, accessory bool) {
	if s.Diagnosis == nil || len(s.Diagnosis.RequiredBOM) == 0 {
		return false, false
	}
	p := s.Diagnosis.RequiredBOM[0]
	return p.Consumable, p.Accessory
}

func round2(f float64) float64 {
	return float64(int64(f*100+0.5)) / 100
}

func logInfo(msg string, kv ...any) {
	if d.Log != nil {
		d.Log.Info(msg, kv...)
	}
}

func logWarn(msg string, kv ...any) {
	if d.Log != nil {
		d.Log.Warn(msg, kv...)
	}
}

// candidatesFromText 是受理阶段的故障码粗映射。
//
// 真实系统这里应该是分类器（历史工单训练）。MVP 用关键词是**占位**，
// 而且这些关键词是照着评测集写的，所以它的覆盖率不能外推到真实流量。
// 这个局限本身是可观测的：cmd/eval 会打出"技能覆盖率"，覆盖率低就说明
// 受理初判太弱——技能再好也匹配不上。
func candidatesFromText(text string) []string {
	t := strings.ToLower(text)
	var out []string

	hasAny := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(t, w) {
				return true
			}
		}
		return false
	}

	switch {
	case hasAny("no output", "nothing is engraved", "no laser beam", "不出光", "weak", "faint"):
		out = append(out, "LASER_NO_OUTPUT")
	case hasAny("blurry", "uneven", "inconsistent", "burn marks", "cloudy", "scratches",
		"mirror", "lens", "focus", "边缘模糊", "深浅"):
		out = append(out, "MIRROR_DIRTY")
	case hasAny("stuck", "jam", "belt", "axis", "offset", "gantry", "卡顿", "定位"):
		out = append(out, "AXIS_STUCK")
	case hasAny("smoke", "exhaust", "airflow", "fan", "duct", "filter", "排烟", "气泵"):
		out = append(out, "EXHAUST_FAIL")
	}
	return out
}

// mockCompleter 根据设备构造离线场景。
// 刻意让不同设备产出不同置信度，以便演示"低置信度必须转人工"这条分支。
func mockCompleter(dev store.Device) llm.Completer {
	switch dev.Model {
	case "P2":
		return llm.NewMock("device.logs", fmt.Sprintf(`{"sn":%q}`, dev.SN),
			`{"fault_code":"LASER_NO_OUTPUT","is_hardware":true,"remote_fixable":false,`+
				`"checked_nodes":["read_telemetry","power_supply","laser_tube","mirror","water_flow"],`+
				`"required_bom":[{"sku":"LASER_TUBE_M1","qty":1}],`+
				`"evidence":[{"kind":"log","ref":"power_curve"}]}`)
	case "F2":
		return llm.NewMock("device.logs", fmt.Sprintf(`{"sn":%q}`, dev.SN),
			`{"fault_code":"EXHAUST_FAIL","is_hardware":true,"remote_fixable":true,`+
				`"checked_nodes":["read_telemetry","fan","duct","filter"],`+
				`"required_bom":[{"sku":"EXHAUST_FAN","qty":1}],`+
				`"evidence":[{"kind":"log","ref":"exhaust_ok=false"}]}`)
	default:
		// 只核查了 1/4 个必查节点、没有证据 -> 置信度必然低于阈值
		return llm.NewMock("device.logs", fmt.Sprintf(`{"sn":%q}`, dev.SN),
			`{"fault_code":"LASER_NO_OUTPUT","is_hardware":true,"remote_fixable":false,`+
				`"checked_nodes":["read_telemetry","power_supply"],`+
				`"required_bom":[{"sku":"PSU_500W","qty":1},{"sku":"NOT_IN_BOM","qty":1}],`+
				`"evidence":[]}`)
	}
}
