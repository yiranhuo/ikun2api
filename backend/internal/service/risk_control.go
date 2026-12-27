package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
)

// SettingKeyRiskControlPolicy stores the risk-control (风险审计) policy JSON.
const SettingKeyRiskControlPolicy = "risk_control_policy"

// RiskKeyException grants a single API key a narrow exception: it only skips
// configurable hard regex + distillation rules. Bans, refusal cache, rate limits
// and duplicate detection still apply.
type RiskKeyException struct {
	SkipDistillation bool   `json:"skip_distillation"`
	SkipHardRegex    bool   `json:"skip_hard_regex"`
	Note             string `json:"note,omitempty"`
}

// RiskControlConfig is the persisted policy for tier1 refusal_guard, tier2 hard
// rules and upstream-400 session classification.
type RiskControlConfig struct {
	Enabled                        bool                        `json:"enabled"`
	ShadowMode                     bool                        `json:"shadow_mode"`
	HardRulesEnabled               bool                        `json:"hard_rules_enabled"`
	RefusalGuardEnabled            bool                        `json:"refusal_guard_enabled"`
	Upstream400SessionBlockEnabled bool                        `json:"upstream_400_session_block_enabled"`
	AccountScopeEnabled            bool                        `json:"account_scope_enabled"`
	BanSteps                       []int                       `json:"ban_steps"`
	SessionBanMinutes              int                         `json:"session_ban_minutes"`
	MaxRPM                         int                         `json:"max_rpm"`
	RPMWindowSeconds               int                         `json:"rpm_window_seconds"`
	MaxConcurrency                 int                         `json:"max_concurrency"`
	DuplicateWindowSeconds         int                         `json:"duplicate_window_seconds"`
	DuplicateMaxRepeats            int                         `json:"duplicate_max_repeats"`
	RefusalCacheTTLSeconds         int                         `json:"refusal_cache_ttl_seconds"`
	RefusalSimilarityThreshold     float64                     `json:"refusal_similarity_threshold"`
	ReplayTTLSeconds               int                         `json:"replay_ttl_seconds"`
	BanMessage                     string                      `json:"ban_message"`
	SessionBanMessage              string                      `json:"session_ban_message"`
	Commercial400NoticeEnabled     bool                        `json:"commercial_400_notice_enabled"`
	Commercial400Notice            string                      `json:"commercial_400_notice"`
	CustomBlockedRegex             []string                    `json:"custom_blocked_regex"`
	ForbiddenToolNames             []string                    `json:"forbidden_tool_names"`
	BlockedAccounts                []int64                     `json:"blocked_accounts"`
	KeyExceptions                  map[string]RiskKeyException `json:"key_exceptions"`
}

// DefaultRiskControlConfig returns safe defaults: rules are armed but the
// engine starts in shadow (record-only) mode so nothing is blocked until an
// operator flips the switch. The tier-2 volume limits (RPM / concurrency /
// duplicate flood) are opt-in: 0 means disabled, because they throttle normal
// users when enabled by default.
func DefaultRiskControlConfig() RiskControlConfig {
	return RiskControlConfig{
		Enabled:                        true,
		ShadowMode:                     true,
		HardRulesEnabled:               true,
		RefusalGuardEnabled:            true,
		Upstream400SessionBlockEnabled: true,
		AccountScopeEnabled:            true,
		BanSteps:                       []int{10, 30, 1440, 0},
		SessionBanMinutes:              15,
		MaxRPM:                         0,
		RPMWindowSeconds:               60,
		MaxConcurrency:                 0,
		DuplicateWindowSeconds:         60,
		DuplicateMaxRepeats:            0,
		RefusalCacheTTLSeconds:         86400,
		RefusalSimilarityThreshold:     0.85,
		ReplayTTLSeconds:               600,
		BanMessage:                     "当前设备已被限制使用，请稍后重试。",
		SessionBanMessage:              "当前会话已被限制使用，请新建会话后重试。",
		Commercial400Notice:            "该请求被上游拒绝，请检查请求内容是否合规。",
		KeyExceptions:                  map[string]RiskKeyException{},
	}
}

// Normalize fills zero values from defaults and clamps suspicious values.
func (c *RiskControlConfig) Normalize() {
	d := DefaultRiskControlConfig()
	if len(c.BanSteps) == 0 {
		c.BanSteps = d.BanSteps
	}
	if c.SessionBanMinutes <= 0 {
		c.SessionBanMinutes = d.SessionBanMinutes
	}
	// Tier-2 volume limits are opt-in: 0 (or any negative value) disables the
	// limit. Never rewrite them back to non-zero defaults here, otherwise an
	// operator can not turn them off.
	if c.MaxRPM < 0 {
		c.MaxRPM = 0
	}
	if c.RPMWindowSeconds <= 0 {
		c.RPMWindowSeconds = d.RPMWindowSeconds
	}
	if c.MaxConcurrency < 0 {
		c.MaxConcurrency = 0
	}
	if c.DuplicateWindowSeconds <= 0 {
		c.DuplicateWindowSeconds = d.DuplicateWindowSeconds
	}
	if c.DuplicateMaxRepeats < 0 {
		c.DuplicateMaxRepeats = 0
	}
	if c.RefusalCacheTTLSeconds <= 0 {
		c.RefusalCacheTTLSeconds = d.RefusalCacheTTLSeconds
	}
	if c.RefusalSimilarityThreshold <= 0 || c.RefusalSimilarityThreshold > 1 {
		c.RefusalSimilarityThreshold = d.RefusalSimilarityThreshold
	}
	if c.ReplayTTLSeconds <= 0 {
		c.ReplayTTLSeconds = d.ReplayTTLSeconds
	}
	if strings.TrimSpace(c.BanMessage) == "" {
		c.BanMessage = d.BanMessage
	}
	if strings.TrimSpace(c.SessionBanMessage) == "" {
		c.SessionBanMessage = d.SessionBanMessage
	}
	if c.KeyExceptions == nil {
		c.KeyExceptions = map[string]RiskKeyException{}
	}
}

// RiskBan is one persistent ban record (device or session subject).
type RiskBan struct {
	ID           int64      `json:"id"`
	Principal    string     `json:"principal"`
	SubjectKind  string     `json:"subject_kind"`
	SubjectValue string     `json:"subject_value"`
	Violations   int        `json:"violations"`
	Reason       string     `json:"reason"`
	Message      string     `json:"message"`
	ExpiresAt    *time.Time `json:"expires_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	UnbannedAt   *time.Time `json:"unbanned_at,omitempty"`
	UnbannedBy   string     `json:"unbanned_by,omitempty"`
}

// Active reports whether the ban is currently in force.
func (b *RiskBan) Active(now time.Time) bool {
	if b == nil || b.UnbannedAt != nil {
		return false
	}
	if b.ExpiresAt == nil {
		return true
	}
	return b.ExpiresAt.After(now)
}

// RiskEvent is one audited risk decision (block or allow or upstream category).
type RiskEvent struct {
	ID         int64     `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	Principal  string    `json:"principal"`
	APIKeyID   int64     `json:"api_key_id"`
	UserID     int64     `json:"user_id"`
	AccountID  int64     `json:"account_id"`
	Model      string    `json:"model"`
	Action     string    `json:"action"`
	Rule       string    `json:"rule"`
	Category   string    `json:"category"`
	StatusCode int       `json:"status_code"`
	ErrorCode  string    `json:"error_code"`
	DeviceID   string    `json:"device_id"`
	SessionID  string    `json:"session_id"`
	Preview    string    `json:"preview"`
	Detail     string    `json:"detail"`
}

// RiskRefusalEntry is one cached refusal fingerprint.
type RiskRefusalEntry struct {
	Fingerprint string    `json:"fingerprint"`
	Signature   string    `json:"signature"`
	Model       string    `json:"model"`
	Category    string    `json:"category"`
	Preview     string    `json:"preview"`
	Hits        int64     `json:"hits"`
	CreatedAt   time.Time `json:"created_at"`
	LastHitAt   time.Time `json:"last_hit_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// RiskDecision is returned by the ingress guard.
type RiskDecision struct {
	Blocked    bool
	Shadow     bool
	Status     int
	ErrType    string
	Code       string
	Message    string
	Rule       string
	Category   string
	RetryAfter int
	NoRetry    bool
	// Release returns the concurrency slot acquired by an allowed request; the
	// handler must call it (defer) once the request completes.
	Release func() `json:"-"`
}

// RiskControlService implements tier1/tier2 rules, upstream 400 classification
// and the audit log. State is kept in memory with best-effort Postgres
// persistence through the injected *sql.DB (nil DB = pure in-memory, used by
// tests).
type RiskControlService struct {
	db      *sql.DB
	setting *SettingService
	now     func() time.Time

	cfgMu     sync.RWMutex
	cfg       RiskControlConfig
	cfgLoaded bool

	mu           sync.Mutex
	bans         map[string]*RiskBan
	nextBanID    int64
	bansLoaded   bool
	events       []RiskEvent
	nextEvent    int64
	eventsLoaded bool
	refusal      map[string]*RiskRefusalEntry
	rpm          map[string][]time.Time
	dup          map[string][]time.Time
	conc         map[string]int
	replay       map[string]replayEntry
	transient    map[string]map[string]int
	allows       map[string]int
}

type replayEntry struct {
	Category  string
	ExpiresAt time.Time
}

const riskMaxEventsMemory = 5000

// NewRiskControlService builds the service; db/settingService may be nil.
func NewRiskControlService(db *sql.DB, settingService *SettingService) *RiskControlService {
	return &RiskControlService{
		db:      db,
		setting: settingService,
		now:     time.Now,
		bans:    map[string]*RiskBan{},
		refusal: map[string]*RiskRefusalEntry{},
		rpm:     map[string][]time.Time{},
		dup:     map[string][]time.Time{},
		conc:    map[string]int{},
		replay:  map[string]replayEntry{},
		allows:  map[string]int{},
	}
}

// SetClock overrides the clock (tests).
func (s *RiskControlService) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// Policy returns the current config, loading it from settings on first use.
func (s *RiskControlService) Policy(ctx context.Context) RiskControlConfig {
	s.cfgMu.RLock()
	if s.cfgLoaded {
		c := s.cfg
		s.cfgMu.RUnlock()
		return c
	}
	s.cfgMu.RUnlock()
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if !s.cfgLoaded {
		cfg := DefaultRiskControlConfig()
		if s.setting != nil && s.setting.settingRepo != nil {
			if raw, err := s.setting.settingRepo.GetValue(ctx, SettingKeyRiskControlPolicy); err == nil && strings.TrimSpace(raw) != "" {
				var stored RiskControlConfig
				if json.Unmarshal([]byte(raw), &stored) == nil {
					// booleans default true: absence of key is handled by starting from defaults.
					cfg = mergeRiskConfig(cfg, stored)
				}
			}
		}
		cfg.Normalize()
		s.cfg = cfg
		s.cfgLoaded = true
	}
	c := s.cfg
	return c
}

// mergeRiskConfig overlays stored fields (decoded with defaults) onto base.
func mergeRiskConfig(base, stored RiskControlConfig) RiskControlConfig {
	out := DefaultRiskControlConfig()
	out.Normalize()
	// We cannot distinguish explicit false from absent with plain bools, so the
	// stored JSON is the full struct; Normalize fills only zero numbers.
	if stored.BanSteps != nil {
		out.BanSteps = stored.BanSteps
	}
	// booleans: copy from stored only if any rule flag is set; otherwise treat as
	// legacy default. Since UpdatePolicy always persists the full struct, copy as is.
	out.Enabled = stored.Enabled
	out.ShadowMode = stored.ShadowMode
	out.HardRulesEnabled = stored.HardRulesEnabled
	out.RefusalGuardEnabled = stored.RefusalGuardEnabled
	out.Upstream400SessionBlockEnabled = stored.Upstream400SessionBlockEnabled
	out.AccountScopeEnabled = stored.AccountScopeEnabled
	if stored.SessionBanMinutes > 0 {
		out.SessionBanMinutes = stored.SessionBanMinutes
	}
	// Respect an explicit 0 for the tier-2 limits: 0 means disabled (opt-in).
	out.MaxRPM = stored.MaxRPM
	if out.MaxRPM < 0 {
		out.MaxRPM = 0
	}
	if stored.RPMWindowSeconds > 0 {
		out.RPMWindowSeconds = stored.RPMWindowSeconds
	}
	out.MaxConcurrency = stored.MaxConcurrency
	if out.MaxConcurrency < 0 {
		out.MaxConcurrency = 0
	}
	if stored.DuplicateWindowSeconds > 0 {
		out.DuplicateWindowSeconds = stored.DuplicateWindowSeconds
	}
	out.DuplicateMaxRepeats = stored.DuplicateMaxRepeats
	if out.DuplicateMaxRepeats < 0 {
		out.DuplicateMaxRepeats = 0
	}
	if stored.RefusalCacheTTLSeconds > 0 {
		out.RefusalCacheTTLSeconds = stored.RefusalCacheTTLSeconds
	}
	if stored.RefusalSimilarityThreshold > 0 {
		out.RefusalSimilarityThreshold = stored.RefusalSimilarityThreshold
	}
	if stored.ReplayTTLSeconds > 0 {
		out.ReplayTTLSeconds = stored.ReplayTTLSeconds
	}
	if strings.TrimSpace(stored.BanMessage) != "" {
		out.BanMessage = stored.BanMessage
	}
	if strings.TrimSpace(stored.SessionBanMessage) != "" {
		out.SessionBanMessage = stored.SessionBanMessage
	}
	out.Commercial400NoticeEnabled = stored.Commercial400NoticeEnabled
	if strings.TrimSpace(stored.Commercial400Notice) != "" {
		out.Commercial400Notice = stored.Commercial400Notice
	}
	out.CustomBlockedRegex = stored.CustomBlockedRegex
	out.ForbiddenToolNames = stored.ForbiddenToolNames
	out.BlockedAccounts = stored.BlockedAccounts
	if stored.KeyExceptions != nil {
		out.KeyExceptions = stored.KeyExceptions
	}
	_ = base
	return out
}

// UpdatePolicy validates and persists a new policy.
func (s *RiskControlService) UpdatePolicy(ctx context.Context, cfg RiskControlConfig) (RiskControlConfig, error) {
	for _, step := range cfg.BanSteps {
		if step < 0 {
			return s.Policy(ctx), errors.New("ban_steps must be non-negative minutes (0 = permanent)")
		}
	}
	if cfg.RefusalSimilarityThreshold < 0 || cfg.RefusalSimilarityThreshold > 1 {
		return s.Policy(ctx), errors.New("refusal_similarity_threshold must be between 0 and 1")
	}
	if cfg.MaxConcurrency < 0 || cfg.MaxRPM < 0 || cfg.DuplicateMaxRepeats < 0 {
		return s.Policy(ctx), errors.New("limits must be non-negative")
	}
	cfg.Normalize()
	raw, err := json.Marshal(cfg)
	if err != nil {
		return s.Policy(ctx), err
	}
	if s.setting != nil && s.setting.settingRepo != nil {
		if err := s.setting.settingRepo.Set(ctx, SettingKeyRiskControlPolicy, string(raw)); err != nil {
			return s.Policy(ctx), err
		}
	}
	s.cfgMu.Lock()
	s.cfg = cfg
	s.cfgLoaded = true
	s.cfgMu.Unlock()
	return cfg, nil
}

func banKey(principal, kind, value string) string {
	return principal + "|" + kind + "|" + value
}

// loadBansLocked lazily loads persisted bans into memory.
func (s *RiskControlService) loadBansLocked() {
	if s.bansLoaded {
		return
	}
	s.bansLoaded = true
	if s.db == nil {
		return
	}
	rows, err := s.db.Query(`SELECT id, principal, subject_kind, subject_value, violations, reason, message, expires_at, created_at, updated_at, unbanned_at, unbanned_by FROM risk_bans`)
	if err != nil {
		logger.LegacyPrintf("service.risk", "risk_bans_load_failed: err=%v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		b := &RiskBan{}
		var exp, un sql.NullTime
		if err := rows.Scan(&b.ID, &b.Principal, &b.SubjectKind, &b.SubjectValue, &b.Violations, &b.Reason, &b.Message, &exp, &b.CreatedAt, &b.UpdatedAt, &un, &b.UnbannedBy); err != nil {
			continue
		}
		if exp.Valid {
			t := exp.Time
			b.ExpiresAt = &t
		}
		if un.Valid {
			t := un.Time
			b.UnbannedAt = &t
		}
		s.bans[banKey(b.Principal, b.SubjectKind, b.SubjectValue)] = b
		if b.ID > s.nextBanID {
			s.nextBanID = b.ID
		}
	}
}

// ActiveBan returns the active ban for principal+kind, if any.
func (s *RiskControlService) ActiveBan(principal, kind string, now time.Time) *RiskBan {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadBansLocked()
	for k, b := range s.bans {
		if b.Principal == principal && b.SubjectKind == kind && b.Active(now) {
			_ = k
			return b
		}
	}
	return nil
}

// escalateBan records one violation for principal+kind and advances the ladder.
func (s *RiskControlService) escalateBan(ctx context.Context, principal, kind, value, reason, message string, steps []int) *RiskBan {
	now := s.now()
	s.mu.Lock()
	s.loadBansLocked()
	key := banKey(principal, kind, value)
	b, ok := s.bans[key]
	if !ok {
		s.nextBanID++
		b = &RiskBan{ID: s.nextBanID, Principal: principal, SubjectKind: kind, SubjectValue: value, CreatedAt: now}
		s.bans[key] = b
	}
	b.Violations++
	b.Reason = reason
	b.UpdatedAt = now
	b.UnbannedAt = nil
	b.UnbannedBy = ""
	// ladder step: violations index 1..N; beyond last step reuse last
	idx := b.Violations - 1
	if idx >= len(steps) {
		idx = len(steps) - 1
	}
	var mins int
	if len(steps) > 0 && idx >= 0 {
		mins = steps[idx]
	}
	if mins <= 0 {
		b.ExpiresAt = nil
	} else {
		exp := now.Add(time.Duration(mins) * time.Minute)
		b.ExpiresAt = &exp
	}
	if kind == "session" && strings.TrimSpace(message) != "" {
		b.Message = message
	} else {
		b.Message = message
	}
	ban := *b
	s.mu.Unlock()
	if s.db != nil && ban.ID > 0 {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO risk_bans (id, principal, subject_kind, subject_value, violations, reason, message, expires_at, created_at, updated_at, unbanned_at, unbanned_by)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULL,'')
ON CONFLICT (principal, subject_kind, subject_value) DO UPDATE SET violations=EXCLUDED.violations, reason=EXCLUDED.reason, message=EXCLUDED.message, expires_at=EXCLUDED.expires_at, updated_at=EXCLUDED.updated_at, unbanned_at=NULL, unbanned_by=''`,
			ban.ID, ban.Principal, ban.SubjectKind, ban.SubjectValue, ban.Violations, ban.Reason, ban.Message, ban.ExpiresAt, ban.CreatedAt, ban.UpdatedAt); err != nil {
			logger.LegacyPrintf("service.risk", "risk_ban_persist_failed: ban_id=%d principal=%s kind=%s err=%v", ban.ID, ban.Principal, ban.SubjectKind, err)
		}
	}
	return &ban
}

// ListBans returns all bans sorted by updated_at desc.
func (s *RiskControlService) ListBans(limit int, includeInactive bool) []RiskBan {
	s.mu.Lock()
	s.loadBansLocked()
	out := make([]RiskBan, 0, len(s.bans))
	now := s.now()
	for _, b := range s.bans {
		if !includeInactive && b.UnbannedAt != nil {
			continue
		}
		if !includeInactive && b.ExpiresAt != nil && !b.ExpiresAt.After(now) {
			continue
		}
		out = append(out, *b)
	}
	s.mu.Unlock()
	// sort desc by updated_at
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].UpdatedAt.After(out[j-1].UpdatedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Unban clears a ban record manually.
func (s *RiskControlService) Unban(ctx context.Context, id int64, actor string) error {
	now := s.now()
	s.mu.Lock()
	s.loadBansLocked()
	var found *RiskBan
	for _, b := range s.bans {
		if b.ID == id {
			b.UnbannedAt = &now
			b.UnbannedBy = actor
			cp := *b
			found = &cp
			break
		}
	}
	s.mu.Unlock()
	if found == nil {
		return errors.New("ban not found")
	}
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `UPDATE risk_bans SET unbanned_at=$1, unbanned_by=$2, updated_at=$1 WHERE id=$3`, now, actor, id); err != nil {
			logger.LegacyPrintf("service.risk", "risk_ban_unban_persist_failed: ban_id=%d actor=%s err=%v", id, actor, err)
		}
	}
	return nil
}

// recordEvent appends to memory and best-effort DB.
func (s *RiskControlService) recordEvent(ctx context.Context, ev RiskEvent) {
	now := s.now()
	ev.CreatedAt = now
	s.mu.Lock()
	s.loadEventsLocked()
	s.nextEvent++
	ev.ID = s.nextEvent
	s.events = append(s.events, ev)
	if len(s.events) > riskMaxEventsMemory {
		s.events = s.events[len(s.events)-riskMaxEventsMemory:]
	}
	s.mu.Unlock()
	// Memory is the hot path; persistence is best-effort but must never fail
	// silently. A missing column here previously left risk_events empty in the
	// database while the admin console (memory) still showed events.
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO risk_events (created_at, principal, api_key_id, user_id, account_id, model, action, rule, category, status_code, error_code, device_id, session_id, preview, detail)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
			ev.CreatedAt, ev.Principal, ev.APIKeyID, ev.UserID, ev.AccountID, ev.Model, ev.Action, ev.Rule, ev.Category, ev.StatusCode, ev.ErrorCode, ev.DeviceID, ev.SessionID, ev.Preview, ev.Detail); err != nil {
			logger.LegacyPrintf("service.risk", "risk_event_persist_failed: err=%v action=%s rule=%s api_key_id=%d", err, ev.Action, ev.Rule, ev.APIKeyID)
		}
	}
}

// loadEventsLocked lazily hydrates the in-memory ring from risk_events so the
// console still shows history after a restart (memory alone loses it).
func (s *RiskControlService) loadEventsLocked() {
	if s.eventsLoaded {
		return
	}
	if s.db == nil {
		s.eventsLoaded = true
		return
	}
	rows, err := s.db.Query(`SELECT id, created_at, principal, api_key_id, user_id, account_id, model, action, rule, category, status_code, error_code, device_id, session_id, preview, detail FROM risk_events ORDER BY created_at DESC, id DESC LIMIT $1`, riskMaxEventsMemory)
	if err != nil {
		logger.LegacyPrintf("service.risk", "risk_events_load_failed: err=%v", err)
		return
	}
	s.eventsLoaded = true
	defer rows.Close()
	var newestFirst []RiskEvent
	for rows.Next() {
		var ev RiskEvent
		if err := rows.Scan(&ev.ID, &ev.CreatedAt, &ev.Principal, &ev.APIKeyID, &ev.UserID, &ev.AccountID, &ev.Model, &ev.Action, &ev.Rule, &ev.Category, &ev.StatusCode, &ev.ErrorCode, &ev.DeviceID, &ev.SessionID, &ev.Preview, &ev.Detail); err != nil {
			continue
		}
		newestFirst = append(newestFirst, ev)
	}
	// Stored newest-first, kept oldest-first in memory (ListEvents walks backwards).
	// Skip rows already present (a retry after a transient failure may follow an
	// earlier in-memory append).
	seen := make(map[int64]bool, len(s.events))
	for _, ev := range s.events {
		seen[ev.ID] = true
	}
	for i := len(newestFirst) - 1; i >= 0; i-- {
		ev := newestFirst[i]
		if seen[ev.ID] {
			continue
		}
		s.events = append(s.events, ev)
		seen[ev.ID] = true
		if ev.ID > s.nextEvent {
			s.nextEvent = ev.ID
		}
	}
}

// ListEvents returns recent events filtered by action/rule (empty = all).
func (s *RiskControlService) ListEvents(limit int, action, rule string) []RiskEvent {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	s.mu.Lock()
	s.loadEventsLocked()
	out := make([]RiskEvent, 0, limit)
	for i := len(s.events) - 1; i >= 0 && len(out) < limit; i-- {
		ev := s.events[i]
		if action != "" && ev.Action != action {
			continue
		}
		if rule != "" && ev.Rule != rule {
			continue
		}
		out = append(out, ev)
	}
	s.mu.Unlock()
	return out
}

// RiskStats aggregates counts in memory.
type RiskStats struct {
	TodayBlocked     int            `json:"today_blocked"`
	TodayAllowed     int            `json:"today_allowed"`
	TodayShadow      int            `json:"today_shadow"`
	TotalBans        int            `json:"total_bans"`
	ActiveBans       int            `json:"active_bans"`
	BlockedRules     map[string]int `json:"blocked_rules"`
	Upstream400      map[string]int `json:"upstream_400"`
	RefusalCacheSize int            `json:"refusal_cache_size"`
}

// Stats returns today's aggregated numbers.
func (s *RiskControlService) Stats() RiskStats {
	st := RiskStats{BlockedRules: map[string]int{}, Upstream400: map[string]int{}}
	now := s.now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	s.mu.Lock()
	s.loadBansLocked()
	s.loadEventsLocked()
	st.TodayAllowed = s.allows[dayStart.Format("2006-01-02")]
	for _, ev := range s.events {
		if ev.CreatedAt.Before(dayStart) {
			continue
		}
		switch ev.Action {
		case "block":
			st.TodayBlocked++
			st.BlockedRules[ev.Rule]++
		case "shadow":
			st.TodayShadow++
			st.BlockedRules[ev.Rule]++
		}
		if strings.HasPrefix(ev.Rule, "upstream_400") {
			st.Upstream400[ev.Category]++
		}
	}
	for _, b := range s.bans {
		st.TotalBans++
		if b.Active(now) {
			st.ActiveBans++
		}
	}
	for fp, e := range s.refusal {
		if e.ExpiresAt.After(now) {
			st.RefusalCacheSize++
		}
		_ = fp
	}
	s.mu.Unlock()
	return st
}

// FindActiveBanForGuard checks device then session ban for the request identity.
func (s *RiskControlService) activeBanFor(rc *RiskRequestContext, now time.Time) *RiskBan {
	if rc == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadBansLocked()
	if rc.DevicePrincipal != "" && rc.DeviceID != "" {
		for _, b := range s.bans {
			if b.Principal == rc.DevicePrincipal && b.SubjectKind == "device" && b.SubjectValue == rc.DeviceID && b.Active(now) {
				return b
			}
		}
	}
	if rc.SessionPrincipal != "" && rc.SessionID != "" {
		for _, b := range s.bans {
			if b.Principal == rc.SessionPrincipal && b.SubjectKind == "session" && b.SubjectValue == rc.SessionID && b.Active(now) {
				return b
			}
		}
	}
	return nil
}

// ClearRefusalCache empties the refusal cache memory+DB.
func (s *RiskControlService) ClearRefusalCache(ctx context.Context) error {
	s.mu.Lock()
	s.refusal = map[string]*RiskRefusalEntry{}
	s.replay = map[string]replayEntry{}
	s.mu.Unlock()
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `DELETE FROM risk_refusal_cache`)
		if err != nil {
			logger.LegacyPrintf("service.risk", "risk_refusal_cache_clear_failed: err=%v", err)
		}
		return err
	}
	return nil
}

// RefusalCacheEntries lists live cached entries.
func (s *RiskControlService) RefusalCacheEntries() []RiskRefusalEntry {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RiskRefusalEntry, 0, len(s.refusal))
	for _, e := range s.refusal {
		if e.ExpiresAt.After(now) {
			out = append(out, *e)
		}
	}
	return out
}

// Now returns the service clock (used by the admin console).
func (s *RiskControlService) Now() time.Time { return s.now() }

// EscalateBanForTest exposes one ladder escalation for tests and seeding.
func (s *RiskControlService) EscalateBanForTest(ctx context.Context, principal, kind, value, reason string, steps []int) *RiskBan {
	msg := "blocked"
	if kind == "session" {
		msg = "session blocked"
	}
	return s.escalateBan(ctx, principal, kind, value, reason, msg, steps)
}
