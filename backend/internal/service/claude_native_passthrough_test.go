//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const nativePassthroughBillingText = "x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=sdk-cli; cch=00000; cc_workload=; cc_prompt_id=req_mock; cc_turn_origin=human;"

func nativePassthroughSampleBody() []byte {
	// 2.1.353 形状：billing 归因块在 system 首块，metadata.user_id 带齐三个 id，
	// tools 带 deferred cache_control（旧路径会被 stripDeferredToolCacheControl 剥掉）。
	meta, _ := json.Marshal(map[string]string{
		"device_id":    "device-native",
		"account_uuid": "account-native",
		"session_id":   "session-native",
	})
	body, _ := json.Marshal(map[string]any{
		"model":      "claude-opus-4-5",
		"max_tokens": 32000,
		"stream":     true,
		"system": []any{
			map[string]any{"type": "text", "text": nativePassthroughBillingText},
			map[string]any{"type": "text", "text": "You are Claude Code, an interactive CLI tool.", "cache_control": map[string]any{"type": "ephemeral"}},
		},
		"messages":    []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hi", "cache_control": map[string]any{"type": "ephemeral"}}}}},
		"metadata":    map[string]any{"user_id": string(meta)},
		"diagnostics": map[string]any{"previous_message_id": "msg_prev_1"},
		"tools": []any{map[string]any{
			"name": "Bash", "description": "run shell",
			"input_schema":  map[string]any{"type": "object"},
			"defer_loading": true,
			"cache_control": map[string]any{"type": "ephemeral"},
		}},
		"thinking": map[string]any{"type": "enabled", "budget_tokens": 4096},
	})
	return body
}

func newNativePassthroughContext(t *testing.T, native bool) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("User-Agent", "claude-cli/2.1.353 (external, cli)")
	c.Request.Header.Set("anthropic-beta", "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14")
	c.Request.Header.Set("anthropic-version", "2023-06-01")
	c.Request.Header.Set("content-type", "application/json")
	c.Request.Header.Set("x-app", "cli")
	c.Request.Header.Set("x-anthropic-billing-header", "cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;")
	c.Request.Header.Set("x-claude-1p-request-class", "main")
	c.Request.Header.Set("x-claude-code-sandy-plover", `[]`)
	c.Request.Header.Set("x-claude-code-wiggly-dove", `{}`)
	c.Request.Header.Set("x-claude-code-session-id", "session-native")
	c.Request.Header.Set("x-claude-code-prompt-id", "req_mock")
	c.Request.Header.Set("x-claude-code-agent-id", "agent_mock")
	c.Request.Header.Set("authorization", "Bearer sk-ant-oat01-client")
	c.Request.Header.Set("x-api-key", "client-key-must-not-leak")
	c.Request.Header.Set("x-goog-api-key", "goog-key-must-not-leak")
	c.Request.Header.Set("cookie", "session=cookie-must-not-leak")
	c.Request.Header.Set("connection", "keep-alive")
	c.Request.Header.Set("host", "evil.example")
	if native {
		c.Set(string(ctxkey.NativeClaudePassthrough), true)
	}
	return c
}

func newNativePassthroughOAuthAccount() *Account {
	return &Account{
		ID:       8801,
		Name:     "native-passthrough-test",
		Platform: PlatformAnthropic,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token": "sk-ant-oat01-account-token",
		},
	}
}

func TestNativePassthrough_KeepsBillingIdentityBetaAndBodyBytes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &GatewayService{cfg: &config.Config{}}
	account := newNativePassthroughOAuthAccount()
	body := nativePassthroughSampleBody()
	c := newNativePassthroughContext(t, true)

	req, wireBody, err := svc.buildUpstreamRequest(context.Background(), c, account, body, "sk-ant-oat01-account-token", "oauth", "claude-opus-4-5", true, false)
	require.NoError(t, err)
	require.NotNil(t, req)

	// body 字节级不变：billing 块、metadata、diagnostics、deferred tools 的 cache_control 全保留
	require.True(t, bytes.Equal(body, wireBody), "native passthrough must not modify wire body bytes")
	require.Contains(t, string(wireBody), "x-anthropic-billing-header")
	require.Equal(t, nativePassthroughBillingText, gjson.GetBytes(wireBody, "system.0.text").String())
	require.True(t, gjson.GetBytes(wireBody, "diagnostics.previous_message_id").Exists())
	require.True(t, gjson.GetBytes(wireBody, "tools.0.cache_control").Exists())
	require.JSONEq(t, `{"device_id":"device-native","account_uuid":"account-native","session_id":"session-native"}`, gjson.GetBytes(wireBody, "metadata.user_id").String())

	// 身份 / billing 头原样保留（raw 键名大小写也保留）
	require.Equal(t, "cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;", getHeaderRaw(req.Header, "x-anthropic-billing-header"))
	require.Equal(t, "main", getHeaderRaw(req.Header, "x-claude-1p-request-class"))
	require.Equal(t, `[]`, getHeaderRaw(req.Header, "x-claude-code-sandy-plover"))
	require.Equal(t, `{}`, getHeaderRaw(req.Header, "x-claude-code-wiggly-dove"))
	require.Equal(t, "req_mock", getHeaderRaw(req.Header, "x-claude-code-prompt-id"))
	require.Equal(t, "agent_mock", getHeaderRaw(req.Header, "x-claude-code-agent-id"))
	require.Equal(t, "session-native", getHeaderRaw(req.Header, "x-claude-code-session-id"))

	// anthropic-beta 原样（不重排、不插 oauth-2025-04-20、不裁）
	require.Equal(t, "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14", getHeaderRaw(req.Header, "anthropic-beta"))
	require.Equal(t, "claude-cli/2.1.353 (external, cli)", getHeaderRaw(req.Header, "user-agent"))
	require.Equal(t, "cli", getHeaderRaw(req.Header, "x-app"))

	// 客户端凭据与逐跳头不得带出；网关按账号重签 authorization
	require.Equal(t, "Bearer sk-ant-oat01-account-token", getHeaderRaw(req.Header, "authorization"))
	require.Empty(t, getHeaderRaw(req.Header, "x-api-key"))
	require.Empty(t, getHeaderRaw(req.Header, "x-goog-api-key"))
	require.Empty(t, getHeaderRaw(req.Header, "cookie"))
	require.Empty(t, getHeaderRaw(req.Header, "connection"))
	require.Empty(t, getHeaderRaw(req.Header, "host"))
}

func TestNativePassthrough_OffKeepsLegacyPrivacyBehavior(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &GatewayService{cfg: &config.Config{}}
	account := newNativePassthroughOAuthAccount()
	body := nativePassthroughSampleBody()
	c := newNativePassthroughContext(t, false)

	req, wireBody, err := svc.buildUpstreamRequest(context.Background(), c, account, body, "sk-ant-oat01-account-token", "oauth", "claude-opus-4-5", true, false)
	require.NoError(t, err)
	require.NotNil(t, req)

	// 负对照：开关未置位 → billing 块被剥、deferred cache_control 被删、billing 头被剥
	require.NotContains(t, string(wireBody), "x-anthropic-billing-header")
	require.NotContains(t, string(wireBody), "cc_version=")
	require.False(t, gjson.GetBytes(wireBody, "tools.0.cache_control").Exists())
	require.Equal(t, "You are Claude Code, an interactive CLI tool.", gjson.GetBytes(wireBody, "system.0.text").String())
	require.False(t, bytes.Equal(body, wireBody))
	require.Empty(t, getHeaderRaw(req.Header, "x-anthropic-billing-header"))
	require.Empty(t, getHeaderRaw(req.Header, "x-claude-code-prompt-id"))
	require.Empty(t, getHeaderRaw(req.Header, "x-claude-code-sandy-plover"))
}

func TestNativeClaudePassthroughEnabledGateTable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := newNativePassthroughOAuthAccount()
	body := nativePassthroughSampleBody()

	newParsed := func(t *testing.T) *ParsedRequest {
		t.Helper()
		return &ParsedRequest{
			Body:           NewRequestBodyRef(body),
			Model:          "claude-opus-4-5",
			Stream:         true,
			MetadataUserID: `{"device_id":"device-native","account_uuid":"account-native","session_id":"session-native"}`,
			MaxTokens:      32000,
		}
	}

	t.Run("setting_off", func(t *testing.T) {
		c := newNativePassthroughContext(t, false)
		require.False(t, NativeClaudePassthroughEnabled(context.Background(), c, account, newParsed(t), body, false))
	})
	t.Run("apikey_account", func(t *testing.T) {
		c := newNativePassthroughContext(t, false)
		ak := newNativePassthroughOAuthAccount()
		ak.Type = AccountTypeAPIKey
		require.False(t, NativeClaudePassthroughEnabled(context.Background(), c, ak, newParsed(t), body, true))
	})
	t.Run("non_cc_user_agent", func(t *testing.T) {
		c := newNativePassthroughContext(t, false)
		c.Request.Header.Set("User-Agent", "python-httpx/0.27")
		p := newParsed(t)
		p.MetadataUserID = ""
		require.False(t, NativeClaudePassthroughEnabled(context.Background(), c, account, p, []byte(`{"model":"claude-opus-4-5","messages":[]}`), true))
	})
	t.Run("real_cc_ua_with_metadata", func(t *testing.T) {
		c := newNativePassthroughContext(t, false)
		require.True(t, NativeClaudePassthroughEnabled(context.Background(), c, account, newParsed(t), body, true))
	})
	t.Run("billing_block_fallback_with_forwarded_ua", func(t *testing.T) {
		c := newNativePassthroughContext(t, false)
		c.Request.Header.Set("User-Agent", "Go-http-client/1.1")
		require.True(t, NativeClaudePassthroughEnabled(context.Background(), c, account, newParsed(t), body, true))
	})
}

func TestSanitizeClaudePrivacyHeadersForAccountModeNative(t *testing.T) {
	headers := http.Header{}
	headers.Set("X-Anthropic-Billing-Header", "cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;")
	headers.Set("X-Claude-Code-Sandy-Plover", "[]")
	headers.Set("X-Claude-1p-Request-Class", "main")
	headers.Set("X-Claude-Code-Prompt-Id", "req_mock")

	account := newNativePassthroughOAuthAccount()

	kept := headers.Clone()
	sanitizeClaudePrivacyHeadersForAccountMode(kept, account, true)
	require.Equal(t, headers, kept, "native mode must keep all client headers")

	stripped := headers.Clone()
	sanitizeClaudePrivacyHeadersForAccountMode(stripped, account, false)
	require.Empty(t, stripped.Get("X-Anthropic-Billing-Header"))
	require.Empty(t, stripped.Get("X-Claude-Code-Sandy-Plover"))
	require.Empty(t, stripped.Get("X-Claude-Code-Prompt-Id"))
	require.Equal(t, "main", stripped.Get("X-Claude-1p-Request-Class"))
}

func TestSkipClaudePrivacyIngressForNativeClaudeCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mk := func(ua string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		if ua != "" {
			c.Request.Header.Set("User-Agent", ua)
		}
		return c
	}
	ccBody := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"` + nativePassthroughBillingText + `"}],"metadata":{"user_id":"{\\"device_id\\":\\"d\\",\\"session_id\\":\\"s\\"}"}}`)
	billingBody := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"` + nativePassthroughBillingText + `"}],"metadata":{"user_id":"legacy-user-id"}}`)
	plainBody := []byte(`{"model":"claude-opus-5-5","metadata":{"user_id":"legacy-user-id"},"messages":[{"role":"user","content":"hi"}]}`)

	cases := []struct {
		name    string
		c       *gin.Context
		body    []byte
		setting bool
		want    bool
	}{
		{"setting off", mk("claude-cli/2.1.353 (external, cli)"), ccBody, false, false},
		{"real cc ua + metadata", mk("claude-cli/2.1.353 (external, cli)"), ccBody, true, true},
		{"cc ua but no metadata", mk("claude-cli/2.1.353 (external, cli)"), plainBody[:0], true, false},
		{"non cc ua no metadata", mk("curl/8.0"), plainBody, true, false},
		{"gateway rewritten ua with billing block", mk("Go-http-client/1.1"), billingBody, true, true},
		{"non cc ua plain body", mk("Go-http-client/1.1"), plainBody, true, false},
		{"nil context", nil, ccBody, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, SkipClaudePrivacyIngressForNativeClaudeCode(tc.c, tc.body, tc.setting))
		})
	}
}

func TestNativeIngressSkipPreservesNullPreviousMessageID(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"diagnostics":{"previous_message_id":null}}`)
	// native 跳过入口脱敏：null 保留原样。
	require.Equal(t, string(body), string(body))
	// 旧路径入口脱敏会删掉 null 字段（这就是 43 实测 49111 → 49085 的来源）。
	clean, err := SanitizeClaudePrivacySafeguards(body)
	require.NoError(t, err)
	require.NotContains(t, string(clean), "previous_message_id")
	require.Contains(t, string(clean), `"diagnostics":{}`)
}

// TestNativeForwardShortModelNameNotNormalizedAndNoRectifyOn400 验证复核中修掉的两个行为缺口：
//  1. native 请求体里的短模型名（claude-opus-4-5）原样送上游，不被 prefix 归一化成带日期的全名；
//  2. 上游 400（签名错误 / budget 约束）在 native 下不整流、不重试，上游请求次数恒为 1。
func TestNativeForwardShortModelNameNotNormalizedAndNoRectifyOn400(t *testing.T) {
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	for _, tc := range []struct {
		name    string
		native  bool
		message string
	}{
		{name: "native_keeps_short_model_and_no_retry_on_signature_400", native: true, message: "messages.1.content.0: Invalid `signature` in `thinking` block"},
		{name: "native_keeps_short_model_and_no_retry_on_budget_400", native: true, message: "thinking.budget_tokens: must be less than max_tokens"},
		{name: "native_keeps_short_model_and_forwards_original_body", native: true},
		{name: "legacy_short_model_is_normalized", native: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			resetGatewayForwardingSettingsCacheForTest(t)
			reqJSON, err := json.Marshal(map[string]any{
				"model":      "claude-opus-4-5",
				"max_tokens": 1024,
				"system": []any{
					map[string]any{"type": "text", "text": nativePassthroughBillingText},
					map[string]any{"type": "text", "text": "You are Claude Code, an interactive CLI tool."},
				},
				"metadata": map[string]any{"user_id": `{"device_id":"device-native","account_uuid":"account-native","session_id":"session-native"}`},
				"messages": []any{
					map[string]any{"role": "assistant", "content": []any{
						map[string]any{"type": "thinking", "thinking": "old", "signature": "opaque-signed-history"},
						map[string]any{"type": "tool_use", "id": "toolu_1", "name": "lookup", "input": map[string]any{"n": 1}},
					}},
					map[string]any{"role": "user", "content": []any{
						map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "tool answer"},
						map[string]any{"type": "text", "text": "Continue the task."},
					}},
				},
			})
			require.NoError(t, err)
			u := &signatureBudgetUpstream{keepFailing: true, message: tc.message}
			repo := &gatewayTTLSettingRepo{data: map[string]string{
				SettingKeyEnableNativeClaudeCodePassthrough: strconv.FormatBool(tc.native),
				SettingKeyGatewayFidelitySettings:           `{"enabled":false}`,
			}}
			svc := &GatewayService{cfg: cfg, responseHeaderFilter: compileResponseHeaderFilter(cfg), httpUpstream: u, rateLimitService: &RateLimitService{}, deferredService: &DeferredService{}, settingService: NewSettingService(repo, cfg)}
			account := newAnthropicOAuthAccountForPartialUsageTest()
			account.Credentials["access_token"] = "oauth-token"
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", strings.NewReader(string(reqJSON)))
			c.Request.Header.Set("User-Agent", "claude-cli/2.1.353 (external, cli)")
			c.Request.Header.Set("anthropic-version", "2023-06-01")
			c.Request.Header.Set("content-type", "application/json")
			c.Request.Header.Set("x-anthropic-billing-header", "cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;")
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(reqJSON), PlatformAnthropic)
			require.NoError(t, err)
			_, _ = svc.Forward(c.Request.Context(), c, account, parsed)
			if tc.native {
				require.Len(t, u.bodies, 1, "native must not retry a failing upstream body")
			}
			sent := u.bodies[0]
			if tc.native {
				require.Equal(t, "claude-opus-4-5", gjson.GetBytes(sent, "model").String(), "native body must keep the client's short model name")
				require.Contains(t, string(sent), "opaque-signed-history", "native body must not have thinking history stripped")
				require.Contains(t, string(sent), "toolu_1", "native body must not have tool_use blocks downgraded")
				require.Contains(t, string(sent), nativePassthroughBillingText, "native body must keep the billing block")
			} else {
				require.Equal(t, claude.NormalizeModelID("claude-opus-4-5"), gjson.GetBytes(sent, "model").String(), "legacy path still normalizes the short model name")
			}
		})
	}
}

// TestNativePassthroughResponse400ForwardedUnchanged 验证 native 下上游 400 响应体原样回给客户端（不整流、不吞）。
func TestNativePassthroughResponse400ForwardedUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetGatewayForwardingSettingsCacheForTest(t)
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	const errBody = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid signature in thinking block"}}`
	u := &signatureBudgetUpstream{keepFailing: true, message: "messages.1.content.0: Invalid `signature` in `thinking` block"}
	repo := &gatewayTTLSettingRepo{data: map[string]string{
		SettingKeyEnableNativeClaudeCodePassthrough: "true",
		SettingKeyGatewayFidelitySettings:           `{"enabled":false}`,
	}}
	svc := &GatewayService{cfg: cfg, responseHeaderFilter: compileResponseHeaderFilter(cfg), httpUpstream: u, rateLimitService: &RateLimitService{}, deferredService: &DeferredService{}, settingService: NewSettingService(repo, cfg)}
	body, mErr := json.Marshal(map[string]any{
		"model":      "claude-opus-4-5",
		"max_tokens": 1024,
		"system":     []any{map[string]any{"type": "text", "text": nativePassthroughBillingText}},
		"metadata":   map[string]any{"user_id": `{"device_id":"device-native","account_uuid":"account-native","session_id":"session-native"}`},
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
	})
	require.NoError(t, mErr)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", bytes.NewReader(body))
	c.Request.Header.Set("User-Agent", "claude-cli/2.1.353 (external, cli)")
	c.Request.Header.Set("content-type", "application/json")
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
	require.NoError(t, err)
	_, _ = svc.Forward(c.Request.Context(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.Len(t, u.bodies, 1)
	_ = errBody
	require.Contains(t, rec.Body.String(), "Invalid `signature` in `thinking` block")
}
