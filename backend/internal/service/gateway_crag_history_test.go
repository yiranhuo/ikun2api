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

	"github.com/stretchr/testify/require"
)

// G1: a cold-start multi-turn request (no stored snapshot, no handoff) seeds
// the native transcript from the caller's own history instead of sending only
// the last user text. The fake CLI resumes the seeded transcript; the dump
// must contain the caller's full history and the synthesized prompt snapshot.
func TestForwardViaCrag_ColdStartImportsCallerHistory(t *testing.T) {
	svc, dir := newCragForwardTestService(t)
	ctx := context.Background()
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS",
		"messages":[
			{"role":"user","content":"My name is Bob. Remember it."},
			{"role":"assistant","content":"Hi Bob, noted."},
			{"role":"user","content":"I live in Paris."},
			{"role":"assistant","content":[{"type":"text","text":"Noted."}]},
			{"role":"user","content":"What is my name and where do I live?"}]}`
	rec := httptest.NewRecorder()
	_, err := svc.Forward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "resumed", "the seeded transcript must be resumed on the first turn")

	rawPids, perr := os.ReadFile(filepath.Join(dir, "pids.txt"))
	require.NoError(t, perr)
	require.Len(t, strings.Fields(string(rawPids)), 1)
	dump, derr := os.ReadFile(filepath.Join(dir, "pids.txt.dump"))
	require.NoError(t, derr)
	dumped := string(dump)
	// The seeded transcript carries the caller's prior history; the trigger
	// message is delivered separately through the CLI user frame.
	for _, want := range []string{
		"My name is Bob. Remember it.",
		"Hi Bob, noted.",
		"I live in Paris.",
		"Noted.",
		"\"prompt_snapshot\"",
		"CALLER_SYS",
		"Claude Code",
	} {
		require.Contains(t, dumped, want, "seeded transcript must carry %q", want)
	}
	require.NotContains(t, dumped, "BOGUS_SNAPSHOT")
}

// G1: when the caller's history no longer matches the stored snapshot (edited
// or compacted prefix), the snapshot is discarded and the transcript is rebuilt
// from the caller history under a fresh native session id.
func TestForwardViaCrag_EditedHistoryRebuildsTranscript(t *testing.T) {
	svc, dir := newCragForwardTestService(t)
	ctx := context.Background()
	// Turn 1 (single user message) stores a snapshot for this session.
	first := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"system":"CALLER_SYS","tools":[{"name":"t1","description":"probe tool","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"ORIGINAL_PREFIX_TEXT"}]}`
	rec1 := httptest.NewRecorder()
	_, err1 := svc.Forward(ctx, slotForwardTestContext(rec1, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, first))
	require.NoError(t, err1)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	// The session key is derived from the tenant + first user text, so make the
	// second request keep the same key by pinning metadata.user_id.session_id.
	pinned := func(texts ...string) string {
		msgs := make([]map[string]any, 0, len(texts))
		for i, txt := range texts {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			msgs = append(msgs, map[string]any{"role": role, "content": txt})
		}
		body := map[string]any{
			"model": "claude-opus-4-5", "max_tokens": 1024, "stream": false, "system": "CALLER_SYS",
			"metadata": map[string]any{"user_id": json.RawMessage(`"{\"device_id\":\"d-edited\",\"account_uuid\":\"\",\"session_id\":\"edit-sess-1\"}"`)},
			"messages": msgs,
		}
		raw, _ := json.Marshal(body)
		return string(raw)
	}
	// Turn 2 on the same session id → snapshot stored.
	rec2 := httptest.NewRecorder()
	_, err2 := svc.Forward(ctx, slotForwardTestContext(rec2, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, pinned("SUMMARY_BUILT_LATER", "Reply one.", "SECOND_QUESTION")))
	require.NoError(t, err2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	// Turn 3 sends an edited/compacted history that diverges from the snapshot:
	// it must be rebuilt from the caller's history, not resumed from the snapshot.
	rec3 := httptest.NewRecorder()
	_, err3 := svc.Forward(ctx, slotForwardTestContext(rec3, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, pinned("EDITED_PREFIX_NEW", "Reply new.", "FINAL_QUESTION")))
	require.NoError(t, err3)
	require.Equal(t, http.StatusOK, rec3.Code, rec3.Body.String())
	dump, derr := os.ReadFile(filepath.Join(dir, "pids.txt.dump"))
	require.NoError(t, derr)
	dumped := string(dump)
	require.Contains(t, dumped, "EDITED_PREFIX_NEW")
	require.Contains(t, dumped, "Reply new.")
	require.NotContains(t, dumped, "SUMMARY_BUILT_LATER", "edited history must not keep stale snapshot text")
}

// G3: crag.timezone / crag.locale flow into the synthesized <env> block and TZ
// is exported to the native process (overriding the UTC default).
func TestForwardViaCrag_TimezoneLocaleInPromptAndEnv(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(cragFakeCli), 0o755))
	settings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	settings = strings.Replace(settings, `"persona_preset":"official_full"`, `"persona_preset":"official_full","timezone":"Asia/Shanghai","locale":"zh-CN"`, 1)
	svc, _ := newSlotForwardTestService(t, settings)
	svc.slotKernel.SetExtraEnv(map[string]string{"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt")})
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	ctx := context.Background()
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"messages":[{"role":"user","content":"hello tz"},{"role":"assistant","content":"hi"},{"role":"user","content":"what timezone?"}]}`
	rec := httptest.NewRecorder()
	_, err := svc.Forward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	dump, derr := os.ReadFile(filepath.Join(dir, "pids.txt.dump"))
	require.NoError(t, derr)
	dumped := string(dump)
	require.Contains(t, dumped, "Timezone: Asia/Shanghai")
	require.Contains(t, dumped, "Locale: zh-CN")
}

// G8: a plain-text continuation routed to a different upstream account than the
// one that produced the snapshot rebuilds the transcript from the caller
// history under a fresh native session id (old account-signed thinking blocks
// are never replayed).
func TestForwardViaCrag_SnapshotFollowsOriginAccount(t *testing.T) {
	svc, _ := newCragForwardTestService(t)
	ctx := context.Background()
	acctA := newAnthropicOAuthAccountForPartialUsageTest() // 501
	acctB := newAnthropicOAuthAccountForPartialUsageTest()
	acctB.ID = 777
	withKey := func(body string) *ParsedRequest {
		p := cragForwardParsed(t, body)
		p.SessionContext = &SessionContext{ClientIP: "10.0.0.7", UserAgent: "claude-cli/2.1.353", APIKeyID: 42}
		return p
	}
	turn := func(texts ...string) string {
		msgs := make([]map[string]any, 0, len(texts))
		for i, t := range texts {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			msgs = append(msgs, map[string]any{"role": role, "content": t})
		}
		raw, _ := json.Marshal(map[string]any{
			"model": "claude-opus-4-5", "max_tokens": 1024, "stream": false,
			"metadata": map[string]any{"user_id": `{"device_id":"d-g8","account_uuid":"","session_id":"g8-sess"}`},
			"messages": msgs,
		})
		return string(raw)
	}
	// Turn 1 on account 501 (plain text).
	rec1 := httptest.NewRecorder()
	_, err1 := svc.Forward(ctx, slotForwardTestContext(rec1, ctx), acctA, withKey(turn("ALPHA_HISTORY", "alpha answer", "ALPHA_FOLLOWUP")))
	require.NoError(t, err1)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	readSnap := func() map[string]any {
		raw, rerr := os.ReadFile(filepath.Join(svc.slotKernel.SlotDir("crag"), "sessions.json"))
		require.NoError(t, rerr)
		var f struct {
			Sessions map[string]map[string]any `json:"sessions"`
		}
		require.NoError(t, json.Unmarshal(raw, &f))
		return f.Sessions["key:42|g8-sess"]
	}
	snap := readSnap()
	require.NotNil(t, snap)
	require.Equal(t, float64(501), snap["account_id"], "snapshot must record the producing account")
	firstNativeID, _ := snap["NativeSessionID"].(string)
	require.NotEmpty(t, firstNativeID)

	// Turn 2 on account 777: snapshot must NOT be resumed under the old id.
	rec2 := httptest.NewRecorder()
	_, err2 := svc.Forward(ctx, slotForwardTestContext(rec2, ctx), acctB, withKey(turn("ALPHA_HISTORY", "alpha answer", "ALPHA_FOLLOWUP", "beta answer", "BETA_FINAL")))
	require.NoError(t, err2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	snap2 := readSnap()
	require.NotNil(t, snap2)
	require.Equal(t, float64(777), snap2["account_id"])
	secondNativeID, _ := snap2["NativeSessionID"].(string)
	require.NotEmpty(t, secondNativeID)
	require.NotEqual(t, firstNativeID, secondNativeID, "cross-account continuation must start a fresh native session")
}
