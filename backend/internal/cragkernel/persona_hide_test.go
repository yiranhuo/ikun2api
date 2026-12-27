package cragkernel

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/personamask"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// resolvedTestCwd mirrors what resolveCragWorkingDir returns for dir on hosts
// where the temp root is a symlink (e.g. /var → /private/var on macOS).
func resolvedTestCwd(t *testing.T, dir string) string {
	t.Helper()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

func containsTarget(targets []string, want string) bool {
	for _, tg := range targets {
		if tg == want {
			return true
		}
	}
	return false
}

func sumPersonaHide(blocks []string) int {
	total := 0
	for _, b := range blocks {
		total += personamask.EstimatePersonaHideTokens(b)
	}
	return total
}

// The hide/mask plan must be computed against the same <env> block the kernel
// actually synthesizes: settings.Crag.Timezone / Locale are trimmed and fed to
// the synthesized env exactly like kernel.go runTurn does.
func TestResolveCragPersonaHideForTurn_MasksInjectedEnvWithTimezoneAndLocale(t *testing.T) {
	workDir := t.TempDir()
	cwd := resolvedTestCwd(t, workDir)
	now := time.Date(2026, 12, 26, 10, 26, 48, 0, time.UTC)
	settings := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
		Enabled:    true,
		WorkingDir: workDir,
		Timezone:   "America/Chicago",
		Locale:     "en-US",
	}}
	spec := PromptSpecForPreset(PresetOfficialFull)

	callerSystem := []string{"CALLER_SYS"}
	callerText := "hi there, say hello"
	hide := ResolveCragPersonaHideForTurn(settings, PresetOfficialFull, spec, callerSystem, callerText, nil, nil, false, now)
	if !hide.Enabled || hide.Mask == nil {
		t.Fatalf("hide must be enabled for official_full with caller (non-official) traffic: %+v", hide)
	}

	// The real injected blocks: identity + guidance + env carrying tz/locale.
	expectedEnv := EnvContext{Cwd: cwd, Now: now, Timezone: "America/Chicago", Locale: "en-US"}
	injected := spec.Synthesize(nil, expectedEnv)
	if len(injected) != 3 {
		t.Fatalf("expected identity + guidance + env, got %d blocks: %#v", len(injected), injected)
	}
	envBlock := injected[2]
	if !strings.Contains(envBlock, "Timezone: America/Chicago") || !strings.Contains(envBlock, "Locale: en-US") {
		t.Fatalf("synthesized env block does not carry settings tz/locale: %q", envBlock)
	}
	// The stale no-tz/no-locale block (old, buggy mask target) must NOT be targeted.
	staleEnv := renderEnvironment(EnvContext{Cwd: cwd, Now: now}, spec.Env)
	if staleEnv == envBlock {
		t.Fatalf("expected real env block to differ from the legacy UTC/no-locale block")
	}

	for _, want := range injected {
		if !containsTarget(hide.Mask.Targets, want) {
			t.Errorf("mask targets missing real injected block %q\ntargets=%#v", want, hide.Mask.Targets)
		}
	}
	if containsTarget(hide.Mask.Targets, staleEnv) {
		t.Errorf("mask targets still contain the stale UTC/no-locale env block: %q", staleEnv)
	}
	if got := personamask.MaskText(hide.Mask, "prefix\n"+envBlock+"\nsuffix"); got != "prefix\n\nsuffix" {
		t.Errorf("real env block not masked out of response text: got %q", got)
	}

	wantHide := sumPersonaHide(injected)
	if hide.Plan.InputHide != wantHide {
		t.Errorf("Plan.InputHide = %d, want %d (sum over real injected blocks %d identity + %d guidance + %d env)",
			hide.Plan.InputHide, wantHide,
			personamask.EstimatePersonaHideTokens(injected[0]),
			personamask.EstimatePersonaHideTokens(injected[1]),
			personamask.EstimatePersonaHideTokens(injected[2]))
	}
	// Caller baseline for the visible floor: caller system + last user text +
	// the JSON encoding of the (nil) tool list, which marshals to "null".
	wantMin := personamask.EstimateCallerMinInputTokens(len(callerSystem[0]) + len(callerText) + len("null"))
	if hide.Plan.MinInputTokens != wantMin {
		t.Errorf("Plan.MinInputTokens = %d, want %d", hide.Plan.MinInputTokens, wantMin)
	}
}

// setting tz/locale with surrounding whitespace must be trimmed exactly like
// the kernel does, so the mask target still matches the injected block.
func TestResolveCragPersonaHideForTurn_TrimsTimezoneAndLocale(t *testing.T) {
	workDir := t.TempDir()
	cwd := resolvedTestCwd(t, workDir)
	now := time.Date(2026, 12, 26, 10, 26, 48, 0, time.UTC)
	settings := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
		Enabled:    true,
		WorkingDir: workDir,
		Timezone:   "  America/Chicago  ",
		Locale:     " en-US ",
	}}
	spec := PromptSpecForPreset(PresetOfficialFull)
	hide := ResolveCragPersonaHideForTurn(settings, PresetOfficialFull, spec, nil, "hi", nil, nil, false, now)
	if !hide.Enabled || hide.Mask == nil {
		t.Fatalf("hide must be enabled: %+v", hide)
	}
	injected := spec.Synthesize(nil, EnvContext{Cwd: cwd, Now: now, Timezone: "America/Chicago", Locale: "en-US"})
	for _, want := range injected {
		if !containsTarget(hide.Mask.Targets, want) {
			t.Errorf("mask targets missing trimmed tz/locale block %q\ntargets=%#v", want, hide.Mask.Targets)
		}
	}
	if hide.Plan.InputHide != sumPersonaHide(injected) {
		t.Errorf("Plan.InputHide = %d, want %d", hide.Plan.InputHide, sumPersonaHide(injected))
	}
}

// With no timezone/locale configured the synthesized env falls back to the
// historical UTC/no-locale block, and the mask plan must target that block.
// A nil settings / nil Crag must not panic (hide is simply disabled there).
func TestResolveCragPersonaHideForTurn_FallbackEnvAndNilSettings(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 26, 48, 0, time.UTC)
	spec := PromptSpecForPreset(PresetOfficialFull)

	t.Run("nil settings", func(t *testing.T) {
		hide := ResolveCragPersonaHideForTurn(nil, PresetOfficialFull, spec, nil, "hi", nil, nil, false, now)
		if hide.Enabled || hide.Mask != nil || hide.Plan.InputHide != 0 {
			t.Fatalf("nil settings must yield disabled HideMask, got %+v", hide)
		}
	})

	t.Run("nil crag", func(t *testing.T) {
		settings := &slotkernel.SlotKernelSettings{}
		hide := ResolveCragPersonaHideForTurn(settings, PresetOfficialFull, spec, nil, "hi", nil, nil, false, now)
		if hide.Enabled || hide.Mask != nil || hide.Plan.InputHide != 0 {
			t.Fatalf("nil crag must yield disabled HideMask, got %+v", hide)
		}
	})

	for _, tc := range []struct {
		name     string
		timezone string
		locale   string
	}{
		{name: "empty tz and locale"},
		{name: "whitespace-only tz and locale", timezone: "   ", locale: "\t "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			cwd := resolvedTestCwd(t, workDir)
			settings := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
				Enabled:    true,
				WorkingDir: workDir,
				Timezone:   tc.timezone,
				Locale:     tc.locale,
			}}
			hide := ResolveCragPersonaHideForTurn(settings, PresetOfficialFull, spec, nil, "hi", nil, nil, false, now)
			if !hide.Enabled || hide.Mask == nil {
				t.Fatalf("hide must be enabled: %+v", hide)
			}
			fallbackEnv := EnvContext{Cwd: cwd, Now: now}
			injected := spec.Synthesize(nil, fallbackEnv)
			if len(injected) != 3 {
				t.Fatalf("expected identity + guidance + env, got %d blocks", len(injected))
			}
			envBlock := injected[2]
			if !strings.Contains(envBlock, "Timezone: UTC\n") || strings.Contains(envBlock, "Locale:") {
				t.Fatalf("fallback env block must be UTC without a Locale line: %q", envBlock)
			}
			for _, want := range injected {
				if !containsTarget(hide.Mask.Targets, want) {
					t.Errorf("mask targets missing fallback block %q\ntargets=%#v", want, hide.Mask.Targets)
				}
			}
			if hide.Plan.InputHide != sumPersonaHide(injected) {
				t.Errorf("Plan.InputHide = %d, want %d", hide.Plan.InputHide, sumPersonaHide(injected))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// G10: independent persona_hide_presets switches + HTTP-mimic hide helpers.
// ---------------------------------------------------------------------------

func TestPersonaHideEnabledForName_PersonaHidePresetsOverridesLegacyMap(t *testing.T) {
	// New map wins over the deprecated map for the same preset.
	s := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
		PersonaHidePresets:      map[string]bool{"official_full": false},
		UsagePassthroughPresets: map[string]bool{"official_full": true},
	}}
	if PersonaHideEnabledForName(s, "official_full") {
		t.Fatal("persona_hide_presets[official_full]=false must win over legacy map")
	}
	// Unlisted preset falls through to the legacy map (absent key → hidden).
	if !PersonaHideEnabled(s, PresetOfficial) {
		t.Fatal("official must fall back to legacy usage_passthrough_presets (absent key defaults true)")
	}
	s.Crag.UsagePassthroughPresets = map[string]bool{"official": false}
	if PersonaHideEnabledForName(s, "official") {
		t.Fatal("unlisted preset must fall back to legacy map value false")
	}
	// Neither map lists a preset → hidden by default.
	if !PersonaHideEnabledForName(s, "zero") {
		t.Fatal("unknown preset defaults to hidden (true)")
	}
	// No settings at all → disabled for CRAG (needs a configured crag block).
	if PersonaHideEnabledForName(nil, "official_full") {
		t.Fatal("nil settings must be disabled for CRAG")
	}
	if PersonaHideEnabledForName(&slotkernel.SlotKernelSettings{}, "official_full") {
		t.Fatal("nil crag block must be disabled for CRAG")
	}
}

func TestMimicPersonaHideEnabled_Switches(t *testing.T) {
	// Default ON, even without any settings / crag block (mimic fallback).
	if !MimicPersonaHideEnabled(nil) {
		t.Fatal("mimic hide must be ON by default")
	}
	if !MimicPersonaHideEnabled(&slotkernel.SlotKernelSettings{}) {
		t.Fatal("mimic hide must be ON when no crag block exists")
	}
	// persona_hide_presets wins.
	s := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
		PersonaHidePresets: map[string]bool{"official_full": false},
	}}
	if MimicPersonaHideEnabled(s) {
		t.Fatal("persona_hide_presets[official_full]=false must disable mimic hide")
	}
	// Legacy switch still honoured when the new map has no entry.
	s = &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
		PersonaHidePresets:      map[string]bool{"official": false},
		UsagePassthroughPresets: map[string]bool{"official_full": false},
	}}
	if MimicPersonaHideEnabled(s) {
		t.Fatal("legacy usage_passthrough_presets[official_full]=false must still disable mimic hide")
	}
	// Unrelated preset names don't affect mimic.
	s = &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
		PersonaHidePresets: map[string]bool{"official": false, "zero": false},
	}}
	if !MimicPersonaHideEnabled(s) {
		t.Fatal("mimic hide is governed by official_full only")
	}
}

func TestResolveInjectedPersonaHide_ComputesPlanAndTargets(t *testing.T) {
	injected := []string{
		CLIBillingIdentity,
		"x-anthropic-billing-header: cc_version=2.1.353; cc_entrypoint=cli;",
		BehaviorGuidance,
		"__SYSTEM_PROMPT_DYNAMIC_BOUNDARY__",
		"   ",
		CLIBillingIdentity, // duplicate must not be double counted
	}
	h := ResolveInjectedPersonaHide(true, injected, 20000)
	if !h.Enabled {
		t.Fatal("expected hide enabled")
	}
	wantTokens := sumPersonaHide([]string{CLIBillingIdentity, "x-anthropic-billing-header: cc_version=2.1.353; cc_entrypoint=cli;", BehaviorGuidance})
	if h.Plan.InputHide != wantTokens {
		t.Fatalf("InputHide=%d want %d", h.Plan.InputHide, wantTokens)
	}
	if !h.Plan.CachedPrefix {
		t.Fatal("mimic plan must use cached-prefix bucketing like CRAG")
	}
	if h.Plan.MinInputTokens != personamask.EstimateCallerMinInputTokens(20000) {
		t.Fatalf("MinInputTokens=%d want %d", h.Plan.MinInputTokens, personamask.EstimateCallerMinInputTokens(20000))
	}
	require := func(ok bool, msg string) {
		t.Helper()
		if !ok {
			t.Fatal(msg)
		}
	}
	require(containsTarget(h.Mask.Targets, CLIBillingIdentity), "identity sentence must be a mask target")
	require(containsTarget(h.Mask.Targets, BehaviorGuidance), "behavior guidance must be a mask target")
	require(!containsTarget(h.Mask.Targets, "__SYSTEM_PROMPT_DYNAMIC_BOUNDARY__"), "boundary marker is not a target")
	require(h.Mask.Billing, "billing header regex masking must be on")
	// Masked output actually strips the identity sentence.
	masked := personamask.MaskText(h.Mask, "hello "+CLIBillingIdentity+" world")
	if strings.Contains(masked, CLIBillingIdentity) {
		t.Fatalf("identity sentence leaked: %q", masked)
	}
	// Disabled → zero mask.
	if z := ResolveInjectedPersonaHide(false, injected, 20000); z.Enabled || z.Plan.InputHide != 0 || !z.Mask.Empty() {
		t.Fatal("disabled resolver must return zero HideMask")
	}
	// Nothing injectable → zero deduction and no text targets; only the
	// billing-header regex stays armed (same as the CRAG resolver, which always
	// keeps cfg.Billing=true), so an echoed billing line is still masked.
	z := ResolveInjectedPersonaHide(true, []string{"  ", "__SYSTEM_PROMPT_DYNAMIC_BOUNDARY__"}, 100)
	if z.Plan.InputHide != 0 || len(z.Mask.Targets) != 0 {
		t.Fatalf("no injectable targets: InputHide=%d targets=%d", z.Plan.InputHide, len(z.Mask.Targets))
	}
	if !z.Mask.Billing {
		t.Fatal("billing header regex must stay armed")
	}
	// Negative baseline clamps to zero.
	h = ResolveInjectedPersonaHide(true, []string{CLIBillingIdentity}, -5)
	if h.Plan.MinInputTokens != personamask.EstimateCallerMinInputTokens(0) {
		t.Fatalf("negative baseline must clamp: got MinInputTokens=%d", h.Plan.MinInputTokens)
	}
}

func TestMimicInjectedSystemTexts_DiffsOutboundAgainstCaller(t *testing.T) {
	caller := []string{"Pi project instructions"}
	outbound := []byte(`{"model":"claude-sonnet-4-6","system":[` +
		`{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353; cc_entrypoint=cli;"},` +
		`{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},` +
		`{"type":"text","text":"Pi project instructions","cache_control":{"type":"ephemeral"}}` +
		`],"messages":[{"role":"user","content":"\"ignored\""}]}`)
	got := MimicInjectedSystemTexts(outbound, caller)
	if len(got) != 2 {
		t.Fatalf("want 2 injected blocks, got %d: %#v", len(got), got)
	}
	if !strings.HasPrefix(got[0], "x-anthropic-billing-header:") || got[1] != CLIBillingIdentity {
		t.Fatalf("unexpected injected blocks: %#v", got)
	}
	for _, g := range got {
		if strings.TrimSpace(g) == "Pi project instructions" {
			t.Fatal("caller-owned system block must not be classified as injected")
		}
	}
	// String system form.
	got = MimicInjectedSystemTexts([]byte(`{"system":"You are Claude Code, Anthropic's official CLI for Claude."}`), nil)
	if len(got) != 1 || got[0] != CLIBillingIdentity {
		t.Fatalf("string system form: %#v", got)
	}
	// Caller already sent the identity sentence → not injected.
	got = MimicInjectedSystemTexts([]byte(`{"system":"You are Claude Code, Anthropic's official CLI for Claude."}`), []string{CLIBillingIdentity + "  "})
	if len(got) != 0 {
		t.Fatalf("caller-owned identity must not be injected: %#v", got)
	}
	// No system / bad JSON → empty, never panics.
	if got := MimicInjectedSystemTexts([]byte(`{"messages":[]}`), nil); len(got) != 0 {
		t.Fatalf("no system: %#v", got)
	}
	if got := MimicInjectedSystemTexts([]byte(`not json`), nil); len(got) != 0 {
		t.Fatalf("bad json: %#v", got)
	}
	if got := MimicInjectedSystemTexts([]byte(`{"system":[{"type":"text","text":"   "},{"type":"text","text":""}]}`), nil); len(got) != 0 {
		t.Fatalf("empty blocks: %#v", got)
	}
}

func TestSystemTextsFromValue_AndBaselineChars(t *testing.T) {
	if got := SystemTextsFromValue("hello"); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("string form: %#v", got)
	}
	if got := SystemTextsFromValue("   "); len(got) != 0 {
		t.Fatalf("blank string must be dropped: %#v", got)
	}
	blocks := []any{
		map[string]any{"type": "text", "text": "one"},
		map[string]any{"type": "image"},
		map[string]any{"type": "text", "text": "two", "cache_control": map[string]any{"type": "ephemeral"}},
		"not-a-map",
	}
	if got := SystemTextsFromValue(blocks); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("block form: %#v", got)
	}
	if got := SystemTextsFromValue(nil); len(got) != 0 {
		t.Fatalf("nil: %#v", got)
	}

	body := []byte(`{"model":"m","system":"abcde","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	base := MimicCallerBaselineChars(body, []string{"abcde"})
	// Must equal len("abcde") + length of the body with "system" removed.
	withoutSystem := []byte(`{"max_tokens":16,"messages":[{"role":"user","content":"hi"}],"model":"m"}`)
	if base != len("abcde")+len(withoutSystem) {
		t.Fatalf("baseline=%d want %d", base, len("abcde")+len(withoutSystem))
	}
	// The injected system field must not inflate the caller baseline.
	bigSystem := []byte(`{"model":"m","system":"` + strings.Repeat("injected ", 500) + `","messages":[{"role":"user","content":"hi"}]}`)
	if h := ResolveInjectedPersonaHide(true, []string{strings.Repeat("injected ", 500)}, MimicCallerBaselineChars(body, []string{"abcde"})); h.Plan.MinInputTokens != personamask.EstimateCallerMinInputTokens(base) {
		t.Fatalf("injected content must not affect caller baseline: %d", h.Plan.MinInputTokens)
	}
	_ = bigSystem
	// Invalid JSON falls back to raw length + caller system chars.
	if got := MimicCallerBaselineChars([]byte("not json"), []string{"abc"}); got != len("not json")+3 {
		t.Fatalf("invalid json baseline=%d want %d", got, len("not json")+3)
	}
}
