package admin

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

func TestConsoleRouteDecision(t *testing.T) {
	cases := []struct {
		name   string
		modify func(s *slotkernel.SlotKernelSettings)
		extra  map[string]any
		want   string
		reason string
	}{
		{name: "crag enabled", want: "crag", reason: "crag_enabled"},
		{name: "global disabled", modify: func(s *slotkernel.SlotKernelSettings) { s.Enabled = false }, want: "disabled", reason: "global_disabled"},
		{name: "account forced http", extra: map[string]any{"slot_kernel_mode": "http"}, want: "http", reason: "account_forced_http"},
		{name: "crag disabled -> legacy slot", modify: func(s *slotkernel.SlotKernelSettings) { s.Crag.Enabled = false }, want: "slot", reason: "legacy_slot"},
		{name: "default mode http", modify: func(s *slotkernel.SlotKernelSettings) { s.DefaultMode = "http" }, want: "http", reason: "default_mode_http"},
	}
	for _, tc := range cases {
		settings := slotkernelDefaults()
		if tc.modify != nil {
			tc.modify(settings)
		}
		route, reason := routeDecision(settings, tc.extra)
		if route != tc.want || reason != tc.reason {
			t.Errorf("%s: got (%s,%s) want (%s,%s)", tc.name, route, reason, tc.want, tc.reason)
		}
	}
}

func TestConsoleAggregatesChannelsFromDB(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	now := time.Now()
	extraJSON, _ := json.Marshal(map[string]any{"email_address": "a@example.com"})
	mock.ExpectQuery("SELECT a.id, COALESCE\\(a.name").WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "type", "status", "schedulable", "error_message", "last_used_at", "extra", "proxy_id", "p_id", "p_name", "p_protocol", "p_host", "p_port", "p_status"}).
			AddRow(int64(1038), "123", "oauth", "active", true, "", nil, extraJSON, int64(3), int64(3), "CRAG-US", "http", "172.19.0.1", 18091, "active").
			AddRow(int64(1001), "01", "oauth", "error", false, "account_on_hold", nil, []byte("{}"), int64(3), int64(3), "CRAG-US", "http", "172.19.0.1", 18091, "active"),
	)
	mock.ExpectQuery("SELECT ag.account_id").WillReturnRows(
		sqlmock.NewRows([]string{"account_id", "id", "name"}).
			AddRow(int64(1038), int64(1001), "claude 满血").
			AddRow(int64(1001), int64(1001), "claude 满血"),
	)
	mock.ExpectQuery("SELECT account_id,").WillReturnRows(
		sqlmock.NewRows([]string{"account_id", "count", "in", "out", "cache_c", "cache_r", "cost", "avg_dur", "avg_ttft", "last"}).
			AddRow(int64(1038), int64(38), int64(12759), int64(13115), int64(3632), int64(0), 0.00039, 1200.5, 80.0, now),
	)
	mock.ExpectQuery("SELECT DISTINCT ON").WillReturnRows(
		sqlmock.NewRows([]string{"account_id", "model"}).AddRow(int64(1038), "claude-opus-5-5"),
	)

	repo := newSlotKernelAdminTestRepo()
	router, svc, h := newSlotKernelAdminTestRouter(t, repo)
	h.db = db
	// Persist an enabled + crag-enabled settings snapshot so routeDecision
	// resolves the channel to the CRAG path.
	seed := slotkernelDefaults()
	rawSeed, _ := json.Marshal(seed)
	if _, _, err := svc.SlotKernelSettingsProvider().Set(context.Background(), rawSeed, 0); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/slot-kernel/console?hours=24", nil)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Data SlotKernelConsole `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := env.Data
	if len(out.Channels) != 2 {
		t.Fatalf("channels = %d (%+v)", len(out.Channels), out.Channels)
	}
	ch := out.Channels[0]
	if ch.AccountID != 1038 || ch.Name != "123" || ch.Email != "a@example.com" || ch.Route != "crag" {
		t.Fatalf("channel 0 = %+v", ch)
	}
	if ch.Proxy == nil || ch.Proxy.Name != "CRAG-US" || ch.Proxy.Port != 18091 {
		t.Fatalf("channel 0 proxy = %+v", ch.Proxy)
	}
	if ch.Usage.Requests != 38 || ch.Usage.InputTokens != 12759 || ch.Model != "claude-opus-5-5" {
		t.Fatalf("channel 0 usage = %+v model=%s", ch.Usage, ch.Model)
	}
	if out.Summary.ChannelsCrag != 2 || out.Summary.RequestsInWindow != 38 {
		t.Fatalf("summary = %+v", out.Summary)
	}
	if out.Config.MaxSlots != 8 || out.Runtime.MaxTurns != 8 {
		t.Fatalf("config/runtime max slots = %+v / %+v", out.Config, out.Runtime)
	}
	if out.WindowHours != 24 {
		t.Fatalf("window hours = %d", out.WindowHours)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sql expectations: %v", err)
	}
	_ = svc
}

func slotkernelDefaults() *slotkernel.SlotKernelSettings {
	s := slotkernel.DefaultSlotKernelSettings()
	if s.Crag == nil {
		s.Crag = &slotkernel.SlotCrag{}
	}
	s.Crag.Enabled = true
	s.Enabled = true
	return s
}

var _ driver.Value
