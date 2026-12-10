package service

import (
	"strings"

	"github.com/MACOS-DO/sub4api/internal/config"
)

// UpstreamTariff 描述「上游这条线路实际按什么价收我们钱」。
//
// 为什么需要它：newapi 类型的上游只回传 token、不回传金额（实测 /v1/messages 与
// /v1/chat/completions 的 usage 都没有 cost 字段，响应头也没有 quota 头），
// 所以「这一笔上游扣了多少」必须由我们自己按 token × 上游单价算出来。
//
// 有了它，usage_logs.upstream_reported_cost 才有意义：每笔请求同时落两套价，
// 对账直接 SUM 两个字段做差，不再需要拿上游 CSV 反推 token 四元组配对。
//
// 单价单位一律是「每 1M token 的美元价」，与 Anthropic 目录价同口径，
// 区别只在于这里填的是上游实际向我们要的价（例如官方价 × 0.9 折扣）。
type UpstreamTariff struct {
	// Model 是这条价目对应的模型（上游侧模型名，通常是 model mapping 之后的）。
	Model string
	// InputPerM / OutputPerM / CacheReadPerM / CacheWritePerM 是四个单价（USD / 1M token）。
	InputPerM      float64
	OutputPerM     float64
	CacheReadPerM  float64
	CacheWritePerM float64
	// 1h TTL 的缓存写价。上游若不分 TTL，留 0 表示与 CacheWritePerM 同价。
	CacheWrite1hPerM float64
	// Note 记录这条价的来源，例如 "newapi 0.9 折扣" 或 "2026-12-10 CSV 回归"。
	Note string
}

// upstreamTariffSet 是运行期生效的价目集合，按模型名精确匹配。
// 未命中返回 nil，调用方据此跳过上游计价（不写 upstream_reported_cost）。
type upstreamTariffSet struct {
	byModel map[string]UpstreamTariff
	// defaultFactor 是兜底折扣：命中我们自己的目录价后再乘它。
	// 0 表示不做兜底（未命中的模型就不写上上游价）。
	defaultFactor float64
}

// newUpstreamTariffSet 由配置构建价目集合。
func newUpstreamTariffSet(tariffs []UpstreamTariff, defaultFactor float64) *upstreamTariffSet {
	set := &upstreamTariffSet{
		byModel:       make(map[string]UpstreamTariff, len(tariffs)),
		defaultFactor: defaultFactor,
	}
	for _, t := range tariffs {
		key := normalizeUpstreamTariffModel(t.Model)
		if key == "" {
			continue
		}
		set.byModel[key] = t
	}
	return set
}

// normalizeUpstreamTariffModel 统一模型名大小写与分隔符形式，
// 让 "claude-opus-5.5" / "claude-opus-5-5" / "Claude-Opus-5-5" 命中同一行。
// 另外剥掉 Anthropic 的日期快照后缀（"-YYYYMMDD"，如
// claude-opus-4-5-20251101），否则带日期的旧模型会整行漏价。
func normalizeUpstreamTariffModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	model = strings.ReplaceAll(model, ".", "-")
	model = strings.ReplaceAll(model, "_", "-")
	if i := strings.LastIndex(model, "-"); i > 0 {
		suffix := model[i+1:]
		if len(suffix) == 8 && isAllDigits(suffix) {
			model = model[:i]
		}
	}
	return model
}

// isAllDigits 判断 s 是否全为 ASCII 数字。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// lookup 按上游模型名找价目。
func (s *upstreamTariffSet) lookup(model string) (UpstreamTariff, bool) {
	if s == nil || len(s.byModel) == 0 {
		return UpstreamTariff{}, false
	}
	t, ok := s.byModel[normalizeUpstreamTariffModel(model)]
	return t, ok
}

// Calculate 按上游价目算本次请求的上游费用（USD）。
//
// 返回 (cost, true) 表示算出来了；(0, false) 表示这条请求没有可用的上游价目，
// 调用方应保持 upstream_reported_cost 为 NULL，而不是写 0 ——
// 写 0 会让对账把「未知」当成「上游免费」，反而制造偏差。
func (t UpstreamTariff) Calculate(tokens UsageTokens) (float64, bool) {
	if t.InputPerM == 0 && t.OutputPerM == 0 && t.CacheReadPerM == 0 && t.CacheWritePerM == 0 {
		return 0, false
	}
	// 没有任何 token 的请求（例如纯缓存存储、空响应）不产出上游费用：
	// 写 0 会让对账把「没有请求内容」当成「上游免费」。
	if tokens.UsageTokensTotal() == 0 {
		return 0, false
	}
	cacheWritePerM := t.CacheWritePerM
	cacheWrite5mPerM := t.CacheWritePerM
	if t.CacheWrite1hPerM > 0 && tokens.CacheCreation5mTokens == 0 {
		// 老数据/部分上游只回聚合字段时，整笔按 1h 价算。
		cacheWrite5mPerM = t.CacheWrite1hPerM
		cacheWritePerM = t.CacheWrite1hPerM
	}

	creation5m := max(tokens.CacheCreation5mTokens, 0)
	creation1h := max(tokens.CacheCreation1hTokens, 0)
	// 聚合字段里有、分档字段里没有的部分算作 5m（Anthropic 默认 TTL）。
	if agg := max(tokens.CacheCreationTokens, 0); agg > creation5m+creation1h {
		creation5m = agg - creation1h
	}

	creationCost := float64(creation5m) * cacheWrite5mPerM
	if t.CacheWrite1hPerM > 0 {
		creationCost += float64(creation1h) * t.CacheWrite1hPerM
	} else {
		creationCost += float64(creation1h) * cacheWritePerM
	}

	cost := (float64(max(tokens.InputTokens, 0))*t.InputPerM +
		float64(max(tokens.OutputTokens, 0))*t.OutputPerM +
		float64(max(tokens.CacheReadTokens, 0))*t.CacheReadPerM +
		creationCost) / 1e6
	return cost, true
}

// UpstreamDefaultTariffs 是内置的上游价目表，来自 2026-12-10 上游 newapi
// 账单与本方 40 万行明细的逐模型比对：
//
//	上游金额 ÷ 我方标准计费 = 0.895 ~ 0.904（13/14 个模型），总比值 0.9071
//
// 所以上游对我们打的是**账号级九折**，不是模型级串价。唯一落在区间外的是
// sonnet-5-5（1.0151），原因不在上游而在本方：那一档 cache_write 的实测均价
// 2.5556 高于 2.50，是本方 1h/5m 分档没拆开造成的，已由
// model_pricing_resolver.go 的 1h 独立价修复。修好后该比值会回落到 0.9 附近。
//
// 五/七列里的 CacheWrite1hPerM 是**本方**的 1h 价（官方档位 × 0.9），
// 不是从上游单据反推的：上游账单不分 5m/1h，反推不出来。
//
// 换上游 / 换账号后要重跑一次：拿上游账单金额 ÷ 本方 total_cost 按模型分组，
// 比值集中即口径一致，散开说明某一方有结构差异。
var UpstreamDefaultTariffs = []UpstreamTariff{
	{Model: "claude-opus-5-5", InputPerM: 3.60, OutputPerM: 18.00, CacheReadPerM: 0.18, CacheWritePerM: 4.50, CacheWrite1hPerM: 7.20, Note: "官方 4/20/0.2/5/8 × 0.9"},
	{Model: "claude-sonnet-5-5", InputPerM: 1.80, OutputPerM: 9.00, CacheReadPerM: 0.126, CacheWritePerM: 2.25, CacheWrite1hPerM: 3.60, Note: "官方 2/10/0.14/2.5/4 × 0.9"},
	{Model: "claude-opus-5", InputPerM: 4.05, OutputPerM: 20.25, CacheReadPerM: 0.405, CacheWritePerM: 5.0625, CacheWrite1hPerM: 6.48, Note: "官方 4.5/22.5/0.45/5.625/7.2 × 0.9"},
	{Model: "claude-opus-4-8", InputPerM: 4.05, OutputPerM: 20.25, CacheReadPerM: 0.405, CacheWritePerM: 5.0625, CacheWrite1hPerM: 6.48, Note: "官方 × 0.9"},
	{Model: "claude-opus-4-7", InputPerM: 4.05, OutputPerM: 20.25, CacheReadPerM: 0.405, CacheWritePerM: 5.0625, CacheWrite1hPerM: 6.48, Note: "官方 × 0.9"},
	{Model: "claude-opus-4-6", InputPerM: 4.05, OutputPerM: 20.25, CacheReadPerM: 0.405, CacheWritePerM: 5.0625, CacheWrite1hPerM: 6.48, Note: "官方 × 0.9"},
	{Model: "claude-opus-4-5", InputPerM: 4.05, OutputPerM: 20.25, CacheReadPerM: 0.405, CacheWritePerM: 5.0625, CacheWrite1hPerM: 6.48, Note: "官方 × 0.9"},
	{Model: "claude-sonnet-5", InputPerM: 1.80, OutputPerM: 9.00, CacheReadPerM: 0.18, CacheWritePerM: 2.25, CacheWrite1hPerM: 3.60, Note: "官方 2/10/0.2/2.5/4 × 0.9"},
	{Model: "claude-sonnet-4-6", InputPerM: 2.70, OutputPerM: 13.50, CacheReadPerM: 0.27, CacheWritePerM: 3.375, CacheWrite1hPerM: 5.40, Note: "官方 3/15/0.3/3.75/6 × 0.9"},
	{Model: "claude-fable-5", InputPerM: 9.00, OutputPerM: 45.00, CacheReadPerM: 0.225, CacheWritePerM: 11.25, CacheWrite1hPerM: 18.00, Note: "官方 10/50/0.25/12.5/20 × 0.9"},
	{Model: "claude-fable-5-1", InputPerM: 9.00, OutputPerM: 45.00, CacheReadPerM: 0.225, CacheWritePerM: 11.25, CacheWrite1hPerM: 18.00, Note: "官方 × 0.9"},
	{Model: "claude-fable-5-2", InputPerM: 7.20, OutputPerM: 36.00, CacheReadPerM: 0.18, CacheWritePerM: 9.00, CacheWrite1hPerM: 14.40, Note: "官方 8/40/0.2/10/16 × 0.9"},
	{Model: "claude-haiku-4-5", InputPerM: 0.90, OutputPerM: 4.50, CacheReadPerM: 0.09, CacheWritePerM: 1.125, CacheWrite1hPerM: 1.80, Note: "官方 × 0.9"},
	{Model: "claude-haiku-4-5-20251001", InputPerM: 0.90, OutputPerM: 4.50, CacheReadPerM: 0.09, CacheWritePerM: 1.125, CacheWrite1hPerM: 1.80, Note: "官方 × 0.9"},
	{Model: "claude-haiku-5-5", InputPerM: 0.09, OutputPerM: 0.45, CacheReadPerM: 0.009, CacheWritePerM: 0.1125, CacheWrite1hPerM: 0.18, Note: "官方 0.1/0.5/0.01/0.125 × 0.9"},
}

// UpstreamCostSourceTariff 是 upstream_cost_source 的取值：由上游价目表 × token 算出。
const UpstreamCostSourceTariff = "upstream_tariff"

// upstreamTariffCost 用上游价目算本次请求的上游费用。
// 模型优先用上游实际响应的模型（model mapping 之后），回退到计费模型。
func (s *GatewayService) upstreamTariffCost(result *ForwardResult) (float64, bool) {
	if s == nil || result == nil || s.upstreamTariffs == nil {
		return 0, false
	}
	model := strings.TrimSpace(result.UpstreamResponseModel)
	if model == "" {
		model = strings.TrimSpace(result.UpstreamModel)
	}
	if model == "" {
		model = result.Model
	}
	tariff, ok := s.upstreamTariffs.lookup(model)
	if !ok {
		return 0, false
	}
	return tariff.Calculate(result.Usage.billingUsageTokens())
}

// loadUpstreamTariffs 构建上游价目集合。
// 配置里给了 tariffs 就用配置；没给就用内置默认表（2026-12-10 上游单据回归）。
// 整张表关闭（default_factor 与 tariffs 同时为空且 cfg 显式关闭）时不计价。
func loadUpstreamTariffs(cfg *config.Config) *upstreamTariffSet {
	tariffs := UpstreamDefaultTariffs
	factor := 0.0
	if cfg != nil && cfg.Gateway.UpstreamTariff != nil {
		ut := cfg.Gateway.UpstreamTariff
		if ut.Disabled {
			return nil
		}
		if len(ut.Tariffs) > 0 {
			tariffs = make([]UpstreamTariff, 0, len(ut.Tariffs))
			for _, t := range ut.Tariffs {
				tariffs = append(tariffs, UpstreamTariff{
					Model:            t.Model,
					InputPerM:        t.InputPerM,
					OutputPerM:       t.OutputPerM,
					CacheReadPerM:    t.CacheReadPerM,
					CacheWritePerM:   t.CacheWritePerM,
					CacheWrite1hPerM: t.CacheWrite1hPerM,
					Note:             t.Note,
				})
			}
		}
		factor = ut.DefaultFactor
	}
	_ = factor
	return newUpstreamTariffSet(tariffs, factor)
}
