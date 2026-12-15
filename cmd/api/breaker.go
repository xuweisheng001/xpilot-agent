package main

import (
	"context"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"

	"xtool/agent-mvp/internal/breaker"
)

// breakerAPI 给 Temporal 客户端包一层熔断。
//
// Temporal 不可用时，每个请求都会等满 grpc 超时（几秒到几十秒）；
// 熔断后直接返回 ErrOpen（handler 映射成 503），保护 API 进程的 goroutine。
type breakerAPI struct {
	inner   workflowAPI
	breaker *breaker.Breaker
}

func withBreaker(inner workflowAPI, threshold int, cooldown time.Duration) workflowAPI {
	if threshold <= 0 {
		return inner
	}
	return &breakerAPI{inner: inner, breaker: breaker.New(threshold, cooldown)}
}

func (b *breakerAPI) ExecuteWorkflow(ctx context.Context, opts client.StartWorkflowOptions, wf interface{}, args ...interface{}) (client.WorkflowRun, error) {
	if !b.breaker.Allow() {
		return nil, breaker.ErrOpen
	}
	run, err := b.inner.ExecuteWorkflow(ctx, opts, wf, args...)
	b.breaker.Record(err)
	return run, err
}

func (b *breakerAPI) QueryWorkflow(ctx context.Context, workflowID, runID, queryType string, args ...interface{}) (converter.EncodedValue, error) {
	if !b.breaker.Allow() {
		return nil, breaker.ErrOpen
	}
	v, err := b.inner.QueryWorkflow(ctx, workflowID, runID, queryType, args...)
	b.breaker.Record(err)
	return v, err
}

func (b *breakerAPI) SignalWorkflow(ctx context.Context, workflowID, runID, signalName string, arg interface{}) error {
	if !b.breaker.Allow() {
		return breaker.ErrOpen
	}
	err := b.inner.SignalWorkflow(ctx, workflowID, runID, signalName, arg)
	b.breaker.Record(err)
	return err
}
