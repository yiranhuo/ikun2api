package slotkernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// C4: preflight safety report bound to run account + configuration fingerprint.
// Modelled after Claude-Cage's safety.go Authorizes(runID, configuration, now):
// a report is only valid for the exact run id and configuration it was produced
// for, expires after 24h, and is rejected on missing / duplicate / non-passed
// checks. The gateway never turns this into a hard block unless the operator
// opts in via egress.require_safety_report (default off).

const (
	SafetyPolicyID      = "ikun-slotkernel-egress-preflight"
	SafetyPolicyVersion = "safety-v1"
	// SafetyReportTTL is how long a report stays valid.
	SafetyReportTTL = 24 * time.Hour
	// SafetyReportRefresh bounds how often the cheap cached checks are re-evaluated.
	SafetyReportRefresh = 5 * time.Minute
	// SafetyClockSkewTolerance is the accepted |local - upstream Date| skew.
	SafetyClockSkewTolerance = 5 * time.Minute
	// SafetyFutureTolerance accepts a report/check timestamp slightly ahead of now.
	SafetyFutureTolerance = time.Minute

	SafetyCheckEgressBound   = "egress_bound"
	SafetyCheckEgressAlive   = "egress_alive"
	SafetyCheckEgressCountry = "egress_country"
	SafetyCheckDNSOverProxy  = "dns_over_proxy"
	SafetyCheckExitTTL       = "exit_ttl"
	SafetyCheckClockSkew     = "clock_skew"

	SafetyStatusPassed = "passed"
	SafetyStatusFailed = "failed"
)

// RequiredSafetyChecks is the fixed list (never caller-supplied).
var RequiredSafetyChecks = []string{
	SafetyCheckEgressBound,
	SafetyCheckEgressAlive,
	SafetyCheckEgressCountry,
	SafetyCheckDNSOverProxy,
	SafetyCheckExitTTL,
	SafetyCheckClockSkew,
}

// ErrSafetyReportFailed is returned when egress.require_safety_report is on and
// the report does not authorise a new turn (503).
var ErrSafetyReportFailed = errors.New("slotkernel: safety report not passed (体检未通过，外网保持关闭)")

// SafetyCheck is one evidence item.
type SafetyCheck struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Evidence  string    `json:"evidence,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// SafetyReport is the preflight evidence bundle for one account/run.
type SafetyReport struct {
	ID            string        `json:"id"`
	PolicyID      string        `json:"policy_id"`
	PolicyVersion string        `json:"policy_version"`
	AccountID     int64         `json:"account_id"`
	RunID         string        `json:"run_id"`
	Configuration string        `json:"configuration"`
	CreatedAt     time.Time     `json:"created_at"`
	ExpiresAt     time.Time     `json:"expires_at"`
	Checks        []SafetyCheck `json:"checks"`
	Passed        int           `json:"passed"`
	Total         int           `json:"total"`
}

// AllPassed reports whether every required check is Passed.
func (r *SafetyReport) AllPassed() bool {
	if r == nil {
		return false
	}
	return r.Passed == len(RequiredSafetyChecks) && r.Total == len(RequiredSafetyChecks)
}

// Authorizes validates the report against a run id, configuration fingerprint
// and clock. Any mismatch, expiry, duplicate/missing check or non-passed item
// rejects.
func (r *SafetyReport) Authorizes(runID, configuration string, now time.Time) error {
	if r == nil {
		return errors.New("safety report: missing")
	}
	if strings.TrimSpace(r.PolicyID) != SafetyPolicyID {
		return fmt.Errorf("safety report: policy id mismatch (%q)", r.PolicyID)
	}
	if strings.TrimSpace(r.PolicyVersion) != SafetyPolicyVersion {
		return fmt.Errorf("safety report: policy version mismatch (%q)", r.PolicyVersion)
	}
	if strings.TrimSpace(runID) == "" || r.RunID != runID {
		return fmt.Errorf("safety report: run id mismatch (report %q, want %q)", r.RunID, runID)
	}
	if strings.TrimSpace(configuration) == "" || r.Configuration != configuration {
		return errors.New("safety report: configuration fingerprint mismatch")
	}
	if r.CreatedAt.IsZero() {
		return errors.New("safety report: created_at is missing")
	}
	if now.Before(r.CreatedAt.Add(-SafetyFutureTolerance)) {
		return errors.New("safety report: created_at is in the future")
	}
	expires := r.ExpiresAt
	if expires.IsZero() {
		expires = r.CreatedAt.Add(SafetyReportTTL)
	}
	if !now.Before(expires) {
		return fmt.Errorf("safety report: expired at %s", expires.Format(time.RFC3339))
	}
	if expires.Sub(r.CreatedAt) > SafetyReportTTL {
		return errors.New("safety report: validity exceeds 24h")
	}
	seen := map[string]bool{}
	for _, c := range r.Checks {
		if seen[c.ID] {
			return fmt.Errorf("safety report: duplicate check %q", c.ID)
		}
		seen[c.ID] = true
	}
	for _, id := range RequiredSafetyChecks {
		if !seen[id] {
			return fmt.Errorf("safety report: missing check %q", id)
		}
	}
	for _, c := range r.Checks {
		if c.Status != SafetyStatusPassed {
			return fmt.Errorf("safety report: check %q is %q (%s)", c.ID, c.Status, c.Evidence)
		}
		if strings.TrimSpace(c.Evidence) == "" {
			return fmt.Errorf("safety report: check %q has no evidence", c.ID)
		}
		if c.CheckedAt.IsZero() {
			return fmt.Errorf("safety report: check %q has no timestamp", c.ID)
		}
		if c.CheckedAt.After(now.Add(SafetyFutureTolerance)) {
			return fmt.Errorf("safety report: check %q timestamp is in the future", c.ID)
		}
		if c.CheckedAt.Before(r.CreatedAt.Add(-SafetyReportTTL)) {
			return fmt.Errorf("safety report: check %q timestamp is stale", c.ID)
		}
	}
	if len(r.Checks) != len(RequiredSafetyChecks) {
		return fmt.Errorf("safety report: unexpected extra checks (%d, want %d)", len(r.Checks), len(RequiredSafetyChecks))
	}
	return nil
}

// SafetyConfigurationFingerprint binds a report to the egress-relevant settings
// of one account. Any change to proxy requirement, egress block, CLI version or
// persona configuration invalidates the report.
func SafetyConfigurationFingerprint(settings *SlotKernelSettings, accountID int64) string {
	type fp struct {
		AccountID int64         `json:"account_id"`
		Version   string        `json:"version"`
		Egress    SlotEgress    `json:"egress"`
		Telemetry SlotTelemetry `json:"telemetry"`
		Process   SlotProcess   `json:"process"`
		Crag      *SlotCrag     `json:"crag,omitempty"`
		Fallback  HTTPFallback  `json:"http_fallback"`
		Session   SlotSession   `json:"session"`
	}
	var v fp
	v.AccountID = accountID
	if settings != nil {
		v.Version = settings.Version
		v.Egress = settings.Egress
		v.Telemetry = settings.Telemetry
		v.Process = settings.Process
		v.Crag = settings.Crag
		v.Fallback = settings.HTTPFallback
		v.Session = settings.Session
	}
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// EvaluateSafety builds a fresh report for accountID using the binder's cached
// observations. proxyURL is the bound proxy ("" = direct, allowed only when
// require_bound_proxy is false).
func (b *EgressBinder) EvaluateSafety(ctx context.Context, accountID int64, settings *SlotKernelSettings, proxyURL, runID string) *SafetyReport {
	now := time.Now()
	require := settings != nil && settings.Egress.RequireBoundProxy
	checks := make([]SafetyCheck, 0, len(RequiredSafetyChecks))
	add := func(id string, passed bool, evidence string) {
		st := SafetyStatusFailed
		if passed {
			st = SafetyStatusPassed
		}
		checks = append(checks, SafetyCheck{ID: id, Status: st, Evidence: evidence, CheckedAt: now})
	}

	// egress_bound
	bound := strings.TrimSpace(proxyURL)
	if !require {
		add(SafetyCheckEgressBound, true, "require_bound_proxy=false (direct egress permitted)")
	} else if bound != "" {
		add(SafetyCheckEgressBound, true, fmt.Sprintf("bound proxy configured (account %d)", accountID))
	} else {
		add(SafetyCheckEgressBound, false, ErrNoBoundProxy.Error())
	}

	// egress_alive: reuse the most recent probe when it is fresh, otherwise probe.
	alive := false
	aliveEvidence := "egress health never probed"
	failures, lastErr, at := b.HealthSnapshot()
	if !at.IsZero() && time.Since(at) < b.exitCacheTTL() {
		alive = failures == 0
		aliveEvidence = fmt.Sprintf("last probe %s failures=%d", at.Format(time.RFC3339), failures)
		if lastErr != nil {
			aliveEvidence += " err=" + lastErr.Error()
		}
	} else if bound != "" || !require {
		// Probe now; CheckHealth reads the bound proxy (CONNECT when a proxy is
		// set, plain TCP to the target when direct egress is permitted).
		if err := b.CheckHealth(ctx, bound); err != nil {
			alive = false
			aliveEvidence = err.Error()
		} else {
			alive = true
			aliveEvidence = "CONNECT/TCP probe ok at " + time.Now().Format(time.RFC3339)
		}
	}
	add(SafetyCheckEgressAlive, alive, aliveEvidence)

	// exit observation (cached)
	info := EgressExitInfo{}
	if bound != "" {
		info = b.exitInfo(ctx, bound)
	}
	if accountID > 0 && !info.CheckedAt.IsZero() {
		b.exitMu.Lock()
		if b.exitByAccount == nil {
			b.exitByAccount = map[int64]EgressExitInfo{}
		}
		b.exitByAccount[accountID] = info
		b.exitMu.Unlock()
	}

	// egress_country
	expected := ""
	if b.ExpectedCountryByAccount != nil && accountID > 0 {
		expected = strings.ToUpper(strings.TrimSpace(b.ExpectedCountryByAccount(accountID)))
	}
	switch {
	case bound == "":
		add(SafetyCheckEgressCountry, !require, "no egress proxy bound; country unconstrained")
	case info.Err != "":
		add(SafetyCheckEgressCountry, false, "exit probe failed: "+info.Err)
	case expected == "":
		add(SafetyCheckEgressCountry, info.CountryCode != "" || info.IP != "", fmt.Sprintf("exit ip=%s country=%s (no expected country pinned)", info.IP, info.CountryCode))
	case strings.ToUpper(info.CountryCode) == expected && info.CountryCode != "":
		add(SafetyCheckEgressCountry, true, fmt.Sprintf("exit ip=%s country=%s expected=%s", info.IP, info.CountryCode, expected))
	default:
		add(SafetyCheckEgressCountry, false, fmt.Sprintf("exit country mismatch: actual %s expected %s (exit ip %s)", info.CountryCode, expected, info.IP))
	}

	// dns_over_proxy (C5)
	var doh EgressDoHInfo
	if bound != "" {
		doh = b.observeDoH(ctx, accountID, bound)
	}
	if bound == "" {
		add(SafetyCheckDNSOverProxy, !require, "no egress proxy bound; DoH probe skipped (direct egress permitted)")
	} else if doh.OK {
		add(SafetyCheckDNSOverProxy, true, fmt.Sprintf("DoH %s resolved %s -> %s in %dms", doh.Endpoint, doh.Domain, strings.Join(doh.Answers, ","), doh.LatencyMs))
	} else {
		add(SafetyCheckDNSOverProxy, false, "DoH probe failed: "+doh.Err)
	}

	// exit_ttl: exit observation must be fresh relative to its cache TTL.
	ttl := b.exitCacheTTL()
	if bound == "" {
		add(SafetyCheckExitTTL, !require, "no egress proxy bound; exit TTL not applicable")
	} else if info.CheckedAt.IsZero() {
		add(SafetyCheckExitTTL, false, "exit observation timestamp missing")
	} else {
		age := time.Since(info.CheckedAt)
		add(SafetyCheckExitTTL, age <= ttl, fmt.Sprintf("exit checked %s ago (ttl %s)", age.Round(time.Second), ttl))
	}

	// clock_skew: from the DoH Date header when available.
	if bound != "" && doh.OK {
		skew := time.Duration(doh.ClockSkewSeconds) * time.Second
		if skew < 0 {
			skew = -skew
		}
		add(SafetyCheckClockSkew, skew <= SafetyClockSkewTolerance, fmt.Sprintf("clock skew %s (tolerance %s)", skew.Round(time.Second), SafetyClockSkewTolerance))
	} else {
		// No upstream Date header observed: cannot prove skew. Only pass when
		// clock_skew is not provable but egress is unconstrained and the probe
		// is not required — otherwise fail closed with explicit evidence.
		if bound == "" && !require {
			add(SafetyCheckClockSkew, true, "no upstream Date observed; clock skew not applicable (direct egress permitted)")
		} else {
			add(SafetyCheckClockSkew, false, "no upstream Date header observed (DoH probe unavailable)")
		}
	}

	passed := 0
	for _, c := range checks {
		if c.Status == SafetyStatusPassed {
			passed++
		}
	}
	if strings.TrimSpace(runID) == "" {
		runID = fmt.Sprintf("acct-%d", accountID)
	}
	report := &SafetyReport{
		ID:            uuid.NewString(),
		PolicyID:      SafetyPolicyID,
		PolicyVersion: SafetyPolicyVersion,
		AccountID:     accountID,
		RunID:         runID,
		Configuration: SafetyConfigurationFingerprint(settings, accountID),
		CreatedAt:     now,
		ExpiresAt:     now.Add(SafetyReportTTL),
		Checks:        checks,
		Passed:        passed,
		Total:         len(RequiredSafetyChecks),
	}
	return b.recordSafetyReport(accountID, report)
}

// recordSafetyReport stores the latest report for one account and returns it.
func (b *EgressBinder) recordSafetyReport(accountID int64, r *SafetyReport) *SafetyReport {
	if b == nil || accountID <= 0 || r == nil {
		return r
	}
	b.safetyMu.Lock()
	if b.safetyByAcct == nil {
		b.safetyByAcct = map[int64]*SafetyReport{}
	}
	b.safetyByAcct[accountID] = r
	b.safetyMu.Unlock()
	return r
}

// SafetyReportSnapshot returns the latest report recorded for the account.
func (b *EgressBinder) SafetyReportSnapshot(accountID int64) (*SafetyReport, bool) {
	if b == nil {
		return nil, false
	}
	b.safetyMu.Lock()
	defer b.safetyMu.Unlock()
	r, ok := b.safetyByAcct[accountID]
	if !ok {
		return nil, false
	}
	cp := *r
	return &cp, true
}

// SafetyBadge returns "体检 N/6" for the account's latest report (or "体检 0/6").
func (b *EgressBinder) SafetyBadge(accountID int64) string {
	r, ok := b.SafetyReportSnapshot(accountID)
	if !ok || r == nil {
		return fmt.Sprintf("体检 0/%d", len(RequiredSafetyChecks))
	}
	return fmt.Sprintf("体检 %d/%d", r.Passed, r.Total)
}

// EnsureSafety evaluates (or reuses a fresh) report for the account/run and,
// when egress.require_safety_report is enabled, rejects with
// ErrSafetyReportFailed unless the report authorises the run.
func (b *EgressBinder) EnsureSafety(ctx context.Context, accountID int64, settings *SlotKernelSettings, proxyURL, runID string) (*SafetyReport, error) {
	if b == nil {
		if settings != nil && settings.Egress.RequireSafetyReport {
			return nil, fmt.Errorf("%w: nil egress binder", ErrSafetyReportFailed)
		}
		return nil, nil
	}
	now := time.Now()
	if strings.TrimSpace(runID) == "" {
		runID = fmt.Sprintf("acct-%d", accountID)
	}
	config := SafetyConfigurationFingerprint(settings, accountID)
	report, ok := b.SafetyReportSnapshot(accountID)
	if !ok || report == nil || report.Configuration != config || report.RunID != runID ||
		now.Sub(report.CreatedAt) > SafetyReportRefresh || !now.Before(report.ExpiresAt) {
		report = b.EvaluateSafety(ctx, accountID, settings, proxyURL, runID)
		b.recordSafetyReport(accountID, report)
	}
	if settings != nil && settings.Egress.RequireSafetyReport {
		// Gate: the report must authorise this run under its own run id and the
		// current configuration fingerprint.
		if err := report.Authorizes(runID, config, time.Now()); err != nil {
			return report, fmt.Errorf("%w: %v", ErrSafetyReportFailed, err)
		}
	}
	return report, nil
}

// SafetySummaryLines renders a short deterministic summary (tests / logs).
func (r *SafetyReport) SafetySummaryLines() []string {
	if r == nil {
		return nil
	}
	lines := make([]string, 0, len(r.Checks))
	sorted := append([]SafetyCheck(nil), r.Checks...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, c := range sorted {
		lines = append(lines, fmt.Sprintf("%s=%s %s", c.ID, c.Status, c.Evidence))
	}
	return lines
}
