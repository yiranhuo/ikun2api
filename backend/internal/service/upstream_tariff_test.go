package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpstreamTariffLookupNormalizesSeparators(t *testing.T) {
	set := newUpstreamTariffSet([]UpstreamTariff{
		{Model: "claude-opus-5.5", InputPerM: 3.6, OutputPerM: 18, CacheReadPerM: 0.18, CacheWritePerM: 4.5},
	}, 0)

	for _, model := range []string{"claude-opus-5.5", "claude-opus-5-5", "Claude-Opus-5-5", " claude_opus_5_5 "} {
		tariff, ok := set.lookup(model)
		require.Truef(t, ok, "model %q should hit the tariff", model)
		require.InDelta(t, 3.6, tariff.InputPerM, 1e-9)
	}
}

// 带日期快照后缀的模型名要能回落到同一行价目。
// 实测 12-10 生产库里有 99 行 claude-opus-4-5-20251101，不剥后缀就整行漏价。
func TestUpstreamTariffLookupStripsDateSnapshot(t *testing.T) {
	set := newUpstreamTariffSet([]UpstreamTariff{
		{Model: "claude-opus-4-5", InputPerM: 4.5, OutputPerM: 22.5, CacheReadPerM: 0.45, CacheWritePerM: 5.625},
	}, 0)

	for _, model := range []string{"claude-opus-4-5-20251101", "claude-opus-4-5", "Claude-Opus-4-5-20251101"} {
		tariff, ok := set.lookup(model)
		require.Truef(t, ok, "model %q should hit the tariff", model)
		require.InDelta(t, 4.5, tariff.InputPerM, 1e-9)
	}

	// 八位数字但不是日期形态的尾巴不应被剥掉（避免误伤 "foo-20250101bar"）
	require.Equal(t, "claude-sonnet-5", normalizeUpstreamTariffModel("claude-sonnet-5-20260101"))
	require.Equal(t, "claude-sonnet-5-1", normalizeUpstreamTariffModel("claude-sonnet-5-1"))
}

func TestUpstreamTariffCalculateUsesAllFourTokenKinds(t *testing.T) {
	tariff := UpstreamTariff{
		Model:          "claude-opus-5-5",
		InputPerM:      3.6,
		OutputPerM:     18,
		CacheReadPerM:  0.18,
		CacheWritePerM: 4.5,
	}
	tokens := UsageTokens{
		InputTokens:         1_000_000,
		OutputTokens:        1_000_000,
		CacheReadTokens:     1_000_000,
		CacheCreationTokens: 1_000_000,
	}
	cost, ok := tariff.Calculate(tokens)
	require.True(t, ok)
	require.InDelta(t, 3.6+18+0.18+4.5, cost, 1e-9)
}

func TestUpstreamTariffCalculateHonoursOneHourCacheWritePrice(t *testing.T) {
	tariff := UpstreamTariff{
		Model:            "claude-opus-5-5",
		InputPerM:        3.6,
		OutputPerM:       18,
		CacheWritePerM:   4.5,
		CacheWrite1hPerM: 7.2,
	}

	hourTokens := UsageTokens{CacheCreationTokens: 1_000_000, CacheCreation1hTokens: 1_000_000}
	cost, ok := tariff.Calculate(hourTokens)
	require.True(t, ok)
	require.InDelta(t, 7.2, cost, 1e-9)

	minuteTokens := UsageTokens{CacheCreationTokens: 1_000_000, CacheCreation5mTokens: 1_000_000}
	cost, ok = tariff.Calculate(minuteTokens)
	require.True(t, ok)
	require.InDelta(t, 4.5, cost, 1e-9)

	// 混合档：60 万 5m + 40 万 1h，聚合字段 100 万。
	// 旧实现把整笔 100 万按 5m 价算（4.5），1h 溢价被吞掉。
	mixed := UsageTokens{
		CacheCreationTokens:   1_000_000,
		CacheCreation5mTokens: 600_000,
		CacheCreation1hTokens: 400_000,
	}
	cost, ok = tariff.Calculate(mixed)
	require.True(t, ok)
	require.InDelta(t, 0.6*4.5+0.4*7.2, cost, 1e-9)
	require.Greater(t, cost, 4.5, "1h 档必须贵于 5m 档，否则退化成压平")

	// 1h 只靠聚合字段得知（5m 分档缺失）时，整笔按 1h 价。
	hourOnly := UsageTokens{CacheCreationTokens: 1_000_000, CacheCreation1hTokens: 1_000_000}
	cost, ok = tariff.Calculate(hourOnly)
	require.True(t, ok)
	require.InDelta(t, 7.2, cost, 1e-9)
}

// 未命中价目必须返回 false，不能返回 (0, true)——否则对账会把「未知」当成
// 「上游免费」，反而制造偏差。
func TestUpstreamTariffCalculateRejectsEmptyTariff(t *testing.T) {
	_, ok := UpstreamTariff{Model: "claude-unknown"}.Calculate(UsageTokens{InputTokens: 1_000_000})
	require.False(t, ok)
}

func TestUpstreamTariffSetMissReturnsFalse(t *testing.T) {
	set := newUpstreamTariffSet(UpstreamDefaultTariffs, 0)
	_, ok := set.lookup("gpt-5.5")
	require.False(t, ok)

	tariff, ok := set.lookup("claude-opus-5-5")
	require.True(t, ok)
	require.InDelta(t, 3.6, tariff.InputPerM, 1e-9)
	require.InDelta(t, 18.0, tariff.OutputPerM, 1e-9)
}

// 内置表必须与 2026-12-10 上游单据一致：上游对我们是账号级九折。
//
// 依据是逐模型「上游金额 ÷ 本方标准计费」= 0.895~0.904（13/14 个模型，
// 总比值 0.9071）。唯一例外 sonnet-5-5（1.0151）错在本方的 cache_write
// 分档，已由 1h 独立价修复，不据此改价目表。
func TestUpstreamDefaultTariffsAreOfficialRatesAtNinetyPercent(t *testing.T) {
	official := map[string][4]float64{
		"claude-opus-5-5":   {4, 20, 0.2, 5},
		"claude-opus-4-8":   {4.5, 22.5, 0.45, 5.625},
		"claude-opus-4-6":   {4.5, 22.5, 0.45, 5.625},
		"claude-sonnet-5-5": {2, 10, 0.14, 2.5},
		"claude-sonnet-5":   {2, 10, 0.2, 2.5},
		"claude-sonnet-4-6": {3, 15, 0.3, 3.75},
		"claude-fable-5":    {10, 50, 0.25, 12.5},
		"claude-fable-5-1":  {10, 50, 0.25, 12.5},
		"claude-fable-5-2":  {8, 40, 0.2, 10},
		"claude-haiku-4-5":  {1, 5, 0.1, 1.25},
	}
	set := newUpstreamTariffSet(UpstreamDefaultTariffs, 0)
	for model, want := range official {
		tariff, ok := set.lookup(model)
		require.Truef(t, ok, "model %q missing from default tariffs", model)
		require.InDeltaf(t, want[0]*0.9, tariff.InputPerM, 1e-9, "%s input", model)
		require.InDeltaf(t, want[1]*0.9, tariff.OutputPerM, 1e-9, "%s output", model)
		require.InDeltaf(t, want[2]*0.9, tariff.CacheReadPerM, 1e-9, "%s cache read", model)
		require.InDeltaf(t, want[3]*0.9, tariff.CacheWritePerM, 1e-9, "%s cache write", model)
	}
}

func TestUpstreamTariffCostSkipsCacheStorageOnlyRequests(t *testing.T) {
	svc := &GatewayService{upstreamTariffs: newUpstreamTariffSet(UpstreamDefaultTariffs, 0)}
	_, ok := svc.upstreamTariffCost(&ForwardResult{Model: "claude-opus-5-5"})
	require.False(t, ok, "empty usage must not produce an upstream cost")
}

func TestUpstreamTariffCostPrefersUpstreamResponseModel(t *testing.T) {
	svc := &GatewayService{upstreamTariffs: newUpstreamTariffSet(UpstreamDefaultTariffs, 0)}
	result := &ForwardResult{
		Model:                 "claude-opus-5-5",
		UpstreamResponseModel: "claude-sonnet-4-6",
		Usage:                 ClaudeUsage{InputTokens: 1_000_000},
	}
	cost, ok := svc.upstreamTariffCost(result)
	require.True(t, ok)
	require.InDelta(t, 2.7, cost, 1e-9, "must price by the model the upstream actually served")
}

func TestBillingUsageIsEmptyCoversAllTokenKinds(t *testing.T) {
	require.True(t, ClaudeUsage{}.BillingUsageIsEmpty())
	require.False(t, ClaudeUsage{InputTokens: 1}.BillingUsageIsEmpty())
	require.False(t, ClaudeUsage{OutputTokens: 1}.BillingUsageIsEmpty())
	require.False(t, ClaudeUsage{CacheReadInputTokens: 1}.BillingUsageIsEmpty())
	require.False(t, ClaudeUsage{CacheCreationInputTokens: 1}.BillingUsageIsEmpty())
	require.False(t, ClaudeUsage{CacheCreation5mTokens: 1}.BillingUsageIsEmpty())
	require.False(t, ClaudeUsage{CacheCreation1hTokens: 1}.BillingUsageIsEmpty())
}
