package agent

// 本文件解决一个具体问题：JSON Schema 只存在于校验代码里，模型看不到它。
//
// 第一版的做法是"schema 校验 + prompt 手写字段清单"，结果两者漂移：
// 模型漏了必填字段、把对象数组写成字符串数组，修复重试两次仍失败。
// 现在 schema 是唯一事实来源——故障码枚举取自 model.FaultTree，
// prompt 的结构示例与字段说明由 schema 渲染，靠 schema_test.go 守住一致性。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"xtool/agent-mvp/internal/model"
)

// schemaNode 是 JSON Schema 的最小解析形态，只取渲染需要的字段。
type schemaNode struct {
	Type        string                 `json:"type"`
	Description string                 `json:"description"`
	Enum        []string               `json:"enum"`
	Examples    []json.RawMessage      `json:"examples"`
	Properties  map[string]*schemaNode `json:"properties"`
	Required    []string               `json:"required"`
	Items       *schemaNode            `json:"items"`
}

// schemaTemplate 是诊断输出的契约。fault_code 的 enum 与 examples 在 init 时
// 由 model.FaultTree 注入，保证"故障码来源只有一处"。
const schemaTemplate = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["fault_code", "is_hardware", "remote_fixable", "checked_nodes", "required_bom", "evidence"],
  "properties": {
    "fault_code": {
      "type": "string",
      "description": "标准故障码，必须取自枚举",
      "enum": %s,
      "examples": %s
    },
    "is_hardware": {
      "type": "boolean",
      "description": "是否为硬件故障（需要备件或上门）",
      "examples": [true]
    },
    "remote_fixable": {
      "type": "boolean",
      "description": "是否可由用户远程自行修复",
      "examples": [false]
    },
    "checked_nodes": {
      "type": "array",
      "description": "已实际核查过的故障树节点，只写真实核查过的",
      "items": {"type": "string", "examples": ["power_supply"]}
    },
    "required_bom": {
      "type": "array",
      "description": "建议更换的备件，sku 必须来自已知备件清单；不需要备件时给空数组",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["sku", "qty"],
        "properties": {
          "sku": {"type": "string", "description": "备件编码", "examples": ["PSU_500W"]},
          "qty": {"type": "integer", "minimum": 1, "description": "数量", "examples": [1]}
        }
      }
    },
    "evidence": {
      "type": "array",
      "description": "支撑结论的证据；没有证据给空数组",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["kind", "ref"],
        "properties": {
          "kind": {"type": "string", "description": "取值 log / telemetry / photo / video", "examples": ["log"]},
          "ref": {"type": "string", "description": "证据引用或摘要", "examples": ["power_curve=[0,0,0,0]"]}
        }
      }
    }
  }
}`

const diagnosisRules = `你是 xTool 的远程诊断工程师。根据设备遥测与用户描述，输出结构化的诊断结论。

硬规则（违反任何一条都算失败）：
1. 只能输出一个 JSON 对象。不要解释文字，不要 markdown 代码块，不要前后缀。
2. fault_code 必须来自下面的枚举，不得自创。
3. checked_nodes 只写你实际核查过的节点；没核查就别写。覆盖率直接影响置信度。
4. required_bom 的 sku 必须来自"已知备件"清单。不确定就输出空数组，绝不编造。
5. 不要输出金额、不要判断保修。这些由其他系统计算。
6. 优先读设备日志，再向用户提问。`

// DiagnosisSchema 是诊断结论的 JSON Schema（含由 FaultTree 注入的枚举）。
var DiagnosisSchema string

// DiagnosisSystemPrompt 由诊断规则 + schema 渲染出的结构示例与字段说明拼成。
// 它是**生成物**，不要手工往里面加字段。
var DiagnosisSystemPrompt string

func init() {
	schema, err := buildDiagnosisSchema()
	if err != nil {
		panic("构建诊断 schema 失败: " + err.Error())
	}
	DiagnosisSchema = schema

	prompt, err := BuildDiagnosisSystemPrompt()
	if err != nil {
		panic("构建诊断 prompt 失败: " + err.Error())
	}
	DiagnosisSystemPrompt = prompt
}

// buildDiagnosisSchema 把故障码枚举注入模板。
func buildDiagnosisSchema() (string, error) {
	codes := model.FaultCodes()
	if len(codes) == 0 {
		return "", fmt.Errorf("model.FaultTree 为空")
	}
	enumJSON, err := json.Marshal(codes)
	if err != nil {
		return "", err
	}
	// 示例故障码与其它字段的示例（power_supply/laser_tube/PSU_500W）保持一致，
	// 否则会出现"fault_code=AXIS_STUCK 但 checked_nodes=power_supply"这种自相矛盾的示例
	exemplar := codes[0]
	for _, c := range codes {
		if c == "LASER_NO_OUTPUT" {
			exemplar = c
			break
		}
	}
	exampleJSON, err := json.Marshal([]string{exemplar})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(schemaTemplate, string(enumJSON), string(exampleJSON)), nil
}

// BuildDiagnosisSystemPrompt 渲染完整 system prompt。
// 对外暴露是为了让测试可以独立验证渲染结果，而不依赖包级变量。
func BuildDiagnosisSystemPrompt() (string, error) {
	doc, err := parseSchema(DiagnosisSchema)
	if err != nil {
		return "", err
	}
	skeleton, err := renderSkeleton(doc)
	if err != nil {
		return "", err
	}
	contract, err := renderContract(doc)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString(diagnosisRules)
	b.WriteString("\n\n输出必须严格符合下面的结构，字段一个都不能少、也不能多：\n")
	b.WriteString(skeleton)
	b.WriteString("\n\n字段说明（由诊断 schema 生成，勿手工维护）：\n")
	b.WriteString(contract)

	b.WriteString("\n\n故障码与必查节点：")
	for _, code := range model.FaultCodes() {
		node := model.FaultTree[code]
		fmt.Fprintf(&b, "\n- %s：%s", code, strings.Join(node.RequiredChecks, " / "))
	}

	b.WriteString("\n\n已知备件（只能用这些 SKU）：")
	for _, p := range model.KnownParts {
		fmt.Fprintf(&b, "\n- %-14s %s", p.SKU, p.Name)
	}
	return b.String(), nil
}

func parseSchema(raw string) (*schemaNode, error) {
	var doc schemaNode
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("解析 schema: %w", err)
	}
	if len(doc.Properties) == 0 {
		return nil, fmt.Errorf("schema 没有 properties")
	}
	return &doc, nil
}

// renderType 把 schema 节点渲染成人类可读的类型表达式。
// 遇到不支持的类型直接报错，而不是渲染成 unknown——让 drift 在测试里炸掉。
func renderType(n *schemaNode) (string, error) {
	if n == nil {
		return "", fmt.Errorf("字段缺少类型定义")
	}
	switch {
	case n.Type == "array":
		inner, err := renderType(n.Items)
		if err != nil {
			return "", err
		}
		return "array<" + inner + ">", nil
	case n.Type == "object" || len(n.Properties) > 0:
		names := orderedNames(n)
		if len(names) == 0 {
			return "object", nil
		}
		parts := make([]string, 0, len(names))
		for _, name := range names {
			inner, err := renderType(n.Properties[name])
			if err != nil {
				return "", fmt.Errorf("%s: %w", name, err)
			}
			parts = append(parts, name+": "+inner)
		}
		return "object{" + strings.Join(parts, ", ") + "}", nil
	case n.Type == "string" || n.Type == "boolean" || n.Type == "integer" || n.Type == "number":
		return n.Type, nil
	default:
		return "", fmt.Errorf("不支持的 schema 类型 %q", n.Type)
	}
}

// renderContract 渲染字段说明。
// 顺序按 schema 的 required 顺序，剩余字段按字母序——顺序稳定是 prompt 缓存的前提，
// 而 required 顺序承载了业务语义（先结论、再依据、最后证据）。
func renderContract(root *schemaNode) (string, error) {
	required := make(map[string]bool, len(root.Required))
	for _, name := range root.Required {
		required[name] = true
	}

	var lines []string
	for _, name := range orderedNames(root) {
		prop := root.Properties[name]
		typ, err := renderType(prop)
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}

		flag := "可选"
		if required[name] {
			flag = "必填"
		}

		line := fmt.Sprintf("- %s (%s, %s)", name, typ, flag)
		if prop.Description != "" {
			line += "：" + prop.Description
		}
		if len(prop.Enum) > 0 {
			line += "；枚举：" + strings.Join(prop.Enum, " / ")
		}
		lines = append(lines, line)

		// 对象数组是最容易被模型写错的地方（它会把 [{"sku":"X","qty":1}]
		// 简化成 ["X"]）。这里由 schema 生成一条显式形状说明，避免靠运气。
		if isObjectArray(prop) {
			tmpl, err := renderTemplate(prop.Items)
			if err != nil {
				return "", fmt.Errorf("%s: %w", name, err)
			}
			lines = append(lines, "  元素必须是对象，形如 "+tmpl+"，不接受字符串数组")
		}
	}
	return strings.Join(lines, "\n"), nil
}

// isObjectArray 判断是否是"对象数组"。
func isObjectArray(n *schemaNode) bool {
	return n.Type == "array" && n.Items != nil &&
		(n.Items.Type == "object" || len(n.Items.Properties) > 0)
}

// renderTemplate 把对象渲染成带类型占位的模板，如 {"sku": string, "qty": integer}。
func renderTemplate(n *schemaNode) (string, error) {
	if n == nil {
		return "", fmt.Errorf("缺少类型定义")
	}
	if n.Type == "array" {
		inner, err := renderTemplate(n.Items)
		if err != nil {
			return "", err
		}
		return "[" + inner + "]", nil
	}
	if n.Type != "object" && len(n.Properties) == 0 {
		typ, err := renderType(n)
		if err != nil {
			return "", err
		}
		return typ, nil
	}
	parts := make([]string, 0, len(n.Properties))
	for _, name := range orderedNames(n) {
		inner, err := renderTemplate(n.Properties[name])
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		parts = append(parts, strconv.Quote(name)+": "+inner)
	}
	return "{" + strings.Join(parts, ", ") + "}", nil
}

// orderedNames 返回 required 顺序在前、其余字母序在后的字段名。
func orderedNames(n *schemaNode) []string {
	seen := make(map[string]bool, len(n.Properties))
	names := make([]string, 0, len(n.Properties))
	for _, name := range n.Required {
		if _, ok := n.Properties[name]; ok && !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	for _, name := range sortedKeys(n.Properties) {
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	return names
}

// renderSkeleton 用 examples / 类型默认值生成示例 JSON。
// 注意：生成的示例必须能通过 DiagnosisSchema 自身校验，schema_test.go 会验证这一点。
func renderSkeleton(root *schemaNode) (string, error) {
	v, err := exampleValue(root)
	if err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func exampleValue(n *schemaNode) (any, error) {
	if len(n.Examples) > 0 {
		var v any
		if err := json.Unmarshal(n.Examples[0], &v); err != nil {
			return nil, fmt.Errorf("examples 解析失败: %w", err)
		}
		return v, nil
	}

	switch {
	case n.Type == "array":
		if n.Items == nil {
			return []any{}, nil
		}
		one, err := exampleValue(n.Items)
		if err != nil {
			return nil, err
		}
		return []any{one}, nil
	case n.Type == "object" || len(n.Properties) > 0:
		var obj orderedObject
		for _, name := range orderedNames(n) {
			v, err := exampleValue(n.Properties[name])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			obj = append(obj, kv{name, v})
		}
		return obj, nil
	case n.Type == "string":
		return "", nil
	case n.Type == "boolean":
		return false, nil
	case n.Type == "integer" || n.Type == "number":
		return 0, nil
	default:
		return nil, fmt.Errorf("不支持的 schema 类型 %q", n.Type)
	}
}

// orderedObject 让示例 JSON 按 schema 的字段顺序输出。
// 标准库的 map 编码会按字母序排，读起来是"证据在前、结论在后"，对模型不友好。
type orderedObject []kv

type kv struct {
	k string
	v any
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, err := json.Marshal(e.k)
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteByte(':')
		vb, err := json.Marshal(e.v)
		if err != nil {
			return nil, err
		}
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
