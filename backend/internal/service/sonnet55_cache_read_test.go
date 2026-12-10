package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSonnet55CacheReadIsHalfOfStaleDirectoryPrice(t *testing.T) {
	svc := &BillingService{}
	// 远端旧目录：Sonnet 5.5 缓存读仍是 0.20（官方 2026-10-07 已降到 0.10）
	stale := &ModelPricing{
		InputPricePerToken:         2e-6,
		OutputPricePerToken:        10e-6,
		CacheCreationPricePerToken: 2.5e-6,
		CacheReadPricePerToken:     0.2e-6,
	}
	got := svc.applyModelSpecificPricingPolicyEx("claude-sonnet-5-5", stale, false, time.Unix(0, 0))
	require.InDelta(t, 0.1e-6, got.CacheReadPricePerToken, 1e-12)

	// 幂等：已经是 0.10 的不再动
	correct := &ModelPricing{InputPricePerToken: 2e-6, CacheReadPricePerToken: 0.1e-6}
	got2 := svc.applyModelSpecificPricingPolicyEx("claude-sonnet-5-5", correct, false, time.Unix(0, 0))
	require.InDelta(t, 0.1e-6, got2.CacheReadPricePerToken, 1e-12)

	// Sonnet 5（非 5.5）的缓存读官方仍是 0.20，不能被一起改
	sonnet5 := &ModelPricing{InputPricePerToken: 2e-6, CacheReadPricePerToken: 0.2e-6}
	got3 := svc.applyModelSpecificPricingPolicyEx("claude-sonnet-5", sonnet5, false, time.Unix(0, 0))
	require.InDelta(t, 0.2e-6, got3.CacheReadPricePerToken, 1e-12)
}
