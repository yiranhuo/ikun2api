package admin

import (
	"errors"
	"net/http"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
)

// OAuthBrowserHandler 暴露「远程浏览器嵌入式 OAuth」管理面 REST：
//
//	POST /api/v1/admin/oauth-browser/start   {proxy_id, proxy_url?}
//	GET  /api/v1/admin/oauth-browser/status?session_id=
//	POST /api/v1/admin/oauth-browser/stop    {session_id}
//
// 仅完整权限管理员可用（与槽内核/经营报表同一判定）。
// 真正的浏览器进程（Chromium + Xtigervnc + websockify）跑在宿主机守护进程里，
// 由 service.OAuthBrowserService 通过控制 API 驱动；本处理器只做鉴权、参数校验
// 和响应封装。
type OAuthBrowserHandler struct {
	svc *service.OAuthBrowserService
}

// NewOAuthBrowserHandler 构造远程浏览器 OAuth 处理器。
func NewOAuthBrowserHandler(oauthService *service.OAuthService, proxyRepo service.ProxyRepository) *OAuthBrowserHandler {
	return &OAuthBrowserHandler{svc: service.NewOAuthBrowserService(oauthService, proxyRepo)}
}

// NewOAuthBrowserHandlerWithService 供单测注入预构造的服务。
func NewOAuthBrowserHandlerWithService(svc *service.OAuthBrowserService) *OAuthBrowserHandler {
	return &OAuthBrowserHandler{svc: svc}
}

// RequireAdmin 限制为完整权限管理员。
func (h *OAuthBrowserHandler) RequireAdmin(c *gin.Context) {
	if _, ok := businessReportAdminID(c); !ok {
		response.Forbidden(c, "仅完整权限的管理员可操作远程浏览器授权")
		c.Abort()
	}
}

// oauthBrowserOrigin 还原管理员访问面板时的 origin（远程浏览器给出的 noVNC/WS 地址
// 必须落在同一 origin 下才能被前端 iframe 加载、并被网关 CSP 放行）。
func oauthBrowserOrigin(c *gin.Context) string {
	scheme := "https"
	if c.Request.TLS == nil && !strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
		if !strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https") {
			scheme = "http"
		}
	}
	if c.Request.TLS != nil {
		scheme = "https"
	}
	host := strings.TrimSpace(c.GetHeader("X-Forwarded-Host"))
	if host == "" {
		host = c.Request.Host
	}
	host = strings.TrimSpace(strings.Split(host, ",")[0])
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

func (h *OAuthBrowserHandler) writeError(c *gin.Context, err error) {
	if err == nil {
		return
	}
	var obErr *service.OAuthBrowserError
	if errors.As(err, &obErr) {
		status := obErr.Status
		if status == 0 {
			status = http.StatusBadGateway
		}
		if status >= 500 {
			response.ErrorWithDetails(c, status, obErr.Message, obErr.Code, nil)
			return
		}
		response.ErrorWithDetails(c, status, obErr.Message, obErr.Code, nil)
		return
	}
	response.Error(c, http.StatusInternalServerError, "远程浏览器授权处理失败")
}

// Start 启动远程浏览器授权会话（POST /admin/oauth-browser/start）。
func (h *OAuthBrowserHandler) Start(c *gin.Context) {
	ownerID, ok := businessReportAdminID(c)
	if !ok {
		response.Forbidden(c, "仅完整权限的管理员可操作远程浏览器授权")
		return
	}
	if h.svc == nil {
		response.ErrorWithDetails(c, http.StatusServiceUnavailable, "远程浏览器服务未初始化", "oauth_browser_unavailable", nil)
		return
	}
	var in service.OAuthBrowserStartInput
	if err := c.ShouldBindJSON(&in); err != nil {
		response.ErrorWithDetails(c, http.StatusBadRequest, "请求体不是合法的 JSON", "invalid_request", nil)
		return
	}
	res, err := h.svc.Start(c.Request.Context(), ownerID, in, oauthBrowserOrigin(c))
	if err != nil {
		h.writeError(c, err)
		return
	}
	response.Success(c, res)
}

// Status 轮询远程浏览器会话状态（GET /admin/oauth-browser/status?session_id=）。
func (h *OAuthBrowserHandler) Status(c *gin.Context) {
	if _, ok := businessReportAdminID(c); !ok {
		response.Forbidden(c, "仅完整权限的管理员可操作远程浏览器授权")
		return
	}
	if h.svc == nil {
		response.ErrorWithDetails(c, http.StatusServiceUnavailable, "远程浏览器服务未初始化", "oauth_browser_unavailable", nil)
		return
	}
	res, err := h.svc.Status(c.Request.Context(), c.Query("session_id"), oauthBrowserOrigin(c))
	if err != nil {
		h.writeError(c, err)
		return
	}
	response.Success(c, res)
}

// Stop 结束远程浏览器会话（POST /admin/oauth-browser/stop）。
func (h *OAuthBrowserHandler) Stop(c *gin.Context) {
	if _, ok := businessReportAdminID(c); !ok {
		response.Forbidden(c, "仅完整权限的管理员可操作远程浏览器授权")
		return
	}
	if h.svc == nil {
		response.ErrorWithDetails(c, http.StatusServiceUnavailable, "远程浏览器服务未初始化", "oauth_browser_unavailable", nil)
		return
	}
	var in struct {
		SessionID string `json:"session_id"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		response.ErrorWithDetails(c, http.StatusBadRequest, "请求体不是合法的 JSON", "invalid_request", nil)
		return
	}
	stopped, err := h.svc.Stop(c.Request.Context(), in.SessionID, oauthBrowserOrigin(c))
	if err != nil {
		h.writeError(c, err)
		return
	}
	response.Success(c, gin.H{"stopped": stopped})
}
