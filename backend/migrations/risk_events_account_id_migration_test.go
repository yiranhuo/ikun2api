package migrations

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRiskEventsAccountIDMigration guards the regression where
// service.risk_control.recordEvent inserts account_id into risk_events while
// migration 315 never created that column. 316 must add it idempotently and
// must not touch the already-applied 315 file (checksummed by the runner).
func TestRiskEventsAccountIDMigration(t *testing.T) {
	raw315, err := FS.ReadFile("315_risk_control.sql")
	require.NoError(t, err)
	sql315 := strings.ToUpper(string(raw315))
	require.Contains(t, sql315, "CREATE TABLE IF NOT EXISTS RISK_EVENTS")
	require.NotContains(t, sql315, "ACCOUNT_ID", "315 is already applied; the fix must be a new migration")

	raw316, err := FS.ReadFile("316_risk_events_account_id.sql")
	require.NoError(t, err)
	sql316 := strings.Join(strings.Fields(strings.ToUpper(string(raw316))), " ")
	require.Contains(t, sql316, "ALTER TABLE RISK_EVENTS ADD COLUMN IF NOT EXISTS ACCOUNT_ID BIGINT NOT NULL DEFAULT 0;")

	// The INSERT in recordEvent lists these columns; 315 + 316 must cover them.
	insertColumns := []string{"created_at", "principal", "api_key_id", "user_id", "account_id", "model", "action", "rule", "category", "status_code", "error_code", "device_id", "session_id", "preview", "detail"}
	lower315 := strings.ToLower(string(raw315))
	lower316 := strings.ToLower(string(raw316))
	for _, col := range insertColumns {
		require.True(t, strings.Contains(lower315, col) || strings.Contains(lower316, col), "column %s missing from risk_events schema", col)
	}

	// Idempotent and additive only.
	for _, disallowed := range []string{"DROP ", "DELETE ", "TRUNCATE ", "UPDATE "} {
		require.NotContains(t, strings.ToUpper(lower316), disallowed)
	}
}
