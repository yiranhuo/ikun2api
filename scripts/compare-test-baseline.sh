#!/usr/bin/env bash
# M0 / P0-06: 回归基线比对。
# 用法：scripts/compare-test-baseline.sh [log-path]
# 运行 service 单测（需 -tags unit，CGO_ENABLED=0），把 `--- FAIL: TestName` 与
# scripts/test-baseline.txt 比对：
#   - 基线内 → 预存失败（允许）
#   - 新增    → 本次改动引入的回归，退出码 2
#   - 修复    → 基线内但本次通过（信息）
set -uo pipefail
cd "$(dirname "$0")/.."
LOG="${1:-/tmp/ikun2api-service-unit.log}"
BASE="scripts/test-baseline.txt"

echo "==> running CGO_ENABLED=0 go test -tags unit -count=1 ./internal/service/ (log: $LOG)"
( cd backend && CGO_ENABLED=0 go test -tags unit -count=1 ./internal/service/ ) >"$LOG" 2>&1
rc=$?
grep -E '^--- FAIL: ' "$LOG" | sed -E 's/^--- FAIL: ([^ ]+).*/\1/' | sort -u > "${LOG}.fails" || true
sort -u "$BASE" > "${LOG}.base"

new=$(comm -13 "${LOG}.base" "${LOG}.fails")
fixed=$(comm -23 "${LOG}.base" "${LOG}.fails")
base_n=$(wc -l < "${LOG}.base" | tr -d ' ')
fail_n=$(wc -l < "${LOG}.fails" | tr -d ' ')

echo "baseline failures: $base_n   current failures: $fail_n   go test rc: $rc"
if [ -n "$fixed" ]; then echo "--- fixed vs baseline:"; echo "$fixed"; fi
if [ -n "$new" ]; then
  echo "--- NEW FAILURES (regressions):"
  echo "$new"
  echo "RESULT: REGRESSION"
  exit 2
fi
echo "RESULT: OK (no new failures vs baseline)"
[ "$rc" -ne 0 ] && [ "$fail_n" -eq 0 ] && { echo "go test failed without parseable FAIL lines; see log"; exit 1; }
exit 0
