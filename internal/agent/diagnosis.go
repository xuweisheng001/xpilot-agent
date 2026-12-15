package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/redact"
)

// BuildDiagnosisPrompt 拼装 user 段（业务对象快照 + 本次匹配到的排查技能）。
//
// 技能是**工单级**的（按故障码/机型匹配），所以放在 user 段而不是 system 段：
// system 段必须逐字节稳定，才能命中 provider 侧的 prompt 缓存。
func BuildDiagnosisPrompt(s model.Snapshot, skillBlock, memoryBlock string) string {
	var b strings.Builder
	b.WriteString("工单快照：\n")
	fmt.Fprintf(&b, "- case_no: %s\n", s.CaseNo)
	fmt.Fprintf(&b, "- sn: %s\n", s.SN)
	fmt.Fprintf(&b, "- model: %s\n", s.Model)
	fmt.Fprintf(&b, "- locale: %s\n", s.Locale)
	fmt.Fprintf(&b, "- description: %s\n", redact.Redact(s.Description))
	if len(s.Attachments) > 0 {
		atts := make([]string, 0, len(s.Attachments))
		for _, a := range s.Attachments {
			atts = append(atts, redact.Redact(a))
		}
		fmt.Fprintf(&b, "- attachments: %s\n", strings.Join(atts, ", "))
	}
	if skillBlock != "" {
		b.WriteString("\n" + skillBlock + "\n")
	}
	if memoryBlock != "" {
		b.WriteString("\n" + memoryBlock + "\n")
	}
	b.WriteString("\n请先调用 device.logs 读取该设备的遥测，再给出诊断结论。")
	return b.String()
}

type rawDiagnosis struct {
	FaultCode     string   `json:"fault_code"`
	IsHardware    bool     `json:"is_hardware"`
	RemoteFixable bool     `json:"remote_fixable"`
	CheckedNodes  []string `json:"checked_nodes"`
	RequiredBOM   []struct {
		SKU string `json:"sku"`
		Qty int    `json:"qty"`
	} `json:"required_bom"`
	Evidence []struct {
		Kind string `json:"kind"`
		Ref  string `json:"ref"`
	} `json:"evidence"`
}

// ParseDiagnosis 把模型输出解析成业务对象。
// 注意：置信度不从这里来，由 ComputeConfidence 另行计算。
func ParseDiagnosis(s model.Snapshot, payload []byte) (model.DiagnosisResult, error) {
	var raw rawDiagnosis
	if err := json.Unmarshal(payload, &raw); err != nil {
		return model.DiagnosisResult{}, fmt.Errorf("解析诊断结论: %w", err)
	}

	ev := make([]model.EvidenceRef, 0, len(raw.Evidence))
	for _, e := range raw.Evidence {
		ev = append(ev, model.EvidenceRef{Kind: e.Kind, Ref: e.Ref})
	}
	bom := make([]model.PartRef, 0, len(raw.RequiredBOM))
	for _, p := range raw.RequiredBOM {
		bom = append(bom, model.PartRef{SKU: p.SKU, Qty: p.Qty})
	}

	return model.DiagnosisResult{
		CaseNo:        s.CaseNo,
		FaultCode:     raw.FaultCode,
		IsHardware:    raw.IsHardware,
		RemoteFixable: raw.RemoteFixable,
		CheckedNodes:  raw.CheckedNodes,
		RequiredBOM:   bom,
		Evidence:      ev,
	}, nil
}
