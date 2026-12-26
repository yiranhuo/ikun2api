package slotkernel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBillingMonitor_StandardTierAndOKStatusDoNotFlag(t *testing.T) {
	m := NewBillingMonitor()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	h := http.Header{}
	h.Set("anthropic-ratelimit-unified-status", "allowed_warning")
	h.Set("anthropic-ratelimit-unified-representative-claim", "seven_day")
	obs, flagged, alarm := m.Observe(7, "Standard", h)
	require.False(t, flagged)
	require.Nil(t, alarm)
	require.Equal(t, "standard", obs.ServiceTier)
	require.Equal(t, "allowed_warning", obs.UnifiedStatus)
	require.Equal(t, "seven_day", obs.RepresentativeClaim)

	// Missing tier/status is "not observed", not bad.
	_, flagged, alarm = m.Observe(7, "", nil)
	require.False(t, flagged)
	require.Nil(t, alarm)

	snap := m.Snapshot()
	require.Equal(t, int64(2), snap.ObservedCount)
	require.Equal(t, int64(0), snap.NonStandardCount)
	require.Equal(t, int64(0), snap.AlarmCount)
	require.Equal(t, int64(2), snap.ByAccount[7])
	require.Equal(t, 60, snap.CooldownSeconds)
	require.NotNil(t, snap.LastObservation)
	require.Equal(t, int64(7), snap.LastObservation.AccountID)
}

func TestBillingMonitor_BadTierOrStatusFlagsAndAlarmsWithCooldown(t *testing.T) {
	m := NewBillingMonitor()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	// 1) non-standard tier
	obs, flagged, alarm := m.Observe(11, "priority", nil)
	require.True(t, flagged)
	require.NotNil(t, alarm)
	require.Equal(t, []string{"service_tier=priority"}, alarm.Reasons)
	require.Equal(t, int64(1), alarm.NonStandardCount)
	require.Equal(t, "priority", obs.ServiceTier)

	// 2) within cooldown: still flagged, no alarm
	now = now.Add(30 * time.Second)
	h := http.Header{}
	h.Set("anthropic-ratelimit-unified-status", "rejected")
	_, flagged, alarm = m.Observe(12, "standard", h)
	require.True(t, flagged)
	require.Nil(t, alarm, "alarm suppressed inside 60s cooldown")

	// 3) both bad after cooldown: one alarm with two reasons
	now = now.Add(31 * time.Second)
	_, flagged, alarm = m.Observe(11, "batch", h)
	require.True(t, flagged)
	require.NotNil(t, alarm)
	require.Equal(t, []string{"service_tier=batch", "unified-status=rejected"}, alarm.Reasons)
	require.Equal(t, int64(3), alarm.NonStandardCount)
	require.Equal(t, int64(11), alarm.AccountID)

	snap := m.Snapshot()
	require.Equal(t, int64(3), snap.ObservedCount)
	require.Equal(t, int64(3), snap.NonStandardCount)
	require.Equal(t, int64(2), snap.AlarmCount)
	require.Equal(t, int64(2), snap.ByAccount[11])
	require.Equal(t, int64(2), snap.NonStandardByAccount[11])
	require.Equal(t, int64(1), snap.NonStandardByAccount[12])
	require.NotNil(t, snap.LastAlarm)
	require.Equal(t, int64(3), snap.LastAlarm.NonStandardCount)
	// Snapshot must be a copy: mutating it does not affect the monitor.
	snap.LastAlarm.Reasons[0] = "mutated"
	delete(snap.ByAccount, 11)
	again := m.Snapshot()
	require.Equal(t, "service_tier=batch", again.LastAlarm.Reasons[0])
	require.Equal(t, int64(2), again.ByAccount[11])
}

func TestIsBillingUnifiedStatusOK(t *testing.T) {
	require.True(t, IsBillingUnifiedStatusOK("allowed"))
	require.True(t, IsBillingUnifiedStatusOK("allowed_warning"))
	require.False(t, IsBillingUnifiedStatusOK(""))
	require.False(t, IsBillingUnifiedStatusOK("rejected"))
	require.False(t, IsBillingUnifiedStatusOK("allowed_warning_extra"))
}

func TestExtractAnthropicServiceTier(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"non-stream", `{"id":"msg_1","model":"claude-opus-4-5","usage":{"input_tokens":1,"service_tier":"priority"}}`, "priority"},
		{"non-stream standard", `{"usage":{"service_tier":"standard"}}`, "standard"},
		{"message_start", "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"service_tier\":\"standard\"}}}\n\n", "standard"},
		{"stream picks last", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"service_tier\":\"standard\"}}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"service_tier\":\"batch\"}}\n\n", "batch"},
		{"no tier", `{"usage":{"input_tokens":5}}`, ""},
		{"plain text", "ok", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ExtractAnthropicServiceTier([]byte(tc.body)))
		})
	}
}

// TestTelemetryGate_BillingObserverOnPlainAndTunnel 验证两条放行路径上的响应计费观测：
// 明文代理（forwardPlain）与 CONNECT 隧道（serveMITM）都会把 /v1/messages 的响应体
// tier 和 unified-status 头喂给计费监控，且归属到带标记的账号；未标记的代理不产生观测。
func TestTelemetryGate_BillingObserverOnPlainAndTunnel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("anthropic-ratelimit-unified-status", "rejected")
		w.Header().Set("anthropic-ratelimit-unified-representative-claim", "five_hour")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"id":"msg_1","usage":{"service_tier":"priority"}}`))
	}))
	defer upstream.Close()

	settings := DefaultSlotKernelSettings()
	raw := mustJSON(t, settings)
	svc := NewSlotKernelService(NewDefaultSettingsProvider(&fakeSettingStore{raw: raw, rev: 1}), filepath.Join(t.TempDir(), "slots"))
	gate := NewTelemetryGate(*svc.Provider().GetRuntime(context.Background()))
	require.NotNil(t, gate)
	gate.AllowReservedTargets = true // loopback httptest upstreams; C3 guard opt-out for tests
	gate.SetService(svc)
	gateURL, err := gate.Start()
	require.NoError(t, err)
	defer gate.Close(context.Background())
	svc.SetTelemetryGate(gate, gateURL)

	up, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	gp, err := url.Parse(gateURL)
	require.NoError(t, err)

	// 明文代理路径（HTTP absolute URI），带 crag-a77 账号标记。
	proxyURL := *gp
	proxyURL.User = url.UserPassword("crag-a77", "x")
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&proxyURL)}}
	req, err := http.NewRequest("POST", "http://"+up.Host+"/v1/messages", strings.NewReader(`{"model":"claude-opus-4-5"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)

	snap := svc.BillingSnapshot()
	require.Equal(t, int64(1), snap.ObservedCount, "plain-path response must be observed once")
	require.Equal(t, int64(1), snap.NonStandardCount)
	require.Equal(t, int64(1), snap.AlarmCount)
	require.NotNil(t, snap.LastObservation)
	require.Equal(t, int64(77), snap.LastObservation.AccountID)
	require.Equal(t, "priority", snap.LastObservation.ServiceTier)
	require.Equal(t, "rejected", snap.LastObservation.UnifiedStatus)
	require.Equal(t, "five_hour", snap.LastObservation.RepresentativeClaim)

	// 负对照：未标记的代理 URL（旧常驻槽形态）不产生计费观测。
	plain := *gp
	plain.User = nil
	client2 := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&plain)}}
	req2, err := http.NewRequest("POST", "http://"+up.Host+"/v1/messages", strings.NewReader(`{"model":"claude-opus-4-5"}`))
	require.NoError(t, err)
	resp2, err := client2.Do(req2)
	require.NoError(t, err)
	_ = resp2.Body.Close()
	require.Equal(t, int64(1), svc.BillingSnapshot().ObservedCount, "unmarked proxy must not be observed")

	// 指标也跟着走。
	m := svc.Metrics()
	require.Equal(t, float64(1), m.Value("billing_observed_total", nil))
	require.Equal(t, float64(1), m.Value("billing_nonstandard_total", nil))
	require.Equal(t, float64(1), m.Value("billing_alarm_total", nil))
}
