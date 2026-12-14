# TD-003 模型看不到 schema，输出契约没写进 prompt

| 项 | 内容 |
|---|---|
| 发现时间 | 2026-12-13 |
| 发现方式 | 接真实模型（qwen-plus）后评测全部降级 |
| 严重级别 | P1（功能不可用） |
| 状态 | 已关闭 |

## 1. 现象

接上真实模型后，所有诊断都返回空结论，置信度 0.000：

```
诊断 : (空)  置信度 0.000（规则 0.00 / 一致 0.00 / 证据 0.00）
```

worker 日志只有一行：

```
level=WARN msg=diagnose_degraded reason=output_schema_invalid
```

## 2. 影响

- 真实模型完全不可用，只能用离线桩
- 更危险的是：这个问题**只在真实模型上出现**，桩数据永远是"正确形状"，
  所以单测全绿也发现不了

## 3. 根因

第一版的理解是"用 JSON Schema 约束输出"。但 **模型根本看不到那个 schema**——
它只存在于我们的校验代码里。prompt 里只写了规则（"只用 BOM 里的 SKU"），
没写字段清单。

qwen-plus 于是返回：

```json
{"fault_code":"LASER_NO_OUTPUT","checked_nodes":[...],
 "required_bom":["PSU-M1-24V-5A","LT-M1-80W-FC"]}
```

三个问题：
1. 漏了 `is_hardware` / `remote_fixable` / `evidence` 三个必填字段
2. `required_bom` 写成了字符串数组，schema 要求对象数组
3. 编造了 BOM 里不存在的 SKU

修复重试两次仍然失败（模型没有足够信息知道"正确形状"），最终降级。

## 4. 定位过程

1. `cmd/probe` 打印原始输出与校验错误，直接看到缺字段
2. 对照 system prompt：只有规则，没有结构
3. 结论：**schema 是兜底，不是沟通手段**

## 5. 修复

### 5.1 第一轮：把契约写进 prompt

补了完整字段清单、类型、JSON 示例。一次通过。

### 5.2 第二轮：让 prompt 从 schema 生成，避免再次漂移

手工维护两份（prompt 里一份、代码里一份）迟早再漂。改成
`internal/agent/schema.go`：以 schema 为唯一事实来源，渲染出示例与字段说明。

七条守卫（`schema_test.go`）里最关键的两条：

- `TestSkeletonValidatesAgainstSchema`：**生成的示例必须通过 schema 自身校验**
- `TestPromptIsDeterministic`：渲染结果逐字节稳定（顺序抖动会让 prompt 缓存命中率归零）

### 5.3 第三轮：类型表达式对模型不够

改成生成后，`required_bom` 又挂了，**4/4 复现**：

```
"required_bom": ["PSU_500W", "LASER_TUBE_M1"]   // 字符串数组
```

类型表达式 `array<object{sku: string, qty: integer}>` 对人是清楚的，对模型不够。
补了一条由 schema 自动生成的形状说明：

```
元素必须是对象，形如 {"sku": string, "qty": integer}，不接受字符串数组
```

失败率从 4/4 降到约 1/3，剩下的由修复重试兜住。

## 6. 验证

| 验证项 | 方式 | 结果 |
|---|---|---|
| 真实模型能产出合规输出 | `go run ./cmd/probe` | schema 校验 OK |
| 全量评测 | `go run ./cmd/eval` | 16/16 通过，降级率 0% |
| 漂移不会悄悄发生 | `schema_test.go` 7 条 | 全绿 |

## 7. 遗留与后续

- 仍有约 1/3 的首次输出不合规，依赖修复重试。根因是 provider 没有原生
  structured output 支持；换支持 `response_format: json_schema` 的模型可以进一步降
- `candidatesFromText` 的关键词映射是照着评测集写的，不能外推（见 TD-008 相关讨论）

## 8. 教训

**"我用 JSON Schema 约束了输出"这句话经常是假的**——约束发生在校验侧，不发生在生成侧。
模型要么能看到 schema（provider 原生支持），要么必须把契约写进 prompt。

第二条：**正例 + 反例才够**。类型表达式对人清楚，对模型不够；必须给出
"应该长什么样"和"不能长什么样"。

第三条：**修复重试是第二道防线，不能当主防线**。它掩盖 prompt 的问题，
让人误以为"已经处理了结构化输出"。
