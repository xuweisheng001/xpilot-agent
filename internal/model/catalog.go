package model

import "sort"

// FaultNode 描述故障树上的一个故障码：必查节点与所需证据。
//
// 形态上是"先查 A 再查 B"的因果链，这正是纯向量检索表达不了、必须用图/表
// 来承载的部分。MVP 用一张表代替 Neo4j，接口保持一致。
type FaultNode struct {
	RequiredChecks   []string
	RequiredEvidence int
	IsHardware       bool
	RemoteFixable    bool
}

// FaultTree 是 MVP 覆盖的 Top 故障码。
//
// 这里是故障码的**唯一来源**：schema 的 enum、prompt 的故障码表、诊断后的
// 置信度计算全都读它。新增故障码只改这一处。
var FaultTree = map[string]FaultNode{
	"LASER_NO_OUTPUT": {
		RequiredChecks:   []string{"power_supply", "laser_tube", "mirror", "water_flow"},
		RequiredEvidence: 2,
		IsHardware:       true,
		RemoteFixable:    false,
	},
	"MIRROR_DIRTY": {
		RequiredChecks:   []string{"mirror", "lens", "focus"},
		RequiredEvidence: 2,
		IsHardware:       true,
		RemoteFixable:    true,
	},
	"AXIS_STUCK": {
		RequiredChecks:   []string{"belt", "stepper", "rail"},
		RequiredEvidence: 2,
		IsHardware:       true,
		RemoteFixable:    false,
	},
	"EXHAUST_FAIL": {
		RequiredChecks:   []string{"fan", "duct", "filter"},
		RequiredEvidence: 1,
		IsHardware:       true,
		RemoteFixable:    true,
	},
}

// FaultCodes 返回排序后的故障码列表。
// 必须排序：map 迭代顺序随机，直接遍历会让 prompt 每次都变，
// 既破坏 provider 侧的 prompt 缓存，也让测试不可复现。
func FaultCodes() []string {
	codes := make([]string, 0, len(FaultTree))
	for code := range FaultTree {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// KnownParts 是备件主数据。
//
// 同样只此一份：SQLite 的种子数据、诊断 prompt 的"已知备件"清单、
// 以及 BOM 校验都以它为准。
var KnownParts = []PartRef{
	{SKU: "PSU_500W", Name: "500W 电源", Category: "main", UnitPrice: 129},
	{SKU: "LASER_TUBE_M1", Name: "M1 激光管", Category: "laser_tube", UnitPrice: 899},
	{SKU: "MIRROR_KIT", Name: "反射镜套装", Category: "mirror", UnitPrice: 39, Consumable: true},
	{SKU: "EXHAUST_FAN", Name: "排风扇", Category: "main", UnitPrice: 25},
	{SKU: "USB_CABLE", Name: "USB 线", Category: "accessory", UnitPrice: 9, Accessory: true},
}

// KnownPartSKUs 返回排序后的 SKU 列表，供 prompt 与校验使用。
func KnownPartSKUs() []string {
	skus := make([]string, 0, len(KnownParts))
	for _, p := range KnownParts {
		skus = append(skus, p.SKU)
	}
	sort.Strings(skus)
	return skus
}
