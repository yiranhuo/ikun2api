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

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// slotForwardFakeCli 是最小 fake claude：收到 user 帧后吐 stream-json 事件。
// control_request（initialize / set_max_thinking_tokens）只记录到 ../claude_stdin.log，不产生输出。
const slotForwardFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
printf '%s\n' "$*" > "../claude_args.txt"
echo '{"type":"system","subtype":"init","session_id":"sess-svc-001"}'
while IFS= read -r line; do
  printf '%s\n' "$line" >> "../claude_stdin.log"
  case "$line" in
    *'"type":"user"'*)
      echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
      echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}}'
      echo '{"type":"stream_event","event":{"type":"message_stop"}}'
      echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-svc-001","result":"ok","usage":{"input_tokens":11,"output_tokens":3}}'
      ;;
  esac
done
`

func newSlotForwardTestService(t *testing.T, rawSettings string) (*GatewayService, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(slotForwardFakeCli), 0o755))
	rawSettings = strings.ReplaceAll(rawSettings, "CLI_PATH", cli)
	repo := &gatewayTTLSettingRepo{data: map[string]string{SettingKeySlotKernelSettings: rawSettings}}
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	settingSvc := NewSettingService(repo, cfg)
	store := &slotkernelTestStore{repo: repo}
	provider := slotkernel.NewDefaultSettingsProvider(store)
	kernel := slotkernel.NewSlotKernelService(provider, filepath.Join(dir, "slots"))
	kernel.SetSessionStore(slotkernel.NewMemorySessionStore())
	svc := &GatewayService{cfg: cfg, settingService: settingSvc, slotKernel: kernel}
	return svc, dir
}

// slotkernelTestStore 让 DefaultSettingsProvider 读到 httptest 风格的 repo 数据。
type slotkernelTestStore struct{ repo *gatewayTTLSettingRepo }

func (s *slotkernelTestStore) GetSlotKernelSettingsRaw(ctx context.Context) (string, int64, error) {
	raw, err := s.repo.GetValue(ctx, SettingKeySlotKernelSettings)
	if err != nil {
		return "", 0, err
	}
	return raw, 1, nil
}
func (s *slotkernelTestStore) SetSlotKernelSettingsRaw(ctx context.Context, raw string, expected int64) (int64, error) {
	if err := s.repo.Set(ctx, SettingKeySlotKernelSettings, raw); err != nil {
		return 0, err
	}
	return 1, nil
}

const slotForwardSettingsOn = `{"enabled":true,"version":"2.1.353","process":{"required_version":"2.1.353","cli_path":"CLI_PATH","max_procs":1,"start_timeout_seconds":5},"capacity":{"max_slots":2,"max_slots_per_account":1,"queue_timeout_seconds":30},"telemetry":{"profile":"off","egress_block":false},"egress":{"require_bound_proxy":false},"http_fallback":{"enabled":false}}`

func slotForwardTestParsed(t *testing.T, stream bool) *ParsedRequest {
	t.Helper()
	body := `{"model":"claude-opus-4-5","max_tokens":16,"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,"messages":[{"role":"user","content":"hi"}]}`
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	return parsed
}

// readSlotStdinLog 找到 fake CLI 写到 slotDir/claude_stdin.log 的 stdin 帧日志。
func readSlotStdinLog(t *testing.T, dir string) string {
	t.Helper()
	matches, gerr := filepath.Glob(filepath.Join(dir, "slots", "*", "claude_stdin.log"))
	require.NoError(t, gerr)
	require.NotEmpty(t, matches, "应存在 slot 的 claude_stdin.log")
	raw, rerr := os.ReadFile(matches[0])
	require.NoError(t, rerr)
	return string(raw)
}

func slotForwardTestContext(rec *httptest.ResponseRecorder, ctx context.Context) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
	return c
}

func TestForwardViaSlot_StreamAndUsage(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	parsed := slotForwardTestParsed(t, true)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	res, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 11, res.Usage.InputTokens)
	require.Equal(t, 3, res.Usage.OutputTokens)
	require.True(t, res.Stream)
	require.Contains(t, rec.Body.String(), "event: content_block_delta")
	require.Contains(t, rec.Body.String(), `"text":"ok"`)
	require.Contains(t, rec.Body.String(), "event: message_stop")
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	// 槽已被归还（Ready）
	slot := svc.slotKernel.GetSlot(501)
	require.NotNil(t, slot)
	require.Equal(t, slotkernel.SlotReady, slot.StateOf())
}

func TestForwardViaSlot_NonStreamingJSON(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	parsed := slotForwardTestParsed(t, false)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	res, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "message", body["type"])
	require.Equal(t, "claude-opus-4-5", body["model"])
}

func TestForwardViaSlot_ToolsRequestGoesThroughSlot(t *testing.T) {
	svc, dir := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	body := `{"model":"claude-opus-4-5","max_tokens":16,"stream":true,"system":[{"type":"text","text":"CLIENT_SYS"}],"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled","budget_tokens":1024},"tools":[{"name":"t1","description":"d","input_schema":{"type":"object","properties":{"x":{"type":"integer"}}}}]}`
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	handled, res, ferr := svc.trySlotForward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.True(t, handled, "带 tools/system/thinking 的请求现在应走槽（SDK MCP 桥）")
	require.NoError(t, ferr)
	require.NotNil(t, res)
	require.Contains(t, rec.Body.String(), "event: content_block_delta")
	require.NotNil(t, svc.slotKernel.GetSlot(501), "应为该请求起槽")

	stdinLog := readSlotStdinLog(t, dir)
	require.NotEmpty(t, stdinLog, "fake CLI 应记录到 stdin 帧")
	lines := strings.Split(strings.TrimSpace(string(stdinLog)), "\n")
	require.GreaterOrEqual(t, len(lines), 3, "应至少有 initialize + thinking + user 三帧")
	initLine := lines[0]
	require.Contains(t, initLine, `"subtype":"initialize"`)
	require.Contains(t, initLine, `"sdkMcpServers":["client"]`)
	require.Contains(t, initLine, `"CLIENT_SYS"`, "initialize 帧应带 systemPrompt")
	// 整个 stdin 日志必须能看到工具定义（桥给 CLI 的 tools/list 由初始化时记下的表返回）
	joined := string(stdinLog)
	thinkingSeen := false
	for _, l := range lines {
		if strings.Contains(l, `"set_max_thinking_tokens"`) && strings.Contains(l, `"max_thinking_tokens":1024`) {
			thinkingSeen = true
		}
	}
	require.True(t, thinkingSeen, "thinking budget 应通过 set_max_thinking_tokens 帧下发")
	require.Contains(t, joined, `"type":"user"`)
}

// slotForwardMcpFakeCli：第一轮收到 user 帧 → 吐一个 tool_use(t1) 的 SSE + 随后发 tools/call；
// 第二轮收到 control_response（mcp_response）→ 吐最终文本 "done" + result。
const slotForwardMcpFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
echo '{"type":"system","subtype":"init","session_id":"sess-mcp-001"}'
turn=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "../claude_stdin.log"
  case "$line" in
    *'"subtype":"initialize"'*)
      echo '{"type":"control_response","response":{"subtype":"success","request_id":"req-init","response":{}}}'
      ;;
    *'"mcp_response"'*)
      echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":20,"output_tokens":0}}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}}'
      echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
      echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}}'
      echo '{"type":"stream_event","event":{"type":"message_stop"}}'
      echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-mcp-001","result":"done","usage":{"input_tokens":20,"output_tokens":2}}'
      ;;
    *'"type":"user"'*)
      turn=$((turn+1))
      if [ "$turn" = "1" ]; then
        echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":12,"output_tokens":0}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_X1","name":"t1","input":{}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
        echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}}'
        echo '{"type":"stream_event","event":{"type":"message_stop"}}'
        echo '{"type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[{"type":"tool_use","id":"toolu_X1","name":"t1","input":{"x":1}}],"usage":{"input_tokens":12,"output_tokens":5}},"session_id":"sess-mcp-001"}'
        echo '{"type":"control_request","request_id":"cli-mcp-1","request":{"subtype":"mcp_message","server_name":"client","message":{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"t1","arguments":{"x":1},"_meta":{"claudecode/toolUseId":"toolu_X1"}}}}}'
      else
        echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":20,"output_tokens":0}}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}}'
        echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
        echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}}'
        echo '{"type":"stream_event","event":{"type":"message_stop"}}'
        echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-mcp-001","result":"done","usage":{"input_tokens":20,"output_tokens":2}}'
      fi
      ;;
  esac
done
`

func TestForwardViaSlot_MCPToolCallRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-mcp-fake")
	require.NoError(t, os.WriteFile(cli, []byte(slotForwardMcpFakeCli), 0o755))
	rawSettings := strings.ReplaceAll(slotForwardSettingsOn, "CLI_PATH", cli)
	repo := &gatewayTTLSettingRepo{data: map[string]string{SettingKeySlotKernelSettings: rawSettings}}
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	settingSvc := NewSettingService(repo, cfg)
	store := &slotkernelTestStore{repo: repo}
	provider := slotkernel.NewDefaultSettingsProvider(store)
	kernel := slotkernel.NewSlotKernelService(provider, filepath.Join(dir, "slots"))
	kernel.SetSessionStore(slotkernel.NewMemorySessionStore())
	svc := &GatewayService{cfg: cfg, settingService: settingSvc, slotKernel: kernel}
	defer kernel.StopAll(2 * time.Second)
	acc := newAnthropicOAuthAccountForPartialUsageTest()

	// 第一轮：带工具定义，CLI 输出 tool_use，然后发 tools/call（网关应挂起并释放租约，不杀进程）
	body1 := `{"model":"claude-opus-4-5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t1","description":"d","input_schema":{"type":"object"}}]}`
	parsed1, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body1)), PlatformAnthropic)
	require.NoError(t, err)
	rec1 := httptest.NewRecorder()
	c1 := slotForwardTestContext(rec1, context.Background())
	handled, _, ferr := svc.trySlotForward(context.Background(), c1, acc, parsed1)
	require.True(t, handled)
	require.NoError(t, ferr)
	require.Contains(t, rec1.Body.String(), `"type":"tool_use"`)
	require.Contains(t, rec1.Body.String(), "toolu_X1")
	slot := kernel.GetSlot(501)
	require.NotNil(t, slot, "挂起后槽进程应保留")
	require.Equal(t, slotkernel.SlotReady, slot.StateOf())
	pid1 := slot.Proc.Pid()
	require.True(t, slot.MCP().HasPending(), "应记录一个挂起的 MCP tools/call")

	// 第二轮：客户端回 tool_result → 网关应发 control_response（mcp_response）而不是 user 帧
	body2 := `{"model":"claude-opus-4-5","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_X1","name":"t1","input":{"x":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_X1","content":"42"}]}],"tools":[{"name":"t1","description":"d","input_schema":{"type":"object"}}]}`
	parsed2, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body2)), PlatformAnthropic)
	require.NoError(t, err)
	rec2 := httptest.NewRecorder()
	c2 := slotForwardTestContext(rec2, context.Background())
	handled2, _, ferr2 := svc.trySlotForward(context.Background(), c2, acc, parsed2)
	require.True(t, handled2)
	require.NoError(t, ferr2)
	require.Contains(t, rec2.Body.String(), `"text":"done"`)
	slot2 := kernel.GetSlot(501)
	require.NotNil(t, slot2)
	require.Equal(t, pid1, slot2.Proc.Pid(), "第二轮应复用同一进程")
	require.False(t, slot2.MCP().HasPending(), "pending 应答后应清掉")

	stdinLog := readSlotStdinLog(t, dir)
	require.NotEmpty(t, stdinLog)
	joined := stdinLog
	require.Contains(t, joined, `"mcp_response"`, "第二轮应发 mcp_response control_response")
	require.Contains(t, joined, `"text":"42"`, "mcp_response 应带 tool_result 的文本内容")
}

func TestAccountExtraSlotMode_SelectsSlotPath(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	acc := newAnthropicOAuthAccountForPartialUsageTest()
	acc.Extra = map[string]any{"slot_kernel_mode": "http"}
	parsed := slotForwardTestParsed(t, true)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	handled, _, _ := svc.trySlotForward(context.Background(), c, acc, parsed)
	require.False(t, handled, "账号级 slot_kernel_mode=http 应跳过槽路径")
	// 账号覆盖 JSON 也可切模式
	acc2 := newAnthropicOAuthAccountForPartialUsageTest()
	acc2.ID = 777
	acc2.Extra = map[string]any{"slot_kernel": `{"default_mode":"http"}`}
	handled, _, _ = svc.trySlotForward(context.Background(), c, acc2, parsed)
	require.False(t, handled, "账号覆盖 default_mode=http 应跳过槽路径")
}

func TestForwardViaSlot_BusyReturns503SlotBusy(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	acc := newAnthropicOAuthAccountForPartialUsageTest()
	// 先占用该账号唯一槽（max_slots_per_account=1）
	lease, err := svc.slotKernel.TryLease(context.Background(), slotkernel.LeaseRequest{AccountID: acc.ID, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	defer lease.Release()
	parsed := slotForwardTestParsed(t, true)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	handled, _, ferr := svc.trySlotForward(context.Background(), c, acc, parsed)
	require.True(t, handled)
	require.Error(t, ferr)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "5", rec.Header().Get("Retry-After"))
	require.Contains(t, rec.Body.String(), "slot_busy")
}

func TestForwardViaSlot_HTTPFallbackWhenBusyAndConfigured(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, strings.ReplaceAll(slotForwardSettingsOn, `"http_fallback":{"enabled":false}`, `"http_fallback":{"enabled":true,"on":["no_capacity"]}`))
	defer svc.slotKernel.StopAll(2 * time.Second)
	acc := newAnthropicOAuthAccountForPartialUsageTest()
	lease, err := svc.slotKernel.TryLease(context.Background(), slotkernel.LeaseRequest{AccountID: acc.ID, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	defer lease.Release()
	parsed := slotForwardTestParsed(t, true)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	handled, _, _ := svc.trySlotForward(context.Background(), c, acc, parsed)
	require.False(t, handled, "http_fallback 开启且 on 含 no_capacity 时应回退 HTTP")
}

func TestSlotErrorStatus_Table(t *testing.T) {
	cases := []struct {
		err     error
		status  int
		errType string
		code    string
	}{
		{slotkernel.ErrNoCapacity, 503, "overloaded_error", "slot_busy"},
		{slotkernel.ErrSlotDraining, 503, "overloaded_error", "slot_busy"},
		{slotkernel.ErrNoBoundProxy, 503, "api_error", "slot_no_proxy"},
		{slotkernel.ErrEgressUnhealthy, 503, "api_error", "slot_egress_degraded"},
		{slotkernel.ErrKernelDisabled, 503, "api_error", "slot_disabled"},
		{os.ErrNotExist, 502, "api_error", "slot_start_failed"},
	}
	for _, tc := range cases {
		st, et, code, _ := slotErrorStatus(tc.err)
		require.Equal(t, tc.status, st, tc.err.Error())
		require.Equal(t, tc.errType, et)
		require.Equal(t, tc.code, code)
	}
}

func TestCandidateHasSlotCapacity_SkipsWhenFull(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	ctx := context.Background()
	acc := newAnthropicOAuthAccountForPartialUsageTest()
	require.True(t, svc.candidateHasSlotCapacity(ctx, acc))
	lease, err := svc.slotKernel.TryLease(ctx, slotkernel.LeaseRequest{AccountID: acc.ID, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	defer lease.Release()
	require.False(t, svc.candidateHasSlotCapacity(ctx, acc), "槽被占满后调度谓词应跳过该账号")
	// 账号级强制 http 的账号不受约束
	accHTTP := newAnthropicOAuthAccountForPartialUsageTest()
	accHTTP.Extra = map[string]any{"slot_kernel_mode": "http"}
	require.True(t, svc.candidateHasSlotCapacity(ctx, accHTTP))
}

func TestForwardViaSlot_ClientDisconnectReleasesSlot(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	parsed := slotForwardTestParsed(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, ctx)
	lease, err := svc.slotKernel.TryLease(ctx, slotkernel.LeaseRequest{AccountID: 501, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	// 在 forwardViaSlot 入口取消，模拟客户端断连（还没写任何字节）
	cancel()
	_, ferr := svc.forwardViaSlot(ctx, c, lease, parsed)
	require.Error(t, ferr)
	slot := svc.slotKernel.GetSlot(501)
	require.NotNil(t, slot)
	require.Equal(t, slotkernel.SlotReady, slot.StateOf(), "断连后槽应归还而不是被杀")
}

// 旧 M1 槽路径不得静默忽略内核无法兑现的参数（temperature/tool_choice/...）：
// 必须显式回退 HTTP（handled=false），且不创建槽、不启进程。
func TestForwardViaSlot_UnsupportedParamFallsBackToHTTP(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	acc := newAnthropicOAuthAccountForPartialUsageTest()
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name string
		body string
		want bool // handled
	}{
		{"temperature", `{"model":"claude-opus-4-5","max_tokens":16,"temperature":0.7,"messages":[{"role":"user","content":"hi"}]}`, false},
		{"tool_choice", `{"model":"claude-opus-4-5","max_tokens":16,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"hi"}]}`, false},
		{"top_k", `{"model":"claude-opus-4-5","max_tokens":16,"top_k":10,"messages":[{"role":"user","content":"hi"}]}`, false},
		{"output_config format", `{"model":"claude-opus-4-5","max_tokens":16,"output_config":{"format":"json"},"messages":[{"role":"user","content":"hi"}]}`, false},
		{"null temperature tolerated", `{"model":"claude-opus-4-5","max_tokens":16,"temperature":null,"messages":[{"role":"user","content":"hi"}]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(tc.body)), PlatformAnthropic)
			require.NoError(t, err)
			rec := httptest.NewRecorder()
			c := slotForwardTestContext(rec, context.Background())
			handled, _, _ := svc.trySlotForward(context.Background(), c, acc, parsed)
			require.Equal(t, tc.want, handled)
			if !tc.want {
				require.Nil(t, svc.slotKernel.GetSlot(acc.ID), "不支持参数不应创建槽")
				require.Empty(t, rec.Body.String(), "不应写任何响应，交由 HTTP 上游处理")
			} else {
				require.NotNil(t, svc.slotKernel.GetSlot(acc.ID))
				_ = svc.slotKernel.SlotAction(context.Background(), svc.slotKernel.GetSlot(acc.ID).ID, "stop")
			}
		})
	}
}
