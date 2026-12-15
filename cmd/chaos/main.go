// Command chaos 是故障演练的自动注入器——docs/DRILL.md 的可执行版。
//
//	go run ./cmd/chaos                      # 跑全部进程内可注入的场景
//	go run ./cmd/chaos -scenario breaker    # 只跑一个
//
// 每个场景在真实代码路径上注入故障并校验预期行为；任一失败退出码非 0。
// 场景 6（Temporal 状态机重复/乱序事件）依赖 Temporal testsuite，
// 由 scripts/drill.sh 用 go test 触发。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/httpmw"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/metrics"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
)

type failingCompleter struct{}

func (failingCompleter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, errors.New("simulated provider outage")
}

func tempStore() (*store.Store, func()) {
	dir, err := os.MkdirTemp("", "xtool-chaos")
	if err != nil {
		panic(err)
	}
	st, err := store.Open(filepath.Join(dir, "chaos.db"))
	if err != nil {
		os.RemoveAll(dir)
		panic(err)
	}
	return st, func() {
		st.Close()
		os.RemoveAll(dir)
	}
}

func silentLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func initDeps(st *store.Store, c llm.Completer) {
	eng, err := rules.New()
	if err != nil {
		panic(err)
	}
	sk, err := skill.Load()
	if err != nil {
		panic(err)
	}
	activity.Init(activity.Deps{
		Store: st, Rules: eng, Skills: sk, LLM: c, Log: silentLog(), MockMode: false,
	})
}

func snap(caseNo string) model.Snapshot {
	return model.Snapshot{
		CaseNo: caseNo, SN: "SN-M1-0001", Model: "M1",
		Description:         "laser no output, power curve is flat",
		FaultCodeCandidates: []string{"LASER_NO_OUTPUT"},
	}
}

// 1. 模型不可用：诊断降级、转人工，指标 diagnosis_total{result="degraded"} 增长。
func scenarioModelDown() error {
	st, cleanup := tempStore()
	defer cleanup()

	old := metrics.Default
	defer func() { metrics.Default = old }()
	metrics.Default = metrics.New()

	initDeps(st, failingCompleter{})
	diag, err := activity.Diagnose(context.Background(), snap("CHAOS-MODEL-DOWN"))
	if err != nil {
		return fmt.Errorf("Diagnose 不应返回错误: %w", err)
	}
	if !diag.Degraded || !diag.NeedsHuman {
		return fmt.Errorf("应降级并转人工，实际 Degraded=%v NeedsHuman=%v", diag.Degraded, diag.NeedsHuman)
	}
	if got := metrics.Default.Snapshot()[`diagnosis_total{result="degraded"}`]; got < 1 {
		return fmt.Errorf("diagnosis_total{result=degraded} 未增长: %v", metrics.Default.Snapshot())
	}
	return nil
}

// 2. 连续失败 → 熔断器打开，后续调用快速失败（不等超时）。
func scenarioBreaker() error {
	b := llm.NewBreaker(failingCompleter{}, 2, time.Hour)
	if b == nil {
		return errors.New("breaker 未启用")
	}
	for i := 0; i < 2; i++ {
		_, err := b.Complete(context.Background(), llm.Request{})
		if err == nil || errors.Is(err, llm.ErrCircuitOpen) {
			return fmt.Errorf("第 %d 次应为普通失败，实际 %v", i+1, err)
		}
	}
	br, ok := b.(*llm.Breaker)
	if !ok || br.State() != "open" {
		return fmt.Errorf("连续 2 次失败后应 open，实际 %v", b)
	}
	if _, err := b.Complete(context.Background(), llm.Request{}); !errors.Is(err, llm.ErrCircuitOpen) {
		return fmt.Errorf("熔断后应返回 ErrCircuitOpen，实际 %v", err)
	}
	return nil
}

// 3. DB 不可用：Ping 失败（HTTP 层返回 503 由 cmd/api 的测试覆盖）。
func scenarioDBDown() error {
	st, cleanup := tempStore()
	defer cleanup()
	st.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := st.Ping(ctx); err == nil {
		return errors.New("库已关闭，Ping 应失败")
	}
	return nil
}

// 4. 客户端打满：突发 2 次放行，之后 429 + Retry-After；探针不受限流影响。
func scenarioRateLimit() error {
	rl := httpmw.NewRateLimiter(1, 2)
	srv := httptest.NewServer(rl.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	defer srv.Close()

	for i := 0; i < 2; i++ {
		resp, err := http.Get(srv.URL + "/workorders")
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("第 %d 次应 200，实际 %d", i+1, resp.StatusCode)
		}
	}
	resp, err := http.Get(srv.URL + "/workorders")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		return fmt.Errorf("第 3 次应 429，实际 %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		return errors.New("429 应带 Retry-After")
	}
	resp, err = http.Get(srv.URL + "/healthz")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/healthz 应免限流，实际 %d", resp.StatusCode)
	}
	return nil
}

// 5. 模型返回不合规输出：修复重试后仍失败 → Degraded，不把脏输出传给下游。
func scenarioBadOutput() error {
	st, cleanup := tempStore()
	defer cleanup()

	initDeps(st, llm.NewMock("device.logs", `{"sn":"SN-M1-0001"}`, "not json at all"))
	diag, err := activity.Diagnose(context.Background(), snap("CHAOS-BAD-OUTPUT"))
	if err != nil {
		return fmt.Errorf("Diagnose 不应返回错误: %w", err)
	}
	if !diag.Degraded || !diag.NeedsHuman {
		return fmt.Errorf("应降级并转人工，实际 Degraded=%v NeedsHuman=%v", diag.Degraded, diag.NeedsHuman)
	}
	if diag.FaultCode != "" {
		return fmt.Errorf("不应对脏输出给出故障码：%q", diag.FaultCode)
	}
	return nil
}

func main() {
	which := flag.String("scenario", "all", "要运行的场景：model-down|breaker|db-down|rate-limit|bad-output|all")
	flag.Parse()

	scenarios := []struct {
		name string
		fn   func() error
	}{
		{"model-down", scenarioModelDown},
		{"breaker", scenarioBreaker},
		{"db-down", scenarioDBDown},
		{"rate-limit", scenarioRateLimit},
		{"bad-output", scenarioBadOutput},
	}

	ran, failed := 0, 0
	for _, sc := range scenarios {
		if *which != "all" && *which != sc.name {
			continue
		}
		ran++
		if err := sc.fn(); err != nil {
			failed++
			fmt.Printf("[FAIL] %-12s %v\n", sc.name, err)
		} else {
			fmt.Printf("[PASS] %-12s\n", sc.name)
		}
	}
	if ran == 0 {
		fmt.Fprintf(os.Stderr, "未知场景 %q\n", *which)
		os.Exit(2)
	}
	if failed > 0 {
		os.Exit(1)
	}
}
