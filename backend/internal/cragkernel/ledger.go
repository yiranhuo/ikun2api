package cragkernel

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// Handoff error codes. They mirror the native_handoff_v1 contract: a missing,
// invalid, conflicting or incomplete continuation is never papered over and the
// gateway must not replay or fabricate a result.
const (
	CodeMissing    = "native_handoff_missing"
	CodeInvalid    = "native_handoff_invalid"
	CodeConflict   = "native_handoff_conflict"
	CodeIncomplete = "native_handoff_incomplete"
	CodeReplayed   = "tool_result_replayed"
	CodeExpired    = "tool_result_expired"
)

// HandoffError carries an HTTP status alongside the stable machine code.
type HandoffError struct {
	Code    string
	Status  int
	Message string
}

func (e *HandoffError) Error() string { return e.Code + ": " + e.Message }

func newHandoffErr(code string, status int, format string, args ...any) *HandoffError {
	return &HandoffError{Code: code, Status: status, Message: fmt.Sprintf(format, args...)}
}

// PendingTool is one tool_use that was handed to the caller and awaits a
// tool_result in the next caller turn.
type PendingTool struct {
	ToolUseID     string
	Name          string
	ArgumentsHash string
}

// Handoff is the ledger record of one native tool_use handoff. Seed holds the
// native transcript rows up to and including the assistant tool_use row; a
// continuation turn replays those rows plus one synthesized tool_result row.
type Handoff struct {
	ID              string
	AccountID       int64
	SessionKey      string
	NativeSessionID string
	Model           string
	Seed            [][]byte
	Tools           []PendingTool
	CreatedAt       time.Time
	ExpiresAt       time.Time
	// InFlight is set while a continuation turn that claimed this handoff is
	// running; a concurrent replay is rejected exactly like a consumed one.
	// InFlight is rolled back when the native turn fails before completion
	// (the caller may retry with the same tool_result) and committed to
	// Consumed when the turn succeeds.
	InFlight   bool
	Consumed   bool
	ConsumedAt time.Time
}

// Ledger is the per-tenant continuation ledger: tool_use -> tool_result
// binding with TTL, incomplete-set detection and permanent anti-replay
// tombstones (a consumed handoff is never forgotten, only expired).
type Ledger struct {
	mu        sync.Mutex
	byToolUse map[string]*Handoff
	ttl       time.Duration
	now       func() time.Time
}

// NewLedger creates a ledger with the given continuation TTL.
func NewLedger(ttl time.Duration) *Ledger {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &Ledger{byToolUse: map[string]*Handoff{}, ttl: ttl, now: time.Now}
}

// SetClock overrides the clock (tests).
func (l *Ledger) SetClock(fn func() time.Time) { l.mu.Lock(); l.now = fn; l.mu.Unlock() }

// SetTTL adjusts the TTL for future registrations.
func (l *Ledger) SetTTL(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	l.mu.Lock()
	l.ttl = ttl
	l.mu.Unlock()
}

// TTL returns the current continuation TTL.
func (l *Ledger) TTL() time.Duration { l.mu.Lock(); defer l.mu.Unlock(); return l.ttl }

// Register stores a handoff and binds every pending tool_use id to it. Seed is
// snapshotted so later transcript mutations cannot change what is replayed.
func (l *Ledger) Register(h *Handoff) error {
	if h == nil || len(h.Tools) == 0 {
		return newHandoffErr(CodeInvalid, 502, "handoff has no pending tool calls")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if h.ID == "" {
		h.ID = randomHex(12)
	}
	h.CreatedAt = now
	h.ExpiresAt = now.Add(l.ttl)
	h.Consumed = false
	seed := make([][]byte, len(h.Seed))
	for i, row := range h.Seed {
		seed[i] = append([]byte(nil), row...)
	}
	h.Seed = seed
	for _, t := range h.Tools {
		if t.ToolUseID == "" {
			return newHandoffErr(CodeInvalid, 502, "pending tool call without tool_use_id")
		}
		if existing, ok := l.byToolUse[t.ToolUseID]; ok {
			if existing.Consumed || existing.InFlight || existing.AccountID != h.AccountID {
				return newHandoffErr(CodeConflict, 409, "tool_use_id %s already bound", t.ToolUseID)
			}
			// Same tenant re-issuing an unconsumed id: replace the binding.
		}
	}
	for _, t := range h.Tools {
		l.byToolUse[t.ToolUseID] = h
	}
	return nil
}

// Consume validates a caller's tool_result set against the ledger and claims
// the bound handoff for a continuation turn. Replayed results return 409 and
// expired results return 410; neither path deletes state or clears the
// anti-replay tombstones. echoed holds the assistant tool_use blocks the
// caller replayed in its messages history; every answered tool_use must be
// echoed with the same name and arguments (history binding).
//
// The claim must be settled with Commit (turn succeeded) or Rollback (native
// turn failed before producing a result, caller may retry).
func (l *Ledger) Consume(accountID int64, sessionKey string, results []slotkernel.SlotToolResult, echoed ...PendingTool) (*Handoff, error) {
	if len(results) == 0 {
		return nil, newHandoffErr(CodeMissing, 502, "no tool_result blocks in continuation turn")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	seen := make(map[string]bool, len(results))
	var target *Handoff
	for _, r := range results {
		if r.ToolUseID == "" {
			return nil, newHandoffErr(CodeInvalid, 502, "tool_result without tool_use_id")
		}
		if seen[r.ToolUseID] {
			return nil, newHandoffErr(CodeInvalid, 502, "duplicate tool_use_id %s in one turn", r.ToolUseID)
		}
		seen[r.ToolUseID] = true
		h, ok := l.byToolUse[r.ToolUseID]
		if !ok {
			return nil, newHandoffErr(CodeMissing, 502, "no pending handoff for tool_use_id %s", r.ToolUseID)
		}
		if h.AccountID != accountID {
			return nil, newHandoffErr(CodeConflict, 502, "tool_use_id %s belongs to another tenant", r.ToolUseID)
		}
		if sessionKey != "" && h.SessionKey != "" && h.SessionKey != sessionKey {
			return nil, newHandoffErr(CodeConflict, 502, "tool_use_id %s belongs to another session", r.ToolUseID)
		}
		if target != nil && target != h {
			return nil, newHandoffErr(CodeConflict, 502, "tool_result set spans multiple handoffs")
		}
		target = h
	}
	if target.Consumed || target.InFlight {
		return nil, newHandoffErr(CodeReplayed, 409, "tool_result for %s was already consumed", firstID(results))
	}
	if !now.Before(target.ExpiresAt) {
		return nil, newHandoffErr(CodeExpired, 410, "tool_result for %s expired at %s", firstID(results), target.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if len(seen) != len(target.Tools) {
		missing := make([]string, 0, len(target.Tools))
		for _, t := range target.Tools {
			if !seen[t.ToolUseID] {
				missing = append(missing, t.ToolUseID)
			}
		}
		return nil, newHandoffErr(CodeIncomplete, 502, "incomplete tool_result set, missing %v", missing)
	}
	// Verify the caller echoed the pending tools in the assistant history: the
	// handoff binding is (tenant, tool id, tool name, arguments).
	echoedByID := make(map[string]PendingTool, len(echoed))
	for _, e := range echoed {
		echoedByID[e.ToolUseID] = e
	}
	for _, t := range target.Tools {
		if !seen[t.ToolUseID] {
			return nil, newHandoffErr(CodeIncomplete, 502, "missing tool_use_id %s", t.ToolUseID)
		}
		e, ok := echoedByID[t.ToolUseID]
		if !ok {
			return nil, newHandoffErr(CodeInvalid, 502, "tool_result for %s is not preceded by its assistant tool_use in history", t.ToolUseID)
		}
		if e.Name != t.Name || e.ArgumentsHash != t.ArgumentsHash {
			return nil, newHandoffErr(CodeConflict, 502, "tool_use %s was altered in caller history", t.ToolUseID)
		}
	}
	target.InFlight = true
	cp := *target
	cp.Seed = make([][]byte, len(target.Seed))
	copy(cp.Seed, target.Seed)
	return &cp, nil
}

// Commit finalizes a claimed handoff after a successful continuation turn.
func (l *Ledger) Commit(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h := l.byIDLocked(id); h != nil && h.InFlight && !h.Consumed {
		h.InFlight = false
		h.Consumed = true
		h.ConsumedAt = l.now()
	}
}

// Rollback releases a claimed handoff when the continuation turn failed before
// producing a provider result. State other than the claim is untouched.
func (l *Ledger) Rollback(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h := l.byIDLocked(id); h != nil && h.InFlight && !h.Consumed {
		h.InFlight = false
	}
}

func (l *Ledger) byIDLocked(id string) *Handoff {
	for _, h := range l.byToolUse {
		if h.ID == id {
			return h
		}
	}
	return nil
}

// Prune removes long-expired consumed tombstones (housekeeping only).
func (l *Ledger) Prune(olderThan time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := l.now().Add(-olderThan)
	n := 0
	for id, h := range l.byToolUse {
		if h.Consumed && h.ConsumedAt.Before(cutoff) {
			delete(l.byToolUse, id)
			n++
		}
	}
	return n
}

func firstID(results []slotkernel.SlotToolResult) string {
	if len(results) == 0 {
		return ""
	}
	return results[0].ToolUseID
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// HashArguments returns a stable fingerprint of a tool_use input object.
func HashArguments(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	canon, err := json.Marshal(v)
	if err != nil {
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}
