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

// G4: the hide/mask plan must be computed against the same env content the
// kernel actually injects. Since v3.0.10 the env contribution is a
// <system-reminder> carrying the operator-configured timezone/locale that is
// prepended to the user turn (the native CLI emits its own # Environment
// reminder with the working directory); it is no longer a top-level system
// block. settings.Crag.Timezone / Locale are trimmed exactly like kernel.go.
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

	env := EnvContext{Cwd: cwd, Now: now, Timezone: "America/Chicago", Locale: "en-US"}
	blocks := spec.Synthesize(callerSystem, env)
	if len(blocks) != 3 { // identity + guidance + caller system
		t.Fatalf("expected identity + guidance + caller system, got %d blocks: %#v", len(blocks), blocks)
	}
	for _, b := range blocks {
		if strings.Contains(b, "<env>") || strings.Contains(b, "<system-reminder>") {
			t.Fatalf("env must not be a top-level system block: %q", b)
		}
	}
	reminder := spec.EnvReminder(env)
	if !strings.Contains(reminder, "<system-reminder>\n# Environment\n") ||
		!strings.Contains(reminder, " - Timezone: America/Chicago\n") || !strings.Contains(reminder, " - Locale: en-US\n") {
		t.Fatalf("env reminder does not carry settings tz/locale: %q", reminder)
	}
	if strings.Contains(reminder, "Working directory") || strings.Contains(reminder, cwd) {
		t.Fatalf("env reminder must not duplicate the CLI's working directory: %q", reminder)
	}
	injected := append(append([]string{}, blocks[:2]...), reminder)
	for _, want := range injected {
		if !containsTarget(hide.Mask.Targets, want) {
			t.Errorf("mask targets missing real injected block %q\ntargets=%#v", want, hide.Mask.Targets)
		}
	}
	// The stale complete <env> block (old layout) must NOT be targeted.
	staleEnv := "<env>\nWorking directory: " + cwd + "\nTimezone: UTC\nDate: 2026-12-26\n</env>"
	if containsTarget(hide.Mask.Targets, staleEnv) {
		t.Errorf("mask targets still contain the legacy <env> block: %q", staleEnv)
	}
	if got := personamask.MaskText(hide.Mask, "prefix\n"+reminder+"\nsuffix"); got != "prefix\n\nsuffix" {
		t.Errorf("env reminder not masked out of response text: got %q", got)
	}

	wantHide := sumPersonaHide(injected)
	if hide.Plan.InputHide != wantHide {
		t.Errorf("Plan.InputHide = %d, want %d (identity + guidance + env reminder)",
			hide.Plan.InputHide, wantHide)
	}
	// Caller baseline for the visible floor: caller system + last user text +
	// the JSON encoding of the (nil) tool list, which marshals to "null".
	wantMin := personamask.EstimateCallerMinInputTokens(len(callerSystem[0]) + len(callerText) + len("null"))
	if hide.Plan.MinInputTokens != wantMin {
		t.Errorf("Plan.MinInputTokens = %d, want %d", hide.Plan.MinInputTokens, wantMin)
	}
}

// setting tz/locale with surrounding whitespace must be trimmed exactly like
// the kernel does, so the mask target still matches the injected reminder.
func TestResolveCragPersonaHideForTurn_TrimsTimezoneAndLocale(t *testing.T) {
	workDir := t.TempDir()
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
	reminder := spec.EnvReminder(EnvContext{Timezone: "America/Chicago", Locale: "en-US"})
	if !strings.Contains(reminder, " - Timezone: America/Chicago\n") || !strings.Contains(reminder, " - Locale: en-US\n") {
		t.Fatalf("reminder not trimmed: %q", reminder)
	}
	if !containsTarget(hide.Mask.Targets, reminder) {
		t.Errorf("mask targets missing trimmed tz/locale reminder %q\ntargets=%#v", reminder, hide.Mask.Targets)
	}
	wantHide := sumPersonaHide([]string{CLIBillingIdentity, BehaviorGuidance, reminder})
	if hide.Plan.InputHide != wantHide {
		t.Errorf("Plan.InputHide = %d, want %d", hide.Plan.InputHide, wantHide)
	}
}

// With no timezone/locale configured the harness contributes no env reminder
// (the CLI's own # Environment reminder stands) and the plan must cover only
// identity + guidance. A nil settings / nil Crag must not panic (hide is
// simply disabled there). persona_env_presets=false removes the reminder
// (and its deduction) entirely.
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
			reminder := spec.EnvReminder(EnvContext{Timezone: tc.timezone, Locale: tc.locale})
			if reminder != "" {
				t.Fatalf("fallback reminder must be empty without tz/locale: %q", reminder)
			}
			injected := []string{CLIBillingIdentity, BehaviorGuidance}
			for _, want := range injected {
				if !containsTarget(hide.Mask.Targets, want) {
					t.Errorf("mask targets missing block %q\ntargets=%#v", want, hide.Mask.Targets)
				}
			}
			if containsTarget(hide.Mask.Targets, "<env>") {
				t.Errorf("legacy <env> target must be gone")
			}
			if hide.Plan.InputHide != sumPersonaHide(injected) {
				t.Errorf("Plan.InputHide = %d, want %d", hide.Plan.InputHide, sumPersonaHide(injected))
			}
		})
	}

	t.Run("persona_env_presets disables the reminder", func(t *testing.T) {
		settings := &slotkernel.SlotKernelSettings{Crag: &slotkernel.SlotCrag{
			Enabled:           true,
			WorkingDir:        t.TempDir(),
			Timezone:          "America/Chicago",
			Locale:            "en-US",
			PersonaEnvPresets: map[string]bool{"official_full": false},
		}}
		hide := ResolveCragPersonaHideForTurn(settings, PresetOfficialFull, spec, nil, "hi", nil, nil, false, now)
		if !hide.Enabled || hide.Mask == nil {
			t.Fatalf("hide must stay enabled: %+v", hide)
		}
		if containsTarget(hide.Mask.Targets, "Timezone: America/Chicago") {
			t.Errorf("disabled env reminder must not be a mask target: %#v", hide.Mask.Targets)
		}
		if hide.Plan.InputHide != sumPersonaHide([]string{CLIBillingIdentity, BehaviorGuidance}) {
			t.Errorf("Plan.InputHide = %d, want identity+guidance only", hide.Plan.InputHide)
		}
	})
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
