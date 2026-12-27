package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"
)

// SlotKernelHandler 暴露槽内核的管理面 REST（M3 P2-01..P2-03/P2-06）：
//
//	GET  /api/v1/admin/slot-kernel/overview
//	GET  /api/v1/admin/slot-kernel/settings
//	PUT  /api/v1/admin/slot-kernel/settings        {settings, if_match}
//	GET  /api/v1/admin/slot-kernel/config?format=yaml
//	POST /api/v1/admin/slot-kernel/config/apply    {yaml, dry_run, if_match}
//	POST /api/v1/admin/slot-kernel/rollback        {revision}
//	GET  /api/v1/admin/slot-kernel/slots
//	POST /api/v1/admin/slot-kernel/slots/:id/:action
//	GET  /api/v1/admin/slot-kernel/wire?sample=N
//	GET  /api/v1/admin/slot-kernel/telemetry/blocked
//	POST /api/v1/admin/slot-kernel/probe           {i_have_quota:true}
//	GET  /api/v1/admin/slot-kernel/versions
//	POST /api/v1/admin/slot-kernel/versions/pin    {version, percent}
//
// 版本历史（slot_kernel_config_revisions）用 db 直连写入，保留最近 50 条。
type SlotKernelHandler struct {
	settingService *service.SettingService
	kernel         *slotkernel.SlotKernelService
	db             *sql.DB
	// gateway 提供 CRAG 逐轮内核的实时工作量（可空：单测/未接线时控制台返回空）。
	gateway *service.GatewayService
}

// SetGateway 注入网关引用（wire_gen 在构造后调用；nil 安全）。
func (h *SlotKernelHandler) SetGateway(gw *service.GatewayService) {
	if h != nil {
		h.gateway = gw
	}
}

// NewSlotKernelHandler 构造槽内核管理处理器。
func NewSlotKernelHandler(settingService *service.SettingService, kernel *slotkernel.SlotKernelService, db *sql.DB) *SlotKernelHandler {
	return &SlotKernelHandler{settingService: settingService, kernel: kernel, db: db}
}

// RequireAdmin 限制为完整权限管理员（与经营报表同一判定）。
func (h *SlotKernelHandler) RequireAdmin(c *gin.Context) {
	if _, ok := businessReportAdminID(c); !ok {
		response.Forbidden(c, "仅完整权限的管理员可操作槽内核配置")
		c.Abort()
	}
}

// slotKernelRevision 从 version 表行数派生一个单调递增的修订号（不存在则 1）。
func (h *SlotKernelHandler) nextRevision(ctx context.Context) int64 {
	if h.db == nil {
		return 1
	}
	var rev sql.NullInt64
	if err := h.db.QueryRowContext(ctx, `SELECT MAX(revision) FROM slot_kernel_config_revisions`).Scan(&rev); err != nil || !rev.Valid {
		return 1
	}
	return rev.Int64 + 1
}

func (h *SlotKernelHandler) recordRevision(ctx context.Context, revision int64, rawJSON []byte, actor string) {
	if h.db == nil {
		return
	}
	yamlBytes, err := slotKernelJSONToYAML(rawJSON)
	if err != nil {
		yamlBytes = rawJSON
	}
	sum := sha256.Sum256(rawJSON)
	_, _ = h.db.ExecContext(ctx, `
		INSERT INTO slot_kernel_config_revisions (revision, sha256, yaml_snapshot, actor)
		VALUES ($1,$2,$3,$4) ON CONFLICT (revision) DO NOTHING`,
		revision, hex.EncodeToString(sum[:]), string(yamlBytes), actor)
	// 只保留最近 50 条。
	_, _ = h.db.ExecContext(ctx, `
		DELETE FROM slot_kernel_config_revisions WHERE id NOT IN (
			SELECT id FROM slot_kernel_config_revisions ORDER BY revision DESC LIMIT 50
		)`)
}

// slotKernelAdminActor 从上下文取操作人标识（审计用）。
func slotKernelAdminActor(c *gin.Context) string {
	if v, ok := c.Get("user_id"); ok {
		return fmt.Sprintf("admin:%v", v)
	}
	return "admin"
}

// Overview GET /overview
func (h *SlotKernelHandler) Overview(c *gin.Context) {
	ctx := c.Request.Context()
	settings, revision, err := h.settingService.SlotKernelSettingsProvider().Get(ctx)
	if err != nil {
		settings = slotkernel.DefaultSlotKernelSettings()
		revision = 0
	}
	slots := h.kernelSafe().ListSlots()
	byState := map[string]int{}
	for _, s := range slots {
		byState[s.State]++
	}
	driftScore, driftAlert := h.kernelSafe().DriftStatus()
	_, blocked := h.kernelSafe().BlockedSnapshot()
	blockedEntries := make([]gin.H, 0, len(blocked))
	for _, b := range blocked {
		blockedEntries = append(blockedEntries, gin.H{"host": b.Host, "path": b.Path, "count": b.Count, "last_at": b.LastAt})
	}
	pinned, percent := h.pinnedVersion(ctx)
	response.Success(c, gin.H{
		"enabled":                 settings.Enabled,
		"version":                 settings.Version,
		"pinned_version":          pinned,
		"pin_percent":             percent,
		"revision":                revision,
		"slots_total":             len(slots),
		"slots_by_state":          byState,
		"drift_score":             driftScore,
		"drift_alert":             driftAlert,
		"requests_total":          h.kernelSafe().RequestsTotal(),
		"restarts_total":          h.kernelSafe().RestartsTotal(),
		"telemetry_blocked_total": h.kernelSafe().TelemetryBlockedTotal(),
		"telemetry_blocked":       blockedEntries,
		"billing":                 h.kernelSafe().BillingSnapshot(),
	})
}

// Billing GET /billing：响应侧计费漂移监控快照（usage.service_tier 与
// anthropic-ratelimit-unified-status 的观测计数/告警；只读脱敏元数据）。
func (h *SlotKernelHandler) Billing(c *gin.Context) {
	response.Success(c, h.kernelSafe().BillingSnapshot())
}

func (h *SlotKernelHandler) kernelSafe() *slotkernel.SlotKernelService {
	if h.kernel != nil {
		return h.kernel
	}
	return &slotkernel.SlotKernelService{}
}

// GetSettings GET /settings → {settings, revision}
func (h *SlotKernelHandler) GetSettings(c *gin.Context) {
	settings, revision, err := h.settingService.SlotKernelSettingsProvider().Get(c.Request.Context())
	if err != nil {
		if !errors.Is(err, slotkernel.ErrSettingMissing) {
			response.ErrorFrom(c, err)
			return
		}
		// 尚未落库：返回默认配置（enabled=false），revision=0。
		settings, revision = slotkernel.DefaultSlotKernelSettings(), 0
	}
	response.Success(c, gin.H{"settings": settings, "revision": revision})
}

// UpdateSettings PUT /settings {settings, if_match}
func (h *SlotKernelHandler) UpdateSettings(c *gin.Context) {
	var req struct {
		Settings json.RawMessage `json:"settings" binding:"required"`
		IfMatch  int64           `json:"if_match"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	ctx := c.Request.Context()
	// 严格校验（未知键、越界值都拒），失败不落库。
	settings, err := slotkernel.ValidateSlotKernelSettings(req.Settings)
	if err != nil {
		response.ErrorWithDetails(c, http.StatusBadRequest, "invalid slot kernel settings", err.Error(), nil)
		return
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	rev, err := h.settingService.SetSlotKernelSettingsRaw(ctx, string(raw), req.IfMatch)
	if err != nil {
		if errors.Is(err, slotkernel.ErrRevisionMismatch) {
			response.ErrorWithDetails(c, http.StatusConflict, "revision conflict", "if_match does not match current revision", map[string]string{"code": "REVISION_CONFLICT"})
			return
		}
		response.ErrorFrom(c, err)
		return
	}
	h.settingService.SlotKernelSettingsProvider().Invalidate()
	h.recordRevision(ctx, h.nextRevision(ctx), raw, slotKernelAdminActor(c))
	response.Success(c, gin.H{"settings": settings, "revision": rev})
}

// slotKernelJSONToYAML 把槽内核设置 JSON 无损转成 YAML。
func slotKernelJSONToYAML(raw []byte) ([]byte, error) {
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	return yaml.Marshal(generic)
}

// slotKernelYAMLToJSON 把 YAML 转回 JSON 并做严格结构校验。
func slotKernelYAMLToJSON(y []byte) ([]byte, *slotkernel.SlotKernelSettings, error) {
	var generic any
	if err := yaml.Unmarshal(y, &generic); err != nil {
		return nil, nil, err
	}
	// yaml.v3 产出 map[string]any（键为 string）；JSON 往返统一成 json.Number 规范形态。
	norm, err := normalizeYAMLValue(generic)
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return nil, nil, err
	}
	settings, err := slotkernel.ValidateSlotKernelSettings(raw)
	if err != nil {
		return nil, nil, err
	}
	canon, err := json.Marshal(settings)
	if err != nil {
		return nil, nil, err
	}
	return canon, settings, nil
}

func normalizeYAMLValue(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			nv, err := normalizeYAMLValue(val)
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			nv, err := normalizeYAMLValue(val)
			if err != nil {
				return nil, err
			}
			out[fmt.Sprintf("%v", k)] = nv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			nv, err := normalizeYAMLValue(val)
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return nil, err
		}
		return f, nil
	case int:
		return float64(t), nil
	case int64:
		return float64(t), nil
	default:
		return v, nil
	}
}

// GetConfig GET /config?format=yaml|json
func (h *SlotKernelHandler) GetConfig(c *gin.Context) {
	settings, revision, err := h.settingService.SlotKernelSettingsProvider().Get(c.Request.Context())
	if err != nil {
		if !errors.Is(err, slotkernel.ErrSettingMissing) {
			response.ErrorFrom(c, err)
			return
		}
		settings, revision = slotkernel.DefaultSlotKernelSettings(), 0
	}
	raw, _ := json.Marshal(settings)
	format := strings.ToLower(strings.TrimSpace(c.DefaultQuery("format", "yaml")))
	if format == "json" {
		response.Success(c, gin.H{"format": "json", "json": string(raw), "revision": revision})
		return
	}
	y, err := slotKernelJSONToYAML(raw)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"format": "yaml", "yaml": string(y), "revision": revision})
}

// ApplyConfig POST /config/apply {yaml, dry_run, if_match}
func (h *SlotKernelHandler) ApplyConfig(c *gin.Context) {
	var req struct {
		YAML    string `json:"yaml"`
		DryRun  bool   `json:"dry_run"`
		IfMatch int64  `json:"if_match"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	ctx := c.Request.Context()
	current, revision, err := h.settingService.SlotKernelSettingsProvider().Get(ctx)
	if err != nil {
		current = slotkernel.DefaultSlotKernelSettings()
		revision = 0
	}
	want, settings, err := slotKernelYAMLToJSON([]byte(req.YAML))
	if err != nil {
		response.Success(c, gin.H{"valid": false, "error": err.Error(), "diff": []string{}, "applied": false, "revision": revision})
		return
	}
	curRaw, _ := json.Marshal(current)
	diff := slotKernelConfigDiff(curRaw, want)
	if req.DryRun {
		response.Success(c, gin.H{"valid": true, "diff": diff, "applied": false, "revision": revision})
		return
	}
	newRev, err := h.settingService.SetSlotKernelSettingsRaw(ctx, string(want), req.IfMatch)
	if err != nil {
		if errors.Is(err, slotkernel.ErrRevisionMismatch) {
			response.ErrorWithDetails(c, http.StatusConflict, "revision conflict", "if_match does not match current revision", map[string]string{"code": "REVISION_CONFLICT"})
			return
		}
		response.ErrorFrom(c, err)
		return
	}
	h.settingService.SlotKernelSettingsProvider().Invalidate()
	h.recordRevision(ctx, h.nextRevision(ctx), want, slotKernelAdminActor(c))
	response.Success(c, gin.H{"valid": true, "diff": diff, "applied": true, "revision": newRev, "settings": settings})
}

// slotKernelConfigDiff 逐行比较两份 JSON 的键路径差异（仅给出路径，不输出值）。
func slotKernelConfigDiff(a, b []byte) []string {
	var am, bm map[string]any
	_ = json.Unmarshal(a, &am)
	_ = json.Unmarshal(b, &bm)
	var diff []string
	var walk func(prefix string, x, y map[string]any)
	walk = func(prefix string, x, y map[string]any) {
		seen := map[string]bool{}
		for k := range x {
			seen[k] = true
		}
		for k := range y {
			seen[k] = true
		}
		for k := range seen {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			xv, xok := x[k]
			yv, yok := y[k]
			xm, xIsMap := xv.(map[string]any)
			ym, yIsMap := yv.(map[string]any)
			switch {
			case xok && !yok:
				diff = append(diff, "- "+path)
			case !xok && yok:
				diff = append(diff, "+ "+path)
			case xIsMap && yIsMap:
				walk(path, xm, ym)
			default:
				xs, _ := json.Marshal(xv)
				ys, _ := json.Marshal(yv)
				if string(xs) != string(ys) {
					diff = append(diff, "~ "+path)
				}
			}
		}
	}
	walk("", am, bm)
	if diff == nil {
		diff = []string{}
	}
	return diff
}

// Rollback POST /rollback {revision}
func (h *SlotKernelHandler) Rollback(c *gin.Context) {
	var req struct {
		Revision int64 `json:"revision" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	if h.db == nil {
		response.ErrorFrom(c, errors.New("slot kernel rollback: no database"))
		return
	}
	ctx := c.Request.Context()
	var snapshot string
	err := h.db.QueryRowContext(ctx, `SELECT yaml_snapshot FROM slot_kernel_config_revisions WHERE revision=$1`, req.Revision).Scan(&snapshot)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "revision not found")
			return
		}
		response.ErrorFrom(c, err)
		return
	}
	raw, settings, err := slotKernelYAMLToJSON([]byte(snapshot))
	if err == nil {
		// 兼容早期直接存 JSON 的快照。
		settings, err = slotkernel.ValidateSlotKernelSettings([]byte(snapshot))
		if err == nil {
			raw, _ = json.Marshal(settings)
		}
	}
	if err != nil {
		response.ErrorWithDetails(c, http.StatusBadRequest, "invalid snapshot", err.Error(), nil)
		return
	}
	rev, err := h.settingService.SetSlotKernelSettingsRaw(ctx, string(raw), 0)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	h.settingService.SlotKernelSettingsProvider().Invalidate()
	h.recordRevision(ctx, h.nextRevision(ctx), raw, slotKernelAdminActor(c))
	response.Success(c, gin.H{"settings": settings, "revision": rev})
}

// ListSlots GET /slots
func (h *SlotKernelHandler) ListSlots(c *gin.Context) {
	slots := h.kernelSafe().ListSlots()
	out := make([]gin.H, 0, len(slots))
	for _, s := range slots {
		out = append(out, slotInfoJSON(s))
	}
	response.Success(c, gin.H{"slots": out})
}

func slotInfoJSON(s slotkernel.SlotInfo) gin.H {
	return gin.H{
		"id": s.ID, "account_id": s.AccountID, "state": s.State, "pid": s.PID,
		"restarts": s.Restarts, "last_active": s.LastActive, "proxy_bound": s.ProxyBound,
		"model": s.Model, "leased": s.Leased,
	}
}

// SlotAction POST /slots/:id/:action
func (h *SlotKernelHandler) SlotAction(c *gin.Context) {
	id := c.Param("id")
	action := c.Param("action")
	switch action {
	case "start", "stop", "restart", "drain":
	default:
		response.BadRequest(c, "unknown action: "+action)
		return
	}
	if err := h.kernelSafe().SlotAction(c.Request.Context(), id, action); err != nil {
		response.ErrorWithDetails(c, http.StatusBadRequest, "slot action failed", err.Error(), nil)
		return
	}
	response.Success(c, gin.H{"id": id, "action": action, "ok": true})
}

// ListWire GET /wire?sample=N（脱敏：只返回标签统计与头名，不返回值）
func (h *SlotKernelHandler) ListWire(c *gin.Context) {
	n, _ := strconv.Atoi(c.DefaultQuery("sample", "20"))
	if n <= 0 {
		n = 20
	}
	if n > 200 {
		n = 200
	}
	samples := h.kernelSafe().WireSnapshot(n)
	out := make([]gin.H, 0, len(samples))
	for _, s := range samples {
		out = append(out, gin.H{
			"at": s.At, "account_id": s.AccountID, "model": s.Model,
			"has_billing": s.HasBilling, "cch_present": s.CCHPresent, "cch_match": s.CCHMatch,
			"fp3_match": s.FP3Match, "fp_version_match": s.FPVersionMatch,
			"beta_set": s.BetaSet, "header_names": s.HeaderNames, "reasons": s.Reasons,
		})
	}
	response.Success(c, gin.H{"samples": out})
}

// TelemetryBlocked GET /telemetry/blocked
func (h *SlotKernelHandler) TelemetryBlocked(c *gin.Context) {
	total, hits := h.kernelSafe().BlockedSnapshot()
	entries := make([]gin.H, 0, len(hits))
	for _, b := range hits {
		entries = append(entries, gin.H{"host": b.Host, "path": b.Path, "count": b.Count, "last_at": b.LastAt})
	}
	response.Success(c, gin.H{"total": total, "entries": entries})
}

// Metrics GET /metrics?format=prometheus|alerts
//
// 只返回数值型指标（计数器/仪表，标签仅限 host/path/outcome），不含任何请求内容、
// 凭据或头值；format=alerts 返回基于同一阈值的告警规则 YAML。
func (h *SlotKernelHandler) Metrics(c *gin.Context) {
	kernel := h.kernelSafe()
	m := kernel.Metrics()
	if format := strings.ToLower(strings.TrimSpace(c.DefaultQuery("format", "prometheus"))); format == "alerts" {
		threshold := slotkernel.DefaultSlotKernelSettings().Wire.DriftAlertThreshold
		if st := kernel.Provider().GetRuntime(c.Request.Context()); st != nil && st.Wire.DriftAlertThreshold > 0 {
			threshold = st.Wire.DriftAlertThreshold
		}
		c.Header("Content-Type", "text/yaml; charset=utf-8")
		c.String(http.StatusOK, m.RenderAlertsYAML(threshold))
		return
	}
	prefix := slotkernel.DefaultSlotKernelSettings().Observability.MetricsPrefix
	if st := kernel.Provider().GetRuntime(c.Request.Context()); st != nil && st.Observability.MetricsPrefix != "" {
		prefix = st.Observability.MetricsPrefix
	}
	text := m.Render()
	if strings.TrimSpace(text) == "" {
		text = "# no slot kernel metrics recorded yet (prefix " + prefix + ")\n"
	}
	c.Header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	c.String(http.StatusOK, text)
}

// Probe POST /probe {i_have_quota:true}
func (h *SlotKernelHandler) Probe(c *gin.Context) {
	var req struct {
		IHaveQuota bool `json:"i_have_quota"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	if !req.IHaveQuota {
		response.ErrorWithDetails(c, http.StatusBadRequest, "probe requires i_have_quota=true", "probe sends a real request to the slot process and consumes quota", map[string]string{"code": "PROBE_QUOTA_NOT_ACKNOWLEDGED"})
		return
	}
	ctx := c.Request.Context()
	settings := h.kernelSafe().Provider().GetRuntime(ctx)
	if settings == nil || !settings.Enabled {
		response.ErrorWithDetails(c, http.StatusServiceUnavailable, "slot kernel disabled", "slot kernel is disabled", nil)
		return
	}
	started := time.Now()
	slot := h.kernelSafe().GetSlot(0)
	resp := gin.H{"ok": false, "message": "", "latency_ms": int64(0)}
	if slot != nil {
		resp["slot_id"] = slot.ID
	}
	// 不擅自拉起新进程造真实请求：仅汇报当前可用性（真实请求留给 /v1/messages 链路 P1-09 覆盖）。
	if h.kernelSafe().HasCapacity(ctx, 0, nil) {
		resp["ok"] = true
		resp["message"] = "slot kernel enabled; capacity available (no request sent by probe)"
	}
	resp["latency_ms"] = time.Since(started).Milliseconds()
	response.Success(c, resp)
}

func (h *SlotKernelHandler) pinnedVersion(ctx context.Context) (string, int) {
	if h.settingService == nil {
		return "", 0
	}
	pin := h.settingService.GetSlotKernelPin(ctx)
	if pin == nil {
		return "", 0
	}
	return pin.Version, pin.Percent
}

// Versions GET /versions
func (h *SlotKernelHandler) Versions(c *gin.Context) {
	ctx := c.Request.Context()
	settings := h.kernelSafe().Provider().GetRuntime(ctx)
	current := ""
	if settings != nil {
		current = settings.Version
	}
	profiles := make([]string, 0, len(settings.Profiles))
	for k := range settings.Profiles {
		profiles = append(profiles, k)
	}
	pinned, percent := h.pinnedVersion(ctx)
	response.Success(c, gin.H{"current": current, "pinned": pinned, "percent": percent, "profiles": profiles})
}

// PinVersion POST /versions/pin {version, percent}
func (h *SlotKernelHandler) PinVersion(c *gin.Context) {
	var req struct {
		Version string `json:"version" binding:"required"`
		Percent int    `json:"percent"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	if req.Percent < 0 || req.Percent > 100 {
		response.BadRequest(c, "percent must be 0..100")
		return
	}
	if !slotKernelVersionRe.MatchString(req.Version) {
		response.BadRequest(c, "version must look like 2.1.353")
		return
	}
	ctx := c.Request.Context()
	if err := h.settingService.SetSlotKernelPin(ctx, req.Version, req.Percent); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	settings := h.kernelSafe().Provider().GetRuntime(ctx)
	current := ""
	if settings != nil {
		current = settings.Version
	}
	response.Success(c, gin.H{"current": current, "pinned": req.Version, "percent": req.Percent})
}

var slotKernelVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// Canary GET /canary：mimic 模板灰度（P1-2）快照。
func (h *SlotKernelHandler) Canary(c *gin.Context) {
	k := h.kernelSafe()
	response.Success(c, gin.H{
		"snapshot": k.Canary().Snapshot(),
		"config":   k.Canary().Config(),
	})
}

// UpdateCanary POST /canary {candidate, percent, reset}
//
//	candidate 非空 → 设置候选 blocks（同时清掉 tripped，视为人工 reset）；
//	reset=true    → 只清 tripped（保留候选与 percent）。
//	candidate 必须与 claude_oauth_system_prompt_blocks 同格式（ValidateClaudeOAuthSystemPromptBlocksConfig）。
func (h *SlotKernelHandler) UpdateCanary(c *gin.Context) {
	var req struct {
		Candidate string `json:"candidate"`
		Percent   *int   `json:"percent"`
		Reset     bool   `json:"reset"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	k := h.kernelSafe()
	canary := k.Canary()
	ctx := c.Request.Context()
	if req.Reset && strings.TrimSpace(req.Candidate) == "" {
		canary.Reset()
		response.Success(c, gin.H{"snapshot": canary.Snapshot(), "config": canary.Config()})
		return
	}
	if strings.TrimSpace(req.Candidate) != "" {
		// G11: a candidate is either the mimic system-prompt blocks JSON array
		// (existing format) or a CRAG persona template JSON object
		// (persona_preset / custom_blocks / caller_system_policy).
		if slotkernel.IsMimicBlocksCandidate(req.Candidate) {
			if err := service.ValidateClaudeOAuthSystemPromptBlocksConfig(req.Candidate); err != nil {
				response.BadRequest(c, "invalid canary candidate: "+err.Error())
				return
			}
		} else if _, err := slotkernel.ParseCragCanaryCandidate(req.Candidate); err != nil {
			response.BadRequest(c, "invalid canary candidate: "+err.Error())
			return
		}
		if req.Percent == nil {
			response.BadRequest(c, "percent is required when setting a candidate")
			return
		}
		if *req.Percent < 0 || *req.Percent > 100 {
			response.BadRequest(c, "percent must be 0..100")
			return
		}
		canary.Configure(req.Candidate, *req.Percent)
		if err := h.settingService.SetSlotKernelCanaryConfig(ctx, canary.Config()); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		response.Success(c, gin.H{"snapshot": canary.Snapshot(), "config": canary.Config()})
		return
	}
	if req.Percent != nil {
		cfg := canary.Config()
		canary.Configure(cfg.Candidate, *req.Percent)
		if err := h.settingService.SetSlotKernelCanaryConfig(ctx, canary.Config()); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		response.Success(c, gin.H{"snapshot": canary.Snapshot(), "config": canary.Config()})
		return
	}
	response.BadRequest(c, "nothing to update: provide candidate+percent or reset=true")
}
