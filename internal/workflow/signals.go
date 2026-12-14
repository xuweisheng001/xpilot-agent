package workflow

// 信号与查询名。集中定义避免拼写漂移——Temporal 的信号名是字符串契约，
// 写错不会编译报错，只会在运行时静默不触发。
const (
	SignalHumanReview  = "human_review"
	SignalPathDecision = "path_decision"
	SignalStepAdvance  = "step_advance"

	QueryState = "state"
)
