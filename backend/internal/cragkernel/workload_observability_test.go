package cragkernel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

func TestP95NearestRank(t *testing.T) {
	if got := p95(nil); got != 0 {
		t.Fatalf("p95(nil) = %d", got)
	}
	// 100 samples 1..100 → index 94 → 95.
	samples := make([]int64, 100)
	for i := range samples {
		samples[i] = int64(i + 1)
	}
	if got := p95(samples); got != 95 {
		t.Fatalf("p95(1..100) = %d, want 95", got)
	}
	if got := p95([]int64{40, 10, 30, 20}); got != 40 {
		t.Fatalf("p95(4 samples) = %d, want 40", got)
	}
}

func TestAppendRingBounds(t *testing.T) {
	var ring []int64
	for i := 0; i < maxLatencySamples+10; i++ {
		ring = appendRing(ring, int64(i))
	}
	if len(ring) != maxLatencySamples {
		t.Fatalf("ring len = %d, want %d", len(ring), maxLatencySamples)
	}
	if ring[0] != 10 || ring[len(ring)-1] != int64(maxLatencySamples+9) {
		t.Fatalf("ring content: first=%d last=%d", ring[0], ring[len(ring)-1])
	}
}

func TestClassifyTurnOutcome(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		res     *TurnResult
		outcome string
		code    string
	}{
		{name: "ok", res: &TurnResult{State: &slotkernel.BridgeState{}}, outcome: "ok", code: ""},
		{name: "handoff", res: &TurnResult{Handoff: true, State: &slotkernel.BridgeState{}}, outcome: "handoff", code: ""},
		{name: "result error", res: &TurnResult{State: &slotkernel.BridgeState{IsError: true, ErrorSubtype: "error_during_execution"}}, outcome: "error", code: "error_during_execution"},
		{name: "result error default", res: &TurnResult{State: &slotkernel.BridgeState{IsError: true}}, outcome: "error", code: "result_error"},
		{name: "upstream abort 529", err: &UpstreamAbortError{StatusCode: 529}, outcome: "upstream_abort", code: "upstream_529"},
		{name: "upstream abort no status", err: &UpstreamAbortError{Reason: "grpc"}, outcome: "upstream_abort", code: "upstream_abort"},
		{name: "timeout", err: ErrTurnTimeout, outcome: "timeout", code: "turn_timeout"},
		{name: "canceled", err: context.Canceled, outcome: "canceled", code: "canceled"},
		{name: "no capacity", err: slotkernel.ErrNoCapacity, outcome: "rejected", code: "no_capacity"},
		{name: "version mismatch", err: slotkernel.ErrVersionMismatch, outcome: "rejected", code: "version_mismatch"},
		{name: "safety", err: slotkernel.ErrSafetyReportFailed, outcome: "rejected", code: "safety_report_unmet"},
		{name: "egress", err: slotkernel.ErrEgressUnhealthy, outcome: "rejected", code: "egress_unhealthy"},
		{name: "no proxy", err: slotkernel.ErrNoBoundProxy, outcome: "rejected", code: "no_bound_proxy"},
		{name: "other", err: errors.New("boom"), outcome: "failed", code: "kernel_error"},
	}
	for _, tc := range cases {
		outcome, code := classifyTurnOutcome(tc.err, tc.res)
		if outcome != tc.outcome || code != tc.code {
			t.Errorf("%s: got (%s,%s) want (%s,%s)", tc.name, outcome, code, tc.outcome, tc.code)
		}
	}
}

func TestKernelWorkloadTurnObservability(t *testing.T) {
	k := NewKernel(nil, time.Minute)
	settings := slotkernel.DefaultSlotKernelSettings()
	settings.Capacity.MaxSlots = 4
	settings.Capacity.MaxSlotsPerAccount = 2
	rel, err := k.acquireTurn(settings, 1001)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	started := time.Now().Add(-250 * time.Millisecond)
	k.turnFinishedObs(1001, started, started.Add(80*time.Millisecond), nil, &TurnResult{State: &slotkernel.BridgeState{}})
	rel()

	rel, err = k.acquireTurn(settings, 1001)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	started = time.Now().Add(-400 * time.Millisecond)
	k.turnFinishedObs(1001, started, started.Add(120*time.Millisecond), &UpstreamAbortError{StatusCode: 529}, &TurnResult{State: &slotkernel.BridgeState{}})
	rel()

	rel, err = k.acquireTurn(settings, 1001)
	if err != nil {
		t.Fatalf("acquire 3: %v", err)
	}
	started = time.Now().Add(-100 * time.Millisecond)
	k.turnFinishedObs(1001, started, started.Add(10*time.Millisecond), &UpstreamAbortError{StatusCode: 529}, &TurnResult{State: &slotkernel.BridgeState{}})
	rel()

	snap := k.Workload()
	var row WorkloadAccount
	for _, a := range snap.Accounts {
		if a.AccountID == 1001 {
			row = a
		}
	}
	if row.TurnsStarted != 3 || row.TurnsOK != 1 || row.TurnsFailed != 2 {
		t.Fatalf("counters = %+v", row)
	}
	if row.P95DurationMs <= 0 {
		t.Fatalf("p95 duration = %d, want > 0", row.P95DurationMs)
	}
	if row.P95FirstByteMs <= 0 {
		t.Fatalf("p95 first byte = %d, want > 0", row.P95FirstByteMs)
	}
	if row.RequestsByOutcome["ok"] != 1 || row.RequestsByOutcome["upstream_abort"] != 2 {
		t.Fatalf("requests_by_outcome = %+v", row.RequestsByOutcome)
	}
	if len(row.FailuresTop) != 1 || row.FailuresTop[0].Outcome != "upstream_abort" || row.FailuresTop[0].Code != "upstream_529" || row.FailuresTop[0].Count != 2 {
		t.Fatalf("failures_top = %+v", row.FailuresTop)
	}
	if row.RecentFailure == "" || row.RecentFailureAt == nil {
		t.Fatalf("recent failure missing: %q at=%v", row.RecentFailure, row.RecentFailureAt)
	}
	if row.UsageComplete {
		t.Fatalf("usage_complete should be false when state carries no result usage")
	}
	if len(row.UsageMissingFields) != 2 {
		t.Fatalf("usage_missing_fields = %v, want input_tokens+output_tokens", row.UsageMissingFields)
	}
}

func TestKernelWorkloadUsageCompleteFlag(t *testing.T) {
	k := NewKernel(nil, time.Minute)
	settings := slotkernel.DefaultSlotKernelSettings()
	rel, err := k.acquireTurn(settings, 2002)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	st := &slotkernel.BridgeState{InputTokens: 0, OutputTokens: 0}
	st.AggregateCollect(slotkernel.StreamEvent{
		Type:      "result",
		Subtype:   "success",
		SessionID: "s",
		Raw:       []byte(`{"type":"result","subtype":"success","usage":{"input_tokens":0,"output_tokens":0},"session_id":"s"}`),
	})
	if !st.UsageComplete() || len(st.UsageMissingFields()) != 0 {
		t.Fatalf("expected complete usage with reported zeros: complete=%v missing=%v", st.UsageComplete(), st.UsageMissingFields())
	}
	k.turnFinishedObs(2002, time.Now(), time.Now(), nil, &TurnResult{State: st})
	rel()
	snap := k.Workload()
	for _, a := range snap.Accounts {
		if a.AccountID == 2002 {
			if !a.UsageComplete || len(a.UsageMissingFields) != 0 || a.UsageCompleteTurns != 1 || a.UsageIncompleteTurns != 0 {
				t.Fatalf("usage proof = %+v", a)
			}
			return
		}
	}
	t.Fatal("account 2002 row missing")
}
