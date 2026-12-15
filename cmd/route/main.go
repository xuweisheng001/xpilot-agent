// Command route 演示并测量意图分流。
//
// 分流的价值不是"少调一次模型"，而是**把不需要推理的问题从概率系统里拿出来**——
// 保修期这类问题有确定答案，走模型既慢又可能编。
//
// 用法：
//
//	go run ./cmd/route            # 用内置用例
//	go run ./cmd/route -file x    # 自定义用例（jsonl: {"q":..,"want":..}）
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/cost"
	"xtool/agent-mvp/internal/router"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/store"
)

type askCase struct {
	Q    string `json:"q"`
	Want string `json:"want"`
}

// 单次"问答型"模型调用的估算开销【假设】。
// 依据：本项目实测单次模型调用约 1200-1800 输入 token（见 cmd/cost），
// 简单问答取低值。
const (
	estPromptTokens = 1200
	estOutputTokens = 150
)

func main() {
	file := flag.String("file", filepath.Join("testdata", "ask_cases.jsonl"), "用例路径")
	flag.Parse()

	st, err := store.Open(app.DBPath())
	if err != nil {
		fmt.Println("打开数据库失败:", err)
		return
	}
	defer st.Close()

	eng, err := rules.New()
	if err != nil {
		fmt.Println("编译规则失败:", err)
		return
	}

	cases, err := loadCases(*file)
	if err != nil {
		fmt.Println("读取用例失败:", err)
		return
	}

	ctx := context.Background()
	var routed, correct, falseRouted int

	fmt.Printf("用例 %d 条（%s）\n\n", len(cases), *file)
	for _, c := range cases {
		_, handled := router.Answer(ctx, st, eng, c.Q)
		d := router.Classify(c.Q)

		got := string(d.Intent)
		mark := "   "
		switch {
		case handled && c.Want == got:
			mark = "直达"
			routed++
			correct++
		case handled:
			// 走到了直达路径，但意图不匹配——这是危险的一类
			mark = "误判"
			falseRouted++
			routed++
		default:
			mark = "模型"
		}
		fmt.Printf("  %-4s %-55s → %-14s (期望 %s)\n", mark, truncate(c.Q, 55), got, c.Want)
	}

	prices := cost.DefaultPrices
	savedIn := routed * estPromptTokens
	savedOut := routed * estOutputTokens
	savedCost := float64(savedIn)/1e6*prices.InPerM + float64(savedOut)/1e6*prices.OutPerM

	fmt.Println()
	fmt.Println("──────────────── 汇总 ────────────────")
	fmt.Printf("分流比      : %d/%d = %.0f%%（规则直达，零 token、零幻觉）\n",
		routed, len(cases), pct(routed, len(cases)))
	fmt.Printf("意图判定    : %d/%d 正确\n", correct, routed)
	fmt.Printf("误分流      : %d（该走模型却被截走，这是分流最该避免的错误）\n", falseRouted)
	fmt.Printf("估算节省    : %d 次 × (%d in + %d out) ≈ %d token ≈ $%.4f\n",
		routed, estPromptTokens, estOutputTokens,
		savedIn+savedOut, savedCost)
	fmt.Println("\n注意：分流比的收益只在\"简单查询占比高\"时成立。真实流量里如果 80% 是")
	fmt.Println("      复杂诊断，分流比就会很低——所以这个指标必须从线上流量统计，")
	fmt.Println("      不能从构造的用例里推。")
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b) * 100
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func loadCases(path string) ([]askCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []askCase
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var c askCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, sc.Err()
}
