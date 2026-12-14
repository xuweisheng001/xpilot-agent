package agent_test

import (
	"testing"

	"xtool/agent-mvp/internal/agent"
)

func TestComputeConfidence_PartialCoverage(t *testing.T) {
	b := agent.ComputeConfidence(
		[]string{"power_supply"},
		[]string{"power_supply", "laser_tube", "mirror", "water_flow"},
		[]string{"LASER_NO_OUTPUT", "LASER_NO_OUTPUT", "LASER_NO_OUTPUT"},
		0, 2,
		agent.DefaultWeights,
	)
	// 0.5*0.25 + 0.3*1.0 + 0.2*0.0 = 0.425
	if diff(b.Final, 0.425) > 1e-9 {
		t.Fatalf("期望 0.425，实际 %.4f", b.Final)
	}
	if b.Final >= 0.85 {
		t.Fatal("只覆盖 1/4 节点且无证据，不应达到阈值")
	}
}

func TestComputeConfidence_FullCoverage(t *testing.T) {
	b := agent.ComputeConfidence(
		[]string{"power_supply", "laser_tube", "mirror", "water_flow"},
		[]string{"power_supply", "laser_tube", "mirror", "water_flow"},
		[]string{"LASER_NO_OUTPUT", "LASER_NO_OUTPUT", "LASER_NO_OUTPUT"},
		2, 2,
		agent.DefaultWeights,
	)
	if b.Final != 1 {
		t.Fatalf("全量覆盖应为 1，实际 %.4f", b.Final)
	}
}

func TestComputeConfidence_InconsistentSamples(t *testing.T) {
	b := agent.ComputeConfidence(
		[]string{"power_supply", "laser_tube", "mirror", "water_flow"},
		[]string{"power_supply", "laser_tube", "mirror", "water_flow"},
		[]string{"LASER_NO_OUTPUT", "PSU_FAIL", "AXIS_STUCK"},
		2, 2,
		agent.DefaultWeights,
	)
	// 三次采样三个不同结论 -> 一致性 0.333
	if diff(b.SampleConsistency, 1.0/3.0) > 1e-9 {
		t.Fatalf("期望 0.333，实际 %.4f", b.SampleConsistency)
	}
	if b.Final >= 0.85 {
		t.Fatalf("采样不一致时不应达到阈值，实际 %.4f", b.Final)
	}
}

func TestComputeConfidence_UnknownFaultCode(t *testing.T) {
	// 必查节点为空时覆盖率记 0，确保"未知故障码"必然低置信度
	b := agent.ComputeConfidence([]string{"x"}, []string{}, []string{"FOO"}, 0, 1, agent.DefaultWeights)
	if b.Final >= 0.85 {
		t.Fatalf("未知故障码不应达到阈值，实际 %.4f", b.Final)
	}
}

func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}
