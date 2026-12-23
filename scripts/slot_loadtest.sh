#!/usr/bin/env bash
# P1-15 槽内核并发压测。
#
# 默认：10 槽 × 10 秒（fake claude，冒烟，~10 s）。
# 1 小时版：SLOTKERNEL_LOAD_SECONDS=3600 scripts/slot_loadtest.sh
# 真 claude：SLOTKERNEL_CLI_PATH=/path/to/claude \
#           SLOTKERNEL_EXTRA_ENV="ANTHROPIC_BASE_URL=http://127.0.0.1:18901:_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL=1:ANTHROPIC_AUTH_TOKEN=sk-ant-oat01-mocktoken" \
#           scripts/slot_loadtest.sh
#
# 观察项：请求数 / 错误率（< 0.5% 才通过）/ goroutine 数（起止不涨）/ 槽重启数 /
# 首字节均值 / 退出后无 slot.pid 残留。日志同时写到 /tmp/slot_load.log。
set -euo pipefail

cd "$(dirname "$0")/../backend"
OUT="${SLOTKERNEL_LOAD_LOG:-/tmp/slot_load.log}" 2>/dev/null || OUT=/tmp/slot_load.log
echo "slot loadtest: seconds=${SLOTKERNEL_LOAD_SECONDS:-10} cli=${SLOTKERNEL_CLI_PATH:-fake}" | tee "$OUT"
CGO_ENABLED=0 go test ./internal/slotkernel/ -run TestLoad_10Slots -count=1 -timeout 90m -v 2>&1 | tee -a "$OUT"
echo "--- summary ---"
grep -E "loadtest slots=|first_byte_ms|--- (PASS|FAIL)" "$OUT" | tail -5
