//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// proxyRecordingUpstream records the proxyURL argument that the forwarding
// layer hands to the transport, so the custom-base-URL + account-proxy path can
// be asserted without a live proxy.
type proxyRecordingUpstream struct {
	lastProxy string
	lastURL   string
	resp      *http.Response
}

func (u *proxyRecordingUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	u.lastProxy = proxyURL
	if req != nil && req.URL != nil {
		u.lastURL = req.URL.String()
	}
	if req != nil && req.Body != nil {
		_, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
		req.Body = io.NopCloser(strings.NewReader(""))
	}
	return u.resp, nil
}

func (u *proxyRecordingUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func newCustomBaseProxyGatewayService(upstream HTTPUpstream) *GatewayService {
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	return &GatewayService{
		cfg:                  cfg,
		responseHeaderFilter: compileResponseHeaderFilter(cfg),
		httpUpstream:         upstream,
		rateLimitService:     &RateLimitService{},
		deferredService:      &DeferredService{},
	}
}

// TestGatewayService_Forward_CustomBaseURLStillSuppliesAccountProxy pins the
// fix for the proxy_failure_guard deadlock: with custom_base_url enabled the
// forwarding layer used to pass an empty proxy string to DoWithTLS, which the
// guard treats as a missing required proxy and quarantines the account for
// 3 minutes ("account proxy is quarantined; direct fallback is forbidden").
func TestGatewayService_Forward_CustomBaseURLStillSuppliesAccountProxy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	proxyID := int64(7)
	account := &Account{
		ID:          601,
		Name:        "anthropic-oauth-custom-base",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token"},
		ProxyID:     &proxyID,
		Proxy: &Proxy{
			ID:       proxyID,
			Protocol: "http",
			Host:     "127.0.0.1",
			Port:     18910,
			Status:   StatusActive,
		},
		Extra: map[string]any{
			"custom_base_url_enabled": true,
			"custom_base_url":         "https://127.0.0.1:18901",
		},
		Status:      StatusActive,
		Schedulable: true,
	}

	body := []byte(`{"model":"claude-opus-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
	require.NoError(t, err)

	upstream := &proxyRecordingUpstream{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{"rid-custom-base"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"msg_custom","type":"message","role":"assistant","model":"claude-opus-4-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)),
	}}
	svc := newCustomBaseProxyGatewayService(upstream)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	result, ferr := svc.Forward(context.Background(), c, account, parsed)
	require.NoError(t, ferr)
	require.NotNil(t, result)
	require.Equal(t, "http://127.0.0.1:18910", upstream.lastProxy,
		"custom base URL must still hand the bound account proxy to the transport")
	require.Contains(t, upstream.lastURL, "127.0.0.1:18901", "request must target the custom base URL")
}
