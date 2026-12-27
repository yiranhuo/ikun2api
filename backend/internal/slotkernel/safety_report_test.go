package slotkernel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func safetyTestSettings(requireSafety, requireProxy bool) *SlotKernelSettings {
	s := DefaultSlotKernelSettings()
	s.Enabled = true
	s.Crag = &SlotCrag{Enabled: true}
	s.Egress.RequireBoundProxy = requireProxy
	s.Egress.RequireSafetyReport = requireSafety
	return s
}

// C4: the report is bound to run id + configuration fingerprint + policy
// version, expires after 24h, and rejects missing / duplicate / non-passed items.
func TestSafetyReport_Authorizes(t *testing.T) {
	b := NewEgressBinder(nil)
	settings := safetyTestSettings(false, false)
	now := time.Now()
	r := b.EvaluateSafety(context.Background(), 42, settings, "", "acct-42")
	require.Equal(t, len(RequiredSafetyChecks), r.Total)
	require.Equal(t, r.Total, r.Passed, "direct egress with require=false should pass all 6: %v", r.SafetySummaryLines())
	require.True(t, r.AllPassed())
	require.NoError(t, r.Authorizes("acct-42", r.Configuration, now))
	require.NoError(t, r.Authorizes("acct-42", r.Configuration, r.CreatedAt.Add(SafetyReportTTL-time.Minute)))
	require.Equal(t, "体检 6/6", b.SafetyBadge(42))

	// run id / configuration / policy / version mismatch
	require.Error(t, r.Authorizes("acct-99", r.Configuration, now))
	require.Error(t, r.Authorizes("acct-42", "deadbeef", now))
	bad := *r
	bad.PolicyVersion = "v0"
	require.Error(t, bad.Authorizes("acct-42", r.Configuration, now))
	bad = *r
	bad.PolicyID = "other"
	require.Error(t, bad.Authorizes("acct-42", r.Configuration, now))

	// expiry
	require.Error(t, r.Authorizes("acct-42", r.Configuration, r.ExpiresAt.Add(time.Second)))
	bad = *r
	bad.ExpiresAt = bad.CreatedAt.Add(SafetyReportTTL + time.Hour)
	require.Error(t, bad.Authorizes("acct-42", r.Configuration, now))
	// created in the future
	bad = *r
	bad.CreatedAt = now.Add(10 * time.Minute)
	require.Error(t, bad.Authorizes("acct-42", r.Configuration, now))

	// missing check
	missing := *r
	missing.Checks = append([]SafetyCheck(nil), r.Checks[:len(r.Checks)-1]...)
	require.Error(t, missing.Authorizes("acct-42", r.Configuration, now))
	// duplicate check
	dup := *r
	dup.Checks = append(append([]SafetyCheck(nil), r.Checks...), r.Checks[0])
	require.Error(t, dup.Authorizes("acct-42", r.Configuration, now))
	// non-passed
	failed := *r
	failed.Checks = append([]SafetyCheck(nil), r.Checks...)
	failed.Checks[0].Status = SafetyStatusFailed
	require.Error(t, failed.Authorizes("acct-42", r.Configuration, now))
	// empty evidence
	noev := *r
	noev.Checks = append([]SafetyCheck(nil), r.Checks...)
	noev.Checks[0].Evidence = ""
	require.Error(t, noev.Authorizes("acct-42", r.Configuration, now))
	// nil report
	var nilRep *SafetyReport
	require.Error(t, nilRep.Authorizes("acct-42", r.Configuration, now))
}

// C4: fingerprint changes when egress-relevant settings change.
func TestSafetyConfigurationFingerprint_Changes(t *testing.T) {
	s := safetyTestSettings(false, false)
	fp1 := SafetyConfigurationFingerprint(s, 42)
	require.Equal(t, fp1, SafetyConfigurationFingerprint(s, 42))
	require.NotEqual(t, fp1, SafetyConfigurationFingerprint(s, 43))
	s2 := safetyTestSettings(false, true)
	require.NotEqual(t, fp1, SafetyConfigurationFingerprint(s2, 42))
	s3 := safetyTestSettings(false, false)
	s3.Process.CLIPath = "/other/claude"
	require.NotEqual(t, fp1, SafetyConfigurationFingerprint(s3, 42))
}

// C4: with a bound proxy, a fresh exit observation + DoH answer + matching
// country pass all 6 checks and carry evidence strings.
func TestEgressBinder_EvaluateSafety_BoundProxyPassing(t *testing.T) {
	proxyURL := "http://127.0.0.1:7890"
	b := NewEgressBinder(nil)
	now := time.Now()
	b.exitCache = map[string]EgressExitInfo{proxyURL: {IP: "198.51.100.10", CountryCode: "US", CheckedAt: now, LatencyMs: 20}}
	b.dohCache = map[string]EgressDoHInfo{proxyURL: {OK: true, Domain: DoHProbeDomain, Answers: []string{"104.18.209.36"}, CheckedAt: now, LatencyMs: 15, ClockSkewSeconds: 0}}
	b.failures = 0
	b.lastCheckedAt = now
	b.ExpectedCountryByAccount = func(accountID int64) string { return "us" }

	settings := safetyTestSettings(false, true)
	r := b.EvaluateSafety(context.Background(), 7, settings, proxyURL, "acct-7")
	require.Equal(t, 6, r.Total)
	require.Equal(t, 6, r.Passed, "lines: %v", r.SafetySummaryLines())
	require.NoError(t, r.Authorizes("acct-7", r.Configuration, time.Now()))
	require.Equal(t, "体检 6/6", b.SafetyBadge(7))
	snap, ok := b.EgressExitSnapshot(7)
	require.True(t, ok)
	require.Equal(t, "198.51.100.10", snap.IP)

	// Country mismatch fails egress_country only.
	b.ExpectedCountryByAccount = func(accountID int64) string { return "JP" }
	r2 := b.EvaluateSafety(context.Background(), 7, settings, proxyURL, "acct-7")
	require.Equal(t, 5, r2.Passed)
	err := r2.Authorizes("acct-7", r2.Configuration, time.Now())
	require.Error(t, err)
	require.Contains(t, err.Error(), "egress_country")

	// Unbound proxy with require_bound_proxy=true fails bound + dependent items.
	r3 := b.EvaluateSafety(context.Background(), 8, settings, "", "acct-8")
	require.Less(t, r3.Passed, 6)
	// egress_alive reuses the fresh healthy probe, so exactly 1 of 6 passes.
	require.Equal(t, 1, r3.Passed, "lines: %v", r3.SafetySummaryLines())
	require.Equal(t, "体检 1/6", b.SafetyBadge(8))
	var bound *SafetyCheck
	for i := range r3.Checks {
		if r3.Checks[i].ID == SafetyCheckEgressBound {
			bound = &r3.Checks[i]
		}
	}
	require.NotNil(t, bound)
	require.Equal(t, SafetyStatusFailed, bound.Status)
}

// C4: require_safety_report gates on the report; default off never rejects.
func TestEgressBinder_EnsureSafety_Gate(t *testing.T) {
	proxyURL := "http://127.0.0.1:7890"
	b := NewEgressBinder(nil)
	now := time.Now()
	b.exitCache = map[string]EgressExitInfo{proxyURL: {IP: "198.51.100.10", CountryCode: "US", CheckedAt: now}}
	b.dohCache = map[string]EgressDoHInfo{proxyURL: {OK: true, Domain: DoHProbeDomain, Answers: []string{"104.18.209.36"}, CheckedAt: now}}
	b.lastCheckedAt = now

	// require_safety_report=true, but exit country is wrong → gate rejects.
	settings := safetyTestSettings(true, true)
	b.ExpectedCountryByAccount = func(accountID int64) string { return "JP" }
	_, err := b.EnsureSafety(context.Background(), 9, settings, proxyURL, "acct-9")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrSafetyReportFailed)
	require.Contains(t, err.Error(), "体检未通过")

	// Same failing conditions with the gate off → recorded only, no error.
	settings.Egress.RequireSafetyReport = false
	rep, err := b.EnsureSafety(context.Background(), 9, settings, proxyURL, "acct-9")
	require.NoError(t, err)
	require.NotNil(t, rep)
	require.Less(t, rep.Passed, rep.Total)

	// Report is reused while fresh for the same config+run.
	again, err := b.EnsureSafety(context.Background(), 9, settings, proxyURL, "acct-9")
	require.NoError(t, err)
	require.Equal(t, rep.ID, again.ID)

	// Changing the run id forces a new report.
	other, err := b.EnsureSafety(context.Background(), 9, settings, proxyURL, "acct-9-run2")
	require.NoError(t, err)
	require.NotEqual(t, rep.ID, other.ID)
	require.Equal(t, "acct-9-run2", other.RunID)
}

// C4: lease status mapping for the gate error.
func TestSafetyReport_SlotErrorCode(t *testing.T) {
	require.Contains(t, ErrSafetyReportFailed.Error(), "safety report not passed")
	require.True(t, strings.Contains(ErrSafetyReportFailed.Error(), "体检未通过"))
}
