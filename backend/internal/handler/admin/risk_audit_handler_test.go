//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/MACOS-DO/sub4api/internal/service"
)

func newRiskAuditTestRouter(t *testing.T) (*gin.Engine, *service.RiskControlService) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc := service.NewRiskControlService(nil, nil)
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })
	cfg := service.DefaultRiskControlConfig()
	cfg.ShadowMode = false
	_, err := svc.UpdatePolicy(context.Background(), cfg)
	require.NoError(t, err)

	h := NewRiskAuditHandler(svc)
	r := gin.New()
	ra := r.Group("/api/v1/admin/risk-audit", testAdminAuth(), h.RequireAdmin)
	ra.GET("/overview", h.Overview)
	ra.GET("/policy", h.GetPolicy)
	ra.PUT("/policy", h.UpdatePolicy)
	ra.GET("/events", h.Events)
	ra.GET("/bans", h.Bans)
	ra.POST("/bans/:id/unban", h.Unban)
	ra.POST("/refusal-cache/clear", h.ClearRefusalCache)
	return r, svc
}

func riskAuditReq(r *gin.Engine, method, path, body, auth string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("X-Test-Auth", auth)
	}
	r.ServeHTTP(rec, req)
	return rec
}

func TestRiskAuditRoutes_Unauth401(t *testing.T) {
	r, _ := newRiskAuditTestRouter(t)
	for _, p := range []string{"/overview", "/policy", "/events", "/bans"} {
		rec := riskAuditReq(r, http.MethodGet, "/api/v1/admin/risk-audit"+p, "", "")
		require.Equal(t, http.StatusUnauthorized, rec.Code, p)
	}
	rec := riskAuditReq(r, http.MethodPut, "/api/v1/admin/risk-audit/policy", `{"enabled":true}`, "")
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestRiskAuditRoutes_RestrictedAdmin403(t *testing.T) {
	r, _ := newRiskAuditTestRouter(t)
	for _, p := range []string{"/overview", "/policy", "/events", "/bans"} {
		rec := riskAuditReq(r, http.MethodGet, "/api/v1/admin/risk-audit"+p, "", "restricted")
		require.Equal(t, http.StatusForbidden, rec.Code, p)
	}
	rec := riskAuditReq(r, http.MethodPut, "/api/v1/admin/risk-audit/policy", `{"enabled":true}`, "restricted")
	require.Equal(t, http.StatusForbidden, rec.Code)
	rec = riskAuditReq(r, http.MethodPost, "/api/v1/admin/risk-audit/bans/1/unban", "", "restricted")
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestRiskAuditRoutes_AdminPolicyRoundTripAndBanUnban(t *testing.T) {
	r, svc := newRiskAuditTestRouter(t)
	ctx := context.Background()

	// 读取默认策略：影子模式默认开启
	rec := riskAuditReq(r, http.MethodGet, "/api/v1/admin/risk-audit/policy", "", "admin")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 修改策略：关闭影子模式 + 自定义封禁文案 + 限制 RPM
	body := `{"enabled":true,"shadow_mode":false,"hard_rules_enabled":true,"refusal_guard_enabled":true,"upstream_400_session_block_enabled":true,"account_scope_enabled":true,"ban_steps":[10,30,1440,0],"session_ban_minutes":15,"max_rpm":77,"rpm_window_seconds":60,"max_concurrency":8,"duplicate_window_seconds":60,"duplicate_max_repeats":5,"refusal_cache_ttl_seconds":86400,"refusal_similarity_threshold":0.85,"replay_ttl_seconds":600,"ban_message":"自定义封禁文案","session_ban_message":"自定义会话封禁","commercial_400_notice_enabled":false,"commercial_400_notice":""}`
	rec = riskAuditReq(r, http.MethodPut, "/api/v1/admin/risk-audit/policy", body, "admin")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 77, svc.Policy(ctx).MaxRPM)
	require.Equal(t, "自定义封禁文案", svc.Policy(ctx).BanMessage)

	// 非法策略被拒绝
	rec = riskAuditReq(r, http.MethodPut, "/api/v1/admin/risk-audit/policy", `{"enabled":true,"ban_steps":[-5]}`, "admin")
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// 制造一条封禁记录并查看
	svc.EscalateBanForTest(ctx, "user:42", "device", "dev-abc", "hard_rule:nsfw", []int{10, 30, 1440, 0})

	rec = riskAuditReq(r, http.MethodGet, "/api/v1/admin/risk-audit/bans", "", "admin")
	require.Equal(t, http.StatusOK, rec.Code)
	var banned struct {
		Code int `json:"code"`
		Data struct {
			Items []service.RiskBan `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &banned))
	require.Len(t, banned.Data.Items, 1)
	banID := banned.Data.Items[0].ID

	rec = riskAuditReq(r, http.MethodGet, "/api/v1/admin/risk-audit/overview", "", "admin")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"total_bans":1`)

	// 手动解封
	rec = riskAuditReq(r, http.MethodPost, "/api/v1/admin/risk-audit/bans/"+itoa64(banID)+"/unban", "", "admin")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = riskAuditReq(r, http.MethodGet, "/api/v1/admin/risk-audit/bans?include_inactive=true", "", "admin")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"unbanned_at":"2026-12-27T10:00:00Z"`)

	// 解封不存在的记录 → 404
	rec = riskAuditReq(r, http.MethodPost, "/api/v1/admin/risk-audit/bans/99999/unban", "", "admin")
	require.Equal(t, http.StatusNotFound, rec.Code)

	// 清空拒答缓存
	rec = riskAuditReq(r, http.MethodPost, "/api/v1/admin/risk-audit/refusal-cache/clear", "", "admin")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
