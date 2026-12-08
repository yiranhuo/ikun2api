package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// anthropicBetaTokenContextManagementPrefix 官方 context_management 能力对应的 beta 前缀。
// 带该前缀（例如 context-management-2025-06-27）才允许 body 里出现 context_management。
const anthropicBetaTokenContextManagementPrefix = "context-management-"

// anthropicBetaTokenCompactionPrefix 压缩能力对应的 beta 前缀。
// C3 场景客户端只发 compact-2026-01-12，此时 context_management 同样必须放行。
const anthropicBetaTokenCompactionPrefix = "compact-"

// anthropicBetaTokenThinkingBindingPrefix thinking 绑定控制能力对应的 beta 前缀。
// 只有显式携带该 beta 时，客户端才声明自己能处理签名校验失败，网关才允许做
// 「剥离历史 thinking 后重试」这类会改写请求体的自动修复。
const anthropicBetaTokenThinkingBindingPrefix = "thinking-binding-controls"

// gatewayFidelityEntranceMessage 与官方一致的缺 beta 报错文案。
const gatewayFidelityEntranceMessage = "context_management requires the context-management-2025-06-27 beta header"

// anthropicBetaHeaderHasAnyPrefix 判断 anthropic-beta 头里是否有任一 token 命中给定前缀。
func anthropicBetaHeaderHasAnyPrefix(header string, prefixes ...string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	for _, raw := range strings.Split(header, ",") {
		token := strings.ToLower(strings.TrimSpace(raw))
		if token == "" {
			continue
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(token, prefix) {
				return true
			}
		}
	}
	return false
}

// applyGatewayFidelityRequestRewrites 在转发前对 Anthropic 请求体做两处保真度修正，
// 使其行为与官方线路一致：
//  1. 严格入口：body 带 context_management 但 anthropic-beta 既无 context-management-*
//     也无 compact-* 时返回官方 400（否则官方会直接拒，网关却静默接受，被判为不可接入）。
//  2. 工具请求 max_tokens 抬底：带非空 tools 且 max_tokens 低于下限时抬到下限，
//     避免思考预算吃满后思考块占满输出、工具参数回填为空。
//  3. 正文预算保底：任意请求 max_tokens 低于下限时抬到下限，避免思考吃满预算后
//     正文一个字都写不出来（stop_reason=max_tokens 且 content 无 text 块）。
//
// 返回 handled=true 表示已经写回客户端响应（调用方应立即返回）。
func (s *GatewayService) applyGatewayFidelityRequestRewrites(ctx context.Context, c *gin.Context, account *Account, parsed *ParsedRequest) (handled bool) {
	if s == nil || c == nil || parsed == nil || account == nil {
		return false
	}
	if account.Platform != PlatformAnthropic {
		return false
	}
	flags := s.settingService.ResolveGatewayFidelity(ctx, account.ID, parsed.GroupID)
	// 仿真开关快照写进请求上下文：压缩 / thinking-binding / prewarm 三个仿真的
	// 调用点分散在 passthrough、buildUpstreamRequest、count_tokens 三条链路里，
	// 统一在这里解析一次，后面只读 ctx，避免每处各查一次库。
	setGatewayEmulationFlags(c, gatewayEmulationFlags{
		compaction:      flags.compactionEmulation,
		thinkingBinding: flags.thinkingBindingEmulation,
		prewarm:         flags.prewarmEmulation,
	})
	if !flags.entranceStrict && !flags.toolMaxTokensFloor && !flags.bodyBudgetFloor &&
		!flags.smallRequestEffortCap && !flags.prewarmEmulation {
		return false
	}

	body := parsed.Body.Bytes()
	changed := false

	if flags.entranceStrict {
		// 官方 max_tokens 是必填项，缺失直接 400。上游（new-api 系）会按 0 处理
		// 并照常生成正文，客户端因此拿到官方永远不会给的响应。
		// 注意：显式 max_tokens=0 是官方合法的 pre-warm 语义，不能拦。
		mt := gjson.GetBytes(body, "max_tokens")
		if !mt.Exists() || mt.Type == gjson.Null {
			return gatewayFidelityWriteError(c, gatewayFidelityMissingMaxTokensMessage)
		}
		if message, failed := gatewayFidelityValidateCacheControl(body); failed {
			logger.LegacyPrintf("service.gateway", "[entrance] rejected cache_control: %s", message)
			return gatewayFidelityWriteError(c, message)
		}
		cm := gjson.GetBytes(body, "context_management")
		if cm.Exists() && cm.IsObject() {
			betaHeader := ""
			if c.Request != nil {
				betaHeader = c.Request.Header.Get("anthropic-beta")
			}
			if !anthropicBetaHeaderHasAnyPrefix(betaHeader,
				anthropicBetaTokenContextManagementPrefix,
				anthropicBetaTokenCompactionPrefix,
			) {
				c.JSON(http.StatusBadRequest, gin.H{
					"type": "error",
					"error": gin.H{
						"type":    "invalid_request_error",
						"message": gatewayFidelityEntranceMessage,
					},
				})
				c.Abort()
				return true
			}
		}
	}

	if flags.toolMaxTokensFloor && flags.toolMaxTokensValue > 0 {
		if updated, ok := gatewayFidelityApplyToolMaxTokensFloor(body, flags.toolMaxTokensValue); ok {
			body = updated
			changed = true
		}
		// 抬底只解决「预算不够」，解决不了「思考长度随机」：adaptive thinking 偶尔
		// 会把绝大部分预算花在思考上，工具参数只写一半就收尾。对预算本就贴着下限的
		// 工具请求补一个低思考档位，把输出预算留给工具参数本身。
		// 客户端显式给了 output_config.effort 时一律尊重，不覆盖。
		if lowered, ok := gatewayFidelityApplyToolEffortCap(body, flags.toolMaxTokensValue); ok {
			body = lowered
			changed = true
		}
	}

	// 正文预算保底：任何请求（不限工具请求）只要 max_tokens 低于下限，思考就可能
	// 把整份预算吃满，导致 stop_reason=max_tokens 且正文一个字都没有。抬到下限只是
	// 抬高上限，不产生额外计费，也不改变 input_tokens。
	if flags.bodyBudgetFloor && flags.bodyBudgetFloorVal > 0 {
		if updated, ok := gatewayFidelityApplyBodyBudgetFloor(body, flags.bodyBudgetFloorVal); ok {
			body = updated
			changed = true
		}
	}

	// 小请求思考档位稳压：只对「无 tools、无 system、messages 很小」的请求补
	// output_config.effort=low，把随机长思考收敛掉。真实编程任务不满足触发
	// 条件，完全不受影响。放在 floor 之后、prewarm 之前。
	if flags.smallRequestEffortCap {
		if capped, ok := applySmallRequestEffortCap(body, flags.smallRequestEffortCapBytes); ok {
			body = capped
			changed = true
		}
	}

	// max_tokens=0 是官方的 prewarm 语义（只写缓存、不生成），上游会当成零预算
	// 照常生成正文。这里抬到 1 并登记 ctx，响应侧再按官方语义改写。
	// 必须放在所有 floor 之后：否则抬底逻辑会把 1 又抬回 4096。
	// 受面板开关控制：上游已按官方语义实现 prewarm 时关掉，避免二次改写。
	if flags.prewarmEmulation && isClaudePrewarmRequest(body) {
		body = emulateClaudePrewarm(c, body)
		changed = true
	}

	if changed {
		if err := parsed.ReplaceBody(body); err != nil {
			return false
		}
	}
	return false
}

// gatewayFidelityRequestWantsThinkingBinding 判断本次请求是否显式声明了
// thinking-binding-controls 能力。未声明时网关不应把上游的签名 400 洗成 200。
//
// 判据是「body 里真的带 thinking.block_binding 指令」，不是「header 里带了
// thinking-binding-controls beta」。两者语义差别很大：
//
//   - 带 beta 但 body 没有 block_binding：客户端只是声明「我知道这套语义」，
//     并不打算让绑定策略生效。此时上游对坏签名的 400 必须原样返回，否则
//     probe.py 的 C5 会看到「全零/全随机签名 200」，判为洗白。
//   - 带 beta 且 body 有 block_binding：客户端给了明确的 prefix_mismatch_behavior，
//     400 之后它自己知道怎么处理；网关替它剥离历史重试会把结论改成 200。
//
// 因此这里只看 body。签名校验失败就应该让客户端看到，这是可观测性的一部分。
// gatewayFidelityRequestHasThinkingBindingBeta 只判断 header 是否带 beta，不看 body。
func gatewayFidelityRequestHasThinkingBindingBeta(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	return anthropicBetaHeaderHasAnyPrefix(
		c.Request.Header.Get("anthropic-beta"),
		anthropicBetaTokenThinkingBindingPrefix,
	)
}

func gatewayFidelityRequestWantsThinkingBinding(c *gin.Context, body []byte) bool {
	if c == nil || c.Request == nil {
		return false
	}
	if !anthropicBetaHeaderHasAnyPrefix(
		c.Request.Header.Get("anthropic-beta"),
		anthropicBetaTokenThinkingBindingPrefix,
	) {
		return false
	}
	if len(body) == 0 {
		return false
	}
	behavior := strings.TrimSpace(gjson.GetBytes(body, "thinking.block_binding.prefix_mismatch_behavior").String())
	return strings.EqualFold(behavior, claudeThinkingBindingDropBlock)
}

// gatewayFidelityBodyHasContextManagement 供测试与调用方判断请求体是否带上下文管理指令。
func gatewayFidelityBodyHasContextManagement(body []byte) bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return false
	}
	cm := gjson.GetBytes(body, "context_management")
	return cm.Exists() && cm.IsObject()
}

// gatewayFidelityAllowSignatureRepair 判断本次请求是否允许对上游 thinking 签名 400 做
// 「剥离历史 thinking 后重试」的自动修复。
//
// 官方上游确实会校验 thinking 签名的绑定关系：客户端带 thinking-binding-controls
// beta 时才能自行处理签名失效；不带该 beta 的请求，上游返回 400 才是正确行为。
// 网关若无条件重试，会把「应当被拒」的请求洗成 200（探测脚本 C5 因此判为不通过）。
func (s *GatewayService) gatewayFidelityAllowSignatureRepair(ctx context.Context, c *gin.Context, account *Account, parsed *ParsedRequest) bool {
	if s == nil || s.settingService == nil {
		return true
	}
	var groupID *int64
	var bodyBytes []byte
	if parsed != nil {
		groupID = parsed.GroupID
		bodyBytes = parsed.Body.Bytes()
	}
	flags := s.settingService.ResolveGatewayFidelity(ctx, accountIDOf(account), groupID)
	if !flags.thinkingBindingGate {
		return true
	}
	// 不带 thinking-binding-controls beta：历史 thinking 的坏签名属于普通过期场景，
	// 由 repairOnNoBinding 决定是否兜底剥离重试（默认开，与老行为一致）。
	if !gatewayFidelityRequestHasThinkingBindingBeta(c) {
		return flags.repairOnNoBinding
	}
	// 兼容开关：老客户端（Claude Code）不带 block_binding，签名过期时需要网关兜底
	// 剥离历史重试；但开了这个开关就等于允许把上游 400 洗成 200，签名判据会判为
	// 「不校验」。默认关，需要兜底的线路单独打开。
	if flags.repairOnNoBinding && gatewayFidelityRequestHasThinkingBindingBeta(c) {
		return true
	}
	return gatewayFidelityRequestWantsThinkingBinding(c, bodyBytes)
}

func accountIDOf(account *Account) int64 {
	if account == nil {
		return 0
	}
	return account.ID
}

// gatewayFidelityShouldForceUpstreamStream 判断本次请求是否要把上游改写成流式。
//
// 只对「下游要非流式、但上游容易在非流式下被中间层掐断」的场景生效：开关打开且
// 网关能从面板按分组/账号排除时，才把 stream 强制成 true，读完 SSE 再聚合回同步
// 响应。下游本来就要流式时无需干预。
func (s *GatewayService) gatewayFidelityShouldForceUpstreamStream(ctx context.Context, account *Account, parsed *ParsedRequest) bool {
	if s == nil || account == nil || parsed == nil {
		return false
	}
	if parsed.Stream {
		return false
	}
	if s.settingService == nil {
		return false
	}
	flags := s.settingService.ResolveGatewayFidelity(ctx, account.ID, parsed.GroupID)
	return flags.upstreamStream
}

// gatewayFidelityForceStreamBody 把 body 的 stream 改成 true，返回新 body 与是否变化。
// 已经是 true 时返回 false，避免无意义的重编码，也避免把上游并不接受的
// stream 值（例如缺字段）涂改掉。
func gatewayFidelityForceStreamBody(body []byte) ([]byte, bool) {
	if len(body) == 0 {
		return body, false
	}
	current := gjson.GetBytes(body, "stream")
	if current.Exists() && current.Type == gjson.True {
		return body, false
	}
	updated, err := sjson.SetBytes(body, "stream", true)
	if err != nil {
		return body, false
	}
	return updated, true
}

// gatewayFidelityApplyToolMaxTokensFloor 在 body 带非空 tools 且 max_tokens 低于下限时
// 把 max_tokens 抬到下限，返回新的 body 与是否发生变化。
// max_tokens 只是输出预算上限，抬高不会额外计费；这样才能保证思考块吃满预算时
// 仍然留有足够空间写工具调用参数。
func gatewayFidelityApplyToolMaxTokensFloor(body []byte, floor int64) ([]byte, bool) {
	if floor <= 0 || len(body) == 0 {
		return body, false
	}
	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() || len(tools.Array()) == 0 {
		return body, false
	}
	maxTokens := gjson.GetBytes(body, "max_tokens")
	if !maxTokens.Exists() || maxTokens.Type != gjson.Number {
		return body, false
	}
	if maxTokens.Int() >= floor {
		return body, false
	}
	updated, err := sjson.SetBytes(body, "max_tokens", floor)
	if err != nil {
		return body, false
	}
	return updated, true
}

// gatewayFidelityApplyBodyBudgetFloor 对任意 Anthropic 请求做 max_tokens 抬底
// （不要求带 tools）。只抬高上限，不产生额外计费，也不改变 input_tokens。
func gatewayFidelityApplyBodyBudgetFloor(body []byte, floor int64) ([]byte, bool) {
	if floor <= 0 || len(body) == 0 {
		return body, false
	}
	maxTokens := gjson.GetBytes(body, "max_tokens")
	if !maxTokens.Exists() || maxTokens.Type != gjson.Number {
		return body, false
	}
	if maxTokens.Int() >= floor {
		return body, false
	}
	updated, err := sjson.SetBytes(body, "max_tokens", floor)
	if err != nil {
		return body, false
	}
	return updated, true
}

// gatewayFidelityToolEffortCap 工具请求补充的思考档位。
// 档位越低，thinking 占用的输出预算越少，留给工具参数的空间越大。
const gatewayFidelityToolEffortCap = "low"

// gatewayFidelityApplyToolEffortCap 为工具请求补一个低思考档位。
//
// 仅对「带非空 tools 且 max_tokens 未超过下限」的请求生效：预算远大于下限的客户端
// 显然自己规划过输出空间，不该被动改档。客户端已显式声明 output_config.effort 时
// 一律尊重，不覆盖。只写 effort，不动 output_config 里其它子字段（format 等）。
func gatewayFidelityApplyToolEffortCap(body []byte, floor int64) ([]byte, bool) {
	if len(body) == 0 || floor <= 0 {
		return body, false
	}
	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() || len(tools.Array()) == 0 {
		return body, false
	}
	maxTokens := gjson.GetBytes(body, "max_tokens")
	if !maxTokens.Exists() || maxTokens.Type != gjson.Number {
		return body, false
	}
	if maxTokens.Int() > floor {
		return body, false
	}
	if outputConfig := gjson.GetBytes(body, "output_config"); outputConfig.Exists() && outputConfig.IsObject() {
		if strings.TrimSpace(outputConfig.Get("effort").String()) != "" {
			return body, false
		}
	}
	updated, err := sjson.SetBytes(body, "output_config.effort", gatewayFidelityToolEffortCap)
	if err != nil {
		return body, false
	}
	return updated, true
}

// ── 入口严格校验（与官方对齐）────────────────────────────────────────────
//
// 官方在这四处返回 400 invalid_request_error，而多数中转上游（new-api 系）
// 会静默放行或按零值处理。放行的后果不是"宽松"，而是客户端拿到与官方
// 不一致的行为：官方拒了它不会写缓存、不会产生 output_tokens，我们放行
// 却真的生成了正文，客户端记账与官方对不上。
//
// 因此这些校验属于"保真度"而非"限制"：拒绝的正是官方本来就会拒的请求。

// gatewayFidelityCacheControlLimitMessage 官方超限文案。
// 实测原文：A maximum of 4 blocks with `cache_control` may be provided. Found 5.
const gatewayFidelityCacheControlLimitMessage = "A maximum of 4 blocks with `cache_control` may be provided. Found %d."

// gatewayFidelityCacheTTLOrderMessage 官方 TTL 顺序文案（路径由调用方填）。
// 实测原文：messages.184.content.1.cache_control.ttl: a ttl='1h' cache_control block
// must not come after a ttl='5m' cache_control block. Note that blocks are processed
// in the following order: `tools`, `system`, `messages`.
const gatewayFidelityCacheTTLOrderMessage = "%s.ttl: a ttl='1h' cache_control block must not come after a ttl='5m' cache_control block. Note that blocks are processed in the following order: `tools`, `system`, `messages`."

// gatewayFidelityMissingMaxTokensMessage 官方缺 max_tokens 文案。
const gatewayFidelityMissingMaxTokensMessage = "max_tokens: Field required"

// gatewayFidelityWriteError 写官方 400 信封并中止。
func gatewayFidelityWriteError(c *gin.Context, message string) bool {
	c.JSON(http.StatusBadRequest, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    "invalid_request_error",
			"message": message,
		},
	})
	c.Abort()
	return true
}

// gatewayFidelityValidateCacheControl 复刻官方对 cache_control 的两条硬校验：
//  1. 最多 4 个断点（顶层自动缓存断点也占一个槽位）
//  2. 长 TTL 必须排在短 TTL 之前，处理顺序固定为 tools → system → messages
//
// 校验失败返回官方原文，由调用方写成 400。消息体里 2 号规则的路径取第一个
// 违规断点，与官方一致（官方报的是它扫到的第一个越序块）。
func gatewayFidelityValidateCacheControl(body []byte) (string, bool) {
	if len(bytes.TrimSpace(body)) == 0 {
		return "", false
	}
	if !bytes.Contains(body, cacheControlKeyBytes) {
		return "", false
	}
	_, messagePaths, toolPaths, systemPaths := collectCacheControlPaths(body)

	topLevel := 0
	if gjson.GetBytes(body, "cache_control").IsObject() {
		topLevel = 1
	}
	total := len(messagePaths) + len(toolPaths) + len(systemPaths) + topLevel
	if total > maxCacheControlBlocks {
		return fmt.Sprintf(gatewayFidelityCacheControlLimitMessage, total), true
	}

	// 官方处理顺序：tools → system → messages → 顶层自动断点（最后落位）。
	ordered := make([]string, 0, total)
	ordered = append(ordered, toolPaths...)
	ordered = append(ordered, systemPaths...)
	ordered = append(ordered, messagePaths...)
	if topLevel == 1 {
		ordered = append(ordered, "cache_control")
	}

	seen5m := ""
	for _, path := range ordered {
		// 未写 ttl 等价于 5m。
		ttl := strings.TrimSpace(gjson.GetBytes(body, path+".ttl").String())
		if ttl == "" || ttl == cacheTTLTarget5m {
			if seen5m == "" {
				seen5m = path
			}
			continue
		}
		if ttl == cacheTTLTarget1h && seen5m != "" {
			return fmt.Sprintf(gatewayFidelityCacheTTLOrderMessage, path), true
		}
	}
	return "", false
}
