package service

import (
	"bytes"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Claude max_tokens=0 预warm 语义对齐。
//
// 官方文档（prompt-caching#pre-warming-the-cache）：
//
//	Set `max_tokens: 0`. The API reads your prompt into the model and writes the
//	cache at any `cache_control` breakpoint, then returns immediately without
//	generating any output. The response has an empty `content` array,
//	`stop_reason: "max_tokens"`, and a fully populated `usage` block.
//	Zero output tokens are billed.
//
// 即 max_tokens=0 不是"零预算生成"，而是"只做 prefill + 写缓存，不生成"。
//
// 上游（new-api 系）把它当成普通的整数上限，结果照样生成正文（实测
// claude-opus-5-5 返回 228 output_tokens、thinking 198、stop_reason=end_turn）。
// 客户端按官方语义预期拿空 content，实际拿到一段正文：
//   - 输出 token 被计费，官方不会计
//   - stop_reason 不是 max_tokens，长度截断判据全部失配
//
// 因此网关在发往上游前把 max_tokens=0 抬到 1（保证上游返回极短输出），
// 并在响应侧按官方语义改写：content 置空、stop_reason 改 max_tokens、
// output_tokens 归零、保留 usage 里的缓存读写计数。
// 缓存写入由上游真实执行，计费字段原样透传，因此不会与上游账目对不上。

const (
	ctxClaudePrewarm = "claude_prewarm_zero_max_tokens"
)

// claudePrewarmMaxTokens 抬升后的上游 max_tokens。取 1 是为了让上游尽可能
// 少生成，响应侧反正会被改写掉。
const claudePrewarmMaxTokens = 1

// isClaudePrewarmRequest 判断是否为正式的 max_tokens=0 预warm 请求。
//
// 官方对这些组合返回 invalid_request_error（max_tokens=0 无法产生它们要求的
// 输出），因此它们不属于 prewarm，应按普通请求处理让上游自己报错：
//   - stream: true
//   - thinking.type: "enabled"
//   - output_config.format
//   - tool_choice 为 {"type":"tool"} 或 {"type":"any"}
func isClaudePrewarmRequest(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	mt := gjson.GetBytes(body, "max_tokens")
	if !mt.Exists() || mt.Type != gjson.Number || mt.Int() != 0 {
		return false
	}
	if gjson.GetBytes(body, "stream").Bool() {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").String()), "enabled") {
		return false
	}
	if fmtExists := gjson.GetBytes(body, "output_config.format"); fmtExists.Exists() && fmtExists.Type != gjson.Null {
		return false
	}
	toolChoiceType := strings.TrimSpace(gjson.GetBytes(body, "tool_choice.type").String())
	if toolChoiceType == "tool" || toolChoiceType == "any" {
		return false
	}
	return true
}

// emulateClaudePrewarm 把 max_tokens=0 抬成 1 交给上游，并登记 ctx 供响应侧改写。
// 未命中 prewarm 语义时原样返回。
func emulateClaudePrewarm(c *gin.Context, body []byte) []byte {
	if c == nil || !isClaudePrewarmRequest(body) {
		return body
	}
	out, err := sjson.SetBytes(body, "max_tokens", claudePrewarmMaxTokens)
	if err != nil {
		return body
	}
	// 官方 prewarm 必须真实写缓存，thinking 配置会影响 prompt 渲染（官方文档：
	// "Use the same thinking configuration ... as your follow-up requests"），
	// 因此这里不改 thinking，只改 max_tokens。
	c.Set(ctxClaudePrewarm, true)
	return out
}

// emulatedClaudePrewarm 判断本次请求是否走了 prewarm 仿真。
func emulatedClaudePrewarm(c *gin.Context) bool {
	if c == nil {
		return false
	}
	value, ok := c.Get(ctxClaudePrewarm)
	if !ok {
		return false
	}
	flag, _ := value.(bool)
	return flag
}

// injectEmulatedClaudePrewarm 在非流式响应上按官方语义改写 prewarm 结果：
// content 置空、stop_reason=max_tokens、output_tokens=0。
// usage 里的 cache_creation_input_tokens / cache_read_input_tokens 原样保留，
// 因为缓存确实被写了，那部分费用官方同样会收。
func injectEmulatedClaudePrewarm(c *gin.Context, body []byte) []byte {
	if !emulatedClaudePrewarm(c) || len(body) == 0 {
		return body
	}
	if gjson.GetBytes(body, "type").String() != "message" {
		return body
	}
	out := body
	if next, err := sjson.SetBytes(out, "content", []any{}); err == nil {
		out = next
	}
	if next, err := sjson.SetBytes(out, "stop_reason", "max_tokens"); err == nil {
		out = next
	}
	if next, err := sjson.SetBytes(out, "stop_sequence", nil); err == nil {
		out = next
	}
	if next, err := sjson.SetBytes(out, "usage.output_tokens", 0); err == nil {
		out = next
	}
	if next, err := sjson.SetBytes(out, "usage.output_tokens_details.thinking_tokens", 0); err == nil {
		out = next
	}
	return out
}

// claudePrewarmStreamMessageStart 供流式路径复用：prewarm 请求若被上游当成
// 流式处理，message_start 之后不应再下发任何 content_block_delta。
func claudePrewarmStreamRewriteMessageStart(c *gin.Context, data string) (string, bool) {
	if !emulatedClaudePrewarm(c) || len(data) == 0 {
		return data, false
	}
	if gjson.Get(data, "type").String() != "message_start" {
		return data, false
	}
	out := data
	if next, err := sjson.Set(out, "message.content", []any{}); err == nil {
		out = next
	}
	if next, err := sjson.Set(out, "message.stop_reason", "max_tokens"); err == nil {
		out = next
	}
	if next, err := sjson.Set(out, "message.usage.output_tokens", 0); err == nil {
		out = next
	}
	if next, err := sjson.Set(out, "message.usage.output_tokens_details.thinking_tokens", 0); err == nil {
		out = next
	}
	return out, true
}

// claudePrewarmShouldDropEvent 判断流式事件是否应被丢弃。
// 官方 prewarm 不产生任何内容块，因此 content_block_* 与 message_delta 里的
// 文本增量都不应透给客户端；只保留 message_start / message_stop。
func claudePrewarmShouldDropEvent(c *gin.Context, eventType string) bool {
	if !emulatedClaudePrewarm(c) {
		return false
	}
	switch eventType {
	case "content_block_start", "content_block_delta", "content_block_stop", "message_delta":
		return true
	}
	return false
}

var _ = bytes.TrimSpace
