package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"xtool/agent-mvp/internal/model"
)

// DeviceLog 是设备云平台的遥测快照。真实系统里来自 40.5 万台联网设备。
type DeviceLog struct {
	SN         string    `json:"sn"`
	Firmware   string    `json:"firmware"`
	PowerCurve []float64 `json:"power_curve"`
	ErrorCodes []string  `json:"error_codes"`
	ExhaustOK  bool      `json:"exhaust_ok"`
	WaterTempC float64   `json:"water_temp_c"`
}

// StockInfo 是某仓库对某 SKU 的库存。
type StockInfo struct {
	SKU       string `json:"sku"`
	StoreID   string `json:"store_id"`
	Qty       int    `json:"qty"`
	InTransit int    `json:"in_transit"`
	ETA       string `json:"eta"`
}

// Backend 是工具层依赖的最小 ERP 能力集。
// 由 store 实现；tools 不反向依赖 store，避免耦合。
type Backend interface {
	DeviceLogs(ctx context.Context, sn string) (DeviceLog, error)
	Stock(ctx context.Context, sku string) ([]StockInfo, error)
}

const jsonObject = `"type":"object","additionalProperties":false`

// DeviceLogsTool 读取设备日志与遥测（绿级，只读）。
func DeviceLogsTool(b Backend) Tool {
	return New(Spec{
		Name:        ToolDeviceLogs,
		Description: "读取设备遥测与错误码。诊断时优先于向用户提问。",
		InputSchema: json.RawMessage(`{` + jsonObject + `,"properties":{"sn":{"type":"string"}},"required":["sn"]}`),
		OutputSchema: json.RawMessage(`{` + jsonObject + `,"properties":{` +
			`"sn":{"type":"string"},"firmware":{"type":"string"},` +
			`"power_curve":{"type":"array","items":{"type":"number"}},` +
			`"error_codes":{"type":"array","items":{"type":"string"}},` +
			`"exhaust_ok":{"type":"boolean"},"water_temp_c":{"type":"number"}},"required":["sn"]}`),
		FailureModes: []FailureMode{
			{Code: "SN_NOT_FOUND", When: "S/N 未注册", Retriable: false, AgentHint: "请用户重新拍照上传 S/N，或手动核对"},
			{Code: "DEVICE_OFFLINE", When: "设备未联网", Retriable: false, AgentHint: "转为纯问答模式，并降低结论置信度"},
		},
		Risk:       model.RiskGreen,
		Scopes:     []string{"device:read"},
		Idempotent: true,
	}, func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
		var in struct {
			SN string `json:"sn"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("解析参数: %w", err)
		}
		log, err := b.DeviceLogs(ctx, in.SN)
		if err != nil {
			return nil, err
		}
		return json.Marshal(log)
	})
}

// PartStockTool 查询三级库存（绿级，只读）。
func PartStockTool(b Backend) Tool {
	return New(Spec{
		Name:         "part.stock",
		Description:  "查询某 SKU 在各仓库的现货与在途数量。",
		InputSchema:  json.RawMessage(`{` + jsonObject + `,"properties":{"sku":{"type":"string"}},"required":["sku"]}`),
		OutputSchema: json.RawMessage(`{` + jsonObject + `,"properties":{"items":{"type":"array","items":{"type":"object"}}},"required":["items"]}`),
		FailureModes: []FailureMode{
			{Code: "SKU_NOT_FOUND", When: "SKU 不在主数据", Retriable: false, AgentHint: "不得推测替代件，交备件团队确认"},
		},
		Risk:       model.RiskGreen,
		Scopes:     []string{"part:read"},
		Idempotent: true,
	}, func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
		var in struct {
			SKU string `json:"sku"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("解析参数: %w", err)
		}
		items, err := b.Stock(ctx, in.SKU)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"items": items})
	})
}

// PartAllocateTool 锁定备件（橙级，需人工审批）。
//
// 这条工具在 MVP 里默认走不通——网关会返回 DeniedError。这不是没写完，
// 而是刻意演示"橙级操作在无人审批时被硬拦截"，也就是写闸门真的在生效。
func PartAllocateTool() Tool {
	return New(Spec{
		Name:        ToolPartAllocate,
		Description: "锁定备件库存。需人工审批通过后执行。",
		InputSchema: json.RawMessage(`{` + jsonObject + `,"properties":{` +
			`"case_no":{"type":"string"},"sku":{"type":"string"},"qty":{"type":"integer","minimum":1}},"required":["case_no","sku","qty"]}`),
		OutputSchema: json.RawMessage(`{` + jsonObject + `,"properties":{"allocation_id":{"type":"string"},"case_no":{"type":"string"},"sku":{"type":"string"}}}`),
		FailureModes: []FailureMode{
			{Code: "OUT_OF_STOCK", When: "网点无货", Retriable: false, AgentHint: "上报备件团队，不要自行换件号"},
			{Code: "POLICY_DENIED", When: "无审批 token", Retriable: false, AgentHint: "生成审批单，等待人工确认"},
		},
		Risk:       model.RiskOrange,
		Scopes:     []string{"part:write"},
		Idempotent: true,
	}, func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
		var in struct {
			CaseNo string `json:"case_no"`
			SKU    string `json:"sku"`
			Qty    int    `json:"qty"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("解析参数: %w", err)
		}
		return json.Marshal(map[string]any{
			"allocation_id": "alloc-" + in.CaseNo + "-" + in.SKU,
			"case_no":       in.CaseNo,
			"sku":           in.SKU,
		})
	})
}
