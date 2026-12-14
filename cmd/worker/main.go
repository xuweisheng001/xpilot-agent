package main

import (
	"log/slog"
	"os"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/workflow"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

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

	w := worker.New(c, app.TaskQueue, worker.Options{})
	w.RegisterWorkflow(workflow.WorkOrder)

	// 只注册真实存在的 Activity：未注册的调用会让工作流直接失败，不会静默跳过
	w.RegisterActivity(activity.Intake)
	w.RegisterActivity(activity.Diagnose)
	w.RegisterActivity(activity.Precheck)
	w.RegisterActivity(activity.Warranty)
	w.RegisterActivity(activity.Quote)
	w.RegisterActivity(activity.ReleaseAllocation)
	w.RegisterActivity(activity.CreateApprovalTask)
	w.RegisterActivity(activity.Settle)

	log.Info("worker started", "queue", app.TaskQueue, "mock", env.Mock)
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Error("worker exited", "err", err)
		os.Exit(1)
	}
}
