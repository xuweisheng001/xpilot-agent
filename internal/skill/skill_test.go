package skill

// 技能库的守卫测试。技能是配置，配置最容易"看起来对、跑起来错"，
// 所以这里重点测三件事：加载校验、匹配命中、步骤比对。

import (
	"strings"
	"testing"

	"xtool/agent-mvp/internal/model"
	"xtool/agent-mvp/internal/tools"
)

func mustLoad(t *testing.T) *Registry {
	t.Helper()
	reg, err := Load()
	if err != nil {
		t.Fatalf("加载技能库: %v", err)
	}
	return reg
}

func TestLoad(t *testing.T) {
	reg := mustLoad(t)
	if len(reg.All()) < 2 {
		t.Fatalf("至少应有兜底技能 + 一个业务技能，实际 %d", len(reg.All()))
	}
	if reg.Default() == nil {
		t.Fatal("缺少兜底技能")
	}
}

// 每个在目录里的故障码都必须有对应技能，否则会出现"能诊断出来但没排查流程"。
func TestEveryFaultCodeHasSkill(t *testing.T) {
	reg := mustLoad(t)
	for _, code := range model.FaultCodes() {
		sk := reg.Match(code, "M1")
		if sk == reg.Default() {
			t.Errorf("故障码 %s 没有专属技能，会退到兜底流程", code)
		}
		if len(sk.Match.FaultCodes) == 0 || !contains(sk.Match.FaultCodes, code) {
			t.Errorf("故障码 %s 匹配到的技能 %s 并未声明它", code, sk.Name)
		}
	}
}

func TestMatchFallsBackToDefault(t *testing.T) {
	reg := mustLoad(t)
	if got := reg.Match("NOT_A_FAULT_CODE", "M1"); got != reg.Default() {
		t.Fatalf("未知故障码应回落到兜底技能，实际 %s", got.Name)
	}
	if got := reg.Match("", "M1"); got != reg.Default() {
		t.Fatalf("空故障码应回落到兜底技能，实际 %s", got.Name)
	}
}

func TestMatchHonorsModelFilter(t *testing.T) {
	reg := &Registry{
		byFault: map[string]*Skill{
			"X": {Name: "机型限定", Version: 1, Match: Match{FaultCodes: []string{"X"}, Models: []string{"M1"}},
				Steps: []Step{{ID: "a", Expect: "e"}}},
		},
		all: []*Skill{},
		def: &Skill{Name: "兜底", Version: 1, Steps: []Step{{ID: "a", Expect: "e"}}},
	}
	if got := reg.Match("X", "M1"); got.Name != "机型限定" {
		t.Fatalf("M1 应命中机型限定技能，实际 %s", got.Name)
	}
	if got := reg.Match("X", "F2"); got.Name != "兜底" {
		t.Fatalf("F2 未在 Models 中，应回落兜底，实际 %s", got.Name)
	}
}

func TestRenderMentionsEveryStep(t *testing.T) {
	reg := mustLoad(t)
	for _, sk := range reg.All() {
		out := sk.Render()
		for _, st := range sk.Steps {
			if !strings.Contains(out, st.ID) {
				t.Errorf("技能 %s 的渲染结果缺少步骤 %s", sk.Name, st.ID)
			}
		}
		if out != sk.Render() {
			t.Errorf("技能 %s 渲染不稳定，会破坏 prompt 缓存", sk.Name)
		}
	}
}

func TestVerify(t *testing.T) {
	sk := &Skill{Steps: []Step{
		{ID: "a", Expect: "e1"},
		{ID: "b", Expect: "e2"},
		{ID: "c", Expect: "e3"},
		{ID: "d", Expect: "e4"},
	}}

	rep := sk.Verify([]string{"a", "b", "zzz"})
	if rep.Required != 4 || rep.Hit != 2 {
		t.Fatalf("期望 2/4，实际 %d/%d", rep.Hit, rep.Required)
	}
	if rep.Adherence != 0.5 {
		t.Fatalf("期望 0.5，实际 %v", rep.Adherence)
	}
	if strings.Join(rep.Missing, ",") != "c,d" {
		t.Fatalf("缺失步骤应为 c,d，实际 %v", rep.Missing)
	}

	if full := sk.Verify([]string{"a", "b", "c", "d"}); full.Adherence != 1 {
		t.Fatalf("全覆盖应为 1，实际 %v", full.Adherence)
	}
	if none := sk.Verify(nil); none.Adherence != 0 || none.Hit != 0 {
		t.Fatalf("完全没执行应为 0，实际 %+v", none)
	}
}

// ---- 以下测配置校验：写错了必须加载失败，而不是带病上线 ----

func baseSkill() *Skill {
	return &Skill{
		Name:    "测试技能",
		Version: 1,
		Match:   Match{FaultCodes: []string{"LASER_NO_OUTPUT"}},
		Steps:   []Step{{ID: "a", Tool: tools.ToolDeviceLogs, Expect: "e"}},
	}
}

func TestValidateOK(t *testing.T) {
	if err := validate(baseSkill(), "ok.yaml"); err != nil {
		t.Fatalf("合法技能不应报错: %v", err)
	}
}

func TestValidateRejectsUnknownTool(t *testing.T) {
	sk := baseSkill()
	sk.Steps[0].Tool = "device.destroy"
	err := validate(sk, "bad.yaml")
	if err == nil || !strings.Contains(err.Error(), "不存在的工具") {
		t.Fatalf("应拒绝未知工具，实际 %v", err)
	}
}

func TestValidateRejectsUnknownFaultCode(t *testing.T) {
	sk := baseSkill()
	sk.Match.FaultCodes = []string{"NOT_IN_TREE"}
	err := validate(sk, "bad.yaml")
	if err == nil || !strings.Contains(err.Error(), "不在 model.FaultTree") {
		t.Fatalf("应拒绝未知故障码，实际 %v", err)
	}
}

func TestValidateRejectsDuplicateStepID(t *testing.T) {
	sk := baseSkill()
	sk.Steps = append(sk.Steps, Step{ID: "a", Expect: "e2"})
	err := validate(sk, "bad.yaml")
	if err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("应拒绝重复步骤 id，实际 %v", err)
	}
}

func TestValidateRejectsTooManySteps(t *testing.T) {
	sk := baseSkill()
	sk.Steps = nil
	for i := 0; i < DefaultMaxSteps+1; i++ {
		sk.Steps = append(sk.Steps, Step{ID: string(rune('a' + i)), Expect: "e"})
	}
	err := validate(sk, "bad.yaml")
	if err == nil || !strings.Contains(err.Error(), "超过上限") {
		t.Fatalf("应拒绝超长技能，实际 %v", err)
	}
}

func TestValidateRejectsMissingExpect(t *testing.T) {
	sk := baseSkill()
	sk.Steps[0].Expect = ""
	err := validate(sk, "bad.yaml")
	if err == nil || !strings.Contains(err.Error(), "expect") {
		t.Fatalf("步骤缺判据应报错，实际 %v", err)
	}
}

func TestValidateDefaultSkillCannotDeclareFaultCodes(t *testing.T) {
	sk := baseSkill()
	err := validate(sk, DefaultSkillFile)
	if err == nil || !strings.Contains(err.Error(), "兜底技能不应声明") {
		t.Fatalf("兜底技能不应声明 fault_codes，实际 %v", err)
	}
}
