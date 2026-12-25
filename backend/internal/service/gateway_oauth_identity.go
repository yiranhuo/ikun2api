package service

import (
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/tidwall/gjson"
)

// applyClaudeCodeOAuthIdentityAttribution 在 OAuth mimic 出站请求体上补齐最小
// 官方身份归因：system 头部写入计费归因块（billing attribution），并确保官方
// 身份句块存在。隐私过滤（sanitizeClaudePrivacyBody）会剥掉客户端携带的
// billing 行，因此这一步必须在隐私过滤之后执行。
//
// 官方 Claude Code 客户端豁免与 native 透传不走本函数；只有网关替第三方
// 客户端伪装时才补齐。已经具备的身份块不会被重复写入。
func applyClaudeCodeOAuthIdentityAttribution(body []byte, cliVersion string) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}
	if strings.TrimSpace(cliVersion) == "" {
		cliVersion = claude.EffectiveCLIVersion()
	}
	billingText, err := buildBillingAttributionText(body, cliVersion)
	if err != nil {
		return body
	}

	hasBilling := false
	hasIdentity := false
	items := make([][]byte, 0, 4)
	system := gjson.GetBytes(body, "system")
	switch {
	case system.Type == gjson.String:
		text := system.String()
		if text != "" {
			if strings.HasPrefix(text, claudeCodeBillingHeaderPrefix) && strings.Contains(text, claudeCodeEntrypointMarker) {
				hasBilling = true
			}
			if hasClaudeCodePrefix(text) {
				hasIdentity = true
			}
			if block, err := marshalAnthropicSystemTextBlock(text, false); err == nil {
				items = append(items, block)
			}
		}
	case system.IsArray():
		system.ForEach(func(_, block gjson.Result) bool {
			text := block.Get("text").String()
			if strings.HasPrefix(text, claudeCodeBillingHeaderPrefix) && strings.Contains(text, claudeCodeEntrypointMarker) {
				hasBilling = true
			}
			if hasClaudeCodePrefix(text) {
				hasIdentity = true
			}
			items = append(items, []byte(block.Raw))
			return true
		})
	}

	prefix := make([][]byte, 0, 2)
	if !hasBilling {
		block, err := marshalAnthropicSystemTextBlock(billingText, false)
		if err != nil {
			return body
		}
		prefix = append(prefix, block)
	}
	if !hasIdentity {
		block, err := marshalAnthropicSystemTextBlock(claudeCodeSystemPrompt, false)
		if err != nil {
			return body
		}
		prefix = append(prefix, block)
	}
	if len(prefix) == 0 {
		return body
	}
	merged := append(prefix, items...)
	if next, ok := setJSONRawBytes(body, "system", buildJSONArrayRaw(merged)); ok {
		return next
	}
	return body
}
