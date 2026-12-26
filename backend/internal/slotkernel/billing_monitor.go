package slotkernel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Billing drift monitor constants mirror claude-for-you's billing-monitor.ts:
// a subscription-backed /v1/messages response should report usage.service_tier
// "standard" and/or anthropic-ratelimit-unified-status in the OK set. Anything
// else is the load-bearing signal that the upstream started billing the card
// or moved the account off the normal allowance path.
const (
	BillingStandardTier  = "standard"
	BillingAlarmCooldown = 60 * time.Second
)

// IsBillingUnifiedStatusOK reports whether an anthropic-ratelimit-unified-status
// header value stays on the normal subscription allowance path.
func IsBillingUnifiedStatusOK(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "allowed", "allowed_warning":
		return true
	default:
		return false
	}
}

// BillingObservation is the last observed upstream billing signal.
type BillingObservation struct {
	ServiceTier         string    `json:"service_tier"`
	UnifiedStatus       string    `json:"unified_status"`
	RepresentativeClaim string    `json:"representative_claim"`
	AccountID           int64     `json:"account_id,omitempty"`
	ObservedAt          time.Time `json:"observed_at"`
}

// BillingAlarm describes one rate-limited alarm raised by the monitor.
type BillingAlarm struct {
	At                  time.Time `json:"at"`
	AccountID           int64     `json:"account_id,omitempty"`
	Reasons             []string  `json:"reasons"`
	ServiceTier         string    `json:"service_tier,omitempty"`
	UnifiedStatus       string    `json:"unified_status,omitempty"`
	RepresentativeClaim string    `json:"representative_claim,omitempty"`
	NonStandardCount    int64     `json:"non_standard_count"`
}

// BillingSnapshot is the read-only view rendered by the admin API / metrics.
type BillingSnapshot struct {
	ObservedCount        int64               `json:"observed_count"`
	NonStandardCount     int64               `json:"non_standard_count"`
	AlarmCount           int64               `json:"alarm_count"`
	LastObservation      *BillingObservation `json:"last_observation"`
	LastAlarm            *BillingAlarm       `json:"last_alarm"`
	CooldownSeconds      int                 `json:"cooldown_seconds"`
	ByAccount            map[int64]int64     `json:"by_account"`
	NonStandardByAccount map[int64]int64     `json:"non_standard_by_account"`
}

// BillingMonitor watches response-side billing signals (usage.service_tier and
// anthropic-ratelimit-unified-status). It is observation-only and never blocks
// or alters forwarding. Alarms are rate-limited by a cooldown, matching the
// reference implementation's 60s window.
type BillingMonitor struct {
	mu              sync.Mutex
	now             func() time.Time
	cooldown        time.Duration
	observedCount   int64
	nonStandard     int64
	alarmCount      int64
	lastObservation *BillingObservation
	lastAlarm       *BillingAlarm
	byAccount       map[int64]int64
	nonStdByAccount map[int64]int64
}

// NewBillingMonitor constructs an empty monitor with the default 60s cooldown.
func NewBillingMonitor() *BillingMonitor {
	return &BillingMonitor{
		now:             time.Now,
		cooldown:        BillingAlarmCooldown,
		byAccount:       map[int64]int64{},
		nonStdByAccount: map[int64]int64{},
	}
}

// Observe records one upstream response. serviceTier is the value sniffed from
// the response body (usage.service_tier, or message.usage.service_tier in SSE
// message_start); header supplies anthropic-ratelimit-unified-status and
// anthropic-ratelimit-unified-representative-claim. It returns the observation,
// whether it was flagged, and a non-nil alarm when the cooldown allowed one.
func (m *BillingMonitor) Observe(accountID int64, serviceTier string, header http.Header) (BillingObservation, bool, *BillingAlarm) {
	obs := BillingObservation{
		ServiceTier: strings.ToLower(strings.TrimSpace(serviceTier)),
		AccountID:   accountID,
		ObservedAt:  time.Now(),
	}
	if header != nil {
		obs.UnifiedStatus = strings.ToLower(strings.TrimSpace(header.Get("anthropic-ratelimit-unified-status")))
		obs.RepresentativeClaim = strings.TrimSpace(header.Get("anthropic-ratelimit-unified-representative-claim"))
	}
	if m == nil {
		return obs, false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.now != nil {
		obs.ObservedAt = m.now()
	}
	m.observedCount++
	if accountID > 0 {
		m.byAccount[accountID]++
	}
	copyObs := obs
	m.lastObservation = &copyObs

	tierBad := obs.ServiceTier != "" && obs.ServiceTier != BillingStandardTier
	statusBad := obs.UnifiedStatus != "" && !IsBillingUnifiedStatusOK(obs.UnifiedStatus)
	if !tierBad && !statusBad {
		return obs, false, nil
	}
	m.nonStandard++
	if accountID > 0 {
		m.nonStdByAccount[accountID]++
	}
	now := obs.ObservedAt
	if m.lastAlarm != nil && now.Sub(m.lastAlarm.At) < m.cooldown {
		return obs, true, nil
	}
	reasons := make([]string, 0, 2)
	if tierBad {
		reasons = append(reasons, "service_tier="+obs.ServiceTier)
	}
	if statusBad {
		reasons = append(reasons, "unified-status="+obs.UnifiedStatus)
	}
	alarm := &BillingAlarm{
		At:                  now,
		AccountID:           accountID,
		Reasons:             reasons,
		ServiceTier:         obs.ServiceTier,
		UnifiedStatus:       obs.UnifiedStatus,
		RepresentativeClaim: obs.RepresentativeClaim,
		NonStandardCount:    m.nonStandard,
	}
	m.alarmCount++
	m.lastAlarm = alarm
	cp := *alarm
	return obs, true, &cp
}

// Snapshot returns a copy of the monitor state.
func (m *BillingMonitor) Snapshot() BillingSnapshot {
	snap := BillingSnapshot{ByAccount: map[int64]int64{}, NonStandardByAccount: map[int64]int64{}}
	if m == nil {
		return snap
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	snap.ObservedCount = m.observedCount
	snap.NonStandardCount = m.nonStandard
	snap.AlarmCount = m.alarmCount
	snap.CooldownSeconds = int(m.cooldown / time.Second)
	if m.lastObservation != nil {
		v := *m.lastObservation
		snap.LastObservation = &v
	}
	if m.lastAlarm != nil {
		v := *m.lastAlarm
		v.Reasons = append([]string(nil), m.lastAlarm.Reasons...)
		snap.LastAlarm = &v
	}
	for k, v := range m.byAccount {
		snap.ByAccount[k] = v
	}
	for k, v := range m.nonStdByAccount {
		snap.NonStandardByAccount[k] = v
	}
	return snap
}

// ObserveBillingResponse feeds one upstream response into the service monitor.
// It is observation-only: never blocks, never alters forwarding. Account ID is
// only used as a label for diagnostics.
func (s *SlotKernelService) ObserveBillingResponse(accountID int64, serviceTier string, header http.Header) {
	if s == nil {
		return
	}
	_, flagged, alarm := s.billing.Observe(accountID, serviceTier, header)
	if alarm != nil {
		// P1-2: any billing alarm while a mimic-template canary is active trips
		// the canary (sticky until operator reset). Fail closed: traffic falls
		// back to the stable template.
		s.Canary().Trip("billing_alarm: " + strings.Join(alarm.Reasons, ","))
	}
	m := s.metricsSnapshot()
	if m == nil {
		return
	}
	m.Inc("billing_observed_total", nil)
	if flagged {
		m.Inc("billing_nonstandard_total", nil)
	}
	if alarm != nil {
		m.Inc("billing_alarm_total", nil)
	}
}

// BillingSnapshot returns a copy of the response billing monitor state.
func (s *SlotKernelService) BillingSnapshot() BillingSnapshot {
	if s == nil {
		return BillingSnapshot{ByAccount: map[int64]int64{}, NonStandardByAccount: map[int64]int64{}}
	}
	return s.billing.Snapshot()
}

// ExtractAnthropicServiceTier pulls usage.service_tier out of an Anthropic
// response body: either a non-streaming JSON document (usage.service_tier) or
// an SSE stream (message_start.message.usage.service_tier /
// message_delta.usage.service_tier). It returns "" when the upstream never
// declared a tier, which the monitor treats as "not observed" rather than bad.
func ExtractAnthropicServiceTier(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	type usageObj struct {
		ServiceTier string `json:"service_tier"`
	}
	type messageObj struct {
		Usage *usageObj `json:"usage"`
	}
	type document struct {
		Usage   *usageObj   `json:"usage"`
		Message *messageObj `json:"message"`
	}
	pick := func(d *document) string {
		if d == nil {
			return ""
		}
		if d.Usage != nil {
			if v := strings.TrimSpace(d.Usage.ServiceTier); v != "" {
				return v
			}
		}
		if d.Message != nil && d.Message.Usage != nil {
			if v := strings.TrimSpace(d.Message.Usage.ServiceTier); v != "" {
				return v
			}
		}
		return ""
	}
	if trimmed[0] == '{' {
		var d document
		if err := json.Unmarshal(trimmed, &d); err == nil {
			return pick(&d)
		}
	}
	last := ""
	for _, line := range strings.Split(string(trimmed), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var d document
		if err := json.Unmarshal([]byte(payload), &d); err != nil {
			continue
		}
		if v := pick(&d); v != "" {
			last = v
		}
	}
	return last
}

// observeAPIResponse feeds a gate-observed /v1/messages response into the
// billing monitor and, when the gateway installed one, into the account
// rate-limit writeback observer (5h window, passive utilization, 429/529
// cooldown). accountID is the crag-a<N> tag from the proxy userinfo.
func (s *SlotKernelService) observeAPIResponse(accountID int64, statusCode int, header http.Header, body []byte) {
	if s == nil {
		return
	}
	// G14: an upstream 4xx/5xx answer aborts the account's in-flight native
	// turns immediately, before the (possibly long) response body is read.
	if statusCode >= 400 {
		if obs := s.upstreamErrorObserver(); obs != nil {
			obs(accountID, statusCode, header, body)
		}
	}
	if len(body) == 0 && statusCode >= 400 {
		// Early notification only; body-level observers wait for the body.
		return
	}
	tier := ExtractAnthropicServiceTier(body)
	s.ObserveBillingResponse(accountID, tier, header)
	if obs := s.responseObserver(); obs != nil {
		obs(accountID, statusCode, header, body)
	}
}

// SetUpstreamErrorObserver installs the fast-abort callback invoked
// synchronously on every observed /v1/messages response with status >= 400.
// The body may be nil when the gate notified on status/headers only.
func (s *SlotKernelService) SetUpstreamErrorObserver(fn func(accountID int64, statusCode int, header http.Header, body []byte)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.upstreamErrorObserverFn = fn
	s.mu.Unlock()
}

func (s *SlotKernelService) upstreamErrorObserver() func(int64, int, http.Header, []byte) {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upstreamErrorObserverFn
}

// SetResponseObserver installs the gateway-side account rate-limit writeback
// callback. It receives every /v1/messages response observed by the telemetry
// gate (crag kernel and M1 slot traffic carry the account marker in the proxy
// userinfo). Callback runs on the gate goroutine and must not block for long.
func (s *SlotKernelService) SetResponseObserver(fn func(accountID int64, statusCode int, header http.Header, body []byte)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.responseObserverFn = fn
	s.mu.Unlock()
}

func (s *SlotKernelService) responseObserver() func(int64, int, http.Header, []byte) {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.responseObserverFn
}
