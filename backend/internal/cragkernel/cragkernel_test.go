package cragkernel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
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
	blocks := s.Synthesize([]string{"CALLER_SYS", "x-anthropic-billing-header: foo"}, EnvContext{Cwd: "/tmp/home"})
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
	if !strings.Contains(joined, "<env>") || !strings.Contains(joined, "Working directory: /tmp/home") {
		t.Fatalf("env block missing: %s", joined)
	}
}

func TestPromptSpec_ZeroKeepsCallerOnly(t *testing.T) {
	s := PromptSpecForPreset(PresetZero)
	blocks := s.Synthesize([]string{CLIBillingIdentity, "CALLER_SYS"}, EnvContext{Cwd: "/tmp/home"})
	if len(blocks) != 1 || blocks[0] != "CALLER_SYS" {
		t.Fatalf("zero blocks = %#v", blocks)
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
	h := &Handoff{AccountID: 7, SessionKey: "sess", NativeSessionID: "n1", Seed: [][]byte{[]byte("row1")}, Tools: []PendingTool{{ToolUseID: "toolu_1", Name: "t1"}}}
	if err := l.Register(h); err != nil {
		t.Fatalf("register: %v", err)
	}
	res := []slotkernel.SlotToolResult{{ToolUseID: "toolu_1", Content: "42"}}
	echo1 := PendingTool{ToolUseID: "toolu_1", Name: "t1"}
	got, err := l.Consume(7, "sess", res, echo1)
	if err != nil || got.ID != h.ID {
		t.Fatalf("consume: %v %v", got, err)
	}
	// Replay → 409 tool_result_replayed
	_, err = l.Consume(7, "sess", res, echo1)
	var he *HandoffError
	if !errors.As(err, &he) || he.Status != 409 || he.Code != CodeReplayed {
		t.Fatalf("replay err = %v", err)
	}
	// Expiry → 410
	now = now.Add(2 * time.Minute)
	h2 := &Handoff{AccountID: 8, Tools: []PendingTool{{ToolUseID: "toolu_2", Name: "t2"}}}
	if err := l.Register(h2); err != nil {
		t.Fatalf("register2: %v", err)
	}
	now = now.Add(2 * time.Minute)
	_, err = l.Consume(8, "", []slotkernel.SlotToolResult{{ToolUseID: "toolu_2", Content: "x"}}, PendingTool{ToolUseID: "toolu_2", Name: "t2"})
	if !errors.As(err, &he) || he.Status != 410 || he.Code != CodeExpired {
		t.Fatalf("expired err = %v", err)
	}
}

func TestLedger_TenantIsolationAndIncomplete(t *testing.T) {
	l := NewLedger(time.Minute)
	h := &Handoff{AccountID: 1, Tools: []PendingTool{{ToolUseID: "a", Name: "ta"}, {ToolUseID: "b", Name: "tb"}}}
	if err := l.Register(h); err != nil {
		t.Fatal(err)
	}
	// Wrong tenant
	_, err := l.Consume(2, "", []slotkernel.SlotToolResult{{ToolUseID: "a", Content: "x"}})
	var he *HandoffError
	if !errors.As(err, &he) || he.Code != CodeConflict || he.Status != 502 {
		t.Fatalf("tenant err = %v", err)
	}
	// Incomplete set (only a)
	_, err = l.Consume(1, "", []slotkernel.SlotToolResult{{ToolUseID: "a", Content: "x"}}, PendingTool{ToolUseID: "a", Name: "ta"})
	if !errors.As(err, &he) || he.Code != CodeIncomplete || he.Status != 502 {
		t.Fatalf("incomplete err = %v", err)
	}
}

func TestLedger_UnboundToolResultIsMissing(t *testing.T) {
	l := NewLedger(time.Minute)
	_, err := l.Consume(1, "", []slotkernel.SlotToolResult{{ToolUseID: "nope"}})
	var he *HandoffError
	if !errors.As(err, &he) || he.Code != CodeMissing || he.Status != 502 {
		t.Fatalf("missing err = %v", err)
	}
}

func TestCheckParams_RejectsUnsupported(t *testing.T) {
	if _, err := CheckParams([]byte(`{"model":"m","messages":[],"temperature":0.5}`)); !errors.Is(err, ErrUnsupportedParam) {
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
	h := &Handoff{AccountID: 3, SessionKey: "s", Tools: []PendingTool{{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}}}
	if err := l.Register(h); err != nil {
		t.Fatal(err)
	}
	res := []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "42"}}
	// Missing echoed assistant tool_use in caller history → invalid.
	_, err := l.Consume(3, "s", res)
	var he *HandoffError
	if !errors.As(err, &he) || he.Code != CodeInvalid || he.Status != 502 {
		t.Fatalf("no-echo err = %v", err)
	}
	// Echoed with altered arguments → conflict.
	_, err = l.Consume(3, "s", res, PendingTool{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":2}`))})
	if !errors.As(err, &he) || he.Code != CodeConflict || he.Status != 502 {
		t.Fatalf("altered-args err = %v", err)
	}
	// Echoed with altered name → conflict.
	_, err = l.Consume(3, "s", res, PendingTool{ToolUseID: "toolu_b", Name: "t2", ArgumentsHash: HashArguments([]byte(`{"x":1}`))})
	if !errors.As(err, &he) || he.Code != CodeConflict {
		t.Fatalf("altered-name err = %v", err)
	}
	// Failed verification must not consume the handoff: a correct retry succeeds.
	got, err := l.Consume(3, "s", res, PendingTool{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{"x":1}`))})
	if err != nil || got.ID != h.ID {
		t.Fatalf("valid consume: %v %v", got, err)
	}
}

func TestLedger_ClaimCommitAndRollback(t *testing.T) {
	l := NewLedger(time.Minute)
	h := &Handoff{AccountID: 4, SessionKey: "s", Tools: []PendingTool{{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(h); err != nil {
		t.Fatal(err)
	}
	res := []slotkernel.SlotToolResult{{ToolUseID: "toolu_c", Content: "ok"}}
	echo := PendingTool{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}
	// Claim → an in-flight replay is rejected with 409, never executed twice.
	got, err := l.Consume(4, "s", res, echo)
	if err != nil || !got.InFlight || got.Consumed {
		t.Fatalf("claim: %+v %v", got, err)
	}
	if _, err := l.Consume(4, "s", res, echo); err == nil {
		t.Fatal("expected conflict while in flight")
	} else {
		var he *HandoffError
		if !errors.As(err, &he) || he.Status != 409 || he.Code != CodeReplayed {
			t.Fatalf("in-flight replay err = %v", err)
		}
	}
	// Rollback after a failed native turn → the caller may retry.
	l.Rollback(h.ID)
	got2, err := l.Consume(4, "s", res, echo)
	if err != nil || !got2.InFlight {
		t.Fatalf("retry after rollback: %+v %v", got2, err)
	}
	l.Commit(h.ID)
	// Committed → permanent 409 tombstone.
	if _, err := l.Consume(4, "s", res, echo); err == nil {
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
	if _, err := ParseRequestOptions([]byte(`{"model":"m","messages":[],"top_k":5}`)); !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("top_k not rejected: %v", err)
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
	h1 := &Handoff{AccountID: 1, SessionKey: "s1", Tools: []PendingTool{{ToolUseID: "toolu_a", Name: "ta", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}}}
	if err := l.Register(h1); err != nil {
		t.Fatal(err)
	}
	echoA := PendingTool{ToolUseID: "toolu_a", Name: "ta", ArgumentsHash: HashArguments([]byte(`{"x":1}`))}
	if _, err := l.Consume(1, "s1", []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "r"}}, echoA); err != nil {
		t.Fatalf("claim a: %v", err)
	}
	// Handoff B: committed → tombstone must survive.
	h2 := &Handoff{AccountID: 2, SessionKey: "s2", Tools: []PendingTool{{ToolUseID: "toolu_b", Name: "tb"}}}
	if err := l.Register(h2); err != nil {
		t.Fatal(err)
	}
	echoB := PendingTool{ToolUseID: "toolu_b", Name: "tb"}
	if _, err := l.Consume(2, "s2", []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "r"}}, echoB); err != nil {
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
	got, err := l2.Consume(1, "s1", []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "r"}}, echoA)
	if err != nil || !got.InFlight {
		t.Fatalf("recovered claim a: %+v %v", got, err)
	}
	l2.Rollback(got.ID)
	// B was consumed → permanent 409 replay across the restart.
	if _, err := l2.Consume(2, "s2", []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "r"}}, echoB); !errors.As(err, &he) || he.Code != CodeReplayed || he.Status != 409 {
		t.Fatalf("tombstone after restart: %v", err)
	}
	// History binding still enforced after reload.
	if _, err := l2.Consume(1, "s1", []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "r"}}, PendingTool{ToolUseID: "toolu_a", Name: "ta", ArgumentsHash: HashArguments([]byte(`{"x":2}`))}); !errors.As(err, &he) || he.Code != CodeConflict {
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
	k.putSnapshot(3, "gh:abc", snap)
	// Fresh kernel instance over the same file.
	k2 := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}, sessionsPath: dir + "/sessions.json"}
	if err := k2.loadSessions(); err != nil {
		t.Fatalf("load: %v", err)
	}
	got := k2.getSnapshot(3, "gh:abc")
	if got == nil || got.NativeSessionID != "native-1" || len(got.Rows) != 2 || string(got.Rows[0]) != `{"type":"user"}` {
		t.Fatalf("roundtrip snapshot = %+v", got)
	}
	if k2.getSnapshot(4, "gh:abc") != nil {
		t.Fatal("snapshot leaked across accounts")
	}
	k2.DeleteSession(3, "gh:abc")
	if k2.getSnapshot(3, "gh:abc") != nil {
		t.Fatal("delete did not drop snapshot")
	}
	k3 := &Kernel{sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}, sessionsPath: dir + "/sessions.json"}
	if err := k3.loadSessions(); err != nil || k3.getSnapshot(3, "gh:abc") != nil {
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
	var hasEnv bool
	for _, b := range blocks {
		if strings.Contains(b, "<env>") {
			hasEnv = true
		}
	}
	if !hasEnv {
		t.Fatalf("env block missing: %s", joined)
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
	a := &Handoff{AccountID: 1, NativeSessionID: "na", Tools: []PendingTool{{ToolUseID: "toolu_a", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(a); err != nil {
		t.Fatal(err)
	}
	resA := []slotkernel.SlotToolResult{{ToolUseID: "toolu_a", Content: "ok"}}
	echoA := []PendingTool{{ToolUseID: "toolu_a", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}
	if _, err := l.Consume(1, "", resA, echoA...); err != nil {
		t.Fatal(err)
	}
	l.Commit(a.ID)

	// B: consumed 25h ago → pruned.
	b := &Handoff{AccountID: 1, NativeSessionID: "nb", Tools: []PendingTool{{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(b); err != nil {
		t.Fatal(err)
	}
	resB := []slotkernel.SlotToolResult{{ToolUseID: "toolu_b", Content: "ok"}}
	echoB := []PendingTool{{ToolUseID: "toolu_b", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}
	if _, err := l.Consume(1, "", resB, echoB...); err != nil {
		t.Fatal(err)
	}
	l.Commit(b.ID)
	l.mu.Lock()
	l.byToolUse["toolu_b"].ConsumedAt = now.Add(-25 * time.Hour)
	l.mu.Unlock()

	// C: unconsumed, expired recently (5m ago) → kept (still answers 410).
	c := &Handoff{AccountID: 1, NativeSessionID: "nc", Tools: []PendingTool{{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(c); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.byToolUse["toolu_c"].ExpiresAt = now.Add(-5 * time.Minute)
	l.mu.Unlock()

	// D: unconsumed, expired 25h ago → pruned.
	d := &Handoff{AccountID: 1, NativeSessionID: "nd", Tools: []PendingTool{{ToolUseID: "toolu_d", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(d); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.byToolUse["toolu_d"].ExpiresAt = now.Add(-25 * time.Hour)
	l.mu.Unlock()

	// E: in-flight claim expired long ago → never pruned.
	e := &Handoff{AccountID: 1, NativeSessionID: "ne", Tools: []PendingTool{{ToolUseID: "toolu_e", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}}}
	if err := l.Register(e); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Consume(1, "", []slotkernel.SlotToolResult{{ToolUseID: "toolu_e", Content: "ok"}}, PendingTool{ToolUseID: "toolu_e", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}); err != nil {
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
	if _, err := l.Consume(1, "", resA, echoA...); err == nil {
		t.Fatal("expected replay error for retained tombstone")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeReplayed {
		t.Fatalf("replay err = %v", err)
	}
	if _, err := l.Consume(1, "", []slotkernel.SlotToolResult{{ToolUseID: "toolu_c", Content: "ok"}}, PendingTool{ToolUseID: "toolu_c", Name: "t1", ArgumentsHash: HashArguments([]byte(`{}`))}); err == nil {
		t.Fatal("expected expired error for retained expired handoff")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeExpired {
		t.Fatalf("expired err = %v", err)
	}
	// Pruned id is simply unbound.
	if _, err := l.Consume(1, "", resB, echoB...); err == nil {
		t.Fatal("expected missing error for pruned handoff")
	} else if he, ok := err.(*HandoffError); !ok || he.Code != CodeMissing {
		t.Fatalf("pruned err = %v", err)
	}
}

func TestKernel_PutSnapshotEvictsOnlyOnNewSession(t *testing.T) {
	k := &Kernel{sessions: map[string]*sessionSnapshot{}}
	for i := 0; i < maxSessionSnapshots; i++ {
		key := "s" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
		k.putSnapshot(1, key, &sessionSnapshot{
			NativeSessionID: "n-" + key,
			Rows:            [][]byte{[]byte(`{"x":1}`)},
			UpdatedAt:       time.Unix(int64(1000+i), 0),
		})
	}
	if len(k.sessions) != maxSessionSnapshots {
		t.Fatalf("len = %d, want %d", len(k.sessions), maxSessionSnapshots)
	}
	oldestKey := "1|s" + string(rune('a')) + string(rune('a'))
	// Updating an existing session at capacity must NOT evict another session.
	k.putSnapshot(1, "saa", &sessionSnapshot{NativeSessionID: "n-saa", Rows: [][]byte{[]byte(`{"x":2}`)}, UpdatedAt: time.Unix(5000, 0)})
	if len(k.sessions) != maxSessionSnapshots {
		t.Fatalf("after update len = %d, want %d", len(k.sessions), maxSessionSnapshots)
	}
	if _, ok := k.sessions[oldestKey]; !ok {
		t.Fatalf("update evicted %s", oldestKey)
	}
	// Inserting a brand-new session at capacity evicts exactly one (the oldest).
	k.putSnapshot(1, "new-one", &sessionSnapshot{NativeSessionID: "n-new", Rows: [][]byte{[]byte(`{"x":3}`)}, UpdatedAt: time.Unix(6000, 0)})
	if len(k.sessions) != maxSessionSnapshots {
		t.Fatalf("after insert len = %d, want %d", len(k.sessions), maxSessionSnapshots)
	}
	if _, ok := k.sessions["1|new-one"]; !ok {
		t.Fatalf("new session missing")
	}
	if _, ok := k.sessions[oldestKey]; !ok {
		t.Fatalf("refreshed session %s must stay", oldestKey)
	}
	nextOldest := "1|sba"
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
