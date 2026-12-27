package slotkernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// CanaryConfig is the persisted configuration/state of the mimic template
// canary (P1-2). Candidate is the candidate system prompt blocks config JSON
// (same format as claude_oauth_system_prompt_blocks). Percent 0..100 splits
// accounts deterministically (accountID % 100 < Percent → candidate). Tripped
// is sticky until an operator resets it (or configures a new candidate).
type CanaryConfig struct {
	Candidate     string `json:"candidate,omitempty"`
	Percent       int    `json:"percent"`
	Tripped       bool   `json:"tripped,omitempty"`
	TrippedAt     int64  `json:"tripped_at,omitempty"` // unix milliseconds
	TrippedReason string `json:"tripped_reason,omitempty"`
}

// CanarySnapshot is the admin-visible view of the canary controller.
type CanarySnapshot struct {
	Active              bool   `json:"active"`
	CandidateConfigured bool   `json:"candidate_configured"`
	Percent             int    `json:"percent"`
	Tripped             bool   `json:"tripped"`
	TrippedAt           int64  `json:"tripped_at,omitempty"`
	TrippedReason       string `json:"tripped_reason,omitempty"`
	CandidateRequests   int64  `json:"candidate_requests"`
	StableRequests      int64  `json:"stable_requests"`
	// G11: CRAG persona canary (persona_preset / custom_blocks) shares the same
	// controller, bucket and auto-trip state as the mimic template candidate.
	CragCandidateConfigured bool   `json:"crag_candidate_configured"`
	CragCandidateRequests   int64  `json:"crag_candidate_requests"`
	CragStableRequests      int64  `json:"crag_stable_requests"`
	CandidateKind           string `json:"candidate_kind,omitempty"` // "mimic-blocks" | "crag-persona" | "both" | ""
}

// CanaryDecision is returned by TemplateCanary.Decide for one request.
type CanaryDecision struct {
	UseCandidate bool
	Reason       string
	Blocks       string
}

// CragCanaryBlock is one harness block of a CRAG persona candidate template.
type CragCanaryBlock struct {
	Text string `json:"text"`
}

// CragCanaryCandidate is the G11 CRAG persona template a canary candidate may
// carry: a persona preset name and/or custom harness blocks (and optionally a
// caller-system policy). Candidate format for the admin API, as a JSON object
// (distinct from the mimic blocks array):
//
//	{"persona_preset":"official_full","custom_blocks":[{"text":"..."}],"caller_system_policy":"preserve"}
type CragCanaryCandidate struct {
	PersonaPreset      string            `json:"persona_preset,omitempty"`
	CustomBlocks       []CragCanaryBlock `json:"custom_blocks,omitempty"`
	CallerSystemPolicy string            `json:"caller_system_policy,omitempty"`
}

// ValidCragCanaryPresets are the persona presets a CRAG canary candidate may name.
var ValidCragCanaryPresets = map[string]bool{"official": true, "official_full": true, "zero": true, "custom": true}

// ErrNotCragCanaryCandidate is returned when a canary candidate is not a CRAG
// persona object (e.g. the mimic blocks array).
var ErrNotCragCanaryCandidate = errors.New("slotkernel: canary candidate is not a CRAG persona object")

// ParseCragCanaryCandidate parses a canary candidate string as a CRAG persona
// template. Returns ErrNotCragCanaryCandidate when the value is not a JSON
// object carrying persona_preset/custom_blocks (the mimic blocks array form is
// left to the mimic path). Unknown keys are rejected so a typo cannot silently
// drop a field.
func ParseCragCanaryCandidate(raw string) (*CragCanaryCandidate, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return nil, ErrNotCragCanaryCandidate
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var c CragCanaryCandidate
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("slotkernel: invalid CRAG canary candidate: %w", err)
	}
	if c.PersonaPreset != "" && !ValidCragCanaryPresets[c.PersonaPreset] {
		return nil, fmt.Errorf("slotkernel: invalid CRAG canary persona_preset %q (must be official, official_full, zero or custom)", c.PersonaPreset)
	}
	switch c.CallerSystemPolicy {
	case "", "preserve", "replace":
	default:
		return nil, fmt.Errorf("slotkernel: invalid CRAG canary caller_system_policy %q (must be preserve or replace)", c.CallerSystemPolicy)
	}
	if len(c.CustomBlocks) > 64 {
		return nil, fmt.Errorf("slotkernel: CRAG canary candidate has %d custom_blocks (max 64)", len(c.CustomBlocks))
	}
	for i, b := range c.CustomBlocks {
		if strings.TrimSpace(b.Text) == "" {
			return nil, fmt.Errorf("slotkernel: CRAG canary custom_blocks[%d] text is empty", i)
		}
	}
	if c.PersonaPreset == "" && len(c.CustomBlocks) == 0 && c.CallerSystemPolicy == "" {
		return nil, fmt.Errorf("slotkernel: CRAG canary candidate carries nothing (persona_preset, custom_blocks or caller_system_policy)")
	}
	if c.PersonaPreset == "custom" && len(c.CustomBlocks) == 0 {
		return nil, fmt.Errorf("slotkernel: CRAG canary candidate with persona_preset=custom needs custom_blocks (mirrors crag.persona_preset=custom validation)")
	}
	return &c, nil
}

// IsMimicBlocksCandidate reports whether the configured candidate is the mimic
// system-prompt blocks JSON array form.
func IsMimicBlocksCandidate(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "[")
}

// CanaryDecisionCrag is returned by DecideCrag.
type CanaryDecisionCrag struct {
	UseCandidate bool
	Reason       string
	Candidate    *CragCanaryCandidate
}

// TemplateCanary routes a deterministic share of OAuth mimic traffic to a
// candidate system prompt template and auto-trips (sticky) when a billing
// alarm is reported. Mirrors claude-for-you src/canary.ts, with a
// deterministic accountID%100 bucket instead of a random roll.
type TemplateCanary struct {
	mu                      sync.Mutex
	candidate               string
	percent                 int
	tripped                 bool
	trippedAt               int64
	reason                  string
	candidate_requests      int64
	stable_requests         int64
	crag_candidate_requests int64
	crag_stable_requests    int64
	nowFn                   func() time.Time
	persist                 func(CanaryConfig)
}

// NewTemplateCanary returns an empty (inactive) canary controller.
func NewTemplateCanary() *TemplateCanary {
	return &TemplateCanary{nowFn: time.Now}
}

func (c *TemplateCanary) effectiveNow() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// SetPersist installs the persistence callback invoked on trip/config changes.
func (c *TemplateCanary) SetPersist(fn func(CanaryConfig)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.persist = fn
	c.mu.Unlock()
}

// Restore loads persisted state without firing the persistence callback.
func (c *TemplateCanary) Restore(cfg CanaryConfig) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.candidate = strings.TrimSpace(cfg.Candidate)
	c.percent = clampPercent(cfg.Percent)
	c.tripped = cfg.Tripped
	c.trippedAt = cfg.TrippedAt
	c.reason = cfg.TrippedReason
}

// Configure sets a new candidate/percent and clears any previous trip (an
// operator configuring a candidate is an explicit reset).
func (c *TemplateCanary) Configure(candidate string, percent int) {
	if c == nil {
		return
	}
	var cfg CanaryConfig
	c.mu.Lock()
	c.candidate = strings.TrimSpace(candidate)
	c.percent = clampPercent(percent)
	c.tripped = false
	c.trippedAt = 0
	c.reason = ""
	cfg = c.configLocked()
	persist := c.persist
	c.mu.Unlock()
	if persist != nil {
		persist(cfg)
	}
}

// Reset clears a tripped state without changing the candidate/percent.
func (c *TemplateCanary) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.tripped = false
	c.trippedAt = 0
	c.reason = ""
	cfg := c.configLocked()
	persist := c.persist
	c.mu.Unlock()
	if persist != nil {
		persist(cfg)
	}
}

func (c *TemplateCanary) configLocked() CanaryConfig {
	return CanaryConfig{
		Candidate:     c.candidate,
		Percent:       c.percent,
		Tripped:       c.tripped,
		TrippedAt:     c.trippedAt,
		TrippedReason: c.reason,
	}
}

// Config returns a copy of the current persisted configuration/state.
func (c *TemplateCanary) Config() CanaryConfig {
	if c == nil {
		return CanaryConfig{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.configLocked()
}

// Trip marks the canary tripped (sticky). It is a no-op when the canary is not
// active (no candidate or percent 0) or already tripped. Reports whether this
// call changed state.
func (c *TemplateCanary) Trip(reason string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	if c.candidate == "" || c.percent <= 0 || c.tripped {
		c.mu.Unlock()
		return false
	}
	c.tripped = true
	c.trippedAt = c.effectiveNow().UnixMilli()
	c.reason = reason
	cfg := c.configLocked()
	persist := c.persist
	c.mu.Unlock()
	if persist != nil {
		persist(cfg)
	}
	return true
}

// decideBucketLocked is the shared G11 decision: same candidate/percent/trip
// state and deterministic accountID%100 bucket for every injection path.
// Returns (useCandidate, reason) without touching counters.
func (c *TemplateCanary) decideBucketLocked(accountID int64) (bool, string) {
	if c.candidate == "" {
		return false, "no-candidate"
	}
	if c.percent <= 0 {
		return false, "disabled"
	}
	if c.tripped {
		return false, "tripped"
	}
	bucket := accountID % 100
	if bucket < 0 {
		bucket += 100
	}
	if bucket < int64(c.percent) {
		return true, "bucket-candidate"
	}
	return false, "bucket-stable"
}

// Decide returns whether the account falls in the candidate bucket. Every
// non-disabled decision is counted in the request counters. This is the mimic
// (system-prompt blocks) entry point; DecideCrag is the CRAG persona entry.
func (c *TemplateCanary) Decide(accountID int64) CanaryDecision {
	if c == nil {
		return CanaryDecision{Reason: "no-candidate"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.candidate != "" && !IsMimicBlocksCandidate(c.candidate) {
		// G11: a CRAG persona object is not a mimic system-prompt blocks
		// payload; the mimic injection point must never receive it.
		return CanaryDecision{Reason: "no-mimic-candidate"}
	}
	use, reason := c.decideBucketLocked(accountID)
	switch reason {
	case "no-candidate", "disabled":
		return CanaryDecision{Reason: reason}
	case "tripped":
		c.stable_requests++
		return CanaryDecision{Reason: reason}
	}
	if use {
		c.candidate_requests++
		return CanaryDecision{UseCandidate: true, Reason: reason, Blocks: c.candidate}
	}
	c.stable_requests++
	return CanaryDecision{Reason: reason}
}

// DecideCrag is the G11 CRAG entry point: the same bucket/percent/trip state
// decides whether this account's CRAG turn uses the candidate persona template
// (persona_preset / custom_blocks / caller_system_policy). A candidate that is
// not a CRAG persona object (e.g. mimic blocks array) yields "no-crag-candidate"
// so CRAG turns stay on the stable operator settings. Counters are tracked
// separately from the mimic counters.
func (c *TemplateCanary) DecideCrag(accountID int64) CanaryDecisionCrag {
	if c == nil {
		return CanaryDecisionCrag{Reason: "no-candidate"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.candidate == "" {
		return CanaryDecisionCrag{Reason: "no-candidate"}
	}
	cand, err := ParseCragCanaryCandidate(c.candidate)
	if err != nil || cand == nil {
		return CanaryDecisionCrag{Reason: "no-crag-candidate"}
	}
	if c.percent <= 0 {
		return CanaryDecisionCrag{Reason: "disabled"}
	}
	if c.tripped {
		c.crag_stable_requests++
		return CanaryDecisionCrag{Reason: "tripped"}
	}
	bucket := accountID % 100
	if bucket < 0 {
		bucket += 100
	}
	if bucket < int64(c.percent) {
		c.crag_candidate_requests++
		return CanaryDecisionCrag{UseCandidate: true, Reason: "bucket-candidate", Candidate: cand}
	}
	c.crag_stable_requests++
	return CanaryDecisionCrag{Reason: "bucket-stable"}
}

// Snapshot returns a copy of the canary state.
func (c *TemplateCanary) Snapshot() CanarySnapshot {
	if c == nil {
		return CanarySnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return CanarySnapshot{
		Active:                  c.candidate != "" && c.percent > 0 && !c.tripped,
		CandidateConfigured:     c.candidate != "",
		Percent:                 c.percent,
		Tripped:                 c.tripped,
		TrippedAt:               c.trippedAt,
		TrippedReason:           c.reason,
		CandidateRequests:       c.candidate_requests,
		StableRequests:          c.stable_requests,
		CragCandidateConfigured: cragCandidateConfigured(c.candidate),
		CragCandidateRequests:   c.crag_candidate_requests,
		CragStableRequests:      c.crag_stable_requests,
		CandidateKind:           canaryCandidateKind(c.candidate),
	}
}

func cragCandidateConfigured(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	_, err := ParseCragCanaryCandidate(raw)
	return err == nil
}

// canaryCandidateKind classifies the configured candidate for the admin view.
func canaryCandidateKind(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	mimic := IsMimicBlocksCandidate(trimmed)
	_, cragErr := ParseCragCanaryCandidate(trimmed)
	crag := cragErr == nil
	switch {
	case mimic && crag:
		return "both"
	case mimic:
		return "mimic-blocks"
	case crag:
		return "crag-persona"
	default:
		return ""
	}
}

func clampPercent(p int) int {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// Canary returns the service's template canary controller (created lazily so
// zero-value services stay usable).
func (s *SlotKernelService) Canary() *TemplateCanary {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.canary == nil {
		s.canary = NewTemplateCanary()
	}
	return s.canary
}

// SetCanaryPersist installs the persistence callback on the canary controller.
func (s *SlotKernelService) SetCanaryPersist(fn func(CanaryConfig)) {
	c := s.Canary()
	if c == nil {
		return
	}
	c.SetPersist(fn)
}

// LogCanaryPersistError logs a canary persistence failure (kept in slotkernel
// so the wiring callback needs no logging import).
func LogCanaryPersistError(err error) {
	if err != nil {
		slog.Warn("slot kernel canary persist failed", "error", err)
	}
}
