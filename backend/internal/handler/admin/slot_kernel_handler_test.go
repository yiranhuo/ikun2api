package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/server/middleware"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// slotKernelAdminTestRepo 是可变更的内存 SettingRepository（带 UpdatedAt 演进，供 revision 测试）。
type slotKernelAdminTestRepo struct {
	data map[string]*service.Setting
	rev  int64
}

func newSlotKernelAdminTestRepo() *slotKernelAdminTestRepo {
	return &slotKernelAdminTestRepo{data: map[string]*service.Setting{}}
}

func (r *slotKernelAdminTestRepo) Get(_ context.Context, key string) (*service.Setting, error) {
	st, ok := r.data[key]
	if !ok {
		return nil, service.ErrSettingNotFound
	}
	cp := *st
	return &cp, nil
}
func (r *slotKernelAdminTestRepo) GetValue(ctx context.Context, key string) (string, error) {
	st, err := r.Get(ctx, key)
	if err != nil {
		return "", err
	}
	return st.Value, nil
}
func (r *slotKernelAdminTestRepo) Set(_ context.Context, key, value string) error {
	r.rev++
	r.data[key] = &service.Setting{Key: key, Value: value, UpdatedAt: time.Unix(1700000000, r.rev*1000)}
	return nil
}
func (r *slotKernelAdminTestRepo) GetMultiple(ctx context.Context, keys []string) (map[string]string, error) {
	out := map[string]string{}
	for _, k := range keys {
		if v, err := r.GetValue(ctx, k); err == nil {
			out[k] = v
		}
	}
	return out, nil
}
func (r *slotKernelAdminTestRepo) SetMultiple(_ context.Context, settings map[string]string) error {
	for k, v := range settings {
		r.rev++
		r.data[k] = &service.Setting{Key: k, Value: v, UpdatedAt: time.Unix(1700000000, r.rev*1000)}
	}
	return nil
}
func (r *slotKernelAdminTestRepo) GetAll(_ context.Context) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range r.data {
		out[k] = v.Value
	}
	return out, nil
}
func (r *slotKernelAdminTestRepo) Delete(_ context.Context, key string) error {
	delete(r.data, key)
	return nil
}

func newSlotKernelAdminTestRouter(t *testing.T, repo *slotKernelAdminTestRepo) (*gin.Engine, *service.SettingService, *SlotKernelHandler) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc := service.NewSettingService(repo, nil)
	provider := svc.SlotKernelSettingsProvider()
	kernel := slotkernel.NewSlotKernelService(provider, t.TempDir())
	kernel.SetSessionStore(slotkernel.NewMemorySessionStore())
	h := NewSlotKernelHandler(svc, kernel, nil)
	r := gin.New()
	g := r.Group("/api/v1/admin/slot-kernel")
	g.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 7})
		c.Next()
	})
	g.Use(h.RequireAdmin)
	g.GET("/overview", h.Overview)
	g.GET("/console", h.Console)
	g.GET("/settings", h.GetSettings)
	g.PUT("/settings", h.UpdateSettings)
	g.GET("/config", h.GetConfig)
	g.POST("/config/apply", h.ApplyConfig)
	g.GET("/slots", h.ListSlots)
	g.GET("/wire", h.ListWire)
	g.GET("/telemetry/blocked", h.TelemetryBlocked)
	g.GET("/metrics", h.Metrics)
	g.POST("/probe", h.Probe)
	g.GET("/versions", h.Versions)
	g.POST("/versions/pin", h.PinVersion)
	return r, svc, h
}

func slotKernelAdminDoJSON(t *testing.T, r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestSlotKernelHandler_RequireAdminRejectsMissingSubject(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &SlotKernelHandler{}
	r := gin.New()
	r.GET("/x", h.RequireAdmin, func(c *gin.Context) { c.Status(200) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
	require.Equal(t, http.StatusForbidden, w.Code)
}

func TestSlotKernelHandler_SettingsRoundTripAndRevisionConflict(t *testing.T) {
	repo := newSlotKernelAdminTestRepo()
	r, _, _ := newSlotKernelAdminTestRouter(t, repo)

	w := slotKernelAdminDoJSON(t, r, "GET", "/api/v1/admin/slot-kernel/settings", nil)
	require.Equal(t, http.StatusOK, w.Code)
	var got struct {
		Data struct {
			Settings slotkernel.SlotKernelSettings `json:"settings"`
			Revision int64                         `json:"revision"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.False(t, got.Data.Settings.Enabled)
	require.Equal(t, "2.1.353", got.Data.Settings.Version)

	cur := map[string]any{}
	raw, _ := json.Marshal(got.Data.Settings)
	_ = json.Unmarshal(raw, &cur)
	cur["enabled"] = true
	w = slotKernelAdminDoJSON(t, r, "PUT", "/api/v1/admin/slot-kernel/settings", map[string]any{"settings": cur, "if_match": got.Data.Revision})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var saved struct {
		Data struct {
			Revision int64 `json:"revision"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &saved))
	require.NotEqual(t, got.Data.Revision, saved.Data.Revision)

	// 用刚保存的新 revision 再做一次修改 → OK；随后拿旧 revision 重放 → 409
	w = slotKernelAdminDoJSON(t, r, "PUT", "/api/v1/admin/slot-kernel/settings", map[string]any{"settings": cur, "if_match": saved.Data.Revision})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = slotKernelAdminDoJSON(t, r, "PUT", "/api/v1/admin/slot-kernel/settings", map[string]any{"settings": cur, "if_match": saved.Data.Revision})
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "REVISION_CONFLICT")

	// unknown key rejected 400
	bad := map[string]any{"enabled": true, "nope": 1}
	w = slotKernelAdminDoJSON(t, r, "PUT", "/api/v1/admin/slot-kernel/settings", map[string]any{"settings": bad})
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestSlotKernelHandler_ConfigYAMLApplyDryRunAndDiff(t *testing.T) {
	repo := newSlotKernelAdminTestRepo()
	r, _, _ := newSlotKernelAdminTestRouter(t, repo)

	w := slotKernelAdminDoJSON(t, r, "GET", "/api/v1/admin/slot-kernel/config?format=yaml", nil)
	require.Equal(t, http.StatusOK, w.Code)
	var cfg struct {
		Data struct {
			Format   string `json:"format"`
			YAML     string `json:"yaml"`
			Revision int64  `json:"revision"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &cfg))
	require.Equal(t, "yaml", cfg.Data.Format)
	require.Contains(t, cfg.Data.YAML, "default_mode: slot")
	require.Contains(t, cfg.Data.YAML, "/api/event_logging/v2/batch")

	// dry-run: 改 capacity.max_slots → diff 含路径，不落库
	edited := strings.Replace(cfg.Data.YAML, "max_slots: 8", "max_slots: 6", 1)
	require.NotEqual(t, cfg.Data.YAML, edited)
	w = slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/config/apply", map[string]any{"yaml": edited, "dry_run": true})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var dry struct {
		Data struct {
			Valid   bool     `json:"valid"`
			Diff    []string `json:"diff"`
			Applied bool     `json:"applied"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &dry))
	require.True(t, dry.Data.Valid)
	require.False(t, dry.Data.Applied)
	require.Contains(t, dry.Data.Diff, "~ capacity.max_slots")
	_, ok := repo.data[service.SettingKeySlotKernelSettings]
	require.False(t, ok, "dry-run must not persist")

	// 真 apply → 落库
	w = slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/config/apply", map[string]any{"yaml": edited, "dry_run": false})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, repo.data[service.SettingKeySlotKernelSettings].Value, `"max_slots":6`)

	// 非法 YAML（破坏强制 blocked_paths）→ valid=false 不落库
	broken := strings.Replace(cfg.Data.YAML, "- /api/eval/", "- /nope/", 1)
	w = slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/config/apply", map[string]any{"yaml": broken, "dry_run": false})
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"valid":false`)
}

func TestSlotKernelHandler_OverviewSlotsWireAndProbe(t *testing.T) {
	repo := newSlotKernelAdminTestRepo()
	r, _, h := newSlotKernelAdminTestRouter(t, repo)

	// 空态 overview
	w := slotKernelAdminDoJSON(t, r, "GET", "/api/v1/admin/slot-kernel/overview", nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"slots_total":0`)

	// wire 样本入环（脱敏：无 header 值）
	h.kernel.WireSampleFromBody(42, "claude-opus-4-5", []byte(`{"model":"claude-opus-4-5"}`), []string{"user-agent", "x-api-key"}, []string{"a", "b"})
	w = slotKernelAdminDoJSON(t, r, "GET", "/api/v1/admin/slot-kernel/wire?sample=5", nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"header_names":["user-agent","x-api-key"]`)
	require.NotContains(t, w.Body.String(), "sk-")

	// probe 未确认配额 → 400
	w = slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/probe", map[string]any{"i_have_quota": false})
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "PROBE_QUOTA_NOT_ACKNOWLEDGED")

	// probe 已确认但槽内核 disabled → 503
	w = slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/probe", map[string]any{"i_have_quota": true})
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestSlotKernelHandler_PinVersionAndGrayscale(t *testing.T) {
	repo := newSlotKernelAdminTestRepo()
	r, svc, _ := newSlotKernelAdminTestRouter(t, repo)

	w := slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/versions/pin", map[string]any{"version": "2.1.354", "percent": 10})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, http.StatusBadRequest, slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/versions/pin", map[string]any{"version": "bad", "percent": 10}).Code)
	require.Equal(t, http.StatusBadRequest, slotKernelAdminDoJSON(t, r, "POST", "/api/v1/admin/slot-kernel/versions/pin", map[string]any{"version": "2.1.354", "percent": 101}).Code)

	ctx := context.Background()
	// account 5 → bucket 5 < 10 → pinned；account 50 → bucket 50 → current
	require.Equal(t, "2.1.354", svc.SlotKernelVersionForAccount(ctx, 5, "2.1.353"))
	require.Equal(t, "2.1.353", svc.SlotKernelVersionForAccount(ctx, 50, "2.1.353"))

	w = slotKernelAdminDoJSON(t, r, "GET", "/api/v1/admin/slot-kernel/versions", nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"pinned":"2.1.354"`)
}

func TestSlotKernelHandler_MetricsAndAlerts(t *testing.T) {
	repo := newSlotKernelAdminTestRepo()
	r, _, h := newSlotKernelAdminTestRouter(t, repo)

	// 记一些槽内核计数，metrics 输出应包含前缀与标签，但不含任何 token 形态。
	h.kernel.RecordRequestOutcome("ok")
	h.kernel.RecordRequestOutcome("ok")
	h.kernel.RecordRequestOutcome("error")
	h.kernel.RecordTelemetryBlocked("api.anthropic.com", "/api/eval/sdk-abc")
	h.kernel.RecordRestart()

	w := slotKernelAdminDoJSON(t, r, http.MethodGet, "/api/v1/admin/slot-kernel/metrics", nil)
	require.Equal(t, http.StatusOK, w.Code)
	text := w.Body.String()
	require.Contains(t, text, "slotkernel_requests_total")
	require.Contains(t, text, `outcome="ok"`)
	require.Contains(t, text, "slotkernel_telemetry_blocked_total")
	require.Contains(t, text, "slotkernel_restarts_total")
	require.NotContains(t, text, "sk-")
	require.NotContains(t, text, "Bearer")

	w2 := slotKernelAdminDoJSON(t, r, http.MethodGet, "/api/v1/admin/slot-kernel/metrics?format=alerts", nil)
	require.Equal(t, http.StatusOK, w2.Code)
	require.Contains(t, w2.Body.String(), "slotkernel_wire_drift")
}
