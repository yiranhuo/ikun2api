package service

import (
	"context"

	"github.com/gin-gonic/gin"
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
