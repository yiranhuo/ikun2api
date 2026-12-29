//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/cragkernel"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/stretchr/testify/require"
)

// cragFakeCli 模拟逐轮原生 claude 进程：
//   - 新会话（--session-id）：写 prompt_snapshot + assistant tool_use 行到 transcript，
//     吐 tool_use 流事件，并发出 SDK MCP tools/call control_request（挂起交还调用方）。
//   - 续接会话（--resume）：从 transcript 读取内核合成的 tool_result 行，吐对应文本。
//   - 把 PID 追加到 $CRAG_TEST_PIDFILE，把读到的 transcript 复制到 $CRAG_TEST_PIDFILE.dump。
const cragFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
if [ -n "$CRAG_TEST_PIDFILE" ]; then echo $$ >> "$CRAG_TEST_PIDFILE"; printf '%s' "${TZ:-}" > "$CRAG_TEST_PIDFILE.tz"; fi
sid=""
resume=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session-id" ]; then sid="$a"; fi
  if [ "$prev" = "--resume" ]; then sid="$a"; resume="$a"; fi
  prev="$a"
done
if [ -n "$CRAG_TEST_PIDFILE" ]; then
  if [ -f "${CLAUDE_CONFIG_DIR:-}/.claude.json" ]; then
    uid=$(sed -n 's/.*"userID":"\([^"]*\)".*/\1/p' "$CLAUDE_CONFIG_DIR/.claude.json" | head -1)
    echo "$sid $uid ${CLAUDE_CONFIG_DIR:-}" >> "$CRAG_TEST_PIDFILE.identity"
  else
    echo "$sid MISSING ${CLAUDE_CONFIG_DIR:-}" >> "$CRAG_TEST_PIDFILE.identity"
  fi
fi
enc=$(printf '%s' "$PWD" | sed 's/[^A-Za-z0-9]/-/g')
tpath="${CLAUDE_CONFIG_DIR:-$PWD/../claude-config}/projects/$enc/$sid.jsonl"
echo '{"type":"system","subtype":"init","session_id":"'"$sid"'"}'
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      if [ -n "$CRAG_TEST_PIDFILE" ]; then printf '%s\n' "$line" >> "$CRAG_TEST_PIDFILE.init"; fi
      rid=$(printf '%s' "$line" | sed 's/.*"request_id":"\([^"]*\)".*/\1/')
      echo '{"type":"control_response","response":{"subtype":"success","request_id":"'"$rid"'","response":{}}}'
      ;;
    *'"type":"user"'*)
      if [ -n "$CRAG_TEST_PIDFILE" ]; then printf '%s\n' "$line" >> "$CRAG_TEST_PIDFILE.user"; fi
      if [ -n "$resume" ]; then
        if [ -n "$CRAG_TEST_PIDFILE" ]; then cp "$tpath" "$CRAG_TEST_PIDFILE.dump" 2>/dev/null; fi
        if grep -q '"type":"tool_result"' "$tpath" 2>/dev/null; then txt="result:42"; else txt="resumed"; fi
        echo '{"type":"stream_event","session_id":"'"$sid"'","event":{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"'"$txt"'"}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
        echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}}'
        echo '{"type":"stream_event","event":{"type":"message_stop"}}'
        echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$sid"'","result":"'"$txt"'","usage":{"input_tokens":11,"output_tokens":3}}'
        printf '{"type":"assistant","uuid":"asst-2","message":{"role":"assistant","content":[{"type":"text","text":"%s"}],"model":"claude-opus-4-5","stop_reason":"end_turn"}}\n' "$txt" >> "$tpath"
      else
        mkdir -p "$(dirname "$tpath")"
        printf '%s\n' '{"type":"attachment","uuid":"att-1","attachment":{"type":"prompt_snapshot","systemPrompt":["BOGUS_SNAPSHOT"],"reminderFold":false}}' > "$tpath"
        printf '%s\n' '{"type":"assistant","uuid":"asst-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_crag0001","name":"t1","input":{"x":1}}],"model":"claude-opus-4-5","stop_reason":"tool_use"}}' >> "$tpath"
        echo '{"type":"stream_event","session_id":"'"$sid"'","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_crag0001","name":"t1","input":{}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
        echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}}'
        echo '{"type":"stream_event","event":{"type":"message_stop"}}'
        echo '{"type":"assistant","session_id":"'"$sid"'","message":{"role":"assistant","model":"claude-opus-4-5","content":[{"type":"tool_use","id":"toolu_crag0001","name":"t1","input":{"x":1}}],"stop_reason":"tool_use","usage":{"input_tokens":11,"output_tokens":5}}}'
        echo '{"type":"control_request","request_id":"srv-1","request":{"subtype":"mcp_message","server_name":"client","message":{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"t1","arguments":{"x":1},"_meta":{"claudecode/toolUseId":"toolu_crag0001","progressToken":2}}}}}'
      fi
      ;;
  esac
done
`

const cragForwardSettingsOn = `{"enabled":true,"version":"2.1.353","process":{"required_version":"2.1.353","cli_path":"CLI_PATH","max_procs":1,"start_timeout_seconds":5},"capacity":{"max_slots":2,"max_slots_per_account":1,"queue_timeout_seconds":30},"telemetry":{"profile":"off","egress_block":false},"egress":{"require_bound_proxy":false},"http_fallback":{"enabled":false},"crag":{"enabled":true,"persona_preset":"official_full","continuation_ttl_seconds":60}}`

func newCragForwardTestService(t *testing.T) (*GatewayService, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(cragFakeCli), 0o755))
	rawSettings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	svc, _ := newSlotForwardTestService(t, rawSettings)
	svc.slotKernel.SetExtraEnv(map[string]string{"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt")})
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	return svc, dir
}

func cragForwardParsed(t *testing.T, body string) *ParsedRequest {
	t.Helper()
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	return parsed
}

const cragBodyTurn1 = `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS","tools":[{"name":"t1","description":"probe tool","input_schema":{"type":"object","properties":{"x":{"type":"number"}}}}],"messages":[{"role":"user","content":"run t1"}]}`

const cragBodyTurn2 = `{"model":"claude-opus-4-5","max_tokens":1024,"stream":true,"system":"CALLER_SYS","tools":[{"name":"t1","description":"probe tool","input_schema":{"type":"object","properties":{"x":{"type":"number"}}}}],"messages":[{"role":"user","content":"run t1"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_crag0001","name":"t1","input":{"x":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_crag0001","content":"42","is_error":false}]}]}`

func TestForwardViaCrag_PerTurnHandoffAndContinuation(t *testing.T) {
	svc, dir := newCragForwardTestService(t)
	ctx := context.Background()

	// ---- Turn 1: fresh process emits tool_use and hands off to caller ----
	rec1 := httptest.NewRecorder()
	c1 := slotForwardTestContext(rec1, ctx)
	res1, err1 := svc.Forward(ctx, c1, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn1))
	require.NoError(t, err1)
	require.NotNil(t, res1)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	var msg map[string]any
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &msg), rec1.Body.String())
	require.Equal(t, "tool_use", msg["stop_reason"], rec1.Body.String())
	content, _ := msg["content"].([]any)
	require.Len(t, content, 1)
	block, _ := content[0].(map[string]any)
	require.Equal(t, "tool_use", block["type"])
	require.Equal(t, "toolu_crag0001", block["id"])
	// The old M1 slot map must not be involved: crag runs its own turn dirs.
	require.Nil(t, svc.slotKernel.GetSlot(501))

	// ---- Turn 2: NEW process resumes with caller tool_result, no tool call replay ----
	rec2 := httptest.NewRecorder()
	c2 := slotForwardTestContext(rec2, ctx)
	res2, err2 := svc.Forward(ctx, c2, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn2))
	require.NoError(t, err2)
	require.NotNil(t, res2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	out := rec2.Body.String()
	require.Contains(t, out, "event: content_block_delta")
	require.Contains(t, out, `"text":"result:42"`)
	require.Contains(t, out, "event: message_stop")
	require.Equal(t, 11, res2.Usage.InputTokens)
	require.Equal(t, 3, res2.Usage.OutputTokens)

	// Two distinct native processes (per-turn, not hot reuse).
	rawPids, perr := os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	pids := strings.Fields(string(rawPids))
	require.Len(t, pids, 2, "expected two native processes, got %v", pids)
	require.NotEqual(t, pids[0], pids[1], "crag must start a fresh process per turn")

	// The seeded transcript handed to turn 2 must carry the caller's tool_result and
	// the prompt_spec-synthesized system prompt (not the fake's BOGUS snapshot).
	dump, derr := os.ReadFile(filepath.Join(dir, "pids.txt.dump"))
	require.NoError(t, derr)
	dumped := string(dump)
	require.Contains(t, dumped, "toolu_crag0001")
	require.Contains(t, dumped, `"content":"42"`)
	require.NotContains(t, dumped, "interrupted")
	require.NotContains(t, dumped, "BOGUS_SNAPSHOT")
	require.Contains(t, dumped, "CALLER_SYS")
	require.Contains(t, dumped, "Claude Code")

	// ---- Turn 3: replaying the consumed tool_result → 409, state intact ----
	rec3 := httptest.NewRecorder()
	c3 := slotForwardTestContext(rec3, ctx)
	_, err3 := svc.Forward(ctx, c3, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn2))
	require.Error(t, err3)
	require.Equal(t, http.StatusConflict, rec3.Code, rec3.Body.String())
	require.Contains(t, rec3.Body.String(), "tool_result_replayed")

	// Still only two native processes: a replayed continuation never spawns one.
	rawPids, perr = os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 2)
}

func TestForwardViaCrag_UnknownToolResultIsMissingHandoff(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_nope","content":"x"}]}]}`
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	_, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.Error(t, err)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "native_handoff_missing")
}

func TestForwardViaCrag_UnsupportedParamFallsBackToHTTP(t *testing.T) {
	// With crag enabled but a body carrying a parameter the native kernel cannot
	// honour (an unknown top-level key), the slot path must yield (handled=false)
	// so HTTP forwarding takes over. Sampling params (temperature/top_p/top_k/
	// tool_choice/stop_sequences/service_tier) are no longer rejected here: they
	// ride along via CLAUDE_CODE_EXTRA_BODY.
	svc, _ := newCragForwardTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"mcp_servers":[],"stream":false,"messages":[{"role":"user","content":"hi"}]}`
	parsed := cragForwardParsed(t, body)
	settings := svc.slotKernelSettings(context.Background())
	require.NotNil(t, settings)
	// CheckParams via the private branch: call tryCragForward directly.
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	turn, terr := slotkernel.ParseSlotTurn(parsed.Body.Bytes())
	require.NoError(t, terr)
	handled, _, _ := svc.tryCragForward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed, settings, turn, parsed.Body.Bytes())
	require.False(t, handled, "unsupported params must fall back to HTTP explicitly")
	require.Empty(t, rec.Body.String())
	require.Nil(t, svc.cragKernel, "fallback must not create a kernel")
}

func TestForwardViaCrag_AlteredHistoryIsRejectedBeforeSpawn(t *testing.T) {
	svc, dir := newCragForwardTestService(t)
	ctx := context.Background()

	rec1 := httptest.NewRecorder()
	c1 := slotForwardTestContext(rec1, ctx)
	_, err1 := svc.Forward(ctx, c1, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn1))
	require.NoError(t, err1)
	require.Equal(t, http.StatusOK, rec1.Code)

	// Turn 2 reused the tool_use id but altered the arguments in the echoed
	// assistant history: the ledger binding (tool id + name + arguments) fails.
	altered := strings.Replace(cragBodyTurn2, `"input":{"x":1}`, `"input":{"x":999}`, 1)
	rec2 := httptest.NewRecorder()
	c2 := slotForwardTestContext(rec2, ctx)
	_, err2 := svc.Forward(ctx, c2, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, altered))
	require.Error(t, err2)
	require.Equal(t, http.StatusBadGateway, rec2.Code, rec2.Body.String())
	require.Contains(t, rec2.Body.String(), "native_handoff_conflict")

	// A rejected continuation must not spawn a native process.
	rawPids, perr := os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 1, "altered history must not start a new native turn")

	// The handoff is still intact: the genuine tool_result succeeds afterwards.
	rec3 := httptest.NewRecorder()
	c3 := slotForwardTestContext(rec3, ctx)
	_, err3 := svc.Forward(ctx, c3, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn2))
	require.NoError(t, err3)
	require.Equal(t, http.StatusOK, rec3.Code, rec3.Body.String())
	require.Contains(t, rec3.Body.String(), "result:42")
}

func TestForwardViaCrag_RealClientHarnessFieldsAccepted(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":128000,"stream":false,"system":"CALLER_SYS","tools":[{"name":"t1","description":"probe tool","input_schema":{"type":"object","properties":{"x":{"type":"number"}}}}],"thinking":{"type":"adaptive","display":"omitted"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"output_config":{"effort":"high"},"diagnostics":{"previous_message_id":null},"metadata":{"user_id":"{\"device_id\":\"d1\",\"account_uuid\":\"\",\"session_id\":\"s-real-1\"}"},"messages":[{"role":"user","content":"run t1"}]}`
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	_, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"stop_reason":"tool_use"`)
}

func TestForwardViaCrag_NonTextToolResultFallsBackToHTTP(t *testing.T) {
	// An image block inside a tool_result cannot ride the SDK MCP bridge without
	// losing data; crag must decline explicitly (handled=false → HTTP upstream).
	svc, _ := newCragForwardTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"SYS","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"tool_result","tool_use_id":"toolu_x","content":[{"type":"text","text":"caption"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}]}`
	parsed := cragForwardParsed(t, body)
	settings := svc.slotKernelSettings(context.Background())
	require.NotNil(t, settings)
	turn, terr := slotkernel.ParseSlotTurn(parsed.Body.Bytes())
	require.NoError(t, terr)
	require.True(t, turn.ToolResultNonText)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	handled, _, _ := svc.tryCragForward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed, settings, turn, parsed.Body.Bytes())
	require.False(t, handled, "non-text tool_result must fall through to HTTP, not be flattened")
	require.Empty(t, rec.Body.String())
	require.Nil(t, svc.cragKernel, "fallback must not create a kernel")
}

func TestForwardViaCrag_NonTextSystemFallsBackToHTTP(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}],"messages":[{"role":"user","content":"hi"}]}`
	parsed := cragForwardParsed(t, body)
	settings := svc.slotKernelSettings(context.Background())
	require.NotNil(t, settings)
	turn, terr := slotkernel.ParseSlotTurn(parsed.Body.Bytes())
	require.NoError(t, terr)
	require.True(t, turn.SystemNonText)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	handled, _, _ := svc.tryCragForward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed, settings, turn, parsed.Body.Bytes())
	require.False(t, handled)
	require.Nil(t, svc.cragKernel)
}

func TestCragSessionKey_StableDerivedFallback(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	acct := newAnthropicOAuthAccountForPartialUsageTest()
	// No metadata.user_id → stable "gh:" key derived from account + context + first prompt.
	k1 := cragSessionKey(svc, cragForwardParsed(t, cragBodyTurn1), acct, []byte(cragBodyTurn1))
	k2 := cragSessionKey(svc, cragForwardParsed(t, cragBodyTurn2), acct, []byte(cragBodyTurn2))
	require.True(t, strings.HasPrefix(k1, "gh:"), k1)
	require.Equal(t, k1, k2, "continuation turn must derive the same session key as the opening turn")

	// A different first prompt (or account) yields a different key.
	kOther := cragSessionKey(svc, cragForwardParsed(t, strings.Replace(cragBodyTurn1, "run t1", "something else", 1)), acct, []byte(strings.Replace(cragBodyTurn1, "run t1", "something else", 1)))
	require.NotEqual(t, k1, kOther)
	acct2 := newAnthropicOAuthAccountForPartialUsageTest()
	acct2.ID = 777
	kAcct2 := cragSessionKey(svc, cragForwardParsed(t, cragBodyTurn1), acct2, []byte(cragBodyTurn1))
	require.NotEqual(t, k1, kAcct2)

	// metadata.user_id.session_id wins verbatim when present.
	withMeta := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"metadata":{"user_id":"{\"device_id\":\"d1\",\"account_uuid\":\"\",\"session_id\":\"s-real-1\"}"},"messages":[{"role":"user","content":"run t1"}]}`
	km := cragSessionKey(svc, cragForwardParsed(t, withMeta), acct, []byte(withMeta))
	require.Equal(t, "s-real-1", km)
}

func TestForwardViaCrag_ContinuationWithoutMetadataUsesDerivedKey(t *testing.T) {
	// Regression for the key derivation: the two-turn flow without metadata must
	// still let turn 2 find turn 1's transcript snapshot.
	svc, dir := newCragForwardTestService(t)
	ctx := context.Background()
	rec1 := httptest.NewRecorder()
	_, err1 := svc.Forward(ctx, slotForwardTestContext(rec1, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn1))
	require.NoError(t, err1)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	rec2 := httptest.NewRecorder()
	_, err2 := svc.Forward(ctx, slotForwardTestContext(rec2, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn2))
	require.NoError(t, err2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	require.Contains(t, rec2.Body.String(), "result:42")
	rawPids, perr := os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 2)
}

func TestCragPromptSpec_SettingsOverrides(t *testing.T) {
	// Default settings → official_full spec, preserve policy.
	def := cragPromptSpec(nil, cragkernel.PresetOfficialFull)
	require.Equal(t, cragkernel.PresetOfficialFull, def.Mode)
	require.Equal(t, "preserve", def.CallerSystem.Policy)
	require.Empty(t, def.CustomBlocks)

	// Operator custom blocks + replace policy flow into the request spec.
	settings := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
		Enabled:            true,
		PersonaPreset:      "custom",
		CustomBlocks:       []slotkernel.SlotCragPromptBlock{{Type: "text", Text: "BE TERSE"}},
		CallerSystemPolicy: "replace",
	}}
	spec := cragPromptSpec(settings, cragkernel.PresetCustom)
	blocks := spec.Synthesize([]string{"x-anthropic-billing-header: foo", "CALLER_SYS"}, cragkernel.EnvContext{Cwd: "/tmp/home"})
	require.Equal(t, []string{"BE TERSE"}, blocks)
	require.NoError(t, cragkernel.CheckPromptSpec(spec))
}

// cragGateFakeCli 在收到 user 帧后停在 $CRAG_TEST_GATE 上，供容量测试占住唯一的
// native-turn 槽位；闸门打开后按普通文本回合收尾。PID 写入 $CRAG_TEST_PIDFILE。
const cragGateFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
if [ -n "$CRAG_TEST_PIDFILE" ]; then echo $$ >> "$CRAG_TEST_PIDFILE"; fi
sid=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session-id" ]; then sid="$a"; fi
  prev="$a"
done
echo '{"type":"system","subtype":"init","session_id":"'"$sid"'"}'
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      rid=$(printf '%s' "$line" | sed 's/.*"request_id":"\([^"]*\)".*/\1/')
      echo '{"type":"control_response","response":{"subtype":"success","request_id":"'"$rid"'","response":{}}}'
      ;;
    *'"type":"user"'*)
      while [ -n "$CRAG_TEST_GATE" ] && [ ! -f "$CRAG_TEST_GATE" ]; do sleep 0.05; done
      echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
      echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}}'
      echo '{"type":"stream_event","event":{"type":"message_stop"}}'
      echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$sid"'","result":"ok","usage":{"input_tokens":11,"output_tokens":3}}'
      ;;
  esac
done
`

const cragGateSettingsTemplate = `{"enabled":true,"version":"2.1.353","process":{"required_version":"2.1.353","cli_path":"CLI_PATH","max_procs":1,"start_timeout_seconds":5},"capacity":{"max_slots":1,"max_slots_per_account":1,"queue_timeout_seconds":5},"telemetry":{"profile":"off","egress_block":false},"egress":{"require_bound_proxy":false},"http_fallback":{"enabled":HTTP_FALLBACK_ENABLED,"on":["no_capacity","slot_busy_timeout"]},"crag":{"enabled":true,"persona_preset":"official_full","continuation_ttl_seconds":60}}`

func TestForwardViaCrag_CapacityFullFallsBackToHTTPWhenConfigured(t *testing.T) {
	// 容量耗尽（per-account native-turn 槽位已满）是 crag 唯一允许回退 HTTP 的失败：
	// 只有 http_fallback.enabled 且 on 含 no_capacity 时才 handled=false（不写字节）；
	// 否则保持 503 slot_busy。
	body := func(session string) string {
		return `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS","metadata":{"user_id":"{\"device_id\":\"d-gate\",\"account_uuid\":\"\",\"session_id\":\"` + session + `\"}"},"messages":[{"role":"user","content":"hi"}]}`
	}
	for _, tc := range []struct {
		name        string
		fallback    bool
		wantHandled bool
		wantStatus  int
	}{
		{name: "fallback enabled", fallback: true, wantHandled: false, wantStatus: 0},
		{name: "fallback disabled", fallback: false, wantHandled: true, wantStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cli := filepath.Join(dir, "claude-gate")
			require.NoError(t, os.WriteFile(cli, []byte(cragGateFakeCli), 0o755))
			settings := strings.ReplaceAll(cragGateSettingsTemplate, "CLI_PATH", cli)
			settings = strings.ReplaceAll(settings, "HTTP_FALLBACK_ENABLED", map[bool]string{true: "true", false: "false"}[tc.fallback])
			svc, _ := newSlotForwardTestService(t, settings)
			gate := filepath.Join(dir, "gate")
			pids := filepath.Join(dir, "pids.txt")
			svc.slotKernel.SetExtraEnv(map[string]string{"CRAG_TEST_GATE": gate, "CRAG_TEST_PIDFILE": pids})
			t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
			ctx := context.Background()
			account := newAnthropicOAuthAccountForPartialUsageTest()

			// Turn 1 occupies the account's only native-turn slot and blocks on the gate.
			done := make(chan struct{})
			rec1 := httptest.NewRecorder()
			go func() {
				defer close(done)
				_, _, _ = svc.trySlotForward(ctx, slotForwardTestContext(rec1, ctx), account, cragForwardParsed(t, body("s-gate-1")))
			}()
			deadline := time.Now().Add(10 * time.Second)
			for {
				if raw, rerr := os.ReadFile(pids); rerr == nil && len(strings.Fields(string(raw))) == 1 {
					break
				}
				require.True(t, time.Now().Before(deadline), "turn 1 process did not start")
				time.Sleep(20 * time.Millisecond)
			}

			// Turn 2 (different session, same account) hits the per-account capacity cap.
			rec2 := httptest.NewRecorder()
			c2 := slotForwardTestContext(rec2, ctx)
			handled, _, _ := svc.trySlotForward(ctx, c2, account, cragForwardParsed(t, body("s-gate-2")))
			require.Equal(t, tc.wantHandled, handled)
			if tc.fallback {
				require.Empty(t, rec2.Body.String(), "fallback must not have written a response")
			} else {
				require.Equal(t, tc.wantStatus, rec2.Code, rec2.Body.String())
				require.Contains(t, rec2.Body.String(), "slot_busy")
			}
			// Either way no second native process may have been spawned.
			raw, perr := os.ReadFile(pids)
			require.NoError(t, perr)
			require.Len(t, strings.Fields(string(raw)), 1, "capacity rejection must not spawn a native process")

			// Open the gate; turn 1 completes normally and releases the slot.
			require.NoError(t, os.WriteFile(gate, []byte("go"), 0o600))
			<-done
			require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
			require.Contains(t, rec1.Body.String(), "ok")
		})
	}
}

// cragMultiToolFakeCli 复刻真 claude 2.1.353 的多工具批次行为：
//   - 新会话：一次回复里连吐 N 个 tool_use 块（每个一条 stream_event，最后 message_delta
//     stop_reason=tool_use），transcript 里每个 tool_use 各自一行 assistant；
//     客户端侧 tools/call 只发第一个（顺序派发：等第一个结果才发第二个）——内核必须仅凭
//     tool_use 块完成交接，不能等齐所有 tools/call。
//   - 续接：从 transcript 读取 tool_result 块，吐包含数量与 id/is_error 的文本。
const cragMultiToolFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
if [ -n "$CRAG_TEST_PIDFILE" ]; then echo $$ >> "$CRAG_TEST_PIDFILE"; fi
sid=""
resume=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session-id" ]; then sid="$a"; fi
  if [ "$prev" = "--resume" ]; then sid="$a"; resume="$a"; fi
  prev="$a"
done
enc=$(printf '%s' "$PWD" | sed 's/[^A-Za-z0-9]/-/g')
tpath="${CLAUDE_CONFIG_DIR:-$PWD/../claude-config}/projects/$enc/$sid.jsonl"
echo '{"type":"system","subtype":"init","session_id":"'"$sid"'"}'
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      rid=$(printf '%s' "$line" | sed 's/.*"request_id":"\([^"]*\)".*/\1/')
      echo '{"type":"control_response","response":{"subtype":"success","request_id":"'"$rid"'","response":{}}}'
      ;;
    *'"type":"user"'*)
      if [ -n "$resume" ]; then
        if [ -n "$CRAG_TEST_PIDFILE" ]; then cp "$tpath" "$CRAG_TEST_PIDFILE.dump" 2>/dev/null; fi
        n=$(grep -o '"type":"tool_result"' "$tpath" 2>/dev/null | wc -l | tr -d ' ')
        err=$(grep -o '"is_error":true' "$tpath" 2>/dev/null | wc -l | tr -d ' ')
        txt="multi:tool_results=${n}:errors=${err}"
        echo '{"type":"stream_event","session_id":"'"$sid"'","event":{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"'"$txt"'"}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
        echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}}'
        echo '{"type":"stream_event","event":{"type":"message_stop"}}'
        echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$sid"'","result":"'"$txt"'","usage":{"input_tokens":11,"output_tokens":3}}'
      else
        mkdir -p "$(dirname "$tpath")"
        printf '%s\n' '{"type":"attachment","uuid":"att-1","attachment":{"type":"prompt_snapshot","systemPrompt":["BOGUS_SNAPSHOT"],"reminderFold":false}}' > "$tpath"
        printf '%s\n' '{"type":"assistant","uuid":"asst-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_cragm001","name":"t1","input":{"x":1}}],"model":"claude-opus-4-5","stop_reason":"tool_use"}}' >> "$tpath"
        printf '%s\n' '{"type":"assistant","uuid":"asst-1b","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_cragm002","name":"t2","input":{"y":2}}],"model":"claude-opus-4-5","stop_reason":"tool_use"}}' >> "$tpath"
        echo '{"type":"stream_event","session_id":"'"$sid"'","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_cragm001","name":"t1","input":{}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_cragm002","name":"t2","input":{}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"y\":2}"}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_stop","index":1}}'
        echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}}'
        echo '{"type":"stream_event","event":{"type":"message_stop"}}'
        echo '{"type":"assistant","session_id":"'"$sid"'","message":{"role":"assistant","model":"claude-opus-4-5","content":[{"type":"tool_use","id":"toolu_cragm001","name":"t1","input":{"x":1}},{"type":"tool_use","id":"toolu_cragm002","name":"t2","input":{"y":2}}],"stop_reason":"tool_use","usage":{"input_tokens":11,"output_tokens":5}}}'
        echo '{"type":"control_request","request_id":"srv-1","request":{"subtype":"mcp_message","server_name":"client","message":{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"t1","arguments":{"x":1},"_meta":{"claudecode/toolUseId":"toolu_cragm001","progressToken":2}}}}}'
      fi
      ;;
  esac
done
`

const cragMultiTools = `[{"name":"t1","description":"probe tool 1","input_schema":{"type":"object","properties":{"x":{"type":"number"}}}},{"name":"t2","description":"probe tool 2","input_schema":{"type":"object","properties":{"y":{"type":"number"}}}}]`

func cragMultiBody(toolResults string, stream bool) string {
	s := "false"
	if stream {
		s = "true"
	}
	hist := ""
	if toolResults != "" {
		hist = `,{"role":"assistant","content":[{"type":"tool_use","id":"toolu_cragm001","name":"t1","input":{"x":1}},{"type":"tool_use","id":"toolu_cragm002","name":"t2","input":{"y":2}}]},{"role":"user","content":[` + toolResults + `]}`
	}
	return `{"model":"claude-opus-4-5","max_tokens":1024,"stream":` + s + `,"system":"CALLER_SYS","tools":` + cragMultiTools + `,"messages":[{"role":"user","content":"run t1 and t2"}` + hist + `]}`
}

func TestForwardViaCrag_MultiToolBatchHandoff(t *testing.T) {
	// 真 claude 2.1.353 对多工具批次只顺序发第一个 tools/call：交接必须在拿到全部
	// tool_use 块后立刻成立（不再等 len(pending)>=len(uses)），且账本绑定整批 id。
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-multi")
	require.NoError(t, os.WriteFile(cli, []byte(cragMultiToolFakeCli), 0o755))
	settings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	svc, _ := newSlotForwardTestService(t, settings)
	svc.slotKernel.SetExtraEnv(map[string]string{"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt")})
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	ctx := context.Background()
	account := newAnthropicOAuthAccountForPartialUsageTest()

	// ---- Turn 1: both tool_use blocks returned, only ONE tools/call issued ----
	rec1 := httptest.NewRecorder()
	_, err1 := svc.Forward(ctx, slotForwardTestContext(rec1, ctx), account, cragForwardParsed(t, cragMultiBody("", false)))
	require.NoError(t, err1)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	var msg map[string]any
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &msg), rec1.Body.String())
	require.Equal(t, "tool_use", msg["stop_reason"], rec1.Body.String())
	content, _ := msg["content"].([]any)
	require.Len(t, content, 2, rec1.Body.String())
	require.Equal(t, "toolu_cragm001", content[0].(map[string]any)["id"])
	require.Equal(t, "toolu_cragm002", content[1].(map[string]any)["id"])
	rawPids, perr := os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 1)

	// ---- Incomplete batch (only the first result): 502, no new native process ----
	recInc := httptest.NewRecorder()
	_, errInc := svc.Forward(ctx, slotForwardTestContext(recInc, ctx), account, cragForwardParsed(t, cragMultiBody(`{"type":"tool_result","tool_use_id":"toolu_cragm001","content":"11","is_error":false}`, true)))
	require.Error(t, errInc)
	require.Equal(t, http.StatusBadGateway, recInc.Code, recInc.Body.String())
	require.Contains(t, recInc.Body.String(), "native_handoff_incomplete")
	require.Contains(t, recInc.Body.String(), "toolu_cragm002")
	rawPids, perr = os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 1, "incomplete batch must not spawn")

	// ---- Complete batch (second result is_error=true): 200, new process resumes ----
	both := `{"type":"tool_result","tool_use_id":"toolu_cragm001","content":"11","is_error":false},{"type":"tool_result","tool_use_id":"toolu_cragm002","content":"boom","is_error":true}`
	rec2 := httptest.NewRecorder()
	_, err2 := svc.Forward(ctx, slotForwardTestContext(rec2, ctx), account, cragForwardParsed(t, cragMultiBody(both, true)))
	require.NoError(t, err2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	require.Contains(t, rec2.Body.String(), `"text":"multi:tool_results=2:errors=1"`, rec2.Body.String())
	rawPids, perr = os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	pids := strings.Fields(string(rawPids))
	require.Len(t, pids, 2)
	require.NotEqual(t, pids[0], pids[1])
	dump, derr := os.ReadFile(filepath.Join(dir, "pids.txt.dump"))
	require.NoError(t, derr)
	dumped := string(dump)
	require.Contains(t, dumped, `"tool_use_id":"toolu_cragm001"`)
	require.Contains(t, dumped, `"tool_use_id":"toolu_cragm002"`)
	require.Contains(t, dumped, `"content":"boom"`)
	require.Contains(t, dumped, `"is_error":true`)
	require.NotContains(t, dumped, "interrupted")
	require.NotContains(t, dumped, "BOGUS_SNAPSHOT")

	// ---- Replay of the consumed batch: 409, still two processes ----
	rec3 := httptest.NewRecorder()
	_, err3 := svc.Forward(ctx, slotForwardTestContext(rec3, ctx), account, cragForwardParsed(t, cragMultiBody(both, true)))
	require.Error(t, err3)
	require.Equal(t, http.StatusConflict, rec3.Code, rec3.Body.String())
	require.Contains(t, rec3.Body.String(), "tool_result_replayed")
	rawPids, perr = os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 2)
}

// A production gateway rotates upstream accounts (sticky miss, failover, load
// rebalance). A continuation turn must follow the caller's API key, not the
// account that happened to serve the opening turn: same key on another account
// succeeds, another key is refused, and snapshots travel with the key.
func TestForwardViaCrag_ContinuationFollowsAPIKeyAcrossAccounts(t *testing.T) {
	svc, dir := newCragForwardTestService(t)
	ctx := context.Background()
	acctA := newAnthropicOAuthAccountForPartialUsageTest() // ID 501
	acctB := newAnthropicOAuthAccountForPartialUsageTest()
	acctB.ID = 777

	parsedWithKey := func(body string, keyID int64) *ParsedRequest {
		p := cragForwardParsed(t, body)
		p.SessionContext = &SessionContext{ClientIP: "10.0.0.7", UserAgent: "claude-cli/2.1.353", APIKeyID: keyID}
		return p
	}

	// Tenant derivation: authenticated caller → key:<id>; no key context →
	// account-scoped acct:<id>.
	require.Equal(t, "key:42", cragTenant(parsedWithKey(cragBodyTurn1, 42), acctA))
	require.Equal(t, "acct:501", cragTenant(cragForwardParsed(t, cragBodyTurn1), acctA))

	// Turn 1 on account 501 under key 42.
	rec1 := httptest.NewRecorder()
	_, err1 := svc.Forward(ctx, slotForwardTestContext(rec1, ctx), acctA, parsedWithKey(cragBodyTurn1, 42))
	require.NoError(t, err1)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	require.Contains(t, rec1.Body.String(), `"toolu_crag0001"`)

	// A different key presenting the same tool_result is a different tenant.
	recOther := httptest.NewRecorder()
	_, errOther := svc.Forward(ctx, slotForwardTestContext(recOther, ctx), acctA, parsedWithKey(cragBodyTurn2, 43))
	require.Error(t, errOther)
	require.Equal(t, http.StatusBadGateway, recOther.Code, recOther.Body.String())
	require.Contains(t, recOther.Body.String(), "native_handoff_conflict")
	rawPids, perr := os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 1, "refused tenant must not spawn")

	// Same key 42, but the continuation is served by account 777.
	rec2 := httptest.NewRecorder()
	_, err2 := svc.Forward(ctx, slotForwardTestContext(rec2, ctx), acctB, parsedWithKey(cragBodyTurn2, 42))
	require.NoError(t, err2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	require.Contains(t, rec2.Body.String(), `"text":"result:42"`)
	rawPids, perr = os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	pids := strings.Fields(string(rawPids))
	require.Len(t, pids, 2)
	require.NotEqual(t, pids[0], pids[1], "per-turn processes must be distinct")
	// The continuation was served by account 777: both handoffs live under the
	// key:<apiKeyID> tenant, and account 777's slot dir was exercised.
	tenants := svc.cragKernel.Ledger().TenantCounts()
	require.Equal(t, map[string]int{"key:42": 1}, tenants)

	// Replay from the other account is still refused as a replay.
	rec3 := httptest.NewRecorder()
	_, err3 := svc.Forward(ctx, slotForwardTestContext(rec3, ctx), acctA, parsedWithKey(cragBodyTurn2, 42))
	require.Error(t, err3)
	require.Equal(t, http.StatusConflict, rec3.Code, rec3.Body.String())
	require.Contains(t, rec3.Body.String(), "tool_result_replayed")
}

// cragNativeModeFakeCli exercises native_tools_mode: it records argv and either
// emits a plain text result (preserve_native / caller) or a merged batch with a
// builtin Bash tool_use (resolved in-transcript) plus one caller tool_use (handed off).
const cragNativeModeFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
if [ -n "$CRAG_TEST_PIDFILE" ]; then echo $$ >> "$CRAG_TEST_PIDFILE"; fi
tools_empty=no
prev=""
for a in "$@"; do
  if [ "$prev" = "--tools" ] && [ -z "$a" ]; then tools_empty=yes; fi
  prev="$a"
done
if [ -n "$CRAG_TEST_ARGS" ]; then printf '%s\n' "$@" > "$CRAG_TEST_ARGS"; fi
sid=""
resume=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session-id" ]; then sid="$a"; fi
  if [ "$prev" = "--resume" ]; then sid="$a"; resume="$a"; fi
  prev="$a"
done
enc=$(printf '%s' "$PWD" | sed 's/[^A-Za-z0-9]/-/g')
tpath="${CLAUDE_CONFIG_DIR:-$PWD/../claude-config}/projects/$enc/$sid.jsonl"
echo '{"type":"system","subtype":"init","session_id":"'"$sid"'"}'
emit_text() {
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"'"$1"'"}}}'
  echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"}}}'
  echo '{"type":"stream_event","event":{"type":"message_stop"}}'
  echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$sid"'","result":"'"$1"'","usage":{"input_tokens":3,"output_tokens":2}}'
}
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      rid=$(printf '%s' "$line" | sed 's/.*"request_id":"\([^"]*\)".*/\1/')
      echo '{"type":"control_response","response":{"subtype":"success","request_id":"'"$rid"'","response":{}}}'
      ;;
    *'"type":"user"'*)
      if [ -n "$resume" ]; then
        if [ -n "$CRAG_TEST_MERGE" ] && grep -q '"tool_use_id":"toolu_merge_caller"' "$tpath" 2>/dev/null; then txt="merged-continue"; else txt="resumed-plain"; fi
        emit_text "$txt"
      elif [ -n "$CRAG_TEST_MERGE" ]; then
        mkdir -p "$(dirname "$tpath")"
        printf '%s\n' '{"type":"assistant","uuid":"a1","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_merge_builtin","name":"Bash","input":{"command":"echo hi"}}],"model":"claude-opus-4-5","stop_reason":"tool_use"}}' > "$tpath"
        printf '%s\n' '{"type":"assistant","uuid":"a2","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_merge_caller","name":"t1","input":{"x":1}}],"model":"claude-opus-4-5","stop_reason":"tool_use"}}' >> "$tpath"
        printf '%s\n' '{"type":"user","uuid":"u1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_merge_builtin","content":"hi","is_error":false}]}}' >> "$tpath"
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_merge_builtin","name":"Bash","input":{}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_merge_caller","name":"t1","input":{}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}}'
        echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use"}}}'
        echo '{"type":"stream_event","event":{"type":"message_stop"}}'
        echo '{"type":"assistant","session_id":"'"$sid"'","message":{"role":"assistant","model":"claude-opus-4-5","content":[{"type":"tool_use","id":"toolu_merge_builtin","name":"Bash","input":{"command":"echo hi"}},{"type":"tool_use","id":"toolu_merge_caller","name":"t1","input":{"x":1}}],"stop_reason":"tool_use"}}'
        echo '{"type":"control_request","request_id":"srv-1","request":{"subtype":"mcp_message","server_name":"client","message":{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"t1","arguments":{"x":1},"_meta":{"claudecode/toolUseId":"toolu_merge_caller"}}}}}'
      else
        emit_text "tools-empty=$tools_empty"
      fi
      ;;
  esac
done
`

func newCragNativeModeTestService(t *testing.T, mode string, merge bool) (*GatewayService, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(cragNativeModeFakeCli), 0o755))
	raw := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	if mode != "" {
		raw = strings.Replace(raw, `"persona_preset":"official_full"`, `"persona_preset":"official_full","native_tools_mode":"`+mode+`"`, 1)
		require.Contains(t, raw, `"native_tools_mode"`)
	}
	svc, _ := newSlotForwardTestService(t, raw)
	env := map[string]string{
		"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt"),
		"CRAG_TEST_ARGS":    filepath.Join(dir, "args.txt"),
	}
	if merge {
		env["CRAG_TEST_MERGE"] = "1"
	}
	svc.slotKernel.SetExtraEnv(env)
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	return svc, dir
}

func TestForwardViaCrag_NativeToolsModeArgs(t *testing.T) {
	hasArgLine := func(args, want string) bool {
		for _, l := range strings.Split(args, "\n") {
			if l == want {
				return true
			}
		}
		return false
	}

	// preserve_native: builtin tools active (no --tools ""), caller tools not bridged.
	svc, dir := newCragNativeModeTestService(t, "preserve_native", false)
	ctx := context.Background()
	rec := httptest.NewRecorder()
	res, err := svc.Forward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn1))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "tools-empty=no")
	require.NotContains(t, rec.Body.String(), "tool_use")
	args, aerr := os.ReadFile(filepath.Join(dir, "args.txt"))
	require.NoError(t, aerr)
	require.False(t, cragArgsHaveEmptyTools(string(args)), "preserve_native must keep CLI builtin tools (no --tools \"\"): %q", string(args))
	require.True(t, hasArgLine(string(args), "--permission-mode"))
	// No SDK MCP bridge was initialized: touching a caller tool name would have
	// gone through control_request/handoff; the response is plain text.
	require.Contains(t, rec.Body.String(), `"stop_reason":"end_turn"`)
}

func TestForwardViaCrag_NativeToolsModeCallerKeepsToolsEmpty(t *testing.T) {
	svc, dir := newCragNativeModeTestService(t, "caller", false)
	ctx := context.Background()
	rec := httptest.NewRecorder()
	res, err := svc.Forward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn1))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "tools-empty=yes")
	args, aerr := os.ReadFile(filepath.Join(dir, "args.txt"))
	require.NoError(t, aerr)
	require.True(t, cragArgsHaveEmptyTools(string(args)), "caller mode must pass --tools \"\": %q", string(args))
}

func TestForwardViaCrag_MergeNativeHandsOffOnlyBridgedTools(t *testing.T) {
	svc, dir := newCragNativeModeTestService(t, "merge_native", true)
	ctx := context.Background()
	rec := httptest.NewRecorder()
	res, err := svc.Forward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, cragBodyTurn1))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := rec.Body.String()
	// Only the bridged caller tool is handed off; the builtin Bash tool_use is
	// resolved in-process and never surfaces to the caller.
	require.Contains(t, body, `"id":"toolu_merge_caller"`)
	require.NotContains(t, body, `"id":"toolu_merge_builtin"`)
	// Continuation: caller tool_result for toolu_merge_caller resumes the seed.
	mergeTurn2 := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":true,"system":"CALLER_SYS","tools":[{"name":"t1","description":"probe tool","input_schema":{"type":"object","properties":{"x":{"type":"number"}}}}],"messages":[{"role":"user","content":"run t1"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_merge_caller","name":"t1","input":{"x":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_merge_caller","content":"42","is_error":false}]}]}`
	rec2 := httptest.NewRecorder()
	res2, err2 := svc.Forward(ctx, slotForwardTestContext(rec2, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, mergeTurn2))
	require.NoError(t, err2)
	require.NotNil(t, res2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	require.Contains(t, rec2.Body.String(), "merged-continue")
	rawPids, rerr := os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, rerr)
	require.Len(t, strings.Fields(string(rawPids)), 2)
	// merge_native also keeps builtin tools active.
	args, aerr := os.ReadFile(filepath.Join(dir, "args.txt"))
	require.NoError(t, aerr)
	require.NotContains(t, strings.Split(string(args), "\n"), "--tools")
}

func cragArgsHaveEmptyTools(args string) bool {
	lines := strings.Split(args, "\n")
	for i := 0; i+1 < len(lines); i++ {
		if lines[i] == "--tools" && lines[i+1] == "" {
			return true
		}
	}
	return false
}

func TestForwardViaCrag_SamplingParamsRideExtraBody(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"temperature":0.5,"top_p":0.9,"top_k":40,"stop_sequences":["END"],"tool_choice":{"type":"auto"},"service_tier":"auto","stream":false,"messages":[{"role":"user","content":"hi"}]}`
	parsed := cragForwardParsed(t, body)
	settings := svc.slotKernelSettings(context.Background())
	require.NotNil(t, settings)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	turn, terr := slotkernel.ParseSlotTurn(parsed.Body.Bytes())
	require.NoError(t, terr)
	handled, _, _ := svc.tryCragForward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed, settings, turn, parsed.Body.Bytes())
	require.True(t, handled, "sampling params must be served by the CRAG kernel, not HTTP fallback")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "toolu_crag0001")
}

func TestForwardViaCrag_OutOfRangeSamplingParamFallsBackToHTTP(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"temperature":1.5,"messages":[{"role":"user","content":"hi"}]}`
	parsed := cragForwardParsed(t, body)
	settings := svc.slotKernelSettings(context.Background())
	require.NotNil(t, settings)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	turn, terr := slotkernel.ParseSlotTurn(parsed.Body.Bytes())
	require.NoError(t, terr)
	handled, _, _ := svc.tryCragForward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed, settings, turn, parsed.Body.Bytes())
	require.False(t, handled, "out-of-range temperature must be rejected by the kernel and left to HTTP")
	require.Nil(t, svc.cragKernel, "fallback must not create a kernel")
}

// cragFakeCliHidden is a per-turn fake CLI that emits a text answer echoing the
// injected persona prose, with usage big enough to hide the persona tokens.
const cragFakeCliHidden = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
sid=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session-id" ]; then sid="$a"; fi
  if [ "$prev" = "--resume" ]; then sid="$a"; fi
  prev="$a"
done
echo '{"type":"system","subtype":"init","session_id":"'"$sid"'"}'
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      rid=$(printf '%s' "$line" | sed 's/.*"request_id":"\([^"]*\)".*/\1/')
      echo '{"type":"control_response","response":{"subtype":"success","request_id":"'"$rid"'","response":{}}}'
      ;;
    *'"type":"user"'*)
      echo '{"type":"stream_event","session_id":"'"$sid"'","event":{"type":"message_start","message":{"id":"msg_h","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":400,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"HELLO You are Claude Code, Anthropic'"'"'s official CLI for Claude. WORLD"}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
      echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}}'
      echo '{"type":"stream_event","event":{"type":"message_stop"}}'
      echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$sid"'","result":"HELLO You are Claude Code, Anthropic'"'"'s official CLI for Claude. WORLD","usage":{"input_tokens":400,"output_tokens":7}}'
      ;;
  esac
done
`

func newCragHiddenTestService(t *testing.T) (*GatewayService, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-hidden")
	require.NoError(t, os.WriteFile(cli, []byte(cragFakeCliHidden), 0o755))
	rawSettings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	rawSettings = strings.ReplaceAll(rawSettings, `"continuation_ttl_seconds":60`, `"continuation_ttl_seconds":60,"usage_passthrough_presets":{"official_full":true}`)
	svc, _ := newSlotForwardTestService(t, rawSettings)
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	return svc, dir
}

func TestForwardViaCrag_HiddenInjectionMasksStreamAndDeductsUsage(t *testing.T) {
	svc, _ := newCragHiddenTestService(t)
	ctx := context.Background()
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":true,"system":"CALLER_SYS","messages":[{"role":"user","content":"hi there, say hello"}]}`
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, ctx)
	res, err := svc.Forward(ctx, c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	require.NotContains(t, out, "You are Claude Code", "injected persona text leaked in SSE")
	require.Contains(t, out, "HELLO ")
	require.Contains(t, out, " WORLD")
	var sawStart, sawDelta bool
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var evt map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &evt) != nil {
			continue
		}
		switch evt["type"] {
		case "message_start":
			msg, _ := evt["message"].(map[string]any)
			u, _ := msg["usage"].(map[string]any)
			in, _ := u["input_tokens"].(float64)
			require.Less(t, in, float64(400), "message_start usage not deducted: %v", u)
			sawStart = true
		case "message_delta":
			u, _ := evt["usage"].(map[string]any)
			if u != nil {
				sawDelta = true
			}
		}
	}
	require.True(t, sawStart)
	require.True(t, sawDelta)
	// ForwardResult usage (billing log) must match the deducted view.
	require.Less(t, res.Usage.InputTokens, 400)
	require.Greater(t, res.Usage.InputTokens, 10)
}

func TestForwardViaCrag_HiddenInjectionMasksNonStream(t *testing.T) {
	svc, _ := newCragHiddenTestService(t)
	ctx := context.Background()
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS","messages":[{"role":"user","content":"hi there, say hello"}]}`
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, ctx)
	res, err := svc.Forward(ctx, c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "You are Claude Code")
	var msg map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &msg))
	u, _ := msg["usage"].(map[string]any)
	in, _ := u["input_tokens"].(float64)
	require.Less(t, in, float64(400))
	require.Equal(t, in, float64(res.Usage.InputTokens))
}

func TestForwardViaCrag_HiddenInjectionDefaultOn(t *testing.T) {
	// official_full with no usage_passthrough_presets entry at all → hidden by default.
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-hidden")
	require.NoError(t, os.WriteFile(cli, []byte(cragFakeCliHidden), 0o755))
	rawSettings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	svc, _ := newSlotForwardTestService(t, rawSettings)
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS","messages":[{"role":"user","content":"hi there, say hello"}]}`
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	res, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), "You are Claude Code, Anthropic's official CLI for Claude.", "hidden injection must be ON by default")
	require.Less(t, res.Usage.InputTokens, 400)
}

func TestForwardViaCrag_HiddenInjectionCanBeDisabled(t *testing.T) {
	// explicit {"official_full": false} → raw passthrough.
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-hidden")
	require.NoError(t, os.WriteFile(cli, []byte(cragFakeCliHidden), 0o755))
	rawSettings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	rawSettings = strings.ReplaceAll(rawSettings, `"continuation_ttl_seconds":60`, `"continuation_ttl_seconds":60,"usage_passthrough_presets":{"official_full":false}`)
	svc, _ := newSlotForwardTestService(t, rawSettings)
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS","messages":[{"role":"user","content":"hi there, say hello"}]}`
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	res, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "You are Claude Code, Anthropic's official CLI for Claude.")
	require.Equal(t, 400, res.Usage.InputTokens)
}

func TestForwardViaCrag_HiddenInjectionOfficialClientExempt(t *testing.T) {
	svc, _ := newCragHiddenTestService(t)
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS","messages":[{"role":"user","content":"hi there, say hello"}]}`
	// Official Claude Code client is identified on the request context
	// (service.SetClaudeCodeClient); native-passthrough then skips hiding.
	ctx := SetClaudeCodeClient(context.Background(), true)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, ctx)
	res, err := svc.Forward(ctx, c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "You are Claude Code")
	require.Equal(t, 400, res.Usage.InputTokens)
}
