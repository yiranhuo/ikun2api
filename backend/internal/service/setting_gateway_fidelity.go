package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/gin-gonic/gin"
)

// cachedGatewayFidelitySettings 缓存网关保真度修复配置（进程内缓存，30s TTL）。
// 这份配置在每次 Anthropic 转发前都要读，必须走零锁快路径。
type cachedGatewayFidelitySettings struct {
	settings  GatewayFidelitySettings
	expiresAt int64 // unix nano
}

var gatewayFidelityCache atomic.Value // *cachedGatewayFidelitySettings
var gatewayFidelitySF singleflight.Group

const gatewayFidelityCacheTTL = 30 * time.Second
const gatewayFidelityErrorTTL = 5 * time.Second
const gatewayFidelityDBTimeout = 5 * time.Second

// GetGatewayFidelitySettings 获取网关保真度修复配置
func (s *SettingService) GetGatewayFidelitySettings(ctx context.Context) (*GatewayFidelitySettings, error) {
	value, err := s.settingRepo.GetValue(ctx, SettingKeyGatewayFidelitySettings)
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return DefaultGatewayFidelitySettings(), nil
		}
		return nil, fmt.Errorf("get gateway fidelity settings: %w", err)
	}
	if value == "" {
		return DefaultGatewayFidelitySettings(), nil
	}

	var settings GatewayFidelitySettings
	if err := json.Unmarshal([]byte(value), &settings); err != nil {
		return DefaultGatewayFidelitySettings(), nil
	}
	// 老版本落库的 JSON 可能缺少后加的子开关。缺字段回填默认值，但保留管理员
	// 显式写入的 false（与 rectifier_settings 的处理方式保持一致）。
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &fields); err == nil {
		defaults := DefaultGatewayFidelitySettings()
		if _, ok := fields["enabled"]; !ok {
			settings.Enabled = defaults.Enabled
		}
		if _, ok := fields["entrance_strict"]; !ok {
			settings.EntranceStrict = defaults.EntranceStrict
		}
		if _, ok := fields["tool_max_tokens_floor"]; !ok {
			settings.ToolMaxTokensFloor = defaults.ToolMaxTokensFloor
		}
		if _, ok := fields["tool_max_tokens_floor_value"]; !ok || settings.ToolMaxTokensFloorValue <= 0 {
			settings.ToolMaxTokensFloorValue = defaults.ToolMaxTokensFloorValue
		}
		if _, ok := fields["thinking_binding_gated"]; !ok {
			settings.ThinkingBindingGated = defaults.ThinkingBindingGated
		}
		// 缺字段时不回填的话，Go 零值 false 会覆盖掉 Default 里的 true ——
		// 表现为「代码里默认开、线上读出来却是关」，排查成本极高。
		if _, ok := fields["signature_repair_on_no_binding"]; !ok {
			settings.SignatureRepairOnNoBinding = defaults.SignatureRepairOnNoBinding
		}
		if _, ok := fields["count_tokens_borrow"]; !ok {
			settings.CountTokensBorrow = defaults.CountTokensBorrow
		}
		if _, ok := fields["small_request_effort_cap"]; !ok {
			settings.SmallRequestEffortCap = defaults.SmallRequestEffortCap
		}
		if _, ok := fields["small_request_effort_cap_bytes"]; !ok || settings.SmallRequestEffortCapBytes <= 0 {
			settings.SmallRequestEffortCapBytes = defaults.SmallRequestEffortCapBytes
		}
		if _, ok := fields["body_budget_floor"]; !ok {
			settings.BodyBudgetFloor = defaults.BodyBudgetFloor
		}
		if _, ok := fields["body_budget_floor_value"]; !ok || settings.BodyBudgetFloorValue <= 0 {
			settings.BodyBudgetFloorValue = defaults.BodyBudgetFloorValue
		}
		if _, ok := fields["upstream_stream"]; !ok {
			settings.UpstreamStream = defaults.UpstreamStream
		}
		if _, ok := fields["compaction_emulation"]; !ok {
			settings.CompactionEmulation = defaults.CompactionEmulation
		}
		if _, ok := fields["thinking_binding_emulation"]; !ok {
			settings.ThinkingBindingEmulation = defaults.ThinkingBindingEmulation
		}
		if _, ok := fields["prewarm_emulation"]; !ok {
			settings.PrewarmEmulation = defaults.PrewarmEmulation
		}
		// 这个开关默认 true 且语义是「超时不封号」，老版本落库的 JSON 里没有它。
		// 不回填的话 Go 零值 false 会让线上继续走「一超时就下线 1 分钟」的老路，
		// 也就是这次修的那个 503 放大器。
		if _, ok := fields["stream_timeout_retry_instead_of_unsched"]; !ok {
			settings.StreamTimeoutRetryInsteadOfUnsched = defaults.StreamTimeoutRetryInsteadOfUnsched
		}
	}

	return &settings, nil
}

// SetGatewayFidelitySettings 保存网关保真度修复配置
func (s *SettingService) SetGatewayFidelitySettings(ctx context.Context, settings *GatewayFidelitySettings) error {
	if settings == nil {
		return fmt.Errorf("settings cannot be nil")
	}
	if settings.ToolMaxTokensFloorValue <= 0 {
		settings.ToolMaxTokensFloorValue = DefaultGatewayFidelitySettings().ToolMaxTokensFloorValue
	}
	if settings.BodyBudgetFloorValue <= 0 {
		settings.BodyBudgetFloorValue = DefaultGatewayFidelitySettings().BodyBudgetFloorValue
	}

	data, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal gateway fidelity settings: %w", err)
	}

	if err := s.settingRepo.Set(ctx, SettingKeyGatewayFidelitySettings, string(data)); err != nil {
		return err
	}
	// 面板保存后立刻生效，不能等 30s TTL 自然过期。
	gatewayFidelityCache.Store((*cachedGatewayFidelitySettings)(nil))
	return nil
}

// getGatewayFidelitySettingsCached 读取带进程内缓存的配置。
// DB 错误时回落到默认值并短暂缓存，避免故障期间每个请求都打库。
func (s *SettingService) getGatewayFidelitySettingsCached(ctx context.Context) *GatewayFidelitySettings {
	if cached, ok := gatewayFidelityCache.Load().(*cachedGatewayFidelitySettings); ok && cached != nil {
		if time.Now().UnixNano() < cached.expiresAt {
			settings := cached.settings
			return &settings
		}
	}

	val, _, _ := gatewayFidelitySF.Do("gateway_fidelity", func() (any, error) {
		if cached, ok := gatewayFidelityCache.Load().(*cachedGatewayFidelitySettings); ok && cached != nil {
			if time.Now().UnixNano() < cached.expiresAt {
				settings := cached.settings
				return &settings, nil
			}
		}
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gatewayFidelityDBTimeout)
		defer cancel()
		settings, err := s.GetGatewayFidelitySettings(dbCtx)
		ttl := gatewayFidelityCacheTTL
		if err != nil || settings == nil {
			settings = DefaultGatewayFidelitySettings()
			ttl = gatewayFidelityErrorTTL
		}
		gatewayFidelityCache.Store(&cachedGatewayFidelitySettings{
			settings:  *settings,
			expiresAt: time.Now().Add(ttl).UnixNano(),
		})
		return settings, nil
	})
	if settings, ok := val.(*GatewayFidelitySettings); ok && settings != nil {
		return settings
	}
	return DefaultGatewayFidelitySettings()
}

// gatewayFidelityFlags 是解析后的、可直接在转发路径上使用的开关快照。
type gatewayFidelityFlags struct {
	entranceStrict             bool
	toolMaxTokensFloor         bool
	toolMaxTokensValue         int64
	thinkingBindingGate        bool
	repairOnNoBinding          bool
	bodyBudgetFloor            bool
	bodyBudgetFloorVal         int64
	upstreamStream             bool
	countTokensBorrow          bool
	smallRequestEffortCap      bool
	smallRequestEffortCapBytes int64
	compactionEmulation        bool
	thinkingBindingEmulation   bool
	prewarmEmulation           bool
	streamTimeoutRetry         bool
}

// ResolveGatewayFidelity 解析网关保真度修复开关，并按分组/账号级别做排除判断。
// fail-open：配置读取失败时按默认值（全部开启）处理。
func (s *SettingService) ResolveGatewayFidelity(ctx context.Context, accountID int64, groupID *int64) gatewayFidelityFlags {
	if s == nil {
		return gatewayFidelityFlags{}
	}
	settings := s.getGatewayFidelitySettingsCached(ctx)
	if settings == nil || !settings.Enabled {
		return gatewayFidelityFlags{}
	}
	if containsPositiveInt64(settings.ExcludedAccounts, accountID) {
		return gatewayFidelityFlags{}
	}
	if groupID != nil && containsPositiveInt64(settings.ExcludedGroups, *groupID) {
		return gatewayFidelityFlags{}
	}
	return gatewayFidelityFlags{
		entranceStrict:             settings.EntranceStrict,
		toolMaxTokensFloor:         settings.ToolMaxTokensFloor,
		toolMaxTokensValue:         settings.ToolMaxTokensFloorValue,
		thinkingBindingGate:        settings.ThinkingBindingGated,
		repairOnNoBinding:          settings.SignatureRepairOnNoBinding,
		countTokensBorrow:          settings.CountTokensBorrow,
		smallRequestEffortCap:      settings.SmallRequestEffortCap,
		smallRequestEffortCapBytes: settings.SmallRequestEffortCapBytes,
		bodyBudgetFloor:            settings.BodyBudgetFloor,
		bodyBudgetFloorVal:         settings.BodyBudgetFloorValue,
		upstreamStream:             settings.UpstreamStream,
		compactionEmulation:        settings.CompactionEmulation,
		thinkingBindingEmulation:   settings.ThinkingBindingEmulation,
		prewarmEmulation:           settings.PrewarmEmulation,
		streamTimeoutRetry:         settings.StreamTimeoutRetryInsteadOfUnsched,
	}
}

// IsGatewayThinkingBindingGated 判断是否要求请求显式携带 thinking-binding-controls
// beta 才允许对签名 400 做自动剥离重试。
func (s *SettingService) IsGatewayThinkingBindingGated(ctx context.Context) bool {
	if s == nil {
		return false
	}
	settings := s.getGatewayFidelitySettingsCached(ctx)
	if settings == nil {
		return false
	}
	return settings.Enabled && settings.ThinkingBindingGated
}

// gatewayEmulationFlags 是仿真类开关在转发路径上的快照。
//
// 单独抽出来是因为仿真函数（compaction / thinking-binding / prewarm）的调用点
// 分散在 passthrough、buildUpstreamRequest、count_tokens 三条链路里，而那些
// 函数本身拿不到 SettingService。统一在入口处解析一次、写进 gin.Context，
// 后续调用点只读 ctx，避免每条链路各查一次库。
type gatewayEmulationFlags struct {
	compaction      bool
	thinkingBinding bool
	prewarm         bool
}

const ctxGatewayEmulationFlags = "gateway_emulation_flags"

// ResolveGatewayEmulationFlags 解析仿真开关并按分组/账号排除。
func (s *SettingService) ResolveGatewayEmulationFlags(ctx context.Context, accountID int64, groupID *int64) gatewayEmulationFlags {
	flags := s.ResolveGatewayFidelity(ctx, accountID, groupID)
	return gatewayEmulationFlags{
		compaction:      flags.compactionEmulation,
		thinkingBinding: flags.thinkingBindingEmulation,
		prewarm:         flags.prewarmEmulation,
	}
}

// setGatewayEmulationFlags 把仿真开关快照写进请求上下文。
func setGatewayEmulationFlags(c *gin.Context, flags gatewayEmulationFlags) {
	if c == nil {
		return
	}
	c.Set(ctxGatewayEmulationFlags, flags)
}

// gatewayEmulationEnabled 读取请求上下文里的仿真开关。
//
// 没有写入过快照时返回全开：这条路径（直接调 buildUpstreamRequest 的旧测试、
// 或未经 applyGatewayFidelityRequestRewrites 的分支）必须保持既有行为，
// 缺省关闭会让所有仿真静默失效，比配置错误更难排查。
func gatewayEmulationEnabled(c *gin.Context, pick func(gatewayEmulationFlags) bool) bool {
	if c == nil {
		return true
	}
	raw, ok := c.Get(ctxGatewayEmulationFlags)
	if !ok {
		return true
	}
	flags, ok := raw.(gatewayEmulationFlags)
	if !ok {
		return true
	}
	return pick(flags)
}

// GatewayCompactionEmulationEnabled 压缩仿真是否启用。
func GatewayCompactionEmulationEnabled(c *gin.Context) bool {
	return gatewayEmulationEnabled(c, func(f gatewayEmulationFlags) bool { return f.compaction })
}

// GatewayThinkingBindingEmulationEnabled thinking-binding 仿真是否启用。
func GatewayThinkingBindingEmulationEnabled(c *gin.Context) bool {
	return gatewayEmulationEnabled(c, func(f gatewayEmulationFlags) bool { return f.thinkingBinding })
}

// GatewayPrewarmEmulationEnabled prewarm 仿真是否启用。
func GatewayPrewarmEmulationEnabled(c *gin.Context) bool {
	return gatewayEmulationEnabled(c, func(f gatewayEmulationFlags) bool { return f.prewarm })
}

// IsGatewayStreamTimeoutRetryEnabled 上游响应头超时时是否原地重试同账号
// （而不是把账号临时下线 1 分钟）。
//
// 默认 true：老行为在单可用账号的分组里会把一次上游排队放大成整整一分钟的
// 503 no available accounts —— 43 服务器实测 4 次超时放大 637 条 503。
// 只在配置层显式关掉时才回到「超时即下线」的老路。
func (s *SettingService) IsGatewayStreamTimeoutRetryEnabled(ctx context.Context, accountID int64) bool {
	if s == nil {
		return true
	}
	settings := s.getGatewayFidelitySettingsCached(ctx)
	if settings == nil {
		return true
	}
	if !settings.Enabled {
		// 总开关关掉时不做保真度修复，但「超时不封号」是可用性保护而不是语义
		// 对齐，关掉总开关不应该把 503 放大器放回来。
		return true
	}
	if containsPositiveInt64(settings.ExcludedAccounts, accountID) {
		return true
	}
	return settings.StreamTimeoutRetryInsteadOfUnsched
}
