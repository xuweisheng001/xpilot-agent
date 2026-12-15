package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"xtool/agent-mvp/internal/model"
)

func modelUsage(p, c, cached int) model.TokenUsage {
	return model.TokenUsage{PromptTokens: p, CompletionTokens: c, CachedTokens: cached}
}

func TestBuildReportAndGate(t *testing.T) {
	cases := []result{
		{evalCase: evalCase{SN: "SN-M1-0001", Description: "a", Want: "MIRROR_DIRTY"}, got: "MIRROR_DIRTY",
			confidence: 0.9, usage: modelUsage(100, 20, 10), latency: 1500 * time.Millisecond, skillName: "s1", adherence: 0.9},
		{evalCase: evalCase{SN: "SN-P2-0002", Description: "b", Want: "AXIS_STUCK"}, got: "AXIS_STUCK",
			needsHuman: true, usage: modelUsage(200, 30, 0), latency: 2 * time.Second},
		{evalCase: evalCase{SN: "SN-P2-0005", Description: "c", Want: "EXHAUST_FAIL"}, got: "AXIS_STUCK"},
		{evalCase: evalCase{SN: "SN-F2-0003", Description: "d", Want: "EXHAUST_FAIL"}, degraded: true},
	}
	rep := buildReport(cases, 0.5, 0.8, false, "qwen-plus", false, "testdata/diagnosis_cases.jsonl")
	if rep.Total != 4 || rep.Hit != 2 || rep.Accuracy != 0.5 {
		t.Fatalf("aggregate 不对: total=%d hit=%d acc=%v", rep.Total, rep.Hit, rep.Accuracy)
	}
	if rep.HumanRate != 0.25 || rep.Degraded != 1 {
		t.Fatalf("human/degraded 不对: human=%v degraded=%d", rep.HumanRate, rep.Degraded)
	}
	if rep.Passed || rep.Model != "qwen-plus" || rep.Mock {
		t.Fatalf("report 元信息不对: %+v", rep)
	}
	if len(rep.Results) != 4 || rep.Results[2].Correct || !rep.Results[0].Correct {
		t.Fatalf("results 明细不对: %+v", rep.Results)
	}
	if rep.Results[0].LatencyMS != 1500 || rep.Results[0].CachedTok != 10 {
		t.Fatalf("延迟/token 明细不对: %+v", rep.Results[0])
	}
}

func TestWriteReportCreatesDirAndValidJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "latest.json")
	rep := buildReport(nil, 1, 0.8, true, "qwen-plus", false, "cases.jsonl")
	if err := writeReport(path, rep); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got evalReport
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("写出的不是合法 JSON: %v", err)
	}
	if !got.Passed || got.Model != "qwen-plus" {
		t.Fatalf("回读内容不对: %+v", got)
	}
}

func TestLoadCases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.jsonl")
	content := `{"sn":"SN-M1-0001","description":"x","want":"MIRROR_DIRTY"}

{"sn":"SN-P2-0002","description":"y","want":"AXIS_STUCK"}
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cases, err := loadCases(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 2 || cases[1].Want != "AXIS_STUCK" {
		t.Fatalf("loadCases 不对: %+v", cases)
	}
}
