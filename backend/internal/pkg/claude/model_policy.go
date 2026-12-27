package claude

import "strings"

// ModelPolicy is the per-model shaping table for the slot kernel (CRAG + M1).
// It centralises the facts the gateway has to know before handing a caller's
// request to the native Claude Code CLI: which thinking modes a model accepts,
// whether output_config.effort / context_management apply, and the model's
// default / maximum output token budget.
//
// The table follows the same model catalogue the HTTP gateway already trusts
// (effort_catalog.go, gateway_request.go validateClaude55Request) and the
// vm2api model_policy_seed.json reference:
//
//   - Haiku 4.5 and earlier never accept thinking.type=adaptive → converted to
//     enabled + budget_tokens (default 8192, effort-based when effort is set).
//   - Claude 5 / Opus 4.7+ default (when the caller omits thinking) to adaptive
//     with display omitted (the native CLI 2.1.353 sends display=omitted for
//     these models itself; the gateway only sends the adaptive reset frame).
//   - Non-official callers get effort=high by default on models that accept
//     effort (Caller sets nothing → ParseRequestOptions fills "high").
//   - max_tokens missing → model default; above the model cap → clamped to cap.
//
// Unknown / aliased models are left untouched (no shaping) so user-defined
// model mappings never get rewritten by guesswork.
type ModelPolicy struct {
	Family string
	// AdaptiveCapable: model accepts (or defaults to) thinking.type=adaptive.
	AdaptiveCapable bool
	// AdaptiveOnly: model rejects thinking.type=enabled (Claude 5.5+ family).
	AdaptiveOnly bool
	// DefaultAdaptive: when the caller omits thinking entirely, the kernel
	// explicitly selects adaptive (Claude 5 / Opus 4.7+ family).
	DefaultAdaptive bool
	// Effort: model accepts output_config.effort.
	Effort bool
	// ContextManagement: model accepts context_management edits
	// (clear_thinking_20251015). Models without it are never sent the clear
	// edit; callers requesting one are rejected explicitly (HTTP fallback).
	ContextManagement bool
	DefaultMaxTokens  int
	MaxTokensCap      int
	// DefaultEffort is written when the caller omits output_config.effort.
	DefaultEffort string
	// ThinkingFallbackBudget is the budget used when an enabled/adaptive
	// request has to be converted to enabled+budget without an effort hint.
	ThinkingFallbackBudget int
	// DefaultAdaptiveDisplay is the display value the model uses for adaptive
	// thinking when the caller did not pick one ("omitted" for Claude 5 /
	// Opus 4.7+). Recorded on SlotTurn for observability / tests; the native
	// CLI owns the wire value.
	DefaultAdaptiveDisplay string
}

// MinThinkingBudget / MaxAutoThinkingBudget bound converted budgets.
const (
	MinThinkingBudget      = 1024
	MaxAutoThinkingBudget  = 32768
	defaultFallbackBudget  = 8192
	defaultAutoMaxTokens   = 32000
	defaultLegacyMaxTokens = 8192
)

var modelPolicies = []struct {
	family string
	p      ModelPolicy
}{
	// Claude 5.5 / 5.6 family: adaptive-only, 128K default/cap, effort default high.
	{"claude-opus-5-6", ModelPolicy{AdaptiveCapable: true, AdaptiveOnly: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 128000, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-opus-5-5", ModelPolicy{AdaptiveCapable: true, AdaptiveOnly: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 128000, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-sonnet-5-6", ModelPolicy{AdaptiveCapable: true, AdaptiveOnly: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 128000, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-sonnet-5-5", ModelPolicy{AdaptiveCapable: true, AdaptiveOnly: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 128000, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-haiku-5-5", ModelPolicy{AdaptiveCapable: true, AdaptiveOnly: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 100000, MaxTokensCap: 100000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-fable-5-2", ModelPolicy{AdaptiveCapable: true, AdaptiveOnly: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 128000, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-mythos-5-2", ModelPolicy{AdaptiveCapable: true, AdaptiveOnly: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 128000, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	// Claude 5 (non-5.5) family.
	{"claude-opus-5", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-sonnet-5", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 64000, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-fable-5-1", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-fable-5", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-mythos-5", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-mythos-preview", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	// Opus 4.7 / 4.8: adaptive default, 128K cap.
	{"claude-opus-4-8", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	{"claude-opus-4-7", ModelPolicy{AdaptiveCapable: true, DefaultAdaptive: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget, DefaultAdaptiveDisplay: "omitted"}},
	// Opus / Sonnet 4.6 / 4.5: adaptive-capable, but the native CLI default for a
	// missing thinking field stays enabled+budget (official 2.1.353 capture).
	{"claude-opus-4-6", ModelPolicy{AdaptiveCapable: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 128000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget}},
	{"claude-opus-4-5", ModelPolicy{AdaptiveCapable: true, Effort: true, ContextManagement: true, DefaultMaxTokens: defaultAutoMaxTokens, MaxTokensCap: 64000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget}},
	{"claude-sonnet-4-6", ModelPolicy{AdaptiveCapable: true, Effort: true, ContextManagement: true, DefaultMaxTokens: 16384, MaxTokensCap: 64000, DefaultEffort: "high", ThinkingFallbackBudget: defaultFallbackBudget}},
	// Haiku 4.5 and earlier: enabled-only, no effort, no context management.
	{"claude-haiku-4-5", ModelPolicy{DefaultMaxTokens: defaultLegacyMaxTokens, MaxTokensCap: 64000, ThinkingFallbackBudget: 4096}},
	{"claude-sonnet-4-5", ModelPolicy{ContextManagement: true, DefaultMaxTokens: 16384, MaxTokensCap: 64000, ThinkingFallbackBudget: 4096}},
	{"claude-3-7-sonnet", ModelPolicy{ContextManagement: true, DefaultMaxTokens: defaultLegacyMaxTokens, MaxTokensCap: 64000, ThinkingFallbackBudget: 4096}},
	{"claude-3-5-sonnet", ModelPolicy{DefaultMaxTokens: defaultLegacyMaxTokens, MaxTokensCap: 64000, ThinkingFallbackBudget: 4096}},
	{"claude-3-5-haiku", ModelPolicy{DefaultMaxTokens: defaultLegacyMaxTokens, MaxTokensCap: 64000, ThinkingFallbackBudget: 4096}},
	{"claude-3-opus", ModelPolicy{DefaultMaxTokens: defaultLegacyMaxTokens, MaxTokensCap: 32000, ThinkingFallbackBudget: 4096}},
	{"claude-3-sonnet", ModelPolicy{DefaultMaxTokens: defaultLegacyMaxTokens, MaxTokensCap: 64000, ThinkingFallbackBudget: 4096}},
	{"claude-3-haiku", ModelPolicy{DefaultMaxTokens: defaultLegacyMaxTokens, MaxTokensCap: 64000, ThinkingFallbackBudget: 4096}},
}

// ModelPolicyFor returns the shaping policy for a model ID (after provider /
// date suffix normalisation). ok=false for models outside the catalogue.
func ModelPolicyFor(model string) (ModelPolicy, bool) {
	id := normalizePolicyModelID(model)
	if id == "" {
		return ModelPolicy{}, false
	}
	for _, entry := range modelPolicies {
		if id == entry.family || strings.HasPrefix(id, entry.family+"-") {
			p := entry.p
			p.Family = entry.family
			return p, true
		}
	}
	return ModelPolicy{}, false
}

func normalizePolicyModelID(model string) string {
	id := normalizeEffortModelID(model)
	// OpenRouter-style dotted minor versions (claude-haiku-4.5, opus-4.7, ...).
	for _, pair := range [][2]string{{"4.5", "4-5"}, {"4.6", "4-6"}, {"4.7", "4-7"}, {"4.8", "4-8"}, {"5.1", "5-1"}, {"5.2", "5-2"}, {"5.5", "5-5"}, {"5.6", "5-6"}} {
		id = strings.Replace(id, pair[0], pair[1], 1)
	}
	for _, suffix := range []string{":0", "-v1:0", "-v1"} {
		id = strings.TrimSuffix(id, suffix)
	}
	return id
}

// EffortToThinkingBudget maps an output_config.effort level to a thinking
// budget when an adaptive request has to be converted to enabled+budget for a
// model family that does not accept adaptive thinking.
func EffortToThinkingBudget(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "minimal", "min":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh", "extra_high", "max", "ultra":
		return MaxAutoThinkingBudget
	}
	return 0
}

// ClampThinkingBudget keeps a converted budget inside [MinThinkingBudget,
// maxTokens-1] (when maxTokens is known and large enough) and below
// MaxAutoThinkingBudget.
func ClampThinkingBudget(budget, maxTokens int) int {
	if budget < MinThinkingBudget {
		budget = MinThinkingBudget
	}
	if budget > MaxAutoThinkingBudget {
		budget = MaxAutoThinkingBudget
	}
	if maxTokens > MinThinkingBudget && budget > maxTokens-1 {
		budget = maxTokens - 1
	}
	return budget
}

// ThinkingShape is the result of shaping a caller's thinking parameters for a
// specific model.
type ThinkingShape struct {
	Type    string // "" | "disabled" | "enabled" | "adaptive" | "between_tools"
	Budget  *int   // nil = leave native default; 0 = disabled; >0 = enabled budget
	Display string // "omitted" | "summarized" | "" where "" = model default
	// Converted is true when the caller's requested mode was rewritten to a
	// mode the model actually accepts.
	Converted bool
}

// ShapeThinking applies the model policy to a caller's thinking request.
//
// Rules:
//   - disabled → disabled (budget 0), any model.
//   - adaptive on a model that cannot do adaptive (Haiku 4.5 and earlier) →
//     enabled + budget (effort-based, else the model's fallback budget).
//   - enabled (with or without budget) on an adaptive-only model → adaptive.
//   - enabled without budget on other models → enabled + 31999 (legacy default).
//   - thinking omitted on a DefaultAdaptive model → adaptive with display
//     omitted (unless the caller picked display).
//   - thinking omitted on a legacy (non-adaptive) model → enabled + fallback
//     budget (the native CLI would otherwise use a budget larger than the
//     shaped max_tokens).
//
// Unknown models (policy ok=false) keep the historical parse: disabled→0,
// enabled→budget (default 31999), adaptive→no frame.
func ShapeThinking(model string, thinkingType string, budget *int, display string, effort string, maxTokens int) ThinkingShape {
	policy, known := ModelPolicyFor(model)
	out := ThinkingShape{Type: thinkingType, Display: display}

	if !known {
		switch thinkingType {
		case "disabled":
			z := 0
			out.Budget = &z
		case "enabled":
			b := 31999
			if budget != nil && *budget > 0 {
				b = *budget
			}
			out.Budget = &b
		}
		return out
	}

	if policy.DefaultAdaptive && out.Display == "" {
		out.Display = policy.DefaultAdaptiveDisplay
	}
	switch thinkingType {
	case "disabled":
		z := 0
		out.Budget = &z
		return out
	case "enabled":
		if policy.AdaptiveOnly {
			// Claude 5.5+ rejects enabled; the model's only thinking mode is adaptive.
			out.Type = "adaptive"
			out.Budget = nil
			out.Converted = true
			if out.Display == "" {
				out.Display = policy.DefaultAdaptiveDisplay
			}
			return out
		}
		b := 31999
		if budget != nil && *budget > 0 {
			b = *budget
		}
		if !policy.AdaptiveCapable && budget == nil {
			b = policy.ThinkingFallbackBudget
			if b <= 0 {
				b = defaultFallbackBudget
			}
		} else if !policy.AdaptiveCapable && budget != nil && *budget <= 0 {
			b = policy.ThinkingFallbackBudget
			if b <= 0 {
				b = defaultFallbackBudget
			}
		}
		if eff := EffortToThinkingBudget(effort); eff > 0 && !policy.AdaptiveCapable {
			b = eff
		}
		b = ClampThinkingBudget(b, maxTokens)
		out.Budget = &b
		return out
	case "adaptive":
		if !policy.AdaptiveCapable {
			b := EffortToThinkingBudget(effort)
			if b <= 0 {
				b = policy.ThinkingFallbackBudget
				if b <= 0 {
					b = defaultFallbackBudget
				}
			}
			b = ClampThinkingBudget(b, maxTokens)
			out.Type = "enabled"
			out.Budget = &b
			out.Converted = true
			// Legacy haiku ignores display; keep whatever the caller sent.
			return out
		}
		// adaptive-capable: no budget frame; caller display wins, else model default.
		out.Budget = nil
		return out
	case "":
		if policy.DefaultAdaptive {
			out.Type = "adaptive"
			out.Budget = nil
			return out
		}
		if !policy.AdaptiveCapable {
			b := policy.ThinkingFallbackBudget
			if b <= 0 {
				b = defaultFallbackBudget
			}
			b = ClampThinkingBudget(b, maxTokens)
			out.Type = "enabled"
			out.Budget = &b
			return out
		}
		// adaptive-capable, native default stays (no frame).
		out.Budget = nil
		return out
	default:
		// "between_tools" or unknown types are passed through unchecked by the
		// kernel; the native CLI / HTTP fallback decides.
		return out
	}
}
