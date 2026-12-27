package admin

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/cragkernel"
	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

// SlotKernelConsoleChannel 是控制台「通道」视图的一行：一个可被槽内核调度的
// Anthropic OAuth 上游账号 + 它在槽内核里的实时工作量 + 近 N 小时的用量。
type SlotKernelConsoleChannel struct {
	AccountID    int64                   `json:"account_id"`
	Name         string                  `json:"name"`
	Email        string                  `json:"email,omitempty"`
	Type         string                  `json:"type"`
	Status       string                  `json:"status"`
	Schedulable  bool                    `json:"schedulable"`
	ErrorMessage string                  `json:"error_message,omitempty"`
	LastUsedAt   *time.Time              `json:"last_used_at,omitempty"`
	Proxy        *SlotKernelConsoleProxy `json:"proxy,omitempty"`
	// C1: observed egress exit of this account's bound proxy (from the egress
	// binder's exit-IP/country probe cache; populated after a health probe).
	ExitIP        string     `json:"exit_ip,omitempty"`
	ExitCountry   string     `json:"exit_country,omitempty"`
	ExitCheckedAt *time.Time `json:"exit_checked_at,omitempty"`
	// C5: read-only DoH probe through the bound proxy.
	DNSOK        bool       `json:"dns_ok"`
	DNSLatencyMs int64      `json:"dns_latency_ms,omitempty"`
	DNSCheckedAt *time.Time `json:"dns_checked_at,omitempty"`
	DNSEndpoint  string     `json:"dns_endpoint,omitempty"`
	DNSAnswers   []string   `json:"dns_answers,omitempty"`
	DNSError     string     `json:"dns_error,omitempty"`
	// C4: preflight safety report summary (6 checks).
	SafetyPassed    int                         `json:"safety_passed"`
	SafetyTotal     int                         `json:"safety_total"`
	SafetyBadge     string                      `json:"safety_badge"`
	SafetyChecks    []slotkernel.SafetyCheck    `json:"safety_checks,omitempty"`
	SafetyReportID  string                      `json:"safety_report_id,omitempty"`
	SafetyExpiresAt *time.Time                  `json:"safety_expires_at,omitempty"`
	Groups          []SlotKernelConsoleGroupRef `json:"groups"`
	Route           string                      `json:"route"`        // crag | slot | http | disabled
	RouteReason     string                      `json:"route_reason"` // machine code
	Model           string                      `json:"model,omitempty"`
	ActiveTurns     int                         `json:"active_turns"`
	MaxTurns        int                         `json:"max_turns"`
	TurnsStarted    int64                       `json:"turns_started"`
	TurnsOK         int64                       `json:"turns_ok"`
	TurnsFailed     int64                       `json:"turns_failed"`
	PendingHandoffs int                         `json:"pending_handoffs"`
	LastTurnAt      *time.Time                  `json:"last_turn_at,omitempty"`
	LastError       string                      `json:"last_error,omitempty"`
	LastDurationMs  int64                       `json:"last_duration_ms,omitempty"`
	// G16: CRAG per-turn latency / first-byte / failure aggregation.
	P95DurationMs     int64                     `json:"p95_duration_ms,omitempty"`
	P95FirstByteMs    int64                     `json:"p95_first_byte_ms,omitempty"`
	FailuresTop       []cragkernel.FailureCount `json:"failures_top,omitempty"`
	RecentFailure     string                    `json:"recent_failure,omitempty"`
	RecentFailureAt   *time.Time                `json:"recent_failure_at,omitempty"`
	RequestsByOutcome map[string]int64          `json:"requests_by_outcome,omitempty"`
	// G6: last-turn usage completion proof (true 0 vs. missing field).
	UsageComplete        bool                   `json:"usage_complete"`
	UsageMissingFields   []string               `json:"usage_missing_fields,omitempty"`
	UsageCompleteTurns   int64                  `json:"usage_complete_turns"`
	UsageIncompleteTurns int64                  `json:"usage_incomplete_turns"`
	Usage                SlotKernelConsoleUsage `json:"usage"`
	Warnings             []string               `json:"warnings"`
}

type SlotKernelConsoleProxy struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Status   string `json:"status"`
}

type SlotKernelConsoleGroupRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// SlotKernelConsoleUsage 是一个账号在窗口内的 usage_logs 聚合（隐藏后的口径）。
type SlotKernelConsoleUsage struct {
	Requests            int64      `json:"requests"`
	InputTokens         int64      `json:"input_tokens"`
	OutputTokens        int64      `json:"output_tokens"`
	CacheCreationTokens int64      `json:"cache_creation_tokens"`
	CacheReadTokens     int64      `json:"cache_read_tokens"`
	Cost                float64    `json:"cost"`
	AvgDurationMS       float64    `json:"avg_duration_ms"`
	AvgFirstTokenMS     float64    `json:"avg_first_token_ms"`
	LastRequestAt       *time.Time `json:"last_request_at,omitempty"`
	LastModel           string     `json:"last_model,omitempty"`
}

type SlotKernelConsoleRuntime struct {
	ActiveTurns        int     `json:"active_turns"`
	MaxTurns           int     `json:"max_turns"`
	MaxTurnsPerAccount int     `json:"max_turns_per_account"`
	PendingHandoffs    int64   `json:"pending_handoffs"`
	RequestsTotal      int64   `json:"requests_total"`
	RestartsTotal      int64   `json:"restarts_total"`
	TelemetryBlocked   int64   `json:"telemetry_blocked_total"`
	DriftScore         float64 `json:"drift_score"`
	DriftAlert         bool    `json:"drift_alert"`
}

type SlotKernelConsoleSummary struct {
	ChannelsTotal    int     `json:"channels_total"`
	ChannelsCrag     int     `json:"channels_crag"`
	ChannelsHTTP     int     `json:"channels_http"`
	ChannelsDisabled int     `json:"channels_disabled"`
	ChannelsReady    int     `json:"channels_ready"`
	ChannelsError    int     `json:"channels_error"`
	RequestsInWindow int64   `json:"requests_in_window"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheTokens      int64   `json:"cache_creation_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	Cost             float64 `json:"cost"`
	PendingHandoffs  int64   `json:"pending_handoffs"`
	ActiveTurns      int     `json:"active_turns"`
}

type SlotKernelConsoleConfig struct {
	Enabled             bool             `json:"enabled"`
	CragEnabled         bool             `json:"crag_enabled"`
	PersonaPreset       string           `json:"persona_preset"`
	DefaultMode         string           `json:"default_mode"`
	MaxSlots            int              `json:"max_slots"`
	MaxSlotsPerAccount  int              `json:"max_slots_per_account"`
	QueueTimeoutSeconds int              `json:"queue_timeout_seconds"`
	TurnTimeoutSeconds  int              `json:"turn_timeout_seconds"`
	RequireBoundProxy   bool             `json:"require_bound_proxy"`
	RequireSafetyReport bool             `json:"require_safety_report"`
	EgressBlock         bool             `json:"egress_block"`
	HTTPFallbackEnabled bool             `json:"http_fallback_enabled"`
	HTTPFallbackOn      []string         `json:"http_fallback_on"`
	Timezone            string           `json:"timezone"`
	Locale              string           `json:"locale"`
	WorkingDir          string           `json:"working_dir"`
	NativeToolsMode     string           `json:"native_tools_mode"`
	CLIPath             string           `json:"cli_path"`
	Version             string           `json:"version"`
	PinnedVersion       string           `json:"pinned_version,omitempty"`
	PinPercent          int              `json:"pin_percent"`
	Revision            int64            `json:"revision"`
	RequestsByOutcome   map[string]int64 `json:"requests_by_outcome"`
}

// SlotKernelConsole 是 GET /slot-kernel/console 的响应体。
type SlotKernelConsole struct {
	GeneratedAt time.Time                  `json:"generated_at"`
	WindowHours int                        `json:"window_hours"`
	Runtime     SlotKernelConsoleRuntime   `json:"runtime"`
	Summary     SlotKernelConsoleSummary   `json:"summary"`
	Config      SlotKernelConsoleConfig    `json:"config"`
	Channels    []SlotKernelConsoleChannel `json:"channels"`
}

// Console GET /slot-kernel/console?hours=24
func (h *SlotKernelHandler) Console(c *gin.Context) {
	ctx := c.Request.Context()
	hours := 24
	if v := strings.TrimSpace(c.Query("hours")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			hours = n
		}
	}
	if hours > 168 {
		hours = 168
	}
	since := time.Now().Add(-time.Duration(hours) * time.Hour)

	settings, revision, err := h.settingService.SlotKernelSettingsProvider().Get(ctx)
	if err != nil {
		settings = slotkernel.DefaultSlotKernelSettings()
		revision = 0
	}
	if settings == nil {
		settings = slotkernel.DefaultSlotKernelSettings()
	}

	kernel := h.kernelSafe()

	// Runtime numbers come from the slotkernel service (process-wide).
	out := SlotKernelConsole{
		GeneratedAt: time.Now(),
		WindowHours: hours,
		Channels:    []SlotKernelConsoleChannel{},
	}
	out.Runtime.RequestsTotal = kernel.RequestsTotal()
	out.Runtime.RestartsTotal = kernel.RestartsTotal()
	out.Runtime.TelemetryBlocked = kernel.TelemetryBlockedTotal()
	out.Runtime.DriftScore, out.Runtime.DriftAlert = kernel.DriftStatus()
	out.Config.RequestsByOutcome = kernel.RequestsByOutcome()
	if out.Config.RequestsByOutcome == nil {
		out.Config.RequestsByOutcome = map[string]int64{}
	}

	// CRAG kernel workload (live active turns, per-account counters).
	var workloadAccounts []cragkernel.WorkloadAccount
	if h.gateway != nil {
		wl := h.gateway.CragWorkload()
		out.Runtime.ActiveTurns = wl.Active
		out.Runtime.MaxTurns = wl.MaxTurns
		out.Runtime.MaxTurnsPerAccount = wl.MaxTurnsPerAccount
		out.Runtime.PendingHandoffs = wl.PendingHandoffs
		workloadAccounts = wl.Accounts
	}
	if out.Runtime.MaxTurns == 0 && settings.Capacity.MaxSlots > 0 {
		out.Runtime.MaxTurns = settings.Capacity.MaxSlots
	}
	if out.Runtime.MaxTurnsPerAccount == 0 && settings.Capacity.MaxSlotsPerAccount > 0 {
		out.Runtime.MaxTurnsPerAccount = settings.Capacity.MaxSlotsPerAccount
	}

	// Effective config snapshot.
	crag := settings.Crag
	cragEnabled := crag != nil && crag.Enabled
	out.Config.Enabled = settings.Enabled
	out.Config.CragEnabled = cragEnabled
	out.Config.DefaultMode = settings.DefaultMode
	out.Config.MaxSlots = settings.Capacity.MaxSlots
	out.Config.MaxSlotsPerAccount = settings.Capacity.MaxSlotsPerAccount
	out.Config.QueueTimeoutSeconds = settings.Capacity.QueueTimeoutSeconds
	// G13 effective turn deadline (seconds): the dedicated field when set,
	// else the legacy QueueTimeoutSeconds, floor 15s.
	out.Config.TurnTimeoutSeconds = int(settings.Capacity.EffectiveTurnTimeout() / time.Second)
	out.Config.RequireBoundProxy = settings.Egress.RequireBoundProxy
	out.Config.RequireSafetyReport = settings.Egress.RequireSafetyReport
	out.Config.EgressBlock = settings.Telemetry.EgressBlock
	out.Config.HTTPFallbackEnabled = settings.HTTPFallback.Enabled
	out.Config.HTTPFallbackOn = settings.HTTPFallback.On
	if out.Config.HTTPFallbackOn == nil {
		out.Config.HTTPFallbackOn = []string{}
	}
	if crag != nil {
		out.Config.PersonaPreset = crag.PersonaPreset
		out.Config.Timezone = crag.Timezone
		out.Config.Locale = crag.Locale
		out.Config.WorkingDir = crag.WorkingDir
		out.Config.NativeToolsMode = crag.NativeToolsMode
	}
	out.Config.CLIPath = settings.Process.CLIPath
	out.Config.Version = settings.Version
	out.Config.Revision = revision
	out.Config.PinnedVersion, out.Config.PinPercent = h.pinnedVersion(ctx)

	channels := h.buildConsoleChannels(ctx, settings, since, hours)
	// Merge live workload into channels, and keep workload-only accounts that
	// are no longer in the eligible set visible as standalone rows.
	seen := map[int64]int{}
	var binder *slotkernel.EgressBinder
	if k := h.kernelSafe(); k != nil {
		binder = k.EgressBinder()
	}
	for i := range channels {
		seen[channels[i].AccountID] = i
		// C1: attach the cached egress exit (IP / country / checked time).
		if binder != nil {
			if info, ok := binder.EgressExitSnapshot(channels[i].AccountID); ok {
				channels[i].ExitIP = info.IP
				if info.CountryCode != "" {
					channels[i].ExitCountry = info.CountryCode
				} else {
					channels[i].ExitCountry = info.Country
				}
				if !info.CheckedAt.IsZero() {
					at := info.CheckedAt
					channels[i].ExitCheckedAt = &at
				}
			}
			// C5: DoH-over-proxy observation.
			if doh, ok := binder.EgressDoHSnapshot(channels[i].AccountID); ok {
				channels[i].DNSOK = doh.OK
				channels[i].DNSLatencyMs = doh.LatencyMs
				channels[i].DNSEndpoint = doh.Endpoint
				channels[i].DNSAnswers = doh.Answers
				channels[i].DNSError = doh.Err
				if !doh.CheckedAt.IsZero() {
					at := doh.CheckedAt
					channels[i].DNSCheckedAt = &at
				}
			}
			// C4: safety report summary.
			channels[i].SafetyTotal = len(slotkernel.RequiredSafetyChecks)
			channels[i].SafetyBadge = binder.SafetyBadge(channels[i].AccountID)
			if rep, ok := binder.SafetyReportSnapshot(channels[i].AccountID); ok && rep != nil {
				channels[i].SafetyPassed = rep.Passed
				channels[i].SafetyChecks = rep.Checks
				channels[i].SafetyReportID = rep.ID
				exp := rep.ExpiresAt
				channels[i].SafetyExpiresAt = &exp
			}
		}
	}
	for _, wl := range workloadAccounts {
		if idx, ok := seen[wl.AccountID]; ok {
			applyWorkload(&channels[idx], wl)
			continue
		}
		if wl.ActiveTurns == 0 && wl.TurnsStarted == 0 && wl.PendingHandoffs == 0 {
			continue
		}
		row := SlotKernelConsoleChannel{
			AccountID:   wl.AccountID,
			Name:        "#" + strconv.FormatInt(wl.AccountID, 10),
			Groups:      []SlotKernelConsoleGroupRef{},
			Route:       "unknown",
			RouteReason: "account_not_in_eligible_set",
			Warnings:    []string{"account_not_eligible"},
			Usage:       SlotKernelConsoleUsage{},
			MaxTurns:    out.Runtime.MaxTurnsPerAccount,
		}
		applyWorkload(&row, wl)
		channels = append(channels, row)
	}
	out.Channels = channels
	out.Summary = summarizeConsoleChannels(channels, hours)
	out.Summary.PendingHandoffs = out.Runtime.PendingHandoffs
	out.Summary.ActiveTurns = out.Runtime.ActiveTurns
	response.Success(c, out)
}

// applyWorkload copies CRAG kernel counters onto a console row.
func applyWorkload(row *SlotKernelConsoleChannel, wl cragkernel.WorkloadAccount) {
	row.ActiveTurns = wl.ActiveTurns
	row.TurnsStarted = wl.TurnsStarted
	row.TurnsOK = wl.TurnsOK
	row.TurnsFailed = wl.TurnsFailed
	row.PendingHandoffs = wl.PendingHandoffs
	if !wl.LastTurnAt.IsZero() {
		t := wl.LastTurnAt
		row.LastTurnAt = &t
	}
	if wl.LastError != "" {
		row.LastError = wl.LastError
	}
	row.LastDurationMs = wl.LastDurationMs
	row.P95DurationMs = wl.P95DurationMs
	row.P95FirstByteMs = wl.P95FirstByteMs
	row.FailuresTop = wl.FailuresTop
	row.RecentFailure = wl.RecentFailure
	row.RecentFailureAt = wl.RecentFailureAt
	row.RequestsByOutcome = wl.RequestsByOutcome
	row.UsageComplete = wl.UsageComplete
	row.UsageMissingFields = wl.UsageMissingFields
	row.UsageCompleteTurns = wl.UsageCompleteTurns
	row.UsageIncompleteTurns = wl.UsageIncompleteTurns
}

func summarizeConsoleChannels(channels []SlotKernelConsoleChannel, hours int) SlotKernelConsoleSummary {
	sum := SlotKernelConsoleSummary{ChannelsTotal: len(channels)}
	for _, ch := range channels {
		switch ch.Route {
		case "crag", "slot":
			sum.ChannelsCrag++
		case "http":
			sum.ChannelsHTTP++
		default:
			sum.ChannelsDisabled++
		}
		if ch.Status == "active" && ch.Schedulable {
			sum.ChannelsReady++
		} else if ch.Status == "error" || ch.Status == "disabled" {
			sum.ChannelsError++
		}
		sum.RequestsInWindow += ch.Usage.Requests
		sum.InputTokens += ch.Usage.InputTokens
		sum.OutputTokens += ch.Usage.OutputTokens
		sum.CacheTokens += ch.Usage.CacheCreationTokens
		sum.CacheReadTokens += ch.Usage.CacheReadTokens
		sum.Cost += ch.Usage.Cost
	}
	return sum
}

// routeDecision mirrors trySlotForward's account-level route selection.
func routeDecision(settings *slotkernel.SlotKernelSettings, accountExtra map[string]any) (string, string) {
	if settings == nil || !settings.Enabled {
		return "disabled", "global_disabled"
	}
	mode := ""
	if accountExtra != nil {
		if v, ok := accountExtra["slot_kernel_mode"]; ok && v != nil {
			mode = strings.ToLower(strings.TrimSpace(toStringValue(v)))
		}
	}
	if mode == "http" {
		return "http", "account_forced_http"
	}
	effective := settings
	if accountExtra != nil {
		if raw, ok := accountExtra["slot_kernel"]; ok && raw != nil {
			var rawBytes []byte
			switch t := raw.(type) {
			case string:
				rawBytes = []byte(t)
			case []byte:
				rawBytes = t
			default:
				if b, err := json.Marshal(t); err == nil {
					rawBytes = b
				}
			}
			if len(strings.TrimSpace(string(rawBytes))) > 0 {
				merged, err := slotkernel.MergeSlotKernelSettings(settings, nil, rawBytes)
				if err != nil {
					return "http", "invalid_account_override"
				}
				effective = &merged.SlotKernelSettings
			}
		}
	}
	if effective.DefaultMode == "http" {
		return "http", "default_mode_http"
	}
	if effective.Crag != nil && effective.Crag.Enabled {
		return "crag", "crag_enabled"
	}
	return "slot", "legacy_slot"
}

func toStringValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case json.RawMessage:
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			return s
		}
		return string(t)
	default:
		b, _ := json.Marshal(t)
		return strings.Trim(string(b), "\"")
	}
}

// buildConsoleChannels queries eligible Anthropic OAuth/setup-token accounts
// plus their proxy, groups and windowed usage. Returns an empty slice when
// h.db is nil (unit tests) or the query fails.
func (h *SlotKernelHandler) buildConsoleChannels(ctx context.Context, settings *slotkernel.SlotKernelSettings, since time.Time, hours int) []SlotKernelConsoleChannel {
	rows := []SlotKernelConsoleChannel{}
	if h.db == nil {
		return rows
	}
	const q = `
SELECT a.id, COALESCE(a.name,''), COALESCE(a.type,''), COALESCE(a.status,''),
       COALESCE(a.schedulable,true), COALESCE(a.error_message,''), a.last_used_at,
       a.extra, a.proxy_id,
       p.id, COALESCE(p.name,''), COALESCE(p.protocol,''), COALESCE(p.host,''), COALESCE(p.port,0), COALESCE(p.status,'')
FROM accounts a
LEFT JOIN proxies p ON p.id = a.proxy_id AND p.deleted_at IS NULL
WHERE a.deleted_at IS NULL
  AND a.platform = 'anthropic'
  AND a.type IN ('oauth','setup-token')
ORDER BY a.id`
	accRows, err := h.db.QueryContext(ctx, q)
	if err != nil {
		return rows
	}
	defer accRows.Close()
	byID := map[int64]*SlotKernelConsoleChannel{}
	for accRows.Next() {
		var (
			ch       SlotKernelConsoleChannel
			lastUsed *time.Time
			extraRaw []byte
			proxyID  *int64
			pID      *int64
			pName    string
			pProto   string
			pHost    string
			pPort    int
			pStatus  string
		)
		if err := accRows.Scan(&ch.AccountID, &ch.Name, &ch.Type, &ch.Status, &ch.Schedulable, &ch.ErrorMessage,
			&lastUsed, &extraRaw, &proxyID, &pID, &pName, &pProto, &pHost, &pPort, &pStatus); err != nil {
			continue
		}
		ch.LastUsedAt = lastUsed
		ch.Groups = []SlotKernelConsoleGroupRef{}
		ch.Warnings = []string{}
		if pID != nil {
			ch.Proxy = &SlotKernelConsoleProxy{ID: *pID, Name: pName, Protocol: pProto, Host: pHost, Port: pPort, Status: pStatus}
		}
		var extra map[string]any
		if len(extraRaw) > 0 {
			_ = json.Unmarshal(extraRaw, &extra)
		}
		if extra != nil {
			if v, ok := extra["email_address"]; ok {
				ch.Email = toStringValue(v)
			}
		}
		ch.Route, ch.RouteReason = routeDecision(settings, extra)
		ch.MaxTurns = settings.Capacity.MaxSlotsPerAccount
		// Warnings that an operator should see at a glance.
		if ch.Route == "crag" || ch.Route == "slot" {
			if settings.Egress.RequireBoundProxy && ch.Proxy == nil {
				ch.Warnings = append(ch.Warnings, "no_bound_proxy")
			}
			if ch.Proxy != nil && ch.Proxy.Status != "" && ch.Proxy.Status != "active" {
				ch.Warnings = append(ch.Warnings, "proxy_not_active")
			}
			if ch.Status != "active" {
				ch.Warnings = append(ch.Warnings, "account_"+ch.Status)
			}
			if !ch.Schedulable {
				ch.Warnings = append(ch.Warnings, "unschedulable")
			}
		}
		rows = append(rows, ch)
		byID[ch.AccountID] = &rows[len(rows)-1]
	}
	if len(rows) == 0 {
		return rows
	}
	// The pointers above would be invalidated by further appends; rebuild map
	// after the slice is final.
	byID = make(map[int64]*SlotKernelConsoleChannel, len(rows))
	ids := make([]int64, 0, len(rows))
	for i := range rows {
		byID[rows[i].AccountID] = &rows[i]
		ids = append(ids, rows[i].AccountID)
	}

	// Groups per account.
	if grows, gerr := h.db.QueryContext(ctx, `
SELECT ag.account_id, g.id, COALESCE(g.name,'')
FROM account_groups ag JOIN groups g ON g.id = ag.group_id AND g.deleted_at IS NULL
WHERE ag.account_id = ANY($1) ORDER BY g.id`, pq.Array(ids)); gerr == nil {
		for grows.Next() {
			var accID, gid int64
			var gname string
			if err := grows.Scan(&accID, &gid, &gname); err != nil {
				continue
			}
			if ch := byID[accID]; ch != nil {
				ch.Groups = append(ch.Groups, SlotKernelConsoleGroupRef{ID: gid, Name: gname})
			}
		}
		grows.Close()
	}

	// Windowed usage aggregation per account.
	if urows, uerr := h.db.QueryContext(ctx, `
SELECT account_id,
       COUNT(*),
       COALESCE(SUM(input_tokens),0),
       COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_creation_tokens),0),
       COALESCE(SUM(cache_read_tokens),0),
       COALESCE(SUM(actual_cost),0)::float8,
       COALESCE(AVG(NULLIF(duration_ms,0)),0)::float8,
       COALESCE(AVG(NULLIF(first_token_ms,0)),0)::float8,
       MAX(created_at)
FROM usage_logs
WHERE created_at >= $1 AND account_id = ANY($2)
GROUP BY account_id`, since, pq.Array(ids)); uerr == nil {
		for urows.Next() {
			var accID int64
			var u SlotKernelConsoleUsage
			var lastReq *time.Time
			if err := urows.Scan(&accID, &u.Requests, &u.InputTokens, &u.OutputTokens, &u.CacheCreationTokens,
				&u.CacheReadTokens, &u.Cost, &u.AvgDurationMS, &u.AvgFirstTokenMS, &lastReq); err != nil {
				continue
			}
			u.LastRequestAt = lastReq
			if ch := byID[accID]; ch != nil {
				ch.Usage = u
			}
		}
		urows.Close()
	}

	// Last model observed per account inside the window.
	if mrows, merr := h.db.QueryContext(ctx, `
SELECT DISTINCT ON (account_id) account_id, COALESCE(model,'')
FROM usage_logs
WHERE created_at >= $1 AND account_id = ANY($2)
ORDER BY account_id, created_at DESC`, since, pq.Array(ids)); merr == nil {
		for mrows.Next() {
			var accID int64
			var model string
			if err := mrows.Scan(&accID, &model); err != nil {
				continue
			}
			if ch := byID[accID]; ch != nil {
				ch.Model = model
			}
		}
		mrows.Close()
	}
	// Fallback to slotkernel's last observed model when usage_logs has none.
	for i := range rows {
		if rows[i].Model == "" && h.kernel != nil {
			rows[i].Model = h.kernel.LastObservedModel(rows[i].AccountID)
		}
	}
	return rows
}
