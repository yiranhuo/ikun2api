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
