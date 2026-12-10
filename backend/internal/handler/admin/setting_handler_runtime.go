package admin

import (
	"encoding/hex"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/handler/dto"
	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/service"

	"github.com/gin-gonic/gin"
)

// GetAdminAPIKey 获取管理员 API Key 状态
// GET /api/v1/admin/settings/admin-api-key
func (h *SettingHandler) GetAdminAPIKey(c *gin.Context) {
	if !requireAdminKeyJWT(c) {
		return
	}
	maskedKey, exists, err := h.settingService.GetAdminAPIKeyStatus(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{
		"exists":     exists,
		"masked_key": maskedKey,
	})
}

// RegenerateAdminAPIKey 轮换已存在的旧版管理员 API Key
// POST /api/v1/admin/settings/admin-api-key/regenerate
func (h *SettingHandler) RegenerateAdminAPIKey(c *gin.Context) {
	if !requireAdminKeyJWT(c) {
		return
	}
	_, exists, err := h.settingService.GetAdminAPIKeyStatus(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if !exists {
		response.Error(c, 403, "旧版密钥已停止新建，请创建权限管理密钥")
		return
	}
	key, err := h.settingService.GenerateAdminAPIKey(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{
		"key": key, // 完整 key 只在生成时返回一次
	})
}

// DeleteAdminAPIKey 删除管理员 API Key
// DELETE /api/v1/admin/settings/admin-api-key
func (h *SettingHandler) DeleteAdminAPIKey(c *gin.Context) {
	if !requireAdminKeyJWT(c) {
		return
	}
	if err := h.settingService.DeleteAdminAPIKey(c.Request.Context()); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{"message": "Admin API key deleted"})
}

// GetOverloadCooldownSettings 获取529过载冷却配置
// GET /api/v1/admin/settings/overload-cooldown
func (h *SettingHandler) GetOverloadCooldownSettings(c *gin.Context) {
	settings, err := h.settingService.GetOverloadCooldownSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.OverloadCooldownSettings{
		Enabled:         settings.Enabled,
		CooldownMinutes: settings.CooldownMinutes,
	})
}

// UpdateOverloadCooldownSettingsRequest 更新529过载冷却配置请求
type UpdateOverloadCooldownSettingsRequest struct {
	Enabled         bool `json:"enabled"`
	CooldownMinutes int  `json:"cooldown_minutes"`
}

// UpdateOverloadCooldownSettings 更新529过载冷却配置
// PUT /api/v1/admin/settings/overload-cooldown
func (h *SettingHandler) UpdateOverloadCooldownSettings(c *gin.Context) {
	var req UpdateOverloadCooldownSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	settings := &service.OverloadCooldownSettings{
		Enabled:         req.Enabled,
		CooldownMinutes: req.CooldownMinutes,
	}

	if err := h.settingService.SetOverloadCooldownSettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	updatedSettings, err := h.settingService.GetOverloadCooldownSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.OverloadCooldownSettings{
		Enabled:         updatedSettings.Enabled,
		CooldownMinutes: updatedSettings.CooldownMinutes,
	})
}

// GetRateLimit429CooldownSettings 获取429默认回避配置
// GET /api/v1/admin/settings/rate-limit-429-cooldown
func (h *SettingHandler) GetRateLimit429CooldownSettings(c *gin.Context) {
	settings, err := h.settingService.GetRateLimit429CooldownSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.RateLimit429CooldownSettings{
		Enabled:         settings.Enabled,
		CooldownSeconds: settings.CooldownSeconds,
	})
}

// UpdateRateLimit429CooldownSettingsRequest 更新429默认回避配置请求
type UpdateRateLimit429CooldownSettingsRequest struct {
	Enabled         bool `json:"enabled"`
	CooldownSeconds int  `json:"cooldown_seconds"`
}

// UpdateRateLimit429CooldownSettings 更新429默认回避配置
// PUT /api/v1/admin/settings/rate-limit-429-cooldown
func (h *SettingHandler) UpdateRateLimit429CooldownSettings(c *gin.Context) {
	var req UpdateRateLimit429CooldownSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	settings := &service.RateLimit429CooldownSettings{
		Enabled:         req.Enabled,
		CooldownSeconds: req.CooldownSeconds,
	}

	if err := h.settingService.SetRateLimit429CooldownSettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	updatedSettings, err := h.settingService.GetRateLimit429CooldownSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.RateLimit429CooldownSettings{
		Enabled:         updatedSettings.Enabled,
		CooldownSeconds: updatedSettings.CooldownSeconds,
	})
}

func (h *SettingHandler) GetOpenAIImagesOAuthUnavailableCooldownSettings(c *gin.Context) {
	settings, err := h.settingService.GetOpenAIImagesOAuthUnavailableCooldownSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, dto.OpenAIImagesOAuthUnavailableCooldownSettings{CooldownMinutes: settings.CooldownMinutes})
}

type UpdateOpenAIImagesOAuthUnavailableCooldownSettingsRequest struct {
	CooldownMinutes int `json:"cooldown_minutes"`
}

func (h *SettingHandler) UpdateOpenAIImagesOAuthUnavailableCooldownSettings(c *gin.Context) {
	var req UpdateOpenAIImagesOAuthUnavailableCooldownSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	settings := &service.OpenAIImagesOAuthUnavailableCooldownSettings{CooldownMinutes: req.CooldownMinutes}
	if err := h.settingService.SetOpenAIImagesOAuthUnavailableCooldownSettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	response.Success(c, dto.OpenAIImagesOAuthUnavailableCooldownSettings{CooldownMinutes: settings.CooldownMinutes})
}

// GetPanelRateLimitSettings 获取面板 API 限流配置
// GET /api/v1/admin/settings/panel-rate-limit
func (h *SettingHandler) GetPanelRateLimitSettings(c *gin.Context) {
	settings, err := h.settingService.GetPanelRateLimitSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.PanelRateLimitSettings{
		Enabled:     settings.Enabled,
		UserRPM:     settings.UserRPM,
		HeavyRPM:    settings.HeavyRPM,
		ExemptAdmin: settings.ExemptAdmin,
		PublicIPRPM: settings.PublicIPRPM,
	})
}

// UpdatePanelRateLimitSettingsRequest 更新面板 API 限流配置请求
type UpdatePanelRateLimitSettingsRequest struct {
	Enabled     bool `json:"enabled"`
	UserRPM     int  `json:"user_rpm"`
	HeavyRPM    int  `json:"heavy_rpm"`
	ExemptAdmin bool `json:"exempt_admin"`
	PublicIPRPM int  `json:"public_ip_rpm"`
}

// UpdatePanelRateLimitSettings 更新面板 API 限流配置
// PUT /api/v1/admin/settings/panel-rate-limit
func (h *SettingHandler) UpdatePanelRateLimitSettings(c *gin.Context) {
	var req UpdatePanelRateLimitSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	settings := &service.PanelRateLimitSettings{
		Enabled:     req.Enabled,
		UserRPM:     req.UserRPM,
		HeavyRPM:    req.HeavyRPM,
		ExemptAdmin: req.ExemptAdmin,
		PublicIPRPM: req.PublicIPRPM,
	}

	if err := h.settingService.SetPanelRateLimitSettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	updatedSettings, err := h.settingService.GetPanelRateLimitSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.PanelRateLimitSettings{
		Enabled:     updatedSettings.Enabled,
		UserRPM:     updatedSettings.UserRPM,
		HeavyRPM:    updatedSettings.HeavyRPM,
		ExemptAdmin: updatedSettings.ExemptAdmin,
		PublicIPRPM: updatedSettings.PublicIPRPM,
	})
}

// GetStreamTimeoutSettings 获取流超时处理配置
// GET /api/v1/admin/settings/stream-timeout
func (h *SettingHandler) GetStreamTimeoutSettings(c *gin.Context) {
	settings, err := h.settingService.GetStreamTimeoutSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.StreamTimeoutSettings{
		Enabled:                settings.Enabled,
		Action:                 settings.Action,
		TempUnschedMinutes:     settings.TempUnschedMinutes,
		ThresholdCount:         settings.ThresholdCount,
		ThresholdWindowMinutes: settings.ThresholdWindowMinutes,
	})
}

// GetRectifierSettings 获取请求整流器配置
// GET /api/v1/admin/settings/rectifier
func (h *SettingHandler) GetRectifierSettings(c *gin.Context) {
	settings, err := h.settingService.GetRectifierSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	patterns := settings.APIKeySignaturePatterns
	if patterns == nil {
		patterns = []string{}
	}
	response.Success(c, dto.RectifierSettings{
		Enabled:                  settings.Enabled,
		ThinkingSignatureEnabled: settings.ThinkingSignatureEnabled,
		ThinkingBudgetEnabled:    settings.ThinkingBudgetEnabled,
		APIKeySignatureEnabled:   settings.APIKeySignatureEnabled,
		APIKeySignaturePatterns:  patterns,
	})
}

// UpdateRectifierSettingsRequest 更新整流器配置请求
type UpdateRectifierSettingsRequest struct {
	Enabled                  bool     `json:"enabled"`
	ThinkingSignatureEnabled bool     `json:"thinking_signature_enabled"`
	ThinkingBudgetEnabled    bool     `json:"thinking_budget_enabled"`
	APIKeySignatureEnabled   bool     `json:"apikey_signature_enabled"`
	APIKeySignaturePatterns  []string `json:"apikey_signature_patterns"`
}

// UpdateRectifierSettings 更新请求整流器配置
// PUT /api/v1/admin/settings/rectifier
func (h *SettingHandler) UpdateRectifierSettings(c *gin.Context) {
	var req UpdateRectifierSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	// 校验并清理自定义匹配关键词
	const maxPatterns = 50
	const maxPatternLen = 500
	if len(req.APIKeySignaturePatterns) > maxPatterns {
		response.BadRequest(c, "Too many signature patterns (max 50)")
		return
	}
	var cleanedPatterns []string
	for _, p := range req.APIKeySignaturePatterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if len(p) > maxPatternLen {
			response.BadRequest(c, "Signature pattern too long (max 500 characters)")
			return
		}
		cleanedPatterns = append(cleanedPatterns, p)
	}

	settings := &service.RectifierSettings{
		Enabled:                  req.Enabled,
		ThinkingSignatureEnabled: req.ThinkingSignatureEnabled,
		ThinkingBudgetEnabled:    req.ThinkingBudgetEnabled,
		APIKeySignatureEnabled:   req.APIKeySignatureEnabled,
		APIKeySignaturePatterns:  cleanedPatterns,
	}

	if err := h.settingService.SetRectifierSettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	// 重新获取设置返回
	updatedSettings, err := h.settingService.GetRectifierSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	updatedPatterns := updatedSettings.APIKeySignaturePatterns
	if updatedPatterns == nil {
		updatedPatterns = []string{}
	}
	response.Success(c, dto.RectifierSettings{
		Enabled:                  updatedSettings.Enabled,
		ThinkingSignatureEnabled: updatedSettings.ThinkingSignatureEnabled,
		ThinkingBudgetEnabled:    updatedSettings.ThinkingBudgetEnabled,
		APIKeySignatureEnabled:   updatedSettings.APIKeySignatureEnabled,
		APIKeySignaturePatterns:  updatedPatterns,
	})
}

// GetGatewayFidelitySettings 获取网关保真度修复配置
// GET /api/v1/admin/settings/gateway-fidelity
func (h *SettingHandler) GetGatewayFidelitySettings(c *gin.Context) {
	settings, err := h.settingService.GetGatewayFidelitySettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gatewayFidelityDTO(settings))
}

// UpdateGatewayFidelitySettingsRequest 更新网关保真度修复配置请求
type UpdateGatewayFidelitySettingsRequest struct {
	Enabled                    bool    `json:"enabled"`
	EntranceStrict             bool    `json:"entrance_strict"`
	ToolMaxTokensFloor         bool    `json:"tool_max_tokens_floor"`
	ToolMaxTokensFloorValue    int64   `json:"tool_max_tokens_floor_value"`
	ThinkingBindingGated       bool    `json:"thinking_binding_gated"`
	SignatureRepairOnNoBinding bool    `json:"signature_repair_on_no_binding"`
	BodyBudgetFloor            bool    `json:"body_budget_floor"`
	BodyBudgetFloorValue       int64   `json:"body_budget_floor_value"`
	UpstreamStream             bool    `json:"upstream_stream"`
	ExcludedGroups             []int64 `json:"excluded_groups"`
	ExcludedAccounts           []int64 `json:"excluded_accounts"`
	CountTokensBorrow          bool    `json:"count_tokens_borrow"`
	SmallRequestEffortCap      bool    `json:"small_request_effort_cap"`
	SmallRequestEffortCapBytes int64   `json:"small_request_effort_cap_bytes"`
	CompactionEmulation        bool    `json:"compaction_emulation"`
	ThinkingBindingEmulation   bool    `json:"thinking_binding_emulation"`
	PrewarmEmulation           bool    `json:"prewarm_emulation"`
	// StreamTimeoutRetry 上游响应头超时后重试当前请求，而不是把账号临时下线。
	// 指针类型：缺省（老客户端/老 curl 脚本）时保留库里已有值，不把线上开关悄悄关掉。
	StreamTimeoutRetry *bool `json:"stream_timeout_retry_instead_of_unsched"`
}

// UpdateGatewayFidelitySettings 更新网关保真度修复配置
// PUT /api/v1/admin/settings/gateway-fidelity
func (h *SettingHandler) UpdateGatewayFidelitySettings(c *gin.Context) {
	var req UpdateGatewayFidelitySettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	const minFloor = 256
	const maxFloor = 128000
	floor := req.ToolMaxTokensFloorValue
	if floor == 0 {
		floor = service.DefaultGatewayFidelitySettings().ToolMaxTokensFloorValue
	}
	if floor < minFloor || floor > maxFloor {
		response.BadRequest(c, "tool_max_tokens_floor_value must be between 256 and 128000")
		return
	}
	if len(req.ExcludedGroups) > 200 || len(req.ExcludedAccounts) > 500 {
		response.BadRequest(c, "too many excluded groups or accounts")
		return
	}
	const minBodyFloor = 64
	const maxBodyFloor = 128000
	bodyFloor := req.BodyBudgetFloorValue
	if bodyFloor == 0 {
		bodyFloor = service.DefaultGatewayFidelitySettings().BodyBudgetFloorValue
	}
	if bodyFloor < minBodyFloor || bodyFloor > maxBodyFloor {
		response.BadRequest(c, "body_budget_floor_value must be between 64 and 128000")
		return
	}

	settings := &service.GatewayFidelitySettings{
		Enabled:                    req.Enabled,
		EntranceStrict:             req.EntranceStrict,
		ToolMaxTokensFloor:         req.ToolMaxTokensFloor,
		ToolMaxTokensFloorValue:    floor,
		ThinkingBindingGated:       req.ThinkingBindingGated,
		SignatureRepairOnNoBinding: req.SignatureRepairOnNoBinding,
		CountTokensBorrow:          req.CountTokensBorrow,
		SmallRequestEffortCap:      req.SmallRequestEffortCap,
		SmallRequestEffortCapBytes: req.SmallRequestEffortCapBytes,
		CompactionEmulation:        req.CompactionEmulation,
		ThinkingBindingEmulation:   req.ThinkingBindingEmulation,
		PrewarmEmulation:           req.PrewarmEmulation,
		BodyBudgetFloor:            req.BodyBudgetFloor,
		BodyBudgetFloorValue:       bodyFloor,
		UpstreamStream:             req.UpstreamStream,
		StreamTimeoutRetryInsteadOfUnsched: resolveOptionalBool(req.StreamTimeoutRetry,
			service.DefaultGatewayFidelitySettings().StreamTimeoutRetryInsteadOfUnsched),
		ExcludedGroups:   dedupePositiveIDs(req.ExcludedGroups),
		ExcludedAccounts: dedupePositiveIDs(req.ExcludedAccounts),
	}
	if err := h.settingService.SetGatewayFidelitySettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	updated, err := h.settingService.GetGatewayFidelitySettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gatewayFidelityDTO(updated))
}

func gatewayFidelityDTO(settings *service.GatewayFidelitySettings) dto.GatewayFidelitySettings {
	if settings == nil {
		settings = service.DefaultGatewayFidelitySettings()
	}
	groups := settings.ExcludedGroups
	if groups == nil {
		groups = []int64{}
	}
	accounts := settings.ExcludedAccounts
	if accounts == nil {
		accounts = []int64{}
	}
	return dto.GatewayFidelitySettings{
		Enabled:                            settings.Enabled,
		EntranceStrict:                     settings.EntranceStrict,
		ToolMaxTokensFloor:                 settings.ToolMaxTokensFloor,
		ToolMaxTokensFloorValue:            settings.ToolMaxTokensFloorValue,
		ThinkingBindingGated:               settings.ThinkingBindingGated,
		SignatureRepairOnNoBinding:         settings.SignatureRepairOnNoBinding,
		CountTokensBorrow:                  settings.CountTokensBorrow,
		SmallRequestEffortCap:              settings.SmallRequestEffortCap,
		SmallRequestEffortCapBytes:         settings.SmallRequestEffortCapBytes,
		CompactionEmulation:                settings.CompactionEmulation,
		ThinkingBindingEmulation:           settings.ThinkingBindingEmulation,
		PrewarmEmulation:                   settings.PrewarmEmulation,
		BodyBudgetFloor:                    settings.BodyBudgetFloor,
		BodyBudgetFloorValue:               settings.BodyBudgetFloorValue,
		UpstreamStream:                     settings.UpstreamStream,
		StreamTimeoutRetryInsteadOfUnsched: settings.StreamTimeoutRetryInsteadOfUnsched,
		ExcludedGroups:                     groups,
		ExcludedAccounts:                   accounts,
	}
}

// resolveOptionalBool 把可选的布尔开关落成具体值：请求里没带就用 fallback。
func resolveOptionalBool(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func dedupePositiveIDs(values []int64) []int64 {
	if len(values) == 0 {
		return []int64{}
	}
	seen := make(map[int64]struct{}, len(values))
	result := make([]int64, 0, len(values))
	for _, v := range values {
		if v <= 0 {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		result = append(result, v)
	}
	return result
}

// GetBetaPolicySettings 获取 Beta 策略配置
// GET /api/v1/admin/settings/beta-policy
func (h *SettingHandler) GetBetaPolicySettings(c *gin.Context) {
	settings, err := h.settingService.GetBetaPolicySettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	rules := make([]dto.BetaPolicyRule, len(settings.Rules))
	for i, r := range settings.Rules {
		rules[i] = dto.BetaPolicyRule(r)
	}
	response.Success(c, dto.BetaPolicySettings{Rules: rules})
}

// UpdateBetaPolicySettingsRequest 更新 Beta 策略配置请求
type UpdateBetaPolicySettingsRequest struct {
	Rules []dto.BetaPolicyRule `json:"rules"`
}

// UpdateBetaPolicySettings 更新 Beta 策略配置
// PUT /api/v1/admin/settings/beta-policy
func (h *SettingHandler) UpdateBetaPolicySettings(c *gin.Context) {
	var req UpdateBetaPolicySettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	rules := make([]service.BetaPolicyRule, len(req.Rules))
	for i, r := range req.Rules {
		rules[i] = service.BetaPolicyRule(r)
	}

	settings := &service.BetaPolicySettings{Rules: rules}
	if err := h.settingService.SetBetaPolicySettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	// Re-fetch to return updated settings
	updated, err := h.settingService.GetBetaPolicySettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	outRules := make([]dto.BetaPolicyRule, len(updated.Rules))
	for i, r := range updated.Rules {
		outRules[i] = dto.BetaPolicyRule(r)
	}
	response.Success(c, dto.BetaPolicySettings{Rules: outRules})
}

// UpdateStreamTimeoutSettingsRequest 更新流超时配置请求
type UpdateStreamTimeoutSettingsRequest struct {
	Enabled                bool   `json:"enabled"`
	Action                 string `json:"action"`
	TempUnschedMinutes     int    `json:"temp_unsched_minutes"`
	ThresholdCount         int    `json:"threshold_count"`
	ThresholdWindowMinutes int    `json:"threshold_window_minutes"`
}

// UpdateStreamTimeoutSettings 更新流超时处理配置
// PUT /api/v1/admin/settings/stream-timeout
func (h *SettingHandler) UpdateStreamTimeoutSettings(c *gin.Context) {
	var req UpdateStreamTimeoutSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	settings := &service.StreamTimeoutSettings{
		Enabled:                req.Enabled,
		Action:                 req.Action,
		TempUnschedMinutes:     req.TempUnschedMinutes,
		ThresholdCount:         req.ThresholdCount,
		ThresholdWindowMinutes: req.ThresholdWindowMinutes,
	}

	if err := h.settingService.SetStreamTimeoutSettings(c.Request.Context(), settings); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	// 重新获取设置返回
	updatedSettings, err := h.settingService.GetStreamTimeoutSettings(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.StreamTimeoutSettings{
		Enabled:                updatedSettings.Enabled,
		Action:                 updatedSettings.Action,
		TempUnschedMinutes:     updatedSettings.TempUnschedMinutes,
		ThresholdCount:         updatedSettings.ThresholdCount,
		ThresholdWindowMinutes: updatedSettings.ThresholdWindowMinutes,
	})
}

// GetWebSearchEmulationConfig 获取 Web Search 模拟配置
// GET /api/v1/admin/settings/web-search-emulation
func (h *SettingHandler) GetWebSearchEmulationConfig(c *gin.Context) {
	cfg, err := h.settingService.GetWebSearchEmulationConfig(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, service.PopulateWebSearchUsage(c.Request.Context(), cfg))
}

// UpdateWebSearchEmulationConfig 更新 Web Search 模拟配置
// PUT /api/v1/admin/settings/web-search-emulation
func (h *SettingHandler) UpdateWebSearchEmulationConfig(c *gin.Context) {
	var cfg service.WebSearchEmulationConfig
	if err := c.ShouldBindJSON(&cfg); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	if err := h.settingService.SaveWebSearchEmulationConfig(c.Request.Context(), &cfg); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// Re-read (with sanitized api keys) to return current state
	updated, err := h.settingService.GetWebSearchEmulationConfig(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, service.PopulateWebSearchUsage(c.Request.Context(), updated))
}

// ResetWebSearchUsage 重置指定 provider 的配额用量
// POST /api/v1/admin/settings/web-search-emulation/reset-usage
func (h *SettingHandler) ResetWebSearchUsage(c *gin.Context) {
	var req struct {
		ProviderType string `json:"provider_type"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if req.ProviderType == "" {
		response.BadRequest(c, "provider_type is required")
		return
	}
	if err := service.ResetWebSearchUsage(c.Request.Context(), req.ProviderType); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, nil)
}

// TestWebSearchEmulation 测试 Web Search 搜索
// POST /api/v1/admin/settings/web-search-emulation/test
func (h *SettingHandler) TestWebSearchEmulation(c *gin.Context) {
	var req struct {
		Query string `json:"query"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Query) == "" {
		req.Query = "搜索今年世界大事件"
	}

	result, err := service.TestWebSearch(c.Request.Context(), req.Query)
	if err != nil {
		// Like the SMTP test, return the cause so the admin can fix the provider config.
		response.BadRequest(c, "Web search test failed: "+err.Error())
		return
	}
	response.Success(c, result)
}

// GetThinkingSignatureEngine 获取主动换签引擎配置
// GET /api/v1/admin/settings/thinking-signature
func (h *SettingHandler) GetThinkingSignatureEngine(c *gin.Context) {
	settings := h.settingService.GetThinkingSignatureEngineSettings(c.Request.Context())
	response.Success(c, thinkingSignatureDTO(settings))
}

// UpdateThinkingSignatureEngineRequest 更新主动换签引擎配置请求。
// secret 留空表示「保持原值不变」，避免面板每次保存都把密钥清掉。
type UpdateThinkingSignatureEngineRequest struct {
	Enabled             *bool   `json:"enabled"`
	Mode                *string `json:"mode"`
	Secret              *string `json:"secret"`
	ResetSecret         bool    `json:"reset_secret"`
	RejectUnknown       *bool   `json:"reject_unknown"`
	KeepUpstreamMapping *bool   `json:"keep_upstream_mapping"`
	MappingTTLSeconds   *int    `json:"mapping_ttl_seconds"`
	// AllGroups 是否对全部分组生效。不传 = 保持原值不变。
	// 这是「全开」的唯一开关：group_ids 留空不再意味着全开。
	AllGroups *bool `json:"all_groups"`
	// GroupIDs 换签生效的分组白名单，仅在 all_groups=false 时有效。
	// 传空数组 = 清空白名单（结果是不对任何分组换签）；
	// 不传该字段 = 保持原值不变。用指针区分这两种意图。
	GroupIDs *[]int64 `json:"group_ids"`
	// BindThinkingContent 换签时是否把思考正文摘要绑进映射并在回放时校验。
	// 不传 = 保持原值不变。
	BindThinkingContent *bool `json:"bind_thinking_content"`
}

// UpdateThinkingSignatureEngine 更新主动换签引擎配置
// PUT /api/v1/admin/settings/thinking-signature
func (h *SettingHandler) UpdateThinkingSignatureEngine(c *gin.Context) {
	var req UpdateThinkingSignatureEngineRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	current := h.settingService.GetThinkingSignatureEngineSettings(c.Request.Context())
	next := current
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	if req.Mode != nil {
		mode := service.ThinkingSignatureMode(strings.TrimSpace(*req.Mode))
		if mode != service.ThinkingSignatureModeRewrite {
			mode = service.ThinkingSignatureModePassthrough
		}
		next.Mode = mode
	}
	if req.Secret != nil && strings.TrimSpace(*req.Secret) != "" {
		secret := strings.TrimSpace(*req.Secret)
		// 允许用户只粘贴 64 位 hex；长度不对会被引擎当无效值丢弃并现生成一把，
		// 那样静默失败很难查，所以这里直接拒掉。
		if len(secret) != 64 {
			response.BadRequest(c, "secret must be 64 hex characters (32 bytes)")
			return
		}
		if _, err := hex.DecodeString(secret); err != nil {
			response.BadRequest(c, "secret must be valid hex")
			return
		}
		next.Secret = secret
	}
	if req.RejectUnknown != nil {
		next.RejectUnknown = *req.RejectUnknown
	}
	if req.KeepUpstreamMapping != nil {
		next.KeepUpstreamMapping = *req.KeepUpstreamMapping
	}
	if req.AllGroups != nil {
		next.AllGroups = *req.AllGroups
	}
	if req.GroupIDs != nil {
		next.GroupIDs = append([]int64(nil), (*req.GroupIDs)...)
	} else if req.GroupIDs == nil && req.AllGroups == nil && next.AllGroups && len(next.GroupIDs) == 0 {
		// 老前端只提交 enabled / group_ids / bind_thinking_content，从不提交
		// all_groups。库里若是「缺 all_groups 字段 + 名单为空」的老配置，读回来
		// 会被兼容逻辑解释成 AllGroups=true 且名单为空。
		// 若某次保存既不提交 group_ids 也不提交 all_groups，写回时必须把
		// all_groups 落成 true，否则 json 里会缺这个字段，读回来又走老配置兼容
		// 分支——配置永远在「真值」与「回填值」之间漂移。显式落盘一次即可定型。
		next.AllGroups = true
	}
	if req.BindThinkingContent != nil {
		next.BindThinkingContent = *req.BindThinkingContent
	}
	if req.MappingTTLSeconds != nil && *req.MappingTTLSeconds > 0 {
		next.MappingTTLSeconds = *req.MappingTTLSeconds
	}
	if req.ResetSecret {
		next.Secret = ""
	}

	if err := h.settingService.SetThinkingSignatureEngineSettings(c.Request.Context(), next); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	updated := h.settingService.GetThinkingSignatureEngineSettings(c.Request.Context())
	response.Success(c, thinkingSignatureDTO(updated))
}

// thinkingSignatureDTO 组装返回体。密钥本身不回传，只回「有没有配 + 指纹」。
func thinkingSignatureDTO(settings service.ThinkingSignatureEngineSettings) map[string]any {
	hasSecret := strings.TrimSpace(settings.Secret) != ""
	mode := string(settings.Mode)
	if mode == "" {
		mode = string(service.ThinkingSignatureModePassthrough)
	}
	return map[string]any{
		"enabled":               settings.Enabled,
		"mode":                  mode,
		"has_secret":            hasSecret,
		"reject_unknown":        settings.RejectUnknown,
		"keep_upstream_mapping": settings.KeepUpstreamMapping,
		"mapping_ttl_seconds":   settings.MappingTTLSeconds,
		// nil 时统一回空数组，前端不用为 null 单独写分支。
		"bind_thinking_content": settings.BindThinkingContent,
		"all_groups":            settings.AllGroups,
		"group_ids":             thinkingSignatureGroupIDsDTO(settings.GroupIDs),
	}
}

// thinkingSignatureGroupIDsDTO 把内部切片转成永远非 nil 的数组，避免前端
// 拿到 null 后 v-for 报错。
func thinkingSignatureGroupIDsDTO(ids []int64) []int64 {
	if len(ids) == 0 {
		return []int64{}
	}
	return append([]int64(nil), ids...)
}
