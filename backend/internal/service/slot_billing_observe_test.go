//go:build unit

package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRecordSlotBillingResponse_FeedsMonitor：HTTP 路径的响应计费观测钩子把
// usage.service_tier 与 anthropic-ratelimit-unified-status 喂进 slotkernel 的
// 计费漂移监控并归属到账号；nil service/account、空 body 都是安全 no-op。
func TestRecordSlotBillingResponse_FeedsMonitor(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, cragForwardSettingsOn)
	acct := newAnthropicOAuthAccountForPartialUsageTest()

	hdr := http.Header{}
	hdr.Set("anthropic-ratelimit-unified-status", "rejected")
	hdr.Set("anthropic-ratelimit-unified-representative-claim", "seven_day")

	// 正常 non-stream Anthropic 响应：非 standard tier → 标记+告警。
	body := []byte(`{"id":"msg_1","type":"message","usage":{"input_tokens":3,"service_tier":"priority"}}`)
	svc.recordSlotBillingResponse(acct, hdr, body)

	snap := svc.slotKernel.BillingSnapshot()
	require.Equal(t, int64(1), snap.ObservedCount)
	require.Equal(t, int64(1), snap.NonStandardCount)
	require.Equal(t, int64(1), snap.AlarmCount)
	require.NotNil(t, snap.LastObservation)
	require.Equal(t, acct.ID, snap.LastObservation.AccountID)
	require.Equal(t, "priority", snap.LastObservation.ServiceTier)
	require.Equal(t, "rejected", snap.LastObservation.UnifiedStatus)
	require.Equal(t, "seven_day", snap.LastObservation.RepresentativeClaim)
	require.NotNil(t, snap.LastAlarm)
	require.Equal(t, []string{"service_tier=priority", "unified-status=rejected"}, snap.LastAlarm.Reasons)

	// 指标计数同步递增。
	m := svc.slotKernel.Metrics()
	require.Equal(t, float64(1), m.Value("billing_observed_total", nil))
	require.Equal(t, float64(1), m.Value("billing_nonstandard_total", nil))
	require.Equal(t, float64(1), m.Value("billing_alarm_total", nil))

	// 标准 tier + allowed 不告警，但观测数增加。
	okHdr := http.Header{}
	okHdr.Set("anthropic-ratelimit-unified-status", "allowed")
	svc.recordSlotBillingResponse(acct, okHdr, []byte(`{"usage":{"service_tier":"standard"}}`))
	snap = svc.slotKernel.BillingSnapshot()
	require.Equal(t, int64(2), snap.ObservedCount)
	require.Equal(t, int64(1), snap.NonStandardCount)
	require.Equal(t, int64(1), snap.AlarmCount)

	// no-op 护栏：空 body、nil account 不改变计数。
	svc.recordSlotBillingResponse(acct, hdr, nil)
	svc.recordSlotBillingResponse(nil, hdr, body)
	svcNil := &GatewayService{}
	svcNil.recordSlotBillingResponse(acct, hdr, body)
	svcNil.recordSlotBillingTier(acct, hdr, "priority")
	require.Equal(t, int64(2), svc.slotKernel.BillingSnapshot().ObservedCount)
}

// TestSlotBillingSniffer_KeepsLastTierFromSSE：流式路径把整条 SSE 收敛为一个 tier 观测。
func TestSlotBillingSniffer_KeepsLastTierFromSSE(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, cragForwardSettingsOn)
	acct := newAnthropicOAuthAccountForPartialUsageTest()

	var sniffer slotBillingSniffer
	sniffer.observe([]byte(`{"type":"message_start","message":{"usage":{"service_tier":"standard"}}}`))
	sniffer.observe([]byte(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`))
	sniffer.observe([]byte(`{"type":"message_delta","usage":{"service_tier":"batch"}}`))
	sniffer.observe([]byte(`{"type":"message_stop"}`))
	require.Equal(t, "batch", sniffer.tier)

	// 流结束后记录一次观测（defer 形态）。
	svc.recordSlotBillingTier(acct, http.Header{}, sniffer.tier)
	snap := svc.slotKernel.BillingSnapshot()
	require.Equal(t, int64(1), snap.ObservedCount)
	require.Equal(t, int64(1), snap.NonStandardCount)
	require.Equal(t, "batch", snap.LastObservation.ServiceTier)
	require.Equal(t, acct.ID, snap.LastObservation.AccountID)

	// 没见到 service_tier 的流：tier 为空 → 只记观测、不算坏。
	var clean slotBillingSniffer
	clean.observe([]byte(`{"type":"message_start","message":{"usage":{"input_tokens":1}}}`))
	require.Equal(t, "", clean.tier)
	svc.recordSlotBillingTier(acct, http.Header{}, clean.tier)
	snap = svc.slotKernel.BillingSnapshot()
	require.Equal(t, int64(2), snap.ObservedCount)
	require.Equal(t, int64(1), snap.NonStandardCount)
}
