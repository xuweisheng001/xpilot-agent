package workflow

import "xtool/agent-mvp/internal/model"

// State 是工作流的持久化状态。
//
// 注意：它不是 Agent 的"记忆"，而是工单的事实。Agent 只能读快照（Snapshot），
// 只有本工作流能改它。这条边界是"状态归状态机、不归 LLM 上下文"的代码落点。
type State struct {
	CaseNo      string
	TraceID     string
	SN          string
	Model       string
	Description string
	Locale      string

	Node model.Node
	Path model.ServicePath

	Intake    *model.IntakeResult
	Diagnosis *model.DiagnosisResult
	Precheck  *model.PrecheckResult
	Warranty  *model.WarrantyDecision
	Quote     *model.Quote

	HumanReviewed bool
	Review        model.ReviewDecision
	PathDecided   bool
	PathDecision  model.PathDecision

	Locked       []string
	LockReleased bool

	AwaitingReview bool
	AwaitingPath   bool

	History          []string
	EscalationReason string
}

func newState(in model.Input) *State {
	return &State{
		CaseNo:      in.CaseNo,
		TraceID:     in.TraceID,
		SN:          in.SN,
		Description: in.Description,
		Locale:      in.Locale,
		Node:        model.NodeIntake,
		History:     []string{"intake"},
	}
}

func (s *State) record(step string) {
	s.History = append(s.History, step)
}

func (s *State) applyIntake(r model.IntakeResult) {
	s.Intake = &r
	if r.Model != "" {
		s.Model = r.Model
	}
	s.Node = model.NodeDiagnosis
	s.record("intake_done")
}

func (s *State) applyDiagnosis(r model.DiagnosisResult) {
	s.Diagnosis = &r
	s.Node = model.NodePrecheck
}

func (s *State) applyPrecheck(r model.PrecheckResult) {
	s.Precheck = &r
	s.Locked = append([]string(nil), r.Allocated...)
	s.Node = model.NodePathDecide
	s.record("precheck_done")
}

// Snapshot 返回给 Activity 的只读视图。
func (s *State) Snapshot() model.Snapshot {
	var candidates []string
	if s.Intake != nil {
		candidates = s.Intake.FaultCodeCandidates
	}
	return model.Snapshot{
		TraceID:             s.TraceID,
		FaultCodeCandidates: candidates,
		CaseNo:              s.CaseNo,
		SN:                  s.SN,
		Model:               s.Model,
		Node:                s.Node,
		Locale:              s.Locale,
		Description:         s.Description,
		Diagnosis:           s.Diagnosis,
		Precheck:            s.Precheck,
	}
}

// Result 是对外视图，也是 Query 的返回值。
func (s *State) Result() model.Result {
	return model.Result{
		CaseNo:           s.CaseNo,
		SN:               s.SN,
		Node:             s.Node,
		Path:             s.Path,
		Diagnosis:        s.Diagnosis,
		Precheck:         s.Precheck,
		Warranty:         s.Warranty,
		Quote:            s.Quote,
		History:          append([]string(nil), s.History...),
		EscalationReason: s.EscalationReason,
		AwaitingReview:   s.AwaitingReview,
		AwaitingPath:     s.AwaitingPath,
	}
}

func (s *State) escalate(reason string) model.Result {
	s.Node = model.NodeEscalated
	s.EscalationReason = reason
	s.record("escalated:" + reason)
	return s.Result()
}
