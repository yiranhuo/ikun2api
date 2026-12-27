package slotkernel

import "testing"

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
