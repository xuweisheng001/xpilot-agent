package memory

import "time"

// SeedCases 是内置的历史案例，用于让"情景记忆"在冷启动时就有内容可召回。
//
// 注意：这些案例的描述与 testdata 里的评测集**刻意不同**。
// 如果记忆库直接放评测用例，召回就变成开卷考试，评测结果会虚高——
// 这是长期记忆最容易踩的评测污染。
func SeedCases() []Case {
	base := time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC)
	return []Case{
		{
			CaseNo: "H-2025-0901", SN: "SN-M1-0812", Model: "M1",
			FaultCode:   "LASER_NO_OUTPUT",
			Description: "客户反映开机后完全看不到光，蜂鸣器正常",
			Resolution:  "遥测功率曲线为 0，换 PSU_500W 后恢复",
			CreatedAt:   base,
		},
		{
			CaseNo: "H-2025-0915", SN: "SN-M1-0344", Model: "M1",
			FaultCode:   "LASER_NO_OUTPUT",
			Description: "切了两次之后突然不出光，重启无效",
			Resolution:  "激光管寿命耗尽，更换 LASER_TUBE_M1",
			CreatedAt:   base.AddDate(0, 0, 14),
		},
		{
			CaseNo: "H-2025-0922", SN: "SN-P2-0177", Model: "P2",
			FaultCode:   "LASER_NO_OUTPUT",
			Description: "加工到一半熄火，水温显示偏高",
			Resolution:  "散热保护触发，清理水路后恢复",
			CreatedAt:   base.AddDate(0, 0, 21),
		},
		{
			CaseNo: "H-2025-1003", SN: "SN-M1-0521", Model: "M1",
			FaultCode:   "MIRROR_DIRTY",
			Description: "同一张板上的雕刻深浅差别很大，边缘发虚",
			Resolution:  "反射镜积灰，更换 MIRROR_KIT 并重新校准焦距",
			CreatedAt:   base.AddDate(0, 1, 2),
		},
		{
			CaseNo: "H-2025-1011", SN: "SN-P2-0209", Model: "P2",
			FaultCode:   "MIRROR_DIRTY",
			Description: "用了半年后切割质量明显下降，切口发黄",
			Resolution:  "聚焦镜有烧灼点，更换镜片",
			CreatedAt:   base.AddDate(0, 1, 10),
		},
		{
			CaseNo: "H-2025-1019", SN: "SN-P2-0110", Model: "P2",
			FaultCode:   "AXIS_STUCK",
			Description: "X 轴走到中间就不动了，电机有嗡嗡声",
			Resolution:  "同步带打滑，更换后恢复",
			CreatedAt:   base.AddDate(0, 1, 18),
		},
		{
			CaseNo: "H-2025-1028", SN: "SN-M1-0663", Model: "M1",
			FaultCode:   "AXIS_STUCK",
			Description: "雕刻时突然错位，重启后又跑偏",
			Resolution:  "导轨有碎屑卡阻，清理并重新润滑",
			CreatedAt:   base.AddDate(0, 1, 27),
		},
		{
			CaseNo: "H-2025-1105", SN: "SN-F2-0031", Model: "F2",
			FaultCode:   "EXHAUST_FAIL",
			Description: "开机后气味明显变大，排风口感觉不到风",
			Resolution:  "排烟管脱落，重新固定后恢复",
			CreatedAt:   base.AddDate(0, 2, 4),
		},
	}
}
