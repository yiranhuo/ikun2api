//go:build unix

package slotkernel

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

	"github.com/stretchr/testify/require"
)

type testRecorder = httptest.ResponseRecorder

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

func newTestRequest(method, rawurl string) *http.Request {
	req := httptest.NewRequest(method, rawurl, nil)
	req.Host = req.URL.Host
	return req
}

// fakeCliScript 是一个最小 fake claude：打印 --version，然后读 stdin 帧并按 result 回行。
const fakeLeaseCli = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi
# 打印收到的 argv（一行）到 slotDir/claude_args.txt 供断言
printf '%s\n' "$*" > "../claude_args.txt"
# 回两行 stream-json：init + result(success)
echo '{"type":"system","subtype":"init","session_id":"sess-fake-001"}'
echo '{"type":"system","subtype":"status","status":"requesting"}'
while IFS= read -r line; do
  echo '{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":7,"output_tokens":0}}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
  echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}}'
  echo '{"type":"stream_event","event":{"type":"message_stop"}}'
  echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-fake-001","result":"ok","usage":{"input_tokens":7,"output_tokens":3}}'
done
`

func setupFakeLeaseService(t *testing.T) (*SlotKernelService, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(fakeLeaseCli), 0o755))
	raw := `{"enabled":true,"version":"2.1.353","process":{"required_version":"2.1.353","cli_path":"` + cli + `","max_procs":1,"start_timeout_seconds":5},"capacity":{"max_slots":2,"max_slots_per_account":1},"telemetry":{"profile":"off","egress_block":false},"egress":{"require_bound_proxy":false},"wire":{"ring_size":20}}`
	store := &fakeSettingStore{raw: raw, rev: 1}
	provider := NewDefaultSettingsProvider(store)
	svc := NewSlotKernelService(provider, filepath.Join(dir, "slots"))
	return svc, dir
}

func TestTryLease_ReusesReadySlotAndRelease(t *testing.T) {
	svc, _ := setupFakeLeaseService(t)
	ctx := context.Background()
	// 预热：Ensure 起一个 ready 槽（旧接口），TryLease 应复用它
	slot, err := svc.Ensure(ctx, 7, "claude-opus-4-5", "")
	require.NoError(t, err)
	require.Equal(t, SlotReady, slot.StateOf())
	pid1 := slot.Proc.Pid()

	lease, err := svc.TryLease(ctx, LeaseRequest{AccountID: 7, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	require.Equal(t, pid1, lease.PID(), "ready 槽应被复用，不应起新进程")
	require.Equal(t, SlotBusy, lease.Slot.StateOf())

	// 同账号在途：第二个 TryLease 应 ErrNoCapacity
	_, err = svc.TryLease(ctx, LeaseRequest{AccountID: 7, Model: "claude-opus-4-5"})
	require.ErrorIs(t, err, ErrNoCapacity)

	lease.Release()
	require.Equal(t, SlotReady, lease.Slot.StateOf())
	// Release 幂等
	lease.Release()

	// 再次租用仍复用同一进程
	lease2, err := svc.TryLease(ctx, LeaseRequest{AccountID: 7, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	require.Equal(t, pid1, lease2.PID())
	lease2.Release()
	svc.StopAll(2 * time.Second)
}

func TestTryLease_CapacityAndRecycle(t *testing.T) {
	svc, _ := setupFakeLeaseService(t)
	ctx := context.Background()
	l1, err := svc.TryLease(ctx, LeaseRequest{AccountID: 1, Model: "m1"})
	require.NoError(t, err)
	l2, err := svc.TryLease(ctx, LeaseRequest{AccountID: 2, Model: "m1"})
	require.NoError(t, err)
	// max_slots=2 满
	_, err = svc.TryLease(ctx, LeaseRequest{AccountID: 3, Model: "m1"})
	require.ErrorIs(t, err, ErrNoCapacity)
	require.False(t, svc.HasCapacity(ctx, 3, nil))
	require.False(t, svc.HasCapacity(ctx, 1, nil))
	// Recycle 释放容量
	l1.Recycle()
	require.True(t, svc.HasCapacity(ctx, 3, nil))
	l3, err := svc.TryLease(ctx, LeaseRequest{AccountID: 3, Model: "m1"})
	require.NoError(t, err)
	l2.Release()
	l3.Release()
	svc.StopAll(2 * time.Second)
}

func TestTryLease_DisabledReturnsErrKernelDisabled(t *testing.T) {
	svc, _ := setupFakeLeaseService(t)
	ctx := context.Background()
	_, _, err := svc.Provider().Set(ctx, []byte(`{"enabled":false}`), 0)
	require.NoError(t, err)
	_, err = svc.TryLease(ctx, LeaseRequest{AccountID: 1, Model: "m"})
	require.ErrorIs(t, err, ErrKernelDisabled)
	_, _, err = svc.Provider().Set(ctx, []byte(`{"enabled":true,"default_mode":"http","process":{"required_version":"2.1.353"}}`), 0)
	require.NoError(t, err)
	_, err = svc.TryLease(ctx, LeaseRequest{AccountID: 1, Model: "m"})
	require.ErrorIs(t, err, ErrKernelDisabled)
}

func TestTryLease_DrainStopsNewLeases(t *testing.T) {
	svc, _ := setupFakeLeaseService(t)
	ctx := context.Background()
	l, err := svc.TryLease(ctx, LeaseRequest{AccountID: 9, Model: "m"})
	require.NoError(t, err)
	l.Release()
	require.NoError(t, svc.SlotAction(ctx, "acct-9", "drain"))
	_, err = svc.TryLease(ctx, LeaseRequest{AccountID: 9, Model: "m"})
	require.ErrorIs(t, err, ErrSlotDraining)
	require.False(t, svc.HasCapacity(ctx, 9, nil))
	require.NoError(t, svc.SlotAction(ctx, "acct-9", "stop"))
	svc.StopAll(2 * time.Second)
}

func TestLease_SendFramesAndEvents(t *testing.T) {
	svc, _ := setupFakeLeaseService(t)
	ctx := context.Background()
	l, err := svc.TryLease(ctx, LeaseRequest{AccountID: 5, Model: "m"})
	require.NoError(t, err)
	defer l.Release()
	defer svc.StopAll(2 * time.Second)

	require.NoError(t, l.SendFrames([][]byte{[]byte(`{"type":"user","message":{"role":"user","content":"hi"}}`)}))
	var got []string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-l.Events():
			got = append(got, ev.Type)
			if ev.Type == "result" {
				goto done
			}
		case <-deadline:
			t.Fatalf("timed out waiting for result, got %v", got)
		}
	}
done:
	require.Contains(t, got, "system")
	require.Equal(t, "result", got[len(got)-1])
	raw, _ := json.Marshal(l.Slot.Proc.Pid())
	require.NotEmpty(t, raw)
}

func TestSessionStore_MemoryUpsertFindPrune(t *testing.T) {
	ctx := context.Background()
	st := NewMemorySessionStore()
	require.NoError(t, st.Upsert(ctx, SessionRecord{AccountID: 1, ClientSessionID: "c1", ClaudeSessionID: "s1", Model: "m"}))
	rec, err := st.FindActive(ctx, 1, "c1")
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Equal(t, "s1", rec.ClaudeSessionID)
	// 同客户端会话换 claude 会话 → 旧记录 superseded
	require.NoError(t, st.Upsert(ctx, SessionRecord{AccountID: 1, ClientSessionID: "c1", ClaudeSessionID: "s2", Model: "m"}))
	rec, _ = st.FindActive(ctx, 1, "c1")
	require.Equal(t, "s2", rec.ClaudeSessionID)
	// Prune
	for i := 0; i < 5; i++ {
		require.NoError(t, st.Upsert(ctx, SessionRecord{AccountID: 2, ClientSessionID: strings.Repeat("x", i+1), ClaudeSessionID: "s" + strings.Repeat("x", i+1), Model: "m"}))
	}
	require.NoError(t, st.PruneExcess(ctx, 2, 3))
	// 只保留 3 active
	active := 0
	st.mu.Lock()
	for _, r := range st.records {
		if r.AccountID == 2 && r.State == "active" {
			active++
		}
	}
	st.mu.Unlock()
	require.Equal(t, 3, active)
	// 不存在的账号返回 nil
	rec, err = st.FindActive(ctx, 99, "nope")
	require.NoError(t, err)
	require.Nil(t, rec)
}

func TestTelemetryGate_BlocksHostsAndPaths(t *testing.T) {
	svc, _ := setupFakeLeaseService(t)
	settings := DefaultSlotKernelSettings()
	gate := NewTelemetryGate(*settings)
	require.NotNil(t, gate)
	gate.SetService(svc)
	url, err := gate.Start()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(url, "http://127.0.0.1:"))
	defer gate.Close(context.Background())

	// 直接构造请求：Host 被拦 → 403；Path 被拦 → 200 空 JSON。
	rec := newRecorder()
	req := newTestRequest("GET", "http://http-intake.logs.us5.datadoghq.com/api/v2/logs")
	gate.ServeHTTP(rec, req)
	require.Equal(t, 403, rec.Code)

	rec2 := newRecorder()
	req2 := newTestRequest("POST", "http://api.anthropic.com/api/eval/sdk-abc")
	gate.ServeHTTP(rec2, req2)
	require.Equal(t, 200, rec2.Code)
	require.Contains(t, rec2.Body.String(), "{}")

	rec3 := newRecorder()
	req3 := newTestRequest("GET", "http://api.anthropic.com/api/claude_code/organizations/metrics_enabled")
	gate.ServeHTTP(rec3, req3)
	require.Equal(t, 200, rec3.Code)
	require.Contains(t, rec3.Body.String(), "metrics_logging_enabled")

	total, hits := svc.BlockedSnapshot()
	require.Equal(t, int64(3), total)
	require.Len(t, hits, 3)
	require.Equal(t, int64(3), svc.TelemetryBlockedTotal())
	require.NotEmpty(t, svc.Metrics().Render())
}

func TestTryLease_NewClientSessionStartsFreshProcess(t *testing.T) {
	svc, _ := setupFakeLeaseService(t)
	ctx := context.Background()
	l1, err := svc.TryLease(ctx, LeaseRequest{AccountID: 9, Model: "m1", ClientSessionID: "sess-A"})
	require.NoError(t, err)
	pid1 := l1.PID()
	// 同一会话再租用 → 复用同一进程
	l1.Release()
	l2, err := svc.TryLease(ctx, LeaseRequest{AccountID: 9, Model: "m1", ClientSessionID: "sess-A"})
	require.NoError(t, err)
	require.Equal(t, pid1, l2.PID(), "同一 ClientSessionID 应复用进程")
	l2.Release()
	// 换一个客户端会话 → 必须冷启新进程，不能复用旧转录
	l3, err := svc.TryLease(ctx, LeaseRequest{AccountID: 9, Model: "m1", ClientSessionID: "sess-B"})
	require.NoError(t, err)
	require.NotEqual(t, pid1, l3.PID(), "不同 ClientSessionID 不应复用同一进程")
	l3.Release()
	// 无会话 id 的请求也不应复用到 sess-B 的进程上
	l4, err := svc.TryLease(ctx, LeaseRequest{AccountID: 9, Model: "m1"})
	require.NoError(t, err)
	require.NotEqual(t, l3.PID(), l4.PID())
	l4.Release()
	svc.StopAll(2 * time.Second)
}
