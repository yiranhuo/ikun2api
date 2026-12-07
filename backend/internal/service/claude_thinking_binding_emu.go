package service

import (
	"encoding/json"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 网关侧 thinking-binding-controls（前缀绑定）仿真。
//
// 官方 thinking-binding-controls-2026-08-01 提供了 block_binding：
//
//	thinking: {
//	  type: "adaptive",
//	  block_binding: { prefix_mismatch_behavior: "drop_block" | "reject" }
//	}
//
// 其中 drop_block 表示"前缀变了就把失效的 thinking 块丢掉，而不是整单 400"。
// 真上游会因为 system/tools 变更导致所有历史 thinking 块前缀校验失败，
// 在 drop_block 语义下它应该自己丢掉这些块、正常作答，并在响应里回一张
// input_transformations 回执：
//
//	"input_transformations": [{"type": "thinking_dropped"}]
//
// 中转网关常见的做法是：缺 beta 就把 block_binding 剥掉（见
// sanitizeAnthropicBodyForBetaTokens），于是 drop_block 语义丢失，
// 历史 thinking 块原样送去上游 → 关键前缀不匹配 → 400 或 200 但没有回执。
//
// 这里做的是等价实现：客户端显式带了 thinking-binding-controls beta 且声明
// prefix_mismatch_behavior=drop_block 时，在网关侧直接把历史 thinking 块删掉，
// 并在响应阶段补上 input_transformations 回执。没有声明 drop_block 时一律
// 不动（reject 语义要保持客户端自己的判断）。
const (
	ctxClaudeThinkingDropped = "claude_thinking_dropped"

	// claudeThinkingBindingDropBlock 是触发"网关侧丢块"的行为值。
	claudeThinkingBindingDropBlock = "drop_block"
)

// claudeThinkingDroppedEmulation 记录本次请求是否执行过历史 thinking 块丢弃。
type claudeThinkingDroppedEmulation struct {
	Dropped int
}

func emulatedClaudeThinkingDropped(c *gin.Context) *claudeThinkingDroppedEmulation {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(ctxClaudeThinkingDropped)
	if !ok {
		return nil
	}
	emu, _ := raw.(*claudeThinkingDroppedEmulation)
	if emu == nil || emu.Dropped <= 0 {
		return nil
	}
	return emu
}

// emulateClaudeThinkingDropBlock 按 block_binding.prefix_mismatch_behavior=drop_block
// 语义在网关侧丢弃历史 thinking 块，返回改写后的 body。
//
// 触发条件（全部满足才动手，否则原样返回）：
//  1. 客户端显式带了 thinking-binding-controls-* beta；
//  2. 请求声明了 thinking.block_binding.prefix_mismatch_behavior=drop_block；
//  3. messages 历史里确实存在 thinking / redacted_thinking 块。
func emulateClaudeThinkingDropBlock(c *gin.Context, body []byte) []byte {
	if c == nil || len(body) == 0 {
		return body
	}
	wantsBeta := gatewayFidelityRequestWantsThinkingBinding(c, body)
	behavior := strings.TrimSpace(
		gjson.GetBytes(body, "thinking.block_binding.prefix_mismatch_behavior").String(),
	)
	if !wantsBeta {
		return body
	}
	if !strings.EqualFold(behavior, claudeThinkingBindingDropBlock) {
		return body
	}

	// 语义接管之后 thinking.block_binding 这个字段本身必须从出站 body 里摘掉。
	//
	// 原因：block_binding 是 thinking-binding-controls-2026-08-01 的字段，官方上游
	// 认它；但大量中转上游只认 beta token 不认字段，带上就整单 400：
	//   thinking.adaptive.block_binding: Extra inputs are not permitted
	// 而 sanitizeAnthropicBodyForBetaTokens 的判据是「header 里有 beta 就保留字段」，
	// 于是客户端越规范（beta + block_binding 都给），越会被上游拒。
	// 网关既然已经在本地实现了 drop_block 语义，这个声明字段就没有再送上游的必要。
	out := stripClaudeThinkingBlockBinding(body)

	// 重试链路会对同一请求多次调用：已经丢过一次就不重复解析。
	if emulatedClaudeThinkingDropped(c) != nil {
		return out
	}

	filtered, dropped, ok := dropHistoryThinkingBlocks(out)
	if !ok || dropped == 0 {
		// 没有可丢的历史块：字段仍然要摘掉（否则上游 400），但不出回执 ——
		// 官方也只在真的丢了块时才带 input_transformations。
		return out
	}
	// 「系统提示也变了」这件事网关无法判断前缀哈希，但 drop_block 的语义就是
	// 「不确定就丢」，丢了对客户端没有副作用：thinking 块本来就只是回放凭证。
	c.Set(ctxClaudeThinkingDropped, &claudeThinkingDroppedEmulation{Dropped: dropped})
	logger.LegacyPrintf("service.gateway", "[thinking binding] dropped thinking blocks=%d (drop_block)", dropped)
	return filtered
}

// stripClaudeThinkingBlockBinding 删掉 thinking.block_binding 字段。
// 只删这一个子字段，thinking.type / thinking.display / thinking.budget_tokens 全部保留。
func stripClaudeThinkingBlockBinding(body []byte) []byte {
	if len(body) == 0 || !gjson.GetBytes(body, "thinking.block_binding").Exists() {
		return body
	}
	stripped, err := sjson.DeleteBytes(body, "thinking.block_binding")
	if err != nil {
		return body
	}
	logger.LegacyPrintf("service.gateway", "[thinking binding] stripped thinking.block_binding before upstream (emulated locally)")
	return stripped
}

// dropHistoryThinkingBlocks 删除 messages 里所有 thinking / redacted_thinking 块。
// 返回 (改写后的 body, 丢弃块数, 是否发生变化)。
//
// 注意两条边界：
//   - 只删 thinking 块，text / tool_use / tool_result / image 一律保留；
//   - 一条 message 的 content 全是 thinking 块时，整条 message 一起删掉，
//     否则上游会收到一条 content 为空的 assistant 消息。
func dropHistoryThinkingBlocks(body []byte) ([]byte, int, bool) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return body, 0, false
	}
	messages, ok := req["messages"].([]any)
	if !ok || len(messages) == 0 {
		return body, 0, false
	}

	dropped := 0
	kept := make([]any, 0, len(messages))
	for _, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			kept = append(kept, m)
			continue
		}
		blocks, ok := mm["content"].([]any)
		if !ok {
			kept = append(kept, m)
			continue
		}
		filtered := make([]any, 0, len(blocks))
		removedHere := 0
		for _, block := range blocks {
			if bm, ok := block.(map[string]any); ok {
				if bt, _ := bm["type"].(string); bt == "thinking" || bt == "redacted_thinking" {
					removedHere++
					continue
				}
			}
			filtered = append(filtered, block)
		}
		if removedHere == 0 {
			kept = append(kept, m)
			continue
		}
		dropped += removedHere
		if len(filtered) == 0 {
			// content 全是 thinking 块：整条消息丢掉，避免发出空 content。
			continue
		}
		mm["content"] = filtered
		kept = append(kept, mm)
	}
	if dropped == 0 {
		return body, 0, false
	}
	req["messages"] = kept
	out, err := json.Marshal(req)
	if err != nil {
		return body, 0, false
	}
	return out, dropped, true
}

// injectClaudeThinkingDroppedTransform 把 input_transformations 回执写进响应体。
// 官方只在真的丢了块时才带这个字段，没丢时响应里没有它。
func injectClaudeThinkingDroppedTransform(c *gin.Context, body []byte) []byte {
	if c == nil || len(body) == 0 {
		return body
	}
	if gjson.GetBytes(body, "type").String() != "message" {
		// 流式响应在 handleStreaming 路径上单独处理；这里只改非流式 / 聚合后的完整 message。
		return body
	}
	emu := emulatedClaudeThinkingDropped(c)
	if emu == nil {
		return body
	}
	// 上游带 thinking-binding-controls beta 时会自带一个空数组，此时必须覆盖成
	// 真实回执；只有上游已经给了非空回执才跳过。
	if existing := gjson.GetBytes(body, "input_transformations"); existing.IsArray() && len(existing.Array()) > 0 {
		logger.LegacyPrintf("service.gateway", "[thinking binding] inject skip: upstream already reported %d", len(existing.Array()))
		return body
	}
	encoded, err := json.Marshal([]map[string]any{{"type": "thinking_dropped"}})
	if err != nil {
		return body
	}
	out, err := sjson.SetRawBytes(body, "input_transformations", encoded)
	if err != nil {
		return body
	}
	return out
}

// injectClaudeThinkingDroppedTransformStream 处理流式 message_start 的 data 行。
// 上游带 thinking-binding-controls beta 时会自带 input_transformations（通常是空数组），
// 网关真丢块时必须把 message.input_transformations 覆盖成 [{"type":"thinking_dropped"}]，
// 否则客户端看到空数组会认为没有块被丢弃。未丢块时不动，保持上游原值。
func injectClaudeThinkingDroppedTransformStream(c *gin.Context, data string) (string, bool) {
	if c == nil || data == "" {
		return data, false
	}
	if emulatedClaudeThinkingDropped(c) == nil {
		return data, false
	}
	if existing := gjson.Get(data, "message.input_transformations"); existing.IsArray() && len(existing.Array()) > 0 {
		return data, false
	}
	rewritten, err := sjson.Set(data, "message.input_transformations", []map[string]any{{"type": "thinking_dropped"}})
	if err != nil {
		return data, false
	}
	return rewritten, true
}
