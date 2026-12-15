package main

import (
	"context"
	"log/slog"
	"os"
	"strings"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/worker"

	"xtool/agent-mvp/internal/activity"
	"xtool/agent-mvp/internal/app"
	"xtool/agent-mvp/internal/tracing"
	"xtool/agent-mvp/internal/workflow"
)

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

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel()}))
	slog.SetDefault(log)

	shutdownTracing, err := tracing.Setup(context.Background(), "xtool-worker")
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
	c, err := client.Dial(client.Options{HostPort: host})
	if err != nil {
		log.Error("temporal dial failed", "err", err, "hint", "先运行 temporal server start-dev")
		os.Exit(1)
	}
	defer c.Close()

	var workerInterceptors []interceptor.WorkerInterceptor
	if ti := tracing.TemporalInterceptor(log); ti != nil {
		workerInterceptors = append(workerInterceptors, ti)
	}
	w := worker.New(c, app.TaskQueue, worker.Options{Interceptors: workerInterceptors})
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
