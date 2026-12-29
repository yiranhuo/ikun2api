package cragkernel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/google/uuid"
)

// ErrUnsupportedParam is returned by CheckParams when the caller body carries
// a parameter the native kernel cannot honour. The gateway falls back to the
// plain HTTP path for such requests (explicit, never silent).
var ErrUnsupportedParam = errors.New("cragkernel: unsupported request parameter")

// ErrTurnTimeout is returned when a native turn exceeds its budget.
var ErrTurnTimeout = errors.New("cragkernel: native turn timed out")

// TurnPhase is the native_handoff state machine phase of one caller turn.
type TurnPhase string

const (
	PhaseIdle        TurnPhase = "idle"
	PhaseRunning     TurnPhase = "running"
	PhaseAwaitCaller TurnPhase = "awaiting_caller_tool_result"
	PhaseCompleted   TurnPhase = "completed"
	PhaseFailed      TurnPhase = "failed"
)

type handoffFSM struct {
	mu    sync.Mutex
	phase TurnPhase
}

var phaseTransitions = map[TurnPhase][]TurnPhase{
	PhaseIdle:        {PhaseRunning, PhaseFailed},
	PhaseRunning:     {PhaseAwaitCaller, PhaseCompleted, PhaseFailed},
	PhaseAwaitCaller: {PhaseCompleted, PhaseFailed},
}

func (f *handoffFSM) set(to TurnPhase) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.phase == "" {
		f.phase = PhaseIdle
	}
	if f.phase == to {
		return nil
	}
	for _, ok := range phaseTransitions[f.phase] {
		if ok == to {
			f.phase = to
			return nil
		}
	}
	return fmt.Errorf("cragkernel: invalid handoff transition %s -> %s", f.phase, to)
}

func (f *handoffFSM) get() TurnPhase {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.phase == "" {
		return PhaseIdle
	}
	return f.phase
}

// maxTokensDefault is the value the native CLI sends when no override is set.
const maxTokensDefault = 32000

// RequestOptions is the subset of caller request parameters the kernel maps
// onto the native CLI. Everything else is either harness-owned (the native CLI
// rebuilds it itself) or explicitly unsupported (-> HTTP fallback).
type RequestOptions struct {
	MaxTokens int
	Effort    string
	// Model is the caller-requested model id (used for per-model shaping).
	Model string
	// EffortDefault is the model policy's default effort (non-empty only when
	// the caller omitted output_config.effort). The service applies it for
	// non-official clients only.
	EffortDefault string
	// ThinkingType / ThinkingMax / ThinkingDisplay are the shaped thinking
	// parameters (after the per-model policy table in pkg/claude).
	ThinkingType    string
	ThinkingMax     *int
	ThinkingDisplay string
	// ContextManagementKeep is the "keep" value of the caller's
	// clear_thinking_20251015 edit ("all" is the only value the native CLI
	// reproduces; anything else is an explicit unsupported error).
	ContextManagementKeep string
	// ExtraBody carries caller sampling/tool-control parameters the native CLI
	// does not expose as flags but merges into its outbound request body via
	// CLAUDE_CODE_EXTRA_BODY (temperature, top_p, top_k, tool_choice,
	// stop_sequences, service_tier). Values are validated and copied verbatim;
	// harness-owned fields (model/messages/system/tools/thinking/stream/
	// max_tokens/output_config/metadata) are never placed here.
	ExtraBody map[string]json.RawMessage
}

// HasExtraBody reports whether the caller supplied parameters that must be
// merged via CLAUDE_CODE_EXTRA_BODY. The legacy M1 resident slot cannot honour
// them (it only reads model/system/tools/thinking/messages), so it falls back
// to HTTP when this is true.
func (o *RequestOptions) HasExtraBody() bool {
	return o != nil && len(o.ExtraBody) > 0
}

// ParseRequestOptions inspects an Anthropic Messages request body. Body-level
// keys the kernel cannot honour return ErrUnsupportedParam so the gateway can
// fall back to the HTTP upstream instead of silently dropping them.
//
// Accepted keys:
//   - model / messages / system / tools / thinking / stream / max_tokens:
//     consumed by the native CLI (max_tokens -> CLAUDE_CODE_MAX_OUTPUT_TOKENS,
//     thinking -> set_max_thinking_tokens / native default).
//   - output_config.effort: mapped to `--effort <low|medium|high|xhigh|max>`.
//   - context_management / diagnostics / metadata: harness-owned fields that a
//     real Claude Code client always sends; the native CLI builds its own
//     context-management hints and diagnostics, metadata.user_id feeds the
//     session key (parsed by the gateway).
func ParseRequestOptions(body []byte) (*RequestOptions, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("%w: body is not a JSON object", ErrUnsupportedParam)
	}
	allowed := map[string]bool{
		"model": true, "messages": true, "system": true, "tools": true,
		"thinking": true, "stream": true, "max_tokens": true,
		"context_management": true, "output_config": true, "diagnostics": true, "metadata": true,
		// Passed through CLAUDE_CODE_EXTRA_BODY (validated below).
		"temperature": true, "top_p": true, "top_k": true, "tool_choice": true,
		"stop_sequences": true, "service_tier": true,
	}
	for k, v := range fields {
		if len(bytes.TrimSpace(v)) == 0 || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			continue
		}
		if !allowed[k] {
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedParam, k)
		}
	}
	opts := &RequestOptions{}
	if v, ok := fields["model"]; ok {
		var model string
		if json.Unmarshal(v, &model) == nil {
			opts.Model = model
		}
	}
	policy, policyKnown := claude.ModelPolicyFor(opts.Model)
	if v, ok := fields["max_tokens"]; ok {
		var n int
		if json.Unmarshal(v, &n) == nil && n > 0 {
			opts.MaxTokens = n
		}
	}
	if policyKnown {
		if opts.MaxTokens <= 0 {
			opts.MaxTokens = policy.DefaultMaxTokens
		}
		if policy.MaxTokensCap > 0 && opts.MaxTokens > policy.MaxTokensCap {
			opts.MaxTokens = policy.MaxTokensCap
		}
	}
	if v, ok := fields["output_config"]; ok && len(bytes.TrimSpace(v)) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		var oc map[string]json.RawMessage
		if err := json.Unmarshal(v, &oc); err != nil {
			return nil, fmt.Errorf("%w: output_config", ErrUnsupportedParam)
		}
		for k := range oc {
			if k != "effort" {
				return nil, fmt.Errorf("%w: output_config.%s", ErrUnsupportedParam, k)
			}
		}
		if ev, ok := oc["effort"]; ok && len(bytes.TrimSpace(ev)) > 0 && !bytes.Equal(bytes.TrimSpace(ev), []byte("null")) {
			var effort string
			if err := json.Unmarshal(ev, &effort); err != nil || !validEffort(effort) {
				return nil, fmt.Errorf("%w: output_config.effort", ErrUnsupportedParam)
			}
			opts.Effort = effort
		}
	}
	if policyKnown && opts.Effort != "" && !policy.Effort {
		return nil, fmt.Errorf("%w: output_config.effort not supported by model", ErrUnsupportedParam)
	}
	if policyKnown && policy.Effort && policy.DefaultEffort != "" {
		opts.EffortDefault = policy.DefaultEffort
	}
	// thinking: shaped by the per-model policy table.
	if v, ok := fields["thinking"]; ok && len(bytes.TrimSpace(v)) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		var th struct {
			Type         string `json:"type"`
			BudgetTokens *int   `json:"budget_tokens"`
			Display      string `json:"display"`
		}
		if err := json.Unmarshal(v, &th); err != nil {
			return nil, fmt.Errorf("%w: thinking", ErrUnsupportedParam)
		}
		effortForThinking := opts.Effort
		if effortForThinking == "" {
			effortForThinking = opts.EffortDefault
		}
		shaped := claude.ShapeThinking(opts.Model, th.Type, th.BudgetTokens, th.Display, effortForThinking, opts.MaxTokens)
		opts.ThinkingType = shaped.Type
		opts.ThinkingMax = shaped.Budget
		opts.ThinkingDisplay = shaped.Display
	} else if policyKnown {
		shaped := claude.ShapeThinking(opts.Model, "", nil, "", "", opts.MaxTokens)
		opts.ThinkingType = shaped.Type
		opts.ThinkingMax = shaped.Budget
		opts.ThinkingDisplay = shaped.Display
	}
	// context_management: only the native CLI's own clear_thinking_20251015
	// keep=all edit is reproducible; anything else is an explicit unsupported
	// parameter (HTTP fallback) instead of a silent drop.
	if v, ok := fields["context_management"]; ok && len(bytes.TrimSpace(v)) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		cm, cerr := parseContextManagementForKernel(v, policyKnown, policy)
		if cerr != nil {
			return nil, cerr
		}
		opts.ContextManagementKeep = cm
	}
	extraBody, eerr := parseExtraBody(fields)
	if eerr != nil {
		return nil, eerr
	}
	if len(extraBody) > 0 {
		opts.ExtraBody = extraBody
	}
	return opts, nil
}

// parseContextManagementForKernel validates a caller context_management
// object for the native kernel path. The CLI applies clear_thinking_20251015
// keep=all itself (captured 2.1.353 traffic); that exact edit is supported. Any
// other edit type or keep strategy is rejected with ErrUnsupportedParam so the
// gateway falls back to HTTP instead of silently ignoring it.
func parseContextManagementForKernel(raw json.RawMessage, policyKnown bool, policy claude.ModelPolicy) (string, error) {
	var cm map[string]json.RawMessage
	if err := json.Unmarshal(raw, &cm); err != nil || cm == nil {
		return "", fmt.Errorf("%w: context_management", ErrUnsupportedParam)
	}
	for k := range cm {
		if k != "edits" {
			return "", fmt.Errorf("%w: context_management.%s", ErrUnsupportedParam, k)
		}
	}
	editsRaw, ok := cm["edits"]
	if !ok || bytes.Equal(bytes.TrimSpace(editsRaw), []byte("null")) {
		return "", nil
	}
	var edits []map[string]json.RawMessage
	if err := json.Unmarshal(editsRaw, &edits); err != nil {
		return "", fmt.Errorf("%w: context_management.edits", ErrUnsupportedParam)
	}
	if len(edits) == 0 {
		return "", nil
	}
	if policyKnown && !policy.ContextManagement {
		return "", fmt.Errorf("%w: context_management not supported by model", ErrUnsupportedParam)
	}
	keep := ""
	for _, e := range edits {
		var typ string
		if tv, ok := e["type"]; !ok || json.Unmarshal(tv, &typ) != nil || typ != "clear_thinking_20251015" {
			return "", fmt.Errorf("%w: context_management.edits.type", ErrUnsupportedParam)
		}
		for k := range e {
			if k != "type" && k != "keep" {
				return "", fmt.Errorf("%w: context_management.edits.%s", ErrUnsupportedParam, k)
			}
		}
		var ks string
		if kv, ok := e["keep"]; !ok || json.Unmarshal(kv, &ks) != nil || ks != "all" {
			return "", fmt.Errorf("%w: context_management.edits.keep", ErrUnsupportedParam)
		}
		keep = ks
	}
	return keep, nil
}

// parseExtraBody validates the caller parameters that are merged into the
// native CLI outbound body through CLAUDE_CODE_EXTRA_BODY. Out-of-range or
// wrong-typed values return ErrUnsupportedParam so the gateway falls back to
// the HTTP upstream, which then reports the proper API error (the kernel never
// silently rewrites or drops a caller parameter).
func parseExtraBody(fields map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	present := func(v json.RawMessage) bool {
		t := bytes.TrimSpace(v)
		return len(t) > 0 && !bytes.Equal(t, []byte("null"))
	}
	if v, ok := fields["temperature"]; ok && present(v) {
		var f float64
		if err := json.Unmarshal(v, &f); err != nil || f < 0 || f > 1 {
			return nil, fmt.Errorf("%w: temperature", ErrUnsupportedParam)
		}
		out["temperature"] = bytes.TrimSpace(v)
	}
	if v, ok := fields["top_p"]; ok && present(v) {
		var f float64
		if err := json.Unmarshal(v, &f); err != nil || f < 0 || f > 1 {
			return nil, fmt.Errorf("%w: top_p", ErrUnsupportedParam)
		}
		out["top_p"] = bytes.TrimSpace(v)
	}
	if v, ok := fields["top_k"]; ok && present(v) {
		var n int
		if err := json.Unmarshal(v, &n); err != nil || n < 0 {
			return nil, fmt.Errorf("%w: top_k", ErrUnsupportedParam)
		}
		out["top_k"] = bytes.TrimSpace(v)
	}
	if v, ok := fields["stop_sequences"]; ok && present(v) {
		var ss []string
		if err := json.Unmarshal(v, &ss); err != nil {
			return nil, fmt.Errorf("%w: stop_sequences", ErrUnsupportedParam)
		}
		for _, one := range ss {
			if one == "" {
				return nil, fmt.Errorf("%w: stop_sequences", ErrUnsupportedParam)
			}
		}
		out["stop_sequences"] = bytes.TrimSpace(v)
	}
	if v, ok := fields["tool_choice"]; ok && present(v) {
		var tc map[string]json.RawMessage
		if err := json.Unmarshal(v, &tc); err != nil {
			return nil, fmt.Errorf("%w: tool_choice", ErrUnsupportedParam)
		}
		var typ string
		if err := json.Unmarshal(tc["type"], &typ); err != nil {
			return nil, fmt.Errorf("%w: tool_choice", ErrUnsupportedParam)
		}
		switch typ {
		case "auto", "any", "none":
		case "tool":
			var name string
			if err := json.Unmarshal(tc["name"], &name); err != nil || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("%w: tool_choice", ErrUnsupportedParam)
			}
		default:
			return nil, fmt.Errorf("%w: tool_choice", ErrUnsupportedParam)
		}
		out["tool_choice"] = bytes.TrimSpace(v)
	}
	if v, ok := fields["service_tier"]; ok && present(v) {
		var st string
		if err := json.Unmarshal(v, &st); err != nil || (st != "auto" && st != "standard_only") {
			return nil, fmt.Errorf("%w: service_tier", ErrUnsupportedParam)
		}
		out["service_tier"] = bytes.TrimSpace(v)
	}
	return out, nil
}

// mergeExtraBodyEnv merges the validated caller ExtraBody into any
// operator-configured CLAUDE_CODE_EXTRA_BODY JSON object (caller keys win) and
// returns the env value for the native CLI. A malformed base value is ignored
// so a misconfigured operator env cannot break caller turns.
func mergeExtraBodyEnv(base string, extra map[string]json.RawMessage) (string, error) {
	merged := map[string]json.RawMessage{}
	if trimmed := strings.TrimSpace(base); trimmed != "" {
		var parsed map[string]json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && parsed != nil {
			for k, v := range parsed {
				merged[k] = v
			}
		}
	}
	for k, v := range extra {
		merged[k] = v
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("cragkernel: encode CLAUDE_CODE_EXTRA_BODY: %w", err)
	}
	return string(raw), nil
}

func validEffort(e string) bool {
	switch e {
	case "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
}

// CheckParams keeps the historical (maxTokens, error) signature.
func CheckParams(body []byte) (maxTokens int, err error) {
	opts, oerr := ParseRequestOptions(body)
	if oerr != nil {
		return 0, oerr
	}
	return opts.MaxTokens, nil
}

// ExtractEchoedToolUses returns the assistant tool_use blocks echoed in the
// caller's messages history, hashed exactly like the ledger's PendingTool, so
// the ledger can verify that an answered tool_use was not altered in history.
func ExtractEchoedToolUses(body []byte) []PendingTool {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	var out []PendingTool
	for _, m := range req.Messages {
		if m.Role != "assistant" || len(m.Content) == 0 || bytes.TrimSpace(m.Content)[0] != '[' {
			continue
		}
		var blocks []struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_use" && b.ID != "" {
				out = append(out, PendingTool{ToolUseID: b.ID, Name: b.Name, ArgumentsHash: HashArguments(b.Input)})
			}
		}
	}
	return out
}

// TurnRequest is one caller turn handed to Kernel.Submit.
type TurnRequest struct {
	Settings *slotkernel.SlotKernelSettings
	// AccountID is the upstream account that serves this turn: it selects the
	// native credentials, egress binding and per-account concurrency. It is
	// NOT the ledger isolation key.
	AccountID int64
	// Tenant is the continuation-ledger / transcript-snapshot isolation key
	// ("key:<APIKeyID>" for authenticated gateway callers, "acct:<AccountID>"
	// when absent). Handoffs and snapshots survive the next turn being served
	// by a different account of the same tenant (sticky session miss, failover,
	// load rebalance) because only the tenant is compared.
	Tenant     string
	Model      string
	SessionKey string
	ExtraEnv   map[string]string
	ProxyURL   string
	PromptSpec *PromptSpec
	Preset     PersonaPreset
	Turn       *slotkernel.SlotTurn
	MaxTokens  int
	// Effort is output_config.effort from the caller request ("" or one of
	// low|medium|high|xhigh|max) and maps to the native --effort flag.
	Effort string
	// EchoedTools is the assistant tool_use blocks from the caller's messages
	// history; the ledger verifies answered tool_use ids against it.
	EchoedTools []PendingTool
	// ExtraBody is validated caller sampling/tool-control parameters from
	// RequestOptions.ExtraBody, merged into the native CLI outbound body via
	// CLAUDE_CODE_EXTRA_BODY.
	ExtraBody map[string]json.RawMessage
}

// TurnResult is the outcome of one native turn.
type TurnResult struct {
	State           *slotkernel.BridgeState
	Handoff         bool
	HandoffID       string
	ToolUseIDs      []string
	NativeSessionID string
	Phase           TurnPhase
}

type sessionSnapshot struct {
	NativeSessionID string
	Rows            [][]byte
	UpdatedAt       time.Time
	// AccountID is the upstream account that produced this snapshot (G8: the
	// transcript carries account-signed thinking blocks; a continuation served
	// by a different account must not replay them).
	AccountID int64 `json:"account_id,omitempty"`
}

const maxSessionSnapshots = 256

// Kernel is the per-turn native Claude Code kernel.
type Kernel struct {
	svc      *slotkernel.SlotKernelService
	ledger   *Ledger
	baseDir  string
	mu       sync.Mutex
	sessions map[string]*sessionSnapshot
	// locks serialises turns of the same client session so the transcript
	// snapshot chain can never fork (two fresh processes resuming the same
	// native session at once). Different sessions run concurrently.
	locks map[string]*sync.Mutex
	// capacity enforces settings.Capacity.MaxSlots / MaxSlotsPerAccount as
	// concurrent native-turn limits (each turn is one native process).
	capMu           sync.Mutex
	active          int
	activeByAccount map[int64]int
	// capMaxSlots/capMaxPerAccount remember the limits applied by the most
	// recent acquireTurn so the console can show utilisation; turnStats are
	// per-account cumulative turn counters (process lifetime).
	capMaxSlots      int
	capMaxPerAccount int
	turnStats        map[int64]*accountTurnStats
	// sessionsPath is the JSON snapshot store ("" = memory only).
	sessionsPath string
	// identities pins one CC device identity (userID/machineID) per upstream
	// account so per-turn fresh HOME dirs don't rotate device_id upstream.
	identityMu sync.Mutex
	identities map[int64]*claudeIdentity
	// flight tracks in-flight turns per account (G14 fast abort / C2 proxy
	// change). closed rejects new turns after Close.
	flightMu  sync.Mutex
	flight    map[int64]map[uint64]context.CancelCauseFunc
	flightSeq uint64
	closed    bool
	turnWG    sync.WaitGroup
}

// NewKernel creates a kernel on top of the slot-kernel service (for egress,
// telemetry gate and base directory). ttl is the continuation TTL.
func NewKernel(svc *slotkernel.SlotKernelService, ttl time.Duration) *Kernel {
	base := ""
	if svc != nil {
		base = svc.SlotDir("crag")
	}
	if base == "" {
		base = filepath.Join(os.TempDir(), "cragkernel")
	}
	if abs, err := filepath.Abs(base); err == nil {
		base = abs
	}
	k := &Kernel{svc: svc, ledger: NewLedger(ttl), baseDir: base, sessions: map[string]*sessionSnapshot{}, locks: map[string]*sync.Mutex{}, activeByAccount: map[int64]int{}}
	// Durable state: the continuation ledger (anti-replay tombstones + pending
	// handoffs) and the transcript snapshots survive a gateway restart. Load
	// failures are non-fatal: the kernel still works in memory-only mode.
	_ = k.ledger.SetPersistence(filepath.Join(base, "ledger.json"))
	k.sessionsPath = filepath.Join(base, "sessions.json")
	if err := k.loadSessions(); err != nil {
		k.sessionsPath = ""
	}
	return k
}

// sessionsFile is the on-disk shape of the transcript snapshot store.
type sessionsFile struct {
	Sessions map[string]*sessionSnapshot `json:"sessions"`
}

// loadSessions restores snapshots written by a previous process. Corrupt or
// missing files leave the store empty without failing kernel construction.
func (k *Kernel) loadSessions() error {
	if k.sessionsPath == "" {
		return nil
	}
	raw, err := os.ReadFile(k.sessionsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var f sessionsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	for key, snap := range migrateSnapshotKeys(f.Sessions) {
		if snap == nil || snap.NativeSessionID == "" || len(snap.Rows) == 0 {
			continue
		}
		k.sessions[key] = snap
	}
	return nil
}

// saveSessionsLocked persists the snapshot store atomically. Caller holds k.mu.
func (k *Kernel) saveSessionsLocked() {
	if k.sessionsPath == "" {
		return
	}
	raw, err := json.Marshal(sessionsFile{Sessions: k.sessions})
	if err != nil {
		return
	}
	_ = atomicWriteFile(k.sessionsPath, raw, 0o600)
}

// acquireTurn reserves one native-turn slot; a full kernel returns
// slotkernel.ErrNoCapacity so the gateway answers 503 slot_busy.
func (k *Kernel) acquireTurn(settings *slotkernel.SlotKernelSettings, accountID int64) (func(), error) {
	maxSlots, perAccount := 8, 1
	if settings != nil {
		if settings.Capacity.MaxSlots > 0 {
			maxSlots = settings.Capacity.MaxSlots
		}
		if settings.Capacity.MaxSlotsPerAccount > 0 {
			perAccount = settings.Capacity.MaxSlotsPerAccount
		}
	}
	k.capMu.Lock()
	if k.active >= maxSlots || k.activeByAccount[accountID] >= perAccount {
		k.capMu.Unlock()
		return nil, slotkernel.ErrNoCapacity
	}
	k.active++
	k.activeByAccount[accountID]++
	k.turnStartedLocked(accountID, maxSlots, perAccount)
	k.capMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			k.capMu.Lock()
			k.active--
			k.activeByAccount[accountID]--
			if k.activeByAccount[accountID] <= 0 {
				delete(k.activeByAccount, accountID)
			}
			k.capMu.Unlock()
		})
	}, nil
}

// tenantOf resolves the ledger isolation key of a turn: an explicit Tenant
// wins, otherwise the turn is scoped to its serving account.
func tenantOf(req *TurnRequest) string {
	if req.Tenant != "" {
		return req.Tenant
	}
	return AccountTenant(req.AccountID)
}

// lockSession takes the per-client-session mutex (no-op when the caller gave
// no session identity: such turns are independent by construction).
func (k *Kernel) lockSession(tenant, key string) func() {
	if key == "" {
		return func() {}
	}
	sk := k.sessionKey(tenant, key)
	k.mu.Lock()
	l := k.locks[sk]
	if l == nil {
		l = &sync.Mutex{}
		k.locks[sk] = l
	}
	k.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Ledger exposes the continuation ledger (tests, introspection).
func (k *Kernel) Ledger() *Ledger { return k.ledger }

func (k *Kernel) sessionKey(tenant, key string) string {
	return tenant + "|" + key
}

func (k *Kernel) getSnapshot(tenant, key string) *sessionSnapshot {
	if key == "" {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s := k.sessions[k.sessionKey(tenant, key)]
	if s == nil {
		return nil
	}
	cp := &sessionSnapshot{NativeSessionID: s.NativeSessionID, Rows: cloneRows(s.Rows), UpdatedAt: s.UpdatedAt, AccountID: s.AccountID}
	return cp
}

func (k *Kernel) putSnapshot(tenant, key string, s *sessionSnapshot) {
	if key == "" || s == nil || len(s.Rows) == 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	sk := k.sessionKey(tenant, key)
	if _, exists := k.sessions[sk]; !exists {
		// Only evict when inserting a new session: updating an existing one must
		// never push out a different live session.
		for len(k.sessions) >= maxSessionSnapshots {
			var oldestKey string
			var oldest time.Time
			for kk, v := range k.sessions {
				if oldestKey == "" || v.UpdatedAt.Before(oldest) {
					oldestKey, oldest = kk, v.UpdatedAt
				}
			}
			if oldestKey == "" {
				break
			}
			delete(k.sessions, oldestKey)
		}
	}
	k.sessions[sk] = s
	k.saveSessionsLocked()
}

// DeleteSession drops a stored snapshot (logout / explicit invalidation).
func (k *Kernel) DeleteSession(tenant, key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.sessions, k.sessionKey(tenant, key))
	k.saveSessionsLocked()
}

// Submit runs one caller turn in a fresh native claude process. emit receives
// every non-control stream event of the process, in order.
func (k *Kernel) Submit(ctx context.Context, req *TurnRequest, emit func(slotkernel.StreamEvent) error) (*TurnResult, error) {
	if req == nil || req.Turn == nil || req.Settings == nil {
		return nil, errors.New("cragkernel: invalid turn request")
	}
	if emit == nil {
		emit = func(slotkernel.StreamEvent) error { return nil }
	}
	// §5: the CLI version roll-out pin (slot_kernel_pin, set through
	// POST /slot-kernel/versions/pin) is resolved on the request path here.
	// When the account's bucket hits the pin and the pinned version differs
	// from the current one, the turn runs with the pinned version; runTurn
	// fails closed if that version is not the one the installed CLI profile
	// provides, so the pin is never silently ignored.
	if req.Settings.Version != "" && k.svc != nil {
		if pinned := k.svc.PinnedVersionForAccount(ctx, req.AccountID, req.Settings.Version); pinned != req.Settings.Version {
			clone := *req.Settings
			clone.Version = pinned
			reqCopy := *req
			reqCopy.Settings = &clone
			req = &reqCopy
		}
	}
	turn := req.Turn
	// G16: observe the first event handed to the caller as the first-byte time.
	var firstByteMu sync.Mutex
	var firstByteAt time.Time
	origEmit := emit
	emit = func(ev slotkernel.StreamEvent) error {
		firstByteMu.Lock()
		if firstByteAt.IsZero() {
			firstByteAt = time.Now()
		}
		firstByteMu.Unlock()
		return origEmit(ev)
	}
	firstByte := func() time.Time {
		firstByteMu.Lock()
		defer firstByteMu.Unlock()
		return firstByteAt
	}
	// Housekeeping: consumed tombstones are kept for a day past consumption so
	// a stolen or replayed tool_result still answers 409 after a normal GC.
	_ = k.ledger.Prune(24 * time.Hour)
	tenant := tenantOf(req)
	unlock := k.lockSession(tenant, req.SessionKey)
	defer unlock()
	turnDir := filepath.Join(k.baseDir, fmt.Sprintf("acct-%d", req.AccountID), "turn-"+uuid.NewString())

	// In-flight registry: an upstream error seen by the telemetry gate (G14)
	// or a proxy change (C2) cancels this turn's context through the cause.
	if k.Closed() {
		return nil, errors.New("cragkernel: kernel closed")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	unregister := k.registerFlight(req.AccountID, req.SessionKey, cancel)
	defer unregister()
	k.turnWG.Add(1)
	defer k.turnWG.Done()

	// Continuation turn: tool_result blocks are validated against the ledger
	// BEFORE any native process is started. 409 replay / 410 expired / 502
	// missing-invalid-conflict-incomplete abort here.
	if len(turn.ToolResults) > 0 {
		handoff, herr := k.ledger.Consume(tenant, req.SessionKey, turn.ToolResults, req.EchoedTools...)
		if herr != nil {
			return nil, herr
		}
		releaseCap, cerr := k.acquireTurn(req.Settings, req.AccountID)
		if cerr != nil {
			k.ledger.Rollback(handoff.ID)
			return nil, cerr
		}
		defer releaseCap()
		startedAt := time.Now()
		res, rerr := k.runTurn(ctx, req, emit, turnDir, handoff, nil)
		k.turnFinishedObs(req.AccountID, startedAt, firstByte(), rerr, res)
		if rerr != nil {
			// Native turn failed before producing an answer: release the claim
			// so the caller may retry the same tool_result set.
			k.ledger.Rollback(handoff.ID)
			return nil, rerr
		}
		if res != nil && res.State != nil && res.State.IsError {
			k.ledger.Rollback(handoff.ID)
			return res, nil
		}
		k.ledger.Commit(handoff.ID)
		return res, nil
	}
	releaseCap, cerr := k.acquireTurn(req.Settings, req.AccountID)
	if cerr != nil {
		return nil, cerr
	}
	defer releaseCap()
	// Plain text turn: resume a stored snapshot when the same client session
	// has one, otherwise start cold.
	snap := k.getSnapshot(tenant, req.SessionKey)
	startedAt := time.Now()
	res, rerr := k.runTurn(ctx, req, emit, turnDir, nil, snap)
	k.turnFinishedObs(req.AccountID, startedAt, firstByte(), rerr, res)
	return res, rerr
}

type preparedEnv struct {
	extra      map[string]string
	proxyURL   string
	envAllowed []string
}

func (k *Kernel) prepareEnv(ctx context.Context, req *TurnRequest) (*preparedEnv, error) {
	settings := req.Settings
	extra := map[string]string{}
	if k.svc != nil {
		for kk, vv := range k.svc.ConfiguredExtraEnv() {
			extra[kk] = vv
		}
	}
	for kk, vv := range req.ExtraEnv {
		extra[kk] = vv
	}
	var egress *slotkernel.EgressBinder
	if k.svc != nil {
		egress = k.svc.EgressBinder()
	}
	if egress == nil {
		egress = slotkernel.NewEgressBinder(&slotkernel.EffectiveSlotConfig{SlotKernelSettings: *settings})
	}
	boundProxy, err := egress.BindProxyWithRequire(ctx, req.AccountID, settings.Egress.RequireBoundProxy)
	if err != nil {
		return nil, err
	}
	if boundProxy == "" {
		boundProxy = req.ProxyURL
	}
	if egress.DueForProbe() {
		if herr := egress.CheckHealthForAccount(ctx, req.AccountID, boundProxy); herr != nil && errors.Is(herr, slotkernel.ErrEgressUnhealthy) {
			return nil, herr
		}
	}
	// C4: preflight safety report bound to this account + configuration
	// fingerprint. Gate only when egress.require_safety_report is enabled.
	if _, serr := egress.EnsureSafety(ctx, req.AccountID, settings, boundProxy, fmt.Sprintf("acct-%d", req.AccountID)); serr != nil {
		return nil, serr
	}
	proxyURL := boundProxy
	if settings.Telemetry.EgressBlock && k.svc != nil {
		if k.svc.TelemetryGate() != nil || settings.Enabled {
			k.svc.EnsureTelemetryGate(settings)
		}
		if gate := k.svc.TelemetryGate(); gate != nil && gate.Addr() != "" {
			// Tag the local gate proxy URL with the upstream account id so the
			// gate can attribute outbound /v1/messages wire samples to this
			// account (drift ring / wire snapshot). Node's proxy client turns
			// the URL userinfo into Proxy-Authorization on CONNECT and on plain
			// HTTP requests; the gate strips it before forwarding upstream.
			proxyURL = "http://crag-a" + strconv.FormatInt(req.AccountID, 10) + ":x@" + gate.Addr()
			if ca := gate.CAPath(); ca != "" {
				extra["NODE_EXTRA_CA_CERTS"] = ca
				extra["SSL_CERT_FILE"] = ca
			}
			extra["CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP"] = "1"
		}
	}
	// Root needs IS_SANDBOX=1 for --permission-mode bypassPermissions; the
	// kernel always runs the CLI in bypass mode because tool execution is
	// never done locally (tools are handed to the caller via SDK MCP).
	extra["IS_SANDBOX"] = "1"
	// CC 2.1.353 enables deferred tool loading (ToolSearch/DeferredToolPlaceholder)
	// when the caller supplies many tools over SDK MCP: the first upstream request
	// then advertises only ToolSearch + DeferredToolPlaceholder, so the model can
	// never emit tool_use for the caller's own tools on the first turn (observed
	// with a real CC client's 12 builtin tools). The kernel hands the whole tool
	// batch to the caller instead, so deferred discovery is disabled explicitly.
	extra["ENABLE_TOOL_SEARCH"] = "false"
	if req.MaxTokens > 0 {
		extra["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] = strconv.Itoa(req.MaxTokens)
	}
	// G3/G4: an operator-configured IANA timezone is exported to the native
	// process (overriding BuildSlotEnv's UTC default via the extra env map)
	// only while the harness env contribution is enabled for this preset
	// (persona_env_presets, default: official_full only). With the env off the
	// native CLI keeps its own timezone detection.
	envPreset := req.Preset
	if envPreset == "" {
		envPreset = PresetOfficialFull
	}
	if PersonaEnvEnabled(settings, envPreset) && settings.Crag != nil && strings.TrimSpace(settings.Crag.Timezone) != "" {
		extra["TZ"] = strings.TrimSpace(settings.Crag.Timezone)
	}
	if len(req.ExtraBody) > 0 {
		eb, eberr := mergeExtraBodyEnv(extra["CLAUDE_CODE_EXTRA_BODY"], req.ExtraBody)
		if eberr != nil {
			return nil, eberr
		}
		extra["CLAUDE_CODE_EXTRA_BODY"] = eb
	}
	allowed := append([]string(nil), settings.Process.EnvAllow...)
	seen := map[string]bool{}
	for _, a := range allowed {
		seen[a] = true
	}
	for kk := range extra {
		if !seen[kk] {
			seen[kk] = true
			allowed = append(allowed, kk)
		}
	}
	return &preparedEnv{extra: extra, proxyURL: proxyURL, envAllowed: allowed}, nil
}

// sanitizedProcessArgs drops flags the kernel appends itself so that the
// native CLI always runs with the kernel's own session/model/tools policy.
func sanitizedProcessArgs(args []string) []string {
	valueFlags := map[string]bool{
		"--permission-mode": true, "--resume": true, "--session-id": true, "--model": true,
		"--max-procs": true, "--tools": true, "--effort": true,
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--single-process-subagents" {
			continue
		}
		if valueFlags[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "--permission-mode=") || strings.HasPrefix(a, "--model=") || strings.HasPrefix(a, "--tools=") || strings.HasPrefix(a, "--effort=") {
			continue
		}
		// --tools is passed as a pair; values follow the flag.
		out = append(out, a)
	}
	// Remove a dangling value that followed a --tools pair (e.g. "").
	return out
}

func versionString(settings *slotkernel.SlotKernelSettings) string {
	if v := settings.Process.RequiredVersion; v != "" {
		return v
	}
	if settings.Version != "" {
		return settings.Version
	}
	return "2.1.353"
}

// DefaultCragWorkingDir is the stable neutral working directory the native CLI
// runs in unless crag.working_dir is configured. It carries no host, account or
// gateway-internal information.
const DefaultCragWorkingDir = "/home/user/work"

// resolveCragWorkingDir returns the working directory for the native CLI and
// makes sure it exists. When the configured/default path cannot be created
// (e.g. an unprivileged host where /home is not writable) it falls back to the
// per-turn home so the kernel never fails on a cosmetic setting.
func resolveCragWorkingDir(settings *slotkernel.SlotKernelSettings, fallback string) string {
	cand := DefaultCragWorkingDir
	if settings != nil && settings.Crag != nil && strings.TrimSpace(settings.Crag.WorkingDir) != "" {
		cand = strings.TrimSpace(settings.Crag.WorkingDir)
	}
	if err := os.MkdirAll(cand, 0o755); err != nil {
		return fallback
	}
	if st, err := os.Stat(cand); err != nil || !st.IsDir() {
		return fallback
	}
	// The CLI resolves its cwd to the physical path; use the same physical path
	// so transcript lookup (projects/<encodeCwd(cwd)>) matches on symlinked hosts.
	if resolved, err := filepath.EvalSymlinks(cand); err == nil {
		return resolved
	}
	return cand
}

// legacyTurnDirRe matches gateway-internal per-turn home paths that older
// snapshots recorded in transcripts: .../acct-<N>/turn-<uuid>/home
var legacyTurnDirRe = regexp.MustCompile(`/(?:[A-Za-z0-9._-]+/)*acct-[0-9]+/turn-[0-9a-fA-F-]{8,}/home`)

// legacyGuidancePrefix is the old BehaviorGuidance opener that disclosed the
// gateway. It is scrubbed from legacy snapshot rows on resume.
const legacyGuidancePrefix = "You are running behind a gateway that executes every caller turn in an independent native process. "

// scrubLegacySeed rewrites gateway-internal per-turn paths and the old gateway
// disclosure in transcript rows carried over from earlier turns/snapshots, so
// resumed turns never re-send them upstream.
func scrubLegacySeed(rows [][]byte, cwdDir string) [][]byte {
	if len(rows) == 0 {
		return rows
	}
	out := make([][]byte, len(rows))
	for i, r := range rows {
		s := legacyTurnDirRe.ReplaceAll(r, []byte(cwdDir))
		s = bytes.ReplaceAll(s, []byte(legacyGuidancePrefix), []byte{})
		out[i] = s
	}
	return out
}

func cloneRows(rows [][]byte) [][]byte {
	out := make([][]byte, len(rows))
	for i, r := range rows {
		out[i] = append([]byte(nil), r...)
	}
	return out
}

func (k *Kernel) runTurn(ctx context.Context, req *TurnRequest, emit func(slotkernel.StreamEvent) error, turnDir string, handoff *Handoff, snap *sessionSnapshot) (*TurnResult, error) {
	// §5 version pin: a pinned version that the installed CLI profile does not
	// provide is an explicit error for the pinned bucket, never a silent
	// fallback to the current version.
	if req.Settings != nil && req.Settings.Version != "" && req.Settings.Process.RequiredVersion != "" &&
		req.Settings.Version != req.Settings.Process.RequiredVersion {
		return nil, fmt.Errorf("cragkernel: pinned CLI version %s is not installed (process.required_version=%s)", req.Settings.Version, req.Settings.Process.RequiredVersion)
	}
	settings := req.Settings
	fsm := &handoffFSM{}
	_ = fsm.set(PhaseRunning)
	fail := func(err error) (*TurnResult, error) {
		_ = fsm.set(PhaseFailed)
		return nil, err
	}
	pv, err := k.prepareEnv(ctx, req)
	if err != nil {
		return fail(err)
	}
	cfg := &slotkernel.EffectiveSlotConfig{SlotKernelSettings: *settings, AccountID: req.AccountID, Source: "crag"}
	cfg.Process.Args = sanitizedProcessArgs(cfg.Process.Args)
	if req.Effort != "" && validEffort(req.Effort) {
		cfg.Process.Args = append(cfg.Process.Args, "--effort", req.Effort)
	}
	cfg.Process.EnvAllow = pv.envAllowed
	// Native tool mode (mirrors vm2api prompt_spec.native_tools_mode):
	//   caller (default): CLI builtin tools off, caller tools bridged as SDK MCP
	//                     client tools -> native_handoff to the caller.
	//   preserve_native:  CLI builtin tools active, caller tools NOT bridged; the
	//                     inner native CC executes its builtins and returns text.
	//   merge_native:     builtin tools active AND caller tools bridged; only the
	//                     bridged (caller) tool_use blocks are handed off.
	spec := req.PromptSpec
	if spec == nil {
		spec = PromptSpecForPreset(req.Preset)
	}
	bridgedTools := req.Turn.Tools
	switch spec.NativeToolsMode {
	case "preserve_native":
		cfg.Process.Tools = "default"
		bridgedTools = nil
	case "merge_native":
		cfg.Process.Tools = "default"
	default:
		cfg.Process.Tools = "none"
	}

	nativeID := uuid.NewString()
	resumeID := ""
	var seedRows [][]byte
	switch {
	case handoff != nil:
		nativeID = handoff.NativeSessionID
		resumeID = nativeID
		seedRows = cloneRows(handoff.Seed)
		// G8: a continuation served by a different upstream account must not
		// replay the previous account's signed thinking blocks.
		if handoff.OriginAccountID != 0 && handoff.OriginAccountID != req.AccountID {
			seedRows = stripForeignThinkingSeed(seedRows)
		}
	case snap != nil:
		nativeID = snap.NativeSessionID
		resumeID = nativeID
		seedRows = cloneRows(snap.Rows)
		if snap.AccountID != 0 && snap.AccountID != req.AccountID {
			// G8: the snapshot was produced under another upstream account. Its
			// thinking blocks are signed by that account and must not be
			// replayed. Rebuild from the caller's history when available,
			// otherwise drop the foreign thinking blocks in place.
			if len(req.Turn.History) > 0 {
				nativeID = uuid.NewString()
				seedRows = nil
				snap = nil
			} else {
				seedRows = stripForeignThinkingSeed(seedRows)
			}
		}
	}
	// G1: cold-start history import. With no stored snapshot/handoff the
	// caller's own messages[] become the seeded transcript (measured to be
	// accepted by CC 2.1.353 via --resume). With a stored snapshot the caller
	// history stays the source of truth: if it no longer matches the snapshot
	// (edited/compacted prefix) the snapshot is discarded and rebuilt.
	seedFromHistory := false
	if handoff == nil && len(req.Turn.History) > 0 {
		if snap == nil {
			seedFromHistory = true
		} else if !snapshotMatchesHistory(seedRows, req.Turn) {
			nativeID = uuid.NewString()
			seedRows = nil
			seedFromHistory = true
		}
	}
	if merr := os.MkdirAll(filepath.Join(turnDir, "home"), 0o700); merr != nil {
		return fail(merr)
	}
	// Resolve symlinks (e.g. /var → /private/var on macOS): the CLI computes its
	// transcript project dir from its physical cwd, so the kernel must use the
	// same physical path when seeding/reading the transcript.
	if resolved, rerr := filepath.EvalSymlinks(turnDir); rerr == nil {
		turnDir = resolved
	}
	// Pin the per-account device identity into this turn's fresh
	// $CLAUDE_CONFIG_DIR/.claude.json before the CLI starts (anti-ban: CC would
	// otherwise randomise userID/machineID every turn and send a new
	// metadata.user_id.device_id upstream each turn).
	if ident, ierr := k.loadOrCreateIdentity(req.AccountID, versionString(settings)); ierr != nil {
		return fail(ierr)
	} else if serr := threadIdentityIntoClaudeConfig(turnDir, ident); serr != nil {
		return fail(serr)
	}
	homeDir := filepath.Join(turnDir, "home")
	// Anti-ban: the CLI must not see (or echo upstream) the gateway-internal
	// per-turn directory. Run it in a stable neutral working directory; HOME and
	// CLAUDE_CONFIG_DIR stay inside the isolated turn dir, so CC can still only
	// find this turn's transcript and seeded .claude.json there.
	cwdDir := resolveCragWorkingDir(settings, homeDir)
	seedRows = scrubLegacySeed(seedRows, cwdDir)
	envCtx := EnvContext{Cwd: cwdDir, Now: time.Now()}
	// G4: the harness env contribution obeys persona_env_presets for this
	// preset; when off the kernel neither renders a reminder nor forwards the
	// configured timezone/locale (the CLI's own environment detection stands).
	if settings.Crag != nil && PersonaEnvEnabled(settings, spec.Mode) {
		envCtx.Timezone = strings.TrimSpace(settings.Crag.Timezone)
		envCtx.Locale = strings.TrimSpace(settings.Crag.Locale)
	}
	envReminder := spec.EnvReminder(envCtx)
	blocks := spec.Synthesize(req.Turn.SystemBlocks, envCtx)
	if seedFromHistory {
		seedRows = buildCallerHistorySeedRows(req.Turn.History, nativeID, cwdDir, versionString(settings), req.Model, blocks, bridgedTools)
		resumeID = nativeID
	}
	if resumeID != "" {
		seedRows = rewritePromptSnapshots(seedRows, blocks, bridgedTools)
		if handoff != nil {
			rows, rerr := buildToolResultRows(seedRows, req.Turn.ToolResults, nativeID, cwdDir, versionString(settings))
			if rerr != nil {
				return fail(rerr)
			}
			seedRows = append(seedRows, rows...)
		}
		if werr := writeTranscript(turnDir, nativeID, cwdDir, seedRows); werr != nil {
			return fail(werr)
		}
	}
	release := func() {
		_ = os.RemoveAll(turnDir)
	}
	proc, err := slotkernel.StartCcProcess(ctx, cfg, turnDir, pv.proxyURL, slotkernel.ProcessOptions{
		SessionID:       nativeID,
		ResumeSessionID: resumeID,
		Model:           req.Model,
		ExtraEnv:        pv.extra,
		Cwd:             cwdDir,
		MaxStderrBytes:  64 << 10,
	})
	if err != nil {
		release()
		return fail(err)
	}
	stopProc := func() {
		_ = proc.Stop(2 * time.Second)
	}

	mcp := &slotkernel.SlotMCP{}
	mcp.MarkInitialized(req.Turn.Hash, bridgedTools)
	initTurn := *req.Turn
	initTurn.SystemBlocks = blocks
	if bridgedTools == nil {
		initTurn.Tools = nil
	}
	var frames [][]byte
	if f, ferr := slotkernel.BuildInitializeFrame(slotkernel.NewControlRequestID("crag-init"), &initTurn, bridgedTools); ferr != nil {
		stopProc()
		release()
		return fail(ferr)
	} else {
		frames = append(frames, f)
	}
	if req.Turn.ThinkingMax != nil {
		if f, ferr := slotkernel.BuildSetThinkingFrame(slotkernel.NewControlRequestID("crag-think"), &initTurn); ferr != nil {
			stopProc()
			release()
			return fail(ferr)
		} else if f != nil {
			frames = append(frames, f)
		}
	}
	trigger := ""
	if resumeID != "" {
		trigger = "continue"
		if req.Turn.HasText && strings.TrimSpace(req.Turn.Text) != "" {
			trigger = req.Turn.Text
		}
	} else {
		trigger = req.Turn.Text
	}
	if envReminder != "" {
		trigger = envReminder + "\n\n" + trigger
	}
	userFrame, uerr := slotkernel.BuildUserFrame(nativeID, trigger, nil)
	if uerr != nil {
		stopProc()
		release()
		return fail(uerr)
	}
	frames = append(frames, userFrame)
	for _, f := range frames {
		if serr := proc.Send(json.RawMessage(f)); serr != nil {
			stopProc()
			release()
			return fail(fmt.Errorf("cragkernel: send frame: %w", serr))
		}
	}

	// G13: the turn deadline is its own knob (Capacity.TurnTimeoutSeconds,
	// legacy fallback Capacity.QueueTimeoutSeconds, floor 15s); the legacy
	// crag.turn_timeout_seconds wins when explicitly set.
	timeout := settings.Capacity.EffectiveTurnTimeout()
	if settings.Crag != nil && settings.Crag.TurnTimeoutSeconds > 0 {
		timeout = time.Duration(settings.Crag.TurnTimeoutSeconds) * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	kstate := &slotkernel.BridgeState{}
	// merge_native / preserve_native: only bridged (caller) tool_use blocks may
	// surface to the caller; builtin tool_use blocks and their deltas are
	// filtered out of the event stream (the CLI executes them in-process).
	// preserve_native bridges nothing, so the allowed set is empty and every
	// builtin tool_use block is dropped.
	var streamFilter *slotkernel.NativeToolStreamFilter
	if spec.NativeToolsMode == "merge_native" || spec.NativeToolsMode == "preserve_native" {
		names := make([]string, 0, len(bridgedTools))
		for _, t := range bridgedTools {
			names = append(names, t.Name)
		}
		streamFilter = slotkernel.NewNativeToolStreamFilter(names)
	}
	events := proc.Events()
	done := proc.Done()
	var pendingCalls []*slotkernel.PendingCall
	gotResult := false
	handoffDetected := false
	var procErr error
	for {
		if !gotResult && !handoffDetected && events == nil && done == nil {
			break
		}
		if gotResult {
			break
		}
		if handoffDetected {
			break
		}
		select {
		case <-ctx.Done():
			stopProc()
			release()
			_ = fsm.set(PhaseFailed)
			return nil, turnContextError(ctx)
		case <-timer.C:
			stopProc()
			release()
			_ = fsm.set(PhaseFailed)
			return nil, ErrTurnTimeout
		case perr, ok := <-done:
			if !ok {
				done = nil
				continue
			}
			procErr = perr
			done = nil
			// assume events will drain then close
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if ev.Type == "control_request" {
				creq, parsed := slotkernel.ParseControlRequest(ev.Raw)
				if !parsed {
					continue
				}
				outFrames, pending, herr := slotkernel.HandleControlRequest(creq, mcp)
				if herr != nil {
					stopProc()
					release()
					return fail(herr)
				}
				if pending != nil {
					pendingCalls = append(pendingCalls, pending)
				}
				for _, f := range outFrames {
					if serr := proc.Send(json.RawMessage(f)); serr != nil {
						stopProc()
						release()
						return fail(fmt.Errorf("cragkernel: send control reply: %w", serr))
					}
				}
				if handoffReady(kstate, pendingCalls) {
					handoffDetected = true
				}
				continue
			}
			kstate.AggregateCollect(ev)
			observeStreamEvent(kstate, ev)
			outEv := ev
			if streamFilter != nil {
				filtered, keep, _ := streamFilter.Filter(ev)
				if !keep {
					goto afterEmit
				}
				outEv = filtered
			}
			if eerr := emit(outEv); eerr != nil {
				stopProc()
				release()
				return fail(eerr)
			}
		afterEmit:
			if ev.Type == "result" {
				gotResult = true
			}
			if handoffReady(kstate, pendingCalls) {
				handoffDetected = true
			}
		}
	}
	if procErr != nil && !gotResult && !handoffDetected {
		stopProc()
		release()
		return fail(fmt.Errorf("cragkernel: native process exited: %w", procErr))
	}
	if handoffDetected {
		// Capture the transcript rows up to and including the assistant
		// tool_use row(s) BEFORE the process is stopped (killing would append
		// synthetic "interrupted" rows).
		// The handoff tool set is the assistant's tool_use blocks: CC 2.1.353
		// dispatches client-side MCP tools/call requests sequentially (it waits
		// for the first result before issuing the next), so a turn with N
		// tool_use blocks only ever surfaces the first tools/call before we
		// hold it. The tool_use blocks carry the authoritative ids, names and
		// inputs the caller is about to answer.
		uses := kstate.BridgeAggregate.ToolUses
		// merge_native: the inner CC may also emit tool_use blocks for its own
		// builtin tools (executed in-process, never handed off). Only the bridged
		// caller tools become part of the handoff tool set.
		merged := spec.NativeToolsMode == "merge_native"
		if merged {
			allowed := make(map[string]bool, len(bridgedTools))
			for _, t := range bridgedTools {
				allowed[t.Name] = true
			}
			pendingIDs := make(map[string]bool, len(pendingCalls))
			for _, p := range pendingCalls {
				pendingIDs[p.ToolUseID] = true
			}
			filtered := make([]slotkernel.BridgeToolUse, 0, len(uses))
			for _, u := range uses {
				if allowed[u.Name] || pendingIDs[u.ID] {
					filtered = append(filtered, u)
				}
			}
			uses = filtered
		}
		if len(uses) == 0 {
			stopProc()
			release()
			return fail(errors.New("cragkernel: handoff detected without tool_use blocks"))
		}
		tpath := transcriptPath(turnDir, nativeID, cwdDir)
		ids := make([]string, 0, len(uses))
		seen := make(map[string]bool, len(uses))
		for _, u := range uses {
			if u.ID == "" || seen[u.ID] {
				continue
			}
			seen[u.ID] = true
			ids = append(ids, u.ID)
		}
		seed, werr := waitForToolUseRowsMerged(tpath, ids, merged, 3*time.Second)
		stopProc()
		release()
		if werr != nil {
			return fail(werr)
		}
		h := &Handoff{
			Tenant:          tenantOf(req),
			SessionKey:      req.SessionKey,
			NativeSessionID: nativeID,
			Model:           req.Model,
			Seed:            seed,
			OriginAccountID: req.AccountID,
		}
		for _, u := range uses {
			if !seen[u.ID] {
				continue
			}
			seen[u.ID] = false
			h.Tools = append(h.Tools, PendingTool{ToolUseID: u.ID, Name: u.Name, ArgumentsHash: HashArguments(u.Input)})
		}
		if rerr := k.ledger.Register(h); rerr != nil {
			return fail(rerr)
		}
		_ = fsm.set(PhaseAwaitCaller)
		outState := kstate
		if streamFilter != nil {
			names := make([]string, 0, len(bridgedTools))
			for _, t := range bridgedTools {
				names = append(names, t.Name)
			}
			outState = slotkernel.FilterBridgeStateForTools(kstate, names)
		}
		return &TurnResult{State: outState, Handoff: true, HandoffID: h.ID, ToolUseIDs: ids, NativeSessionID: nativeID, Phase: fsm.get()}, nil
	}
	if !gotResult {
		stopProc()
		release()
		return fail(errors.New("cragkernel: native process ended without a result"))
	}
	// Persist the completed transcript for the next text turn of this session.
	if req.SessionKey != "" && !kstate.IsError {
		tpath := transcriptPath(turnDir, nativeID, cwdDir)
		if rows, rerr := readTranscriptRows(tpath); rerr == nil && len(rows) > 0 {
			trimmed := trimTranscriptRows(rows)
			k.putSnapshot(tenantOf(req), req.SessionKey, &sessionSnapshot{NativeSessionID: nativeID, Rows: trimmed, UpdatedAt: time.Now(), AccountID: req.AccountID})
		}
	}
	stopProc()
	release()
	_ = fsm.set(PhaseCompleted)
	outState := kstate
	if streamFilter != nil {
		names := make([]string, 0, len(bridgedTools))
		for _, t := range bridgedTools {
			names = append(names, t.Name)
		}
		outState = slotkernel.FilterBridgeStateForTools(kstate, names)
	}
	return &TurnResult{State: outState, NativeSessionID: nativeID, Phase: fsm.get()}, nil
}

// ---- transcript helpers ----

func encodeCwd(p string) string {
	var b strings.Builder
	for _, r := range p {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func transcriptPath(turnDir, nativeID, homeDir string) string {
	return filepath.Join(turnDir, "claude-config", "projects", encodeCwd(homeDir), nativeID+".jsonl")
}

func readTranscriptRows(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rows [][]byte
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		rows = append(rows, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

func writeTranscript(turnDir, nativeID, homeDir string, rows [][]byte) error {
	path := transcriptPath(turnDir, nativeID, homeDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, r := range rows {
		buf.Write(r)
		buf.WriteByte('\n')
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

type transcriptToolUse struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

func rowToolUseIDs(row []byte) (rowType string, uuid string, ids []string) {
	var m struct {
		Type    string `json:"type"`
		UUID    string `json:"uuid"`
		Message struct {
			Content []json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(row, &m) != nil {
		return "", "", nil
	}
	if m.Type != "assistant" {
		return m.Type, m.UUID, nil
	}
	for _, c := range m.Message.Content {
		var b transcriptToolUse
		if json.Unmarshal(c, &b) == nil && b.Type == "tool_use" && b.ID != "" {
			ids = append(ids, b.ID)
		}
	}
	return m.Type, m.UUID, ids
}

// waitForToolUseRows polls the transcript until every pending tool_use id
// appears in an assistant row and returns rows up to the last such row.
func waitForToolUseRows(path string, ids []string, timeout time.Duration) ([][]byte, error) {
	if len(ids) == 0 {
		return nil, errors.New("cragkernel: no pending tool calls to hand off")
	}
	deadline := time.Now().Add(timeout)
	for {
		rows, err := readTranscriptRows(path)
		if err == nil {
			want := map[string]bool{}
			for _, id := range ids {
				want[id] = true
			}
			got := map[string]bool{}
			last := -1
			for i, r := range rows {
				typ, _, rowIDs := rowToolUseIDs(r)
				if typ != "assistant" {
					continue
				}
				matched := false
				for _, id := range rowIDs {
					if want[id] {
						got[id] = true
						matched = true
					}
				}
				if matched {
					last = i
				}
			}
			if len(got) == len(want) && last >= 0 {
				return cloneRows(rows[:last+1]), nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("cragkernel: transcript does not contain tool_use rows for %v", ids)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// rowToolResultIDs returns the tool_result tool_use_ids carried by a transcript row.
func rowToolResultIDs(row []byte) []string {
	var m struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type      string `json:"type"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(row, &m) != nil || m.Type != "user" {
		return nil
	}
	var ids []string
	for _, b := range m.Message.Content {
		if b.Type == "tool_result" && b.ToolUseID != "" {
			ids = append(ids, b.ToolUseID)
		}
	}
	return ids
}

// waitForToolUseRowsMerged is waitForToolUseRows for merge_native: besides the
// caller tool_use ids being present in assistant rows, every OTHER tool_use id
// in the transcript (the inner CC's builtin tools, executed in-process) must
// already have its tool_result row. The returned seed is the transcript up to
// the last row that either carries a caller tool_use or a tool_result, so the
// resumed process sees complete builtin pairs plus the caller's pending tool_use.
func waitForToolUseRowsMerged(path string, ids []string, merged bool, timeout time.Duration) ([][]byte, error) {
	if !merged {
		return waitForToolUseRows(path, ids, timeout)
	}
	if len(ids) == 0 {
		return nil, errors.New("cragkernel: no pending tool calls to hand off")
	}
	deadline := time.Now().Add(timeout)
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	for {
		rows, err := readTranscriptRows(path)
		if err == nil {
			got := map[string]bool{}
			resolved := map[string]bool{}
			uses := map[string]bool{}
			cut := -1
			for i, r := range rows {
				typ, _, rowIDs := rowToolUseIDs(r)
				rowHasWant := false
				for _, id := range rowIDs {
					uses[id] = true
					if want[id] {
						got[id] = true
						rowHasWant = true
					}
				}
				for _, id := range rowToolResultIDs(r) {
					resolved[id] = true
					cut = i
				}
				if typ == "assistant" && rowHasWant {
					cut = i
				}
			}
			open := 0
			for id := range uses {
				if !want[id] && !resolved[id] {
					open++
				}
			}
			if len(got) == len(want) && open == 0 && cut >= 0 {
				return cloneRows(rows[:cut+1]), nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("cragkernel: transcript does not contain tool_use rows for %v", ids)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// rewritePromptSnapshots replaces systemPrompt (and refreshes tools) in every
// prompt_snapshot attachment row: on --resume the CLI reads the system prompt
// from the transcript snapshot, not from initialize/system-prompt flags.
func rewritePromptSnapshots(rows [][]byte, blocks []string, tools []slotkernel.MCPTool) [][]byte {
	out := make([][]byte, 0, len(rows))
	for _, r := range rows {
		var m map[string]json.RawMessage
		if json.Unmarshal(r, &m) != nil {
			out = append(out, r)
			continue
		}
		var typ string
		_ = json.Unmarshal(m["type"], &typ)
		if typ != "attachment" {
			out = append(out, r)
			continue
		}
		var att map[string]json.RawMessage
		if json.Unmarshal(m["attachment"], &att) != nil {
			out = append(out, r)
			continue
		}
		var attType string
		_ = json.Unmarshal(att["type"], &attType)
		if attType != "prompt_snapshot" {
			out = append(out, r)
			continue
		}
		sysRaw, _ := json.Marshal(blocks)
		att["systemPrompt"] = sysRaw
		if len(tools) > 0 {
			if tr, terr := json.Marshal(snapshotTools(tools)); terr == nil {
				att["tools"] = tr
			}
		}
		if ar, aerr := json.Marshal(att); aerr == nil {
			m["attachment"] = ar
		}
		if nr, nerr := json.Marshal(m); nerr == nil {
			out = append(out, nr)
			continue
		}
		out = append(out, r)
	}
	return out
}

func snapshotTools(tools []slotkernel.MCPTool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		var schema any
		if len(t.InputSchema) > 0 {
			if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
				schema = map[string]any{"type": "object"}
			}
		} else {
			schema = map[string]any{"type": "object"}
		}
		entry := map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"schema": map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": schema,
			},
			"server": "client",
		}
		// G15: keep the caller's cache_control breakpoint on bridged tools in
		// the history prompt_snapshot (the wire path carries it via MCPTool).
		if len(t.CacheControl) > 0 && !bytes.Equal(bytes.TrimSpace(t.CacheControl), []byte("null")) {
			var cc any
			if json.Unmarshal(t.CacheControl, &cc) == nil {
				entry["cache_control"] = cc
			}
		}
		out = append(out, entry)
	}
	return out
}

// buildToolResultRows appends one user row carrying the caller's tool_result
// blocks, parented to the assistant tool_use row uuid.
func buildToolResultRows(rows [][]byte, results []slotkernel.SlotToolResult, nativeID, homeDir, version string) ([][]byte, error) {
	assistantUUID := ""
	for _, r := range rows {
		typ, id, ids := rowToolUseIDs(r)
		if typ == "assistant" && len(ids) > 0 && id != "" {
			assistantUUID = id
		}
	}
	if assistantUUID == "" {
		return nil, errors.New("cragkernel: handoff seed has no assistant tool_use row")
	}
	type trBlock struct {
		Type      string `json:"type"`
		ToolUseID string `json:"tool_use_id"`
		Content   string `json:"content"`
		IsError   bool   `json:"is_error"`
	}
	blocks := make([]trBlock, 0, len(results))
	for _, r := range results {
		blocks = append(blocks, trBlock{Type: "tool_result", ToolUseID: r.ToolUseID, Content: r.Content, IsError: r.IsError})
	}
	row := map[string]any{
		"parentUuid":              assistantUUID,
		"isSidechain":             false,
		"type":                    "user",
		"message":                 map[string]any{"role": "user", "content": blocks},
		"uuid":                    uuid.NewString(),
		"timestamp":               time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"sourceToolAssistantUUID": assistantUUID,
		"userType":                "external",
		"entrypoint":              "sdk-cli",
		"cwd":                     homeDir,
		"sessionId":               nativeID,
		"version":                 version,
		"gitBranch":               "HEAD",
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	return [][]byte{raw}, nil
}

// trimTranscriptRows keeps rows through the last assistant/user message row.
func trimTranscriptRows(rows [][]byte) [][]byte {
	last := -1
	for i, r := range rows {
		var m struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(r, &m) != nil {
			continue
		}
		if m.Type == "assistant" || m.Type == "user" {
			last = i
		}
	}
	if last < 0 {
		return cloneRows(rows)
	}
	return cloneRows(rows[:last+1])
}

// handoffReady reports whether the native process has finished the model turn
// with a complete set of SDK MCP tools/call control requests. The stream's
// message_delta/stop_reason and the assistant row are both observed before the
// tools/call control request arrives.
// observeStreamEvent mirrors the parts of slotkernel.BridgeState that
// AggregateCollect does not track: it only folds assistant/result lines, while
// CC reports message_delta (stop_reason) and message_stop inside stream_event
// envelopes. Without this, a tool_use turn that never emits a result line
// would never satisfy handoffReady and would hang until the turn timeout.
func observeStreamEvent(state *slotkernel.BridgeState, ev slotkernel.StreamEvent) {
	if state == nil || ev.Type != "stream_event" || len(ev.Raw) == 0 {
		return
	}
	var env struct {
		SessionID string          `json:"session_id"`
		Event     json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(ev.Raw, &env); err != nil || len(env.Event) == 0 {
		return
	}
	var probe struct {
		Type    string `json:"type"`
		Message *struct {
			Model string `json:"model"`
			Usage struct {
				InputTokens              *int `json:"input_tokens"`
				OutputTokens             *int `json:"output_tokens"`
				CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
				CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		Delta *struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(env.Event, &probe); err != nil {
		return
	}
	switch probe.Type {
	case "message_start":
		if env.SessionID != "" && state.SessionID == "" {
			state.SessionID = env.SessionID
		}
		if probe.Message != nil {
			if probe.Message.Model != "" && state.Model == "" {
				state.Model = probe.Message.Model
			}
			applyObservedUsage(state, probe.Message.Usage.InputTokens, probe.Message.Usage.OutputTokens,
				probe.Message.Usage.CacheCreationInputTokens, probe.Message.Usage.CacheReadInputTokens)
		}
		state.SawStreamEvent = true
	case "message_delta":
		if probe.Delta != nil && probe.Delta.StopReason != "" {
			state.StopReason = probe.Delta.StopReason
		}
	case "message_stop":
		state.SawMessageStop = true
		state.SawStreamEvent = true
	}
}

func applyObservedUsage(state *slotkernel.BridgeState, input, output, cacheCreate, cacheRead *int) {
	if input != nil && state.InputTokens == 0 {
		state.InputTokens = *input
	}
	if output != nil && state.OutputTokens == 0 {
		state.OutputTokens = *output
	}
	if cacheCreate != nil && state.CacheCreationInputTokens == 0 {
		state.CacheCreationInputTokens = *cacheCreate
	}
	if cacheRead != nil && state.CacheReadInputTokens == 0 {
		state.CacheReadInputTokens = *cacheRead
	}
}

func handoffReady(state *slotkernel.BridgeState, pending []*slotkernel.PendingCall) bool {
	if state == nil || len(pending) == 0 {
		return false
	}
	uses := state.BridgeAggregate.ToolUses
	if len(uses) == 0 {
		return false
	}
	if state.SawMessageStop {
		return true
	}
	return state.StopReason == "tool_use"
}
