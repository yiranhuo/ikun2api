package slotkernel

import (
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestTemplateCanary_InactiveByDefault(t *testing.T) {
	c := NewTemplateCanary()
	if d := c.Decide(42); d.UseCandidate || d.Reason != "no-candidate" {
		t.Fatalf("expected no-candidate, got %+v", d)
	}
	snap := c.Snapshot()
	if snap.Active || snap.CandidateConfigured || snap.Percent != 0 {
		t.Fatalf("unexpected snapshot %+v", snap)
	}
	if c.Trip("x") {
		t.Fatal("trip on inactive canary must be a no-op")
	}
}

func TestTemplateCanary_DeterministicBucketSplit(t *testing.T) {
	c := NewTemplateCanary()
	c.Configure(`[{"type":"text","text":"cand"}]`, 10)
	// accountID%100 < 10 → candidate
	for _, id := range []int64{0, 3, 9, 100, 109} {
		if d := c.Decide(id); !d.UseCandidate || d.Reason != "bucket-candidate" || d.Blocks == "" {
			t.Fatalf("account %d should hit candidate: %+v", id, d)
		}
	}
	for _, id := range []int64{10, 11, 99, 110} {
		if d := c.Decide(id); d.UseCandidate || d.Reason != "bucket-stable" {
			t.Fatalf("account %d should hit stable: %+v", id, d)
		}
	}
	snap := c.Snapshot()
	if !snap.Active || !snap.CandidateConfigured || snap.Percent != 10 || snap.Tripped {
		t.Fatalf("unexpected snapshot %+v", snap)
	}
	if snap.CandidateRequests != 5 || snap.StableRequests != 4 {
		t.Fatalf("counter mismatch: %+v", snap)
	}
}

func TestTemplateCanary_PercentZeroAndNegativeIDs(t *testing.T) {
	c := NewTemplateCanary()
	c.Configure(`[{"type":"text","text":"cand"}]`, 0)
	if d := c.Decide(0); d.UseCandidate || d.Reason != "disabled" {
		t.Fatalf("percent 0 must be disabled: %+v", d)
	}
	c.Configure(`[{"type":"text","text":"cand"}]`, 150) // clamped to 100
	if d := c.Decide(-5); !d.UseCandidate {
		t.Fatalf("percent 100 must always use candidate: %+v", d)
	}
	if c.Snapshot().Percent != 100 {
		t.Fatalf("percent not clamped: %+v", c.Snapshot())
	}
}

func TestTemplateCanary_TripStickyAndReset(t *testing.T) {
	c := NewTemplateCanary()
	fixed := time.Unix(1800000000, 0)
	c.nowFn = func() time.Time { return fixed }
	var persisted []CanaryConfig
	c.SetPersist(func(cfg CanaryConfig) { persisted = append(persisted, cfg) })
	c.Configure(`[{"type":"text","text":"cand"}]`, 50)

	if !c.Trip("billing_alarm: service_tier=priority") {
		t.Fatal("first trip should change state")
	}
	if c.Trip("again") {
		t.Fatal("second trip must be a no-op")
	}
	// After trip every account falls to stable, counter tracks stable.
	if d := c.Decide(0); d.UseCandidate || d.Reason != "tripped" {
		t.Fatalf("tripped canary must route to stable: %+v", d)
	}
	snap := c.Snapshot()
	if !snap.Tripped || snap.Active || snap.TrippedAt != fixed.UnixMilli() || snap.TrippedReason == "" {
		t.Fatalf("unexpected tripped snapshot %+v", snap)
	}
	c.Reset()
	if snap := c.Snapshot(); snap.Tripped || !snap.Active || snap.TrippedReason != "" || snap.TrippedAt != 0 {
		t.Fatalf("reset failed: %+v", snap)
	}
	// Configure also clears tripped and persists.
	c.Trip("x")
	c.Configure(`[{"type":"text","text":"cand2"}]`, 20)
	if snap := c.Snapshot(); snap.Tripped {
		t.Fatalf("configure must clear tripped: %+v", snap)
	}
	if len(persisted) == 0 {
		t.Fatal("persist callback never fired")
	}
	last := persisted[len(persisted)-1]
	if last.Percent != 20 || last.Tripped {
		t.Fatalf("unexpected persisted state %+v", last)
	}
}

func TestTemplateCanary_RestoreNoPersist(t *testing.T) {
	c := NewTemplateCanary()
	calls := 0
	c.SetPersist(func(CanaryConfig) { calls++ })
	c.Restore(CanaryConfig{Candidate: "[]", Percent: 5, Tripped: true, TrippedAt: 123, TrippedReason: "billing_alarm"})
	if calls != 0 {
		t.Fatal("restore must not persist")
	}
	snap := c.Snapshot()
	if !snap.Tripped || snap.Percent != 5 || snap.TrippedReason != "billing_alarm" || snap.Active {
		t.Fatalf("unexpected restored snapshot %+v", snap)
	}
}

func TestTemplateCanary_Concurrent(t *testing.T) {
	c := NewTemplateCanary()
	c.Configure(`[{"type":"text","text":"cand"}]`, 50)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				c.Decide(int64(i*7 + j))
				_ = c.Snapshot()
			}
		}(i)
	}
	wg.Wait()
	snap := c.Snapshot()
	if snap.CandidateRequests+snap.StableRequests != 32*200 {
		t.Fatalf("lost counter updates: %+v", snap)
	}
}

func TestBillingAlarmTripsCanary(t *testing.T) {
	svc := NewSlotKernelService(nil, t.TempDir())
	svc.Canary().Configure(`[{"type":"text","text":"cand"}]`, 100)
	if svc.Canary().Snapshot().Tripped {
		t.Fatal("canary should start active")
	}
	// standard/allowed → no alarm → no trip
	svc.ObserveBillingResponse(1, BillingStandardTier, http.Header{"Anthropic-Ratelimit-Unified-Status": []string{"allowed"}})
	if svc.Canary().Snapshot().Tripped {
		t.Fatal("clean response must not trip canary")
	}
	// priority tier → alarm → trip
	svc.ObserveBillingResponse(1, "priority", http.Header{"Anthropic-Ratelimit-Unified-Status": []string{"rejected"}})
	snap := svc.Canary().Snapshot()
	if !snap.Tripped || snap.Active {
		t.Fatalf("billing alarm must trip canary: %+v", snap)
	}
	// after trip, decide routes to stable
	if d := svc.Canary().Decide(0); d.UseCandidate {
		t.Fatalf("tripped canary must not select candidate: %+v", d)
	}
}

func TestSlotKernelService_CanaryLazyInitAndPersist(t *testing.T) {
	svc := &SlotKernelService{} // zero value
	c := svc.Canary()
	if c == nil {
		t.Fatal("Canary() must lazy-init")
	}
	if svc.Canary() != c {
		t.Fatal("Canary() must return the same instance")
	}
	var got []CanaryConfig
	svc.SetCanaryPersist(func(cfg CanaryConfig) { got = append(got, cfg) })
	c.Configure(`[]`, 10)
	c.Trip("billing_alarm")
	if len(got) < 2 || !got[len(got)-1].Tripped {
		t.Fatalf("persist callback not wired: %+v", got)
	}
	var nilSvc *SlotKernelService
	if nilSvc.Canary() != nil {
		t.Fatal("nil service Canary() must be nil")
	}
}
