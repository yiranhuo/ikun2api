package cragkernel

import (
	"sort"
	"time"
)

// accountTurnStats 是按上游账号累计的 CRAG 逐轮统计（进程内，重启归零）。
type accountTurnStats struct {
	Started        int64
	OK             int64
	Failed         int64
	LastTurnAt     time.Time
	LastError      string
	LastDurationMs int64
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
		}
		snap.Accounts = append(snap.Accounts, row)
	}
	k.capMu.Unlock()
	sort.Slice(snap.Accounts, func(i, j int) bool { return snap.Accounts[i].AccountID < snap.Accounts[j].AccountID })
	return snap
}
