package admin

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/service"
)

// RiskAuditHandler exposes the 风险审计 console API (stats, block events, ban
// records, manual unban, upstream-400 category stats and policy form).
type RiskAuditHandler struct {
	svc *service.RiskControlService
}

// NewRiskAuditHandler builds the handler from the shared risk-control service.
func NewRiskAuditHandler(svc *service.RiskControlService) *RiskAuditHandler {
	return &RiskAuditHandler{svc: svc}
}

// RequireAdmin restricts the endpoints to full-permission administrators.
func (h *RiskAuditHandler) RequireAdmin(c *gin.Context) {
	if _, ok := businessReportAdminID(c); !ok {
		response.Forbidden(c, "仅完整权限的管理员可查看风险审计")
		c.Abort()
	}
}

func (h *RiskAuditHandler) actor(c *gin.Context) string {
	if v, ok := c.Get("user_id"); ok {
		return "admin:" + strings.TrimSpace(strings.ReplaceAll(strings.TrimSpace(toString(v)), "\n", ""))
	}
	return "admin"
}

func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	case float64:
		return strconv.FormatInt(int64(t), 10)
	}
	return ""
}

func (h *RiskAuditHandler) unavailable(c *gin.Context) bool {
	if h.svc == nil {
		response.Error(c, http.StatusServiceUnavailable, "风控服务未启用")
		return true
	}
	return false
}

// Overview returns stats + policy + refusal cache summary in one call.
func (h *RiskAuditHandler) Overview(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	ctx := c.Request.Context()
	cfg := h.svc.Policy(ctx)
	response.Success(c, gin.H{
		"stats":            h.svc.Stats(),
		"policy":           cfg,
		"refusal_cache":    h.svc.RefusalCacheEntries(),
		"active_bans":      h.svc.ListBans(50, false),
		"recent_events":    h.svc.ListEvents(20, "", ""),
		"server_time":      h.svc.Now().Format("2006-01-02T15:04:05Z07:00"),
		"shadow_mode_hint": "shadow_mode=true 时只记录不拦截；关闭后封禁、限速、并发与重复刷量才会生效。",
	})
}

// GetPolicy returns the current policy.
func (h *RiskAuditHandler) GetPolicy(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	response.Success(c, h.svc.Policy(c.Request.Context()))
}

// UpdatePolicy replaces the policy (full struct) and persists it.
func (h *RiskAuditHandler) UpdatePolicy(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	var cfg service.RiskControlConfig
	if err := c.ShouldBindJSON(&cfg); err != nil {
		response.BadRequest(c, "请求格式错误: "+err.Error())
		return
	}
	updated, err := h.svc.UpdatePolicy(c.Request.Context(), cfg)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	response.Success(c, updated)
}

// Events lists recent risk events.
func (h *RiskAuditHandler) Events(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	response.Success(c, gin.H{"items": h.svc.ListEvents(limit, c.Query("action"), c.Query("rule"))})
}

// Bans lists ban records.
func (h *RiskAuditHandler) Bans(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	includeInactive := c.Query("include_inactive") == "true" || c.Query("include_inactive") == "1"
	response.Success(c, gin.H{"items": h.svc.ListBans(limit, includeInactive)})
}

// Unban manually clears a ban record.
func (h *RiskAuditHandler) Unban(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "无效的封禁 ID")
		return
	}
	if err := h.svc.Unban(c.Request.Context(), id, h.actor(c)); err != nil {
		response.NotFound(c, "封禁记录不存在")
		return
	}
	response.Success(c, gin.H{"unbanned": id})
}

// ClearRefusalCache wipes the refusal cache and replay400 memory.
func (h *RiskAuditHandler) ClearRefusalCache(c *gin.Context) {
	if h.unavailable(c) {
		return
	}
	if err := h.svc.ClearRefusalCache(c.Request.Context()); err != nil {
		response.Error(c, http.StatusInternalServerError, "清理拒答缓存失败: "+err.Error())
		return
	}
	response.Success(c, gin.H{"cleared": true})
}
