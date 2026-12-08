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
	// thinkingSignatureContentMismatch：签名是我们签的，但配套的 thinking 正文被换过。
	thinkingSignatureContentMismatch = "content_mismatch"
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
	requestModel string,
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
	// 正文绑定校验受面板 bind_thinking_content 控制，默认开。
	// 关掉后只做「假签名 → 真签名」还原，不校验思考正文是否被替换。
	bindContent := settings.BindThinkingContent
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
			if mapped, err := store.GetThinkingSignatureMapping(ctx, signature); err == nil && mapped != "" {
				real, binding, hasBinding := decodeThinkingSignatureMappingValue(mapped)
				// 绑定校验：正文被换掉、或拿别的模型的签名来冒用，都按无效签名拒绝。
				// 官方不查这两条（实测跨模型放行），但网关自己重签过就必须查，
				// 否则「假签名防伪」这一项永远是半残。
				if bindContent && hasBinding && binding.ThinkingSHA256 != "" &&
					binding.ThinkingSHA256 != thinkingSignatureThinkingDigest(block.Get("thinking").String()) {
					// 正文被换掉了：签名是我们签的，但它对应的思考内容不是这段。
					// 官方对这种篡改不报错（实测换正文回 200），网关既然自己重签过，
					// 就必须在这里拦住 —— 否则「签名防伪」只是摆设。
					//
					// 只校验正文，不校验模型：用户换模型继续同一段对话是正常操作，
					// 按模型拒绝会误伤这条主路径。
					result.Unknown++
					if rejectUnknown && result.RejectedAt == "" {
						result.RejectedAt = fmt.Sprintf("messages.%d.content.%d", mi, bi)
						result.RejectReason = thinkingSignatureContentMismatch
					}
					continue
				}
				next, setErr := sjson.SetBytes(out, fmt.Sprintf("messages.%d.content.%d.signature", mi, bi), real)
				if setErr != nil {
					continue
				}
				out = next
				result.Restored++
				continue
			}
			if !engine.IsOursLenient(signature) {
				// 认不出是我们的签名，但有三种截然不同的原因，必须分开处理：
				//   a) 结构完好、是别人的签名   → 上游真签名，原样放行
				//   b) 结构完好、密文 MAC 不符 → 我们的签名被改过，拒绝
				//   c) 结构都解不出（乱码）    → 拒绝
				//
				// 早先这里一律 continue，于是「等长随机 base64」和「改坏结构」
				// 都能拿到 200 —— 官方对这两种都是 400。
				// V55 一族（opus-5-5 / sonnet-5-5 / haiku-5-5）meta 里没有盐，
				// 指纹靠 seg2/seg3/seg4 三处冗余承载，见 hasV55FingerprintMajority。
				decoded, decodeErr := DecodeThinkingSignature(signature)
				if decodeErr != nil {
					// 结构解不出：交给上游判，不要本地否决。
					//
					// 早先这里直接拒绝，理由是「上游产的一定是合法 protobuf，解不出
					// 就不是上游真签名」。这个假设是错的：上游有不止一种签名外壳
					// （Bedrock 通道 / 中转站的二次封装），我们的 decoder 只认自己
					// 熟悉的那几种，遇到陌生外壳会解失败。
					//
					// 本地拒绝的代价是真实的：上游原本会回
					//   messages.N.content.M: Invalid `signature` in `thinking` block (request id: ...)
					// 这种带上游请求 ID 的原生文案，被我们替换成一句干净的、
					// 没有任何追踪线索的本地字符串。客户侧看到的就是「网关自己造了个
					// 壳」——错误码对、文案能背，但拿这个文案去问上游人工客服，
					// 上游查不到任何记录。
					//
					// 放行的安全性由上游兜底：真正的坏签名（改字节 / 全零 / 随机 /
					// 掐半截）上游一律 400，实测无例外。而真签名上游 200，
					// 本来也不该被我们拦。
					continue
				}
				if !engine.ForgedByUs(decoded) {
					// 结构合法、也确实不是我们的签名 → 上游真签名，放行。
					continue
				}
				result.Unknown++
				if rejectUnknown && result.RejectedAt == "" {
					result.RejectedAt = fmt.Sprintf("messages.%d.content.%d", mi, bi)
					result.RejectReason = thinkingSignatureMappingMissing
				}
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
