package service

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestRiskEventsPersistToDatabase guards the regression where recordEvent wrote
// a column (account_id) that migration 315 never created: the INSERT failed and
// was swallowed, so the admin console (memory) showed events while the
// risk_events table stayed empty.
func TestRiskEventsPersistToDatabase(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	emptyEvents := sqlmock.NewRows([]string{"id", "created_at", "principal", "api_key_id", "user_id", "account_id", "model", "action", "rule", "category", "status_code", "error_code", "device_id", "session_id", "preview", "detail"})
	mock.ExpectQuery("SELECT id, created_at, principal, api_key_id, user_id, account_id, model, action, rule, category, status_code, error_code, device_id, session_id, preview, detail FROM risk_events").WillReturnRows(emptyEvents)

	insert := `INSERT INTO risk_events (created_at, principal, api_key_id, user_id, account_id, model, action, rule, category, status_code, error_code, device_id, session_id, preview, detail)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`
	mock.ExpectExec(regexp.QuoteMeta(insert)).WithArgs(
		now, "user:1", int64(103), int64(1), int64(1038), "claude-opus-4-8", "shadow", "system_prompt_rewrite", "malicious", 400,
		"system_prompt_rewrite_blocked", "dev-1", "sess-1", "preview", "detail",
	).WillReturnResult(sqlmock.NewResult(1, 1))

	svc := NewRiskControlService(db, nil)
	svc.SetClock(func() time.Time { return now })
	ev := RiskEvent{
		Principal: "user:1", APIKeyID: 103, UserID: 1, AccountID: 1038, Model: "claude-opus-4-8",
		Action: "shadow", Rule: "system_prompt_rewrite", Category: "malicious", StatusCode: 400,
		ErrorCode: "system_prompt_rewrite_blocked", DeviceID: "dev-1", SessionID: "sess-1",
		Preview: "preview", Detail: "detail",
	}
	svc.recordEvent(context.Background(), ev)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("statement mismatch: %v", err)
	}
	if got := svc.ListEvents(10, "", ""); len(got) != 1 || got[0].AccountID != 1038 {
		t.Fatalf("expected the event in memory with account_id=1038, got %+v", got)
	}
}

// TestRiskEventsHydrateFromDatabaseAfterRestart verifies the console can show
// persisted events after a restart (memory starts empty).
func TestRiskEventsHydrateFromDatabaseAfterRestart(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	t0 := time.Date(2026, 12, 27, 14, 59, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	rows := sqlmock.NewRows([]string{"id", "created_at", "principal", "api_key_id", "user_id", "account_id", "model", "action", "rule", "category", "status_code", "error_code", "device_id", "session_id", "preview", "detail"}).
		AddRow(int64(2), t1, "user:1", int64(103), int64(1), int64(1038), "claude-opus-4-8", "shadow", "distillation", "distillation", 400, "risk_blocked", "", "", "p2", "d2").
		AddRow(int64(1), t0, "user:1", int64(103), int64(1), int64(1038), "claude-opus-4-8", "block", "nsfw", "nsfw", 400, "nsfw_blocked", "dev", "sess", "p1", "d1")
	mock.ExpectQuery("SELECT id, created_at, principal, api_key_id, user_id, account_id, model, action, rule, category, status_code, error_code, device_id, session_id, preview, detail FROM risk_events").WillReturnRows(rows)

	svc := NewRiskControlService(db, nil)
	svc.SetClock(func() time.Time { return t1.Add(time.Minute) })
	got := svc.ListEvents(10, "", "")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expected hydrate query: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 persisted events, got %d: %+v", len(got), got)
	}
	// ListEvents returns newest first.
	if got[0].ID != 2 || got[0].Rule != "distillation" || got[0].AccountID != 1038 {
		t.Fatalf("unexpected newest event: %+v", got[0])
	}
	if got[1].ID != 1 || got[1].Action != "block" {
		t.Fatalf("unexpected oldest event: %+v", got[1])
	}

	mock.ExpectQuery("SELECT id, principal, subject_kind, subject_value, violations, reason, message, expires_at, created_at, updated_at, unbanned_at, unbanned_by FROM risk_bans").
		WillReturnRows(sqlmock.NewRows([]string{"id", "principal", "subject_kind", "subject_value", "violations", "reason", "message", "expires_at", "created_at", "updated_at", "unbanned_at", "unbanned_by"}))
	st := svc.Stats()
	if st.TodayShadow != 1 || st.TodayBlocked != 1 {
		t.Fatalf("expected stats derived from hydrated events (shadow=1 blocked=1), got %+v", st)
	}
}

// TestRiskEventsRecordFailureDoesNotLoseMemoryEvent ensures a DB error (e.g. a
// missing column) is tolerated at runtime: the memory event is still recorded
// and the service keeps working. The error is now logged instead of swallowed.
func TestRiskEventsRecordFailureDoesNotLoseMemoryEvent(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectQuery("SELECT id, created_at, principal, api_key_id, user_id, account_id, model, action, rule, category, status_code, error_code, device_id, session_id, preview, detail FROM risk_events").
		WillReturnError(errors.New("column \"account_id\" of relation \"risk_events\" does not exist"))
	mock.ExpectExec("INSERT INTO risk_events").WillReturnError(errors.New("column \"account_id\" of relation \"risk_events\" does not exist"))
	mock.ExpectQuery("SELECT id, created_at, principal, api_key_id, user_id, account_id, model, action, rule, category, status_code, error_code, device_id, session_id, preview, detail FROM risk_events").
		WillReturnRows(sqlmock.NewRows([]string{"id", "created_at", "principal", "api_key_id", "user_id", "account_id", "model", "action", "rule", "category", "status_code", "error_code", "device_id", "session_id", "preview", "detail"}))

	svc := NewRiskControlService(db, nil)
	svc.recordEvent(context.Background(), RiskEvent{Principal: "user:1", Action: "shadow", Rule: "distillation"})

	if got := svc.ListEvents(10, "", ""); len(got) != 1 || got[0].Rule != "distillation" {
		t.Fatalf("memory event must survive a persistence failure, got %+v", got)
	}
	// After a failed hydrate the service retries instead of caching an empty state.
	if got := svc.ListEvents(10, "", ""); len(got) != 1 {
		t.Fatalf("expected memory event after retry, got %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected DB call sequence: %v", err)
	}
}
