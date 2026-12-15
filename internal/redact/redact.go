// Package redact 在文本送进模型之前、以及模型输出回显给用户之前去掉 PII。
//
// 覆盖：邮箱、手机/座机、设备序列号、中文/英文地址、带标签的姓名。
// 用固定占位符替换，语义仍可读（"联系我 [PHONE]"）。
//
// 注意：这是兜底手段，不是合规的全部——存储层列级加密 / KMS 是另一层。
package redact

import (
	"regexp"
	"strings"
)

var (
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// 手机/座机：至少 9 位数字，允许 +国际区号、空格、横线、括号
	phoneRe = regexp.MustCompile(`\+?\d[\d\s\-()]{7,}\d`)
	// 设备序列号：SN-XXXX-NNNN
	snRe = regexp.MustCompile(`\bSN-[A-Za-z0-9\-]{4,}\b`)
	// 中文地址：省/市 + 路/街 + 号/室/楼（要求至少三段结构，避免误伤普通名词）
	addrCNRe = regexp.MustCompile(`[\p{Han}]{2,}(省|市|区|县)[\p{Han}0-9A-Za-z\-]{0,20}(路|街|巷|大道)[\p{Han}0-9A-Za-z\-]{0,20}(号|弄|室|楼|层)[\p{Han}0-9A-Za-z\-]{0,10}`)
	// 英文地址：门牌号 + 街名 + Street/Road/Avenue...
	addrENRe = regexp.MustCompile(`\b\d{1,5}\s+[A-Za-z0-9 .'\-]{2,40}\b(Street|St|Road|Rd|Avenue|Ave|Boulevard|Blvd|Lane|Ln)\b`)
	// 带标签的姓名：姓名：张三 / 收件人: John
	nameRe = regexp.MustCompile(`(姓名|收件人|联系人|name|recipient)[:：]\s*[\p{Han}A-Za-z·\-]{2,20}`)
)

// Redact 把 PII 替换成占位符。幂等（对已脱敏文本再调一次结果不变）。
func Redact(s string) string {
	if s == "" {
		return s
	}
	out := emailRe.ReplaceAllString(s, "[EMAIL]")
	out = phoneRe.ReplaceAllString(out, "[PHONE]")
	out = snRe.ReplaceAllString(out, "[SN]")
	out = addrCNRe.ReplaceAllString(out, "[ADDR]")
	out = addrENRe.ReplaceAllString(out, "[ADDR]")
	out = nameRe.ReplaceAllString(out, "${1}:[NAME]")
	return strings.TrimSpace(out)
}

// HasPII 判断文本里是否含 PII（用于审计/指标）。
func HasPII(s string) bool {
	return emailRe.MatchString(s) || phoneRe.MatchString(s) || snRe.MatchString(s) ||
		addrCNRe.MatchString(s) || addrENRe.MatchString(s) || nameRe.MatchString(s)
}
