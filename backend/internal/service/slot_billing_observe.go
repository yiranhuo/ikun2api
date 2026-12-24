package service

import (
	"bytes"
	"net/http"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// recordSlotBillingResponse feeds one HTTP-path Anthropic response body into
// the slot kernel's response billing drift monitor (usage.service_tier +
// anthropic-ratelimit-unified-status). Observation only: never alters bytes.
// No-op when the slot kernel is not wired (slotKernel nil) or on empty bodies.
func (s *GatewayService) recordSlotBillingResponse(account *Account, headers http.Header, body []byte) {
	if s == nil || s.slotKernel == nil || account == nil || len(body) == 0 {
		return
	}
	s.slotKernel.ObserveBillingResponse(account.ID, slotkernel.ExtractAnthropicServiceTier(body), headers)
}

// recordSlotBillingTier is the streaming variant: the caller already sniffed
// the last usage.service_tier while streaming (see slotBillingSniffer) and
// records it once the stream ends.
func (s *GatewayService) recordSlotBillingTier(account *Account, headers http.Header, tier string) {
	if s == nil || s.slotKernel == nil || account == nil {
		return
	}
	s.slotKernel.ObserveBillingResponse(account.ID, tier, headers)
}

// slotBillingSniffer keeps the last non-empty usage.service_tier seen in an
// Anthropic SSE stream so one observation is recorded per response instead of
// one per event. The bytes.Contains guard keeps the fast path cheap: most
// content_block_* events never mention service_tier.
type slotBillingSniffer struct {
	tier string
}

func (b *slotBillingSniffer) observe(data []byte) {
	if b == nil || len(data) == 0 || !bytes.Contains(data, []byte("service_tier")) {
		return
	}
	if t := slotkernel.ExtractAnthropicServiceTier(data); t != "" {
		b.tier = t
	}
}
