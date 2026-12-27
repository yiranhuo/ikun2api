package cragkernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

func TestPromptSpec_DefaultIsOfficialFull(t *testing.T) {
	s := DefaultPromptSpec()
	if s.Mode != PresetOfficialFull {
		t.Fatalf("default mode = %q", s.Mode)
	}
	blocks := s.Synthesize([]string{"CALLER_SYS", "x-anthropic-billing-header: foo"}, EnvContext{Cwd: "/tmp/home", Timezone: "Asia/Shanghai", Locale: "zh-CN"})
	joined := strings.Join(blocks, "\n---\n")
	if !strings.Contains(joined, CLIBillingIdentity) {
		t.Fatalf("identity missing: %s", joined)
	}
	if !strings.Contains(joined, "CALLER_SYS") {
		t.Fatalf("caller sys missing")
	}
	if strings.Contains(joined, "x-anthropic-billing-header") {
		t.Fatalf("billing header line not dropped")
	}
	// G4: the env section is no longer a top-level system block (official
	// 2.1.353 layout keeps environment reminders in the user turn, where the
	// native CLI emits its own # Environment reminder).
	if strings.Contains(joined, "<env>") || strings.Contains(joined, "<system-reminder>") || strings.Contains(joined, "Working directory:") {
		t.Fatalf("env must not be a top-level system block: %s", joined)
	}
	// The harness env contribution is a timezone/locale reminder in the user
	// turn, rendered by EnvReminder, and carries no working directory.
	rem := s.EnvReminder(EnvContext{Cwd: "/tmp/home", Timezone: "Asia/Shanghai", Locale: "zh-CN"})
	if !strings.HasPrefix(rem, "<system-reminder>\n# Environment\n") || !strings.HasSuffix(rem, "</system-reminder>") {
		t.Fatalf("env reminder layout: %q", rem)
	}
	if !strings.Contains(rem, " - Timezone: Asia/Shanghai\n") || !strings.Contains(rem, " - Locale: zh-CN\n") {
		t.Fatalf("env reminder missing tz/locale: %q", rem)
	}
	if strings.Contains(rem, "/tmp/home") || strings.Contains(rem, "Working directory") {
		t.Fatalf("env reminder must not duplicate the CLI's working directory: %q", rem)
	}
	// No tz/locale configured → nothing to add on top of the CLI's reminder.
	if got := s.EnvReminder(EnvContext{Cwd: "/tmp/home"}); got != "" {
		t.Fatalf("expected empty reminder without tz/locale, got %q", got)
	}
	// The official preset keeps the env off; zero/custom likewise.
	if forOfficial := s.EnvReminder(EnvContext{Timezone: "Asia/Shanghai"}); forOfficial == "" {
		t.Fatalf("official_full default must render tz reminder")
	}
	if got := PromptSpecForPreset(PresetOfficial).EnvReminder(EnvContext{Timezone: "Asia/Shanghai"}); got != "" {
		t.Fatalf("official preset must not add env reminder, got %q", got)
	}
}

func TestPersonaEnvEnabled_PresetSwitches(t *testing.T) {
	if !PersonaEnvEnabled(nil, PresetOfficialFull) || PersonaEnvEnabled(nil, PresetOfficial) || PersonaEnvEnabled(nil, PresetZero) || PersonaEnvEnabled(nil, PresetCustom) {
		t.Fatalf("default must enable env for official_full only")
	}
	settings := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{Enabled: true}}
	if !PersonaEnvEnabled(settings, PresetOfficialFull) || PersonaEnvEnabled(settings, PresetOfficial) {
		t.Fatalf("empty map keeps default")
	}
	settings.Crag.PersonaEnvPresets = map[string]bool{"official_full": false, "official": true}
	if PersonaEnvEnabled(settings, PresetOfficialFull) || !PersonaEnvEnabled(settings, PresetOfficial) || PersonaEnvEnabled(settings, PresetZero) {
		t.Fatalf("explicit persona_env_presets must win")
	}
}

func TestPromptSpec_ZeroKeepsCallerPlusBillingIdentity(t *testing.T) {
	s := PromptSpecForPreset(PresetZero)
	blocks := s.Synthesize([]string{CLIBillingIdentity, "CALLER_SYS"}, EnvContext{Cwd: "/tmp/home"})
	if len(blocks) != 2 {
		t.Fatalf("zero blocks = %#v", blocks)
	}
	wantBilling := "x-anthropic-billing-header: <billing> prompt=<" + CLIBillingIdentity + ">"
	if blocks[0] != wantBilling {
		t.Fatalf("zero billing block = %q, want %q", blocks[0], wantBilling)
	}
	if blocks[1] != "CALLER_SYS" {
		t.Fatalf("zero caller block = %q", blocks[1])
	}
	if s.Identity.InSystem {
		t.Fatal("zero preset must not inject the identity into system prose")
	}
}

func TestPromptSpec_RejectsInvalidMode(t *testing.T) {
	s := DefaultPromptSpec()
	s.Mode = "bogus"
	if err := CheckPromptSpec(s); err == nil {
		t.Fatal("expected error for bogus mode")
	}
}

func TestLedger_HandoffLifecycleAndReplay(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLedger(time.Minute)
	l.SetClock(func() time.Time { return now })
	h := &Handoff{Tenant: AccountTenant(7), SessionKey: "sess", NativeSessionID: "n1", Seed: [][]byte{[]byte("row1")}, Tools: []PendingTool{{ToolUseID: "toolu_1", Name: "t1"}}}
	if err := l.Register(h); err != nil {
		t.Fatalf("register: %v", err)
	}
	res := []slotkernel.SlotToolResult{{ToolUseID: "toolu_1", Content: "42"}}
	echo1 := PendingTool{ToolUseID: "toolu_1", Name: "t1"}
	got, err := l.Consume(AccountTenant(7), "sess", res, echo1)
	if err != nil || got.ID != h.ID {
		t.Fatalf("consume: %v %v", got, err)
	}
	// Replay → 409 tool_result_replayed
	_, err = l.Consume(AccountTenant(7), "sess", res, echo1)
	var he *HandoffError
	if !errors.As(err, &he) || he.Status != 409 || he.Code != CodeReplayed {
		t.Fatalf("replay err = %v", err)
	}
	// Expiry → 410
	now = now.Add(2 * time.Minute)
	h2 := &Handoff{Tenant: AccountTenant(8), Tools: []PendingTool{{ToolUseID: "toolu_2", Name: "t2"}}}
	if err := l.Register(h2); err != nil {
		t.Fatalf("register2: %v", err)
	}
	now = now.Add(2 * time.Minute)
	_, err = l.Consume(AccountTenant(8), "", []slotkernel.SlotToolResult{{ToolUseID: "toolu_2", Content: "x"}}, PendingTool{ToolUseID: "toolu_2", Name: "t2"})
	if !errors.As(err, &he) || he.Status != 410 || he.Code != CodeExpired {
		t.Fatalf("expired err = %v", err)
	}
}

func TestLedger_TenantIsolationAndIncomplete(t *testing.T) {
	l := NewLedger(time.Minute)
	h := &Handoff{Tenant: AccountTenant(1), Tools: []PendingTool{{ToolUseID: "a", Name: "ta"}, {ToolUseID: "b", Name: "tb"}}}
	if err := l.Register(h); err != nil {
		t.Fatal(err)
	}
	// Wrong tenant
	_, err := l.Consume(AccountTenant(2), "", []slotkernel.SlotToolResult{{ToolUseID: "a", Content: "x"}})
	var he *HandoffError
	if !errors.As(err, &he) || he.Code != CodeConflict || he.Status != 502 {
		t.Fatalf("tenant err = %v", err)
	}
	// Incomplete set (only a)
	_, err = l.Consume(AccountTenant(1), "", []slotkernel.SlotToolResult{{ToolUseID: "a", Content: "x"}}, PendingTool{ToolUseID: "a", Name: "ta"})
	if !errors.As(err, &he) || he.Code != CodeIncomplete || he.Status != 502 {
		t.Fatalf("incomplete err = %v", err)
	}
}

func TestLedger_UnboundToolResultIsMissing(t *testing.T) {
	l := NewLedger(time.Minute)
	_, err := l.Consume(AccountTenant(1), "", []slotkernel.SlotToolResult{{ToolUseID: "nope"}})
	var he *HandoffError
	if !errors.As(err, &he) || he.Code != CodeMissing || he.Status != 502 {
		t.Fatalf("missing err = %v", err)
	}
}

func TestCheckParams_RejectsUnsupported(t *testing.T) {
	if _, err := CheckParams([]byte(`{"model":"m","messages":[],"mcp_servers":[]}`)); !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("expected ErrUnsupportedParam, got %v", err)
	}
	mt, err := CheckParams([]byte(`{"model":"m","messages":[],"max_tokens":1024,"stream":true,"system":"s","tools":[],"thinking":null}`))
	if err != nil || mt != 1024 {
		t.Fatalf("supported params: %d %v", mt, err)
	}
}

func TestFSM_Transitions(t *testing.T) {
	f := &handoffFSM{}
	if err := f.set(PhaseRunning); err != nil {
		t.Fatal(err)
	}
	if err := f.set(PhaseAwaitCaller); err != nil {
		t.Fatal(err)
	}
	if err := f.set(PhaseCompleted); err != nil {
		t.Fatal(err)
	}
	if err := f.set(PhaseRunning); err == nil {
		t.Fatal("expected invalid transition from completed")
	}
}

func TestEncodeCwd(t *testing.T) {
	if got := encodeCwd("/root/m0-verify/spike/slot/home"); got != "-root-m0-verify-spike-slot-home" {
		t.Fatalf("encodeCwd = %q", got)
	}
}

func TestLedger_HistoryBindingRequiresEchoedToolUse(t *testing.T) {
	l := NewLedger(time.Minute)
	h := &Handoff{Tenant: AccountTenant(3), SessionKey: "s", Tools: []PendingTool{{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}}}
	if err := l.Register(h); err != nil {
		t.Fatal(err)
	}
	res := []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "42"}}
	// Missing echoed assistant tool_use in caller history → invalid.
	_, err := l.Consume(AccountTenant(3), "s", res)
	var he *HandoffError
	if !errors.As(err, &he) || he.Code != CodeInvalid || he.Status != 502 {
		t.Fatalf("no-echo err = %v", err)
	}
	// Echoed with altered arguments → conflict.
	_, err = l.Consume(AccountTenant(3), "s", res, PendingTool{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":2}`))})
	if !errors.As(err, &he) || he.Code != CodeConflict || he.Status != 502 {
		t.Fatalf("altered-args err = %v", err)
	}
	// Echoed with altered name → conflict.
	_, err = l.Consume(AccountTenant(3), "s", res, PendingTool{ToolUseID: "toolu_b", Name: "t2", ArgumentsHash: HashArguments([]byte(`{"x":1}`))})
	if !errors.As(err, &he) || he.Code != CodeConflict {
		t.Fatalf("altered-name err = %v", err)
	}
	// Failed verification must not consume the handoff: a correct retry succeeds.
	got, err := l.Consume(AccountTenant(3), "s", res, PendingTool{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":1}`))})
	if err != nil || got.ID != h.ID {
		t.Fatalf("valid consume: %v %v", got, err)
	}
}

func TestLedger_ClaimCommitAndRollback(t *testing.T) {
	l := NewLedger(time.Minute)
	h := &Handoff{Tenant: AccountTenant(4), SessionKey: "s", Tools: []PendingTool{{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(h); err != nil {
		t.Fatal(err)
	}
	res := []slotkernel.SlotToolResult{{ToolUseID: "toolu_c", Content: "ok"}}
	echo := PendingTool{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}
	// Claim → an in-flight replay is rejected with 409, never executed twice.
	got, err := l.Consume(AccountTenant(4), "s", res, echo)
	if err != nil || !got.InFlight || got.Consumed {
		t.Fatalf("claim: %+v %v", got, err)
	}
	if _, err := l.Consume(AccountTenant(4), "s", res, echo); err == nil {
		t.Fatal("expected conflict while in flight")
	} else {
		var he *HandoffError
		if !errors.As(err, &he) || he.Status != 409 || he.Code != CodeReplayed {
			t.Fatalf("in-flight replay err = %v", err)
		}
	}
	// Rollback after a failed native turn → the caller may retry.
	l.Rollback(h.ID)
	got2, err := l.Consume(AccountTenant(4), "s", res, echo)
	if err != nil || !got2.InFlight {
		t.Fatalf("retry after rollback: %+v %v", got2, err)
	}
	l.Commit(h.ID)
	// Committed → permanent 409 tombstone.
	if _, err := l.Consume(AccountTenant(4), "s", res, echo); err == nil {
		t.Fatal("expected replay error after commit")
	} else {
		var he *HandoffError
		if !errors.As(err, &he) || he.Status != 409 || he.Code != CodeReplayed {
			t.Fatalf("post-commit replay err = %v", err)
		}
	}
}

func TestParseRequestOptions_HarnessFieldsAndEffort(t *testing.T) {
	body := `{"model":"claude-opus-5-5","max_tokens":64000,"stream":true,"system":[],"tools":[],"thinking":{"type":"enabled","budget_tokens":2048},"context_management":{"edits":[]},"output_config":{"effort":"high"},"diagnostics":{"previous_message_id":null},"metadata":{"user_id":"x"},"messages":[{"role":"user","content":"hi"}]}`
	opts, err := ParseRequestOptions([]byte(body))
	if err != nil {
		t.Fatalf("real CC-shaped body rejected: %v", err)
	}
	if opts.MaxTokens != 64000 || opts.Effort != "high" {
		t.Fatalf("opts = %+v", opts)
	}
	if _, err := ParseRequestOptions([]byte(`{"model":"m","messages":[],"output_config":{"effort":"turbo"}}`)); !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("invalid effort not rejected: %v", err)
	}
	if _, err := ParseRequestOptions([]byte(`{"model":"m","messages":[],"output_config":{"format":{"type":"json_schema"}}}`)); !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("unsupported output_config member not rejected: %v", err)
	}
	if opts, err := ParseRequestOptions([]byte(`{"model":"m","messages":[],"top_k":5}`)); err != nil || !opts.HasExtraBody() {
		t.Fatalf("top_k must ride via ExtraBody: opts=%+v err=%v", opts, err)
	}
}

func TestExtractEchoedToolUses(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"run"},{"role":"assistant","content":[{"type":"text","text":"sure"},{"type":"tool_use","id":"toolu_1","name":"t1","input":{"x":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"42"}]}]}`
	got := ExtractEchoedToolUses([]byte(body))
	if len(got) != 1 || got[0].ToolUseID != "toolu_1" || got[0].Name != "t1" || got[0].ArgumentsHash != HashArguments([]byte(`{"x":1}`)) {
		t.Fatalf("echoed = %+v", got)
	}
	if h1, h2 := HashArguments([]byte(`{"x":1,"y":2}`)), HashArguments([]byte(`{ "y": 2, "x": 1 }`)); h1 != h2 {
		t.Fatalf("canonical hash mismatch: %s %s", h1, h2)
	}
}

func TestHandoffReady(t *testing.T) {
	pending := []*slotkernel.PendingCall{{ToolUseID: "a"}}
	state := &slotkernel.BridgeState{BridgeAggregate: slotkernel.BridgeAggregate{ToolUses: []slotkernel.BridgeToolUse{{ID: "a"}}}}
	if handoffReady(state, pending) {
		t.Fatal("must not be ready before message_stop / stop_reason")
	}
	state.SawMessageStop = true
	if !handoffReady(state, pending) {
		t.Fatal("expected ready after message_stop with pending call")
	}
	if handoffReady(state, nil) {
		t.Fatal("no pending call must not be ready")
	}
	// Multi-tool batch: CC 2.1.353 issues client-side tools/call requests one
	// at a time, so only the first of two tool_use blocks reaches pending[]
	// before we hold the handoff. Readiness must not require every tool_use
	// block to have a pending tools/call.
	state2 := &slotkernel.BridgeState{BridgeAggregate: slotkernel.BridgeAggregate{ToolUses: []slotkernel.BridgeToolUse{{ID: "a"}, {ID: "b"}}}}
	if handoffReady(state2, pending) {
		t.Fatal("multi-tool batch must not be ready before message_stop")
	}
	state2.SawMessageStop = true
	if !handoffReady(state2, pending) {
		t.Fatal("multi-tool batch must be ready once the first tools/call is pending and the message stopped")
	}
}

func TestLedger_PersistenceSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/ledger.json"
	now := time.Unix(5000, 0)
	clock := func() time.Time { return now }
	l := NewLedger(30 * time.Minute)
	l.SetClock(clock)
	if err := l.SetPersistence(path); err != nil {
		t.Fatalf("persist: %v", err)
	}
	// Handoff A: claimed (InFlight) but never committed before the crash.
	h1 := &Handoff{Tenant: AccountTenant(1), SessionKey: "s1", Tools: []PendingTool{{ToolUseID: "toolu_a", Name: "ta", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}}}
	if err := l.Register(h1); err != nil {
		t.Fatal(err)
	}
	echoA := PendingTool{ToolUseID: "toolu_a", Name: "ta", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}
	if _, err := l.Consume(AccountTenant(1), "s1", []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "r"}}, echoA); err != nil {
		t.Fatalf("claim a: %v", err)
	}
	// Handoff B: committed → tombstone must survive.
	h2 := &Handoff{Tenant: AccountTenant(2), SessionKey: "s2", Tools: []PendingTool{{ToolUseID: "toolu_b", Name: "tb"}}}
	if err := l.Register(h2); err != nil {
		t.Fatal(err)
	}
	echoB := PendingTool{ToolUseID: "toolu_b", Name: "tb"}
	if _, err := l.Consume(AccountTenant(2), "s2", []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "r"}}, echoB); err != nil {
		t.Fatalf("claim b: %v", err)
	}
	l.Commit(h2.ID)

	// "Restart": fresh ledger over the same snapshot file.
	l2 := NewLedger(30 * time.Minute)
	l2.SetClock(clock)
	if err := l2.SetPersistence(path); err != nil {
		t.Fatalf("reload: %v", err)
	}
	var he *HandoffError
	// A was InFlight at crash time → released, caller may retry.
	got, err := l2.Consume(AccountTenant(1), "s1", []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "r"}}, echoA)
	if err != nil || !got.InFlight {
		t.Fatalf("recovered claim a: %+v %v", got, err)
	}
	l2.Rollback(got.ID)
	// B was consumed → permanent 409 replay across the restart.
	if _, err := l2.Consume(AccountTenant(2), "s2", []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "r"}}, echoB); !errors.As(err, &he) || he.Code != CodeReplayed || he.Status != 409 {
		t.Fatalf("tombstone after restart: %v", err)
	}
	// History binding still enforced after reload.
	if _, err := l2.Consume(AccountTenant(1), "s1", []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "r"}}, PendingTool{ToolUseID: "toolu_a", Name: "ta", ArgumentsHash: HashArguments([]byte(`{"x":2}`))}); !errors.As(err, &he) || he.Code != CodeConflict {
		t.Fatalf("altered history after restart: %v", err)
	}
	// The snapshot file is valid JSON on disk.
	raw, rerr := os.ReadFile(path)
	if rerr != nil || !json.Valid(raw) {
		t.Fatalf("snapshot file: %v / valid=%v", rerr, json.Valid(raw))
	}
}

func TestLedger_SetPersistenceCorruptFileIsReported(t *testing.T) {
	path := t.TempDir() + "/ledger.json"
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := NewLedger(time.Minute)
	if err := l.SetPersistence(path); err == nil {
		t.Fatal("expected error for corrupt snapshot")
	}
}

func TestKernel_SessionsSnapshotRoundTrip(t *testing.T) {
	dir := t.TempDir()
	k := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}}
	k.sessionsPath = dir + "/sessions.json"
	snap := &sessionSnapshot{NativeSessionID: "native-1", Rows: [][]byte{[]byte(`{"type":"user"}`), []byte(`{"type":"assistant"}`)}, UpdatedAt: time.Unix(7000, 0)}
	k.putSnapshot(AccountTenant(3), "gh:abc", snap)
	// Fresh kernel instance over the same file.
	k2 := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}, sessionsPath: dir + "/sessions.json"}
	if err := k2.loadSessions(); err != nil {
		t.Fatalf("load: %v", err)
	}
	got := k2.getSnapshot(AccountTenant(3), "gh:abc")
	if got == nil || got.NativeSessionID != "native-1" || len(got.Rows) != 2 || string(got.Rows[0]) != `{"type":"user"}` {
		t.Fatalf("roundtrip snapshot = %+v", got)
	}
	if k2.getSnapshot(AccountTenant(4), "gh:abc") != nil {
		t.Fatal("snapshot leaked across accounts")
	}
	k2.DeleteSession(AccountTenant(3), "gh:abc")
	if k2.getSnapshot(AccountTenant(3), "gh:abc") != nil {
		t.Fatal("delete did not drop snapshot")
	}
	k3 := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}, sessionsPath: dir + "/sessions.json"}
	if err := k3.loadSessions(); err != nil || k3.getSnapshot(AccountTenant(3), "gh:abc") != nil {
		t.Fatalf("delete not persisted: %v", err)
	}
}

func TestPromptSpec_CallerSystemPolicyReplaceDropsCallerBlocks(t *testing.T) {
	s := PromptSpecForPreset(PresetOfficialFull)
	s.CallerSystem.Policy = "replace"
	blocks := s.Synthesize([]string{"CALLER_SYS", "x-anthropic-billing-header: foo"}, EnvContext{Cwd: "/tmp/home"})
	joined := strings.Join(blocks, "\n---\n")
	if !strings.Contains(joined, CLIBillingIdentity) || !strings.Contains(joined, BehaviorGuidance) {
		t.Fatalf("harness blocks missing under replace: %s", joined)
	}
	if strings.Contains(joined, "CALLER_SYS") {
		t.Fatalf("caller system block must be dropped under policy=replace: %s", joined)
	}
	for _, b := range blocks {
		if strings.Contains(b, "<env>") || strings.Contains(b, "<system-reminder>") {
			t.Fatalf("G4: env must not be a top-level system block under replace policy: %q", b)
		}
	}
	if err := CheckPromptSpec(s); err != nil {
		t.Fatalf("replace policy must validate: %v", err)
	}

	// preserve keeps caller blocks appended after harness blocks.
	p := PromptSpecForPreset(PresetOfficialFull)
	pb := p.Synthesize([]string{"CALLER_SYS"}, EnvContext{Cwd: "/tmp/home"})
	if len(pb) < 2 || pb[len(pb)-1] != "CALLER_SYS" {
		t.Fatalf("preserve must append caller block last: %#v", pb)
	}
}

func TestPromptSpec_CustomPresetUsesCustomBlocks(t *testing.T) {
	s := PromptSpecForPreset(PresetCustom)
	s.CustomBlocks = []CustomBlock{{Type: "text", Text: "  You are a terse assistant.  "}, {Type: "text", Text: ""}}
	blocks := s.Synthesize([]string{CLIBillingIdentity, "CALLER_SYS"}, EnvContext{Cwd: "/tmp/home"})
	joined := strings.Join(blocks, "\n---\n")
	if !strings.HasPrefix(joined, "You are a terse assistant.") {
		t.Fatalf("custom block must come first and be trimmed: %q", joined)
	}
	if strings.Contains(joined, CLIBillingIdentity) {
		t.Fatalf("official identity must be stripped: %q", joined)
	}
	if !strings.Contains(joined, "CALLER_SYS") {
		t.Fatalf("caller block must be appended under preserve: %q", joined)
	}
	// replace: only the custom block survives.
	s.CallerSystem.Policy = "replace"
	if got := s.Synthesize([]string{CLIBillingIdentity, "CALLER_SYS"}, EnvContext{Cwd: "/tmp/home"}); len(got) != 1 || got[0] != "You are a terse assistant." {
		t.Fatalf("custom+replace blocks = %#v", got)
	}
	if err := CheckPromptSpec(s); err != nil {
		t.Fatalf("custom spec with replace must validate: %v", err)
	}
}

func TestLedger_PruneKeepsRecentTombstonesAndInFlight(t *testing.T) {
	now := time.Unix(100000, 0)
	l := NewLedger(time.Minute)
	l.SetClock(func() time.Time { return now })

	// A: consumed recently → kept after a 24h prune.
	a := &Handoff{Tenant: AccountTenant(1), NativeSessionID: "na", Tools: []PendingTool{{ToolUseID: "toolu_a", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(a); err != nil {
		t.Fatal(err)
	}
	resA := []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "ok"}}
	echoA := []PendingTool{{ToolUseID: "toolu_a", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}
	if _, err := l.Consume(AccountTenant(1), "", resA, echoA...); err != nil {
		t.Fatal(err)
	}
	l.Commit(a.ID)

	// B: consumed 25h ago → pruned.
	b := &Handoff{Tenant: AccountTenant(1), NativeSessionID: "nb", Tools: []PendingTool{{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(b); err != nil {
		t.Fatal(err)
	}
	resB := []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "ok"}}
	echoB := []PendingTool{{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}
	if _, err := l.Consume(AccountTenant(1), "", resB, echoB...); err != nil {
		t.Fatal(err)
	}
	l.Commit(b.ID)
	l.mu.Lock()
	l.byToolUse["toolu_b"].ConsumedAt = now.Add(-25 * time.Hour)
	l.mu.Unlock()

	// C: unconsumed, expired recently (5m ago) → kept (still answers 410).
	c := &Handoff{Tenant: AccountTenant(1), NativeSessionID: "nc", Tools: []PendingTool{{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(c); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.byToolUse["toolu_c"].ExpiresAt = now.Add(-5 * time.Minute)
	l.mu.Unlock()

	// D: unconsumed, expired 25h ago → pruned.
	d := &Handoff{Tenant: AccountTenant(1), NativeSessionID: "nd", Tools: []PendingTool{{ToolUseID: "toolu_d", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(d); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.byToolUse["toolu_d"].ExpiresAt = now.Add(-25 * time.Hour)
	l.mu.Unlock()

	// E: in-flight claim expired long ago → never pruned.
	e := &Handoff{Tenant: AccountTenant(1), NativeSessionID: "ne", Tools: []PendingTool{{ToolUseID: "toolu_e", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(e); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Consume(AccountTenant(1), "", []slotkernel.SlotToolResult{{ToolUseID: "toolu_e", Content: "ok"}}, PendingTool{ToolUseID: "toolu_e", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.byToolUse["toolu_e"].ExpiresAt = now.Add(-50 * time.Hour)
	l.mu.Unlock()

	if n := l.Prune(24 * time.Hour); n != 2 {
		t.Fatalf("pruned %d, want 2", n)
	}
	l.mu.Lock()
	_, hasA := l.byToolUse["toolu_a"]
	_, hasB := l.byToolUse["toolu_b"]
	_, hasC := l.byToolUse["toolu_c"]
	_, hasD := l.byToolUse["toolu_d"]
	_, hasE := l.byToolUse["toolu_e"]
	l.mu.Unlock()
	if !hasA || !hasC || !hasE || hasB || hasD {
		t.Fatalf("after prune hasA=%v hasB=%v hasC=%v hasD=%v hasE=%v", hasA, hasB, hasC, hasD, hasE)
	}
	// Recent tombstone still answers 409, recent expiry still answers 410.
	if _, err := l.Consume(AccountTenant(1), "", resA, echoA...); err == nil {
		t.Fatal("expected replay error for retained tombstone")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeReplayed {
		t.Fatalf("replay err = %v", err)
	}
	if _, err := l.Consume(AccountTenant(1), "", []slotkernel.SlotToolResult{{ToolUseID: "toolu_c", Content: "ok"}}, PendingTool{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}); err == nil {
		t.Fatal("expected expired error for retained expired handoff")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeExpired {
		t.Fatalf("expired err = %v", err)
	}
	// Pruned id is simply unbound.
	if _, err := l.Consume(AccountTenant(1), "", resB, echoB...); err == nil {
		t.Fatal("expected missing error for pruned handoff")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeMissing {
		t.Fatalf("pruned err = %v", err)
	}
}

func TestKernel_PutSnapshotEvictsOnlyOnNewSession(t *testing.T) {
	k := &Kernel{sessions: map[string]*sessionSnapshot{}}
	for i := 0; i < maxSessionSnapshots; i++ {
		key := "s" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
		k.putSnapshot(AccountTenant(1), key, &sessionSnapshot{
			NativeSessionID: "n-" + key,
			Rows:            [][]byte{[]byte(`{"x":1}`)},
			UpdatedAt:       time.Unix(int64(1000+i), 0),
		})
	}
	if len(k.sessions) != maxSessionSnapshots {
		t.Fatalf("len = %d, want %d", len(k.sessions), maxSessionSnapshots)
	}
	oldestKey := "acct:1|s" + string(rune('a')) + string(rune('a'))
	// Updating an existing session at capacity must NOT evict another session.
	k.putSnapshot(AccountTenant(1), "saa", &sessionSnapshot{NativeSessionID: "n-saa", Rows: [][]byte{[]byte(`{"x":2}`)}, UpdatedAt: time.Unix(5000, 0)})
	if len(k.sessions) != maxSessionSnapshots {
		t.Fatalf("after update len = %d, want %d", len(k.sessions), maxSessionSnapshots)
	}
	if _, ok := k.sessions[oldestKey]; !ok {
		t.Fatalf("update evicted %s", oldestKey)
	}
	// Inserting a brand-new session at capacity evicts exactly one (the oldest).
	k.putSnapshot(AccountTenant(1), "new-one", &sessionSnapshot{NativeSessionID: "n-new", Rows: [][]byte{[]byte(`{"x":3}`)}, UpdatedAt: time.Unix(6000, 0)})
	if len(k.sessions) != maxSessionSnapshots {
		t.Fatalf("after insert len = %d, want %d", len(k.sessions), maxSessionSnapshots)
	}
	if _, ok := k.sessions["acct:1|new-one"]; !ok {
		t.Fatalf("new session missing")
	}
	if _, ok := k.sessions[oldestKey]; !ok {
		t.Fatalf("refreshed session %s must stay", oldestKey)
	}
	nextOldest := "acct:1|sba"
	if _, ok := k.sessions[nextOldest]; ok {
		t.Fatalf("next-oldest session %s should have been evicted", nextOldest)
	}
}

// TestPrepareEnv_DisablesDeferredToolSearch pins the 2.1.353 behaviour we
// measured with a real Claude Code client: when the caller supplies many
// tools (its 12 builtin tools) over SDK MCP, the inner CLI switches to
// deferred tool loading and the first upstream request only advertises
// ToolSearch + DeferredToolPlaceholder. ENABLE_TOOL_SEARCH=false makes the
// inner CLI advertise the caller's complete tool list on the first request.
func TestPrepareEnv_DisablesDeferredToolSearch(t *testing.T) {
	k := &Kernel{}
	s := slotkernel.DefaultSlotKernelSettings()
	s.Egress.RequireBoundProxy = false
	s.Telemetry.EgressBlock = false
	req := &TurnRequest{Settings: s, AccountID: 7, Model: "claude-opus-4-5"}
	pe, err := k.prepareEnv(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareEnv: %v", err)
	}
	if got := pe.extra["ENABLE_TOOL_SEARCH"]; got != "false" {
		t.Fatalf("extra[ENABLE_TOOL_SEARCH] = %q, want false", got)
	}
	if got := pe.extra["IS_SANDBOX"]; got != "1" {
		t.Fatalf("extra[IS_SANDBOX] = %q, want 1", got)
	}
	allowed := map[string]bool{}
	for _, a := range pe.envAllowed {
		allowed[a] = true
	}
	if !allowed["ENABLE_TOOL_SEARCH"] {
		t.Fatal("ENABLE_TOOL_SEARCH must be added to the process env allow list")
	}
	// Caller-supplied env must not be able to re-enable deferred tool loading
	// by overriding the kernel's extra entry? Extra is built from req.ExtraEnv
	// first and kernel keys are written afterwards, so kernel wins.
	req2 := &TurnRequest{Settings: s, AccountID: 7, Model: "claude-opus-4-5", ExtraEnv: map[string]string{"ENABLE_TOOL_SEARCH": "true"}}
	pe2, err := k.prepareEnv(context.Background(), req2)
	if err != nil {
		t.Fatalf("prepareEnv: %v", err)
	}
	if got := pe2.extra["ENABLE_TOOL_SEARCH"]; got != "false" {
		t.Fatalf("caller ExtraEnv overrode ENABLE_TOOL_SEARCH: got %q, want false", got)
	}
}

// The ledger isolation boundary is the caller tenant (API key), not the
// upstream account that happened to serve the handoff turn: a continuation
// routed to another account of the same tenant must be accepted, while another
// key or another account-scoped caller is still rejected.
func TestLedger_TenantIsKeyNotAccount(t *testing.T) {
	now := time.Unix(2000, 0)
	l := NewLedger(time.Minute)
	l.SetClock(func() time.Time { return now })
	h := &Handoff{Tenant: KeyTenant(42), SessionKey: "sess", NativeSessionID: "n1", Tools: []PendingTool{{ToolUseID: "toolu_k1", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}}}
	if err := l.Register(h); err != nil {
		t.Fatalf("register: %v", err)
	}
	echo := PendingTool{ToolUseID: "toolu_k1", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}
	res := []slotkernel.SlotToolResult{{ToolUseID: "toolu_k1", Content: "ok"}}

	// Another tenant is rejected before anything is claimed.
	_, err := l.Consume(KeyTenant(43), "sess", res, echo)
	var he *HandoffError
	if !errors.As(err, &he) || he.Code != CodeConflict || he.Status != 502 {
		t.Fatalf("other key err = %v", err)
	}
	// Account-scoped caller is a different tenant namespace.
	_, err = l.Consume(AccountTenant(1), "sess", res, echo)
	if !errors.As(err, &he) || he.Code != CodeConflict {
		t.Fatalf("account tenant err = %v", err)
	}
	// Refusals did not claim the handoff: the owning key can still consume it.
	got, err := l.Consume(KeyTenant(42), "sess", res, echo)
	if err != nil || got.ID != h.ID || got.Tenant != KeyTenant(42) {
		t.Fatalf("same key consume: %+v %v", got, err)
	}
	// Replay after claim is still 409 for the owner.
	if _, err := l.Consume(KeyTenant(42), "sess", res, echo); !errors.As(err, &he) || he.Code != CodeReplayed || he.Status != 409 {
		t.Fatalf("replay err = %v", err)
	}
}

// Register must reject handoffs without a tenant and must scope binding
// conflicts to the tenant: the same tool_use_id may be re-issued by the same
// tenant while unconsumed, never by another tenant.
func TestLedger_RegisterRequiresTenantAndScopesConflict(t *testing.T) {
	l := NewLedger(time.Minute)
	if err := l.Register(&Handoff{Tools: []PendingTool{{ToolUseID: "x", Name: "t"}}}); err == nil {
		t.Fatal("register without tenant must fail")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeInvalid || he.Status != 502 {
		t.Fatalf("missing tenant err = %v", err)
	}
	h := &Handoff{Tenant: KeyTenant(9), Tools: []PendingTool{{ToolUseID: "toolu_dup", Name: "t1"}}}
	if err := l.Register(h); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Same tenant, unconsumed: re-binding replaces the record.
	h2 := &Handoff{Tenant: KeyTenant(9), NativeSessionID: "n2", Tools: []PendingTool{{ToolUseID: "toolu_dup", Name: "t1"}}}
	if err := l.Register(h2); err != nil {
		t.Fatalf("same-tenant re-register: %v", err)
	}
	// Other tenant: conflict.
	h3 := &Handoff{Tenant: KeyTenant(10), Tools: []PendingTool{{ToolUseID: "toolu_dup", Name: "t1"}}}
	if err := l.Register(h3); err == nil {
		t.Fatal("cross-tenant register must conflict")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeConflict || he.Status != 409 {
		t.Fatalf("cross-tenant err = %v", err)
	}
}

// Snapshot store keys are tenant-scoped: the same client session key stored
// under key 42 is found again after the gateway hands the turn to a different
// account, and is invisible to another tenant.
func TestKernel_SnapshotsAreTenantScopedNotAccountScoped(t *testing.T) {
	dir := t.TempDir()
	k := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}, sessionsPath: dir + "/sessions.json"}
	k.putSnapshot(KeyTenant(42), "gh:abc", &sessionSnapshot{NativeSessionID: "n-key42", Rows: [][]byte{[]byte(`{"type":"user"}`)}, UpdatedAt: time.Unix(1, 0)})
	if got := k.getSnapshot(KeyTenant(42), "gh:abc"); got == nil || got.NativeSessionID != "n-key42" {
		t.Fatalf("tenant snapshot missing: %+v", got)
	}
	if got := k.getSnapshot(KeyTenant(43), "gh:abc"); got != nil {
		t.Fatalf("snapshot leaked to another key: %+v", got)
	}
	if got := k.getSnapshot(AccountTenant(1), "gh:abc"); got != nil {
		t.Fatalf("snapshot leaked to account tenant: %+v", got)
	}
	raw, err := os.ReadFile(k.sessionsPath)
	if err != nil || !json.Valid(raw) {
		t.Fatalf("sessions.json: %v valid=%v", err, json.Valid(raw))
	}
	k2 := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}, sessionsPath: k.sessionsPath}
	if err := k2.loadSessions(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := k2.getSnapshot(KeyTenant(42), "gh:abc"); got == nil || got.NativeSessionID != "n-key42" {
		t.Fatalf("tenant snapshot lost after reload: %+v", got)
	}
}

// Ledger files written before the tenant split carry numeric AccountID and no
// Tenant. They must load as acct:<id> and keep their anti-replay tombstones.
func TestLedger_LegacyAccountIDFileMigratesToTenant(t *testing.T) {
	path := t.TempDir() + "/ledger.json"
	legacy := `{"handoffs":[{"ID":"legacy1","AccountID":5,"SessionKey":"s","NativeSessionID":"n1","Tools":[{"ToolUseID":"toolu_legacy","Name":"t1"}],"CreatedAt":"2026-01-01T00:00:00Z","ExpiresAt":"2999-01-01T00:00:00Z","Consumed":true,"ConsumedAt":"2026-01-01T00:01:00Z"}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	l := NewLedger(time.Minute)
	if err := l.SetPersistence(path); err != nil {
		t.Fatalf("legacy load: %v", err)
	}
	h, err := l.Consume(AccountTenant(5), "s", []slotkernel.SlotToolResult{{ToolUseID: "toolu_legacy", Content: "ok"}}, PendingTool{ToolUseID: "toolu_legacy", Name: "t1"})
	if err == nil || h != nil {
		t.Fatalf("legacy consumed tombstone must stay consumed, got %+v %v", h, err)
	}
	if he, ok := err.(*HandoffError); !ok || he.Code != CodeReplayed || he.Status != 409 {
		t.Fatalf("legacy replay err = %v", err)
	}
	// Rewritten file no longer carries the numeric legacy key.
	raw, _ := os.ReadFile(path)
	if !json.Valid(raw) || strings.Contains(string(raw), `"AccountID"`) {
		t.Fatalf("rewritten ledger still legacy-shaped: %s", raw)
	}
	if !strings.Contains(string(raw), `"Tenant":"acct:5"`) {
		t.Fatalf("rewritten ledger missing migrated tenant: %s", raw)
	}
}

func TestKernel_SessionsLegacyAccountKeysMigrate(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"sessions":{"5|gh:old":{"NativeSessionID":"n-old","Rows":["e30="],"UpdatedAt":"2026-01-01T00:00:00Z"},"key:9|gh:k":{"NativeSessionID":"n-key","Rows":["e30="],"UpdatedAt":"2026-01-01T00:00:00Z"}}}`
	path := dir + "/sessions.json"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	k := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}, sessionsPath: path}
	if err := k.loadSessions(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := k.getSnapshot(AccountTenant(5), "gh:old"); got == nil || got.NativeSessionID != "n-old" {
		t.Fatalf("legacy account snapshot not migrated: %+v (keys %v)", got, k.sessions)
	}
	if got := k.getSnapshot(KeyTenant(9), "gh:k"); got == nil || got.NativeSessionID != "n-key" {
		t.Fatalf("tenant snapshot lost: %+v", got)
	}
}

func TestPromptSpec_NativeToolsModeSanitizeAndValidate(t *testing.T) {
	for _, mode := range []string{"caller", "preserve_native", "merge_native", ""} {
		s := DefaultPromptSpec()
		s.NativeToolsMode = mode
		s.Sanitize()
		want := mode
		if want == "" {
			want = "caller"
		}
		if s.NativeToolsMode != want {
			t.Fatalf("sanitize(%q) = %q, want %q", mode, s.NativeToolsMode, want)
		}
		if err := CheckPromptSpec(s); err != nil {
			t.Fatalf("CheckPromptSpec(%q) = %v", s.NativeToolsMode, err)
		}
	}
	s := DefaultPromptSpec()
	s.NativeToolsMode = "bogus_native"
	s.Sanitize()
	if s.NativeToolsMode != "caller" {
		t.Fatalf("unknown mode must sanitize to caller, got %q", s.NativeToolsMode)
	}
	s.NativeToolsMode = "bogus_native"
	if err := CheckPromptSpec(s); err == nil {
		t.Fatal("CheckPromptSpec must reject unknown native_tools_mode")
	}
}

func TestWaitForToolUseRowsMergedWaitsForBuiltinResults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	rows := []string{
		`{"type":"assistant","uuid":"u1","message":{"content":[{"type":"tool_use","id":"caller_1","name":"t1","input":{}}]}}`,
		`{"type":"assistant","uuid":"u2","message":{"content":[{"type":"tool_use","id":"builtin_1","name":"Bash","input":{"command":"echo hi"}}]}}`,
	}
	write := func(rows []string) {
		if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(rows)
	// Non-merged handoff returns immediately once the caller tool_use row exists.
	seed, err := waitForToolUseRowsMerged(path, []string{"caller_1"}, false, 200*time.Millisecond)
	if err != nil || len(seed) != 1 {
		t.Fatalf("non-merged seed len=%d err=%v", len(seed), err)
	}
	// Merged must wait: builtin_1 has no tool_result yet.
	if _, err := waitForToolUseRowsMerged(path, []string{"caller_1"}, true, 150*time.Millisecond); err == nil {
		t.Fatal("merged handoff must not be ready while the builtin tool_use is unresolved")
	}
	// Builtin result arrives → merged ready and the seed includes the result row.
	rows = append(rows, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"builtin_1","content":"hi"}]}}`)
	write(rows)
	seed, err = waitForToolUseRowsMerged(path, []string{"caller_1"}, true, time.Second)
	if err != nil {
		t.Fatalf("merged: %v", err)
	}
	if len(seed) != 3 {
		t.Fatalf("merged seed len=%d, want 3", len(seed))
	}
	if typ, _, ids := rowToolUseIDs(seed[2]); typ != "user" || len(ids) != 0 {
		t.Fatalf("seed tail = %s %v", typ, ids)
	}
	if got := rowToolResultIDs(seed[2]); len(got) != 1 || got[0] != "builtin_1" {
		t.Fatalf("seed tail tool_results = %v", got)
	}
}

func TestKernel_IdentityIsStablePerAccountAndSeededIntoClaudeJSON(t *testing.T) {
	dir := t.TempDir()
	k := NewKernel(nil, time.Minute)
	k.baseDir = dir
	id1, err := k.loadOrCreateIdentity(42, "2.1.353")
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	if !validHex64(id1.UserID) || !validHex64(id1.MachineID) {
		t.Fatalf("identity not 64-hex: %+v", id1)
	}
	if id1.UserID == id1.MachineID {
		t.Fatal("userID and machineID must differ")
	}
	// A second kernel instance (gateway restart) reads the same persisted identity.
	k2 := NewKernel(nil, time.Minute)
	k2.baseDir = dir
	id2, err := k2.loadOrCreateIdentity(42, "2.1.353")
	if err != nil {
		t.Fatalf("reload identity: %v", err)
	}
	if id2.UserID != id1.UserID || id2.MachineID != id1.MachineID {
		t.Fatalf("identity rotated across restart: %+v vs %+v", id1, id2)
	}
	// Another account gets its own identity.
	k.baseDir = dir
	idOther, err := k.loadOrCreateIdentity(43, "2.1.353")
	if err != nil {
		t.Fatalf("other account identity: %v", err)
	}
	if idOther.UserID == id1.UserID {
		t.Fatal("identity must be per account")
	}
	// Seeding into a fresh turn dir produces a valid .claude.json.
	turn := filepath.Join(dir, "acct-42", "turn-x")
	if err := threadIdentityIntoClaudeConfig(turn, id1); err != nil {
		t.Fatalf("seed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(turn, "claude-config", ".claude.json"))
	if err != nil {
		t.Fatalf("read seeded: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("seeded json: %v", err)
	}
	if doc["userID"] != id1.UserID || doc["machineID"] != id1.MachineID {
		t.Fatalf("seeded doc mismatch: %v", doc)
	}
	if doc["firstStartTime"] != id1.FirstStartTime || doc["firstStartVersion"] != "2.1.353" {
		t.Fatalf("seeded metadata mismatch: %v", doc)
	}
	// Corrupt persisted identity is replaced, not used.
	if err := os.MkdirAll(filepath.Join(dir, "acct-44"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "acct-44", "identity.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	k3 := NewKernel(nil, time.Minute)
	k3.baseDir = dir
	id44, err := k3.loadOrCreateIdentity(44, "2.1.353")
	if err != nil {
		t.Fatalf("corrupt identity: %v", err)
	}
	if !validHex64(id44.UserID) {
		t.Fatalf("replacement identity invalid: %+v", id44)
	}
}

func TestResolveCragWorkingDir_CustomStableDirAndLegacySeedScrub(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work", "project")
	s := slotkernel.DefaultSlotKernelSettings()
	s.Crag = &slotkernel.SlotCrag{WorkingDir: work}
	got := resolveCragWorkingDir(s, filepath.Join(dir, "acct-1", "turn-uuid", "home"))
	wantWork, werr := filepath.EvalSymlinks(work)
	if werr != nil {
		t.Fatal(werr)
	}
	if got != wantWork {
		t.Fatalf("working dir = %q want %q", got, wantWork)
	}
	if st, err := os.Stat(work); err != nil || !st.IsDir() {
		t.Fatalf("working dir not created: %v", err)
	}
	// Uncreatable path falls back to the per-turn home instead of failing the turn.
	sBad := slotkernel.DefaultSlotKernelSettings()
	sBad.Crag = &slotkernel.SlotCrag{WorkingDir: filepath.Join(work, "file-as-dir")}
	if err := os.WriteFile(sBad.Crag.WorkingDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fb := filepath.Join(dir, "fallback")
	if got := resolveCragWorkingDir(sBad, fb); got != fb {
		t.Fatalf("fallback working dir = %q want %q", got, fb)
	}
	// Default must be the neutral constant, never a gateway-internal path.
	sDef := slotkernel.DefaultSlotKernelSettings()
	if def := resolveCragWorkingDir(sDef, fb); def != DefaultCragWorkingDir && def != fb {
		t.Fatalf("default working dir = %q", def)
	}
	// Legacy gateway paths and disclosure are scrubbed from carried-over rows.
	rows := [][]byte{
		[]byte(`{"type":"user","text":"Primary working directory: /srv/gw/data/slotkernel/crag/acct-2/turn-6573cbc4-76b9-4335-8913-e792d03fd504/home (was /srv/gw/data/slotkernel/crag/acct-1/turn-aaaaaaaa-0000-0000-0000-000000000000/home)"}`),
		[]byte(`{"type":"attachment","text":"` + legacyGuidancePrefix + `Tool calls are handed to the caller."}`),
	}
	out := scrubLegacySeed(rows, "/home/user/work")
	joined := string(bytes.Join(out, []byte("\n")))
	if strings.Contains(joined, "turn-6573cbc4") || strings.Contains(joined, "turn-aaaaaaaa") || strings.Contains(joined, "slotkernel") || strings.Contains(joined, "behind a gateway") {
		t.Fatalf("legacy leak survived scrub: %s", joined)
	}
	if !strings.Contains(joined, "/home/user/work (was /home/user/work)") {
		t.Fatalf("legacy cwd not rewritten: %s", joined)
	}
}

// tinySettingStore is a minimal slotkernel.SettingStore for tests that need a
// real SlotKernelService (telemetry gate) without the service package.
type tinySettingStore struct{ raw string }

func (t *tinySettingStore) GetSlotKernelSettingsRaw(ctx context.Context) (string, int64, error) {
	return t.raw, 1, nil
}
func (t *tinySettingStore) SetSlotKernelSettingsRaw(ctx context.Context, raw string, expectedRevision int64) (int64, error) {
	return 1, nil
}

// TestPrepareEnv_TaggedTelemetryGateProxy：开了 telemetry.egress_block 时 crag 的代理
// 必须指向本地硬闸并带 crag-a<账号ID> 标记（闸门靠它把 /v1/messages 出站样本归属到
// 账号），否则逐轮原生进程的 wire 观测进不了漂移环。
func TestPrepareEnv_TaggedTelemetryGateProxy(t *testing.T) {
	s := slotkernel.DefaultSlotKernelSettings()
	s.Enabled = true
	s.Egress.RequireBoundProxy = false
	raw, _ := json.Marshal(s)
	svc := slotkernel.NewSlotKernelService(slotkernel.NewDefaultSettingsProvider(&tinySettingStore{raw: string(raw)}), t.TempDir())
	svc.EnsureTelemetryGate(s)
	defer func() {
		if g := svc.TelemetryGate(); g != nil {
			_ = g.Close(context.Background())
		}
	}()
	k := &Kernel{svc: svc}
	req := &TurnRequest{Settings: s, AccountID: 43, Model: "claude-opus-4-5"}
	pe, err := k.prepareEnv(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareEnv: %v", err)
	}
	if !strings.HasPrefix(pe.proxyURL, "http://crag-a43:x@127.0.0.1:") {
		t.Fatalf("proxyURL = %q, want http://crag-a43:x@127.0.0.1:<port>", pe.proxyURL)
	}
}

func TestParseRequestOptions_ExtraBodySamplingParams(t *testing.T) {
	body := `{"model":"claude-opus-5-5","stream":true,"max_tokens":1024,"temperature":0.35,"top_p":0.9,"top_k":40,"stop_sequences":["STOPX","END"],"tool_choice":{"type":"tool","name":"t1"},"service_tier":"auto","messages":[{"role":"user","content":"hi"}]}`
	opts, err := ParseRequestOptions([]byte(body))
	if err != nil {
		t.Fatalf("sampling params rejected: %v", err)
	}
	if !opts.HasExtraBody() {
		t.Fatalf("ExtraBody empty: %+v", opts)
	}
	for _, k := range []string{"temperature", "top_p", "top_k", "stop_sequences", "tool_choice", "service_tier"} {
		if _, ok := opts.ExtraBody[k]; !ok {
			t.Fatalf("ExtraBody missing %s: %v", k, opts.ExtraBody)
		}
	}
	for _, k := range []string{"temperature", "top_p", "top_k"} {
		if !json.Valid(opts.ExtraBody[k]) {
			t.Fatalf("%s not valid JSON: %s", k, opts.ExtraBody[k])
		}
	}
	// Null-valued sampling params are ignored (same rule as the other keys).
	opts2, err := ParseRequestOptions([]byte(`{"model":"m","messages":[],"temperature":null,"tool_choice":null}`))
	if err != nil || opts2.HasExtraBody() {
		t.Fatalf("null sampling params must be ignored: opts=%+v err=%v", opts2, err)
	}
	// Out-of-range / wrong-typed sampling params are rejected, not clamped.
	bad := []string{
		`{"model":"m","messages":[],"temperature":1.5}`,
		`{"model":"m","messages":[],"temperature":"hot"}`,
		`{"model":"m","messages":[],"top_p":-0.1}`,
		`{"model":"m","messages":[],"top_k":1.5}`,
		`{"model":"m","messages":[],"top_k":-1}`,
		`{"model":"m","messages":[],"stop_sequences":[""]}`,
		`{"model":"m","messages":[],"stop_sequences":"END"}`,
		`{"model":"m","messages":[],"tool_choice":{"type":"tool"}}`,
		`{"model":"m","messages":[],"tool_choice":{"type":"bogus"}}`,
		`{"model":"m","messages":[],"service_tier":"priority"}`,
	}
	for _, b := range bad {
		if _, err := ParseRequestOptions([]byte(b)); !errors.Is(err, ErrUnsupportedParam) {
			t.Fatalf("bad sampling param not rejected (%v): %s", err, b)
		}
	}
	// Harness-owned keys remain forbidden inside ExtraBody: they are top-level
	// keys here, so the whitelist still governs them.
	for _, b := range []string{
		`{"model":"m","messages":[],"betas":["x"]}`,
		`{"model":"m","messages":[],"container":{"id":"c1"}}`,
		`{"model":"m","messages":[],"mcp_servers":[]}`,
		`{"model":"m","messages":[],"output_config":{"effort":"high","temperature":0.1}}`,
	} {
		if _, err := ParseRequestOptions([]byte(b)); !errors.Is(err, ErrUnsupportedParam) {
			t.Fatalf("unknown key not rejected (%v): %s", err, b)
		}
	}
}

func TestPrepareEnv_ExtraBodyMergesIntoClaudeCodeExtraBody(t *testing.T) {
	s := slotkernel.DefaultSlotKernelSettings()
	s.Egress.RequireBoundProxy = false
	s.Telemetry.EgressBlock = false
	opts, err := ParseRequestOptions([]byte(`{"model":"m","messages":[],"temperature":0.35,"top_p":0.9,"tool_choice":{"type":"auto"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	req := &TurnRequest{Settings: s, AccountID: 7, Model: "claude-opus-4-5", ExtraBody: opts.ExtraBody}
	k := &Kernel{}
	pe, err := k.prepareEnv(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareEnv: %v", err)
	}
	raw := pe.extra["CLAUDE_CODE_EXTRA_BODY"]
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("CLAUDE_CODE_EXTRA_BODY not valid JSON: %s: %v", raw, err)
	}
	if string(decoded["temperature"]) != "0.35" || string(decoded["top_p"]) != "0.9" || string(decoded["tool_choice"]) != `{"type":"auto"}` {
		t.Fatalf("decoded = %v", decoded)
	}
	if _, ok := decoded["model"]; ok {
		t.Fatalf("model must never be in ExtraBody: %s", raw)
	}
	if !containsString(pe.envAllowed, "CLAUDE_CODE_EXTRA_BODY") {
		t.Fatalf("CLAUDE_CODE_EXTRA_BODY not allow-listed: %v", pe.envAllowed)
	}
	// Operator base value is preserved and overridden by caller keys.
	req.ExtraEnv = map[string]string{"CLAUDE_CODE_EXTRA_BODY": `{"service_tier":"auto","temperature":0.9}`}
	pe2, err := k.prepareEnv(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareEnv with base: %v", err)
	}
	var decoded2 map[string]json.RawMessage
	if err := json.Unmarshal([]byte(pe2.extra["CLAUDE_CODE_EXTRA_BODY"]), &decoded2); err != nil {
		t.Fatalf("merged extra body invalid: %v", err)
	}
	if string(decoded2["service_tier"]) != `"auto"` || string(decoded2["temperature"]) != "0.35" {
		t.Fatalf("merged = %v", decoded2)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
