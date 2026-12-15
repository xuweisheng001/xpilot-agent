// Package redact 在文本送进模型之前去掉 PII。
//
// 目的：用户描述里常带邮箱、手机号，这些既不该进模型上下文（日志/供应商侧留存），
// 也不该进告警。用固定占位符替换，模型仍能理解语义（"联系我 [PHONE]"）。
//
// 注意：这是兜底手段，不是合规的全部——真正的脱敏还要在存储层做列级加密。
package redact

import (
	"regexp"
	"strings"
)

var (
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// 手机/座机：至少 9 位数字，允许 +国际区号、空格、横线、括号
	phoneRe = regexp.MustCompile(`\+?\d[\d\s\-()]{7,}\d`)
)

// Redact 把邮箱和电话替换成占位符。
func Redact(s string) string {
	if s == "" {
		return s
	}
	out := emailRe.ReplaceAllString(s, "[EMAIL]")
	out = phoneRe.ReplaceAllString(out, "[PHONE]")
	return strings.TrimSpace(out)
}

// HasPII 判断文本里是否含 PII（用于审计/指标）。
func HasPII(s string) bool {
	return emailRe.MatchString(s) || phoneRe.MatchString(s)
}
