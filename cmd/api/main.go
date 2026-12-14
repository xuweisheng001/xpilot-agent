package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"time"

	"go.temporal.io/sdk/client"

	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/router"
	"xtool/agent-mvp/internal/rules"
	"xtool/agent-mvp/internal/store"
	"xtool/agent-mvp/internal/workflow"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	env, err := app.Setup(log, "file:xtool.db?_pragma=busy_timeout(5000)")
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

	mux := http.NewServeMux()
	mux.HandleFunc("POST /ask", askHandler(env.Store, env.Rules))
	mux.HandleFunc("POST /workorders", startHandler(c))
	mux.HandleFunc("GET /workorders/{no}", queryHandler(c))
	mux.HandleFunc("POST /workorders/{no}/signals/{name}", signalHandler(c))

	addr := os.Getenv("API_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log.Info("api listening", "addr", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Error("server exited", "err", err)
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

func startHandler(c client.Client) http.HandlerFunc {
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

func queryHandler(c client.Client) http.HandlerFunc {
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

func signalHandler(c client.Client) http.HandlerFunc {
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

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
