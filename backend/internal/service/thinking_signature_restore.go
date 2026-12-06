package service

// 入方向：把客户端带回来的假签名换回上游真签名。
//
// 为什么必须换回去
// ================
// 假签名 F1 是我们自己签的，上游解不开。哪怕只差一个字节，上游也会回
// 400 Invalid `signature` in `thinking` block。所以只要客户端在历史里带了
// F1，就必须在转发前整串替换成当初记下的 S1。
//
// 为什么不做别的改写
// ==================
// 官方对 thinking 块的前缀检查只比对 system/tools/更早消息的正文，不比对
// thinking 内容本身。所以除了换签名之外，正文、顺序、block 数量一律不要动——
// 动得越多，越容易撞上真正的 400。

import (
	"context"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// thinkingSignatureRestoreResult 描述一次入方向替换的结果。
type thinkingSignatureRestoreResult struct {
	Body       []byte
	Restored   int
	Unknown    int
	RejectedAt string
	// RejectReason 区分两类拒绝：签名是我们签的但还原不了（找不到映射），
	// 以及 thinking 块根本没有 signature 字段。两者对应不同的官方错误文案。
	RejectReason string
}

const (
	// thinkingSignatureMappingMissing：签名出自本引擎但映射表里查不到。
	thinkingSignatureMappingMissing = "mapping_missing"
	// thinkingSignatureFieldMissing：thinking 块缺少 signature 字段，
	// 对应官方 messages.N.content.M.thinking.signature: Field required。
	thinkingSignatureFieldMissing = "field_missing"
)

// restoreThinkingSignatures 遍历 messages[].content[]，把其中的假签名换回真签名。
//
// 处理三种情况：
//  1. 签名在映射表里 → 换成真签名；
//  2. 签名是我们签的但映射表里没有（TTL 到期/换机）→ 无法还原，按设置决定拒绝；
//  3. 签名不是我们签的（客户端直接透传上游真签名）→ 原样保留，不碰。
func (s *GatewayService) restoreThinkingSignatures(
	ctx context.Context,
	body []byte,
	rejectUnknown bool,
) thinkingSignatureRestoreResult {
	result := thinkingSignatureRestoreResult{Body: body}
	if s == nil || s.settingService == nil {
		return result
	}
	settings := s.settingService.GetThinkingSignatureEngineSettings(ctx)
	if !settings.Enabled || settings.Mode != ThinkingSignatureModeRewrite {
		return result
	}
	messages := gjson.GetBytes(body, "messages").Array()
	if len(messages) == 0 {
		return result
	}
	store := s.thinkingSignatureStore()
	engine := s.thinkingSigRuntime.engineFor(s.thinkingSigRuntime.effectiveSecret(settings.Secret))
	out := body
	for mi, message := range messages {
		content := message.Get("content")
		if !content.IsArray() {
			continue
		}
		for bi, block := range content.Array() {
			kind := block.Get("type").String()
			if kind != "thinking" && kind != "redacted_thinking" {
				continue
			}
			// redacted_thinking 的载荷字段叫 data，不是 signature。
			// 它同样是密文，同样只在产出账号内可解，所以对本引擎来说一律原样放行：
			// 我们从不生成 redacted_thinking，见到了就说明是上游真块。
			if kind == "redacted_thinking" {
				continue
			}
			// 官方对 thinking 块区分「字段缺失」和「空字符串」：
			//   signature: ""       → 200 放行（官方实测确认）
			//   没有 signature 字段 → 400 messages.N.content.M.thinking.signature: Field required
			// gjson 对缺失字段返回空串，所以必须用 Exists() 分开判断，否则两者会被
			// 当成同一件事放行，缺字段的请求就会绕过官方的 schema 校验。
			signatureField := block.Get("signature")
			if !signatureField.Exists() {
				result.Unknown++
				if result.RejectedAt == "" {
					result.RejectedAt = fmt.Sprintf("messages.%d.content.%d", mi, bi)
					result.RejectReason = thinkingSignatureFieldMissing
				}
				continue
			}
			signature := strings.TrimSpace(signatureField.String())
			if signature == "" {
				// 空签名官方放行，这里保持一致，不做任何处理。
				continue
			}
			if real, err := store.GetThinkingSignatureMapping(ctx, signature); err == nil && real != "" {
				next, setErr := sjson.SetBytes(out, fmt.Sprintf("messages.%d.content.%d.signature", mi, bi), real)
				if setErr != nil {
					continue
				}
				out = next
				result.Restored++
				continue
			}
			if !engine.HasFingerprint(signature) {
				// 盐里没有本引擎指纹，说明客户端手里是上游真签名（比如换签开关中途才打开），
				// 或者压根不是这条线路签的。原样放行，不碰。
				continue
			}
			// 走到这里说明签名确实出自本引擎，但映射表里查不到，或者被改过。
			// 前者是 TTL 到期/换部署，后者是篡改——两种都不能上送上游。
			// 是我们签的却查不到对应真签名：TTL 到期或换了部署。此时无法还原。
			result.Unknown++
			if rejectUnknown && result.RejectedAt == "" {
				result.RejectedAt = fmt.Sprintf("messages.%d.content.%d", mi, bi)
				result.RejectReason = thinkingSignatureMappingMissing
			}
		}
	}
	result.Body = out
	return result
}
