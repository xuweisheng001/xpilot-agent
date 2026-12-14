package llm

import (
	"encoding/json"
	"fmt"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// Validate 用 JSON Schema 校验模型输出。
//
// 这一步是"绝不把未校验的输出传给下游"的物理实现：校验不过就回灌给模型修复，
// 修复两次仍不过则判降级、转人工，而不是硬着头皮往下走。
func Validate(schemaJSON, content string) error {
	schema, err := jsonschema.CompileString("inline.json", schemaJSON)
	if err != nil {
		return fmt.Errorf("schema 本身不合法: %w", err)
	}
	var v any
	if err := json.Unmarshal([]byte(content), &v); err != nil {
		return fmt.Errorf("输出不是合法 JSON: %w", err)
	}
	if err := schema.Validate(v); err != nil {
		return fmt.Errorf("输出不满足 schema: %w", err)
	}
	return nil
}
