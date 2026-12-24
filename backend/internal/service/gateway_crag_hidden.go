package service

import (
	"context"
	"time"

	"github.com/MACOS-DO/sub4api/internal/cragkernel"
	"github.com/MACOS-DO/sub4api/internal/personamask"
	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
)

// cragPersonaHideEnabledFor 判断本次请求是否需要「隐藏注入」（扣减注入 persona 的
// usage + 从响应文本/流里抹掉注入的 persona 提示词）。
//
// 两个条件同时成立：
//   - 该预设未被管理端显式关闭（crag.usage_passthrough_presets[preset] 缺省
//     = 开启；显式 false 才回到原样透传）；
//   - 调用方不是官方 Claude Code 客户端（四闸命中的官方客户端不扣不遮）。
func cragPersonaHideEnabledFor(ctx context.Context, c *gin.Context, settings *slotkernel.SlotKernelSettings, preset cragkernel.PersonaPreset) bool {
	if !cragkernel.PersonaHideEnabled(settings, preset) {
		return false
	}
	if IsClaudeCodeClient(ctx) {
		return false
	}
	if c != nil && c.GetBool(string(ctxkey.NativeClaudePassthrough)) {
		return false
	}
	return true
}

// cragResolvePersonaHide 计算本轮的隐藏注入计划（注入块 token 估算 + 响应遮罩配置）。
// 调用方传入已经解析好的 prompt_spec（与内核 Synthesize 使用同一份 spec）。
func cragResolvePersonaHide(ctx context.Context, c *gin.Context, settings *slotkernel.SlotKernelSettings, preset cragkernel.PersonaPreset, spec *cragkernel.PromptSpec, turn *slotkernel.SlotTurn) cragkernel.HideMask {
	if turn == nil || spec == nil {
		return cragkernel.HideMask{}
	}
	enabled := cragPersonaHideEnabledFor(ctx, c, settings, preset)
	if !enabled {
		return cragkernel.HideMask{}
	}
	return cragkernel.ResolveCragPersonaHideForTurn(settings, preset, spec, turn.SystemBlocks, turn.Text, turn.ToolResults, turn.Tools, false, time.Now())
}

// cragMaskAndHidePayload 对非流式响应体做响应遮罩（抹掉注入的 persona 文本）
// 并按计划扣减 usage。raw 是内核产出的原始 Anthropic JSON。
func cragMaskAndHidePayload(hide cragkernel.HideMask, payload []byte) []byte {
	if !hide.Enabled {
		return payload
	}
	if hide.Mask != nil && !hide.Mask.Empty() {
		payload = personamask.MaskResponseBody(hide.Mask, payload)
	}
	return personamask.HideUsageInBody(payload, hide.Plan)
}

// cragHideClaudeUsage 把同一份扣减计划应用到 ForwardResult.Usage（写入 usage_logs
// 的计费口径），使账本与客户端看到的 usage 一致。
func cragHideClaudeUsage(hide cragkernel.HideMask, u ClaudeUsage) ClaudeUsage {
	if !hide.Enabled {
		return u
	}
	m := map[string]any{
		"input_tokens":                int(u.InputTokens),
		"output_tokens":               int(u.OutputTokens),
		"cache_creation_input_tokens": int(u.CacheCreationInputTokens),
		"cache_read_input_tokens":     int(u.CacheReadInputTokens),
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": int(u.CacheCreation5mTokens),
			"ephemeral_1h_input_tokens": int(u.CacheCreation1hTokens),
		},
	}
	personamask.ApplyPlanToMap(m, hide.Plan)
	asInt := func(v any) int {
		switch n := v.(type) {
		case int:
			return n
		case int64:
			return int(n)
		case float64:
			return int(n)
		}
		return 0
	}
	u.InputTokens = asInt(m["input_tokens"])
	u.CacheCreationInputTokens = asInt(m["cache_creation_input_tokens"])
	u.CacheReadInputTokens = asInt(m["cache_read_input_tokens"])
	if cc, ok := m["cache_creation"].(map[string]any); ok {
		u.CacheCreation5mTokens = asInt(cc["ephemeral_5m_input_tokens"])
		u.CacheCreation1hTokens = asInt(cc["ephemeral_1h_input_tokens"])
	}
	return u
}

// cragHiddenSSEWriter 返回包装后的 SSE 写出器：流式事件先经响应遮罩/usage 扣减
// 状态机，再落到下游 writer。hide 未启用时原样返回 base。
func cragHiddenSSEWriter(hide cragkernel.HideMask, base slotkernel.SSEWriter) (*personamask.SSEWriter, slotkernel.SSEWriter) {
	if !hide.Enabled || base == nil {
		return nil, base
	}
	pm := personamask.NewSSEWriter(hide.Mask, hide.Plan, func(event string, data []byte) error {
		return base.WriteSSE(event, data)
	})
	return pm, pm
}
