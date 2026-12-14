# TD-009 `.gitignore` 裸模式误伤 `cmd/` 目录

| 项 | 内容 |
|---|---|
| 发现时间 | 2026-12-14 |
| 发现方式 | 首次提交后核对文件清单 |
| 严重级别 | P2（构建产物缺失，但编译期不报错） |
| 状态 | 已关闭 |

## 1. 现象

第一次 `git add -A` 后，仓库里缺了四个命令目录：

```
cmd/eval/main.go
cmd/probe/main.go
# 缺少 cmd/api、cmd/demo、cmd/simulate、cmd/worker
```

但本地 `go build ./...` 完全正常——因为文件都还在工作区，只是没被提交。

## 2. 影响

如果没核对就推送，远端仓库无法编译（`internal/*` 引用这些命令不会报错，
但四个入口消失），别人克隆下来跑不了 `go run ./cmd/worker`。

这类问题在本地永远发现不了，只有"克隆一份新仓库"才会暴露。

## 3. 根因

`.gitignore` 里写的是裸模式：

```
simulate
demo
worker
api
```

意图是忽略**根目录下编译出来的二进制**，但裸模式会匹配任意层级下同名的
文件和目录，于是 `cmd/simulate/`、`cmd/demo/`、`cmd/worker/`、`cmd/api/`
整目录被忽略。

## 4. 定位过程

1. `git status --short` 数了一下文件：42 条暂存记录，但 `ls cmd/` 有 6 个目录
2. `grep "cmd/"` 只出 2 条 → 确认 4 个目录被忽略
3. `git check-ignore -v cmd/worker` 指向 `.gitignore` 里的 `worker` 行

## 5. 修复

改成锚定根目录的写法：

```gitignore
# 构建产物（仅根目录下的二进制，不要写成裸模式，否则会误伤 cmd/ 下的同名目录）
/bin/
/simulate
/demo
/worker
/api
/eval
/probe
```

并在注释里写明原因，避免以后有人"顺手简化"回去。

## 6. 验证

- `git status --short` 42 个文件，6 个 `cmd/*/main.go` 齐全
- 推送后核对远端：`git ls-tree -r origin/main --name-only | grep cmd/` → 6 条
- 克隆验证：远端文件清单与本地跟踪清单完全一致

顺带发现另一个漏提交的文件 `.env.example`（分组提交时漏加），补了一个提交修复。

## 7. 遗留与后续

- 建议在 CI 里加一步"干净克隆后 `go build ./...`"，能自动拦住这类问题
- 目前没有 CI，这是已知缺口

## 8. 教训

**`.gitignore` 的裸模式几乎总是错的**，除非你确实想忽略所有同名文件。
默认应该加 `/` 前缀锚定根目录。

第二条：**"本地能跑"不能证明"仓库是完整的"**。提交后必须核对文件清单，
或者用干净克隆验证。这次是靠 `git status --short | grep cmd/` 发现的。
