package cragkernel

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestParseRequestOptions_ModelShapingHaikuAdaptive(t *testing.T) {
	opts, err := ParseRequestOptions([]byte(`{"model":"claude-haiku-4-5","max_tokens":10000,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"}}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.ThinkingType != "enabled" || opts.ThinkingMax == nil || *opts.ThinkingMax != 4096 {
		t.Fatalf("haiku adaptive must convert to enabled+fallback budget 4096 (no effort support), got type=%q max=%v", opts.ThinkingType, opts.ThinkingMax)
	}
}

func TestParseRequestOptions_ModelShapingDefaultAdaptiveAndEffort(t *testing.T) {
	opts, err := ParseRequestOptions([]byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.MaxTokens != 128000 {
		t.Fatalf("omitted max_tokens on opus-5-5 must default to 128000, got %d", opts.MaxTokens)
	}
	if opts.ThinkingType != "adaptive" || opts.ThinkingMax != nil {
		t.Fatalf("omitted thinking on opus-5-5 must default to adaptive, got type=%q max=%v", opts.ThinkingType, opts.ThinkingMax)
	}
	if opts.ThinkingDisplay != "omitted" {
		t.Fatalf("default adaptive display must be omitted, got %q", opts.ThinkingDisplay)
	}
	if opts.Effort != "" || opts.EffortDefault != "high" {
		t.Fatalf("effort: caller omitted -> Effort=\"\" EffortDefault=high, got %q/%q", opts.Effort, opts.EffortDefault)
	}
}

func TestParseRequestOptions_ModelShapingClampsMaxTokens(t *testing.T) {
	opts, err := ParseRequestOptions([]byte(`{"model":"claude-sonnet-4-6","max_tokens":200000,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.MaxTokens != 64000 {
		t.Fatalf("sonnet-4-6 max_tokens must clamp to cap 64000, got %d", opts.MaxTokens)
	}
}

func TestParseRequestOptions_ModelShapingUnknownModelUntouched(t *testing.T) {
	opts, err := ParseRequestOptions([]byte(`{"model":"my-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.MaxTokens != 0 || opts.EffortDefault != "" || opts.ThinkingType != "" || opts.ThinkingMax != nil {
		t.Fatalf("unknown model must not be shaped, got %+v", opts)
	}
}

func TestParseRequestOptions_ContextManagementExplicit(t *testing.T) {
	// Supported: clear_thinking_20251015 with keep=all on a context-management model.
	opts, err := ParseRequestOptions([]byte(`{"model":"claude-opus-4-5","messages":[{"role":"user","content":"hi"}],"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}}`))
	if err != nil {
		t.Fatalf("keep=all must be accepted: %v", err)
	}
	if opts.ContextManagementKeep != "all" {
		t.Fatalf("ContextManagementKeep = %q, want all", opts.ContextManagementKeep)
	}
	// Unsupported keep strategy → explicit unsupported (never silently ignored).
	_, err = ParseRequestOptions([]byte(`{"model":"claude-opus-4-5","messages":[],"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":{"type":"thinking_turns","value":2}}]}}`))
	if !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("non-all keep must be ErrUnsupportedParam, got %v", err)
	}
	// Unsupported edit type → ErrUnsupportedParam.
	_, err = ParseRequestOptions([]byte(`{"model":"claude-opus-4-5","messages":[],"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]}}`))
	if !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("unknown edit type must be ErrUnsupportedParam, got %v", err)
	}
	// Model without context-management support → ErrUnsupportedParam.
	_, err = ParseRequestOptions([]byte(`{"model":"claude-haiku-4-5","messages":[],"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}}`))
	if !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("haiku-4-5 context_management must be ErrUnsupportedParam, got %v", err)
	}
	// Empty edits list is a no-op.
	opts, err = ParseRequestOptions([]byte(`{"model":"claude-opus-4-5","messages":[],"context_management":{"edits":[]}}`))
	if err != nil || opts.ContextManagementKeep != "" {
		t.Fatalf("empty edits must be a no-op, got %v %q", err, opts.ContextManagementKeep)
	}
}

func TestParseRequestOptions_EffortRejectedOnModelWithoutEffort(t *testing.T) {
	_, err := ParseRequestOptions([]byte(`{"model":"claude-haiku-4-5","messages":[],"output_config":{"effort":"high"}}`))
	if !errors.Is(err, ErrUnsupportedParam) {
		t.Fatalf("effort on haiku-4-5 must be ErrUnsupportedParam (HTTP fallback → upstream error), got %v", err)
	}
}

func TestParseRequestOptions_ThinkingMaxJSONShape(t *testing.T) {
	// shaped thinking must be JSON-friendly for tests / observability.
	opts, _ := ParseRequestOptions([]byte(`{"model":"claude-haiku-4-5","max_tokens":20000,"messages":[],"thinking":{"type":"enabled","budget_tokens":5000}}`))
	b, err := json.Marshal(opts.ThinkingMax)
	if err != nil || string(b) != "5000" {
		t.Fatalf("ThinkingMax JSON = %s, %v", b, err)
	}
}
