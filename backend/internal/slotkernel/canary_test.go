package slotkernel

import (
	"errors"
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

// G11: CRAG persona candidates (object form) share the bucket/percent/trip
// state with the mimic canary and have their own counters.
func TestTemplateCanary_CragPersonaCandidate(t *testing.T) {
	c := NewTemplateCanary()
	// Inactive canary → no CRAG candidate.
	if d := c.DecideCrag(0); d.UseCandidate || d.Reason != "no-candidate" {
		t.Fatalf("inactive canary must not pick a CRAG candidate: %+v", d)
	}
	// A mimic blocks array is not a CRAG persona object.
	c.Configure(`[{"type":"text","text":"cand"}]`, 100)
	if d := c.DecideCrag(0); d.UseCandidate || d.Reason != "no-crag-candidate" || d.Candidate != nil {
		t.Fatalf("mimic blocks array must not be used as CRAG candidate: %+v", d)
	}
	// Mimic path still works on the same controller.
	if d := c.Decide(0); !d.UseCandidate || d.Blocks == "" {
		t.Fatalf("mimic decision broke: %+v", d)
	}

	c.Configure(`{"persona_preset":"custom","custom_blocks":[{"text":"G11_CANARY_BLOCK"}],"caller_system_policy":"replace"}`, 10)
	for _, id := range []int64{0, 3, 9, 100} {
		d := c.DecideCrag(id)
		if !d.UseCandidate || d.Reason != "bucket-candidate" || d.Candidate == nil {
			t.Fatalf("account %d should hit CRAG candidate: %+v", id, d)
		}
		if d.Candidate.PersonaPreset != "custom" || len(d.Candidate.CustomBlocks) != 1 || d.Candidate.CustomBlocks[0].Text != "G11_CANARY_BLOCK" || d.Candidate.CallerSystemPolicy != "replace" {
			t.Fatalf("unexpected candidate payload: %+v", d.Candidate)
		}
	}
	for _, id := range []int64{10, 11, 99} {
		if d := c.DecideCrag(id); d.UseCandidate || d.Reason != "bucket-stable" || d.Candidate != nil {
			t.Fatalf("account %d must stay stable: %+v", id, d)
		}
	}
	// A CRAG persona object is not a mimic blocks payload.
	if d := c.Decide(0); d.UseCandidate || d.Blocks != "" {
		t.Fatalf("CRAG object must not feed the mimic injection point: %+v", d)
	}
	snap := c.Snapshot()
	if !snap.CragCandidateConfigured || snap.CragCandidateRequests != 4 || snap.CragStableRequests != 3 {
		t.Fatalf("unexpected CRAG canary counters: %+v", snap)
	}
	if snap.CandidateKind != "crag-persona" {
		t.Fatalf("candidate kind = %q", snap.CandidateKind)
	}
	// Mimic counters only saw the one earlier mimic Decide on the blocks array;
	// CRAG decisions (and the rejected mimic decision on a CRAG object) never
	// touch them.
	if snap.CandidateRequests != 1 || snap.StableRequests != 0 {
		t.Fatalf("mimic counters polluted by CRAG decisions: %+v", snap)
	}

	// Billing-alarm auto trip still drops CRAG traffic to stable.
	if !c.Trip("billing_alarm: service_tier=priority") {
		t.Fatal("trip must still work with a CRAG candidate")
	}
	if d := c.DecideCrag(0); d.UseCandidate || d.Reason != "tripped" {
		t.Fatalf("tripped canary must route CRAG to stable: %+v", d)
	}
	if snap := c.Snapshot(); snap.Active || !snap.Tripped || snap.CragStableRequests != 4 {
		t.Fatalf("trip state not reflected: %+v", snap)
	}
	c.Reset()
	if d := c.DecideCrag(0); !d.UseCandidate {
		t.Fatalf("after reset CRAG candidate must be selectable again: %+v", d)
	}
}

func TestParseCragCanaryCandidate_Validation(t *testing.T) {
	if _, err := ParseCragCanaryCandidate(`[{"type":"text","text":"x"}]`); !errors.Is(err, ErrNotCragCanaryCandidate) {
		t.Fatalf("array must be ErrNotCragCanaryCandidate, got %v", err)
	}
	for _, raw := range []string{
		`{"persona_preset":"bogus"}`,
		`{"persona_preset":"official_full","unknown_key":1}`,
		`{"persona_preset":"custom"}`,
		`{}`,
		`{"custom_blocks":[{"text":"  "}]}`,
		`{"caller_system_policy":"drop"}`,
	} {
		if _, err := ParseCragCanaryCandidate(raw); err == nil {
			t.Errorf("expected rejection for %s", raw)
		}
	}
	c, err := ParseCragCanaryCandidate(`{"persona_preset":"official_full"}`)
	if err != nil || c.PersonaPreset != "official_full" {
		t.Fatalf("valid candidate rejected: %+v %v", c, err)
	}
}
