package cragkernel

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/personamask"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// HideMask is the per-turn hidden-injection plan: how many injected persona
// tokens to deduct from the client-visible usage and which injected strings to
// mask out of the response body/stream. Mirrors vm2api resolvePersonaHideAndMask.
type HideMask struct {
	Enabled bool
	Plan    personamask.HidePlan
	Mask    *personamask.Config
}

// PersonaHideEnabled reports whether hidden-injection (usage deduction +
// response masking) is enabled for the given preset in operator settings.
// Hidden injection is ON by default whenever crag is configured: an absent
// usage_passthrough_presets map (or an absent entry for this preset) means
// hidden. Operators opt out per preset with {"official_full": false}.
func PersonaHideEnabled(settings *slotkernel.SlotKernelSettings, preset PersonaPreset) bool {
	if settings == nil || settings.Crag == nil {
		return false
	}
	if settings.Crag.UsagePassthroughPresets == nil {
		return true
	}
	on, ok := settings.Crag.UsagePassthroughPresets[string(preset)]
	if !ok {
		return true
	}
	return on
}

// ResolveCragPersonaHide computes the per-turn hide/mask plan from the prompt
// spec that the kernel will synthesize for this turn.
//
//   - injected blocks = synthesized system blocks the caller did not send
//     (persona identity / behavior guidance / env / custom blocks / zero
//     billing identity line).
//   - hide tokens = sum of estimatePersonaHideTokens(block) over injected blocks
//     (conservative floor(len/4.2), same as vm2api).
//   - min visible input = estimateCallerMinInputTokens(caller baseline chars),
//     where the baseline is caller system blocks + last user text + tool
//     results/tools (caller-owned content the client may legitimately see).
//   - mask targets = injected blocks (≥12 chars exact, ≥60-char paragraphs) plus
//     the billing header line regex; replacement "" (strip).
//
// enabled is decided by the caller (preset switch + official-client exemption).
func ResolveCragPersonaHide(enabled bool, spec *PromptSpec, callerSystem []string, callerText string, toolResults []slotkernel.SlotToolResult, tools []slotkernel.MCPTool, env EnvContext) HideMask {
	if !enabled || spec == nil {
		return HideMask{}
	}
	synthesized := spec.Synthesize(callerSystem, env)

	callerSet := make(map[string]bool, len(callerSystem)+1)
	for _, c := range callerSystem {
		t := strings.TrimSpace(c)
		if t == "" || isBillingHeaderLine(t) || hasOfficialIdentity(t) {
			continue
		}
		callerSet[t] = true
	}
	if t := strings.TrimSpace(callerText); t != "" {
		callerSet[t] = true
	}

	uncached := 0
	targets := make([]string, 0, len(synthesized)+2)
	injected := make(map[string]bool)
	for _, block := range synthesized {
		text := block
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || strings.HasPrefix(trimmed, "__SYSTEM_PROMPT_DYNAMIC_BOUNDARY__") {
			continue
		}
		if callerSet[trimmed] && !isBillingHeaderLine(trimmed) {
			continue
		}
		uncached += personamask.EstimatePersonaHideTokens(text)
		if !injected[trimmed] {
			injected[trimmed] = true
			targets = append(targets, text)
		}
	}
	// Do not mask the caller's own text even if it happens to repeat an
	// injected function's generic sentence.
	for caller := range callerSet {
		delete(injected, caller)
	}

	// Official presets always carry the canonical identity sentence; add it (and
	// the behavior guidance when enabled) as mask targets even if the caller's
	// system blocks were dropped by policy, so verbatim echoes still get masked.
	if spec.Mode == PresetOfficial || spec.Mode == PresetOfficialFull {
		if _, ok := injected[strings.TrimSpace(CLIBillingIdentity)]; !ok && !callerSet[strings.TrimSpace(CLIBillingIdentity)] {
			if spec.Identity.InSystem && spec.Identity.Text == CLIBillingIdentity {
				targets = append(targets, CLIBillingIdentity)
				uncached += personamask.EstimatePersonaHideTokens(CLIBillingIdentity)
				injected[strings.TrimSpace(CLIBillingIdentity)] = true
			}
		}
		if spec.Sections.Guidance {
			if _, ok := injected[strings.TrimSpace(BehaviorGuidance)]; !ok && !callerSet[strings.TrimSpace(BehaviorGuidance)] {
				targets = append(targets, BehaviorGuidance)
				uncached += personamask.EstimatePersonaHideTokens(BehaviorGuidance)
				injected[strings.TrimSpace(BehaviorGuidance)] = true
			}
		}
	}

	// Caller baseline chars for the visible floor (caller-owned content the
	// client may legitimately see: its system blocks, last user turn, echoed
	// tool results and tool definitions).
	chars := 0
	for _, c := range callerSystem {
		chars += len(c)
	}
	chars += len(callerText)
	for _, tr := range toolResults {
		chars += len(tr.ToolUseID) + len(tr.Content)
	}
	if b, err := json.Marshal(tools); err == nil {
		chars += len(b)
	}

	plan := personamask.BoxHide(uncached, 0, 0, 0, personamask.EstimateCallerMinInputTokens(chars), true)
	mask := personamask.BuildConfig(targets, true, "")
	if plan.InputHide <= 0 && mask.Empty() {
		return HideMask{}
	}
	return HideMask{Enabled: true, Plan: plan, Mask: mask}
}

// ResolveCragPersonaHideForTurn is the service-layer entry point: it applies the
// operator switch (usage_passthrough_presets[preset]) and the official-client
// exemption, resolves the working directory exactly like the kernel does and
// computes the hide/mask plan for this turn.
func ResolveCragPersonaHideForTurn(settings *slotkernel.SlotKernelSettings, preset PersonaPreset, spec *PromptSpec, callerSystem []string, callerText string, toolResults []slotkernel.SlotToolResult, tools []slotkernel.MCPTool, officialClient bool, now time.Time) HideMask {
	if officialClient || !PersonaHideEnabled(settings, preset) {
		return HideMask{}
	}
	fallback := DefaultCragWorkingDir
	cwd := resolveCragWorkingDir(settings, fallback)
	env := EnvContext{Cwd: cwd, Now: now}
	// Must mirror the env the kernel feeds to spec.Synthesize (kernel.go
	// runTurn), otherwise the mask plan targets a different <env> block than
	// the one actually injected and that block leaks verbatim.
	if settings != nil && settings.Crag != nil {
		env.Timezone = strings.TrimSpace(settings.Crag.Timezone)
		env.Locale = strings.TrimSpace(settings.Crag.Locale)
	}
	return ResolveCragPersonaHide(true, spec, callerSystem, callerText, toolResults, tools, env)
}
