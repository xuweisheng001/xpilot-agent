package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.temporal.io/sdk/interceptor"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"

	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/auth"
	"xtool/agent-mvp/internal/breaker"
	"xtool/agent-mvp/internal/httpmw"
	"xtool/agent-mvp/internal/metrics"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/router"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/secret"
	"xtool/agent-mvp/internal/store"
	"xtool/agent-mvp/internal/tracing"
	"xtool/agent-mvp/internal/workflow"
)

// temporalClient 供 /metrics 抓队列积压用（main 里赋值）。
var temporalClient client.Client

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel()}))

	shutdownTracing, err := tracing.Setup(context.Background(), "xtool-api")
	if err != nil {
		log.Error("tracing setup failed", "err", err)
	} else {
		defer func() { _ = shutdownTracing(context.Background()) }()
	}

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
	var clientInterceptors []interceptor.ClientInterceptor
	if ti := tracing.TemporalInterceptor(log); ti != nil {
		clientInterceptors = append(clientInterceptors, ti)
	}
	c, err := client.Dial(client.Options{HostPort: host, Interceptors: clientInterceptors})
	if err != nil {
		log.Error("temporal dial failed", "err", err, "hint", "先运行 temporal server start-dev")
		os.Exit(1)
	}
	defer c.Close()

	m := metrics.Default

	temporalClient = c

	mux := http.NewServeMux()
	// 健康检查与指标不鉴权：容器探针与 Prometheus 抓取需要能匿名访问
	mux.HandleFunc("GET /healthz", healthzHandler(env.Store))
	// pprof 只给 admin（见 requiredRole）——profile 含内存内容，不能裸露
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	mux.HandleFunc("GET /metrics", metricsHandler(m))
	mux.HandleFunc("GET /audit", auditListHandler(env.Store))
	// token 管理（仅 admin，见 requiredRole）
	mux.HandleFunc("POST /admin/tokens", tokenCreateHandler(env.Store))
	mux.HandleFunc("GET /admin/tokens", tokenListHandler(env.Store))
	mux.HandleFunc("POST /admin/tokens/{id}/revoke", tokenRevokeHandler(env.Store))
	mux.HandleFunc("POST /admin/audit/archive", auditArchiveHandler(env.Store))
	auditOut = env.Store
	mux.HandleFunc("POST /ask", askHandler(env.Store, env.Rules))
	wf := withBreaker(c, intFromEnv("TEMPORAL_BREAKER_FAILURES"), time.Duration(intFromEnv("TEMPORAL_BREAKER_COOLDOWN_S"))*time.Second)
	mux.HandleFunc("POST /workorders", startHandler(wf))
	mux.HandleFunc("GET /workorders/{no}", queryHandler(wf))
	mux.HandleFunc("POST /workorders/{no}/signals/{name}", signalHandler(wf))

	handler := withAuthFor(log, env.Store, mux)
	// 限流：有 REDIS_ADDR 用 Redis（多副本共享计数），否则用内存（单实例）
	if rl := httpmw.EnvRedisLimiter(os.Getenv); rl != nil {
		handler = rl.Middleware(log, handler)
		log.Info("rate limiter enabled (redis)", "rps", os.Getenv("RATE_LIMIT_RPS"))
	} else if rl := httpmw.EnvRateLimiter(os.Getenv); rl != nil {
		handler = rl.Middleware(handler)
		log.Info("rate limiter enabled (memory)", "rps", os.Getenv("RATE_LIMIT_RPS"), "burst", os.Getenv("RATE_LIMIT_BURST"))
	}
	if n := intFromEnv("MAX_INFLIGHT"); n > 0 {
		handler = httpmw.Bulkhead(n, handler)
		log.Info("bulkhead enabled", "max_inflight", n)
	}
	if d := timeoutFromEnv(); d > 0 {
		handler = httpmw.Timeout(handler, d)
		log.Info("request timeout enabled", "seconds", d.Seconds())
	}
	// 最外层：记录所有请求的指标与访问日志（按 ACCESS_LOG_SAMPLE_RATE 抽样日志）
	sampleRate := 1.0
	if v := os.Getenv("ACCESS_LOG_SAMPLE_RATE"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			sampleRate = f
		}
	}
	handler = httpmw.InstrumentWithSampling(m, log, sampleRate, handler)
	// 最最外层：OTel server span（从 traceparent 提取上游上下文）
	handler = tracing.Middleware(handler)
	handler = httpmw.SecurityHeaders(handler)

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
		authOn := secret.String("API_TOKEN") != "" || secret.String("API_TOKENS") != ""
		log.Info("api listening", "addr", addr, "auth", authOn)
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

// auditListHandler 返回最近的审计记录（仅 admin 可访问，见 requiredRole）。
func auditListHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := st.ListAudits(r.Context(), 100)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, rows)
	}
}

// metricsHandler 以 Prometheus 文本格式输出指标：
// 计数器/直方图 + 派生比率 + 运行时指标 + Temporal 任务队列积压。
func metricsHandler(m *metrics.Metrics) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		m.WritePrometheus(w)
		m.WriteDerived(w)
		metrics.WriteRuntime(w)
		writeTaskQueueMetrics(r.Context(), w)
	}
}

// writeTaskQueueMetrics 把 Temporal 任务队列的积压/轮询器数暴露成 gauge。
// 失败时静默跳过（抓指标不能因为 Temporal 抖动就 500）。
func writeTaskQueueMetrics(ctx context.Context, w io.Writer) {
	if temporalClient == nil {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()

	desc, err := temporalClient.DescribeTaskQueueEnhanced(qctx, client.DescribeTaskQueueEnhancedOptions{
		TaskQueue:      app.TaskQueue,
		TaskQueueTypes: []client.TaskQueueType{client.TaskQueueTypeWorkflow, client.TaskQueueTypeActivity},
		ReportPollers:  true,
		ReportStats:    true,
	})
	if err != nil {
		return
	}

	fmt.Fprintln(w, "# TYPE temporal_taskqueue_backlog gauge")
	fmt.Fprintln(w, "# TYPE temporal_taskqueue_pollers gauge")
	for _, vi := range desc.VersionsInfo {
		for t, ti := range vi.TypesInfo {
			typ := "workflow"
			if t == client.TaskQueueTypeActivity {
				typ = "activity"
			}
			if ti.Stats != nil {
				fmt.Fprintf(w, "temporal_taskqueue_backlog{queue=%q,type=%q} %d\n",
					app.TaskQueue, typ, ti.Stats.ApproximateBacklogCount)
			}
			fmt.Fprintf(w, "temporal_taskqueue_pollers{queue=%q,type=%q} %d\n",
				app.TaskQueue, typ, len(ti.Pollers))
		}
	}
}

// healthzHandler 返回服务与数据库的存活状态，供容器 liveness/readiness 探针使用。
func healthzHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := st.Ping(r.Context()); err != nil {
			http.Error(w, `{"status":"degraded","db":"unreachable"}`, http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{"status": "ok", "db": "ok"})
	}
}

// withAuth 是 RBAC 鉴权：按角色控制读写。
//
// 配置 API_TOKENS="token:role,..."；兼容旧的 API_TOKEN（视为 admin）。
// 没有配置任何 token 时放行（本地开发），但打 WARN。
func withAuth(log *slog.Logger, next http.Handler) http.Handler {
	return withAuthFor(log, nil, next)
}

// withAuthFor 同 withAuth，但注入 DB token 查找（测试可传 nil）。
func withAuthFor(log *slog.Logger, envStore *store.Store, next http.Handler) http.Handler {
	pol := auth.FromEnv(func(k string) string { return secret.String(k) })
	// 运行时签发的 token 从 DB 查（env 的 API_TOKENS 是引导用）
	if envStore != nil {
		pol.SetDynamic(dynamicLookup(envStore))
	}
	if !pol.Enabled() {
		log.Warn("未设置 API_TOKEN / API_TOKENS：接口处于无鉴权状态，不要暴露到公网")
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 健康检查与指标免鉴权
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			next.ServeHTTP(w, r)
			return
		}
		ident, ok := pol.Authenticate(r)
		if !ok {
			audit(r, "", "auth", r.URL.Path, "denied", "invalid_or_expired_token")
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		need := requiredRole(r.Method, r.URL.Path)
		if !auth.Allow(ident.Role, need) {
			audit(r, ident.Actor(), "auth", r.URL.Path, "forbidden", "")
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
			return
		}
		// 使用统计：DB token 记调用次数/最近使用时间；指标按角色计数
		metrics.Default.Inc("auth_requests_total", map[string]string{"role": string(ident.Role)})
		if envStore != nil && ident.TokenID > 0 {
			if err := envStore.TouchToken(r.Context(), ident.TokenID); err != nil {
				log.Error("token_touch_failed", "token_id", ident.TokenID, "err", err)
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, ident)))
	})
}

type actorKey struct{}

// identityFrom 取出鉴权后的身份（没走 withAuth 时 ok=false）。
func identityFrom(r *http.Request) (auth.Identity, bool) {
	v, ok := r.Context().Value(actorKey{}).(auth.Identity)
	return v, ok
}

func actorFrom(r *http.Request) string {
	if id, ok := identityFrom(r); ok {
		return id.Actor()
	}
	return "anonymous"
}

// requiredRole 按方法/路径给出最低角色。
func requiredRole(method, path string) auth.Role {
	switch {
	case strings.HasPrefix(path, "/audit"), strings.HasPrefix(path, "/debug/"), strings.HasPrefix(path, "/admin/"):
		return auth.RoleAdmin
	case method == http.MethodGet:
		return auth.RoleViewer
	default:
		return auth.RoleOperator
	}
}

// clientIP 取 X-Forwarded-For 首段（反代场景），否则 RemoteAddr 去端口。
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// auditor 是审计写入的最小接口（*store.Store 实现）。nil 时静默跳过。
type auditor interface {
	AddAudit(ctx context.Context, e store.AuditEntry) error
}

var auditOut auditor

func audit(r *http.Request, actor, action, resource, result, meta string) {
	if auditOut == nil {
		return
	}
	if actor == "" {
		actor = actorFrom(r)
	}
	if err := auditOut.AddAudit(r.Context(), store.AuditEntry{
		Actor: actor, Action: action, Resource: resource, Result: result, Meta: meta,
		IP: clientIP(r), UA: r.UserAgent(), RequestID: httpmw.RequestID(r),
	}); err != nil {
		slog.Error("audit_write_failed", "action", action, "err", err)
	}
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
		// 行级权限：token 的 scopes 限定了可操作的 S/N
		if id, ok := identityFrom(r); ok && !id.CanAccessSN(req.SN) {
			audit(r, id.Actor(), "workorder.create", req.SN, "forbidden_scope", "")
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
			return
		}
		caseNo := "CASE-" + time.Now().Format("20060102-150405.000")
		in := model.Input{
			CaseNo:      caseNo,
			TraceID:     httpmw.RequestID(r),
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
			http.Error(w, err.Error(), statusFor(err))
			return
		}
		audit(r, "", "workorder.create", caseNo, "ok", "sn="+req.SN)
		writeJSON(w, map[string]any{"case_no": caseNo, "workflow_id": we.GetID()})
	}
}

func queryHandler(c workflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		no := r.PathValue("no")
		resp, err := c.QueryWorkflow(r.Context(), "wo:"+no, "", workflow.QueryState)
		if err != nil {
			// 熔断 → 503（可重试）；查无此单 → 404（保持原语义）
			if errors.Is(err, breaker.ErrOpen) {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		var res model.Result
		if err := resp.Get(&res); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// 行级权限：只能看自己 scopes 里的设备
		if id, ok := identityFrom(r); ok && !id.CanAccessSN(res.SN) {
			audit(r, id.Actor(), "workorder.query", res.CaseNo, "forbidden_scope", "sn="+res.SN)
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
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
			audit(r, "", "signal."+name, no, "error", err.Error())
			http.Error(w, err.Error(), statusFor(err))
			return
		}
		audit(r, "", "signal."+name, no, "ok", "")
		writeJSON(w, map[string]any{"ok": true})
	}
}

// logLevel 读 LOG_LEVEL（debug/info/warn/error），默认 info。
func logLevel() slog.Level {
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

func intFromEnv(key string) int {
	v, _ := strconv.Atoi(os.Getenv(key))
	return v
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

// statusFor 把下游熔断映射成 503（可重试），其余返回 500。
func statusFor(err error) int {
	if errors.Is(err, breaker.ErrOpen) {
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
