package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// count_tokens 借道实现。
//
// 背景：官方 /v1/messages/count_tokens 是免费端点，作用只是"算 token 不生成"。
// 大量中转上游并不实现它（返回 404 Invalid URL），于是客户端拿不到基线。
// 而 input_tokens 在真实 messages 请求里的语义与 count_tokens 完全一致——
// 这一点已用三线（网关/上游/另一中转）实测验证：system、tools、图片、
// cache 断点等全部形态下 max_tokens=1 的真实请求返回的 input_tokens
// 与正常请求逐位相同。
//
// 策略：上游 404/405 时，把请求体降级成 max_tokens=1 的普通 messages 请求，
// 只取 usage.input_tokens 返回。代价是一次真实调用（约 1 个输出 token），
// 但远好于让客户端拿到 404 后被迫本地估算。
const (
	// countTokensBorrowMaxTokens 借道请求的输出上限。1 足够拿到 usage，
	// 且能让模型在生成第一个 token 后立刻 max_tokens 截断。
	countTokensBorrowMaxTokens = 1
	// countTokensBorrowMaxBodyBytes 借道请求体的上限，防止把超长上下文
	// 再打两遍；超过则放弃借道，回落到上游原始错误。
	countTokensBorrowMaxBodyBytes = 4 << 20
)

// countTokensMirrorRequestRewrites 把 messages 路径的请求改写链同样施加到
// count_tokens 请求上。
//
// 这是"逐请求输入 token 对账"能对上账的前提：客户端拿 count_tokens 返回的数字
// 跟真实请求的 usage.input_tokens 比，两条路径如果改写了不同的内容，数字必然对不上。
//
// 实测（opus-5-5，带 thinking-binding-controls-2026-08-01 + drop_block）：
//   - 真实请求会剥掉历史 thinking 块，input_tokens = 470
//   - 未改写的 count_tokens 仍按 762 计
//     → 客户端看到的差值 292 就是"输入 Token 数高于官方标准"。
func countTokensMirrorRequestRewrites(c *gin.Context, body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	// 顺序与 gateway_anthropic_passthrough.go 里保持一致：压缩在前，丢块在后。
	// 两步都跟随面板开关 —— count_tokens 必须和真实请求走完全相同的改写链，
	// 否则两边口径分叉，客户端会看到 count_tokens 与 usage.input_tokens 不等。
	if GatewayCompactionEmulationEnabled(c) {
		body = emulateClaudeCompaction(c, body)
	}
	if GatewayThinkingBindingEmulationEnabled(c) {
		body = emulateClaudeThinkingDropBlock(c, body)
	}
	return body
}

// countTokensStripCacheControl 递归移除请求体里所有 cache_control 标记。
//
// 为什么必须去掉：借道用的是真实 /v1/messages，带缓存标记时上游会把
// usage.input_tokens 拆成「未命中部分」，命中/写入的部分分别记在
// cache_read_input_tokens / cache_creation_input_tokens 里。
//
// 实测（opus-5-5，同一请求）：
//   - 保留 cache_control：in=4  cc=0  cr=1352  三项之和 1356
//   - 去掉 cache_control：in=1356 cc=0 cr=0    即总量
//
// 官方 count_tokens 返回的是「整个请求的输入 token 总数」，不区分缓存，
// 所以这里必须取去掉标记后的 input_tokens，否则客户端对账会看到
// 「请求的输入 Token 数低于官方标准」。
func countTokensStripCacheControl(value any) {
	switch node := value.(type) {
	case map[string]any:
		delete(node, "cache_control")
		for _, child := range node {
			countTokensStripCacheControl(child)
		}
	case []any:
		for _, child := range node {
			countTokensStripCacheControl(child)
		}
	}
}

// countTokensBorrowableBody 把 count_tokens 请求体改写成等价的 messages 请求体。
//
// 保留 messages / system / tools / tool_choice / thinking 等影响 token 计数的字段，
// 去掉只对生成有意义的字段（stream、max_tokens、metadata、stop_sequences 等），
// 再写入 max_tokens=1。
func countTokensBorrowableBody(body []byte) ([]byte, error) {
	if len(body) == 0 || len(body) > countTokensBorrowMaxBodyBytes {
		return nil, fmt.Errorf("count_tokens borrow: body size %d out of range", len(body))
	}
	if !gjson.ValidBytes(body) {
		return nil, fmt.Errorf("count_tokens borrow: invalid json")
	}

	out := body
	for _, field := range []string{
		"stream",
		"stop_sequences",
		"metadata",
		"service_tier",
		"output_config",
		"context_management",
		"safeguards",
	} {
		if next, err := sjson.DeleteBytes(out, field); err == nil {
			out = next
		}
	}
	next, err := sjson.SetBytes(out, "max_tokens", countTokensBorrowMaxTokens)
	if err != nil {
		return nil, fmt.Errorf("count_tokens borrow: set max_tokens: %w", err)
	}

	// 去掉缓存标记，让上游把整个输入算进 input_tokens（理由见 countTokensStripCacheControl）。
	var general map[string]any
	if err := json.Unmarshal(next, &general); err == nil {
		countTokensStripCacheControl(general)
		if encoded, mErr := json.Marshal(general); mErr == nil {
			next = encoded
		}
	}
	return next, nil
}

// borrowCountTokensViaMessages 用一次 max_tokens=1 的真实请求换回 input_tokens。
// 返回 0 与错误表示借道失败，调用方应回落到上游原始错误响应。
func (s *GatewayService) borrowCountTokensViaMessages(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	token string,
	model string,
	body []byte,
) (int64, error) {
	body = countTokensMirrorRequestRewrites(c, body)
	borrowBody, err := countTokensBorrowableBody(body)
	if err != nil {
		return 0, err
	}
	if model != "" {
		if next, err := sjson.SetBytes(borrowBody, "model", model); err == nil {
			borrowBody = next
		}
	}

	targetURL := claudeAPIURL
	if baseURL := getAnthropicGatewayBaseURL(account); baseURL != "" {
		validatedURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return 0, err
		}
		targetURL = buildAnthropicMessagesURL(validatedURL)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(borrowBody))
	if err != nil {
		return 0, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	// count_tokens 请求通常不带 stream；这里显式关掉，避免上游按流式回。
	req.Header.Del("accept-encoding")
	setAnthropicAPIKeyAuthHeader(req.Header, account, token, getAnthropicGatewayBaseURL(account))
	account.ApplyHeaderOverrides(req.Context(), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
	if err != nil {
		return 0, fmt.Errorf("count_tokens borrow: upstream request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, fmt.Errorf("count_tokens borrow: read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		message := strings.TrimSpace(gjson.GetBytes(respBody, "error.message").String())
		if message == "" {
			message = strings.TrimSpace(string(respBody))
		}
		if len(message) > 200 {
			message = message[:200]
		}
		return 0, fmt.Errorf("count_tokens borrow: upstream status %d: %s", resp.StatusCode, message)
	}

	inputTokens := gjson.GetBytes(respBody, "usage.input_tokens")
	if !inputTokens.Exists() {
		return 0, fmt.Errorf("count_tokens borrow: upstream response has no usage.input_tokens")
	}
	// 已经把 cache_control 全部摘掉了，正常情况下 cache_* 都是 0；但上游若仍
	// 自行缓存（相同 body 刚被请求过），input_tokens 只记未命中部分，
	// 这里再把两项缓存计费加回去，保证返回的是"整个输入的 token 总数"。
	total := inputTokens.Int() +
		gjson.GetBytes(respBody, "usage.cache_creation_input_tokens").Int() +
		gjson.GetBytes(respBody, "usage.cache_read_input_tokens").Int()
	if total <= 0 {
		return 0, fmt.Errorf("count_tokens borrow: upstream returned non-positive input_tokens")
	}
	return total, nil
}
