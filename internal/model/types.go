// Package model 定义跨包共享的业务对象。
//
// 设计要点：编排层（workflow）与能力层（activity/agent/tools）都只依赖本包，
// 避免 workflow <-> activity 之间的循环依赖。这也是"跨域协同走共享业务对象
// 而不是 Agent 之间自由对话"的代码落点。
package model

import "time"

// Node 是 8 节点状态机的节点标识。
type Node string

const (
	NodeIntake      Node = "intake"
	NodeDiagnosis   Node = "diagnosis"
	NodePrecheck    Node = "precheck"
	NodePathDecide  Node = "path_decision"
	NodeAppointment Node = "appointment"
	NodeRepair      Node = "repair"
	NodeQA          Node = "qa"
	NodeSettle      Node = "settle"
	NodeDone        Node = "done"
	NodeEscalated   Node = "escalated"
)

// ServicePath 是路径决策节点的五种出口。
type ServicePath string

const (
	PathUndecided ServicePath = ""
	PathRemoteFix ServicePath = "remote_fix"
	PathRepair    ServicePath = "repair"
	PathOnsite    ServicePath = "onsite"
	PathExchange  ServicePath = "exchange"
	PathTransfer  ServicePath = "transfer"
)

// RiskLevel 对应写闸门的四级风险。
type RiskLevel string

const (
	RiskGreen  RiskLevel = "green"
	RiskTeal   RiskLevel = "teal"
	RiskOrange RiskLevel = "orange"
	RiskRed    RiskLevel = "red"
)

// Input 是工作时序的输入。
type Input struct {
	CaseNo string
	// TraceID 是 HTTP 请求的 X-Request-Id，用于把一次 API 调用和后续
	// workflow / activity 的日志串起来（从工单反查请求）。
	TraceID             string
	SN                  string
	Channel             string
	Locale              string
	Description         string
	Attachments         []string
	LockTTL             time.Duration // 备件锁定看门狗时长
	ReviewTTL           time.Duration // 人工复核等待时长
	PathTTL             time.Duration // 路径决策等待时长
	ConfidenceThreshold float64
}

// WithDefaults 补齐零值，保证演示与测试可以用最小的 Input 跑起来。
func (in Input) WithDefaults() Input {
	if in.LockTTL <= 0 {
		in.LockTTL = 2 * time.Hour
	}
	if in.ReviewTTL <= 0 {
		in.ReviewTTL = 24 * time.Hour
	}
	if in.PathTTL <= 0 {
		in.PathTTL = 72 * time.Hour
	}
	if in.ConfidenceThreshold <= 0 {
		in.ConfidenceThreshold = 0.85
	}
	if in.Locale == "" {
		in.Locale = "en-US"
	}
	return in
}

// Snapshot 是跨 Agent 传递的唯一共享对象（只读视图）。
type Snapshot struct {
	CaseNo      string
	TraceID     string
	SN          string
	Model       string
	Node        Node
	Locale      string
	Description string
	Attachments []string
	// FaultCodeCandidates 来自受理阶段的初判。
	// 技能匹配必须用它，而不是等诊断出故障码再匹配——后者是循环论证。
	FaultCodeCandidates []string
	Diagnosis           *DiagnosisResult
	Precheck            *PrecheckResult
}

// PartRef 指向 BOM 主数据中的备件。RequiredBOM 必须由主数据填充，不允许模型自造。
type PartRef struct {
	SKU        string
	Name       string
	Qty        int
	UnitPrice  float64
	Category   string
	Consumable bool
	Accessory  bool
}

// EvidenceRef 是用户提供的证据（照片/视频/设备日志）。
type EvidenceRef struct {
	Kind string // photo | video | log | telemetry
	Ref  string
}

// IntakeResult 是受理 Agent 的结构化产出。
type IntakeResult struct {
	SN                  string
	Model               string
	Locale              string
	FaultCodeCandidates []string
	NeedDiagnosis       bool
	Degraded            bool
}

// ConfidenceBreakdown 让置信度可解释、可复盘。Final 由代码合成，不是模型自报。
type ConfidenceBreakdown struct {
	RuleHitRatio      float64
	SampleConsistency float64
	EvidenceCoverage  float64
	Final             float64
}

// TokenUsage 记录一次运行的模型消耗，用于成本核算。
// 它不参与任何业务判定，只是可观测性的一部分。
type TokenUsage struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
}

// Total 返回总 token。
func (u TokenUsage) Total() int { return u.PromptTokens + u.CompletionTokens }

// DiagnosisResult 是诊断 Agent 的结构化结论。
type DiagnosisResult struct {
	CaseNo        string
	FaultCode     string
	Confidence    float64
	Parts         ConfidenceBreakdown
	IsHardware    bool
	RemoteFixable bool
	RequiredBOM   []PartRef
	Evidence      []EvidenceRef
	CheckedNodes  []string
	NeedsHuman    bool
	Degraded      bool
	Usage         TokenUsage
	// 技能执行情况，用于计算步骤遵循率与按技能维度做报表
	SkillName    string
	SkillVersion int
	Adherence    float64
	MissingSteps []string // 漏掉的自动核查步骤
	PendingSteps []string // 尚未向用户确认的步骤
	// 上下文装配情况，用于观测压缩是否发生
	ContextCompressed bool
	ContextTokens     int
}

// PrecheckResult 是备件预检的结构化产出。
type PrecheckResult struct {
	Available    bool
	NearestStore string
	DistanceKM   int
	ETAs         []string
	Allocated    []string
	Unknown      bool
}

// WarrantyDecision 只能由查库 + 规则引擎产出。
type WarrantyDecision struct {
	InWarranty             bool
	CoveredBy              string // warranty | care | none | manual_review
	Reason                 string
	NeedManualReview       bool
	ShippingResponsibility string // xtool | customer
}

// Covered 表示这份工单的备件费用是否由 xTool 承担。
// 注意 Care 与基础保修是两回事：Care 可以覆盖已经过保的部件，
// 但不能覆盖耗材与附件。所以判断的是"是否免费"，不是"是否在保"。
func (w WarrantyDecision) Covered() bool {
	return w.InWarranty || w.CoveredBy == "care"
}

// LineItem 是报价单的一行。
type LineItem struct {
	Name      string
	Qty       int
	UnitPrice float64
	Amount    float64
}

// Quote 的金额全部由代码计算，LLM 解释层只读。
type Quote struct {
	CaseNo    string
	Currency  string
	LineItems []LineItem
	Subtotal  float64
	Tax       float64
	Total     float64
	Hash      string
}

// ReviewDecision 是人工复核信号载荷。
type ReviewDecision struct {
	Approved          bool
	Reviewer          string
	Note              string
	FaultCodeOverride string
}

// PathDecision 是路径决策信号载荷。
type PathDecision struct {
	Path     ServicePath
	Reviewer string
	Note     string
}

// StepAdvance 表示"流程已推进"，用于取消备件锁定看门狗。
type StepAdvance struct {
	Step string
}

// Result 是工作流对外的最终视图，也用作 Query 的返回类型。
type Result struct {
	CaseNo           string
	SN               string
	Node             Node
	Path             ServicePath
	Diagnosis        *DiagnosisResult
	Precheck         *PrecheckResult
	Warranty         *WarrantyDecision
	Quote            *Quote
	History          []string
	EscalationReason string
	// 下面两个标记让外部（演示脚本/前端）能准确知道"现在在等谁"，
	// 而不是靠轮询 Node 猜时序——猜时序是演示脚本最容易写错的地方。
	AwaitingReview bool
	AwaitingPath   bool
}
