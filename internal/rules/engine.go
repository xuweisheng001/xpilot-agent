// Package rules 是确定性规则引擎。金额与保修结论只能从这里出，模型无权修改。
//
// 用 CEL 而不是硬编码的原因：保修矩阵需要售后运营自行配置、不发版（文档 6.5）。
// 用 CEL 而不是外接规则服务的原因：这些判定在每次报价里都要跑，必须微秒级。
package rules

import (
	"context"
	"embed"
	"fmt"
	"strings"

	"cel.dev/cel-go/cel"
)

//go:embed *.cel
var ruleFS embed.FS

// Engine 持有编译好的规则程序。
type Engine struct {
	programs map[string]cel.Program
}

// warrantyDecls 声明 warranty.cel 依赖的变量。
//
// 注意这里没有"用户口述的购买时间"这一类字段——从数据来源上切断推断，
// 而不是靠提示词禁止。这是 C2 在代码里的第一道保障。
func warrantyDecls() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Variable("channel", cel.StringType),
		cel.Variable("model", cel.StringType),
		cel.Variable("category", cel.StringType),
		cel.Variable("receive_ts", cel.IntType),
		cel.Variable("now_ts", cel.IntType),
		cel.Variable("consumable", cel.BoolType),
		cel.Variable("accessory", cel.BoolType),
		cel.Variable("warranty_days", cel.MapType(cel.StringType, cel.MapType(cel.StringType, cel.IntType))),
	}
}

func shippingDecls() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Variable("care_bound", cel.BoolType),
		cel.Variable("has_quality_issue", cel.BoolType),
		cel.Variable("in_warranty", cel.BoolType),
		cel.Variable("purchased_in_china_and_exported", cel.BoolType),
	}
}

// New 编译全部规则。
func New() (*Engine, error) {
	specs := []struct {
		file string
		opts []cel.EnvOption
	}{
		{"warranty.cel", warrantyDecls()},
		{"shipping.cel", shippingDecls()},
	}

	e := &Engine{programs: make(map[string]cel.Program, len(specs))}
	for _, s := range specs {
		src, err := ruleFS.ReadFile(s.file)
		if err != nil {
			return nil, err
		}
		env, err := cel.NewEnv(s.opts...)
		if err != nil {
			return nil, fmt.Errorf("编译环境 %s: %w", s.file, err)
		}
		ast, iss := env.Compile(string(src))
		if iss != nil && iss.Err() != nil {
			return nil, fmt.Errorf("编译规则 %s: %w", s.file, iss.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			return nil, fmt.Errorf("构造程序 %s: %w", s.file, err)
		}
		e.programs[strings.TrimSuffix(s.file, ".cel")] = prg
	}
	return e, nil
}

// EvalBool 求值一个布尔规则。
func (e *Engine) EvalBool(ctx context.Context, name string, vars map[string]any) (bool, error) {
	prg, ok := e.programs[name]
	if !ok {
		return false, fmt.Errorf("规则 %s 不存在", name)
	}
	out, _, err := prg.ContextEval(ctx, vars)
	if err != nil {
		return false, fmt.Errorf("求值 %s: %w", name, err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("规则 %s 返回的不是布尔值", name)
	}
	return b, nil
}

// EvalString 求值一个字符串规则（运费责任用 "outbound:inbound" 表达）。
func (e *Engine) EvalString(ctx context.Context, name string, vars map[string]any) (string, error) {
	prg, ok := e.programs[name]
	if !ok {
		return "", fmt.Errorf("规则 %s 不存在", name)
	}
	out, _, err := prg.ContextEval(ctx, vars)
	if err != nil {
		return "", fmt.Errorf("求值 %s: %w", name, err)
	}
	s, ok := out.Value().(string)
	if !ok {
		return "", fmt.Errorf("规则 %s 返回的不是字符串", name)
	}
	return s, nil
}
