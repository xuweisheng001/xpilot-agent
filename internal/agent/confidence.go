package agent

import "xtool/agent-mvp/internal/model"

// Weights 是置信度三因子的权重。
//
// 当前值是工程直觉（规则覆盖率最可信，给最高权重），属于文档 §0.2 里标注的
// 【假设】。P1 累积 300 条标注样本后应当用逻辑回归校准，而不是继续拍。
type Weights struct {
	RuleHit     float64
	Consistency float64
	Evidence    float64
}

// DefaultWeights 是初始权重。
var DefaultWeights = Weights{RuleHit: 0.5, Consistency: 0.3, Evidence: 0.2}

// ComputeConfidence 合成置信度。
//
// 三个因子都是确定性的、可复盘的，不使用模型自报的 confidence——
// 模型对自己错误的答案同样自信，自报值无法用于卡阈值。
func ComputeConfidence(checked, required []string, samples []string, evidenceCount, requiredEvidence int, w Weights) model.ConfidenceBreakdown {
	var b model.ConfidenceBreakdown
	b.RuleHitRatio = ruleHitRatio(checked, required)
	b.SampleConsistency = sampleConsistency(samples)
	b.EvidenceCoverage = evidenceCoverage(evidenceCount, requiredEvidence)
	b.Final = w.RuleHit*b.RuleHitRatio + w.Consistency*b.SampleConsistency + w.Evidence*b.EvidenceCoverage
	if b.Final > 1 {
		b.Final = 1
	}
	return b
}

func ruleHitRatio(checked, required []string) float64 {
	if len(required) == 0 {
		return 0
	}
	set := make(map[string]struct{}, len(checked))
	for _, c := range checked {
		set[c] = struct{}{}
	}
	hit := 0
	for _, r := range required {
		if _, ok := set[r]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(required))
}

func sampleConsistency(samples []string) float64 {
	if len(samples) == 0 {
		return 0
	}
	counts := make(map[string]int, len(samples))
	max := 0
	for _, s := range samples {
		counts[s]++
		if counts[s] > max {
			max = counts[s]
		}
	}
	return float64(max) / float64(len(samples))
}

func evidenceCoverage(have, required int) float64 {
	if required <= 0 {
		return 1
	}
	r := float64(have) / float64(required)
	if r > 1 {
		return 1
	}
	return r
}
