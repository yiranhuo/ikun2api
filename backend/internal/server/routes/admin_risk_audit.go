package routes

import (
	"github.com/gin-gonic/gin"

	"github.com/MACOS-DO/sub4api/internal/handler"
)

// registerRiskAuditRoutes mounts the 风险审计 console API under
// /api/v1/admin/risk-audit (full-permission admins only).
func registerRiskAuditRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	ra := admin.Group("/risk-audit", h.Admin.RiskAudit.RequireAdmin)
	ra.GET("/overview", h.Admin.RiskAudit.Overview)
	ra.GET("/policy", h.Admin.RiskAudit.GetPolicy)
	ra.PUT("/policy", h.Admin.RiskAudit.UpdatePolicy)
	ra.GET("/events", h.Admin.RiskAudit.Events)
	ra.GET("/bans", h.Admin.RiskAudit.Bans)
	ra.POST("/bans/:id/unban", h.Admin.RiskAudit.Unban)
	ra.POST("/refusal-cache/clear", h.Admin.RiskAudit.ClearRefusalCache)
}
