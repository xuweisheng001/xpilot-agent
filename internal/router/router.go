// Package router 是意图分流层。
//
// 存在的理由：不是所有请求都需要大模型。查保修期、查设备档案这类问题，
// 数据库里就有答案，走一次模型不仅慢，还会因为"模型组织语言"而引入幻觉风险。
//
// 分流的判据刻意做得保守：**规则命中且能取到实体**才走直达路径，
// 其余全部退回模型。因为误分流（该走模型却给了模板答案）的代价远高于
// 多花一次 token。
package router

import (
	"strings"
)

// Intent 是可直达的意图类型。
type Intent string

const (
	IntentWarranty Intent = "warranty_check" // 查保修期
	IntentDevice   Intent = "device_info"    // 查设备档案
	IntentCare     Intent = "care_status"    // 查 Care 权益
	IntentUnknown  Intent = "unknown"        // 需要走模型
)

// Decision 是分类结果。
type Decision struct {
	Intent Intent
	// SN 是从问句里抽到的序列号（如果有）。
	SN string
	// Rule 命中的关键词，用于解释"为什么这么判"。
	Rule string
}

// Confident 表示可以直接走直达路径。
func (d Decision) Confident() bool {
	return d.Intent != IntentUnknown && d.SN != ""
}

// 关键词规则。顺序即优先级——"保修"比"设备"更具体，先匹配。
var intentRules = []struct {
	intent Intent
	words  []string
}{
	{IntentWarranty, []string{"保修", "过保", "保修期", "还在保", "warranty", "in warranty", "out of warranty"}},
	{IntentCare, []string{"care", "延保", "care 权益", "care权益"}},
	{IntentDevice, []string{"设备档案", "什么型号", "哪一款", "购买渠道", "device info", "which model", "purchase channel"}},
}

// Classify 判断一句话能不能直达。
//
// 只有"意图明确 + 抽到了 S/N"才返回 Confident。抽不到实体意味着我们不知道
// 用户问的是哪台机器，此时交给模型去追问更合适。
func Classify(text string) Decision {
	lower := strings.ToLower(text)
	sn := extractSN(text)

	for _, r := range intentRules {
		for _, w := range r.words {
			if strings.Contains(lower, w) {
				return Decision{Intent: r.intent, SN: sn, Rule: w}
			}
		}
	}
	return Decision{Intent: IntentUnknown, SN: sn}
}

// extractSN 抽取 xTool 的序列号。
// 真实系统里 S/N 格式由主数据定义；这里按现有的 SN-XXXX-NNNN 形态抽取。
func extractSN(text string) string {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return !(r == '-' || r == '_' ||
			(r >= '0' && r <= '9') ||
			(r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z'))
	})
	for _, f := range fields {
		up := strings.ToUpper(f)
		if strings.HasPrefix(up, "SN-") && len(up) >= 6 {
			return up
		}
	}
	return ""
}
