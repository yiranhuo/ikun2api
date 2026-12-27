package slotkernel

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseSlotTurn_ThinkingShapedByModel(t *testing.T) {
	// Haiku 4.5: adaptive → enabled + fallback budget (4096), no effort support.
	turn, err := ParseSlotTurn([]byte(`{"model":"claude-haiku-4-5","max_tokens":1000,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive","display":"omitted"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if turn.ThinkingType != "enabled" || turn.ThinkingMax == nil || *turn.ThinkingMax != 4096 {
		t.Fatalf("haiku adaptive → enabled+4096, got type=%q max=%v", turn.ThinkingType, turn.ThinkingMax)
	}
	// Claude 5.5+: enabled → adaptive (no budget frame).
	turn, err = ParseSlotTurn([]byte(`{"model":"claude-opus-5-5","max_tokens":64000,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled","budget_tokens":2048}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if turn.ThinkingType != "adaptive" || turn.ThinkingMax != nil {
		t.Fatalf("opus-5-5 enabled → adaptive, got type=%q max=%v", turn.ThinkingType, turn.ThinkingMax)
	}
	// Omitted thinking on a default-adaptive model → adaptive (no frame).
	turn, err = ParseSlotTurn([]byte(`{"model":"claude-opus-4-7","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if turn.ThinkingType != "adaptive" || turn.ThinkingMax != nil {
		t.Fatalf("opus-4-7 omitted → adaptive, got type=%q max=%v", turn.ThinkingType, turn.ThinkingMax)
	}
	// Disabled stays disabled.
	turn, err = ParseSlotTurn([]byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if turn.ThinkingType != "disabled" || turn.ThinkingMax == nil || *turn.ThinkingMax != 0 {
		t.Fatalf("disabled must stay 0, got type=%q max=%v", turn.ThinkingType, turn.ThinkingMax)
	}
	// Effort hint from output_config shapes legacy haiku's converted budget.
	turn, err = ParseSlotTurn([]byte(`{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"high"},"thinking":{"type":"adaptive"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if turn.ThinkingMax == nil || *turn.ThinkingMax != 16384 {
		t.Fatalf("haiku adaptive with effort high → 16384, got %v", turn.ThinkingMax)
	}
	// Unknown model keeps the historical parse.
	turn, err = ParseSlotTurn([]byte(`{"model":"my-model","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if turn.ThinkingMax == nil || *turn.ThinkingMax != 31999 {
		t.Fatalf("unknown enabled → legacy 31999, got %v", turn.ThinkingMax)
	}
}

func TestParseSlotTurn_PreservesToolCacheControlBreakpoints(t *testing.T) {
	body := []byte(`{"model":"claude-opus-4-5","messages":[{"role":"user","content":"hi"}],"tools":[` +
		`{"name":"read_file","description":"read","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}},` +
		`{"name":"write_file","description":"write","input_schema":{"type":"object"}}]}`)
	turn, err := ParseSlotTurn(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(turn.Tools) != 2 {
		t.Fatalf("tools = %d, want 2", len(turn.Tools))
	}
	if string(turn.Tools[0].CacheControl) == "" || !strings.Contains(string(turn.Tools[0].CacheControl), `"ephemeral"`) {
		t.Fatalf("tool[0].CacheControl = %q, want ephemeral breakpoint preserved", turn.Tools[0].CacheControl)
	}
	if len(turn.Tools[1].CacheControl) != 0 {
		t.Fatalf("tool[1].CacheControl = %q, want empty", turn.Tools[1].CacheControl)
	}
	// tools/list response must carry the breakpoint field through to the CLI.
	rpc, err := jsonRPCResult(json.RawMessage("1"), map[string]any{"tools": turn.Tools})
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	raw, _ := json.Marshal(rpc)
	if !strings.Contains(string(raw), `"cache_control":{"type":"ephemeral"}`) {
		t.Fatalf("tools/list lost cache_control: %s", raw)
	}
	// Hash must distinguish requests that differ only by the breakpoint.
	body2 := []byte(`{"model":"claude-opus-4-5","messages":[{"role":"user","content":"hi"}],"tools":[` +
		`{"name":"read_file","description":"read","input_schema":{"type":"object"}},` +
		`{"name":"write_file","description":"write","input_schema":{"type":"object"}}]}`)
	turn2, err := ParseSlotTurn(body2)
	if err != nil {
		t.Fatalf("parse2: %v", err)
	}
	if turn.Hash == turn2.Hash {
		t.Fatalf("turn hash must differ when tool cache_control breakpoint changes")
	}
}

// §5: the slot_kernel_pin roll-out pin must pick the pinned version only for
// accounts inside the percent bucket, and must be a no-op for anything
// malformed / empty / current.
func TestPinnedVersionForAccount(t *testing.T) {
	pin := `{"version":"2.1.354","percent":10}`
	if got := PinnedVersionForAccount(pin, 5, "2.1.353"); got != "2.1.354" {
		t.Fatalf("bucket hit must return pinned version, got %q", got)
	}
	if got := PinnedVersionForAccount(pin, 50, "2.1.353"); got != "2.1.353" {
		t.Fatalf("bucket miss must keep current, got %q", got)
	}
	if got := PinnedVersionForAccount(pin, 5, "2.1.354"); got != "2.1.354" {
		t.Fatalf("pinned==current must keep current, got %q", got)
	}
	for _, raw := range []string{"", "not-json", `{"version":"2.1.354","percent":0}`, `{"version":"","percent":100}`} {
		if got := PinnedVersionForAccount(raw, 5, "2.1.353"); got != "2.1.353" {
			t.Fatalf("raw %q must keep current, got %q", raw, got)
		}
	}
	if got := PinnedVersionForAccount(`{"version":"2.1.354","percent":100}`, 99, "2.1.353"); got != "2.1.354" {
		t.Fatalf("percent=100 must hit bucket 99, got %q", got)
	}
	// The service-level reader wiring: SetVersionPinReader feeds PinnedVersionForAccount.
	svc := &SlotKernelService{}
	svc.SetVersionPinReader(func(context.Context) string { return pin })
	if got := svc.PinnedVersionForAccount(context.Background(), 3, "2.1.353"); got != "2.1.354" {
		t.Fatalf("reader wiring: got %q", got)
	}
	if got := (&SlotKernelService{}).PinnedVersionForAccount(context.Background(), 3, "2.1.353"); got != "2.1.353" {
		t.Fatalf("no reader must keep current, got %q", got)
	}
}
