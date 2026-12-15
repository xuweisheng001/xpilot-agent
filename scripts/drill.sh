#!/usr/bin/env bash
# 故障演练脚本 —— docs/DRILL.md 的可执行版。
#
#   ./scripts/drill.sh            # 全部 6 个场景
#   ./scripts/drill.sh breaker    # 只跑一个：model-down|breaker|db-down|rate-limit|bad-output|replay
#
# 场景 1-5 由 cmd/chaos 在进程内注入；场景 6 与 DB 503 依赖 Temporal testsuite /
# HTTP 层测试，用 go test 触发。任一失败退出码非 0。
set -uo pipefail
cd "$(dirname "$0")/.."

SCEN="${1:-all}"
fail=0

run() {
  local name="$1"; shift
  echo "▶ $name"
  if "$@"; then
    echo "  [PASS] $name"
  else
    echo "  [FAIL] $name"
    fail=1
  fi
}

want() { [ "$SCEN" = all ] || [ "$SCEN" = "$1" ]; }

if want model-down; then run "1. 模型不可用 / 超时" go run ./cmd/chaos -scenario model-down; fi
if want breaker;    then run "2. 模型连续失败 → 熔断" go run ./cmd/chaos -scenario breaker; fi
if want db-down; then
  run "3. DB 不可用 → Ping 失败" go run ./cmd/chaos -scenario db-down
  run "3b. DB 不可用 → /healthz 503" go test ./cmd/api/ -run TestHealthzDegradedWhenDBClosed -count=1
fi
if want rate-limit; then run "4. 客户端打满 → 429" go run ./cmd/chaos -scenario rate-limit; fi
if want bad-output; then run "5. 模型返回不合规输出" go run ./cmd/chaos -scenario bad-output; fi
if want replay;    then run "6. 状态机重复 / 乱序事件（Temporal testsuite）" go test ./internal/workflow/ -run TestWorkflow -count=1; fi

echo
if [ "$fail" -ne 0 ]; then
  echo "演练失败：至少一个场景与预期不一致"
  exit 1
fi
echo "全部场景通过"
