package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/cragkernel"
	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/tidwall/gjson"

	"github.com/gin-gonic/gin"
)

// 重试相关常量
const (
	// 最大尝试次数（包含首次请求）。过多重试会导致请求堆积与资源耗尽。
	maxRetryAttempts = 5

	// 指数退避：第 N 次失败后的等待 = retryBaseDelay * 2^(N-1)，并且上限为 retryMaxDelay。
	retryBaseDelay = 300 * time.Millisecond
	retryMaxDelay  = 3 * time.Second

	// 最大重试耗时（包含请求本身耗时 + 退避等待时间）。
	// 用于防止极端情况下 goroutine 长时间堆积导致资源耗尽。
	maxRetryElapsed = 10 * time.Second
)

func (s *GatewayService) shouldRetryUpstreamError(account *Account, statusCode int) bool {
	// Claude OAuth 权限拒绝不可在同一凭据上重复投递。
	if IsClaudeOAuthSchedulingAccount(account) {
		return false
	}
	// OAuth/Setup Token 账号：仅 403 重试
	if account.IsOAuth() {
		return statusCode == 403
	}

	// API Key 账号：未配置的错误码重试
	return !account.ShouldHandleErrorCode(statusCode)
}

// shouldFailoverUpstreamError determines whether an upstream error should trigger account failover.
func (s *GatewayService) shouldFailoverUpstreamError(statusCode int) bool {
	switch statusCode {
	case 401, 403, 429, 529:
		return true
	default:
		return statusCode >= 500
	}
}

// rotatedClaudeCredential 只返回请求发出后已经更新且可用的凭据，最多重试一次。
func (s *GatewayService) rotatedClaudeCredential(ctx context.Context, account *Account, rejectedToken string) *Account {
	if account == nil || account.Platform != PlatformAnthropic || account.Type != AccountTypeOAuth ||
		s.accountRepo == nil || rejectedToken == "" || ctx.Err() != nil {
		return nil
	}
	latest, err := s.accountRepo.GetByID(ctx, account.ID)
	if err != nil {
		slog.Warn("claude_oauth_401_reload_failed", "account_id", account.ID, "error", err)
		return nil
	}
	if latest == nil || latest.ID != account.ID || latest.Platform != PlatformAnthropic || latest.Type != AccountTypeOAuth ||
		!latest.IsSchedulable() || !sameClaudeWebProxy(latest.ProxyID, account.ProxyID) || !claudeAccessTokenUsable(latest) {
		return nil
	}
	token := strings.TrimSpace(latest.GetCredential("access_token"))
	if token == "" || token == rejectedToken {
		return nil
	}
	if p := s.claudeTokenProvider; p != nil && p.tokenCache != nil {
		if err := p.tokenCache.DeleteAccessToken(ctx, ClaudeTokenCacheKey(latest)); err != nil {
			slog.Warn("claude_oauth_401_invalidate_cache_failed", "account_id", account.ID, "error", err)
		}
	}
	slog.Info("claude_oauth_rotated_token_retry", "account_id", account.ID)
	return latest
}

func retryBackoffDelay(attempt int) time.Duration {
	// attempt 从 1 开始，表示第 attempt 次请求刚失败，需要等待后进行第 attempt+1 次请求。
	if attempt <= 0 {
		return retryBaseDelay
	}
	delay := retryBaseDelay * time.Duration(1<<(attempt-1))
	if delay > retryMaxDelay {
		return retryMaxDelay
	}
	return delay
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *GatewayService) isModelSupportedForAnthropicForward(ctx context.Context, account *Account, model string) bool {
	if account.Platform != PlatformAnthropic || strings.TrimSpace(model) == "" {
		return account.AllowsConfiguredModel(model)
	}
	if s.isModelSupportedByAccount(account, model) {
		return true
	}
	// 渠道若已把别名改成账号明确授权的同一目标，仍沿用这条账号映射。
	if account.Type != AccountTypeAPIKey && account.Type != AccountTypeServiceAccount {
		return false
	}
	source := gatewaySchedulingModelFromContext(ctx)
	if source == "" || !s.isModelSupportedByAccount(account, source) {
		return false
	}
	target, matched := account.ResolveMappedModel(source)
	return matched && target == model && account.GetMappedModel(model) == target
}

// Forward 转发请求到Claude API
// rejectGeminiAccountOnAnthropicChain 拦截 Gemini 账号进入 Anthropic 协议转发链：
// 该链按 Anthropic 上游拼地址（Gemini API Key 账号无 base_url 时回落
// api.anthropic.com）并按 Anthropic 方式携带凭据，Gemini 凭据会被发往错误的主机。
// Gemini 账号必须经 GeminiMessagesCompatService 转换。
func rejectGeminiAccountOnAnthropicChain(account *Account) error {
	if account != nil && account.Platform == PlatformGemini {
		return fmt.Errorf("account %d is a gemini account and cannot be forwarded through the anthropic protocol chain", account.ID)
	}
	return nil
}

func (s *GatewayService) Forward(ctx context.Context, c *gin.Context, account *Account, parsed *ParsedRequest) (result *ForwardResult, err error) {
	if err := CheckAccountContentModeration(ctx, c, account); err != nil {
		return nil, err
	}

	startTime := time.Now()
	if parsed == nil {
		return nil, fmt.Errorf("parse request: empty request")
	}
	if err := rejectGeminiAccountOnAnthropicChain(account); err != nil {
		return nil, err
	}
	if account != nil && !s.isModelSupportedForAnthropicForward(ctx, account, parsed.Model) {
		if account.IsClaudeWeb() {
			return nil, claudeWebResponseError(c, http.StatusForbidden, errors.New("account model allowlist rejected request"))
		}
		c.JSON(http.StatusForbidden, gin.H{"type": "error", "error": gin.H{"type": "permission_error", "message": "该账号的模型白名单不允许此模型"}})
		return nil, fmt.Errorf("account model allowlist rejected request")
	}
	if !claudeWebAccountMatchesBinding(ctx, account) {
		if b, _ := ctx.Value(claudeWebBindingKey{}).(*claudeWebBinding); b != nil && b.ReplaceAccount {
			return nil, claudeWebResponseError(c, http.StatusServiceUnavailable, errClaudeWebAccountUnavailable)
		}
		return nil, claudeWebResponseError(c, http.StatusConflict, errors.New("这个 Web 会话需要由原账号继续"))
	}
	if account.IsClaudeWeb() {
		if s.settingService == nil || s.settingService.claudeWeb == nil {
			return nil, claudeWebResponseError(c, http.StatusServiceUnavailable, ErrClaudeWebDisabled)
		}
		return s.settingService.claudeWeb.forward(ctx, c, account, parsed, false)
	}
	// 在账号身份重写前提取客户端会话，仅用于本地鉴权后的遥测关联。
	telemetryClientSession := ""
	if identity := ParseMetadataUserID(parsed.MetadataUserID); identity != nil {
		telemetryClientSession = identity.SessionID
	}
	// native 透传判定（最先算：保真度改写、仿真、mimic、各类 body 过滤器全部按它门控）。
	// 命中后整条链路只做模型映射与账号级配置，其余 body/header 改写一律跳过。
	nativePass := NativeClaudePassthroughEnabled(ctx, c, account, parsed, parsed.Body.Bytes(), s.settingService != nil && s.settingService.IsNativeClaudeCodePassthroughEnabled(ctx))
	if c != nil {
		c.Set(string(ctxkey.NativeClaudePassthrough), nativePass)
	}

	// M2 槽内核：设置启用 + 账号允许 + 请求语义兼容 → 用真 CC 进程服务（槽路径）；
	// 否则（未启用 / 不兼容 / 无容量且允许回退）继续走下面的 HTTP 路径。
	if s.slotKernel != nil {
		if handled, slotRes, slotErr := s.trySlotForward(ctx, c, account, parsed); handled {
			return slotRes, slotErr
		}
	}

	// API-key mappings and OAuth native IDs are resolved before mimicry.
	validationModel := parsed.Model
	if account != nil {
		if account.IsBedrock() {
			if resolved, ok := ResolveBedrockModelID(account, validationModel); ok {
				validationModel = resolved
			}
		} else if account.Type == AccountTypeAPIKey {
			validationModel = account.GetMappedModel(validationModel)
		}
	}
	if account != nil && account.Platform == PlatformAnthropic {
		if err := validateClaude55Request(parsed.Body.Bytes(), validationModel); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"type": "error", "error": gin.H{"type": "invalid_request_error", "message": err.Error()}})
			return nil, err
		}
	}
	// 网关保真度修复：严格入口（缺 beta 的 context_management 直接 400）与
	// 工具请求 max_tokens 抬底。放在 passthrough / 兼容链路之前，两条路都生效。
	if !nativePass {
		if handled := s.applyGatewayFidelityRequestRewrites(ctx, c, account, parsed); handled {
			return nil, fmt.Errorf("gateway fidelity entrance rejected request")
		}
	}
	// Anthropic Fast is requested with speed=fast rather than OpenAI's
	// service_tier. Attach it at this shared boundary so passthrough, OAuth and
	// partial-stream results all use the same billing and usage-log path.
	defer func() {
		if result != nil {
			if tier := anthropicSpeedServiceTier(account, parsed.Speed, anthropicSpeedModel(parsed, result)); tier != nil {
				result.ServiceTier = tier
			}
		}
	}()
	beginUpstreamResponseModelObservation(c)

	// Web Search 模拟：纯 web_search 请求时，直接调用搜索 API 构造响应
	if !nativePass && account != nil && s.shouldEmulateWebSearch(ctx, account, parsed.GroupID, parsed.Body.Bytes()) {
		return s.handleWebSearchEmulation(ctx, c, account, parsed)
	}

	if account != nil && account.IsAnthropicAPIKeyPassthroughEnabled() {
		passthroughBody := parsed.Body.Bytes()
		passthroughModel := parsed.Model
		if passthroughModel != "" {
			if mappedModel := account.GetMappedModel(passthroughModel); mappedModel != passthroughModel {
				passthroughBody = s.replaceModelInBody(passthroughBody, mappedModel)
				logger.LegacyPrintf("service.gateway", "Passthrough model mapping: %s -> %s (account: %s)", parsed.Model, mappedModel, account.Name)
				passthroughModel = mappedModel
			}
		}
		return s.forwardAnthropicAPIKeyPassthroughWithInput(ctx, c, account, anthropicPassthroughForwardInput{
			Body:          passthroughBody,
			Parsed:        parsed,
			RequestModel:  passthroughModel,
			OriginalModel: parsed.Model,
			RequestStream: parsed.Stream,
			StartTime:     startTime,
		})
	}

	if account != nil && account.IsBedrock() {
		return s.forwardBedrock(ctx, c, account, parsed, startTime)
	}

	// Beta policy: evaluate once; block check + cache filter set for buildUpstreamRequest.
	// Always overwrite the cache to prevent stale values from a previous retry with a different account.
	if !nativePass && account.Platform == PlatformAnthropic && c != nil {
		policy := s.evaluateBetaPolicy(ctx, c.GetHeader("anthropic-beta"), account, parsed.Model)
		if policy.blockErr != nil {
			return nil, policy.blockErr
		}
		filterSet := policy.filterSet
		if filterSet == nil {
			filterSet = map[string]struct{}{}
		}
		c.Set(betaPolicyFilterSetKey, filterSet)
	}

	body := parsed.Body.Bytes()
	if !nativePass {
		if restored := s.prepareClaudeToolText(c, account, claude.NormalizeModelID(validationModel), body); !bytes.Equal(restored, body) {
			if err := parsed.ReplaceBody(restored); err != nil {
				return nil, err
			}
			body = parsed.Body.Bytes()
		}
	}
	defer claudeToolTextFromContext(c).finishAll()
	thinkingTrace := s.beginClaudeThinkingTrace(c, account, validationModel, telemetryClientSession, body)
	var thinkingInputDigests map[[32]byte]struct{}
	if supportsClaudeThinkingHistoryRecovery(account, validationModel) {
		thinkingInputDigests = claudeThinkingBlockDigests(body)
	}
	replaceBody := func(next []byte) error {
		if err := parsed.ReplaceBody(next); err != nil {
			return fmt.Errorf("rewrite request body: %w", err)
		}
		body = parsed.Body.Bytes()
		return nil
	}
	reqModel := parsed.Model
	reqStream := parsed.Stream
	originalModel := reqModel

	// === DEBUG: 打印客户端原始请求（headers + body 摘要）===
	if c != nil {
		s.debugLogGatewaySnapshot("CLIENT_ORIGINAL", c.Request.Header, body, map[string]string{
			"account":      fmt.Sprintf("%d(%s)", account.ID, account.Name),
			"account_type": string(account.Type),
			"model":        reqModel,
			"stream":       strconv.FormatBool(reqStream),
		})
	}

	// Claude Code 客户端判定：UA 匹配 claude-cli/* 且携带 metadata.user_id。
	// 真正的 Claude Code 客户端自带完整的 system prompt、cache_control 断点和 header，
	// 不需要代理做任何 body 级别的 mimicry；强行替换反而会破坏客户端的缓存策略
	// （长 system prompt 被替换为 ~45 tokens 的短 prompt，低于 Anthropic 1024 token
	// 最低缓存门槛，导致系统级缓存失效）。
	//
	// 对于非 Claude Code 的第三方客户端（opencode 等），仍然走完整 mimicry。
	var clientUserAgent string
	if c != nil {
		clientUserAgent = c.GetHeader("User-Agent")
	}
	isClaudeCode := IsClaudeCodeClient(ctx) || isClaudeCodeClient(clientUserAgent, parsed.MetadataUserID)

	// 补充判定：上游 API 网关（如 new-api）转发真实 Claude Code 流量时，
	// UA 会变成 Go-http-client 但 body 保留了完整的 Claude Code 特征
	// （billing attribution block + metadata.user_id）。此时如果仍走 mimicry
	// 重写 system prompt，会破坏 Anthropic prompt cache 的前缀匹配——
	// 导致 messages 级缓存永远 miss、cache_creation 每轮全量重写。
	// 通过检查 body 中的 billing attribution block 来识别被代理的真实 CC 流量。
	if !isClaudeCode && parsed.MetadataUserID != "" {
		isClaudeCode = systemHasBillingAttributionBlock(body)
	}

	shouldMimicClaudeCode := account.IsOAuth() && !isClaudeCode && !nativePass

	// G10: capture the caller-owned system blocks and baseline size BEFORE any
	// mimic rewrite so the hide plan only ever masks/deducts what the gateway
	// injected (identity sentence / billing header / guidance / env).
	var mimicCallerSystem []string
	var mimicCallerBaselineChars int
	if shouldMimicClaudeCode {
		if raw, ok := parsed.SystemValue(); ok {
			mimicCallerSystem = cragkernel.SystemTextsFromValue(raw)
		}
		mimicCallerBaselineChars = cragkernel.MimicCallerBaselineChars(body, mimicCallerSystem)
	}

	if shouldMimicClaudeCode {
		captureClaudeBillingSource(c, body)
		// 与 Parrot 对齐：OAuth 账号无条件重写 system（即使客户端已发了 Claude Code
		// 风格的 system prompt）。原因：第三方工具（opencode 等）会发 "You are Claude
		// Code..." system prompt 但缺少 billing attribution block，导致 Anthropic
		// 检测到"有 CC prompt 但无 billing block"的不一致而判为 third-party。
		// Parrot 的 transform_request 从不检查客户端 system 内容，直接覆盖。
		systemRaw, _ := parsed.SystemValue()
		systemPromptInjectionEnabled, systemPrompt, systemPromptBlocks := s.claudeOAuthSystemPromptInjectionSettings(ctx)
		if systemPromptInjectionEnabled {
			systemPromptBlocks = s.canaryMimicPromptBlocks(account.ID, systemPromptBlocks)
			if err := replaceBody(rewriteSystemForNonClaudeCodeWithPromptBlocks(body, systemRaw, systemPrompt, systemPromptBlocks)); err != nil {
				return nil, err
			}
		}

		normalizeOpts := claudeOAuthNormalizeOptions{}
		if s.identityService != nil && c != nil {
			fp, err := s.identityService.GetOrCreateFingerprint(ctx, account.ID, c.Request.Header)
			if err == nil && fp != nil {
				// metadata 透传开启时跳过 metadata 注入
				_, mimicMPT, _ := s.settingService.GetGatewayForwardingSettings(ctx)
				if !mimicMPT {
					if metadataUserID := s.buildOAuthMetadataUserID(parsed, account, fp); metadataUserID != "" {
						normalizeOpts.injectMetadata = true
						normalizeOpts.metadataUserID = metadataUserID
					}
				}
			}
		}

		var normalizedBody []byte
		normalizedBody, reqModel = normalizeClaudeOAuthRequestBody(body, reqModel, normalizeOpts)
		if err := replaceBody(normalizedBody); err != nil {
			return nil, err
		}

		// D/E/F: 可选 messages cache 策略 + 工具名混淆 + tools[-1] 断点
		// 与 forward_as_chat_completions / forward_as_responses 路径对齐，
		// 原生 /v1/messages 路径也走同一套可配置字段级改写。
		if err := replaceBody(s.rewriteMessageCacheControlIfEnabled(ctx, body)); err != nil {
			return nil, err
		}
		if rw := buildToolNameRewriteFromBody(body); rw != nil {
			if err := replaceBody(applyToolNameRewriteToBody(body, rw)); err != nil {
				return nil, err
			}
			if c != nil {
				c.Set(toolNameRewriteKey, rw)
			}
		} else {
			if err := replaceBody(applyToolsLastCacheBreakpoint(body)); err != nil {
				return nil, err
			}
		}
	}

	// 客户端 dateline 归一化：仅对 Anthropic OAuth/SetupToken 账号生效。
	// 抹除 "Today's date is …" 语句里可能被注入的隐写指纹（4 种撇号 × 2 种日期
	// 分隔符），还原为 ASCII 撇号 + "-" 分隔符。运行在 mimicry 分支之外，
	// 保证真实 Claude Code 客户端注入的指纹同样被清洗。
	if !nativePass {
		if next, ok := s.normalizeClientDatelineIfEnabled(ctx, account, body); ok {
			if err := replaceBody(next); err != nil {
				return nil, err
			}
		}

		// 强制执行 cache_control 块数量限制（最多 4 个）
		if err := replaceBody(enforceCacheControlLimit(body)); err != nil {
			return nil, err
		}
	}

	// 应用模型映射：
	// - APIKey 账号：使用账号级别的显式映射（如果配置），否则透传原始模型名
	// - OAuth/SetupToken 账号：使用 Anthropic 标准映射（短ID → 长ID）
	mappedModel := reqModel
	mappingSource := ""
	if account.Type == AccountTypeAPIKey {
		mappedModel = account.GetMappedModel(reqModel)
		if mappedModel != reqModel {
			mappingSource = "account"
		}
	}
	if mappingSource == "" && account.Platform == PlatformAnthropic && account.Type == AccountTypeServiceAccount {
		if candidate, matched := account.ResolveMappedModel(reqModel); matched {
			mappedModel = candidate
			mappingSource = "account"
		} else {
			normalized := normalizeVertexAnthropicModelID(claude.NormalizeModelID(reqModel))
			if normalized != reqModel {
				mappedModel = normalized
				mappingSource = "vertex"
			}
		}
	}
	if mappingSource == "" && !nativePass && account.Platform == PlatformAnthropic && account.Type != AccountTypeAPIKey {
		// native 透传：真 CC 发什么模型名就送什么模型名（官方客户端自己知道该用短名还是全名），
		// 不做短名 → 日期名的归一化改写，保证 body 与客户端发出的一字不差。
		normalized := claude.NormalizeModelID(reqModel)
		if normalized != reqModel {
			mappedModel = normalized
			mappingSource = "prefix"
		}
	}
	if mappedModel != reqModel {
		// 替换请求体中的模型名
		if err := replaceBody(s.replaceModelInBody(body, mappedModel)); err != nil {
			return nil, err
		}
		reqModel = mappedModel
		parsed.Model = mappedModel
		// 运营侧显式映射（account / vertex）改变了模型语义 → 不再按原生透传处理；
		// native 请求本身已跳过 prefix 归一化，因此这里命中的一定是 account/vertex 映射。
		if nativePass && mappingSource != "prefix" {
			nativePass = false
			if c != nil {
				c.Set(string(ctxkey.NativeClaudePassthrough), false)
			}
		}
		logger.LegacyPrintf("service.gateway", "Model mapping applied: %s -> %s (account: %s, source=%s)", originalModel, mappedModel, account.Name, mappingSource)
	}

	if !nativePass && s.shouldInjectAnthropicCacheTTL1h(ctx, account) {
		if err := replaceBody(injectAnthropicCacheControlTTL1h(body)); err != nil {
			return nil, err
		}
	}

	if paused := s.claudeModelPaused(ctx, account, reqModel); paused != nil {
		return nil, paused
	}
	// 获取凭证
	ctx, token, tokenType, err := s.accessForUpstream(ctx, account)
	if err != nil {
		return nil, err
	}

	// 获取代理URL。自定义 base URL 模式下同样必须把账号代理传给传输层：
	// proxy_failure_guard.Begin 会按账号快照校验 suppliedProxy 与绑定代理一致，
	// 传空串会被直接判定为「代理被隔离」并隔离账号 3 分钟（direct fallback forbidden）。
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	// 解析 TLS 指纹 profile（同一请求生命周期内不变，避免重试循环中重复解析）
	tlsProfile := s.tlsFPProfileService.ResolveTLSProfile(account)

	// 调试日志：记录即将转发的账号信息
	logger.LegacyPrintf("service.gateway", "[Forward] Using account: ID=%d Name=%s Platform=%s Type=%s TLSFingerprint=%v ProxyConfigured=%t",
		account.ID, account.Name, account.Platform, account.Type, tlsProfile, proxyURL != "")
	thinkingScope, canRememberThinking := claudeThinkingRecoveryScope(c, account, reqModel, telemetryClientSession)
	if !nativePass {
		// Pre-filter: strip empty text blocks (including nested in tool_result) to prevent upstream 400.
		if err := replaceBody(StripEmptyTextBlocks(body)); err != nil {
			return nil, err
		}
		// Pre-filter: strip web-search history blocks the upstream cannot accept.
		if err := replaceBody(FilterWebSearchHistoryBlocks(body, reqModel)); err != nil {
			return nil, err
		}
		// 主动换签（入方向）：把客户端带回来的假签名换回上游真签名。
		if s.thinkingSignatureRewriteActive(ctx) {
			restore := s.restoreThinkingSignatures(ctx, body, s.thinkingSignatureRejectUnknown(ctx), reqModel)
			if restore.RejectedAt != "" {
				err := newThinkingSignatureUnknownError(restore.RejectedAt)
				writeAnthropicOfficialError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
				return nil, err
			}
			if restore.Restored > 0 || restore.Unknown > 0 {
				if err := replaceBody(restore.Body); err != nil {
					return nil, err
				}
				logger.LegacyPrintf("service.gateway", "[thinking signature] native restored=%d unknown=%d account=%d", restore.Restored, restore.Unknown, account.ID)
			}
		}
		// Pre-filter: remove thinking blocks with missing/invalid signatures before forwarding.
		if err := replaceBody(FilterThinkingBlocks(body, reqModel)); err != nil {
			return nil, err
		}
		if supportsClaudeThinkingHistoryRecovery(account, reqModel) && canRememberThinking {
			known := s.claudeThinkingRecovery.known(thinkingScope, time.Now())
			if len(known) > 0 && s.settingService.IsSignatureRectifierEnabled(ctx) {
				if clean, _, changed := stripClaudeThinkingHistory(body, known); changed {
					if err := replaceBody(clean); err != nil {
						return nil, err
					}
					logger.LegacyPrintf("service.gateway", "Account %d: reused accepted thinking history recovery", account.ID)
				}
			}
		}
		if ResolveThinkingProtocol(reqModel) == ThinkingProtocolPassbackRequired {
			if rewritten, applied := NormalizeChineseLLMThinking(body, reqModel); applied {
				if err := replaceBody(rewritten); err != nil {
					return nil, err
				}
				logger.LegacyPrintf("service.gateway", "Account %d: rewrote thinking.type for %s (Anthropic-SDK default 'enabled' -> vendor-specific)", account.ID, reqModel)
			}
		}
	}

	// 上游流式 / 下游同步（面板开关 upstream_stream）——主路径同样生效。
	//
	// 此前这条改写只挂在 APIKey 透传分支（gateway_anthropic_passthrough.go），
	// oauth / setup-token / vertex 账号走本函数时完全不看面板值：客户端把开关
	// 打开和关闭，发出去的上游请求一模一样，用户看到的是「开关无效」。
	// 这里在发请求前统一补上：下游要非流式、开关打开时把 wire body 的 stream
	// 改成 true，读完 SSE 再聚合成一份完整的 message JSON 交给非流式渲染路径。
	//
	// upstreamStream 只表示「上游怎么发」，下游形态仍由 reqStream 决定，
	// 日志与 ForwardResult.Stream 一律沿用 reqStream，避免把同步请求记成流式。
	forceUpstreamStream := false
	if !nativePass && !reqStream && s.gatewayFidelityShouldForceUpstreamStream(ctx, account, parsed) {
		if updated, changed := gatewayFidelityForceStreamBody(body); changed {
			if err := replaceBody(updated); err != nil {
				return nil, err
			}
			forceUpstreamStream = true
			logger.LegacyPrintf("service.gateway", "[gateway fidelity] 上游流式 / 下游同步已启用: account=%d model=%s", account.ID, reqModel)
		}
	}
	upstreamStream := reqStream || forceUpstreamStream

	// 重试循环
	var resp *http.Response
	lastWireBody := body
	var telemetryRequest *http.Request
	var telemetryWireBody []byte
	telemetryStatus, telemetryAttempts := 0, 0
	sendUpstream := func(sendCtx context.Context, req *http.Request, sentBody []byte) (*http.Response, error) {
		if parsed.warmupBeforeSend != nil {
			if err := parsed.warmupBeforeSend(); err != nil {
				return nil, fmt.Errorf("%w: %w", errWarmupSendStopped, err)
			}
		}
		telemetryRequest = req
		telemetryWireBody = sentBody
		telemetryAttempts++
		response, sendErr := s.doClaudeUpstreamRequest(sendCtx, req, proxyURL, account, tlsProfile)
		telemetryStatus = 0
		if response != nil {
			telemetryStatus = response.StatusCode
		}
		return response, sendErr
	}
	defer func() {
		if telemetryRequest != nil {
			s.rememberClaudeTelemetry(c, telemetryClientSession, telemetryRequest, telemetryWireBody, account, result, err, startTime, telemetryStatus, telemetryAttempts, proxyURL, tlsProfile)
		}
	}()
	retryStart := time.Now()
	retriedRotatedToken := false
	attemptLimit := maxRetryAttempts
	if parsed.warmupBeforeSend != nil {
		attemptLimit = 1
	}
	for attempt := 1; attempt <= attemptLimit; attempt++ {
		// 构建上游请求（每次重试需要重新构建，因为请求体需要重新读取）
		upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, upstreamStream)
		upstreamReq, wireBody, err := s.buildUpstreamRequest(upstreamCtx, c, account, body, token, tokenType, reqModel, upstreamStream, shouldMimicClaudeCode)
		releaseUpstreamCtx()
		if err != nil {
			return nil, err
		}
		// 记录本次实际发送的 wire body；只有请求成功后才写回 ParsedRequest，避免 400 retry 基于已签名 CCH 再改写。
		lastWireBody = wireBody

		// 发送请求
		resp, err = sendUpstream(ctx, upstreamReq, wireBody)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if errors.Is(err, errWarmupSendStopped) {
				return nil, err
			}
			return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
			})
		}

		if resp.StatusCode == http.StatusUnauthorized && !retriedRotatedToken && !claudeRetryForbidden(account, resp.Header) &&
			attempt < attemptLimit && time.Since(retryStart) < maxRetryElapsed {
			if rotated := s.rotatedClaudeCredential(ctx, account, token); rotated != nil {
				_ = resp.Body.Close()
				token = rotated.GetCredential("access_token")
				ctx = withClaudeSentAccessToken(ctx, rotated, token)
				retriedRotatedToken = true
				continue
			}
		}

		// 优先检测thinking block签名错误（400）并重试一次
		if resp.StatusCode == 400 && parsed.warmupBeforeSend == nil && !claudeRetryForbidden(account, resp.Header) {
			respBody, readErr := s.readUpstreamErrorBody(resp)
			if readErr == nil {
				_ = resp.Body.Close()

				// native 透传：官方签名原样往返，失败就是失败——不削 thinking 历史、不降级工具块、
				// 不重试改写后的 body，把上游 400 原样交回客户端。
				if !nativePass && s.shouldRectifySignatureError(ctx, account, respBody, reqModel) {
					signatureRetryStart := time.Now()
					appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
						ProxyID:            opsUpstreamProxyID(account),
						ProxyName:          opsUpstreamProxyName(account),
						Platform:           account.Platform,
						AccountID:          account.ID,
						AccountName:        account.Name,
						UpstreamStatusCode: resp.StatusCode,
						UpstreamRequestID:  resp.Header.Get("x-request-id"),
						UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
						Kind:               "signature_error",
						Message:            extractUpstreamErrorMessage(respBody),
						Detail: func() string {
							if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
								return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
							}
							return ""
						}(),
					})

					looksLikeToolSignatureError := func(msg string) bool {
						m := strings.ToLower(msg)
						return strings.Contains(m, "tool_use") ||
							strings.Contains(m, "tool_result") ||
							strings.Contains(m, "functioncall") ||
							strings.Contains(m, "function_call") ||
							strings.Contains(m, "functionresponse") ||
							strings.Contains(m, "function_response")
					}

					// 签名整流是收到明确 400 后的一次兼容修复，不能消耗首发的
					// 10 秒通用重试预算；长上下文常在该预算之后才返回签名错误。
					// 客户端取消后不再发起修复，也不为成功的长流附加新截止时间。
					if ctx.Err() != nil {
						resp.Body = io.NopCloser(bytes.NewReader(respBody))
						break
					}
					logger.LegacyPrintf("service.gateway", "[warn] Account %d: thinking blocks have invalid signature, retrying with filtered blocks", account.ID)

					// Conservative two-stage fallback:
					// 1) Native Claude invalid-signature: remove rejected history like
					//    the official CLI. Other supported errors retain the generic
					//    disable-thinking + thinking-to-text compatibility fallback.
					// 2) Only if upstream still errors AND error message points to tool/function signature issues:
					//    also downgrade tool_use/tool_result blocks to text.

					var filteredBody []byte
					var recoveredThinking [][32]byte
					officialThinkingRecovery := false
					if supportsClaudeThinkingHistoryRecovery(account, reqModel) && isClaudeInvalidThinkingSignature(respBody) {
						logClaudeThinkingHistoryRejection(c, account.ID, shouldMimicClaudeCode, thinkingInputDigests, thinkingTrace, lastWireBody, respBody)
						if clean, digests, changed := stripClaudeThinkingHistory(body, nil); changed {
							filteredBody, recoveredThinking, officialThinkingRecovery = clean, digests, true
						}
					}
					if !officialThinkingRecovery {
						filteredBody = FilterThinkingBlocksForRetry(body, reqModel)
					}
					if IsClaudeOAuthSchedulingAccount(account) && bytes.Equal(filteredBody, body) {
						resp.Body = io.NopCloser(bytes.NewReader(respBody))
						break
					}
					retryCtx, releaseRetryCtx := detachStreamUpstreamContext(ctx, upstreamStream)
					retryReq, retryWireBody, buildErr := s.buildUpstreamRequest(retryCtx, c, account, filteredBody, token, tokenType, reqModel, upstreamStream, shouldMimicClaudeCode)
					releaseRetryCtx()
					if buildErr == nil {
						retryResp, retryErr := sendUpstream(ctx, retryReq, retryWireBody)
						if retryErr == nil {
							if retryResp.StatusCode < 400 {
								// 重试请求被上游接受后同步 ParsedRequest，保证 usage/日志看到真实请求体。
								lastWireBody = retryWireBody
								if err := replaceBody(retryWireBody); err != nil {
									_ = retryResp.Body.Close()
									return nil, err
								}
								if officialThinkingRecovery {
									if canRememberThinking {
										s.claudeThinkingRecovery.remember(thinkingScope, recoveredThinking, time.Now())
									}
									logger.LegacyPrintf("service.gateway", "Account %d: thinking block retry succeeded (historical thinking removed)", account.ID)
								} else {
									logger.LegacyPrintf("service.gateway", "Account %d: thinking block retry succeeded (blocks downgraded)", account.ID)
								}
								resp = retryResp
								break
							}

							retryRespBody, retryReadErr := s.readUpstreamErrorBody(retryResp)
							_ = retryResp.Body.Close()
							if retryReadErr == nil && retryResp.StatusCode == 400 && s.isSignatureErrorPattern(ctx, account, retryRespBody) {
								appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
									ProxyID:            opsUpstreamProxyID(account),
									ProxyName:          opsUpstreamProxyName(account),
									Platform:           account.Platform,
									AccountID:          account.ID,
									AccountName:        account.Name,
									UpstreamStatusCode: retryResp.StatusCode,
									UpstreamRequestID:  retryResp.Header.Get("x-request-id"),
									UpstreamURL:        safeUpstreamURL(retryReq.URL.String()),
									Kind:               "signature_retry_thinking",
									Message:            extractUpstreamErrorMessage(retryRespBody),
									Detail: func() string {
										if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
											return truncateString(string(retryRespBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
										}
										return ""
									}(),
								})
								msg2 := extractUpstreamErrorMessage(retryRespBody)
								if looksLikeToolSignatureError(msg2) && ctx.Err() == nil && !claudeRetryForbidden(account, retryResp.Header) && time.Since(signatureRetryStart) < maxRetryElapsed {
									logger.LegacyPrintf("service.gateway", "Account %d: signature retry still failing and looks tool-related, retrying with tool blocks downgraded", account.ID)
									filteredBody2 := FilterSignatureSensitiveBlocksForRetry(body, reqModel)
									if IsClaudeOAuthSchedulingAccount(account) && (bytes.Equal(filteredBody2, filteredBody) || bytes.Equal(filteredBody2, body)) {
										retryResp.Body = io.NopCloser(bytes.NewReader(retryRespBody))
										resp = retryResp
										break
									}
									retryCtx2, releaseRetryCtx2 := detachStreamUpstreamContext(ctx, upstreamStream)
									retryReq2, retryWireBody2, buildErr2 := s.buildUpstreamRequest(retryCtx2, c, account, filteredBody2, token, tokenType, reqModel, upstreamStream, shouldMimicClaudeCode)
									releaseRetryCtx2()
									if buildErr2 == nil {
										retryResp2, retryErr2 := sendUpstream(ctx, retryReq2, retryWireBody2)
										if retryErr2 == nil {
											if retryResp2.StatusCode < 400 {
												// 二阶段工具块降级成功时也必须更新当前 body。
												lastWireBody = retryWireBody2
												if err := replaceBody(retryWireBody2); err != nil {
													_ = retryResp2.Body.Close()
													return nil, err
												}
											}
											resp = retryResp2
											break
										}
										if retryResp2 != nil && retryResp2.Body != nil {
											_ = retryResp2.Body.Close()
										}
										appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
											ProxyID:            opsUpstreamProxyID(account),
											ProxyName:          opsUpstreamProxyName(account),
											Platform:           account.Platform,
											AccountID:          account.ID,
											AccountName:        account.Name,
											UpstreamStatusCode: 0,
											UpstreamURL:        safeUpstreamURL(retryReq2.URL.String()),
											Kind:               "signature_retry_tools_request_error",
											Message:            sanitizeUpstreamErrorMessage(retryErr2.Error()),
										})
										logger.LegacyPrintf("service.gateway", "Account %d: tool-downgrade signature retry failed: %v", account.ID, retryErr2)
									} else {
										logger.LegacyPrintf("service.gateway", "Account %d: tool-downgrade signature retry build failed: %v", account.ID, buildErr2)
									}
								}
							}

							// Fall back to the original retry response context.
							resp = &http.Response{
								StatusCode: retryResp.StatusCode,
								Header:     retryResp.Header.Clone(),
								Body:       io.NopCloser(bytes.NewReader(retryRespBody)),
							}
							break
						}
						if retryResp != nil && retryResp.Body != nil {
							_ = retryResp.Body.Close()
						}
						logger.LegacyPrintf("service.gateway", "Account %d: signature error retry failed: %v", account.ID, retryErr)
					} else {
						logger.LegacyPrintf("service.gateway", "Account %d: signature error retry build request failed: %v", account.ID, buildErr)
					}

					// Retry failed: restore original response body and continue handling.
					resp.Body = io.NopCloser(bytes.NewReader(respBody))
					break
				}
				// 不是签名错误（或整流器已关闭），继续检查 budget 约束
				errMsg := extractUpstreamErrorMessage(respBody)
				if !nativePass && isThinkingBudgetConstraintError(errMsg) && s.settingService.IsBudgetRectifierEnabled(ctx) {
					appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
						ProxyID:            opsUpstreamProxyID(account),
						ProxyName:          opsUpstreamProxyName(account),
						Platform:           account.Platform,
						AccountID:          account.ID,
						AccountName:        account.Name,
						UpstreamStatusCode: resp.StatusCode,
						UpstreamRequestID:  resp.Header.Get("x-request-id"),
						UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
						Kind:               "budget_constraint_error",
						Message:            errMsg,
						Detail: func() string {
							if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
								return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
							}
							return ""
						}(),
					})

					rectifiedBody, applied := RectifyThinkingBudget(body)
					if applied && time.Since(retryStart) < maxRetryElapsed {
						logger.LegacyPrintf("service.gateway", "Account %d: detected budget_tokens constraint error, retrying with rectified budget (budget_tokens=%d, max_tokens=%d)", account.ID, BudgetRectifyBudgetTokens, BudgetRectifyMaxTokens)
						budgetRetryCtx, releaseBudgetRetryCtx := detachStreamUpstreamContext(ctx, upstreamStream)
						budgetRetryReq, budgetWireBody, buildErr := s.buildUpstreamRequest(budgetRetryCtx, c, account, rectifiedBody, token, tokenType, reqModel, upstreamStream, shouldMimicClaudeCode)
						releaseBudgetRetryCtx()
						if buildErr == nil {
							budgetRetryResp, retryErr := sendUpstream(ctx, budgetRetryReq, budgetWireBody)
							if retryErr == nil {
								if budgetRetryResp.StatusCode < 400 {
									// budget 修正请求成功后，ParsedRequest 也要描述被接受的修正版。
									lastWireBody = budgetWireBody
									if err := replaceBody(budgetWireBody); err != nil {
										_ = budgetRetryResp.Body.Close()
										return nil, err
									}
								}
								resp = budgetRetryResp
								break
							}
							if budgetRetryResp != nil && budgetRetryResp.Body != nil {
								_ = budgetRetryResp.Body.Close()
							}
							logger.LegacyPrintf("service.gateway", "Account %d: budget rectifier retry failed: %v", account.ID, retryErr)
						} else {
							logger.LegacyPrintf("service.gateway", "Account %d: budget rectifier retry build failed: %v", account.ID, buildErr)
						}
					}
				}

				resp.Body = io.NopCloser(bytes.NewReader(respBody))
			}
		}

		// 检查是否需要通用重试（排除400，因为400已经在上面特殊处理过了）
		if resp.StatusCode >= 400 && resp.StatusCode != 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
			if attempt < attemptLimit {
				elapsed := time.Since(retryStart)
				if elapsed >= maxRetryElapsed {
					break
				}

				delay := retryBackoffDelay(attempt)
				remaining := maxRetryElapsed - elapsed
				if delay > remaining {
					delay = remaining
				}
				if delay <= 0 {
					break
				}

				respBody, _ := s.readUpstreamErrorBody(resp)
				_ = resp.Body.Close()
				if isDisabledAnthropicAPIKey(account, resp.StatusCode, respBody) {
					resp.Body = io.NopCloser(bytes.NewReader(respBody))
					break
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
					Kind:               "retry",
					Message:            extractUpstreamErrorMessage(respBody),
					Detail: func() string {
						if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
							return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
						}
						return ""
					}(),
				})
				logger.LegacyPrintf("service.gateway", "Account %d: upstream error %d, retry %d/%d after %v (elapsed=%v/%v)",
					account.ID, resp.StatusCode, attempt, maxRetryAttempts, delay, elapsed, maxRetryElapsed)
				if err := sleepWithContext(ctx, delay); err != nil {
					return nil, err
				}
				continue
			}
			// 最后一次尝试也失败，跳出循环处理重试耗尽
			break
		}

		// 不需要重试（成功或不可重试的错误），跳出循环
		// DEBUG: 输出响应 headers（用于检测 rate limit 信息）
		if account.Platform == PlatformGemini && resp.StatusCode < 400 && s.cfg != nil && s.cfg.Gateway.GeminiDebugResponseHeaders {
			logger.LegacyPrintf("service.gateway", "[DEBUG] Gemini API Response Headers for account %d:", account.ID)
			for k, v := range resp.Header {
				logger.LegacyPrintf("service.gateway", "[DEBUG]   %s: %v", k, v)
			}
		}
		break
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("upstream request failed: empty response")
	}
	defer func() { _ = resp.Body.Close() }()

	// 处理重试耗尽的情况
	if resp.StatusCode >= 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
		if s.shouldFailoverUpstreamError(resp.StatusCode) {
			respBody, _ := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))

			// 调试日志：打印重试耗尽后的错误响应
			logger.LegacyPrintf("service.gateway", "[Forward] Upstream error (retry exhausted, failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
				account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

			s.handleRetryExhaustedSideEffects(ctx, resp, account, reqModel)
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Kind:               "retry_exhausted_failover",
				Message:            extractUpstreamErrorMessage(respBody),
				Detail: func() string {
					if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
						return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
					}
					return ""
				}(),
			})
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				ResponseHeaders:        resp.Header.Clone(),
				RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode) && !isDisabledAnthropicAPIKey(account, resp.StatusCode, respBody),
			}
		}
		return s.handleRetryExhaustedError(ctx, resp, c, account, reqModel)
	}

	// 处理可切换账号的错误
	if resp.StatusCode >= 400 && s.shouldFailoverUpstreamError(resp.StatusCode) {
		respBody, _ := s.readUpstreamErrorBody(resp)
		if IsClaudeOAuthSchedulingAccount(account) {
			return nil, s.handleClaudeOAuthFailure(ctx, c, account, resp.StatusCode, resp.Header, respBody, reqModel, "failover")
		}
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		// 调试日志：打印上游错误响应
		logger.LegacyPrintf("service.gateway", "[Forward] Upstream error (failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
			account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

		s.handleFailoverSideEffects(ctx, resp, account, reqModel)
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Kind:               "failover",
			Message:            extractUpstreamErrorMessage(respBody),
			Detail: func() string {
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
				}
				return ""
			}(),
		})
		return nil, &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           respBody,
			ResponseHeaders:        resp.Header.Clone(),
			RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode) && !isDisabledAnthropicAPIKey(account, resp.StatusCode, respBody),
		}
	}
	if resp.StatusCode >= 400 {
		// 可选：对部分 400 触发 failover（默认关闭以保持语义）
		if resp.StatusCode == 400 && !IsClaudeOAuthSchedulingAccount(account) && s.cfg != nil && s.cfg.Gateway.FailoverOn400 {
			respBody, readErr := s.readUpstreamErrorBody(resp)
			if readErr != nil {
				// ReadAll failed, fall back to normal error handling without consuming the stream
				return s.handleErrorResponse(ctx, resp, c, account, reqModel)
			}
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))

			if hit, _, _ := DetectClaudeSafeguardError(resp.StatusCode, respBody); !hit && s.shouldFailoverOn400(respBody) {
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					Kind:               "failover_on_400",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				if s.cfg.Gateway.LogUpstreamErrorBody && !isWebChatRequest(c) {
					logger.LegacyPrintf("service.gateway",
						"Account %d: 400 error, attempting failover: %s",
						account.ID,
						truncateForLog(respBody, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes),
					)
				} else {
					logger.LegacyPrintf("service.gateway", "Account %d: 400 error, attempting failover", account.ID)
				}
				s.handleFailoverSideEffects(ctx, resp, account, reqModel)
				return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: respBody, ResponseHeaders: resp.Header.Clone()}
			}
		}
		return s.handleErrorResponse(ctx, resp, c, account, reqModel)
	}

	// 处理正常响应

	if !bytes.Equal(lastWireBody, body) {
		// 成功后再同步最终 wire body，避免失败重试从已签名 CCH 的 body 继续派生。
		if err := replaceBody(lastWireBody); err != nil {
			return nil, err
		}
	}

	// 触发上游接受回调（提前释放串行锁，不等流完成）
	if parsed.OnUpstreamAccepted != nil {
		parsed.OnUpstreamAccepted()
	}

	// G10: hide plan for the HTTP-mimic path. Injected blocks are taken from the
	// final outbound wire body (identity attribution + optional guidance/env).
	var mimicHide cragkernel.HideMask
	if shouldMimicClaudeCode {
		mimicHide = s.resolveMimicPersonaHide(ctx, c, account, lastWireBody, mimicCallerSystem, mimicCallerBaselineChars)
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	var clientDisconnect bool
	if reqStream {
		writerSizeBeforeStream := c.Writer.Size()
		streamResult, err := s.handleStreamingResponseWithHide(ctx, resp, c, account, startTime, originalModel, reqModel, shouldMimicClaudeCode, mimicHide)
		if err != nil {
			var sseErr *sseStreamErrorEventError
			if errors.As(err, &sseErr) {
				var partialUsage *ClaudeUsage
				if streamResult != nil {
					partialUsage = streamResult.usage
				}
				if MarkClaudeSafeguardError(c, claudeAccountPlatform(account), http.StatusOK, []byte(sseErr.RawData), partialUsage) {
					mark := GetOpsCyberPolicy(c)
					msg := ""
					if mark != nil {
						msg = mark.Message
					}
					if msg == "" {
						msg = "Request blocked by upstream safeguards"
					}
					setOpsUpstreamError(c, http.StatusBadRequest, msg, truncateString(sseErr.RawData, 2048))
					MarkResponseCommitted(c)
					writeGatewayErrorResponse(c, http.StatusBadRequest, "invalid_request_error", msg)
					if partial := partialStreamUsageResult(c, resp, streamResult, originalModel, mappedModel, startTime, err); partial != nil {
						return partial, fmt.Errorf("claude safeguard: %s", msg)
					}
					return nil, fmt.Errorf("claude safeguard: %s", msg)
				}
				outputStarted := c.Writer.Size() != writerSizeBeforeStream
				failover := s.sseStreamErrorEventFailover(ctx, c, account, resp, sseErr.RawData, reqModel, outputStarted)
				if outputStarted {
					// 已写出的错误帧不再重放；仍保留部分用量，沿用原有计费兜底。
					partial := partialStreamUsageResult(c, resp, streamResult, originalModel, reqModel, startTime, sseErr)
					return partial, sseErr
				}
				return nil, failover
			}
			// 流中断（缺失 terminal 事件、读错误、数据间隔超时等）时保留已观测到的
			// usage 与错误一起返回，handler 在错误处理完成后照常提交 usage 记录。
			if partial := partialStreamUsageResult(c, resp, streamResult, originalModel, mappedModel, startTime, err); partial != nil {
				return partial, err
			}
			return nil, err
		}
		usage = streamResult.usage
		if usage != nil {
			UpdateOpsCyberPolicyUsage(c, usage.InputTokens+usage.CacheCreationInputTokens+usage.CacheReadInputTokens, usage.OutputTokens)
		}
		firstTokenMs = streamResult.firstTokenMs
		clientDisconnect = streamResult.clientDisconnect
	} else {
		if forceUpstreamStream {
			// 上游是 SSE，下游要同步：先聚合再走常规非流式渲染。
			usage, err = s.handleNonStreamingResponseFromUpstreamStreamWithHide(ctx, resp, c, account, body, originalModel, reqModel, mimicHide)
		} else {
			usage, err = s.handleNonStreamingResponseWithHide(ctx, resp, c, account, originalModel, reqModel, mimicHide)
		}
		if err != nil {
			return nil, err
		}
	}

	return &ForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         originalModel, // 使用原始模型用于计费和日志
		UpstreamModel:                 mappedModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        reqStream,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
	}, nil
}

func anthropicSpeedModel(parsed *ParsedRequest, result *ForwardResult) string {
	if result != nil {
		if upstreamModel := strings.TrimSpace(result.UpstreamModel); upstreamModel != "" {
			return upstreamModel
		}
	}
	if parsed == nil {
		return ""
	}
	return parsed.Model
}

// anthropicSpeedServiceTier 把 Anthropic 的 speed=fast 归一成可计费的 "fast" tier。
//
// Fast mode 支持 Claude Fable/Mythos 5.2、Opus 5 / Opus 4.8，且不支持 Bedrock 等第三方
// 承载（Opus 4.7 的 fast mode 已被移除，传 speed=fast 会直接报错）。这里按模型和
// 平台收紧，避免上游根本没跑 fast 时仍然按 2x 计费——宁可漏收也不能多收。
//
// 这里只决定请求侧的档位；上游响应里的 usage.speed 由 UpstreamResponseServiceTier
// 带回，用量记录时经 ResolveBillingServiceTier 只降不升（usage.speed=standard 则按
// 标准价计费）。
func anthropicSpeedServiceTier(account *Account, speed, model string) *string {
	if account == nil || account.Platform != PlatformAnthropic || speed != "fast" {
		return nil
	}
	if account.IsBedrock() || !modelSupportsAnthropicFastMode(model) {
		return nil
	}
	tier := "fast"
	return &tier
}

// modelSupportsAnthropicFastMode 判断模型是否支持 Anthropic fast mode。
func modelSupportsAnthropicFastMode(model string) bool {
	if claude.IsFable52(model) || claude.IsMythos52(model) {
		return true
	}
	modelLower := strings.ToLower(strings.TrimSpace(model))
	if !strings.Contains(modelLower, "opus") {
		return false
	}
	// "opus-5" 必须先判：不能用裸 "5" 匹配，否则 claude-opus-4-5 会被误判。
	if strings.Contains(modelLower, "opus-5") || strings.Contains(modelLower, "opus5") {
		return true
	}
	return strings.Contains(modelLower, "4.8") || strings.Contains(modelLower, "4-8")
}

// ResolveChannelMapping 委托渠道服务解析模型映射
func (s *GatewayService) ResolveChannelMapping(ctx context.Context, groupID int64, model string) ChannelMappingResult {
	if s.channelService == nil {
		return ChannelMappingResult{MappedModel: model}
	}
	return s.channelService.ResolveChannelMapping(ctx, groupID, model)
}

// ReplaceModelInBody 替换请求体中的模型名（导出供 handler 使用）
func (s *GatewayService) ReplaceModelInBody(body []byte, newModel string) []byte {
	return ReplaceModelInBody(body, newModel)
}

// IsModelRestricted 检查模型是否被渠道限制
func (s *GatewayService) IsModelRestricted(ctx context.Context, groupID int64, model string) bool {
	if s.channelService == nil {
		return false
	}
	return s.channelService.IsModelRestricted(ctx, groupID, model)
}

// ResolveChannelMappingAndRestrict 解析渠道映射。
// 模型限制检查已移至调度阶段（checkChannelPricingRestriction），restricted 始终返回 false。
func (s *GatewayService) ResolveChannelMappingAndRestrict(ctx context.Context, groupID *int64, model string) (ChannelMappingResult, bool) {
	if s.channelService == nil {
		return ChannelMappingResult{MappedModel: model}, false
	}
	return s.channelService.ResolveChannelMappingAndRestrict(ctx, groupID, model)
}

// checkChannelPricingRestriction 根据渠道计费基准检查模型是否受定价列表限制。
// 供调度阶段预检查（requested / channel_mapped）。
// upstream 需逐账号检查，此处返回 false。
func (s *GatewayService) checkChannelPricingRestriction(ctx context.Context, groupID *int64, requestedModel string) bool {
	if groupID == nil || s.channelService == nil || requestedModel == "" {
		return false
	}
	if GenericCompositePoolActive(ctx) {
		return checkCompositePoolChannelPricingRestriction(ctx, func(candCtx context.Context) bool {
			return s.checkChannelPricingRestriction(candCtx, groupID, requestedModel)
		})
	}
	mapping := s.channelService.ResolveChannelMapping(ctx, *groupID, requestedModel)
	billingModel := billingModelForRestriction(mapping.BillingModelSource, requestedModel, mapping.MappedModel)
	if billingModel == "" {
		return false
	}
	return s.channelService.IsModelRestricted(ctx, *groupID, billingModel)
}

// billingModelForRestriction 根据计费基准确定限制检查使用的模型。
// upstream 返回空（需逐账号检查）。
func billingModelForRestriction(source, requestedModel, channelMappedModel string) string {
	switch source {
	case BillingModelSourceRequested:
		return requestedModel
	case BillingModelSourceUpstream:
		return ""
	case BillingModelSourceResponse:
		// The response is not available during dispatch; use mapped pricing
		// for restriction prechecks and decide billing after the response.
		return channelMappedModel
	case BillingModelSourceChannelMapped:
		return channelMappedModel
	default:
		return channelMappedModel
	}
}

// isUpstreamModelRestrictedByChannel 检查账号映射后的上游模型是否受渠道定价限制。
// 仅在 BillingModelSource="upstream" 且 RestrictModels=true 时由调度循环调用。
func (s *GatewayService) isUpstreamModelRestrictedByChannel(ctx context.Context, groupID int64, account *Account, requestedModel string) bool {
	if s.channelService == nil || account == nil {
		return false
	}
	if GenericCompositePoolActive(ctx) && account.Platform != "" {
		ctx = WithResolvedTargetPlatform(ctx, account.Platform)
		if mapping := s.channelService.ResolveChannelMapping(ctx, groupID, requestedModel); mapping.Mapped {
			requestedModel = mapping.MappedModel
		}
	}
	upstreamModel := resolveAccountUpstreamModel(account, requestedModel)
	if upstreamModel == "" {
		return false
	}
	return s.channelService.IsModelRestricted(ctx, groupID, upstreamModel)
}

// resolveAccountUpstreamModel 确定账号将请求模型映射为什么上游模型。
func resolveAccountUpstreamModel(account *Account, requestedModel string) string {
	if account.Platform == PlatformAntigravity {
		return mapAntigravityModel(account, requestedModel)
	}
	return account.GetMappedModel(requestedModel)
}

// needsUpstreamChannelRestrictionCheck 判断是否需要在调度循环中逐账号检查上游模型的渠道限制。
func (s *GatewayService) needsUpstreamChannelRestrictionCheck(ctx context.Context, groupID *int64) bool {
	if groupID == nil || s.channelService == nil {
		return false
	}
	ch, err := s.channelService.GetChannelForGroup(ctx, *groupID)
	if err != nil {
		slog.Warn("failed to check channel upstream restriction", "group_id", *groupID, "error", err)
		return false
	}
	if ch == nil || !ch.RestrictModels {
		return false
	}
	return ch.BillingModelSource == BillingModelSourceUpstream
}

// isStickyAccountUpstreamRestricted 检查粘性会话命中的账号是否受 upstream 渠道限制。
// 合并 needsUpstreamChannelRestrictionCheck + isUpstreamModelRestrictedByChannel 两步调用，
// 供 sticky session 条件链使用，避免内联多个函数调用导致行过长。
func (s *GatewayService) isStickyAccountUpstreamRestricted(ctx context.Context, groupID *int64, account *Account, requestedModel string) bool {
	if groupID == nil {
		return false
	}
	if !s.needsUpstreamChannelRestrictionCheck(ctx, groupID) {
		return false
	}
	return s.isUpstreamModelRestrictedByChannel(ctx, *groupID, account, requestedModel)
}

// sseStreamErrorEventFailover 把上游 HTTP 200 + SSE 流体内的 event:error 帧转为
// UpstreamFailoverError。Claude OAuth 先识别请求格式、额度和限流；其余沿用原有的
// 流前过载与流中断处理。已开始输出的流不能重新投递。
func (s *GatewayService) sseStreamErrorEventFailover(ctx context.Context, c *gin.Context, account *Account, resp *http.Response, rawData, model string, outputStarted bool) *UpstreamFailoverError {
	body := []byte(rawData)
	if IsClaudeOAuthSchedulingAccount(account) {
		if status := claudeStreamErrorStatus(body); status != 0 {
			return s.handleClaudeOAuthFailure(ctx, c, account, status, resp.Header, body, model, "stream_error")
		}
	}
	semanticStatus := http.StatusForbidden
	if !outputStarted && gjson.GetBytes(body, "error.type").String() == "overloaded_error" {
		semanticStatus = 529
		syntheticResp := &http.Response{
			StatusCode: semanticStatus,
			Header:     resp.Header.Clone(),
			Body:       io.NopCloser(bytes.NewReader(body)),
		}
		s.handleFailoverSideEffects(ctx, syntheticResp, account, model)
	}

	upstreamMsg := sanitizeUpstreamErrorMessage(
		strings.TrimSpace(extractUpstreamErrorMessage(body)),
	)

	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(rawData, maxBytes)
	}

	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: semanticStatus,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "stream_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})

	logger.LegacyPrintf("service.gateway",
		"[Forward] SSE error event in stream: Account=%d(%s) RequestID=%s Body=%s",
		account.ID, account.Name, resp.Header.Get("x-request-id"),
		truncateString(rawData, 1000),
	)

	if IsClaudeOAuthSchedulingAccount(account) {
		return claudeOAuthFailure(account, semanticStatus, resp.Header, body, model)
	}
	return &UpstreamFailoverError{StatusCode: semanticStatus, ResponseBody: body}
}
