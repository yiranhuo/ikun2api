package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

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
	return next, nil
}

// borrowCountTokensViaMessages 用一次 max_tokens=1 的真实请求换回 input_tokens。
// 返回 0 与错误表示借道失败，调用方应回落到上游原始错误响应。
func (s *GatewayService) borrowCountTokensViaMessages(
	ctx context.Context,
	account *Account,
	token string,
	model string,
	body []byte,
) (int64, error) {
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
	if inputTokens.Int() <= 0 {
		return 0, fmt.Errorf("count_tokens borrow: upstream returned non-positive input_tokens")
	}
	return inputTokens.Int(), nil
}
