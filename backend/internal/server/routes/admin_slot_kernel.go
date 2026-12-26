package routes

import (
	"github.com/MACOS-DO/sub4api/internal/handler"
	"github.com/gin-gonic/gin"
)

// registerSlotKernelRoutes 注册槽内核管理面（M3 P2-02）。
// 管理守卫、合规确认、审计中间件已在 admin 组上统一挂载。
func registerSlotKernelRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	sk := admin.Group("/slot-kernel", h.Admin.SlotKernel.RequireAdmin)
	{
		sk.GET("/overview", h.Admin.SlotKernel.Overview)
		sk.GET("/console", h.Admin.SlotKernel.Console)
		sk.GET("/settings", h.Admin.SlotKernel.GetSettings)
		sk.PUT("/settings", h.Admin.SlotKernel.UpdateSettings)
		sk.GET("/config", h.Admin.SlotKernel.GetConfig)
		sk.POST("/config/apply", h.Admin.SlotKernel.ApplyConfig)
		sk.POST("/rollback", h.Admin.SlotKernel.Rollback)
		sk.GET("/slots", h.Admin.SlotKernel.ListSlots)
		sk.POST("/slots/:id/:action", h.Admin.SlotKernel.SlotAction)
		sk.GET("/wire", h.Admin.SlotKernel.ListWire)
		sk.GET("/billing", h.Admin.SlotKernel.Billing)
		sk.GET("/telemetry/blocked", h.Admin.SlotKernel.TelemetryBlocked)
		sk.GET("/metrics", h.Admin.SlotKernel.Metrics)
		sk.POST("/probe", h.Admin.SlotKernel.Probe)
		sk.GET("/versions", h.Admin.SlotKernel.Versions)
		sk.POST("/versions/pin", h.Admin.SlotKernel.PinVersion)
		sk.GET("/canary", h.Admin.SlotKernel.Canary)
		sk.POST("/canary", h.Admin.SlotKernel.UpdateCanary)
	}
}
