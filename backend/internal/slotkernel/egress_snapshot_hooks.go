package slotkernel

import "time"

// SeedEgressSnapshotsForTest primes the per-proxy probe caches plus the
// per-account exit/DoH/safety snapshots without touching the network. It is
// exported for console tests in other packages (admin) that assert the C1/C4/C5
// fields without a live proxy.
func (b *EgressBinder) SeedEgressSnapshotsForTest(accountID int64, proxyURL string, exit EgressExitInfo, doh EgressDoHInfo) {
	if b == nil {
		return
	}
	now := time.Now()
	if exit.CheckedAt.IsZero() {
		exit.CheckedAt = now
	}
	if doh.CheckedAt.IsZero() {
		doh.CheckedAt = now
	}
	b.exitMu.Lock()
	if b.exitCache == nil {
		b.exitCache = map[string]EgressExitInfo{}
	}
	if b.exitByAccount == nil {
		b.exitByAccount = map[int64]EgressExitInfo{}
	}
	b.exitCache[proxyURL] = exit
	if accountID > 0 {
		b.exitByAccount[accountID] = exit
	}
	b.exitMu.Unlock()

	b.dohMu.Lock()
	if b.dohCache == nil {
		b.dohCache = map[string]EgressDoHInfo{}
	}
	if b.dohByAccount == nil {
		b.dohByAccount = map[int64]EgressDoHInfo{}
	}
	b.dohCache[proxyURL] = doh
	if accountID > 0 {
		b.dohByAccount[accountID] = doh
	}
	b.dohMu.Unlock()

	b.mu.Lock()
	b.failures = 0
	b.lastErr = nil
	b.lastCheckedAt = now
	b.mu.Unlock()
}
