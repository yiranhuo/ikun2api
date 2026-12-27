// Package cragkernel implements the per-turn native Claude Code kernel
// ("crag"): every caller turn runs in an independent native `claude` process
// whose prompt is synthesized from a prompt_spec v1, whose tool calls are
// handed to the caller through a native_handoff state machine, and whose
// continuations (tool_result turns) are validated against a continuation
// ledger before a fresh native process is seeded and resumed.
package cragkernel

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// CLIBillingIdentity is the official Claude Code identity sentence used by
// the "official" and "official_full" persona presets.
const CLIBillingIdentity = "You are Claude Code, Anthropic's official CLI for Claude."

// PromptSpecVersion is the prompt_spec protocol version emitted in the
// internal prompt-spec document and the x-crag-prompt-spec-version header.
const PromptSpecVersion = 1

// MaxCustomBlocks bounds the number of custom prompt blocks accepted.
const MaxCustomBlocks = 64

// MaxIdentityLen bounds the sanitized identity sentence length.
const MaxIdentityLen = 512

// PersonaPreset selects how the kernel synthesizes the system prompt handed to
// the native CLI through the SDK initialize control request.
type PersonaPreset string

const (
	// PresetOfficial keeps the official identity sentence plus the caller's
	// system blocks.
	PresetOfficial PersonaPreset = "official"
	// PresetOfficialFull is the default: official identity, behavior guidance,
	// an environment section and the caller's system blocks.
	PresetOfficialFull PersonaPreset = "official_full"
	// PresetZero strips the official prompt and identity entirely; only the
	// caller's system blocks survive, byte-for-byte (modulo block splitting).
	PresetZero PersonaPreset = "zero"
	// PresetCustom replaces the harness-owned blocks with operator-supplied
	// custom blocks (settings crag.custom_blocks); the caller system blocks are
	// still appended unless the caller_system policy is "replace" (settings
	// crag.caller_system_policy), in which case only the custom blocks survive.
	PresetCustom PersonaPreset = "custom"
)

// Valid reports whether p is one of the four presets.
func (p PersonaPreset) Valid() bool {
	switch p {
	case PresetOfficial, PresetOfficialFull, PresetZero, PresetCustom:
		return true
	}
	return false
}

// IdentitySpec controls where the identity sentence goes.
type IdentitySpec struct {
	Text          string `json:"text"`
	InSystem      bool   `json:"in_system"`
	InBilling     bool   `json:"in_billing"`
	BillingKey    string `json:"billing_key,omitempty"`
	BillingFormat string `json:"billing_format,omitempty"`
}

// SectionsSpec toggles the harness-owned guidance and environment sections.
type SectionsSpec struct {
	Guidance    bool `json:"behavior_guidance"`
	Environment bool `json:"environment"`
}

// CallerSystemSpec controls what happens to the caller's `system` blocks.
type CallerSystemSpec struct {
	Policy                string `json:"policy"` // "preserve" | "replace"
	StripOfficialIdentity bool   `json:"strip_official_identity"`
}

// CustomBlock is one text block of the "custom" preset.
type CustomBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// EnvSpec carries optional environment metadata injected by the harness.
type EnvSpec struct {
	Enabled  bool   `json:"enabled"`
	Timezone string `json:"timezone,omitempty"`
	Locale   string `json:"locale,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
}

// PromptSpec is prompt_spec v1: the complete description of the system prompt
// that the kernel synthesizes for a turn.
type PromptSpec struct {
	Version         int              `json:"version"`
	Mode            PersonaPreset    `json:"mode"`
	Identity        IdentitySpec     `json:"identity"`
	Sections        SectionsSpec     `json:"sections"`
	CallerSystem    CallerSystemSpec `json:"caller_system"`
	CustomBlocks    []CustomBlock    `json:"custom_blocks,omitempty"`
	Env             EnvSpec          `json:"env"`
	NativeToolsMode string           `json:"native_tools_mode"`
	BuiltinTaskKind string           `json:"builtin_task_kind,omitempty"`
}

// BehaviorGuidance is the harness-owned guidance paragraph injected by the
// "official_full" preset. It is deliberately compact and must never disclose
// the proxy/gateway: an upstream request should read like a normal Claude Code
// turn. The native CLI keeps its own tool-use policy; this only describes how
// tool results reach the assistant.
const BehaviorGuidance = "Tool calls are handed to the caller and their results arrive in a later turn; never repeat a tool call whose result you already received. " +
	"Answer directly and use the caller's tools when they are needed."

// DefaultPromptSpec returns prompt_spec v1 with the default persona
// ("official_full").
func DefaultPromptSpec() *PromptSpec {
	return &PromptSpec{
		Version: PromptSpecVersion,
		Mode:    PresetOfficialFull,
		Identity: IdentitySpec{
			Text:          CLIBillingIdentity,
			InSystem:      true,
			InBilling:     false,
			BillingKey:    "",
			BillingFormat: "",
		},
		Sections: SectionsSpec{Guidance: true, Environment: true},
		CallerSystem: CallerSystemSpec{
			Policy:                "preserve",
			StripOfficialIdentity: true,
		},
		Env:             EnvSpec{Enabled: true},
		NativeToolsMode: "caller",
		BuiltinTaskKind: "auto_mode_classifier",
	}
}

// PromptSpecForPreset returns the canonical spec for a persona preset.
func PromptSpecForPreset(p PersonaPreset) *PromptSpec {
	s := DefaultPromptSpec()
	switch p {
	case PresetOfficial:
		s.Mode = PresetOfficial
		s.Sections = SectionsSpec{Guidance: false, Environment: false}
		s.Env.Enabled = false
	case PresetOfficialFull:
		s.Mode = PresetOfficialFull
	case PresetZero:
		s.Mode = PresetZero
		s.Identity = IdentitySpec{Text: CLIBillingIdentity, InSystem: false, InBilling: true, BillingKey: "prompt", BillingFormat: "angle"}
		s.Sections = SectionsSpec{Guidance: false, Environment: false}
		s.Env.Enabled = false
		s.CallerSystem.Policy = "preserve"
		s.CallerSystem.StripOfficialIdentity = true
	case PresetCustom:
		s.Mode = PresetCustom
		s.Identity = IdentitySpec{Text: "", InSystem: false, InBilling: false}
		s.Sections = SectionsSpec{Guidance: false, Environment: false}
		s.Env.Enabled = false
		s.CallerSystem.Policy = "preserve"
		s.CallerSystem.StripOfficialIdentity = true
	}
	return s
}

// sanitizeText trims and bounds a single-line text field.
func sanitizeText(s string, max int) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) > max {
		s = s[:max]
	}
	return s
}

// Sanitize validates and normalizes a PromptSpec in place. Invalid values are
// replaced with safe defaults rather than rejected so that a bad admin
// override can never break every request.
func (s *PromptSpec) Sanitize() {
	if s == nil {
		return
	}
	if s.Version == 0 {
		s.Version = PromptSpecVersion
	}
	if !s.Mode.Valid() {
		s.Mode = PresetOfficialFull
	}
	s.Identity.Text = sanitizeText(s.Identity.Text, MaxIdentityLen)
	if s.Identity.Text == "" {
		s.Identity.Text = CLIBillingIdentity
	}
	if s.Identity.BillingKey == "" {
		s.Identity.BillingKey = "prompt"
	}
	switch s.Identity.BillingFormat {
	case "", "angle":
		if s.Identity.BillingFormat == "" {
			s.Identity.BillingFormat = "angle"
		}
	default:
		s.Identity.BillingFormat = "angle"
	}
	switch s.CallerSystem.Policy {
	case "preserve", "replace":
	default:
		s.CallerSystem.Policy = "preserve"
	}
	if len(s.CustomBlocks) > MaxCustomBlocks {
		s.CustomBlocks = s.CustomBlocks[:MaxCustomBlocks]
	}
	for i := range s.CustomBlocks {
		s.CustomBlocks[i].Type = "text"
		s.CustomBlocks[i].Text = strings.TrimSpace(s.CustomBlocks[i].Text)
	}
	s.Env.Timezone = sanitizeText(s.Env.Timezone, 128)
	s.Env.Locale = sanitizeText(s.Env.Locale, 64)
	s.Env.Cwd = sanitizeText(s.Env.Cwd, 512)
	s.NativeToolsMode = sanitizeText(s.NativeToolsMode, 32)
	switch s.NativeToolsMode {
	case "caller", "preserve_native", "merge_native":
	default:
		s.NativeToolsMode = "caller"
	}
}

// hasOfficialIdentity reports whether a caller system block repeats the
// official identity sentence.
func hasOfficialIdentity(block string) bool {
	return strings.TrimSpace(block) == CLIBillingIdentity
}

// isBillingHeaderLine reports whether a caller system block is a billing
// header that must never be replayed to the provider.
func isBillingHeaderLine(block string) bool {
	return strings.HasPrefix(strings.TrimSpace(block), "x-anthropic-billing-header:")
}

// EnvContext is the per-turn environment used to render the environment
// section of the synthesized system prompt.
type EnvContext struct {
	Cwd      string
	Timezone string
	Locale   string
	Now      time.Time
}

// Synthesize renders the final ordered system blocks for the native CLI's
// initialize.systemPrompt given the caller's own system blocks.
func (s *PromptSpec) Synthesize(callerSystem []string, env EnvContext) []string {
	if s == nil {
		return append([]string(nil), callerSystem...)
	}
	// Defensive copy of sanitized values without mutating the caller's spec.
	spec := *s
	spec.Sanitize()
	s = &spec

	out := make([]string, 0, len(callerSystem)+4)
	id := s.Identity.Text

	switch s.Mode {
	case PresetZero:
		// Zero preset: no persona prose in system; the only harness-owned block
		// is the billing header carrying the CLI identity in the billing field
		// (mirrors vm2api: `x-anthropic-billing-header: <billing> prompt=<identity>`).
		if s.Identity.InBilling && id != "" {
			out = append(out, renderBillingIdentityBlock(id, s.Identity.BillingKey, s.Identity.BillingFormat))
		}
	case PresetCustom:
		for _, b := range s.CustomBlocks {
			if t := strings.TrimSpace(b.Text); t != "" {
				out = append(out, t)
			}
		}
		if len(out) == 0 && s.Identity.InSystem && id != "" {
			out = append(out, id)
		}
	case PresetOfficial:
		if s.Identity.InSystem && id != "" {
			out = append(out, id)
		}
	default: // PresetOfficialFull
		if s.Identity.InSystem && id != "" {
			out = append(out, id)
		}
		if s.Sections.Guidance {
			out = append(out, BehaviorGuidance)
		}
		// G4: the environment section is never a top-level system block. In the
		// official 2.1.353 capture layout it lives in the user turn's
		// <system-reminder> (the native CLI emits its own # Environment reminder
		// there); the harness only adds the operator-configured timezone/locale
		// lines via EnvReminder so the two do not duplicate each other.
	}

	for _, c := range callerSystem {
		block := strings.TrimSpace(c)
		if block == "" || isBillingHeaderLine(block) {
			continue
		}
		if s.CallerSystem.StripOfficialIdentity && hasOfficialIdentity(block) {
			continue
		}
		if s.CallerSystem.Policy == "replace" {
			// replace: the spec (harness-owned or custom blocks) owns the system
			// prompt; caller system blocks are dropped entirely instead of being
			// appended after them.
			continue
		}
		out = append(out, c)
	}
	return out
}

// renderBillingIdentityBlock renders the billing-header system block that carries
// the CLI identity for the zero preset (synthesized/HTTP path only; the native
// CLI emits its own billing line in the slot path).
func renderBillingIdentityBlock(identity, key, format string) string {
	if key == "" {
		key = "prompt"
	}
	val := identity
	switch format {
	case "bare":
	default: // angle
		val = "<" + identity + ">"
	}
	return "x-anthropic-billing-header: <billing> " + key + "=" + val
}

// EnvReminder renders the harness env contribution for one turn in the
// official 2.1.353 layout: inside the user message's <system-reminder>, never
// as a top-level system block. The native CLI already emits its own
// "# Environment" reminder (working directory, platform, shell), so the
// harness contributes only the operator-configured timezone/locale lines the
// CLI cannot know; with nothing configured the reminder is empty.
func (s *PromptSpec) EnvReminder(env EnvContext) string {
	if s == nil {
		return ""
	}
	spec := *s
	spec.Sanitize()
	s = &spec
	if !s.Sections.Environment || !s.Env.Enabled {
		return ""
	}
	return renderEnvironment(env, s.Env)
}

func renderEnvironment(env EnvContext, spec EnvSpec) string {
	tz := strings.TrimSpace(env.Timezone)
	if tz == "" {
		tz = strings.TrimSpace(spec.Timezone)
	}
	locale := strings.TrimSpace(env.Locale)
	if locale == "" {
		locale = strings.TrimSpace(spec.Locale)
	}
	if tz == "" && locale == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("<system-reminder>\n# Environment\n")
	if tz != "" {
		fmt.Fprintf(&b, " - Timezone: %s\n", tz)
	}
	if locale != "" {
		fmt.Fprintf(&b, " - Locale: %s\n", locale)
	}
	b.WriteString("</system-reminder>")
	return b.String()
}

// PersonaEnvEnabled reports whether the harness env contribution is on for the
// preset: persona_env_presets[preset] when set, otherwise enabled only for
// official_full (the preset that carries the full harness persona).
func PersonaEnvEnabled(settings *slotkernel.SlotKernelSettings, preset PersonaPreset) bool {
	if settings != nil && settings.Crag != nil && settings.Crag.PersonaEnvPresets != nil {
		if on, ok := settings.Crag.PersonaEnvPresets[string(preset)]; ok {
			return on
		}
	}
	return preset == PresetOfficialFull
}

// ErrInvalidPromptSpec is returned when a spec cannot be decoded.
var ErrInvalidPromptSpec = errors.New("cragkernel: invalid prompt spec")

// CheckPromptSpec validates a spec decoded from settings JSON and returns a
// descriptive error (unlike Sanitize, which repairs).
func CheckPromptSpec(s *PromptSpec) error {
	if s == nil {
		return nil
	}
	if s.Version != 0 && s.Version != PromptSpecVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrInvalidPromptSpec, s.Version)
	}
	if s.Mode != "" && !s.Mode.Valid() {
		return fmt.Errorf("%w: mode %q must be official|official_full|zero|custom", ErrInvalidPromptSpec, s.Mode)
	}
	if len(s.CustomBlocks) > MaxCustomBlocks {
		return fmt.Errorf("%w: too many custom_blocks (%d > %d)", ErrInvalidPromptSpec, len(s.CustomBlocks), MaxCustomBlocks)
	}
	switch s.CallerSystem.Policy {
	case "", "preserve", "replace":
	default:
		return fmt.Errorf("%w: caller_system.policy %q must be preserve|replace", ErrInvalidPromptSpec, s.CallerSystem.Policy)
	}
	if len(s.Identity.Text) > MaxIdentityLen*4 {
		return fmt.Errorf("%w: identity text too long", ErrInvalidPromptSpec)
	}
	switch s.NativeToolsMode {
	case "", "caller", "preserve_native", "merge_native":
	default:
		return fmt.Errorf("%w: native_tools_mode %q must be caller|preserve_native|merge_native", ErrInvalidPromptSpec, s.NativeToolsMode)
	}
	return nil
}
