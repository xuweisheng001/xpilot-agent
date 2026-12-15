package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"

	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/httpmw"
	"xtool/agent-mvp/internal/metrics"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/router"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/store"
	"xtool/agent-mvp/internal/workflow"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	env, err := app.Setup(log)
	if err != nil {
		log.Error("setup failed", "err", err)
		os.Exit(1)
	}
	defer env.Close()

	host := os.Getenv("TEMPORAL_HOST")
	if host == "" {
		host = "127.0.0.1:7233"
	}
	c, err := client.Dial(client.Options{HostPort: host})
	if err != nil {
		log.Error("temporal dial failed", "err", err, "hint", "先运行 temporal server start-dev")
		os.Exit(1)
	}
	defer c.Close()

	m := metrics.New()

	mux := http.NewServeMux()
	// 健康检查与指标不鉴权：容器探针与 Prometheus 抓取需要能匿名访问
	mux.HandleFunc("GET /healthz", healthzHandler(env.Store))
	mux.HandleFunc("GET /metrics", metricsHandler(m))
	mux.HandleFunc("POST /ask", askHandler(env.Store, env.Rules))
	mux.HandleFunc("POST /workorders", startHandler(c))
	mux.HandleFunc("GET /workorders/{no}", queryHandler(c))
	mux.HandleFunc("POST /workorders/{no}/signals/{name}", signalHandler(c))

	handler := withAuth(log, mux)
	if rl := httpmw.EnvRateLimiter(os.Getenv); rl != nil {
		handler = rl.Middleware(handler)
		log.Info("rate limiter enabled", "rps", os.Getenv("RATE_LIMIT_RPS"), "burst", os.Getenv("RATE_LIMIT_BURST"))
	}
	if d := timeoutFromEnv(); d > 0 {
		handler = httpmw.Timeout(handler, d)
		log.Info("request timeout enabled", "seconds", d.Seconds())
	}
	// 最外层：记录所有请求的指标与访问日志
	handler = httpmw.Instrument(m, log, handler)

	addr := os.Getenv("API_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	// 优雅关闭：收到 SIGINT/SIGTERM 后停止接新请求，等在飞请求结束。
	// 容器编排里滚动发布就是靠这个避免"杀容器丢掉正在处理的请求"。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Info("api listening", "addr", addr, "auth", os.Getenv("API_TOKEN") != "")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server exited", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Error("shutdown error", "err", err)
	}
}

// metricsHandler 以 Prometheus 文本格式输出指标。
func metricsHandler(m *metrics.Metrics) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		m.WritePrometheus(w)
	}
}

// healthzHandler 返回服务与数据库的存活状态，供容器 liveness/readiness 探针使用。
func healthzHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := st.Ping(); err != nil {
			http.Error(w, `{"status":"degraded","db":"unreachable"}`, http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{"status": "ok", "db": "ok"})
	}
}

// withAuth 给所有业务端点加 Bearer 鉴权。
//
// 没有配置 API_TOKEN 时放行（本地开发），但会打一条 WARN——
// 因为"忘了配 token 就上公网"是这类 demo 服务最常见的事故。
func withAuth(log *slog.Logger, next http.Handler) http.Handler {
	token := os.Getenv("API_TOKEN")
	if token == "" {
		log.Warn("API_TOKEN 未设置：接口处于无鉴权状态，不要暴露到公网")
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// askHandler 是意图分流的入口：能直达的直接回答（零 token），
// 直达不了才落回诊断流程。误分流的代价高于多花一次 token，所以判据保守。
func askHandler(st *store.Store, eng *rules.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Q string `json:"q"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		d := router.Classify(req.Q)
		answer, handled := router.Answer(r.Context(), st, eng, req.Q)
		if handled {
			writeJSON(w, map[string]any{
				"routed": true,
				"intent": string(d.Intent),
				"rule":   d.Rule,
				"answer": answer,
				"tokens": 0,
			})
			return
		}
		// 交给诊断 Agent（此处只返回判定，真正的编排在 /workorders）
		writeJSON(w, map[string]any{
			"routed": false,
			"intent": string(router.IntentUnknown),
			"note":   "需要诊断 Agent，请通过 POST /workorders 建单",
		})
	}
}

type startRequest struct {
	SN          string `json:"sn"`
	Description string `json:"description"`
	Locale      string `json:"locale"`
	Channel     string `json:"channel"`
}

// workflowAPI 是三个 handler 真正用到的 Temporal 能力。
// 收窄成接口是为了能注入测试替身——直接依赖 client.Client 的话，
// 这个接口有几十个方法，根本 fake 不了。
type workflowAPI interface {
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions, workflow interface{}, args ...interface{}) (client.WorkflowRun, error)
	QueryWorkflow(ctx context.Context, workflowID string, runID string, queryType string, args ...interface{}) (converter.EncodedValue, error)
	SignalWorkflow(ctx context.Context, workflowID string, runID string, signalName string, arg interface{}) error
}

func startHandler(c workflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req startRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		caseNo := "CASE-" + time.Now().Format("20060102-150405.000")
		in := model.Input{
			CaseNo:      caseNo,
			SN:          req.SN,
			Description: req.Description,
			Locale:      req.Locale,
			Channel:     req.Channel,
		}
		we, err := c.ExecuteWorkflow(r.Context(), client.StartWorkflowOptions{
			ID:        "wo:" + caseNo,
			TaskQueue: app.TaskQueue,
		}, workflow.WorkOrder, in)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"case_no": caseNo, "workflow_id": we.GetID()})
	}
}

func queryHandler(c workflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		no := r.PathValue("no")
		resp, err := c.QueryWorkflow(r.Context(), "wo:"+no, "", workflow.QueryState)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		var res model.Result
		if err := resp.Get(&res); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, res)
	}
}

func signalHandler(c workflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		no := r.PathValue("no")
		name := r.PathValue("name")

		var payload any
		switch name {
		case workflow.SignalHumanReview:
			var v model.ReviewDecision
			_ = json.NewDecoder(r.Body).Decode(&v)
			payload = v
		case workflow.SignalPathDecision:
			var v model.PathDecision
			_ = json.NewDecoder(r.Body).Decode(&v)
			payload = v
		case workflow.SignalStepAdvance:
			var v model.StepAdvance
			_ = json.NewDecoder(r.Body).Decode(&v)
			payload = v
		default:
			http.Error(w, "unknown signal: "+name, http.StatusBadRequest)
			return
		}

		if err := c.SignalWorkflow(r.Context(), "wo:"+no, "", name, payload); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	}
}

// timeoutFromEnv 读 REQUEST_TIMEOUT_S，未设置时默认 30s。
func timeoutFromEnv() time.Duration {
	if v := os.Getenv("REQUEST_TIMEOUT_S"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n <= 0 {
				return 0 // 显式关闭
			}
			return time.Duration(n) * time.Second
		}
	}
	return 30 * time.Second
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
