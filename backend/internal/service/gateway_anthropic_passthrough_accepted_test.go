//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/MACOS-DO/sub4api/internal/config"
)

// TestGatewayService_AnthropicAPIKeyPassthrough_TriggersOnUpstreamAccepted 钉住透传分支的
// 「上游已接受」回调。
//
// 背景：主转发路径在 gateway_forward.go 里上游回 2xx 后立刻触发
// ParsedRequest.OnUpstreamAccepted；透传分支此前完全没有这个触发点，于是
// 「上游已经按 input_tokens 计费、但流在 usage 之前就断了」的请求拿不到
// accepted 标记，handler 侧为漏账兜底的补记逻辑永远不会为它们记账。
// 生产上绝大部分流量走透传，这个缺口直接决定漏账修复是否真的生效。
func TestGatewayService_AnthropicAPIKeyPassthrough_TriggersOnUpstreamAccepted(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("User-Agent", "claude-cli/1.0.0")

	body := []byte(`{"model":"claude-3-7-sonnet-20250219","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	accepted := 0
	parsed := &ParsedRequest{
		Body:               NewRequestBodyRef(body),
		Model:              "claude-3-7-sonnet-20250219",
		Stream:             true,
		OnUpstreamAccepted: func() { accepted++ },
	}

	upstreamSSE := strings.Join([]string{
		`data: {"type":"message_start","message":{"usage":{"input_tokens":9}}}`,
		"",
		`data: {"type":"message_delta","usage":{"output_tokens":3}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/event-stream"},
				"x-request-id": []string{"rid-accepted"},
			},
			Body: io.NopCloser(strings.NewReader(upstreamSSE)),
		},
	}

	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	svc := &GatewayService{
		cfg:                  cfg,
		responseHeaderFilter: compileResponseHeaderFilter(cfg),
		httpUpstream:         upstream,
		rateLimitService:     &RateLimitService{},
		deferredService:      &DeferredService{},
	}

	account := &Account{
		ID:          101,
		Name:        "anthropic-apikey-pass",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "upstream-anthropic-key",
			"base_url": "https://api.anthropic.com",
		},
		Extra:       map[string]any{"anthropic_passthrough": true},
		Status:      StatusActive,
		Schedulable: true,
	}

	result, err := svc.Forward(context.Background(), c, account, parsed)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, accepted, "透传分支在上游回 2xx 后必须触发 OnUpstreamAccepted")
}

// TestGatewayService_AnthropicAPIKeyPassthrough_DoesNotAcceptOnError 确认 4xx 不触发。
func TestGatewayService_AnthropicAPIKeyPassthrough_DoesNotAcceptOnError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := []byte(`{"model":"claude-3-7-sonnet-20250219","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	accepted := 0
	parsed := &ParsedRequest{
		Body:               NewRequestBodyRef(body),
		Model:              "claude-3-7-sonnet-20250219",
		OnUpstreamAccepted: func() { accepted++ },
	}

	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"bad"}}`)),
		},
	}

	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	svc := &GatewayService{
		cfg:                  cfg,
		responseHeaderFilter: compileResponseHeaderFilter(cfg),
		httpUpstream:         upstream,
		rateLimitService:     &RateLimitService{},
		deferredService:      &DeferredService{},
	}

	account := &Account{
		ID:          102,
		Name:        "anthropic-apikey-pass-err",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "upstream-anthropic-key",
			"base_url": "https://api.anthropic.com",
		},
		Extra:       map[string]any{"anthropic_passthrough": true},
		Status:      StatusActive,
		Schedulable: true,
	}

	_, _ = svc.Forward(context.Background(), c, account, parsed)
	require.Equal(t, 0, accepted, "上游 4xx 说明没有开始计费，不能触发 accepted")
}
