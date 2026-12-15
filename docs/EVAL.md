# 评测规范（EVAL）

评测是"我测量过这个系统"的证据。这份文档规定：数据长什么样、怎么标、
指标怎么算、门禁怎么跑、结果怎么入档。改评测集之前先读这里。

---

## 1. 数据格式

`testdata/diagnosis_cases.jsonl`，每行一条 JSON：

| 字段 | 类型 | 含义 |
|---|---|---|
| `sn` | string | 设备序列号，必须在种子设备里存在（`SN-M1-0001` 等） |
| `description` | string | 客户原话风格的问题描述（中英混合，可有口语/拼写错误） |
| `want` | string | 标准答案：故障码，必须在 `model.FaultTree` 里 |

当前规模：**60 条**（`LASER_NO_OUTPUT` 16 / `MIRROR_DIRTY` 15 / `AXIS_STUCK` 15 / `EXHAUST_FAIL` 14），
覆盖 5 台设备、`M1`/`P2`/`F2` 三个机型。

意图分流评测集：`testdata/ask_cases.jsonl`（20 条，`cmd/route` 使用）。

## 2. 标注规则

1. **`want` 是维修站最终判定的根因码**（strict top-1）。模型给出不同码 = 错，
   包括"看起来也合理"的码——评测只认唯一答案。
2. **不要写和情景记忆种子（`internal/memory/seed.go`）相同或近似的描述。**
   记忆召回会把历史案例注入 prompt，评测用例如果和记忆库重合就是开卷考试，
   结果虚高（TD-008 的口径就是这么定义的）。
3. **同一描述不得重复**；不同用例不共享完全相同的措辞（避免测"记忆"而不是"诊断"）。
4. **描述要有噪声**：口语、中英混杂、只说现象不说原因（如"雕刻深浅不一"而不是
   "反射镜脏了"）。但必须包含可判定的信息——纯信息不足的用例应该走转人工，
   不属于故障码 top-1 评测的范畴。
5. **不写 PII**（真实手机号/邮箱/地址/姓名）。脱敏在 prompt 前会做，但评测集本身
   也不应带。
6. **类别平衡**：每个故障码目标 ≥ 10 条，设备覆盖尽量均匀。
7. **转人工 / 降级不算进 accuracy**：它们是独立的比率指标（见下）。
   目前 `want` 只能表达故障码，不能表达"应转人工"——这是已知局限。

### 加用例的流程

1. 新用例先自己标 `want`，再用**第二个人盲标一次**（不看第一份标注）；
2. 不一致 → 回到证据（设备日志 / 维修记录）定夺，并把分歧原因写进 PR 说明；
3. 不改已有用例的 `want`（除非有明确证据错了，此时 PR 里写明改了什么、为什么）；
4. `go run ./cmd/eval -mock` 确认加载与链路正常，再跑真实模型看指标变化。

> 当前状态：评测集为单人手写，尚未做双人盲标——这是公开的已知缺口，
> 扩集时应优先补上交叉复核。

## 3. 指标口径（`cmd/eval` 输出）

| 指标 | 定义 |
|---|---|
| top-1 accuracy | `正确条数 / 总条数`；`err != nil` 或 `degraded` 计为错 |
| 转人工率 | `needs_human` 占比（置信度 < 0.85 / 故障码未知 / 技能未执行） |
| 降级数 | `degraded` 的条数（模型不可用、schema 不合法、超预算等） |
| 技能遵循率 | 自动可核查步骤的完成比例（均值） |
| 延迟 | 单条诊断耗时（评估模型/网络，不是 SLA） |
| token / 成本 | 统一走 `internal/cost.Sum` + `PriceFor(model)`（按模型价目，见 TD-011） |

## 4. 两道运行方式

```bash
# ① 离线桩（不花钱）：验证评测链路本身
make eval-mock          # → docs/eval-results/mock-latest.json

# ② 真实模型 + 门禁（需要 .env / 环境变量里的 LLM_*）
make eval-gate          # 默认阈值 EVAL_MIN_ACCURACY=0.8；低于阈值退出码非 0
EVAL_MIN_ACCURACY=0.85 make eval-gate
```

- `make eval-gate` 会先写 `docs/eval-results/latest.json`，再判定是否过门禁——
  **失败的结果也入档**，用于事后对比。
- 结果 JSON 包含：时间、模型名、是否 mock、用例文件、总数/命中/准确率/转人工率/降级数、
  阈值、是否通过，以及每条用例的明细（want/got/正确与否/置信度/延迟/token/skill）。
- 对比两次结果（`jq` / `diff`）即可回答"改了 prompt / 换了模型之后指标往哪走"。

### CI 里为什么只跑 `-mock`

CI 没有模型 key，也不应该在 PR 里烧 token。CI 的 `eval pipeline smoke` 只验证
评测链路不坏（加载用例、跑完、出指标）。**真实模型门禁靠本地/发布前手动跑
`make eval-gate`**，结果文件随 PR 提交。

## 5. 结果入档

```
docs/eval-results/
  latest.json        # 最近一次真实模型评测（make eval-gate）
  mock-latest.json   # 最近一次离线桩冒烟（make eval-mock）
```

入档文件带时间戳与模型名，方便回看每次 prompt / skill / 模型变更后的指标走势。
