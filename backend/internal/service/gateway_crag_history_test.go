//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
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

// G3 + G4: crag.timezone / crag.locale are no longer a top-level <env> system
// block. They are rendered as a <system-reminder> (# Environment, Timezone /
// Locale only) prepended to the user turn frame the kernel sends to the native
// CLI, while the top-level system blocks (seeded prompt_snapshot) stay free of
// the harness env. The captured user frame must carry the configured values.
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
	userRaw, uerr := os.ReadFile(filepath.Join(dir, "pids.txt.user"))
	require.NoError(t, uerr)
	var frame struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(userRaw))), &frame))
	require.Equal(t, "user", frame.Type)
	require.Equal(t, "user", frame.Message.Role)
	content := frame.Message.Content
	require.Contains(t, content, "<system-reminder>\n# Environment\n", "env reminder must be a system-reminder in the user turn")
	require.Contains(t, content, " - Timezone: Asia/Shanghai\n")
	require.Contains(t, content, " - Locale: zh-CN\n")
	require.NotContains(t, content, "Working directory", "the CLI emits its own working-directory reminder; the harness must not duplicate it")
	require.NotContains(t, content, "<env>", "legacy top-level style env block must be gone")
	require.Contains(t, content, "what timezone?", "the caller's text must follow the reminder")

}

// G4: persona_env_presets per preset. With official_full off the harness adds
// no user-turn env reminder and does not export the configured TZ; the
// top-level initialize systemPrompt never carries <env> in either mode.
func TestForwardViaCrag_PersonaEnvPresetSwitch(t *testing.T) {
	run := func(t *testing.T, extra string) (userFrame, initFrame, tz string) {
		dir := t.TempDir()
		cli := filepath.Join(dir, "claude-fake")
		require.NoError(t, os.WriteFile(cli, []byte(cragFakeCli), 0o755))
		settings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
		settings = strings.Replace(settings, `"persona_preset":"official_full"`, `"persona_preset":"official_full","timezone":"Asia/Shanghai","locale":"zh-CN"`+extra, 1)
		svc, _ := newSlotForwardTestService(t, settings)
		svc.slotKernel.SetExtraEnv(map[string]string{"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt")})
		t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
		ctx := context.Background()
		body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"messages":[{"role":"user","content":"hello env switch"}]}`
		rec := httptest.NewRecorder()
		_, err := svc.Forward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		u, e1 := os.ReadFile(filepath.Join(dir, "pids.txt.user"))
		require.NoError(t, e1)
		i, e2 := os.ReadFile(filepath.Join(dir, "pids.txt.init"))
		require.NoError(t, e2)
		tzv, e3 := os.ReadFile(filepath.Join(dir, "pids.txt.tz"))
		require.NoError(t, e3)
		// The fake CLI tees the raw frames (JSON-escaped); decode the user
		// frame content so assertions run against the text the native CLI sees.
		var frame struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(string(u))), &frame))
		require.Equal(t, "user", frame.Message.Role)
		var parsedInit struct {
			Request struct {
				SystemPrompt []string `json:"systemPrompt"`
			} `json:"request"`
		}
		require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(strings.Split(strings.TrimSpace(string(i)), "\n")[0])), &parsedInit))
		return frame.Message.Content, strings.Join(parsedInit.Request.SystemPrompt, "\n---\n"), string(tzv)
	}

	t.Run("default official_full renders reminder and exports TZ", func(t *testing.T) {
		user, initMsg, tz := run(t, "")
		require.Contains(t, user, "<system-reminder>\n# Environment\n")
		require.Contains(t, user, " - Timezone: Asia/Shanghai\n")
		require.Contains(t, user, " - Locale: zh-CN\n")
		require.Contains(t, user, "hello env switch")
		require.Equal(t, "Asia/Shanghai", tz)
		require.NotContains(t, initMsg, "<env>")
		require.NotContains(t, initMsg, "<system-reminder>")
	})

	t.Run("persona_env_presets official_full=false disables reminder and TZ", func(t *testing.T) {
		user, initMsg, tz := run(t, `,"persona_env_presets":{"official_full":false}`)
		require.NotContains(t, user, "<system-reminder>")
		require.NotContains(t, user, "Timezone: Asia/Shanghai")
		require.NotContains(t, user, "Locale: zh-CN")
		require.Contains(t, user, "hello env switch")
		require.NotEqual(t, "Asia/Shanghai", tz, "configured TZ must not be exported when the env switch is off")
		require.NotContains(t, initMsg, "<env>")
		require.NotContains(t, initMsg, "<system-reminder>")
	})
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

// G11: the CRAG persona canary reuses the mimic controller's bucket/percent/
// trip state. A CRAG persona candidate replaces persona_preset/custom_blocks
// for accounts in the candidate bucket; accounts outside (or a tripped
// canary) see the stable operator settings; the shared runtime settings are
// never mutated.
func TestForwardViaCrag_PersonaCanaryCandidateAndTrip(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(cragFakeCli), 0o755))
	settings := strings.ReplaceAll(cragForwardSettingsOn, "CLI_PATH", cli)
	svc, _ := newSlotForwardTestService(t, settings)
	svc.slotKernel.SetExtraEnv(map[string]string{"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt")})
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	ctx := context.Background()
	body := `{"model":"claude-opus-4-5","max_tokens":1024,"stream":false,"messages":[{"role":"user","content":"hello canary"}]}`

	// 1) Candidate 100%: account 501 → bucket 1 < 100 → candidate persona used.
	svc.slotKernel.Canary().Configure(`{"persona_preset":"custom","custom_blocks":[{"text":"G11_CANARY_BLOCK_ALPHA"}],"caller_system_policy":"preserve"}`, 100)
	rec := httptest.NewRecorder()
	_, err := svc.Forward(ctx, slotForwardTestContext(rec, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	initRaw, rerr := os.ReadFile(filepath.Join(dir, "pids.txt.init"))
	require.NoError(t, rerr)
	var initFrame struct {
		Request struct {
			SystemPrompt []string `json:"systemPrompt"`
		} `json:"request"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(strings.Split(strings.TrimSpace(string(initRaw)), "\n")[0])), &initFrame))
	require.Contains(t, strings.Join(initFrame.Request.SystemPrompt, "\n---\n"), "G11_CANARY_BLOCK_ALPHA", "CRAg candidate persona blocks must reach initialize.systemPrompt")

	// Runtime settings must not have been mutated by the per-request override.
	runtime := svc.slotKernelSettings(ctx)
	require.NotNil(t, runtime)
	require.NotContains(t, fmt.Sprint(runtime.Crag.CustomBlocks), "G11_CANARY_BLOCK_ALPHA")
	require.Empty(t, runtime.Crag.CallerSystemPolicy, "runtime caller_system_policy must stay unset")
	snap := svc.slotKernel.Canary().Snapshot()
	require.Equal(t, int64(1), snap.CragCandidateRequests)

	// 2) Billing alarm Trip() → CRAG must fall back to the stable operator
	// persona on the next turn (custom block no longer in the initialize frame).
	require.True(t, svc.slotKernel.Canary().Trip("billing_alarm: service_tier=priority"))
	require.NoError(t, os.Remove(filepath.Join(dir, "pids.txt.init")))
	rec2 := httptest.NewRecorder()
	_, err = svc.Forward(ctx, slotForwardTestContext(rec2, ctx), newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	initRaw2, rerr2 := os.ReadFile(filepath.Join(dir, "pids.txt.init"))
	require.NoError(t, rerr2)
	require.NotContains(t, string(initRaw2), "G11_CANARY_BLOCK_ALPHA", "tripped canary must route CRAG back to the stable persona")
	snap2 := svc.slotKernel.Canary().Snapshot()
	require.True(t, snap2.Tripped)
	require.Equal(t, int64(1), snap2.CragStableRequests)
}
