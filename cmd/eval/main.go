// Command eval 跑离线评测：故障码 top-1 准确率、转人工率、延迟、token 成本。
//
// 这是"我测量过这个系统"的证据。没有这个数字，设计文档里写的"评测集前置"
// 就只是口号——面试时被问"准确率多少"会直接暴露。
//
// 用法：
//
//	go run ./cmd/eval            # 用 .env 里的真实模型
//	go run ./cmd/eval -mock      # 用离线桩，验证评测链路本身（不花钱）
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"strconv"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/agent"
	"xtool/agent-mvp/internal/cost"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/memory"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
)

// 各 case 的标注结果。
type evalCase struct {
	SN          string `json:"sn"`
	Description string `json:"description"`
	Want        string `json:"want"`
}

// 计价统一走 internal/cost，避免"评测一套算法、台账一套算法"——
// 两处算法一旦分叉，成本数字就不可信了（缓存折扣就是这么被漏掉的）。

type result struct {
	evalCase
	got           string
	confidence    float64
	needsHuman    bool
	degraded      bool
	latency       time.Duration
	usage         model.TokenUsage
	skillName     string
	skillVersion  int
	adherence     float64
	skillMatched  bool // 命中的是专属技能还是兜底技能
	ctxCompressed bool
	err           error
}

func main() {
	mock := flag.Bool("mock", false, "用离线桩跑评测链路（不调用外部模型）")
	recall := flag.Bool("recall", true, "是否启用情景记忆召回（用于 A/B 对比）")
	minAcc := flag.Float64("min-accuracy", 0, "最低准确率（0-1），低于它退出码非 0，用于 CI 门禁")
	file := flag.String("cases", filepath.Join("testdata", "diagnosis_cases.jsonl"), "评测集路径")
	out := flag.String("out", "", "把本次评测结果写成 JSON 存到该路径（入档用，如 docs/eval-results/latest.json）")
	flag.Parse()

	ctx := context.Background()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	tmp, err := os.MkdirTemp("", "xtool-eval")
	check(err)
	defer os.RemoveAll(tmp)

	st, err := store.Open(filepath.Join(tmp, "eval.db"))
	check(err)
	defer st.Close()

	engine, err := rules.New()
	check(err)

	skills, err := skill.Load()
	check(err)
	defaultSkillName := skills.Default().Name

	// 上下文预算：与 agent.DefaultSpec 保持一致，可用 CTX_BUDGET 覆盖
	ctxBudget := agent.DefaultSpec("eval").ContextBudget
	if v := os.Getenv("CTX_BUDGET"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ctxBudget = n
		}
	}

	var completer llm.Completer
	useMock := *mock
	modelName := "mock"
	if !useMock {
		if c := llm.NewClientFromEnv(); c != nil {
			completer = c
			modelName = c.Model
			fmt.Printf("模型: %s (%s)\n", c.Model, c.BaseURL)
		} else {
			useMock = true
		}
	}
	if useMock {
		fmt.Println("模型: 离线桩（未配置 LLM_* 或指定了 -mock）")
		fmt.Println("      注意：桩只按机型返回固定结论，下面的准确率仅用于验证评测链路，不代表模型能力")
	}

	// 情景记忆：用内置历史案例建索引。
	// 注意评测集与记忆库是两批不同的描述——否则召回等于开卷考试。
	seed := memory.SeedCases()
	for _, c := range seed {
		if err := st.SaveCaseMemory(ctx, store.CaseMemory{
			CaseNo: c.CaseNo, SN: c.SN, Model: c.Model, FaultCode: c.FaultCode,
			Description: c.Description, Resolution: c.Resolution, CreatedTS: c.CreatedAt.Unix(),
		}); err != nil {
			check(err)
		}
	}
	var embedder memory.Embedder
	if e := llm.NewEmbedderFromEnv(); e != nil {
		embedder = e
	}
	memIdx := memory.NewIndex(seed, embedder)
	fmt.Printf("情景记忆: %d 条历史案例，召回=%v，检索=%s\n", memIdx.Size(), *recall,
		map[bool]string{true: "向量", false: "关键词"}[embedder != nil])

	activity.Init(activity.Deps{
		Store: st, Rules: engine, Skills: skills, LLM: completer, Log: log,
		MockMode: useMock, ContextBudget: ctxBudget,
		Memory: memIdx, RecallEnabled: *recall,
	})

	cases, err := loadCases(*file)
	check(err)
	fmt.Printf("评测集: %s（%d 条）\n\n", *file, len(cases))

	results := make([]result, 0, len(cases))
	for i, c := range cases {
		dev, err := st.Device(ctx, c.SN)
		if err != nil {
			check(fmt.Errorf("用例 %d 的设备 %s 不存在: %w", i+1, c.SN, err))
		}
		// 先跑受理，拿到故障码候选——技能匹配用的是这一步的结果，
		// 而不是诊断结论本身（否则就是先射箭再画靶）。
		caseNo := fmt.Sprintf("EVAL-%02d", i+1)
		intake, intakeErr := activity.Intake(ctx, model.Input{
			CaseNo: caseNo, SN: c.SN, Description: c.Description, Locale: "en-US",
		})
		if intakeErr != nil {
			check(intakeErr)
		}

		snap := model.Snapshot{
			CaseNo: caseNo, SN: c.SN, Model: dev.Model,
			Locale: "en-US", Description: c.Description,
			FaultCodeCandidates: intake.FaultCodeCandidates,
		}

		start := time.Now()
		diag, err := activity.Diagnose(ctx, snap)
		elapsed := time.Since(start)

		r := result{
			evalCase: c, got: diag.FaultCode, confidence: diag.Confidence,
			needsHuman: diag.NeedsHuman, degraded: diag.Degraded,
			latency: elapsed, usage: diag.Usage, err: err,
			skillName: diag.SkillName, skillVersion: diag.SkillVersion,
			adherence: diag.Adherence, skillMatched: diag.SkillName != defaultSkillName,
			ctxCompressed: diag.ContextCompressed,
		}
		results = append(results, r)
		printRow(len(results), r)
	}

	acc := report(results, ctxBudget, modelName)
	passed := *minAcc <= 0 || acc >= *minAcc
	if *out != "" {
		rep := buildReport(results, acc, *minAcc, passed, modelName, useMock, *file)
		if err := writeReport(*out, rep); err != nil {
			fmt.Fprintf(os.Stderr, "写评测结果失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\n结果已写入: %s\n", *out)
	}
	if !passed {
		fmt.Printf("\n[门禁] 准确率 %.1f%% 低于阈值 %.1f%%\n", acc*100, *minAcc*100)
		os.Exit(1)
	}
}

// evalReport 是入档的评测结果（JSON）。与上一次结果对比可以看出改了 prompt /
// 模型 / 技能之后指标往哪走了。
type evalReport struct {
	At           string           `json:"at"`
	Model        string           `json:"model"`
	Mock         bool             `json:"mock"`
	CasesFile    string           `json:"cases_file"`
	Total        int              `json:"total"`
	Hit          int              `json:"hit"`
	Accuracy     float64          `json:"accuracy"`
	HumanRate    float64          `json:"human_rate"`
	Degraded     int              `json:"degraded"`
	MinAccuracy  float64          `json:"min_accuracy"`
	Passed       bool             `json:"passed"`
	CostUSD      float64          `json:"cost_usd"`
	PromptTokens int              `json:"prompt_tokens"`
	CompleteToks int              `json:"completion_tokens"`
	CachedTokens int              `json:"cached_tokens"`
	CacheRate    float64          `json:"cache_rate"`
	Results      []evalCaseResult `json:"results"`
}

type evalCaseResult struct {
	SN          string  `json:"sn"`
	Description string  `json:"description"`
	Want        string  `json:"want"`
	Got         string  `json:"got"`
	Correct     bool    `json:"correct"`
	Confidence  float64 `json:"confidence"`
	NeedsHuman  bool    `json:"needs_human"`
	Degraded    bool    `json:"degraded"`
	LatencyMS   int64   `json:"latency_ms"`
	PromptTok   int     `json:"prompt_tokens"`
	CompleteTok int     `json:"completion_tokens"`
	CachedTok   int     `json:"cached_tokens"`
	Skill       string  `json:"skill"`
	Adherence   float64 `json:"adherence"`
	Error       string  `json:"error,omitempty"`
}

func buildReport(results []result, acc, minAcc float64, passed bool, model string, mock bool, casesFile string) evalReport {
	rep := evalReport{
		At:          time.Now().UTC().Format(time.RFC3339),
		Model:       model,
		Mock:        mock,
		CasesFile:   casesFile,
		Total:       len(results),
		Accuracy:    acc,
		MinAccuracy: minAcc,
		Passed:      passed,
	}
	price := cost.PriceFor(model)
	var sum cost.Sum
	for _, r := range results {
		sum.Add(cost.Entry{
			Model: model, Prompt: r.usage.PromptTokens,
			Complete: r.usage.CompletionTokens, Cached: r.usage.CachedTokens,
		}, price)
		rep.PromptTokens += r.usage.PromptTokens
		rep.CompleteToks += r.usage.CompletionTokens
		rep.CachedTokens += r.usage.CachedTokens
		correct := r.err == nil && r.got == r.Want
		if correct {
			rep.Hit++
		}
		if r.needsHuman {
			rep.HumanRate++
		}
		if r.degraded {
			rep.Degraded++
		}
		cr := evalCaseResult{
			SN: r.SN, Description: r.Description, Want: r.Want, Got: r.got,
			Correct: correct, Confidence: r.confidence, NeedsHuman: r.needsHuman,
			Degraded: r.degraded, LatencyMS: r.latency.Milliseconds(),
			PromptTok: r.usage.PromptTokens, CompleteTok: r.usage.CompletionTokens,
			CachedTok: r.usage.CachedTokens, Skill: r.skillName, Adherence: r.adherence,
		}
		if r.err != nil {
			cr.Error = r.err.Error()
		}
		rep.Results = append(rep.Results, cr)
	}
	if rep.Total > 0 {
		rep.HumanRate = float64(rep.HumanRate) / float64(rep.Total)
	}
	rep.CostUSD = sum.Cost
	if rep.PromptTokens > 0 {
		rep.CacheRate = float64(rep.CachedTokens) / float64(rep.PromptTokens)
	}
	return rep
}

// writeReport 写 JSON 报告，自动建父目录。
func writeReport(path string, rep evalReport) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

func loadCases(path string) ([]evalCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []evalCase
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var c evalCase
		if err := json.Unmarshal(line, &c); err != nil {
			return nil, fmt.Errorf("解析 %s: %w", string(line), err)
		}
		out = append(out, c)
	}
	return out, sc.Err()
}

func printRow(i int, r result) {
	mark := "OK  "
	if r.err != nil {
		mark = "ERR "
	} else if r.got != r.Want {
		mark = "MISS"
	}
	fmt.Printf("%s %2d  %-16s → %-16s conf=%.2f 遵循=%.0f%% %5.1fs %5dtok  %s\n",
		mark, i, truncate(r.Description, 16), orDash(r.got),
		r.confidence, r.adherence*100, r.latency.Seconds(), r.usage.Total(), r.skillName)
}

func report(results []result, ctxBudget int, model string) float64 {
	price := cost.PriceFor(model)
	var (
		hit, total, human, degraded int
		matched, compressed         int
		adherenceSum                float64
		sum                         cost.Sum
		latencies                   []time.Duration
		inTok, outTok, cachedTok    int
		perClass                    = map[string][2]int{} // [正确, 总数]
	)
	for _, r := range results {
		total++
		pc := perClass[r.Want]
		pc[1]++
		if r.err == nil && r.got == r.Want {
			hit++
			pc[0]++
		}
		if r.needsHuman {
			human++
		}
		if r.degraded {
			degraded++
		}
		latencies = append(latencies, r.latency)
		inTok += r.usage.PromptTokens
		outTok += r.usage.CompletionTokens
		cachedTok += r.usage.CachedTokens
		sum.Add(cost.Entry{
			Model:    model,
			Prompt:   r.usage.PromptTokens,
			Complete: r.usage.CompletionTokens,
			Cached:   r.usage.CachedTokens,
		}, price)
		adherenceSum += r.adherence
		if r.skillMatched {
			matched++
		}
		if r.ctxCompressed {
			compressed++
		}
		perClass[r.Want] = pc
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })

	fmt.Println()
	fmt.Println("──────────────── 汇总 ────────────────")
	fmt.Printf("top-1 准确率      : %d/%d = %.1f%%\n", hit, total, pct(hit, total))
	fmt.Printf("转人工率          : %d/%d = %.1f%%（阈值 0.85）\n", human, total, pct(human, total))
	fmt.Printf("降级率            : %d/%d = %.1f%%\n", degraded, total, pct(degraded, total))
	fmt.Printf("技能覆盖率        : %d/%d = %.1f%%（命中专属技能，而非兜底）\n", matched, total, pct(matched, total))
	fmt.Printf("平均步骤遵循率    : %.1f%%（模型自报 checked_nodes 与技能步骤的集合比对）\n",
		adherenceSum/float64(total)*100)
	fmt.Printf("上下文压缩        : %d/%d 次触发（预算 %d token；可用 CTX_BUDGET 调整）\n",
		compressed, total, ctxBudget)
	fmt.Printf("延迟              : p50 %.1fs / p95 %.1fs（3 采样并发）\n",
		pctDur(latencies, 0.50).Seconds(), pctDur(latencies, 0.95).Seconds())

	avgIn, avgOut := inTok/total, outTok/total
	fmt.Printf("token             : 平均 %d in / %d out，合计 %d\n", avgIn, avgOut, inTok+outTok)
	fmt.Printf("成本              : 单次 $%.5f，全部 %d 次 $%.4f（%s 价目 $%.2f/M in、$%.2f/M cached、$%.2f/M out）\n",
		sum.Cost/float64(total), total, sum.Cost,
		model, price.InPerM, price.CachedPerM, price.OutPerM)
	cacheRate := 0.0
	if inTok > 0 {
		cacheRate = float64(cachedTok) / float64(inTok) * 100
	}
	fmt.Printf("缓存命中          : %d/%d = %.1f%% 输入 token（Prompt cache）\n",
		cachedTok, inTok, cacheRate)

	fmt.Println()
	fmt.Println("分类准确率：")
	classes := make([]string, 0, len(perClass))
	for k := range perClass {
		classes = append(classes, k)
	}
	sort.Strings(classes)
	for _, c := range classes {
		v := perClass[c]
		fmt.Printf("  %-16s %d/%d = %.0f%%\n", c, v[0], v[1], pct(v[0], v[1]))
	}
	return pct(hit, total) / 100
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b) * 100
}

func pctDur(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	idx := int(float64(len(ds)-1) * p)
	return ds[idx]
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func check(err error) {
	if err != nil {
		fmt.Println("fatal:", err)
		os.Exit(1)
	}
}
