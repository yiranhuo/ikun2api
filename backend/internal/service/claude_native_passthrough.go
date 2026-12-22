package service

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// NativeClaudePassthroughEnabled 判定「该请求必须按真 Claude Code 原样放行」。
//
// 判定口径（M0 定死，后续 M1 slot kernel 复用同一判定）：
//
//  1. 账号必须是 Anthropic 平台 + OAuth/SetupToken（只有这类账号会被网关当作
//     「订阅账号」去 mimic；APIKey 走独立透传分支，不在本判定范围）。
//  2. isClaudeCode 复用 Forward 里已有的三条判据：
//     IsClaudeCodeClient(ctx) || isClaudeCodeClient(UA, metadata.user_id)
//     || (metadata 非空 && body.system 带 x-anthropic-billing-header 归因块)。
//  3. settingEnabled 来自 settingService.IsNativeClaudeCodePassthroughEnabled
//     （配置键 native_claude_code_passthrough，缺省 false = 基线行为）。
//
// 命中后 Forward 把结果写入 gin.Context（ctxkey.NativeClaudePassthrough），
// buildUpstreamRequest 用同一个布尔值门控 body/header 改写。
func NativeClaudePassthroughEnabled(ctx context.Context, c *gin.Context, account *Account, parsed *ParsedRequest, body []byte, settingEnabled bool) bool {
	if !settingEnabled {
		return false
	}
	if account == nil || account.Platform != PlatformAnthropic || !account.IsOAuth() {
		return false
	}
	if IsClaudeCodeClient(ctx) {
		return true
	}
	ua := ""
	if c != nil {
		ua = c.GetHeader("User-Agent")
	}
	metadataUserID := ""
	if parsed != nil {
		metadataUserID = parsed.MetadataUserID
	}
	if isClaudeCodeClient(ua, metadataUserID) {
		return true
	}
	return metadataUserID != "" && systemHasBillingAttributionBlock(body)
}

// SkipClaudePrivacyIngressForNativeClaudeCode 决定入口层（handler 解析前）是否跳过
// SanitizeClaudePrivacySafeguards 的辅助脱敏。
//
// 入口脱敏发生在选号之前，拿不到账号，只能用请求本身的 Claude Code 特征判定：
// 开关打开 +（UA 匹配 claude-cli/X.Y.Z 且 metadata.user_id 可解析，或 metadata 非空
// 且 body.system 带 x-anthropic-billing-header 归因块）。真正的账号级 nativePass 仍在
// Forward 里按账号类型再判一次；入口只是不提前改写真 CC 的字节。
// 真实 CC 的 diagnostics.previous_message_id 可能是 null，入口辅助脱敏会把它删掉，
// 造成 body 与客户端发出的字节不一致（43 服务器实测 49111 → 49085）。
func SkipClaudePrivacyIngressForNativeClaudeCode(c *gin.Context, body []byte, settingEnabled bool) bool {
	if !settingEnabled || c == nil {
		return false
	}
	ua := c.GetHeader("User-Agent")
	metadataUserID := gjson.GetBytes(body, "metadata.user_id").String()
	if isClaudeCodeClient(ua, metadataUserID) {
		return true
	}
	return metadataUserID != "" && systemHasBillingAttributionBlock(body)
}
