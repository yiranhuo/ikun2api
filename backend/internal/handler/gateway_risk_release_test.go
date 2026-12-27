//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	middleware "github.com/MACOS-DO/sub4api/internal/server/middleware"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestGatewayMessagesRiskConcurrencySlotReleased 验证 /v1/messages 放行时占用的
// 风控并发名额在请求结束（handler 返回）后会被释放：max_concurrency=1 时连续
// 多次请求都应被放行，而不是第二次起永久 429 concurrency_limit_exceeded。
func TestGatewayMessagesRiskConcurrencySlotReleased(t *testing.T) {
	hs := newDrainMessagesHarnessWith(t, drainHarnessOptions{timeoutSeconds: 1800, passthrough: true})
	close(hs.upstream.release) // 上游立即返回，请求同步完成
	svc := service.NewRiskControlService(nil, nil)
	cfg := service.DefaultRiskControlConfig()
	cfg.ShadowMode = false
	cfg.MaxConcurrency = 1
	cfg.MaxRPM = 1000
	cfg.DuplicateMaxRepeats = 100
	_, err := svc.UpdatePolicy(context.Background(), cfg)
	require.NoError(t, err)
	hs.handler.riskControl = svc

	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := `{"model":"claude-sonnet-4.5","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"drain test"}]}`
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(logger.IntoContext(context.Background(), hs.logger))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(string(middleware.ContextKeyAPIKey), hs.apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9703, Concurrency: 5})
		hs.handler.Messages(c)
		require.Equal(t, http.StatusOK, rec.Code, "request %d blocked: %s", i+1, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "concurrency_limit_exceeded")
	}
}
