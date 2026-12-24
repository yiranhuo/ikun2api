package slotkernel

import (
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
}

// CanaryDecision is returned by TemplateCanary.Decide for one request.
type CanaryDecision struct {
	UseCandidate bool
	Reason       string
	Blocks       string
}

// TemplateCanary routes a deterministic share of OAuth mimic traffic to a
// candidate system prompt template and auto-trips (sticky) when a billing
// alarm is reported. Mirrors claude-for-you src/canary.ts, with a
// deterministic accountID%100 bucket instead of a random roll.
type TemplateCanary struct {
	mu                 sync.Mutex
	candidate          string
	percent            int
	tripped            bool
	trippedAt          int64
	reason             string
	candidate_requests int64
	stable_requests    int64
	nowFn              func() time.Time
	persist            func(CanaryConfig)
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

// Decide returns whether the account falls in the candidate bucket. Every
// non-disabled decision is counted in the request counters.
func (c *TemplateCanary) Decide(accountID int64) CanaryDecision {
	if c == nil {
		return CanaryDecision{Reason: "no-candidate"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.candidate == "" {
		return CanaryDecision{Reason: "no-candidate"}
	}
	if c.percent <= 0 {
		return CanaryDecision{Reason: "disabled"}
	}
	if c.tripped {
		c.stable_requests++
		return CanaryDecision{Reason: "tripped"}
	}
	bucket := accountID % 100
	if bucket < 0 {
		bucket += 100
	}
	if bucket < int64(c.percent) {
		c.candidate_requests++
		return CanaryDecision{UseCandidate: true, Reason: "bucket-candidate", Blocks: c.candidate}
	}
	c.stable_requests++
	return CanaryDecision{Reason: "bucket-stable"}
}

// Snapshot returns a copy of the canary state.
func (c *TemplateCanary) Snapshot() CanarySnapshot {
	if c == nil {
		return CanarySnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return CanarySnapshot{
		Active:              c.candidate != "" && c.percent > 0 && !c.tripped,
		CandidateConfigured: c.candidate != "",
		Percent:             c.percent,
		Tripped:             c.tripped,
		TrippedAt:           c.trippedAt,
		TrippedReason:       c.reason,
		CandidateRequests:   c.candidate_requests,
		StableRequests:      c.stable_requests,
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
