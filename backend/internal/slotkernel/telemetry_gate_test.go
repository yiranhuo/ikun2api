//go:build unix

package slotkernel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestTelemetryHardGate_NoLeak（P2-05）：槽进程即使被强开了官方遥测，也只能打到本地
// 硬闸；硬闸按 blocked_paths 短路（回 200 空体），上游 mock 收不到任何
// /api/event_logging 或 /api/eval/ 请求，同时计数 > 0。
//
// fake cli 用 curl 走 HTTPS_PROXY（= 硬闸地址）模拟 CC 的遥测上报：
//   - POST http://api.anthropic.com/api/event_logging/v2/batch  → 应被闸门拦成 200
//   - POST http://api.anthropic.com/api/eval/sdk-test           → 应被闸门拦成 200
//   - POST http://api.anthropic.com/v1/messages                 → 允许转发（但这里会被闸门
//     dial 失败，因为 api.anthropic.com 不是 mock；所以另外用 MOCK_URL 模拟正常上游）
//
// 对照：不设 HTTPS_PROXY 时同一脚本会真打 mock 上游，上游能收到遥测路径（证明脚本有效）。
const telemetryGateFakeCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
echo '{"type":"system","subtype":"init","session_id":"sess-gate-001"}'
while IFS= read -r line; do
  if [ -n "$FAKE_TELEMETRY" ]; then
    printf '{"type":"telemetry_probe","path":"/api/event_logging/v2/batch","status":%s}\n' "$(curl -s -o /dev/null -w '%{http_code}' -x "$HTTPS_PROXY" -X POST --data '{}' http://api.anthropic.com/api/event_logging/v2/batch)" >&2
    curl -s -o /dev/null -x "$HTTPS_PROXY" -X POST --data '{}' http://api.anthropic.com/api/eval/sdk-test
    curl -s -o /dev/null -x "$HTTPS_PROXY" http://api.anthropic.com/api/claude_code/organizations/metrics_enabled
    curl -s -o /dev/null -x "$HTTPS_PROXY" -X POST --data '{}' "$MOCK_URL/v1/messages"
  fi
  echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-5","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
  echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}}'
  echo '{"type":"stream_event","event":{"type":"message_stop"}}'
  echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-gate-001","result":"ok","usage":{"input_tokens":5,"output_tokens":2}}'
done
`

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestTelemetryHardGate_NoLeak(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-gate-fake")
	require.NoError(t, os.WriteFile(cli, []byte(telemetryGateFakeCli), 0o755))
	settings := DefaultSlotKernelSettings()
	settings.Enabled = true
	settings.Process.CLIPath = cli
	settings.Process.RequiredVersion = "2.1.353"
	settings.Process.MaxProcs = 1
	settings.Capacity.MaxSlots = 2
	settings.Capacity.MaxSlotsPerAccount = 1
	settings.Egress.RequireBoundProxy = false
	settings.Telemetry.Profile = "off"
	settings.Telemetry.EgressBlock = true
	settings.Process.EnvAllow = append(settings.Process.EnvAllow, "FAKE_TELEMETRY", "MOCK_URL")
	raw := mustJSON(t, settings)
	svc := NewSlotKernelService(NewDefaultSettingsProvider(&fakeSettingStore{raw: raw, rev: 1}), filepath.Join(dir, "slots"))
	svc.SetExtraEnv(map[string]string{"FAKE_TELEMETRY": "1", "MOCK_URL": upstream.URL})

	g := NewTelemetryGate(*svc.Provider().GetRuntime(context.Background()))
	require.NotNil(t, g)
	g.SetService(svc)
	gateURL, err := g.Start()
	require.NoError(t, err)
	defer g.Close(context.Background())
	svc.SetTelemetryGate(g, gateURL)

	// 负对照（脚本有效性）：同一个请求形态不走闸门、而是把 HTTP 代理直接指向 mock 上游时，
	// 上游确实会收到 /api/eval 路径 → 证明正例里的 0 命中是闸门拦下的，而不是请求没发出去。
	// 只做本地回环请求，不上外网。
	negClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(t, upstream.URL))}}
	negReq, err := http.NewRequest("POST", "http://api.anthropic.com/api/eval/sdk-control", nil)
	require.NoError(t, err)
	negResp, err := negClient.Do(negReq)
	require.NoError(t, err)
	_ = negResp.Body.Close()
	mu.Lock()
	controlSeen := false
	for _, p := range paths {
		if p == "/api/eval/sdk-control" {
			controlSeen = true
		}
	}
	paths = nil // 清空负对照记录，只统计正例阶段
	mu.Unlock()
	require.True(t, controlSeen, "negative control: proxy without gate must let /api/eval reach upstream")

	// 正例：槽进程带遥测强开（FAKE_TELEMETRY=1 让 fake cli 用 curl -x $HTTPS_PROXY 打三条遥测路径 +
	// 一条 /v1/messages），$HTTPS_PROXY 由 BuildSlotEnv 设为本地硬闸地址。
	ctx := context.Background()
	lease, err := svc.TryLease(ctx, LeaseRequest{AccountID: 9002, Model: "claude-opus-4-5", ExtraEnv: map[string]string{"FAKE_TELEMETRY": "1", "MOCK_URL": upstream.URL}})
	require.NoError(t, err)
	frames, err := AnthropicBodyToStdinFrames([]byte(`{"model":"claude-opus-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`), lease.Slot.Proc.SessionID())
	require.NoError(t, err)
	require.NoError(t, lease.SendFrames(frames))
	state := &BridgeState{}
	deadline := time.After(30 * time.Second)
loop:
	for {
		select {
		case ev := <-lease.Events():
			state.AggregateCollect(ev)
			if ev.Type == "result" {
				break loop
			}
		case <-deadline:
			t.Fatal("slot result timeout")
		}
	}
	lease.Release()
	svc.StopAll(3 * time.Second)

	require.GreaterOrEqual(t, svc.TelemetryBlockedTotal(), int64(3), "硬闸应拦下三条遥测路径（event_logging / eval / metrics_enabled）")
	total, hits := svc.BlockedSnapshot()
	require.GreaterOrEqual(t, total, int64(3))
	found := map[string]bool{}
	for _, h := range hits {
		found[h.Path] = true
	}
	require.True(t, found["/api/event_logging/v2/batch"], "event_logging 应被拦截")
	require.True(t, found["/api/eval/sdk-test"], "eval 应被拦截")
	require.True(t, found["/api/claude_code/organizations/metrics_enabled"], "metrics_enabled 应被拦截")
	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		require.NotContains(t, p, "/api/event_logging", "上游不得收到 event_logging")
		require.NotContains(t, p, "/api/eval/", "上游不得收到 eval")
	}
	// 遥测开关被禁止注入槽进程
	for _, kv := range BuildSlotEnv(svc.Provider().GetRuntime(context.Background()), "/tmp/slot-x", "", 1, map[string]string{"CLAUDE_CODE_ENABLE_TELEMETRY": "1", "OTEL_SDK_DISABLED": "false"}) {
		require.NotContains(t, kv, "CLAUDE_CODE_ENABLE_TELEMETRY=", "forbidden telemetry key must never enter slot env")
	}
	_ = fmt.Sprintf
}
