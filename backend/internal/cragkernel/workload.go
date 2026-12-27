package cragkernel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// accountTurnStats 是按上游账号累计的 CRAG 逐轮统计（进程内，重启归零）。
type accountTurnStats struct {
	Started        int64
	OK             int64
	Failed         int64
	LastTurnAt     time.Time
	LastError      string
	LastDurationMs int64

	// G16: latency samples (ring), outcomes and failure reasons.
	durations  []int64
	firstBytes []int64
	outcomes   map[string]int64
	failures   map[string]int64 // "outcome|code" → count
	lastFail   string
	lastFailAt time.Time

	// G6: last turn's usage completion proof.
	usageComplete        bool
	usageMissing         []string
	usageCompleteTurns   int64
	usageIncompleteTurns int64
}

// maxLatencySamples bounds the per-account ring used for p95 estimates.
const maxLatencySamples = 256

// FailureCount is one aggregated failure reason (G16).
type FailureCount struct {
	Outcome string `json:"outcome"`
	Code    string `json:"code"`
	Count   int64  `json:"count"`
}

// WorkloadAccount 是单个账号的 CRAG 实时工作量。
type WorkloadAccount struct {
	AccountID       int64     `json:"account_id"`
	ActiveTurns     int       `json:"active_turns"`
	TurnsStarted    int64     `json:"turns_started"`
	TurnsOK         int64     `json:"turns_ok"`
	TurnsFailed     int64     `json:"turns_failed"`
	PendingHandoffs int       `json:"pending_handoffs"`
	LastTurnAt      time.Time `json:"last_turn_at,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
	LastDurationMs  int64     `json:"last_duration_ms,omitempty"`

	// G16 observability (process lifetime).
	P95DurationMs     int64            `json:"p95_duration_ms,omitempty"`
	P95FirstByteMs    int64            `json:"p95_first_byte_ms,omitempty"`
	FailuresTop       []FailureCount   `json:"failures_top,omitempty"`
	RecentFailure     string           `json:"recent_failure,omitempty"`
	RecentFailureAt   *time.Time       `json:"recent_failure_at,omitempty"`
	RequestsByOutcome map[string]int64 `json:"requests_by_outcome,omitempty"`

	// G6: completion proof of the last finished turn's usage. A counter that
	// is 0 with its name in UsageMissingFields was NOT reported by the
	// provider ("missing"), as opposed to a provider-reported real 0.
	UsageComplete        bool     `json:"usage_complete"`
	UsageMissingFields   []string `json:"usage_missing_fields,omitempty"`
	UsageCompleteTurns   int64    `json:"usage_complete_turns"`
	UsageIncompleteTurns int64    `json:"usage_incomplete_turns"`
}

// WorkloadSnapshot 是 CRAG 内核某一时刻的工作量快照。
type WorkloadSnapshot struct {
	Active             int               `json:"active"`
	MaxTurns           int               `json:"max_turns"`
	MaxTurnsPerAccount int               `json:"max_turns_per_account"`
	PendingHandoffs    int64             `json:"pending_handoffs"`
	Accounts           []WorkloadAccount `json:"accounts"`
}

func truncateErrText(s string) string {
	const max = 400
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// turnStartedLocked 在容量计数成功后调用（持有 capMu），累计该账号的启动次数与最新容量上限。
func (k *Kernel) turnStartedLocked(accountID int64, maxSlots, perAccount int) {
	k.capMaxSlots, k.capMaxPerAccount = maxSlots, perAccount
	if k.turnStats == nil {
		k.turnStats = map[int64]*accountTurnStats{}
	}
	st := k.turnStats[accountID]
	if st == nil {
		st = &accountTurnStats{}
		k.turnStats[accountID] = st
	}
	st.Started++
}

// turnFinished 记录一轮结束（errText 非空表示失败）。
func (k *Kernel) turnFinished(accountID int64, started time.Time, errText string) {
	if k == nil {
		return
	}
	k.capMu.Lock()
	defer k.capMu.Unlock()
	if k.turnStats == nil {
		k.turnStats = map[int64]*accountTurnStats{}
	}
	st := k.turnStats[accountID]
	if st == nil {
		st = &accountTurnStats{}
		k.turnStats[accountID] = st
	}
	st.LastTurnAt = time.Now()
	if d := time.Since(started); d > 0 {
		st.LastDurationMs = d.Milliseconds()
	}
	if errText != "" {
		st.Failed++
		st.LastError = truncateErrText(errText)
	} else {
		st.OK++
		st.LastError = ""
	}
}

// turnOutcomeError 把一次 runTurn 的结果折叠成错误文本（空串表示成功）。
func turnOutcomeError(err error, res *TurnResult) string {
	if err != nil {
		return err.Error()
	}
	if res != nil && res.State != nil && res.State.IsError {
		if s := res.State.ErrorMessage; s != "" {
			return s
		}
		if s := res.State.ErrorSubtype; s != "" {
			return "error: " + s
		}
		return "turn ended in error state"
	}
	return ""
}

// classifyTurnOutcome folds a finished turn into (outcome, error code) for the
// console's failure aggregation (G16). An empty error with a non-error result
// is "ok"; a native tool handoff is "handoff"; result-level errors keep the
// provider subtype as code.
func classifyTurnOutcome(err error, res *TurnResult) (outcome, code string) {
	if err != nil {
		var ua *UpstreamAbortError
		switch {
		case errors.As(err, &ua):
			if ua.StatusCode > 0 {
				return "upstream_abort", fmt.Sprintf("upstream_%d", ua.StatusCode)
			}
			return "upstream_abort", "upstream_abort"
		case errors.Is(err, ErrTurnTimeout):
			return "timeout", "turn_timeout"
		case errors.Is(err, context.Canceled):
			return "canceled", "canceled"
		case errors.Is(err, slotkernel.ErrNoCapacity):
			return "rejected", "no_capacity"
		case errors.Is(err, slotkernel.ErrVersionMismatch):
			return "rejected", "version_mismatch"
		case errors.Is(err, slotkernel.ErrSafetyReportFailed):
			return "rejected", "safety_report_unmet"
		case errors.Is(err, slotkernel.ErrEgressUnhealthy):
			return "rejected", "egress_unhealthy"
		case errors.Is(err, slotkernel.ErrNoBoundProxy):
			return "rejected", "no_bound_proxy"
		default:
			return "failed", "kernel_error"
		}
	}
	if res != nil && res.State != nil && res.State.IsError {
		code := res.State.ErrorSubtype
		if code == "" {
			code = "result_error"
		}
		return "error", code
	}
	if res != nil && res.Handoff {
		return "handoff", ""
	}
	return "ok", ""
}

// turnFinishedObs records a finished turn including latency and failure reason.
// firstByte is zero when the native process produced no observable output.
func (k *Kernel) turnFinishedObs(accountID int64, started, firstByte time.Time, err error, res *TurnResult) {
	if k == nil {
		return
	}
	errText := turnOutcomeError(err, res)
	outcome, code := classifyTurnOutcome(err, res)
	durMs := time.Since(started).Milliseconds()
	var fbMs int64
	if !firstByte.IsZero() {
		fbMs = firstByte.Sub(started).Milliseconds()
		if fbMs < 0 {
			fbMs = 0
		}
	}
	k.turnFinished(accountID, started, errText)

	var usageComplete bool
	var usageMissing []string
	if res != nil && res.State != nil {
		usageComplete = res.State.UsageComplete()
		usageMissing = res.State.UsageMissingFields()
	}

	k.capMu.Lock()
	defer k.capMu.Unlock()
	st := k.turnStats[accountID]
	if st == nil {
		return
	}
	st.usageComplete = usageComplete
	st.usageMissing = usageMissing
	if usageComplete {
		st.usageCompleteTurns++
	} else {
		st.usageIncompleteTurns++
	}
	st.durations = appendRing(st.durations, durMs)
	if !firstByte.IsZero() {
		st.firstBytes = appendRing(st.firstBytes, fbMs)
	}
	if st.outcomes == nil {
		st.outcomes = map[string]int64{}
	}
	st.outcomes[outcome]++
	if outcome != "ok" && outcome != "handoff" {
		if st.failures == nil {
			st.failures = map[string]int64{}
		}
		st.failures[outcome+"|"+code]++
		st.lastFail = outcome
		if code != "" {
			st.lastFail += ":" + code
		}
		if errText != "" {
			st.lastFail += " — " + truncateErrText(errText)
		}
		st.lastFailAt = time.Now()
	}
}

func appendRing(samples []int64, v int64) []int64 {
	if len(samples) >= maxLatencySamples {
		copy(samples, samples[1:])
		samples[len(samples)-1] = v
		return samples
	}
	return append(samples, v)
}

// p95 returns the nearest-rank 95th percentile of the samples (0 when empty).
func p95(samples []int64) int64 {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]int64(nil), samples...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := (95*len(cp)+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// Workload 返回当前 CRAG 内核工作量快照（安全可并发调用）。
func (k *Kernel) Workload() WorkloadSnapshot {
	snap := WorkloadSnapshot{Accounts: []WorkloadAccount{}}
	if k == nil {
		return snap
	}
	pending := map[int64]int{}
	if k.ledger != nil {
		pending = k.ledger.PendingByAccount()
		snap.PendingHandoffs = k.ledger.PendingTotal()
	}
	k.capMu.Lock()
	snap.Active = k.active
	snap.MaxTurns = k.capMaxSlots
	snap.MaxTurnsPerAccount = k.capMaxPerAccount
	ids := map[int64]struct{}{}
	for id := range k.turnStats {
		ids[id] = struct{}{}
	}
	for id := range k.activeByAccount {
		ids[id] = struct{}{}
	}
	for id := range pending {
		ids[id] = struct{}{}
	}
	for id := range ids {
		row := WorkloadAccount{AccountID: id, ActiveTurns: k.activeByAccount[id], PendingHandoffs: pending[id]}
		if st := k.turnStats[id]; st != nil {
			row.TurnsStarted, row.TurnsOK, row.TurnsFailed = st.Started, st.OK, st.Failed
			row.LastTurnAt, row.LastError, row.LastDurationMs = st.LastTurnAt, st.LastError, st.LastDurationMs
			row.UsageComplete = st.usageComplete
			row.UsageMissingFields = append([]string(nil), st.usageMissing...)
			row.UsageCompleteTurns = st.usageCompleteTurns
			row.UsageIncompleteTurns = st.usageIncompleteTurns
			row.P95DurationMs = p95(st.durations)
			row.P95FirstByteMs = p95(st.firstBytes)
			row.RecentFailure = st.lastFail
			if !st.lastFailAt.IsZero() {
				t := st.lastFailAt
				row.RecentFailureAt = &t
			}
			if len(st.outcomes) > 0 {
				row.RequestsByOutcome = make(map[string]int64, len(st.outcomes))
				for o, n := range st.outcomes {
					row.RequestsByOutcome[o] = n
				}
			}
			if len(st.failures) > 0 {
				top := make([]FailureCount, 0, len(st.failures))
				for key, n := range st.failures {
					outcome, code := key, ""
					for i := 0; i < len(key); i++ {
						if key[i] == '|' {
							outcome, code = key[:i], key[i+1:]
							break
						}
					}
					top = append(top, FailureCount{Outcome: outcome, Code: code, Count: n})
				}
				sort.Slice(top, func(i, j int) bool {
					if top[i].Count != top[j].Count {
						return top[i].Count > top[j].Count
					}
					if top[i].Outcome != top[j].Outcome {
						return top[i].Outcome < top[j].Outcome
					}
					return top[i].Code < top[j].Code
				})
				if len(top) > 5 {
					top = top[:5]
				}
				row.FailuresTop = top
			}
		}
		snap.Accounts = append(snap.Accounts, row)
	}
	k.capMu.Unlock()
	sort.Slice(snap.Accounts, func(i, j int) bool { return snap.Accounts[i].AccountID < snap.Accounts[j].AccountID })
	return snap
}
