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
	return PersonaHideEnabledForName(settings, string(preset))
}

// PersonaHideEnabledForName is PersonaHideEnabled keyed by a raw preset name;
// it also serves the HTTP-mimic and legacy slot (M1) injection paths so every
// injection point obeys the same independent persona_hide_presets switches.
func PersonaHideEnabledForName(settings *slotkernel.SlotKernelSettings, preset string) bool {
	if settings == nil || settings.Crag == nil {
		return false
	}
	if settings.Crag.PersonaHidePresets != nil {
		if on, ok := settings.Crag.PersonaHidePresets[preset]; ok {
			return on
		}
	}
	if settings.Crag.UsagePassthroughPresets == nil {
		return true
	}
	on, ok := settings.Crag.UsagePassthroughPresets[preset]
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
	// G4: the harness env reminder is prepended to the user turn instead of
	// living in the top-level system blocks; it is still an injected string and
	// must be masked/deducted like any other harness block.
	if reminder := spec.EnvReminder(env); strings.TrimSpace(reminder) != "" {
		trimmed := strings.TrimSpace(reminder)
		if !callerSet[trimmed] && !injected[trimmed] {
			uncached += personamask.EstimatePersonaHideTokens(reminder)
			injected[trimmed] = true
			targets = append(targets, reminder)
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

// MimicPersonaHidePreset is the persona_hide_presets key that governs the
// HTTP-mimic fallback (OAuth accounts, third-party clients): the mimic injects
// the official_full-shaped persona (billing header + identity sentence, plus
// guidance/env when system prompt injection is on), so the switch of the same
// name covers it. Unlike CRAG, the mimic path does not require a configured
// crag block: absence of settings (or of either switch map) means ON.
func MimicPersonaHideEnabled(settings *slotkernel.SlotKernelSettings) bool {
	const preset = string(PresetOfficialFull)
	if settings != nil && settings.Crag != nil {
		if settings.Crag.PersonaHidePresets != nil {
			if on, ok := settings.Crag.PersonaHidePresets[preset]; ok {
				return on
			}
		}
		if settings.Crag.UsagePassthroughPresets != nil {
			if on, ok := settings.Crag.UsagePassthroughPresets[preset]; ok {
				return on
			}
		}
	}
	return true
}

// ResolveInjectedPersonaHide builds the hide/mask plan for an injection path
// that already knows exactly which system blocks it added to the outbound
// wire body (HTTP-mimic fallback): injected = outbound system blocks the
// caller did not send. Deduction and masking follow the CRAG resolver:
// hidden tokens = floor(len/4.2) per injected block, visible floor =
// EstimateCallerMinInputTokens(callerBaselineChars), targets = injected
// blocks (>=12 chars) plus the billing header line regex.
func ResolveInjectedPersonaHide(enabled bool, injected []string, callerBaselineChars int) HideMask {
	if !enabled {
		return HideMask{}
	}
	uncached := 0
	seen := make(map[string]bool, len(injected))
	targets := make([]string, 0, len(injected))
	for _, text := range injected {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || strings.HasPrefix(trimmed, "__SYSTEM_PROMPT_DYNAMIC_BOUNDARY__") {
			continue
		}
		if !seen[trimmed] {
			seen[trimmed] = true
			uncached += personamask.EstimatePersonaHideTokens(text)
			targets = append(targets, text)
		}
	}
	if callerBaselineChars < 0 {
		callerBaselineChars = 0
	}
	plan := personamask.BoxHide(uncached, 0, 0, 0, personamask.EstimateCallerMinInputTokens(callerBaselineChars), true)
	mask := personamask.BuildConfig(targets, true, "")
	if plan.InputHide <= 0 && mask.Empty() {
		return HideMask{}
	}
	return HideMask{Enabled: true, Plan: plan, Mask: mask}
}

// MimicInjectedSystemTexts returns the outbound wire-body system block texts
// that are not present in the caller's original system blocks, in wire order.
func MimicInjectedSystemTexts(outbound []byte, callerSystem []string) []string {
	callerSet := make(map[string]bool, len(callerSystem))
	for _, c := range callerSystem {
		if t := strings.TrimSpace(c); t != "" {
			callerSet[t] = true
		}
	}
	out := make([]string, 0, 4)
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(outbound, &parsed); err != nil {
		return out
	}
	raw, ok := parsed["system"]
	if !ok || len(raw) == 0 {
		return out
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		if t := strings.TrimSpace(asString); t != "" && !callerSet[t] {
			out = append(out, asString)
		}
		return out
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return out
	}
	for _, b := range blocks {
		t := strings.TrimSpace(b.Text)
		if t == "" || callerSet[t] {
			continue
		}
		out = append(out, b.Text)
	}
	return out
}

// SystemTextsFromValue flattens the raw `system` field of an Anthropic
// request (already unmarshalled: string, []any of blocks, or nil) into the list
// of text blocks, matching what the mimic rewriter treats as caller system.
func SystemTextsFromValue(system any) []string {
	out := make([]string, 0, 4)
	switch v := system.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	case []any:
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// MimicCallerBaselineChars estimates the caller-owned input baseline (chars)
// used for the visible floor of the mimic hide plan: the caller's original
// system blocks plus the rest of the original request body (messages, tools,
// metadata) with `system` removed so injected blocks never count as caller text.
func MimicCallerBaselineChars(body []byte, callerSystem []string) int {
	chars := 0
	for _, sys := range callerSystem {
		chars += len(sys)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err == nil {
		delete(parsed, "system")
		if b, err := json.Marshal(parsed); err == nil {
			chars += len(b)
			return chars
		}
	}
	return chars + len(body)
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
	envPreset := preset
	if envPreset == "" && spec != nil {
		envPreset = spec.Mode
	}
	// G4: mirror the kernel gate — timezone/locale only reach the env context
	// (and therefore the hide targets) when persona_env_presets allows them.
	if settings != nil && settings.Crag != nil && PersonaEnvEnabled(settings, envPreset) {
		env.Timezone = strings.TrimSpace(settings.Crag.Timezone)
		env.Locale = strings.TrimSpace(settings.Crag.Locale)
	}
	return ResolveCragPersonaHide(true, spec, callerSystem, callerText, toolResults, tools, env)
}
