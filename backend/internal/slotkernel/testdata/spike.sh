#!/usr/bin/env bash
# spike.sh — P1-05 stream-json 双向协议 spike（可重跑）。
#
# 用真 claude CLI（版本由 SLOT_CLAUDE_CLI 指定，默认 /usr/local/bin/claude）
# 走与槽内核相同的 argv/env 形状，stdin 写一帧 user 消息，观察 stdout 事件。
#
# 用法:
#   spike.sh <case> [--mock-mode text|tool|auto] [--tools none|default]
#            [--permission-mode bypassPermissions|default]
#            [--model claude-opus-4-5] [--telemetry off|minimal|default]
#            [--proxy-port N --ca-bundle PATH] [--timeout 90]
#
# 环境变量:
#   SLOT_CLAUDE_CLI  claude 可执行文件（默认 /usr/local/bin/claude）
#   SLOT_SPIKE_OUT   输出目录（默认 ./spike-out）
#   SLOT_SPIKE_PORT  mock 端口（默认 18905）
#
# 输出: <out>/<case>.{stdout.ndjson,stderr.txt,summary.json,mock.jsonl,raw/}
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
CASE="${1:?usage: spike.sh <case> [flags]}"; shift
OUT="${SLOT_SPIKE_OUT:-$HERE/spike-out}"
PORT="${SLOT_SPIKE_PORT:-18905}"
CLI="${SLOT_CLAUDE_CLI:-/usr/local/bin/claude}"
exec python3 "$HERE/spike_drive.py" --cli "$CLI" --case "$CASE" \
  --mock "$HERE/spike_mock.py" --out-dir "$OUT" --port "$PORT" "$@"
