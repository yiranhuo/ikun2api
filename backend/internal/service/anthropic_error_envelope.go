package service

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 本文件负责让网关自己产生的错误响应与官方 Anthropic 逐字节一致。
//
// 官方 400（实测 scitrace 直通上游的原样响应）：
//
//	{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid `signature` in `thinking` block"},"request_id":"req_011Chk3rSs5o31oG0goBVzkg"}
//
// 三条要点：
//  1. message 里不含 request id（中转站 saviour 会把这些拼进 message，那是它自己加工的）
//  2. request_id 是**顶层字段**，不是放在 error 里
//  3. request_id 形态为 "req_" + 24 字符 base62，正文编码时间

const (
	// anthropicRequestIDPrefix 是官方请求 ID 的前缀。
	anthropicRequestIDPrefix = "req_"
	// anthropicMessageIDPrefix 是官方消息 ID 的前缀。
	anthropicMessageIDPrefix = "msg_"

	// anthropicIDBodyLen 是官方 ID 去掉前缀后的正文长度（24 字符）。
	anthropicIDBodyLen = 24
	// anthropicIDTimeChars 是官方 ID 正文里承载时间片的字符数（实测 9）。
	// 官方把 24 字符切成「9 字符时间片 + 15 字符随机」，
	// 时间片单调递增，随机段每次都不同。
	anthropicIDTimeChars = 9
	// anthropicIDTimeBucketMS 是官方时间片的刻度（实测约 195ms 一格）。
	// 用 195 而不是 200：按 195 切分时 12 个采样点反推的偏移极差为 2，
	// 按 200 切分时要到 4，说明官方用的是非整百的刻度。
	anthropicIDTimeBucketMS = 195
	// anthropicIDTimeOffset 是官方时间片相对 Unix 毫秒的固定偏移。
	// 由 12 个真实采样点反解得到，跨请求稳定（极差 ≤2）。
	anthropicIDTimeOffset = 3580841766292
)

// anthropicIDAlphabet 是官方 ID 使用的 base62 字母表：数字 + 大写 + 小写。
const anthropicIDAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

var (
	// anthropicIDRandMu 保护下面的随机源读取。
	// crypto/rand 本身并发安全，这里只是让每次取随机字节的调用点集中。
	anthropicIDRandMu sync.Mutex
)

// encodeAnthropicBase62 把整数编码成官方使用的 base62（无填充）。
func encodeAnthropicBase62(value uint64) string {
	if value == 0 {
		return "0"
	}
	buf := make([]byte, 0, 16)
	for value > 0 {
		buf = append(buf, anthropicIDAlphabet[value%62])
		value /= 62
	}
	// 上面是从低位往高位追加，反转一次。
	for i, j := 0, len(buf)-1; i < j; i, j = i+1, j-1 {
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf)
}

// anthropicIDTimeSegment 生成官方 ID 里的时间片段（9 字符 base62）。
//
// 官方每个请求的时间片严格单调递增，粒度约 195ms。这里按同样的粒度取值，
// 于是连续两次请求得到的时间片也和官方一样会递增或持平。
func anthropicIDTimeSegment(now time.Time) string {
	bucket := uint64(now.UnixMilli()/anthropicIDTimeBucketMS) + anthropicIDTimeOffset
	seg := encodeAnthropicBase62(bucket)
	// 官方该段固定 9 字符；正常年份不会超长，超长说明系统时间异常，退化成定长截断。
	if len(seg) > anthropicIDTimeChars {
		return seg[len(seg)-anthropicIDTimeChars:]
	}
	for len(seg) < anthropicIDTimeChars {
		seg = "0" + seg
	}
	return seg
}

// anthropicIDRandomSegment 生成官方 ID 里的随机段（15 字符 base62）。
func anthropicIDRandomSegment(chars int) string {
	if chars <= 0 {
		return ""
	}
	// 每字符需要 log2(62)≈5.954 bit，取 6 bit 采样再丢弃落在 62..63 的值，
	// 保证分布均匀且与官方一样只由字母表内字符组成。
	out := make([]byte, 0, chars)
	buf := make([]byte, 64)
	for len(out) < chars {
		anthropicIDRandMu.Lock()
		_, err := rand.Read(buf)
		anthropicIDRandMu.Unlock()
		if err != nil {
			// 随机源不可用时退化为时间派生，绝不返回空 ID。
			seed := uint64(time.Now().UnixNano())
			for len(out) < chars {
				seed = seed*6364136223846793005 + 1442695040888963407
				v := seed >> 58 // 6 bit
				if v < 62 {
					out = append(out, anthropicIDAlphabet[v])
				}
			}
			break
		}
		for _, b := range buf {
			v := b & 0x3f // 6 bit
			if v >= 62 {
				continue
			}
			out = append(out, anthropicIDAlphabet[v])
			if len(out) >= chars {
				break
			}
		}
	}
	return string(out)
}

// NewAnthropicRequestID 生成一个与官方同形的请求 ID：req_ + 24 字符。
func NewAnthropicRequestID() string {
	return NewAnthropicRequestIDAt(time.Now())
}

// NewAnthropicRequestIDAt 用指定时间生成请求 ID，便于测试固定时间片。
func NewAnthropicRequestIDAt(now time.Time) string {
	return anthropicRequestIDPrefix +
		anthropicIDTimeSegment(now) +
		anthropicIDRandomSegment(anthropicIDBodyLen-anthropicIDTimeChars)
}

// NewAnthropicMessageID 生成一个与官方同形的消息 ID：msg_ + 24 字符。
func NewAnthropicMessageID() string {
	return NewAnthropicMessageIDAt(time.Now())
}

// NewAnthropicMessageIDAt 用指定时间生成消息 ID。
func NewAnthropicMessageIDAt(now time.Time) string {
	return anthropicMessageIDPrefix +
		anthropicIDTimeSegment(now) +
		anthropicIDRandomSegment(anthropicIDBodyLen-anthropicIDTimeChars)
}

// requestIDContextKey 是放在 gin.Context 里的请求 ID 键。
const requestIDContextKey = "anthropic_request_id"

// upstreamRequestIDContextKey 存上游那一次真实请求的 ID。
//
// 它可能不是官方形态（中转层常回 UUID），所以只进日志与使用记录的
// upstream_request_id 字段，不写进响应体——响应体里用的是官方 req_ 形态。
const upstreamRequestIDContextKey = "anthropic_upstream_request_id"

// ensureAnthropicRequestID 取出（或首次生成）本次请求的 ID。
// 同一个 HTTP 请求里所有错误响应共用同一个 ID，与官方行为一致。
func ensureAnthropicRequestID(c *gin.Context) string {
	if c == nil {
		return NewAnthropicRequestID()
	}
	if v, ok := c.Get(requestIDContextKey); ok {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	id := NewAnthropicRequestID()
	c.Set(requestIDContextKey, id)
	return id
}

// AnthropicRequestIDFromContext 供外部（如响应头注入）读取本次请求 ID。
func AnthropicRequestIDFromContext(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if v, ok := c.Get(requestIDContextKey); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// anthropicErrorEnvelope 是官方错误响应体的精确结构。
// 字段顺序与官方一致：type, error{type,message}, request_id。
type anthropicErrorEnvelope struct {
	Type      string                `json:"type"`
	Error     anthropicErrorPayload `json:"error"`
	RequestID string                `json:"request_id"`
}

// anthropicErrorPayload 是官方 error 对象的精确结构。
type anthropicErrorPayload struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// NewAnthropicErrorBody 构造一份与官方逐字节同形的错误响应体。
func NewAnthropicErrorBody(errType, message, requestID string) anthropicErrorEnvelope {
	if errType == "" {
		errType = "invalid_request_error"
	}
	if requestID == "" {
		requestID = NewAnthropicRequestID()
	}
	return anthropicErrorEnvelope{
		Type:      "error",
		Error:     anthropicErrorPayload{Type: errType, Message: message},
		RequestID: requestID,
	}
}

// writeAnthropicOfficialError 按官方格式写出错误响应。
//
// 与既有的 writeAnthropicError / writeGatewayErrorResponse 的差别只有一个：
// 多了顶层 request_id，并把 JSON 字段顺序固定成官方顺序。网关自己产生的
// 错误（而不是原样透传上游 body 的那些）都走这里。
func writeAnthropicOfficialError(c *gin.Context, statusCode int, errType, message string) {
	if c == nil {
		return
	}
	body := NewAnthropicErrorBody(errType, message, ensureAnthropicRequestID(c))
	if gatewaySSEStarted(c) {
		MarkOpsStreamError(c, body.Error.Type, body.Error.Message, statusCode)
		writeAnthropicSSEError(c, body)
		return
	}
	c.PureJSON(statusCode, body)
}

// writeAnthropicSSEError 按官方 SSE 帧格式写错误事件。
//
// 官方抓包是 `event: error\ndata: {...}\n\n`，冒号后有空格。
// gin 的 c.SSEvent 写成 `event:error\ndata:{...}`，冒号后没有空格——
// 单个空格在抓包比对里就是破绽，所以这里自己写字节。
func writeAnthropicSSEError(c *gin.Context, body anthropicErrorEnvelope) {
	payload, err := json.Marshal(body)
	if err != nil {
		payload = []byte(`{"type":"error","error":{"type":"api_error","message":"failed to encode error"},"request_id":""}`)
	}
	_, _ = c.Writer.WriteString("event: error\ndata: ")
	_, _ = c.Writer.Write(payload)
	_, _ = c.Writer.WriteString("\n\n")
	c.Writer.Flush()
}

// anthropicRequestIDFromUpstream 从上游响应头里取请求 ID，取不到就现生成。
// 官方在 400 里回的是自己的 request_id；我们透传上游 body 时如果 body 里
// 没有 request_id，就用这个补上，保证客户端看到的字段永远齐全。
func anthropicRequestIDFromUpstream(ctx context.Context, header func(string) string) string {
	_ = ctx
	if header != nil {
		for _, name := range []string{"request-id", "x-request-id", "anthropic-request-id"} {
			if v := header(name); v != "" {
				return v
			}
		}
	}
	return NewAnthropicRequestID()
}

// anthropicIDTimeFromSegment 反解一段 9 字符时间片对应的时刻，仅供测试与诊断。
func anthropicIDTimeFromSegment(seg string) (time.Time, bool) {
	var bucket uint64
	for _, ch := range []byte(seg) {
		idx := -1
		for i := 0; i < len(anthropicIDAlphabet); i++ {
			if anthropicIDAlphabet[i] == ch {
				idx = i
				break
			}
		}
		if idx < 0 {
			return time.Time{}, false
		}
		bucket = bucket*62 + uint64(idx)
	}
	if bucket < anthropicIDTimeOffset {
		return time.Time{}, false
	}
	ms := int64(bucket-anthropicIDTimeOffset) * anthropicIDTimeBucketMS
	return time.UnixMilli(ms), true
}

// 兼容性：某些平台用 8 字节大端表示随机数，这里提供一个小工具避免各处重复实现。
func anthropicIDRandomUint64() uint64 {
	var b [8]byte
	anthropicIDRandMu.Lock()
	_, _ = rand.Read(b[:])
	anthropicIDRandMu.Unlock()
	return binary.BigEndian.Uint64(b[:])
}
