package claude

import "testing"

func intPtr(v int) *int { return &v }

func TestModelPolicyFor_NormalizesIDs(t *testing.T) {
	cases := []struct {
		model string
		want  string
		ok    bool
	}{
		{"claude-haiku-4-5", "claude-haiku-4-5", true},
		{"claude-haiku-4-5-20251001", "claude-haiku-4-5", true},
		{"anthropic/claude-haiku-4.5", "claude-haiku-4-5", true},
		{"claude-haiku-4-5-thinking", "claude-haiku-4-5", true},
		{"claude-opus-5-5:0", "claude-opus-5-5", true},
		{"claude-opus-4-7-v1:0", "claude-opus-4-7", true},
		{"claude-sonnet-5-6", "claude-sonnet-5-6", true},
		{"claude-sonnet-4-5-20250929", "claude-sonnet-4-5", true},
		{"my-custom-model", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		p, ok := ModelPolicyFor(c.model)
		if ok != c.ok || p.Family != c.want {
			t.Errorf("ModelPolicyFor(%q) = (%q, %v), want (%q, %v)", c.model, p.Family, ok, c.want, c.ok)
		}
	}
}

func TestShapeThinking_LegacyHaikuAdaptiveConvertsToEnabledBudget(t *testing.T) {
	for _, model := range []string{"claude-haiku-4-5", "claude-haiku-4-5-20251001", "claude-3-5-haiku-20241022", "claude-3-haiku-20240307"} {
		sh := ShapeThinking(model, "adaptive", nil, "omitted", "high", 64000)
		if sh.Type != "enabled" || !sh.Converted || sh.Budget == nil {
			t.Fatalf("%s: adaptive must convert to enabled+budget, got %+v", model, sh)
		}
		if *sh.Budget != 16384 {
			t.Fatalf("%s: effort high → budget 16384, got %d", model, *sh.Budget)
		}
	}
	// Without effort → model fallback budget (4096 for haiku 4.5), clamped.
	sh := ShapeThinking("claude-haiku-4-5", "adaptive", nil, "", "", 3000)
	if sh.Type != "enabled" || sh.Budget == nil || *sh.Budget != 2999 {
		t.Fatalf("adaptive without effort must use fallback clamped to max_tokens-1, got %+v", sh)
	}
	// Low effort → 2048.
	sh = ShapeThinking("claude-haiku-4-5", "adaptive", nil, "", "low", 64000)
	if sh.Budget == nil || *sh.Budget != 2048 {
		t.Fatalf("low effort → 2048, got %+v", sh)
	}
	// Explicit enabled budget still clamped to [1024, 32768].
	sh = ShapeThinking("claude-haiku-4-5", "enabled", intPtr(999999), "", "high", 10000)
	if sh.Type != "enabled" || *sh.Budget != 9999 {
		t.Fatalf("enabled budget must be clamped to max_tokens-1, got %+v", sh)
	}
}

func TestShapeThinking_AdaptiveOnlyModelsRewriteEnabled(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-opus-5-6", "claude-sonnet-5-6", "claude-fable-5-2", "claude-mythos-5-2"} {
		sh := ShapeThinking(model, "enabled", intPtr(2048), "", "high", 64000)
		if sh.Type != "adaptive" || sh.Budget != nil || !sh.Converted {
			t.Fatalf("%s: enabled must be rewritten to adaptive, got %+v", model, sh)
		}
		if sh.Display != "omitted" {
			t.Fatalf("%s: adaptive default display must be omitted, got %q", model, sh.Display)
		}
	}
}

func TestShapeThinking_DefaultAdaptiveForClaude5AndOpus47Plus(t *testing.T) {
	for _, model := range []string{"claude-opus-5", "claude-sonnet-5", "claude-fable-5", "claude-fable-5-1", "claude-mythos-5", "claude-opus-4-7", "claude-opus-4-8", "claude-opus-5-5"} {
		sh := ShapeThinking(model, "", nil, "", "", 64000)
		if sh.Type != "adaptive" || sh.Budget != nil {
			t.Fatalf("%s: omitted thinking must default to adaptive, got %+v", model, sh)
		}
		if sh.Display != "omitted" {
			t.Fatalf("%s: default display must be omitted, got %q", model, sh.Display)
		}
	}
	// 4.6 / 4.5 adaptive-capable but not default-adaptive: omitted → no frame.
	for _, model := range []string{"claude-opus-4-6", "claude-opus-4-5", "claude-sonnet-4-6"} {
		sh := ShapeThinking(model, "", nil, "", "high", 32000)
		if sh.Type != "" || sh.Budget != nil {
			t.Fatalf("%s: omitted thinking must leave native default, got %+v", model, sh)
		}
	}
}

func TestShapeThinking_DisabledAlwaysDisabled(t *testing.T) {
	for _, model := range []string{"claude-haiku-4-5", "claude-opus-4-6", "claude-opus-5-5", "unknown-model"} {
		sh := ShapeThinking(model, "disabled", nil, "omitted", "high", 32000)
		if sh.Type != "disabled" || sh.Budget == nil || *sh.Budget != 0 {
			t.Fatalf("%s: disabled must stay disabled(0), got %+v", model, sh)
		}
	}
}

func TestShapeThinking_UnknownModelKeepsLegacyBehaviour(t *testing.T) {
	sh := ShapeThinking("my-model", "adaptive", nil, "", "", 0)
	if sh.Type != "adaptive" || sh.Budget != nil {
		t.Fatalf("unknown adaptive must stay untouched, got %+v", sh)
	}
	sh = ShapeThinking("my-model", "enabled", nil, "", "", 0)
	if sh.Budget == nil || *sh.Budget != 31999 {
		t.Fatalf("unknown enabled must use legacy 31999, got %+v", sh)
	}
	sh = ShapeThinking("my-model", "", nil, "", "", 0)
	if sh.Type != "" || sh.Budget != nil {
		t.Fatalf("unknown omitted must stay untouched, got %+v", sh)
	}
}

func TestEffortToThinkingBudgetAndClamp(t *testing.T) {
	want := map[string]int{"minimal": 1024, "min": 1024, "low": 2048, "medium": 8192, "high": 16384, "xhigh": 32768, "extra_high": 32768, "max": 32768, "ultra": 32768, "": 0, "turbo": 0}
	for in, w := range want {
		if got := EffortToThinkingBudget(in); got != w {
			t.Errorf("EffortToThinkingBudget(%q) = %d, want %d", in, got, w)
		}
	}
	if got := ClampThinkingBudget(25000, 20000); got != 19999 {
		t.Errorf("clamp to max_tokens-1: got %d", got)
	}
	if got := ClampThinkingBudget(1, 64000); got != 1024 {
		t.Errorf("clamp floor: got %d", got)
	}
	if got := ClampThinkingBudget(99999, 200000); got != 32768 {
		t.Errorf("clamp ceiling: got %d", got)
	}
}
