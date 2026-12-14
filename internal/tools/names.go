package tools

// 工具名常量。技能 YAML 里引用的工具名必须在这里，加载时做交叉校验，
// 防止有人在配置里写一个并不存在的工具，直到线上才报错。
const (
	ToolDeviceLogs   = "device.logs"
	ToolPartStock    = "part.stock"
	ToolPartAllocate = "part.allocate"
)

// KnownTools 是全部已注册工具名，供配置校验使用。
var KnownTools = []string{ToolDeviceLogs, ToolPartStock, ToolPartAllocate}

// IsKnownTool 判断工具名是否合法。
func IsKnownTool(name string) bool {
	for _, n := range KnownTools {
		if n == name {
			return true
		}
	}
	return false
}
