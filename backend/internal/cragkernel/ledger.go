package cragkernel

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	ID string
	// Tenant is the isolation boundary of the continuation ledger. When the
	// caller is authenticated with an API key it is key:<APIKeyID> so a
	// continuation may land on any account serving that key; direct kernel
	// callers without a key identity use acct:<AccountID>.
	Tenant string
	// AccountID is the legacy numeric tenant key written by snapshots before
	// the ledger became tenant-scoped. It is migrated into Tenant on load and
	// never written for new handoffs.
	AccountID int64 `json:"AccountID,omitempty"`
	// OriginAccountID is the upstream account that produced the seed transcript
	// (G8). A continuation served by a different account drops foreign
	// account-signed thinking blocks from the seed instead of replaying them.
	OriginAccountID int64 `json:"OriginAccountID,omitempty"`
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

// legacySessionKeyRe matches session snapshot map keys written before the
// tenant split: "<accountID>|<client session key>".
var legacySessionKeyRe = regexp.MustCompile(`^([0-9]+)\|(.*)$`)

// migrateSnapshotKeys rewrites session snapshot map keys from the legacy
// "<accountID>|<key>" shape into "<tenant>|<key>" so snapshots persisted before
// the tenant split stay reachable after an upgrade.
func migrateSnapshotKeys(sessions map[string]*sessionSnapshot) map[string]*sessionSnapshot {
	out := make(map[string]*sessionSnapshot, len(sessions))
	for k, v := range sessions {
		if m := legacySessionKeyRe.FindStringSubmatch(k); m != nil {
			var acct int64
			if _, err := fmt.Sscanf(m[1], "%d", &acct); err == nil && acct > 0 {
				k = AccountTenant(acct) + "|" + m[2]
			}
		}
		out[k] = v
	}
	return out
}

// AccountTenant returns the ledger tenant for an account-scoped caller.
func AccountTenant(accountID int64) string { return fmt.Sprintf("acct:%d", accountID) }

// KeyTenant returns the ledger tenant for an authenticated API key.
func KeyTenant(apiKeyID int64) string { return fmt.Sprintf("key:%d", apiKeyID) }

// Ledger is the per-tenant continuation ledger: tool_use -> tool_result
// binding with TTL, incomplete-set detection and permanent anti-replay
// tombstones (a consumed handoff is never forgotten, only expired).
type Ledger struct {
	mu        sync.Mutex
	byToolUse map[string]*Handoff
	ttl       time.Duration
	now       func() time.Time
	// path, when non-empty, is the JSON snapshot file that mirrors every
	// mutation (Register/Consume/Commit/Rollback/Prune) so anti-replay
	// tombstones survive a gateway restart.
	path string
}

// NewLedger creates a ledger with the given continuation TTL.
func NewLedger(ttl time.Duration) *Ledger {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &Ledger{byToolUse: map[string]*Handoff{}, ttl: ttl, now: time.Now}
}

// SetPersistence attaches the ledger to a JSON snapshot file and loads any
// existing state from it. Every later mutation is written back atomically
// (temp file + rename). Called once at construction time.
func (l *Ledger) SetPersistence(path string) error {
	if path == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	handoffs, err := loadLedgerFile(path)
	if err != nil {
		return err
	}
	for _, h := range handoffs {
		if h == nil || h.ID == "" || len(h.Tools) == 0 {
			continue
		}
		// A claim that was InFlight when the process died can never have been
		// committed (Commit happens in-process before a response is written):
		// release it on recovery so the caller may retry the same tool_result.
		// Consumed tombstones stay consumed.
		if h.InFlight && !h.Consumed {
			h.InFlight = false
		}
		if h.Tenant == "" && h.AccountID != 0 {
			h.Tenant = AccountTenant(h.AccountID)
			h.AccountID = 0
		}
		if h.Tenant == "" {
			continue
		}
		for _, t := range h.Tools {
			l.byToolUse[t.ToolUseID] = h
		}
	}
	l.path = path
	return l.saveLocked()
}

// ledgerFile is the on-disk shape: unique handoff records. The in-memory
// tool_use -> *Handoff index is rebuilt on load (so shared pointers stay
// shared, which the multi-tool set checks rely on).
type ledgerFile struct {
	Handoffs []*Handoff `json:"handoffs"`
}

func loadLedgerFile(path string) ([]*Handoff, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var f ledgerFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("cragkernel: ledger snapshot %s: %w", path, err)
	}
	return f.Handoffs, nil
}

// saveLocked writes the ledger snapshot atomically. Caller holds l.mu.
func (l *Ledger) saveLocked() error {
	if l.path == "" {
		return nil
	}
	seen := make(map[string]bool, len(l.byToolUse))
	unique := make([]*Handoff, 0, len(l.byToolUse))
	for _, h := range l.byToolUse {
		if h == nil || seen[h.ID] {
			continue
		}
		seen[h.ID] = true
		unique = append(unique, h)
	}
	raw, err := json.Marshal(ledgerFile{Handoffs: unique})
	if err != nil {
		return err
	}
	return atomicWriteFile(l.path, raw, 0o600)
}

// atomicWriteFile writes data to a temp file in the same directory and renames
// it over path so readers never observe a partial snapshot.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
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
	if h.Tenant == "" {
		return newHandoffErr(CodeInvalid, 502, "handoff without tenant")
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
			if existing.Consumed || existing.InFlight || existing.Tenant != h.Tenant {
				return newHandoffErr(CodeConflict, 409, "tool_use_id %s already bound", t.ToolUseID)
			}
			// Same tenant re-issuing an unconsumed id: replace the binding.
		}
	}
	for _, t := range h.Tools {
		l.byToolUse[t.ToolUseID] = h
	}
	if err := l.saveLocked(); err != nil {
		return err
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
func (l *Ledger) Consume(tenant string, sessionKey string, results []slotkernel.SlotToolResult, echoed ...PendingTool) (*Handoff, error) {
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
		if h.Tenant != tenant {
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
	if err := l.saveLocked(); err != nil {
		target.InFlight = false
		return nil, newHandoffErr(CodeInvalid, 502, "handoff ledger persistence failed: %v", err)
	}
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
		_ = l.saveLocked()
	}
}

// Rollback releases a claimed handoff when the continuation turn failed before
// producing a provider result. State other than the claim is untouched.
func (l *Ledger) Rollback(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h := l.byIDLocked(id); h != nil && h.InFlight && !h.Consumed {
		h.InFlight = false
		_ = l.saveLocked()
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

// Prune removes long-expired consumed tombstones and abandoned handoffs.
// Consumed tombstones younger than olderThan are kept so a replay still gets
// 409; unconsumed handoffs are kept until olderThan past their expiry so a
// late tool_result still gets 410 instead of a bare "missing", and are only
// dropped once idle (InFlight claims are never pruned).
func (l *Ledger) Prune(olderThan time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := l.now().Add(-olderThan)
	n := 0
	for id, h := range l.byToolUse {
		drop := false
		if h.Consumed {
			drop = h.ConsumedAt.Before(cutoff)
		} else if !h.InFlight && !h.ExpiresAt.IsZero() && h.ExpiresAt.Before(cutoff) {
			drop = true
		}
		if drop {
			delete(l.byToolUse, id)
			n++
		}
	}
	if n > 0 {
		_ = l.saveLocked()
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

// TenantCounts returns the number of tool_use bindings per tenant (one per
// pending or tombstoned tool call). Introspection only; not on the wire.
func (l *Ledger) TenantCounts() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]int{}
	for _, h := range l.byToolUse {
		out[h.Tenant]++
	}
	return out
}

// PendingByAccount returns the number of unconsumed handoffs per upstream
// account (one handoff carries one or more pending tool calls). Introspection
// only; not on the wire.
func (l *Ledger) PendingByAccount() map[int64]int {
	out := map[int64]int{}
	if l == nil {
		return out
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := map[*Handoff]struct{}{}
	for _, h := range l.byToolUse {
		if h == nil || h.Consumed || h.InFlight {
			// Consumed = finished; InFlight = already claimed by a running
			// continuation turn. Only un-claimed handoffs are pending.
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out[h.AccountID]++
	}
	return out
}

// PendingTotal returns the total number of unconsumed handoffs.
func (l *Ledger) PendingTotal() int64 {
	var n int64
	for _, c := range l.PendingByAccount() {
		n += int64(c)
	}
	return n
}

// Flush atomically persists the ledger to its configured path. A ledger with
// no persistence path is a no-op. Used by Kernel.Close on shutdown.
func (l *Ledger) Flush() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.saveLocked()
}
