package tools_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/tools"
)

type fakeBackend struct{}

func (fakeBackend) DeviceLogs(_ context.Context, sn string) (tools.DeviceLog, error) {
	return tools.DeviceLog{SN: sn, Firmware: "v1", PowerCurve: []float64{0}, ErrorCodes: []string{"E1"}}, nil
}

func (fakeBackend) Stock(_ context.Context, sku string) ([]tools.StockInfo, error) {
	return []tools.StockInfo{{SKU: sku, StoreID: "DE-FRA", Qty: 3}}, nil
}

func newGW() *tools.Gateway {
	return tools.NewGateway("test-agent", []tools.Tool{
		tools.DeviceLogsTool(fakeBackend{}),
		tools.PartAllocateTool(),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// 白名单外的工具必须被硬拦，这是提示词注入的现实边界。
func TestGateway_RejectsUnknownTool(t *testing.T) {
	_, err := newGW().Invoke(context.Background(), "refund.execute", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("白名单外的工具应被拒绝")
	}
	var denied *tools.DeniedError
	if !asDenied(err, &denied) {
		t.Fatalf("期望 DeniedError，实际 %T: %v", err, err)
	}
}

// 橙级操作在没有审批时必须被拦，不能靠提示词"请不要调用"。
func TestGateway_DeniesOrangeWithoutApproval(t *testing.T) {
	_, err := newGW().Invoke(context.Background(), "part.allocate",
		json.RawMessage(`{"case_no":"C1","sku":"S1","qty":1}`))
	if err == nil {
		t.Fatal("无审批的橙级操作应被拒绝")
	}
	var denied *tools.DeniedError
	if !asDenied(err, &denied) {
		t.Fatalf("期望 DeniedError，实际 %T: %v", err, err)
	}
}

// 审批通过后同一操作应当放行。
func TestGateway_AllowsOrangeWithApproval(t *testing.T) {
	gw := newGW()
	gw.SetApprover(func(string, json.RawMessage) bool { return true })

	out, err := gw.Invoke(context.Background(), "part.allocate",
		json.RawMessage(`{"case_no":"C1","sku":"S1","qty":1}`))
	if err != nil {
		t.Fatalf("审批通过后应放行: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("输出为空")
	}
}

// 输入不符合 schema 必须拒绝，不能把脏参数发给下游。
func TestGateway_RejectsInvalidInput(t *testing.T) {
	_, err := newGW().Invoke(context.Background(), "device.logs", json.RawMessage(`{"sn":123}`))
	if err == nil {
		t.Fatal("sn 应为字符串，schema 校验应失败")
	}
}

// 绿级只读工具正常返回。
func TestGateway_GreenToolWorks(t *testing.T) {
	out, err := newGW().Invoke(context.Background(), "device.logs", json.RawMessage(`{"sn":"SN-1"}`))
	if err != nil {
		t.Fatalf("绿级工具应可用: %v", err)
	}
	var log tools.DeviceLog
	if err := json.Unmarshal(out, &log); err != nil {
		t.Fatalf("输出不是合法 JSON: %v", err)
	}
	if log.SN != "SN-1" {
		t.Fatalf("期望 SN-1，实际 %s", log.SN)
	}
}

func TestRiskRank(t *testing.T) {
	// 通过网关间接验证风险分级：红级必被拦
	gw := tools.NewGateway("x", []tools.Tool{
		tools.New(tools.Spec{
			Name:        "exchange.approve",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Risk:        model.RiskRed,
		}, func(context.Context, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		}),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := gw.Invoke(context.Background(), "exchange.approve", json.RawMessage(`{}`)); err == nil {
		t.Fatal("红级操作无审批应被拒绝")
	}
}

func asDenied(err error, target **tools.DeniedError) bool {
	for err != nil {
		if d, ok := err.(*tools.DeniedError); ok {
			*target = d
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
