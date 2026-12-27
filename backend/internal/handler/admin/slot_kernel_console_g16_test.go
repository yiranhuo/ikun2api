package admin

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/cragkernel"
	"github.com/stretchr/testify/require"
)

// G16/G6: applyWorkload copies latency, first-byte, failure aggregation and
// usage-completion proof onto the console channel row.
func TestApplyWorkloadCopiesG16AndG6Fields(t *testing.T) {
	at := time.Now().Add(-time.Minute)
	var row SlotKernelConsoleChannel
	applyWorkload(&row, cragkernel.WorkloadAccount{
		AccountID:            1038,
		TurnsStarted:         9,
		TurnsOK:              6,
		TurnsFailed:          3,
		LastDurationMs:       420,
		P95DurationMs:        1500,
		P95FirstByteMs:       300,
		FailuresTop:          []cragkernel.FailureCount{{Outcome: "upstream_abort", Code: "upstream_529", Count: 2}},
		RecentFailure:        "upstream_abort:upstream_529 — boom",
		RecentFailureAt:      &at,
		RequestsByOutcome:    map[string]int64{"ok": 6, "upstream_abort": 2, "timeout": 1},
		UsageComplete:        false,
		UsageMissingFields:   []string{"input_tokens"},
		UsageCompleteTurns:   8,
		UsageIncompleteTurns: 1,
	})
	require.Equal(t, int64(1500), row.P95DurationMs)
	require.Equal(t, int64(300), row.P95FirstByteMs)
	require.Len(t, row.FailuresTop, 1)
	require.Equal(t, "upstream_529", row.FailuresTop[0].Code)
	require.Equal(t, "upstream_abort:upstream_529 — boom", row.RecentFailure)
	require.NotNil(t, row.RecentFailureAt)
	require.Equal(t, int64(2), row.RequestsByOutcome["upstream_abort"])
	require.False(t, row.UsageComplete)
	require.Equal(t, []string{"input_tokens"}, row.UsageMissingFields)
	require.Equal(t, int64(8), row.UsageCompleteTurns)
	require.Equal(t, int64(1), row.UsageIncompleteTurns)

	raw, err := json.Marshal(row)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	for _, key := range []string{"p95_duration_ms", "p95_first_byte_ms", "failures_top", "recent_failure", "recent_failure_at", "requests_by_outcome", "usage_complete", "usage_missing_fields", "usage_complete_turns", "usage_incomplete_turns"} {
		_, ok := m[key]
		require.Truef(t, ok, "console JSON missing %s", key)
	}
	require.Equal(t, false, m["usage_complete"])
}
