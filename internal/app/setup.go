// Package app 负责进程启动时的依赖装配，避免 cmd 之间重复。
package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/encrypt"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/memory"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/secret"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
)

// TaskQueue 是 Temporal 的任务队列名。
const TaskQueue = "xtool-workorder"

// DBPath 解析 SQLite 路径。优先读 DB_PATH（容器里会是 /data/xtool.db），
// 否则用当前目录的 xtool.db。返回值是可直接交给 store.Open 的 DSN。
func DBPath() string {
	p := os.Getenv("DB_PATH")
	if p == "" {
		p = "xtool.db"
	}
	if strings.HasPrefix(p, "file:") || p == ":memory:" {
		return p
	}
	// SQLite 并发写会互相阻塞，统一挂上 busy_timeout
	return "file:" + p + "?_pragma=busy_timeout(5000)"
}

// OpenStore 按环境变量打开数据库：
//
//	DB_DRIVER=postgres → 用 DB_DSN（或 DATABASE_URL）
//	否则               → SQLite，路径取 DB_PATH
func OpenStore() (*store.Store, error) {
	if os.Getenv("DB_DRIVER") == "postgres" {
		dsn := os.Getenv("DB_DSN")
		if dsn == "" {
			dsn = os.Getenv("DATABASE_URL")
		}
		if dsn == "" {
			return nil, fmt.Errorf("DB_DRIVER=postgres 需要设置 DB_DSN 或 DATABASE_URL")
		}
		return store.OpenWith("postgres", dsn)
	}
	return store.Open(DBPath())
}

// Env 是装配好的运行环境。
type Env struct {
	Store *store.Store
	Rules *rules.Engine
	Log   *slog.Logger
	Mock  bool
	Close func()
}

// Setup 打开数据库、编译规则、配置模型网关。
func Setup(log *slog.Logger) (*Env, error) {
	// 密钥来源：有 VAULT_ADDR 走 Vault（Env 兜底），否则环境变量
	secret.SetDefault(secret.FromEnv(os.Getenv))

	st, err := OpenStore()
	if err != nil {
		return nil, err
	}
	engine, err := rules.New()
	if err != nil {
		st.Close()
		return nil, err
	}
	skills, err := skill.Load()
	if err != nil {
		st.Close()
		return nil, err
	}

	// 字段级加密：配了 DATA_ENCRYPTION_KEY 就启用，否则明文（本地开发）
	if k := secret.String("DATA_ENCRYPTION_KEY"); k != "" {
		box, err := encrypt.New(k)
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("DATA_ENCRYPTION_KEY 无效: %w", err)
		}
		encrypt.SetDefault(box)
		log.Info("field encryption enabled (case_memory)")
	} else {
		log.Warn("DATA_ENCRYPTION_KEY 未设置：case_memory 以明文存储")
	}
	log.Info("skills loaded", "count", len(skills.All()))

	mock := os.Getenv("LLM_MOCK") == "1"
	var completer llm.Completer
	if !mock {
		if c := llm.NewClientFromEnv(); c != nil {
			completer = c
			log.Info("model gateway: remote", "model", c.Model)
		} else {
			mock = true
		}
	}
	if mock {
		log.Warn("model gateway: 离线桩（未配置 LLM_BASE_URL/LLM_MODEL，或 LLM_MOCK=1）")
	}
	// 熔断器包在【每个 provider】上，而不是整条降级链外面：
	// 主模型连续失败熔断后，fallback 仍然可用（否则降级链在熔断时形同虚设）。
	threshold, _ := strconv.Atoi(os.Getenv("LLM_BREAKER_FAILURES"))
	cooldownS, _ := strconv.Atoi(os.Getenv("LLM_BREAKER_COOLDOWN_S"))
	withBreaker := func(c llm.Completer) llm.Completer {
		if threshold > 0 {
			return llm.NewBreaker(c, threshold, time.Duration(cooldownS)*time.Second)
		}
		return c
	}
	if threshold > 0 && completer != nil {
		log.Info("llm circuit breaker enabled", "threshold", threshold, "cooldown_s", cooldownS)
	}
	// 降级链：主模型失败时自动换 LLM_FALLBACK_MODEL（通常是更便宜的型号）
	if c, ok := completer.(*llm.Client); ok {
		primary := withBreaker(c)
		if fb := os.Getenv("LLM_FALLBACK_MODEL"); fb != "" && fb != c.Model {
			completer = llm.NewFallback(primary, withBreaker(c.WithModel(fb)))
			log.Info("llm fallback chain enabled", "primary", c.Model, "fallback", fb)
		} else {
			completer = primary
		}
	} else if completer != nil {
		completer = withBreaker(completer)
	}

	// 情景记忆：表为空时用内置历史案例播种，然后建内存索引。
	mem, err := buildMemory(st, log)
	if err != nil {
		st.Close()
		return nil, err
	}

	recall := os.Getenv("RECALL") != "off"

	woBudget := 0
	if v := os.Getenv("WORKORDER_TOKEN_BUDGET"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			woBudget = n
			log.Info("work order token budget", "tokens", n)
		}
	}

	ctxBudget := 0
	if v := os.Getenv("CTX_BUDGET"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ctxBudget = n
			log.Info("context budget", "tokens", n)
		}
	}

	activity.Init(activity.Deps{
		Store:                st,
		Rules:                engine,
		Skills:               skills,
		ContextBudget:        ctxBudget,
		Memory:               mem,
		RecallEnabled:        recall,
		CostSink:             st,
		WorkOrderTokenBudget: woBudget,
		LLM:                  completer,
		Log:                  log,
		MockMode:             mock,
	})

	if !recall {
		log.Info("memory recall disabled (RECALL=off)")
	}
	return &Env{Store: st, Rules: engine, Log: log, Mock: mock, Close: func() { _ = st.Close() }}, nil
}

// buildMemory 装配情景记忆索引。
//
// 冷启动（表为空）时用内置历史案例播种——没有播种的话第一次检索永远是空的，
// "长期记忆"看起来就像没实现。
func buildMemory(st *store.Store, log *slog.Logger) (*memory.Index, error) {
	ctx := context.Background()
	rows, err := st.ListCaseMemory(ctx, 1000)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		for _, c := range memory.SeedCases() {
			if err := st.SaveCaseMemory(ctx, store.CaseMemory{
				CaseNo: c.CaseNo, SN: c.SN, Model: c.Model,
				FaultCode: c.FaultCode, Description: c.Description, Resolution: c.Resolution,
				CreatedTS: c.CreatedAt.Unix(),
			}); err != nil {
				return nil, err
			}
		}
		rows, err = st.ListCaseMemory(ctx, 1000)
		if err != nil {
			return nil, err
		}
		log.Info("case memory seeded", "count", len(rows))
	}

	cases := make([]memory.Case, 0, len(rows))
	for _, r := range rows {
		cases = append(cases, memory.Case{
			CaseNo: r.CaseNo, SN: r.SN, Model: r.Model,
			FaultCode: r.FaultCode, Description: r.Description,
			Resolution: r.Resolution, CreatedAt: time.Unix(r.CreatedTS, 0),
		})
	}

	var embedder memory.Embedder
	if e := llm.NewEmbedderFromEnv(); e != nil {
		embedder = e
		log.Info("memory embedder: remote", "model", e.Model)
	} else {
		log.Warn("memory embedder: 未配置，退化为关键词检索")
	}

	idx := memory.NewIndex(cases, embedder)
	log.Info("case memory loaded", "cases", idx.Size())
	return idx, nil
}
