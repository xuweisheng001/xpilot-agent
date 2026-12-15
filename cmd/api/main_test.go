package main

// cmd/api 的测试。
//
// 这里之前是零测试——是覆盖率表里最大的洞。http handler 看起来"就是转发"，
// 但鉴权、路径参数、错误码、信号载荷类型这些恰好是最容易写错又最容易被忽略的地方。
//
// 三个 workflow handler 依赖 client.Client（几十个方法，无法 fake），
// 所以先把依赖收窄成 3 个方法的 workflowAPI 接口，再注测试替身。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"

	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/metrics"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/store"
	"xtool/agent-mvp/internal/workflow"
)

// ---- 测试替身 ----

type fakeWF struct {
	startOpts client.StartWorkflowOptions
	startArgs []interface{}
	startErr  error

	queryID     string
	queryResult model.Result
	queryErr    error

	signalID   string
	signalName string
	signalArg  interface{}
	signalErr  error
}

func (f *fakeWF) ExecuteWorkflow(_ context.Context, opts client.StartWorkflowOptions, _ interface{}, args ...interface{}) (client.WorkflowRun, error) {
	f.startOpts = opts
	f.startArgs = args
	if f.startErr != nil {
		return nil, f.startErr
	}
	return fakeRun{id: opts.ID}, nil
}

func (f *fakeWF) QueryWorkflow(_ context.Context, workflowID, _ string, _ string, _ ...interface{}) (converter.EncodedValue, error) {
	f.queryID = workflowID
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	return fakeEncoded{v: f.queryResult}, nil
}

func (f *fakeWF) SignalWorkflow(_ context.Context, workflowID, _ string, name string, arg interface{}) error {
	f.signalID, f.signalName, f.signalArg = workflowID, name, arg
	return f.signalErr
}

// fakeRun 嵌了 nil 接口：只覆写 GetID，其余方法用不到。
type fakeRun struct {
	client.WorkflowRun
	id string
}

func (f fakeRun) GetID() string { return f.id }

type fakeEncoded struct{ v model.Result }

func (fakeEncoded) HasValue() bool { return true }
func (f fakeEncoded) Get(p interface{}) error {
	if dst, ok := p.(*model.Result); ok {
		*dst = f.v
	}
	return nil
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatalf("打开测试库: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// ---- /healthz ----

func TestHealthzOK(t *testing.T) {
	st := newStore(t)
	h := healthzHandler(st)

	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest("GET", "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if body["status"] != "ok" || body["db"] != "ok" {
		t.Fatalf("响应体不对: %v", body)
	}
}

func TestHealthzDegradedWhenDBClosed(t *testing.T) {
	st := newStore(t)
	_ = st.Close()

	rec := httptest.NewRecorder()
	healthzHandler(st)(rec, httptest.NewRequest("GET", "/healthz", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("库不可用时应为 503，实际 %d", rec.Code)
	}
}

// ---- 鉴权 ----

func TestAuthNoTokenConfiguredPassesThrough(t *testing.T) {
	t.Setenv("API_TOKEN", "")
	h := withAuth(discardLog(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/workorders", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("未配置 token 时应放行，实际 %d", rec.Code)
	}
}

func TestAuthBearer(t *testing.T) {
	t.Setenv("API_TOKEN", "secret12")
	h := withAuth(discardLog(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		name string
		path string
		auth string
		want int
	}{
		{"无头", "/workorders", "", 401},
		{"错 token", "/workorders", "Bearer nope", 401},
		{"对 token", "/workorders", "Bearer secret12", 200},
		{"healthz 免鉴权", "/healthz", "", 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", tc.path, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("期望 %d，实际 %d", tc.want, rec.Code)
			}
		})
	}
}

// ---- /ask（意图分流）----

func TestAskRouted(t *testing.T) {
	st := newStore(t)
	eng, err := rules.New()
	if err != nil {
		t.Fatal(err)
	}
	h := askHandler(st, eng)

	req := httptest.NewRequest("POST", "/ask", strings.NewReader(`{"q":"SN-M1-0001 的保修期到什么时候？"}`))
	rec := httptest.NewRecorder()
	h(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["routed"] != true {
		t.Fatalf("应走直达路径: %v", body)
	}
	if body["tokens"].(float64) != 0 {
		t.Fatalf("直达路径不应消耗 token: %v", body)
	}
	if !strings.Contains(body["answer"].(string), "SN-M1-0001") {
		t.Fatalf("回答里应带设备号: %v", body["answer"])
	}
}

func TestAskNotRouted(t *testing.T) {
	st := newStore(t)
	eng, _ := rules.New()

	req := httptest.NewRequest("POST", "/ask", strings.NewReader(`{"q":"雕刻边缘模糊是什么原因"}`))
	rec := httptest.NewRecorder()
	askHandler(st, eng)(rec, req)

	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["routed"] != false {
		t.Fatalf("诊断类问题不应被规则截走: %v", body)
	}
}

func TestAskBadJSON(t *testing.T) {
	st := newStore(t)
	eng, _ := rules.New()

	req := httptest.NewRequest("POST", "/ask", strings.NewReader(`{`))
	rec := httptest.NewRecorder()
	askHandler(st, eng)(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("坏 JSON 应 400，实际 %d", rec.Code)
	}
}

// ---- /workorders ----

func TestStartWorkorder(t *testing.T) {
	wf := &fakeWF{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /workorders", startHandler(wf))

	req := httptest.NewRequest("POST", "/workorders",
		strings.NewReader(`{"sn":"SN-M1-0001","description":"laser no output","locale":"en-US"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}

	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	caseNo := body["case_no"]
	if caseNo == "" {
		t.Fatal("响应里缺少 case_no")
	}
	if body["workflow_id"] != "wo:"+caseNo {
		t.Fatalf("workflow_id 应为 wo:<case_no>，实际 %s", body["workflow_id"])
	}

	// 关键约束：workflow ID 必须用 wo: 前缀（查询与发信号都依赖它）
	if wf.startOpts.ID != "wo:"+caseNo {
		t.Fatalf("StartWorkflowOptions.ID 不对: %s", wf.startOpts.ID)
	}
	if wf.startOpts.TaskQueue != app.TaskQueue {
		t.Fatalf("TaskQueue 应为 %s，实际 %s", app.TaskQueue, wf.startOpts.TaskQueue)
	}

	in, ok := wf.startArgs[0].(model.Input)
	if !ok {
		t.Fatalf("第一个参数应是 model.Input，实际 %T", wf.startArgs[0])
	}
	if in.SN != "SN-M1-0001" || in.Description != "laser no output" {
		t.Fatalf("入参没透传: %+v", in)
	}
}

func TestStartWorkorderBadJSON(t *testing.T) {
	wf := &fakeWF{}
	req := httptest.NewRequest("POST", "/workorders", strings.NewReader(`{"sn":`))
	rec := httptest.NewRecorder()
	startHandler(wf)(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("坏 JSON 应 400，实际 %d", rec.Code)
	}
}

func TestStartWorkorderTemporalError(t *testing.T) {
	wf := &fakeWF{startErr: errors.New("temporal down")}
	req := httptest.NewRequest("POST", "/workorders", strings.NewReader(`{"sn":"SN-M1-0001"}`))
	rec := httptest.NewRecorder()
	startHandler(wf)(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("Temporal 失败应 500，实际 %d", rec.Code)
	}
}

// ---- GET /workorders/{no} ----

func TestQueryWorkorder(t *testing.T) {
	wf := &fakeWF{queryResult: model.Result{CaseNo: "CASE-1", Node: model.NodePathDecide}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /workorders/{no}", queryHandler(wf))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/workorders/CASE-1", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if wf.queryID != "wo:CASE-1" {
		t.Fatalf("查询的 workflow ID 应为 wo:CASE-1，实际 %s", wf.queryID)
	}
	var res model.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("响应不是合法 Result: %v", err)
	}
	if res.Node != model.NodePathDecide {
		t.Fatalf("节点不对: %s", res.Node)
	}
}

func TestQueryWorkorderNotFound(t *testing.T) {
	wf := &fakeWF{queryErr: errors.New("workflow not found")}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /workorders/{no}", queryHandler(wf))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/workorders/NOPE", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("查不到应 404，实际 %d", rec.Code)
	}
}

// ---- POST /workorders/{no}/signals/{name} ----

func TestSignalPayloadTypes(t *testing.T) {
	tests := []struct {
		name string
		body string
		want interface{}
	}{
		{workflow.SignalHumanReview, `{"approved":true,"reviewer":"sup"}`, model.ReviewDecision{Approved: true, Reviewer: "sup"}},
		{workflow.SignalPathDecision, `{"path":"repair","reviewer":"sup"}`, model.PathDecision{Path: model.PathRepair, Reviewer: "sup"}},
		{workflow.SignalStepAdvance, `{"step":"precheck"}`, model.StepAdvance{Step: "precheck"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wf := &fakeWF{}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /workorders/{no}/signals/{name}", signalHandler(wf))

			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/workorders/CASE-1/signals/"+tc.name, strings.NewReader(tc.body))
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
			}
			if wf.signalID != "wo:CASE-1" || wf.signalName != tc.name {
				t.Fatalf("信号目标不对: id=%s name=%s", wf.signalID, wf.signalName)
			}
			// 信号载荷必须是具体类型：workflow 侧按类型反序列化，传 any 会出错
			if got, ok := wf.signalArg.(model.ReviewDecision); tc.name == workflow.SignalHumanReview {
				if !ok || got != tc.want {
					t.Fatalf("载荷不对: %#v", wf.signalArg)
				}
			} else if got, ok := wf.signalArg.(model.PathDecision); tc.name == workflow.SignalPathDecision {
				if !ok || got != tc.want {
					t.Fatalf("载荷不对: %#v", wf.signalArg)
				}
			} else if got, ok := wf.signalArg.(model.StepAdvance); tc.name == workflow.SignalStepAdvance {
				if !ok || got != tc.want {
					t.Fatalf("载荷不对: %#v", wf.signalArg)
				}
			}
		})
	}
}

func TestSignalUnknownName(t *testing.T) {
	wf := &fakeWF{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /workorders/{no}/signals/{name}", signalHandler(wf))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/workorders/CASE-1/signals/whatever", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("未知信号应 400，实际 %d", rec.Code)
	}
}

func TestSignalTemporalError(t *testing.T) {
	wf := &fakeWF{signalErr: errors.New("boom")}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /workorders/{no}/signals/{name}", signalHandler(wf))

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/workorders/CASE-1/signals/human_review", strings.NewReader(`{"approved":true}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("Temporal 失败应 500，实际 %d", rec.Code)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	m := metrics.New()
	m.Inc("http_requests_total", map[string]string{"method": "GET", "path": "/healthz", "status": "200"})
	rec := httptest.NewRecorder()
	metricsHandler(m)(rec, httptest.NewRequest("GET", "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("Content-Type 应为 Prometheus 文本格式，实际 %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "# TYPE") {
		t.Fatal("输出应包含 Prometheus 类型注释")
	}
}

// RBAC：viewer 只能读，operator 能写，admin 才能看审计。
func TestRBAC(t *testing.T) {
	t.Setenv("API_TOKENS", "tok-v:viewer,tok-o:operator,tok-a:admin")
	t.Setenv("API_TOKEN", "")

	h := withAuth(discardLog(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name, method, path, token string
		want                      int
	}{
		{"viewer 读工单", "GET", "/workorders/C1", "tok-v", 200},
		{"viewer 建单", "POST", "/workorders", "tok-v", 403},
		{"operator 建单", "POST", "/workorders", "tok-o", 200},
		{"operator 看审计", "GET", "/audit", "tok-o", 403},
		{"admin 看审计", "GET", "/audit", "tok-a", 200},
		{"operator 看 pprof", "GET", "/debug/pprof/", "tok-o", 403},
		{"admin 看 pprof", "GET", "/debug/pprof/", "tok-a", 200},
		{"无 token", "GET", "/workorders/C1", "", 401},
		{"healthz 免鉴权", "GET", "/healthz", "", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("期望 %d，实际 %d", tc.want, rec.Code)
			}
		})
	}
}

type fakeAuditor struct{ entries []store.AuditEntry }

func (f *fakeAuditor) AddAudit(_ context.Context, e store.AuditEntry) error {
	f.entries = append(f.entries, e)
	return nil
}

func TestAuditWrittenOnCreate(t *testing.T) {
	fa := &fakeAuditor{}
	old := auditOut
	auditOut = fa
	defer func() { auditOut = old }()

	wf := &fakeWF{}
	req := httptest.NewRequest("POST", "/workorders",
		strings.NewReader(`{"sn":"SN-M1-0001","description":"laser no output"}`))
	req.RemoteAddr = "10.0.0.9:5555"
	req.Header.Set("User-Agent", "curl/8.0")
	rec := httptest.NewRecorder()
	startHandler(wf)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if len(fa.entries) != 1 {
		t.Fatalf("应写 1 条审计，实际 %d", len(fa.entries))
	}
	e := fa.entries[0]
	if e.Action != "workorder.create" || e.Result != "ok" || !strings.Contains(e.Meta, "SN-M1-0001") {
		t.Fatalf("审计内容不对: %+v", e)
	}
	if e.IP != "10.0.0.9" || e.UA != "curl/8.0" {
		t.Fatalf("审计应带 IP 与 UA: %+v", e)
	}
}

func TestClientIPFromXFF(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.9:5555"
	if got := clientIP(r); got != "10.0.0.9" {
		t.Fatalf("无 XFF 时取 RemoteAddr 去端口，实际 %q", got)
	}
	r.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	if got := clientIP(r); got != "203.0.113.7" {
		t.Fatalf("有 XFF 时取首段，实际 %q", got)
	}
}

// Temporal 连续失败触发熔断后，handler 应返回 503（可重试），而不是继续等超时。
func TestBreakerOnTemporalFailure(t *testing.T) {
	t.Setenv("API_TOKEN", "")
	fe := &failingWF{err: errors.New("temporal down")}
	wf := withBreaker(fe, 2, 30*time.Second)
	h := startHandler(wf)

	body := `{"sn":"SN-M1-0001","description":"laser no output"}`
	for i := 0; i < 2; i++ { // 前两次失败，达到阈值
		req := httptest.NewRequest("POST", "/workorders", strings.NewReader(body))
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("第 %d 次应 500，实际 %d", i+1, rec.Code)
		}
	}
	// 第三次：熔断中 → 503，且不再打到 Temporal
	req := httptest.NewRequest("POST", "/workorders", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("熔断后应 503，实际 %d", rec.Code)
	}
	if fe.calls != 2 {
		t.Fatalf("熔断期间不应再调用 Temporal，实际调用 %d 次", fe.calls)
	}
}

type failingWF struct {
	err   error
	calls int
}

func (f *failingWF) ExecuteWorkflow(context.Context, client.StartWorkflowOptions, interface{}, ...interface{}) (client.WorkflowRun, error) {
	f.calls++
	return nil, f.err
}
func (f *failingWF) QueryWorkflow(context.Context, string, string, string, ...interface{}) (converter.EncodedValue, error) {
	f.calls++
	return nil, f.err
}
func (f *failingWF) SignalWorkflow(context.Context, string, string, string, interface{}) error {
	f.calls++
	return f.err
}

// 行级权限：scoped token 只能操作 scopes 里的 S/N；过期 token 401。
func TestRBACScopeAndExpiry(t *testing.T) {
	past := time.Now().Add(-time.Hour).Unix()
	t.Setenv("API_TOKEN", "")
	t.Setenv("API_TOKENS", "scoped:operator:bob:SN-M1-0001:2099-01-01T00:00:00Z,expired:viewer:::1700000000")

	wf := &fakeWF{queryResult: model.Result{CaseNo: "C1", SN: "SN-M1-0001"}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /workorders", startHandler(wf))
	mux.HandleFunc("GET /workorders/{no}", queryHandler(wf))
	h := withAuth(discardLog(), mux)

	do := func(method, path, tok, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if c := do("POST", "/workorders", "scoped", `{"sn":"SN-M1-0001"}`); c != 200 {
		t.Fatalf("范围内 S/N 创建应 200，实际 %d", c)
	}
	if c := do("POST", "/workorders", "scoped", `{"sn":"SN-F2-0003"}`); c != 403 {
		t.Fatalf("范围外 S/N 创建应 403，实际 %d", c)
	}
	if c := do("GET", "/workorders/C1", "scoped", ""); c != 200 {
		t.Fatalf("范围内 S/N 查询应 200，实际 %d", c)
	}
	// 查询结果换成范围外的 S/N
	wf.queryResult = model.Result{CaseNo: "C2", SN: "SN-F2-0003"}
	if c := do("GET", "/workorders/C2", "scoped", ""); c != 403 {
		t.Fatalf("范围外 S/N 查询应 403，实际 %d", c)
	}
	if c := do("GET", "/workorders/C1", "expired", ""); c != 401 {
		t.Fatalf("过期 token 应 401，实际 %d", c)
	}
	_ = past
}

// token 生命周期：admin 签发 → 新 token 可用 → 吊销 → 401。
func TestTokenLifecycle(t *testing.T) {
	t.Setenv("API_TOKEN", "")
	t.Setenv("API_TOKENS", "adm:admin")

	st := newStore(t)
	wf := &fakeWF{queryResult: model.Result{CaseNo: "C1", SN: "SN-M1-0001"}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/tokens", tokenCreateHandler(st))
	mux.HandleFunc("POST /admin/tokens/{id}/revoke", tokenRevokeHandler(st))
	mux.HandleFunc("GET /workorders/{no}", queryHandler(wf))
	h := withAuthFor(discardLog(), st, mux)

	do := func(method, path, tok, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 非 admin 不能签发
	if c, _ := do("POST", "/admin/tokens", "", `{"role":"viewer"}`); c != 401 {
		t.Fatalf("未鉴权应 401，实际 %d", c)
	}

	code, body := do("POST", "/admin/tokens", "adm", `{"role":"viewer","subject":"bob"}`)
	if code != 200 {
		t.Fatalf("admin 签发应 200，实际 %d: %s", code, body)
	}
	var created struct {
		ID    int64  `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.Token == "" {
		t.Fatalf("响应不对: %s", body)
	}

	before := metrics.Default.Snapshot()["auth_requests_total{role=\"viewer\"}"]
	if c, _ := do("GET", "/workorders/C1", created.Token, ""); c != 200 {
		t.Fatalf("新 token 应可用，实际 %d", c)
	}
	// 使用统计：DB token 记 use_count，指标按角色计数
	rec, ok, err := st.LookupToken(context.Background(), hashToken(created.Token))
	if err != nil || !ok || rec.UseCount != 1 || rec.LastUsedTS == 0 {
		t.Fatalf("使用后应记调用次数: %+v ok=%v err=%v", rec, ok, err)
	}
	after := metrics.Default.Snapshot()["auth_requests_total{role=\"viewer\"}"]
	if after != before+1 {
		t.Fatalf("auth_requests_total 应 +1: before=%v after=%v", before, after)
	}

	// 吊销后立刻 401
	if c, _ := do("POST", "/admin/tokens/"+itoa64(created.ID)+"/revoke", "adm", ""); c != 200 {
		t.Fatalf("吊销应 200，实际 %d", c)
	}
	if c, _ := do("GET", "/workorders/C1", created.Token, ""); c != 401 {
		t.Fatalf("吊销后应 401，实际 %d", c)
	}
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
