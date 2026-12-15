// Command cost 读取 token 台账并做归因分析。
//
// 这个命令回答的是"token 涨得异常快怎么排查"：
// 先看哪个维度在涨（按 Agent / 按用途 / 按工单），再看那个维度的什么行为导致的。
//
// 用法：
//
//	go run ./cmd/cost            # 分析 xtool.db 里的账目
//	go run ./cmd/cost -db path   # 指定数据库
package main

import (
	"context"
	"flag"
	"fmt"
	"sort"

	"xtool/agent-mvp/internal/cost"
	"xtool/agent-mvp/internal/store"
)

func main() {
	dbPath := flag.String("db", "file:xtool.db", "SQLite 路径")
	flag.Parse()

	st, err := store.Open(*dbPath)
	if err != nil {
		fmt.Println("打开数据库失败:", err)
		return
	}
	defer st.Close()

	entries, err := st.CostEntries(context.Background())
	if err != nil {
		fmt.Println("读取台账失败:", err)
		return
	}
	if len(entries) == 0 {
		fmt.Println("台账为空。先跑一遍 cmd/demo 或 cmd/worker 产生数据。")
		return
	}

	rep := cost.Aggregate(entries, cost.DefaultPrices)

	fmt.Printf("账目 %d 条，涉及 %d 张工单\n\n", rep.Total.Calls, len(rep.Cases))

	fmt.Println("按 Agent：")
	printSum("  ", rep.ByAgent, rep.Total)

	fmt.Println("\n按用途：")
	printSum("  ", rep.ByPurpose, rep.Total)

	fmt.Printf("\n按工单：中位数 %d token，P95 %d token\n", rep.Median, rep.P95)
	if len(rep.Outliers) > 0 {
		fmt.Printf("异常工单（超过中位数 2 倍）：\n")
		for _, c := range rep.Outliers {
			ratio := float64(c.Sum.Total()) / float64(rep.Median)
			fmt.Printf("  %-24s %6d token  %.1fx  %d 次调用  $%.4f\n",
				c.CaseNo, c.Sum.Total(), ratio, c.Sum.Calls, c.Sum.Cost)
		}
	} else {
		fmt.Println("无异常工单。")
	}

	fmt.Printf("\n缓存命中率：%.1f%%（命中 %d / 输入 %d token）\n",
		rep.Total.CacheRate(), rep.Total.Cached, rep.Total.Prompt)
	fmt.Printf("合计成本    ：$%.4f（按 $%.2f/M in、$%.2f/M cached、$%.2f/M out 估算）\n",
		rep.Total.Cost, cost.DefaultPrices.InPerM, cost.DefaultPrices.CachedPerM, cost.DefaultPrices.OutPerM)

	fmt.Println("\n排查顺序建议：")
	fmt.Println("  1. 先看【按用途】——repair 占比高说明输出契约有问题，不是模型贵")
	fmt.Println("  2. 再看【异常工单】——通常是工具被拒/迭代次数异常导致的重复调用")
	fmt.Println("  3. 最后看【缓存命中率】——低于 50% 说明稳定前缀被破坏了")
}

func printSum(indent string, m map[string]cost.Sum, total cost.Sum) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return m[keys[i]].Total() > m[keys[j]].Total() })

	for _, k := range keys {
		v := m[k]
		share := 0.0
		if total.Total() > 0 {
			share = float64(v.Total()) / float64(total.Total()) * 100
		}
		fmt.Printf("%s%-14s %4d 次  %7d in  %5d cached  %5d out  %5.1f%%  $%.4f\n",
			indent, k, v.Calls, v.Prompt, v.Cached, v.Complete, share, v.Cost)
	}
}
