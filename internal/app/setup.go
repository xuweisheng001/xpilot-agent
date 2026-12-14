// Package app 负责进程启动时的依赖装配，避免 cmd 之间重复。
package app

import (
	"log/slog"
	"os"
	"strconv"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/llm"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/skill"
	"xtool/agent-mvp/internal/store"
)

// TaskQueue 是 Temporal 的任务队列名。
const TaskQueue = "xtool-workorder"

// Env 是装配好的运行环境。
type Env struct {
	Store *store.Store
	Rules *rules.Engine
	Log   *slog.Logger
	Mock  bool
	Close func()
}

// Setup 打开数据库、编译规则、配置模型网关。
func Setup(log *slog.Logger, dbPath string) (*Env, error) {
	st, err := store.Open(dbPath)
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

	ctxBudget := 0
	if v := os.Getenv("CTX_BUDGET"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ctxBudget = n
			log.Info("context budget", "tokens", n)
		}
	}

	activity.Init(activity.Deps{
		Store:         st,
		Rules:         engine,
		Skills:        skills,
		ContextBudget: ctxBudget,
		LLM:           completer,
		Log:           log,
		MockMode:      mock,
	})

	return &Env{Store: st, Rules: engine, Log: log, Mock: mock, Close: func() { _ = st.Close() }}, nil
}
