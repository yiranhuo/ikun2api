//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/adminaccess"
	"github.com/MACOS-DO/sub4api/internal/pkg/oauth"
	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/server/middleware"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// ------- fake daemon (same protocol as deploy/oauth-browser) -------

type obHandlerDaemon struct {
	mu        sync.Mutex
	srv       *httptest.Server
	sessions  map[string]string // browser id -> status
	code      string
	oauthSt   string
	deleteCnt int
	blocked   bool
}

func newOBHandlerDaemon(t *testing.T) *obHandlerDaemon {
	t.Helper()
	d := &obHandlerDaemon{sessions: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/sessions", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		id := fmt.Sprintf("ob-%d", len(d.sessions)+1+d.deleteCnt)
		if d.blocked {
			_ = json.NewEncoder(w).Encode(map[string]any{"session_id": id, "status": "starting", "blocked_by_exit": true, "hint": "blocked"})
			return
		}
		d.sessions[id] = "ready"
		base := "https://gw.example:443/oauth-browser-client/ob/tok-"
		_ = json.NewEncoder(w).Encode(map[string]any{"session_id": id, "status": "ready", "blocked_by_exit": false, "novnc_url": base + id + "/vnc.html?autoconnect=1&resize=remote&path=websockify", "ws_url": base + id + "/websockify"})
	})
	mux.HandleFunc("/sessions/", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, "/sessions/")
		if r.Method == http.MethodDelete {
			d.deleteCnt++
			_, ok := d.sessions[id]
			delete(d.sessions, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"stopped": ok})
			return
		}
		status, ok := d.sessions[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "session_not_found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"session_id": id, "status": status, "code": d.code, "oauth_state": d.oauthSt})
	})
	d.srv = httptest.NewServer(mux)
	t.Cleanup(d.srv.Close)
	return d
}

type obHandlerOAuthClient struct {
	mu        sync.Mutex
	exchanged []string
}

func (c *obHandlerOAuthClient) GetOrganizationUUID(ctx context.Context, sessionKey, proxyURL string) (string, error) {
	return "org-1", nil
}
func (c *obHandlerOAuthClient) GetAuthorizationCode(ctx context.Context, sessionKey, orgUUID, scope, codeChallenge, state, proxyURL string) (string, error) {
	return "", fmt.Errorf("not used")
}
func (c *obHandlerOAuthClient) ExchangeCodeForToken(ctx context.Context, code, codeVerifier, state, proxyURL string, isSetupToken bool) (*oauth.TokenResponse, error) {
	c.mu.Lock()
	c.exchanged = append(c.exchanged, code)
	c.mu.Unlock()
	return &oauth.TokenResponse{AccessToken: "sk-ant-oat01-handler", TokenType: "Bearer", ExpiresIn: 3600, RefreshToken: "rt", Scope: "user:inference"}, nil
}
func (c *obHandlerOAuthClient) RefreshToken(ctx context.Context, refreshToken, proxyURL, scope, clientID string) (*oauth.TokenResponse, error) {
	return nil, fmt.Errorf("not used")
}

type obHandlerProxyRepo struct{ service.ProxyRepository }

func (obHandlerProxyRepo) GetByID(ctx context.Context, id int64) (*service.Proxy, error) {
	return &service.Proxy{ID: id, Protocol: "http", Host: "172.19.0.1", Port: 18091, Status: service.StatusActive}, nil
}

// testAdminAuth simulates the adminAuth middleware at the router boundary:
// missing/invalid token -> 401; valid token sets the AuthSubject context value.
func testAdminAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.GetHeader("X-Test-Auth") {
		case "admin":
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1})
		case "restricted":
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 2})
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{KeyID: "k", Policy: adminaccess.Policy{FullAccess: false}}))
		default:
			response.Unauthorized(c, "未登录或令牌无效")
			c.Abort()
			return
		}
		c.Next()
	}
}

func newOAuthBrowserTestRouter(t *testing.T) (*gin.Engine, *obHandlerDaemon) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	d := newOBHandlerDaemon(t)
	client := &obHandlerOAuthClient{}
	oauthSvc := service.NewOAuthService(obHandlerProxyRepo{}, client)
	svc := service.NewOAuthBrowserService(oauthSvc, obHandlerProxyRepo{})
	svc.SetControlForTest(d.srv.URL, "test-token")
	h := NewOAuthBrowserHandlerWithService(svc)
	r := gin.New()
	ob := r.Group("/api/v1/admin/oauth-browser", testAdminAuth(), h.RequireAdmin)
	ob.POST("/start", h.Start)
	ob.GET("/status", h.Status)
	ob.POST("/stop", h.Stop)
	return r, d
}

func doOBReq(r *gin.Engine, method, path, body, auth string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Host = "gw.example:443"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-OAuth-Origin", "https://gw.example:443")
	if auth != "" {
		req.Header.Set("X-Test-Auth", auth)
	}
	r.ServeHTTP(rec, req)
	return rec
}

func decodeOBBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func TestOAuthBrowserRoutes_Unauth401(t *testing.T) {
	r, d := newOAuthBrowserTestRouter(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/admin/oauth-browser/start"},
		{http.MethodGet, "/api/v1/admin/oauth-browser/status?session_id=x"},
		{http.MethodPost, "/api/v1/admin/oauth-browser/stop"},
	} {
		rec := doOBReq(r, tc.method, tc.path, `{"proxy_id":7}`, "")
		require.Equal(t, http.StatusUnauthorized, rec.Code, tc.path)
	}
	require.Equal(t, 0, d.deleteCnt)
}

func TestOAuthBrowserRoutes_RestrictedAdmin403(t *testing.T) {
	r, _ := newOAuthBrowserTestRouter(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/admin/oauth-browser/start"},
		{http.MethodGet, "/api/v1/admin/oauth-browser/status?session_id=x"},
		{http.MethodPost, "/api/v1/admin/oauth-browser/stop"},
	} {
		rec := doOBReq(r, tc.method, tc.path, `{"proxy_id":7}`, "restricted")
		require.Equal(t, http.StatusForbidden, rec.Code, tc.path)
	}
}

func TestOAuthBrowserRoutes_FullAdminLifecycle(t *testing.T) {
	r, d := newOAuthBrowserTestRouter(t)
	rec := doOBReq(r, http.MethodPost, "/api/v1/admin/oauth-browser/start", `{"proxy_id":7}`, "admin")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := decodeOBBody(t, rec)
	require.Equal(t, float64(0), body["code"])
	data, _ := json.Marshal(body["data"])
	start := map[string]any{}
	require.NoError(t, json.Unmarshal(data, &start))
	sid, _ := start["session_id"].(string)
	require.NotEmpty(t, sid)
	require.Equal(t, "ready", start["state"])
	require.Contains(t, start["novnc_url"], "/oauth-browser-client/ob/")
	require.Contains(t, start["ws_url"], "/oauth-browser-client/ob/")
	require.Equal(t, false, start["blocked_by_exit"])

	rec = doOBReq(r, http.MethodGet, "/api/v1/admin/oauth-browser/status?session_id="+sid, "", "admin")
	require.Equal(t, http.StatusOK, rec.Code)
	body = decodeOBBody(t, rec)
	data, _ = json.Marshal(body["data"])
	st := map[string]any{}
	require.NoError(t, json.Unmarshal(data, &st))
	require.Equal(t, "ready", st["state"])

	// Simulate the daemon capturing the callback code; next poll exchanges and logs in.
	d.mu.Lock()
	for id := range d.sessions {
		d.sessions[id] = "code_found"
	}
	d.code = "cb-code"
	d.oauthSt = "cb-state"
	d.mu.Unlock()
	rec = doOBReq(r, http.MethodGet, "/api/v1/admin/oauth-browser/status?session_id="+sid, "", "admin")
	require.Equal(t, http.StatusOK, rec.Code)
	body = decodeOBBody(t, rec)
	data, _ = json.Marshal(body["data"])
	st = map[string]any{}
	require.NoError(t, json.Unmarshal(data, &st))
	require.Equal(t, "logged_in", st["state"])
	ti, _ := st["token_info"].(map[string]any)
	require.Equal(t, "sk-ant-oat01-handler", ti["access_token"])
	require.True(t, d.deleteCnt >= 1)

	rec = doOBReq(r, http.MethodPost, "/api/v1/admin/oauth-browser/stop", `{"session_id":"`+sid+`"}`, "admin")
	require.Equal(t, http.StatusOK, rec.Code)
	body = decodeOBBody(t, rec)
	data, _ = json.Marshal(body["data"])
	st = map[string]any{}
	require.NoError(t, json.Unmarshal(data, &st))
	require.Equal(t, false, st["stopped"])
}

func TestOAuthBrowserRoutes_BlockedByExit(t *testing.T) {
	r, d := newOAuthBrowserTestRouter(t)
	d.blocked = true
	rec := doOBReq(r, http.MethodPost, "/api/v1/admin/oauth-browser/start", `{"proxy_id":7}`, "admin")
	require.Equal(t, http.StatusOK, rec.Code)
	body := decodeOBBody(t, rec)
	data, _ := json.Marshal(body["data"])
	start := map[string]any{}
	require.NoError(t, json.Unmarshal(data, &start))
	require.Equal(t, true, start["blocked_by_exit"])
	require.Equal(t, "blocked_by_exit", start["status"])
	require.Empty(t, start["session_id"])
	require.Equal(t, 1, d.deleteCnt)
}

func TestOAuthBrowserRoutes_ValidationErrors(t *testing.T) {
	r, _ := newOAuthBrowserTestRouter(t)
	rec := doOBReq(r, http.MethodPost, "/api/v1/admin/oauth-browser/start", `{}`, "admin")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = doOBReq(r, http.MethodPost, "/api/v1/admin/oauth-browser/start", `not-json`, "admin")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = doOBReq(r, http.MethodGet, "/api/v1/admin/oauth-browser/status", "", "admin")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = doOBReq(r, http.MethodGet, "/api/v1/admin/oauth-browser/status?session_id=nope", "", "admin")
	require.Equal(t, http.StatusNotFound, rec.Code)
}
