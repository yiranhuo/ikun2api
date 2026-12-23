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

// slotForwardFakeCli 是最小 fake claude：读一条 stdin 帧后吐 stream-json 事件。
const slotForwardFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
printf '%s\n' "$*" > "../claude_args.txt"
echo '{"type":"system","subtype":"init","session_id":"sess-svc-001"}'
while IFS= read -r line; do
  echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
  echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}}'
  echo '{"type":"stream_event","event":{"type":"message_stop"}}'
  echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-svc-001","result":"ok","usage":{"input_tokens":11,"output_tokens":3}}'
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

func TestForwardViaSlot_ToolsRequestFallsBackToHTTP(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	defer svc.slotKernel.StopAll(2 * time.Second)
	body := `{"model":"claude-opus-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t1","description":"d","input_schema":{"type":"object"}}]}`
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	handled, _, _ := svc.trySlotForward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.False(t, handled, "tools 请求必须回退 HTTP")
	require.Nil(t, svc.slotKernel.GetSlot(501), "不应为该请求起槽")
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
