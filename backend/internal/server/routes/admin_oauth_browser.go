package routes

import (
	"github.com/MACOS-DO/sub4api/internal/handler"
	"github.com/gin-gonic/gin"
)

// registerOAuthBrowserRoutes 注册远程浏览器嵌入式 OAuth 管理面。
// 管理守卫（adminAuth）、合规确认、审计中间件已在 admin 组上统一挂载；
// 这里再叠加完整权限管理员判定（与槽内核同一判定）。
func registerOAuthBrowserRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	ob := admin.Group("/oauth-browser", h.Admin.OAuthBrowser.RequireAdmin)
	{
		ob.POST("/start", h.Admin.OAuthBrowser.Start)
		ob.GET("/status", h.Admin.OAuthBrowser.Status)
		ob.POST("/stop", h.Admin.OAuthBrowser.Stop)
	}
}
