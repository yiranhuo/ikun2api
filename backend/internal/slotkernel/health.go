package slotkernel

import (
	"fmt"
	"sync"
	"time"
)

// SlotState 是槽的生命周期状态（P1-06）。
type SlotState string

const (
	SlotCold     SlotState = "cold"
	SlotStarting SlotState = "starting"
	SlotReady    SlotState = "ready"
	SlotBusy     SlotState = "busy"
	SlotDegraded SlotState = "degraded"
	SlotDead     SlotState = "dead"
)

// validTransitions 是状态迁移表：
//
//	cold → starting
//	starting → ready | degraded | dead
//	ready ↔ busy
//	ready → degraded | dead
//	busy → degraded | dead
//	degraded → starting | dead
//	dead → starting（走退避，由 RestartAllowed 把关）
var validTransitions = map[SlotState][]SlotState{
	SlotCold:     {SlotStarting},
	SlotStarting: {SlotReady, SlotDegraded, SlotDead},
	SlotReady:    {SlotBusy, SlotDegraded, SlotDead},
	SlotBusy:     {SlotReady, SlotDegraded, SlotDead},
	SlotDegraded: {SlotStarting, SlotDead},
	SlotDead:     {SlotStarting},
}

// ErrInvalidTransition 表示请求的状态迁移不在迁移表里。
type ErrInvalidTransition struct {
	From, To SlotState
}

func (e *ErrInvalidTransition) Error() string {
	return fmt.Sprintf("slotkernel: invalid slot state transition %s -> %s", e.From, e.To)
}

// Slot 是一个槽（绑定到一个账号的一个 cc 进程）的运行时状态。
type Slot struct {
	ID         string
	AccountID  int64
	State      SlotState
	Proc       *CcProcess
	LastActive time.Time
	Restarts   int
	RestartWin []time.Time

	// mcp 是 SDK MCP 桥状态（initialize 指纹、工具表、挂起的 tools/call）。
	mcp *SlotMCP

	mu sync.Mutex
}

// NewSlot 返回一个 cold 状态的槽。
func NewSlot(id string, accountID int64) *Slot {
	return &Slot{ID: id, AccountID: accountID, State: SlotCold, mcp: newSlotMCP()}
}

// MCP 返回该槽的 SDK MCP 桥状态（跨租约存活）。
func (s *Slot) MCP() *SlotMCP {
	if s == nil {
		return nil
	}
	if s.mcp == nil {
		s.mcp = newSlotMCP()
	}
	return s.mcp
}

// Transition 校验并执行状态迁移。非法迁移返回 *ErrInvalidTransition 且不改状态。
// 进入 ready/busy 时刷新 LastActive。
func (s *Slot) Transition(to SlotState) error {
	if s == nil {
		return fmt.Errorf("slotkernel: nil slot")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	from := s.State
	if from == to {
		// 同状态重复迁移视为幂等（healthy 轮询会反复调）。
		return nil
	}
	allowed := false
	for _, next := range validTransitions[from] {
		if next == to {
			allowed = true
			break
		}
	}
	if !allowed {
		return &ErrInvalidTransition{From: from, To: to}
	}
	s.State = to
	if to == SlotReady || to == SlotBusy {
		s.LastActive = time.Now()
	}
	if to == SlotStarting {
		s.Restarts++
	}
	return nil
}

// StateOf 返回当前状态（加锁读）。
func (s *Slot) StateOf() SlotState {
	if s == nil {
		return SlotDead
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.State
}

// MarkRestart 记录一次重启尝试，返回本次是否允许重启：
// 5 分钟窗口内超过 max 次则拒绝（不再重启，等人工/冷却）。
func (s *Slot) MarkRestart(now time.Time, maxPer5Min int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxPer5Min <= 0 {
		return true
	}
	cutoff := now.Add(-5 * time.Minute)
	kept := s.RestartWin[:0]
	for _, t := range s.RestartWin {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	s.RestartWin = kept
	if len(s.RestartWin) >= maxPer5Min {
		return false
	}
	s.RestartWin = append(s.RestartWin, now)
	return true
}

// RestartAllowed 判断现在是否还允许重启（不记录）。
func (s *Slot) RestartAllowed(now time.Time, maxPer5Min int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxPer5Min <= 0 {
		return true
	}
	cutoff := now.Add(-5 * time.Minute)
	count := 0
	for _, t := range s.RestartWin {
		if t.After(cutoff) {
			count++
		}
	}
	return count < maxPer5Min
}

// RestartBackoff 返回第 n 次重启应等待的时长（n 从 0 开始，越界取最后一个）。
// 默认序列 [1,2,4,8,16] 秒。
func RestartBackoff(backoff []int, n int) time.Duration {
	if len(backoff) == 0 {
		return 0
	}
	if n < 0 {
		n = 0
	}
	if n >= len(backoff) {
		n = len(backoff) - 1
	}
	return time.Duration(backoff[n]) * time.Second
}
