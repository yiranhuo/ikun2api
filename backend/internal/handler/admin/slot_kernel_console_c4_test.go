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
	"github.com/stretchr/testify/require"
)

// C4/C5: /console rows carry the DoH observation and the "体检 N/6" safety badge.
func TestConsoleChannelSafetyBadgeAndDoHFields(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	now := time.Now()
	extraJSON, _ := json.Marshal(map[string]any{"email_address": "a@example.com"})
	mock.ExpectQuery("SELECT a.id, COALESCE\\(a.name").WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "type", "status", "schedulable", "error_message", "last_used_at", "extra", "proxy_id", "p_id", "p_name", "p_protocol", "p_host", "p_port", "p_status"}).
			AddRow(int64(1038), "123", "oauth", "active", true, "", nil, extraJSON, int64(3), int64(3), "CRAG-US", "http", "172.19.0.1", 18091, "active"),
	)
	mock.ExpectQuery("SELECT ag.account_id").WillReturnRows(
		sqlmock.NewRows([]string{"account_id", "id", "name"}).AddRow(int64(1038), int64(1001), "claude 满血"),
	)
	mock.ExpectQuery("SELECT account_id,").WillReturnRows(
		sqlmock.NewRows([]string{"account_id", "count", "in", "out", "cache_c", "cache_r", "cost", "avg_dur", "avg_ttft", "last"}).
			AddRow(int64(1038), int64(1), int64(10), int64(5), int64(0), int64(0), 0.0, 100.0, 50.0, now),
	)
	mock.ExpectQuery("SELECT DISTINCT ON").WillReturnRows(
		sqlmock.NewRows([]string{"account_id", "model"}).AddRow(int64(1038), "claude-opus-5-5"),
	)

	repo := newSlotKernelAdminTestRepo()
	router, svc, h := newSlotKernelAdminTestRouter(t, repo)
	h.db = db
	seed := slotkernelDefaults()
	seed.Egress.RequireSafetyReport = true
	settings, revision, err := svc.SlotKernelSettingsProvider().Set(context.Background(), mustJSON(t, seed), 0)
	require.NoError(t, err)

	binder := slotkernel.NewEgressBinder(nil)
	proxyURL := "http://172.19.0.1:18091"
	binder.SeedEgressSnapshotsForTest(1038, proxyURL,
		slotkernel.EgressExitInfo{IP: "198.51.100.10", CountryCode: "US", LatencyMs: 25},
		slotkernel.EgressDoHInfo{OK: true, Endpoint: "https://cloudflare-dns.com/dns-query", Domain: slotkernel.DoHProbeDomain, Answers: []string{"104.18.209.36"}, LatencyMs: 17})
	h.kernel.SetEgressBinder(binder)
	rep := binder.EvaluateSafety(context.Background(), 1038, settings, proxyURL, "acct-1038")
	require.Equal(t, 6, rep.Passed, "%v", rep.SafetySummaryLines())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/slot-kernel/console?hours=24", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var env struct {
		Data SlotKernelConsole `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	require.True(t, env.Data.Config.RequireSafetyReport)
	require.Len(t, env.Data.Channels, 1)
	ch := env.Data.Channels[0]
	require.Equal(t, "体检 6/6", ch.SafetyBadge)
	require.Equal(t, 6, ch.SafetyPassed)
	require.Equal(t, 6, ch.SafetyTotal)
	require.Equal(t, rep.ID, ch.SafetyReportID)
	require.NotNil(t, ch.SafetyExpiresAt)
	require.NotEmpty(t, ch.SafetyChecks)
	require.True(t, ch.DNSOK)
	require.Equal(t, []string{"104.18.209.36"}, ch.DNSAnswers)
	require.Equal(t, int64(17), ch.DNSLatencyMs)
	require.NotNil(t, ch.DNSCheckedAt)
	require.Equal(t, "https://cloudflare-dns.com/dns-query", ch.DNSEndpoint)
	require.Equal(t, "198.51.100.10", ch.ExitIP)
	require.Equal(t, "US", ch.ExitCountry)
	require.NoError(t, mock.ExpectationsWereMet())
	_ = revision
	// sqlmock value type check: ensure driver package stays referenced.
	var _ driver.Value
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}
