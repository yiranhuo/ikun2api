package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 本文件解决一个关键问题：**request_id 必须来自真实来源，不能凭空造**。
//
// 官方对 request_id 的用法分两种情形，实测确认（scitrace / saviour）：
//
//  1. 上游真的返回了错误 → body 里的 request_id 是**上游那一次真实请求的 ID**。
//     我们透传 body 时必须原样保留上游给的 ID，绝不能换成自己生成的。
//  2. 请求根本没到上游（网关自己拒的：schema 校验、签名指纹不认）→ 官方在这种
//     情形下也会给一个 ID，它是**这次 HTTP 请求本身的 ID**。
//
// 因此这里按优先级取 ID：
//
//	上游 body 里的 request_id
//	→ 上游响应头 request-id / x-request-id / anthropic-request-id
//	→ 本次 HTTP 请求已分配过的 ID（gin.Context 里缓存的）
//	→ 只有以上全都没有时，才新生成一个与官方同形的 ID
//
// 换句话说：**能拿到真的就用真的，拿不到才造**。这样"替换成上游返回的"
// 这条要求在上游返回错误的路径上自然成立，而网关自己拦下的请求也不会
// 缺字段。

// requestIDHeaderNames 是上游可能用来回传请求 ID 的响应头，按优先级排列。
// 官方用 `request-id`，部分兼容层会把它映射成 `x-request-id` 或
// `anthropic-request-id`。
var requestIDHeaderNames = []string{
	"request-id",
	"x-request-id",
	"anthropic-request-id",
}

// upstreamRequestIDFromResponse 从上游响应里提取 request_id。
//
// 先看响应体（官方把 ID 放在 body 的 request_id 字段），再看响应头。
// 两个都没有就返回空串，由调用方决定回退策略。
func upstreamRequestIDFromResponse(body []byte, header http.Header) string {
	if len(body) > 0 {
		if id := strings.TrimSpace(gjson.GetBytes(body, "request_id").String()); id != "" {
			return id
		}
	}
	return upstreamRequestIDFromHeader(header)
}

// upstreamRequestIDFromHeader 只从响应头里取，用于失败重试等只拿到头的场景。
func upstreamRequestIDFromHeader(header http.Header) string {
	if header == nil {
		return ""
	}
	for _, name := range requestIDHeaderNames {
		if v := strings.TrimSpace(header.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

// looksLikeAnthropicID 判断一个 ID 是不是官方 req_/msg_ 那种形态。
//
// 官方形态 = "req_" / "msg_" 前缀 + 24 字符 base62。中转层常用 UUID
// （8-4-4-4-12）当 X-Request-Id，那不是官方形态，塞进 body 会一眼假。
func looksLikeAnthropicID(id string) bool {
	if !strings.HasPrefix(id, anthropicRequestIDPrefix) && !strings.HasPrefix(id, anthropicMessageIDPrefix) {
		return false
	}
	body := id[len(anthropicRequestIDPrefix):]
	if len(body) != anthropicIDBodyLen {
		return false
	}
	for _, r := range body {
		if !strings.ContainsRune(anthropicIDAlphabet, r) {
			return false
		}
	}
	return true
}

// resolveAnthropicRequestID 决定本次错误响应该用哪个 request_id。
//
// upstreamID 是上游给出的 ID（可能为空，比如本地拒绝时压根没请求上游）。
//
// 取舍（按用户要求"补成官方格式"）：
//
//	上游给的是官方形态（req_xxx）→ 直接用，那是最真的
//	上游给的是别的形态（UUID）  → 不用它，自己生成一个 req_xxx
//	                                上游那个 UUID 仍然进日志和 upstream_request_id，
//	                                排障时照样查得到"上游那一次到底是哪次"
//	上游什么都没给              → 生成
//
// 生成出来的 ID 会写进 body 和 context，使用记录从 body 里读同一个值，
// 所以客户端看到的和记录里存的天然一致。
func resolveAnthropicRequestID(c *gin.Context, upstreamID string) string {
	if id := strings.TrimSpace(upstreamID); looksLikeAnthropicID(id) {
		if c != nil {
			c.Set(requestIDContextKey, id)
		}
		return id
	}
	return ensureAnthropicRequestID(c)
}

// writeAnthropicOfficialErrorWithUpstreamID 用上游给的 request_id 写错误响应。
//
// 这是上游错误透传的唯一正确入口：body 里的 request_id 来自上游时用它，
// 上游没给才回退到本次请求的 ID。
func writeAnthropicOfficialErrorWithUpstreamID(
	c *gin.Context,
	statusCode int,
	errType, message string,
	upstreamID string,
) {
	if c == nil {
		return
	}
	body := NewAnthropicErrorBody(errType, message, resolveAnthropicRequestID(c, upstreamID))
	if gatewaySSEStarted(c) {
		MarkOpsStreamError(c, body.Error.Type, body.Error.Message, statusCode)
		writeAnthropicSSEError(c, body)
		return
	}
	c.PureJSON(statusCode, body)
}

// passthroughUpstreamErrorBody 把上游错误体原样写出，但在缺少 request_id 时补上。
//
// 上游 body 已经是官方结构时（含 request_id），一个字节都不改，直接写出去——
// 这是最"和官方一样"的做法：连 JSON 序列化的字段顺序都保持上游原样。
//
// 只有当上游 body 里没有 request_id 时才动手补：此时把 request_id 追加到
// 末尾（官方也是把它放最后），其余字段与字节顺序完全不动。
func passthroughUpstreamErrorBody(c *gin.Context, statusCode int, body []byte, header http.Header) {
	if c == nil {
		return
	}
	if len(body) == 0 {
		// 上游回了空 body：没有可透传的内容，也没有可补的 JSON 结构，
		// 原样把空 body 送出去，不编造文案（官方 400 的 body 永远是 JSON，
		// 空 body 只可能来自中间层，编文案反而更假）。
		writeRawAnthropicJSON(c, statusCode, body)
		return
	}
	if strings.TrimSpace(gjson.GetBytes(body, "request_id").String()) != "" {
		// 上游已经给了 request_id：原样写出，一个字节都不动。
		if id := strings.TrimSpace(gjson.GetBytes(body, "request_id").String()); id != "" {
			c.Set(requestIDContextKey, id)
		}
		writeRawAnthropicJSON(c, statusCode, body)
		return
	}
	upstreamID := upstreamRequestIDFromHeader(header)
	// 把上游那个 ID（哪怕只是 UUID）留在 context 里供日志取用，
	// 但 body 里写的是 resolveAnthropicRequestID 选出来的官方形态 ID。
	if strings.TrimSpace(upstreamID) != "" && c != nil {
		c.Set(upstreamRequestIDContextKey, strings.TrimSpace(upstreamID))
	}
	requestID := resolveAnthropicRequestID(c, upstreamID)
	patched, ok := injectRequestIDIntoJSON(body, requestID)
	if !ok {
		// 非 JSON（HTML 错误页之类）：补不了字段，原样透传。
		// 官方 400 的 body 一定是 JSON，非 JSON 只可能来自中间层，
		// 此时把原文改写成「官方信封」反而是最容易被识破的破绽。
		writeRawAnthropicJSON(c, statusCode, body)
		return
	}
	writeRawAnthropicJSON(c, statusCode, patched)
}

// UpstreamRequestIDFromContext 返回上游那一次真实请求的 ID（可能是 UUID 形态）。
//
// 它不写进 body（body 里用的是官方 req_ 形态），但会进日志与使用记录的
// upstream_request_id 字段——排障时要回答"这次到底打到了上游哪一次请求"，
// 靠的就是这个值。
func UpstreamRequestIDFromContext(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if v, ok := c.Get(upstreamRequestIDContextKey); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// writeRawAnthropicJSON 原样写出 JSON 字节，不做任何重新序列化，
// 保证字段顺序和转义形式与上游一致。
func writeRawAnthropicJSON(c *gin.Context, statusCode int, body []byte) {
	c.Data(statusCode, "application/json; charset=utf-8", body)
}

// injectRequestIDIntoJSON 在 JSON 对象末尾追加 request_id 字段。
//
// 用字节级操作而不是 unmarshal/marshal：后者会重排字段、把
// `\u003cnil\u003e` 这类转义改掉，一看就知道被中间层改过。
// 返回 false 表示 body 不是合法的单层 JSON 对象。
func injectRequestIDIntoJSON(body []byte, requestID string) ([]byte, bool) {
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, false
	}
	// 先确认整体是合法 JSON，避免把坏 body 拼出更坏的东西。
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return nil, false
	}
	if _, exists := probe["request_id"]; exists {
		return []byte(trimmed), true
	}
	encoded, err := json.Marshal(requestID)
	if err != nil {
		return nil, false
	}
	inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	var out strings.Builder
	out.Grow(len(trimmed) + len(encoded) + 16)
	out.WriteByte('{')
	if inner != "" {
		out.WriteString(inner)
		out.WriteByte(',')
	}
	out.WriteString(`"request_id":`)
	out.Write(encoded)
	out.WriteByte('}')
	return []byte(out.String()), true
}

// ensureRequestIDFromUpstreamBody 记录上游 body 里的 request_id 到 context，
// 供后续日志/响应头复用，不改变响应内容。
func ensureRequestIDFromUpstreamBody(c *gin.Context, body []byte) {
	if c == nil || len(body) == 0 {
		return
	}
	if id := strings.TrimSpace(gjson.GetBytes(body, "request_id").String()); id != "" {
		c.Set(requestIDContextKey, id)
	}
}

// requestIDForLogging 供日志使用：优先上游 ID，其次本次请求 ID。
func requestIDForLogging(ctx context.Context, c *gin.Context, upstreamID string) string {
	if id := strings.TrimSpace(upstreamID); id != "" {
		return id
	}
	if id := AnthropicRequestIDFromContext(c); id != "" {
		return id
	}
	_ = ctx
	return ""
}

// decodeBase64Lenient 是给签名相关逻辑共用的宽松 base64 解码。
func decodeBase64Lenient(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, true
	}
	if pad := len(s) % 4; pad != 0 {
		s += strings.Repeat("=", 4-pad)
		if b, err := base64.StdEncoding.DecodeString(s); err == nil {
			return b, true
		}
	}
	if b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, true
	}
	return nil, false
}
