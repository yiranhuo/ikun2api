//go:build unix

package slotkernel

// Real-CLI verification for P1-02/P1-05 (M1). Skipped unless SLOTKERNEL_REAL_CLI is set.
//
//	SLOTKERNEL_REAL_CLI=/opt/crag-lab/cc353-linux/package/claude \
//	  go test ./internal/slotkernel/ -run TestRealClaudeSlotStreamJSON -count=1 -v
//
// It starts the configured claude binary through SlotKernelService, points it at an
// in-process fake /v1/messages endpoint (no traffic leaves the host), sends one
// stream-json user frame and records every upstream request so claudewire can be
// run over the bytes the real CC process produced.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/claudewire"
	"github.com/stretchr/testify/require"
)

type realCliStore struct {
	mu  sync.Mutex
	raw string
	rev int64
}

func (s *realCliStore) GetSlotKernelSettingsRaw(context.Context) (string, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.raw == "" {
		return "", 0, ErrSettingMissing
	}
	return s.raw, s.rev, nil
}

func (s *realCliStore) SetSlotKernelSettingsRaw(_ context.Context, raw string, _ int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.raw = raw
	s.rev++
	return s.rev, nil
}

type realCliCapture struct {
	mu       sync.Mutex
	headers  []http.Header
	bodies   [][]byte
	requests int
}

func (c *realCliCapture) record(r *http.Request, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	c.headers = append(c.headers, r.Header.Clone())
	c.bodies = append(c.bodies, append([]byte(nil), body...))
}

func (c *realCliCapture) snapshot() (int, [][]byte, []http.Header) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requests, append([][]byte(nil), c.bodies...), append([]http.Header(nil), c.headers...)
}

func realCliSSE(model string) []byte {
	events := []struct {
		name string
		data map[string]any
	}{
		{"message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": "msg_slotmock0001", "type": "message", "role": "assistant", "content": []any{},
			"model": model, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 12, "output_tokens": 1, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0},
		}}},
		{"content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}},
		{"content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "ok"}}},
		{"content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}},
		{"message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 3}}},
		{"message_stop", map[string]any{"type": "message_stop"}},
	}
	var b strings.Builder
	for _, e := range events {
		data, _ := json.Marshal(e.data)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", e.name, data)
	}
	return []byte(b.String())
}

func TestRealClaudeSlotStreamJSON(t *testing.T) {
	cli := strings.TrimSpace(os.Getenv("SLOTKERNEL_REAL_CLI"))
	if cli == "" {
		t.Skip("SLOTKERNEL_REAL_CLI not set")
	}
	cap := &realCliCapture{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 0)
		if r.Body != nil {
			buf := make([]byte, 0, 64*1024)
			tmp := make([]byte, 16*1024)
			for {
				n, err := r.Body.Read(tmp)
				buf = append(buf, tmp[:n]...)
				if err != nil {
					break
				}
			}
			body = buf
		}
		cap.record(r, body)
		if !strings.Contains(r.URL.Path, "/v1/messages") {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"data":[],"has_more":false}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("request-id", "req_slotmock0001")
		w.WriteHeader(200)
		_, _ = w.Write(realCliSSE("claude-opus-4-5"))
	}))
	defer ts.Close()

	settings := DefaultSlotKernelSettings()
	settings.Enabled = true
	settings.Process.CLIPath = cli
	settings.Process.RequiredVersion = "2.1.353"
	settings.Process.MaxProcs = 1
	// --permission-mode default: bypassPermissions is refused when running as root
	// (43 test server); buildSlotArgs keeps the flag because it is already present.
	settings.Process.Args = []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--include-partial-messages", "--verbose", "--permission-mode", "default"}
	settings.Process.EnvAllow = append(settings.Process.EnvAllow,
		"ANTHROPIC_BASE_URL", "_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP")
	settings.Egress.RequireBoundProxy = false
	settings.Telemetry.Profile = "off"
	raw, err := json.Marshal(settings)
	require.NoError(t, err)

	store := &realCliStore{raw: string(raw), rev: 1}
	provider := NewDefaultSettingsProvider(store)
	dir := t.TempDir()
	svc := NewSlotKernelService(provider, dir)
	svc.SetExtraEnv(map[string]string{
		"ANTHROPIC_BASE_URL":                       ts.URL,
		"_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL": "1",
		"ANTHROPIC_AUTH_TOKEN":                     "sk-ant-oat01-mocktoken",
		"CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP": "1",
	})
	svc.SetEgressBinder(&EgressBinder{RequireBoundProxy: false})

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	slot, err := svc.Ensure(ctx, 42, "claude-opus-4-5", "")
	require.NoError(t, err)
	require.NotNil(t, slot.Proc)
	t.Logf("slot pid=%d session=%s state=%s", slot.Proc.Pid(), slot.Proc.SessionID(), slot.StateOf())

	frame := map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "reply with ok"}}
	require.NoError(t, slot.Proc.Send(frame))

	types := []string{}
	deadline := time.After(60 * time.Second)
	resultSeen := false
	for !resultSeen {
		select {
		case ev, ok := <-slot.Proc.Events():
			if !ok {
				t.Fatalf("events channel closed before result; stderr=%s", slot.Proc.Stderr())
			}
			types = append(types, ev.Type+"/"+ev.Subtype)
			if ev.Type == "result" {
				resultSeen = true
				require.False(t, ev.IsError, "result is_error: %s", string(ev.Raw))
			}
		case <-deadline:
			t.Fatalf("timeout waiting for result; types=%v stderr=%s", types, slot.Proc.Stderr())
		}
	}
	t.Logf("event types: %v", types)
	_ = slot.Proc.Stop(5 * time.Second)
	svc.StopAll(3 * time.Second)

	n, bodies, headers := cap.snapshot()
	require.GreaterOrEqual(t, n, 1, "real claude did not reach the fake upstream")
	var msgBody []byte
	var msgHeader http.Header
	for i, b := range bodies {
		if strings.Contains(string(b), `"messages"`) && strings.Contains(string(b), `"system"`) {
			msgBody = b
			msgHeader = headers[i]
			break
		}
	}
	require.NotNil(t, msgBody, "no /v1/messages request captured; requests=%d", n)
	rep := claudewire.VerifyBody(msgBody)
	t.Logf("wire report: billing=%v cch_present=%v cch_match=%v fp3_match=%v got=%s want=%s reasons=%v",
		rep.HasBilling, rep.CCHPresent, rep.CCHMatch, rep.FP3Match, rep.Got, rep.Want, rep.Reasons)
	t.Logf("request bytes=%d headers=%v", len(msgBody), msgHeader.Get("anthropic-beta"))
	require.True(t, rep.HasBilling)
	require.True(t, rep.CCHPresent)
	require.True(t, rep.CCHMatch)
	require.True(t, rep.FP3Match)

	var parsed struct {
		Tools []any  `json:"tools"`
		Model string `json:"model"`
	}
	require.NoError(t, json.Unmarshal(msgBody, &parsed))
	require.Empty(t, parsed.Tools, "--tools \"\" should leave request tools empty")
	// Slot kernel argv: permission mode bypassPermissions + --tools "" are appended.
	require.Equal(t, "claude-opus-4-5", parsed.Model)
}
