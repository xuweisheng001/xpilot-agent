// Package skill 是程序性记忆（SOP 技能库）的落地。
//
// 设计要点：Skill 不是知识片段，而是**有顺序、可验证的程序**。知识走 RAG 只能
// 证明"召回到没有"，Skill 能证明"Agent 真的按步骤做了"——后者靠 Verify 把
// 模型输出的 checked_nodes 与技能步骤做集合比对，算出"步骤遵循率"。
//
// 技能用 Git 版本化的 YAML 而不是代码，是为了让售后运营能改、能评审、能灰度；
// 代价是必须靠启动时的三重校验把事情挡住（见 validate）。
package skill

import (
	"embed"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/tools"
)

//go:embed skills/*.yaml
var skillFS embed.FS

const (
	// DefaultMaxSteps 是步骤数上限：步骤越多，注入的 token 越多、迭代次数越多。
	DefaultMaxSteps = 6
	// DefaultMinAdherence 是"技能基本没执行"的门槛，低于它一律转人工。
	DefaultMinAdherence = 0.5
	// DefaultSkillFile 是兜底技能的文件名（新机型、未写技能时用）。
	DefaultSkillFile = "_default.yaml"
)

// Step 是一个可独立验证的排查步骤。
type Step struct {
	ID     string `yaml:"id"`
	Tool   string `yaml:"tool"`
	Expect string `yaml:"expect"`
	// Kind 区分两类步骤：
	//   auto —— 模型能凭遥测/日志自己核查（默认）
	//   user —— 必须向用户索取信息或照片才能确认
	//
	// 分开的原因是：遵循率只能对 auto 步骤计算。否则模型诚实地承认
	// "还没问用户"反而会被扣分——指标会惩罚正确行为。
	Kind string `yaml:"kind"`
}

// IsUserStep 判断该步骤是否需要用户配合。
func (s Step) IsUserStep() bool { return s.Kind == "user" }

// Match 描述技能的适用条件。
type Match struct {
	FaultCodes []string `yaml:"fault_codes"`
	Models     []string `yaml:"models"`
}

// Skill 是一段可执行的排查程序。
type Skill struct {
	Name         string  `yaml:"name"`
	Version      int     `yaml:"version"`
	Match        Match   `yaml:"match"`
	Steps        []Step  `yaml:"steps"`
	MinEvidence  int     `yaml:"min_evidence"`
	MinAdherence float64 `yaml:"min_adherence"`
	MaxSteps     int     `yaml:"max_steps"`
}

// Registry 是加载后的技能库。
type Registry struct {
	byFault map[string]*Skill
	all     []*Skill
	def     *Skill
}

// Load 从内嵌的 YAML 加载并校验全部技能。
// 任何一条不合法都直接报错——技能库坏了不应该带病上线。
func Load() (*Registry, error) {
	entries, err := skillFS.ReadDir("skills")
	if err != nil {
		return nil, fmt.Errorf("读取技能目录: %w", err)
	}

	reg := &Registry{byFault: make(map[string]*Skill)}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		raw, err := skillFS.ReadFile("skills/" + e.Name())
		if err != nil {
			return nil, err
		}

		var sk Skill
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		dec.KnownFields(true) // 写错字段名要报错，而不是静默忽略
		if err := dec.Decode(&sk); err != nil {
			return nil, fmt.Errorf("%s: 解析失败: %w", e.Name(), err)
		}
		if err := validate(&sk, e.Name()); err != nil {
			return nil, err
		}

		reg.all = append(reg.all, &sk)
		if e.Name() == DefaultSkillFile {
			reg.def = &sk
			continue
		}
		for _, code := range sk.Match.FaultCodes {
			if existing, ok := reg.byFault[code]; ok {
				return nil, fmt.Errorf("%s: 故障码 %s 已被技能 %s 占用", e.Name(), code, existing.Name)
			}
			reg.byFault[code] = &sk
		}
	}

	if reg.def == nil {
		return nil, fmt.Errorf("缺少兜底技能 %s", DefaultSkillFile)
	}
	sort.Slice(reg.all, func(i, j int) bool { return reg.all[i].Name < reg.all[j].Name })
	return reg, nil
}

// validate 是"配置化但不失控"的关键：三重交叉校验。
//
//  1. 结构校验：必填、步骤数、id 唯一
//  2. 工具校验：step.tool 必须在工具注册表里，否则模型会被引导去调一个不存在的工具
//  3. 故障码校验：match.fault_codes 必须在 model.FaultTree 里，否则技能挂在死码上永远不触发
func validate(sk *Skill, file string) error {
	where := file
	if sk.Name == "" {
		return fmt.Errorf("%s: name 必填", where)
	}
	where = fmt.Sprintf("%s(%s)", file, sk.Name)

	if sk.Version <= 0 {
		return fmt.Errorf("%s: version 必须为正整数，用于灰度与回滚", where)
	}

	maxSteps := sk.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}
	if len(sk.Steps) == 0 {
		return fmt.Errorf("%s: steps 不能为空", where)
	}
	if len(sk.Steps) > maxSteps {
		return fmt.Errorf("%s: 步骤数 %d 超过上限 %d（token 与迭代成本会失控）",
			where, len(sk.Steps), maxSteps)
	}

	seen := make(map[string]bool, len(sk.Steps))
	for _, st := range sk.Steps {
		if st.ID == "" {
			return fmt.Errorf("%s: 存在没有 id 的步骤", where)
		}
		if seen[st.ID] {
			return fmt.Errorf("%s: 步骤 id %q 重复", where, st.ID)
		}
		seen[st.ID] = true
		if st.Expect == "" {
			return fmt.Errorf("%s: 步骤 %q 缺少 expect 判据", where, st.ID)
		}
		if st.Tool != "" && !tools.IsKnownTool(st.Tool) {
			return fmt.Errorf("%s: 步骤 %q 引用了不存在的工具 %q（已知工具：%s）",
				where, st.ID, st.Tool, strings.Join(tools.KnownTools, ", "))
		}
	}

	if sk.MinEvidence < 0 {
		return fmt.Errorf("%s: min_evidence 不能为负", where)
	}
	if sk.MinAdherence < 0 || sk.MinAdherence > 1 {
		return fmt.Errorf("%s: min_adherence 必须在 [0,1]", where)
	}

	isDefault := file == DefaultSkillFile
	if isDefault {
		if len(sk.Match.FaultCodes) > 0 {
			return fmt.Errorf("%s: 兜底技能不应声明 fault_codes", where)
		}
		return nil
	}
	if len(sk.Match.FaultCodes) == 0 {
		return fmt.Errorf("%s: 非兜底技能必须声明 fault_codes", where)
	}
	for _, code := range sk.Match.FaultCodes {
		if _, ok := model.FaultTree[code]; !ok {
			return fmt.Errorf("%s: 故障码 %q 不在 model.FaultTree 中（新增故障码请先加到目录）", where, code)
		}
	}
	return nil
}

// Match 按故障码与机型选技能；匹配不到时返回兜底技能。
//
// fail-open 是硬要求：技能库没有覆盖某个码，不能让工单停摆。
func (r *Registry) Match(faultCode, modelName string) *Skill {
	if sk, ok := r.byFault[faultCode]; ok {
		if len(sk.Match.Models) == 0 || contains(sk.Match.Models, modelName) {
			return sk
		}
	}
	return r.def
}

// Default 返回兜底技能。
func (r *Registry) Default() *Skill { return r.def }

// All 返回全部技能（按名称排序，便于测试与报表）。
func (r *Registry) All() []*Skill { return r.all }

// StepIDs 返回步骤 id（保持 YAML 中的顺序，顺序本身是业务语义）。
func (s *Skill) StepIDs() []string {
	ids := make([]string, 0, len(s.Steps))
	for _, st := range s.Steps {
		ids = append(ids, st.ID)
	}
	return ids
}

// AutoStepIDs 返回"可自动核查"的步骤 id。
// 置信度里的规则覆盖因子必须用它，而不是全部步骤——否则模型会因为
// "还没问用户"被扣分，等于惩罚诚实行为。
func (s *Skill) AutoStepIDs() []string {
	ids := make([]string, 0, len(s.Steps))
	for _, st := range s.Steps {
		if !st.IsUserStep() {
			ids = append(ids, st.ID)
		}
	}
	return ids
}

// MinAdherenceOrDefault 返回生效的最低遵循率。
func (s *Skill) MinAdherenceOrDefault() float64 {
	if s.MinAdherence <= 0 {
		return DefaultMinAdherence
	}
	return s.MinAdherence
}

// Render 把技能渲染成 prompt 段落。顺序固定，避免破坏 prompt 缓存。
func (s *Skill) Render() string {
	var b strings.Builder
	fmt.Fprintf(&b, "本次排查技能：%s（v%d）\n", s.Name, s.Version)
	b.WriteString("按顺序核查以下步骤；checked_nodes 的取值必须是这些步骤 id：\n")
	for i, st := range s.Steps {
		fmt.Fprintf(&b, "%d. %s", i+1, st.ID)
		if st.Tool != "" {
			fmt.Fprintf(&b, "（调用 %s）", st.Tool)
		}
		if st.IsUserStep() {
			b.WriteString(" [需用户配合]")
		}
		fmt.Fprintf(&b, "：%s\n", st.Expect)
	}
	b.WriteString("注意：核查过但排除掉的步骤也要写进 checked_nodes——「排除了」也是一种结论。\n")
	b.WriteString("标注为 [需用户配合] 的步骤，拿不到用户信息就不要写，不要编造。")
	return b.String()
}

// Report 是步骤执行情况的校验结果。
type Report struct {
	Required     int      // 全部步骤数
	AutoRequired int      // 可自动核查的步骤数（遵循率的分母）
	AutoHit      int      // 已自动核查的步骤数
	Hit          int      // 全部已核查步骤数
	Missing      []string // 漏掉的 auto 步骤
	PendingUser  []string // 尚未向用户确认的步骤（不算失职，但要在结论里体现）
	Adherence    float64  // AutoHit / AutoRequired
}

// Verify 用模型自报的 checked_nodes 与技能步骤做集合比对。
//
// 这一步把 Skill 从"更长的 prompt"变成"可断言的契约"——没有它，
// 技能写了等于没写，无法证明模型真的按流程走。
func (s *Skill) Verify(checked []string) Report {
	set := make(map[string]bool, len(checked))
	for _, c := range checked {
		set[c] = true
	}

	rep := Report{Required: len(s.Steps)}
	for _, st := range s.Steps {
		done := set[st.ID]
		if done {
			rep.Hit++
		}
		if st.IsUserStep() {
			if !done {
				rep.PendingUser = append(rep.PendingUser, st.ID)
			}
			continue
		}
		rep.AutoRequired++
		if done {
			rep.AutoHit++
		} else {
			rep.Missing = append(rep.Missing, st.ID)
		}
	}
	if rep.AutoRequired > 0 {
		rep.Adherence = float64(rep.AutoHit) / float64(rep.AutoRequired)
	} else {
		rep.Adherence = 1
	}
	return rep
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
