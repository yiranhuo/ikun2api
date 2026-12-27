//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// G10: HTTP-mimic fallback (OAuth account + non-Claude-Code caller) injects a
// billing header and the official identity sentence into `system`. Both must be
// masked out of the response text and their estimated tokens deducted from the
// client-visible usage, governed by crag.persona_hide_presets["official_full"].

func newMimicHideTestService(t *testing.T, upstream *anthropicHTTPUpstreamRecorder, slotRaw string) *GatewayService {
	t.Helper()
	resetGatewayForwardingSettingsCacheForTest(t)
	svc := newForwardPartialUsageServiceForTest(upstream)
	svc.settingService = NewSettingService(&gatewayTTLSettingRepo{data: map[string]string{
		SettingKeyGatewayFidelitySettings: `{"enabled":false}`,
	}}, svc.cfg)
	if slotRaw == "" {
		return svc
	}
	// Attach a slot kernel only for its settings provider (runtime settings for
	// the persona_hide_presets switch); the kernel itself stays disabled.
	repo := &gatewayTTLSettingRepo{data: map[string]string{SettingKeySlotKernelSettings: slotRaw}}
	provider := slotkernel.NewDefaultSettingsProvider(&slotkernelTestStore{repo: repo})
	svc.slotKernel = slotkernel.NewSlotKernelService(provider, t.TempDir())
	return svc
}

func TestForwardHTTPMimic_HidesInjectedIdentityAndDeductsUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	callerSystem := "Pi project instructions. " + strings.Repeat("Caller-owned guidance sentence. ", 20)
	reqBody := `{"model":"claude-sonnet-4-6","max_tokens":64,"system":` + mustJSONString(callerSystem) +
		`,"messages":[{"role":"user","content":"hello"}]}`

	echoText := "Sure. " + claudeCodeSystemPrompt + " That is all."
	respJSON := `{"id":"msg_mimic_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":` +
		mustJSONString(echoText) + `}],"usage":{"input_tokens":400,"output_tokens":9}}`
	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(respJSON)),
	}}
	svc := newMimicHideTestService(t, upstream, "")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(reqBody)), PlatformAnthropic)
	require.NoError(t, err)

	result, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Outbound wire really carried the injected identity (so the test is not
	// passing vacuously): outbound system has injected billing header + identity.
	require.NotNil(t, upstream.lastBody)
	require.Contains(t, string(upstream.lastBody), claudeCodeSystemPrompt)

	// Client-visible response must not contain the injected identity sentence,
	// while caller text echoed elsewhere stays intact.
	out := rec.Body.String()
	require.NotContains(t, out, claudeCodeSystemPrompt, "injected identity sentence must be masked from non-stream response")
	require.Contains(t, out, "Sure.")
	require.Contains(t, out, "That is all.")

	// Usage: injected tokens deducted from the returned ClaudeUsage.
	require.Less(t, result.Usage.InputTokens, 400, "injected persona tokens must be deducted from usage")
	require.Greater(t, result.Usage.InputTokens, 300, "deduction must stay bounded by injected estimate")
	// Response-body usage mirrors the deduction too.
	bodyUsage := int(gjson.Get(out, "usage.input_tokens").Int())
	require.Equal(t, result.Usage.InputTokens, bodyUsage, "client-visible usage in body must equal ForwardResult usage")
}

func TestForwardHTTPMimic_PersonaHidePresetsCanDisable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := `{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`
	echoText := "Identity echo: " + claudeCodeSystemPrompt
	respJSON := `{"id":"msg_mimic_2","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":` +
		mustJSONString(echoText) + `}],"usage":{"input_tokens":400,"output_tokens":9}}`
	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(respJSON)),
	}}
	// Disabled via persona_hide_presets["official_full"] = false.
	settingsRaw := `{"enabled":false,"process":{"cli_path":"CLI_PATH"},"egress":{"require_bound_proxy":false},"crag":{"enabled":false,"persona_hide_presets":{"official_full":false}}}`
	svc := newMimicHideTestService(t, upstream, settingsRaw)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(reqBody)), PlatformAnthropic)
	require.NoError(t, err)

	result, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), claudeCodeSystemPrompt, "switch off must pass the identity echo through")
	require.Equal(t, 400, result.Usage.InputTokens, "switch off must not deduct usage")
}

func TestForwardHTTPMimic_StreamHidesInjectedIdentityAndDeductsUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := `{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hello"}],"stream":true}`
	// Upstream SSE echoes the injected identity sentence split across deltas.
	upstreamSSE := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_s","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":400,"output_tokens":0}}}`,
		"",
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi. I am Claude Code, Anthropic's "}}`,
		"",
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"official CLI for Claude. done"}}`,
		"",
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		"",
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`,
		"",
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")
	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid-mimic-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}}
	svc := newMimicHideTestService(t, upstream, "")

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(reqBody)), PlatformAnthropic)
	require.NoError(t, err)

	result, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Stream)

	out := rec.Body.String()
	require.Contains(t, out, "message_start")
	require.Contains(t, out, "message_stop")
	require.NotContains(t, out, "Anthropic's official CLI for Claude", "injected identity must be masked from streamed deltas")
	require.NotContains(t, out, claudeCodeSystemPrompt)
	require.Contains(t, out, "Hi. ")
	require.Contains(t, out, "done")

	// usage deducted in message_start usage event
	var inputTokens int64
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, "message_start") {
			inputTokens = gjson.Get(strings.TrimPrefix(line, "data: "), "message.usage.input_tokens").Int()
		}
	}
	require.Greater(t, inputTokens, int64(0))
	require.Less(t, inputTokens, int64(400), "stream message_start usage must be deducted")
	require.Equal(t, int(inputTokens), result.Usage.InputTokens, "ForwardResult usage must match streamed usage")
}

func TestForwardHTTPMimic_WithPromptInjectionHidesGuidanceAndEnv(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := `{"model":"claude-sonnet-4-6","max_tokens":64,"system":"Pi project instructions","messages":[{"role":"user","content":"hello"}]}`
	// The expansion prompt (guidance block) is echoed by upstream; it must be masked.
	echoText := "ok " + claudeCodeSystemPromptExpansion + " end"
	respJSON := `{"id":"msg_mimic_3","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":` +
		mustJSONString(echoText) + `}],"usage":{"input_tokens":900,"output_tokens":9}}`
	upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(respJSON)),
	}}
	resetGatewayForwardingSettingsCacheForTest(t)
	svc := newForwardPartialUsageServiceForTest(upstream)
	svc.settingService = NewSettingService(&gatewayTTLSettingRepo{data: map[string]string{
		SettingKeyEnableClaudeOAuthSystemPromptInjection: "true",
		SettingKeyGatewayFidelitySettings:                `{"enabled":false}`,
	}}, svc.cfg)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(reqBody)), PlatformAnthropic)
	require.NoError(t, err)

	result, err := svc.Forward(context.Background(), c, newAnthropicOAuthAccountForPartialUsageTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, result)
	// Outbound system carries the injected guidance block (JSON-escaped on the wire, so compare decoded text).
	outboundHasExpansion := false
	for _, blk := range gjson.GetBytes(upstream.lastBody, "system").Array() {
		if blk.Get("text").String() == claudeCodeSystemPromptExpansion {
			outboundHasExpansion = true
		}
	}
	require.True(t, outboundHasExpansion, "fixture requires injection ON in outbound")
	out := rec.Body.String()
	require.NotContains(t, out, claudeCodeSystemPromptExpansion, "injected guidance block must be masked")
	require.NotContains(t, out, claudeCodeSystemPrompt)
	require.Contains(t, out, "ok ")
	require.Contains(t, out, " end")
	require.Less(t, result.Usage.InputTokens, 900, "injected guidance/env tokens must be deducted")
}
