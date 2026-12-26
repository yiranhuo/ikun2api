//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// newCragBlockingService builds a GatewayService whose fake native CLI blocks
// (after receiving the user frame) until CRAG_TEST_GATE exists, so a turn
// stays in flight until the test aborts it.
func newCragBlockingService(t *testing.T) (*GatewayService, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-gate")
	require.NoError(t, os.WriteFile(cli, []byte(cragGateFakeCli), 0o755))
	settings := strings.ReplaceAll(cragGateSettingsTemplate, "CLI_PATH", cli)
	settings = strings.ReplaceAll(settings, "HTTP_FALLBACK_ENABLED", "false")
	svc, _ := newSlotForwardTestService(t, settings)
	svc.slotKernel.SetExtraEnv(map[string]string{
		"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt"),
		"CRAG_TEST_GATE":    filepath.Join(dir, "gate"),
	})
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })
	return svc, dir
}

func waitForCragPids(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(filepath.Join(dir, "pids.txt")); err == nil && len(strings.Fields(string(raw))) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("fake native CLI never started")
}

func cragAbortBody(stream bool) string {
	return `{"model":"claude-opus-4-5","max_tokens":1024,"stream":` + map[bool]string{true: "true", false: "false"}[stream] +
		`,"messages":[{"role":"user","content":"hi"}]}`
}

// G14/G7: a 429 observed for the account aborts the in-flight CRAG turn in
// well under the 15s+ turn timeout, and (pre-header) is returned as a Claude
// OAuth failover error carrying status 429 so the gateway handler answers
// 429 rate_limit_error with Retry-After instead of a timeout.
func TestForwardViaCrag_Upstream429AbortsTurnFast(t *testing.T) {
	svc, dir := newCragBlockingService(t)
	account := newAnthropicOAuthAccountForPartialUsageTest()
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())

	hdr := http.Header{}
	hdr.Set("Retry-After", "1")
	hdr.Set("x-should-retry", "false")
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)

	type outcome struct {
		res *ForwardResult
		err error
	}
	done := make(chan outcome, 1)
	start := time.Now()
	go func() {
		res, err := svc.Forward(context.Background(), c, account, cragForwardParsed(t, cragAbortBody(false)))
		done <- outcome{res, err}
	}()
	waitForCragPids(t, dir)

	// Simulate the telemetry gate's synchronous error observer (G14) firing
	// while the native turn is still blocked.
	require.Equal(t, 1, svc.currentCragKernel().InFlightCount(501))
	svc.abortCragTurnsForAccount(501, 429, hdr, body)

	var out outcome
	select {
	case out = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turn was not aborted within 3s of the upstream 429")
	}
	require.Less(t, time.Since(start), 5*time.Second)
	require.Error(t, out.err)
	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(out.err, &failoverErr), "expected UpstreamFailoverError, got %T: %v", out.err, out.err)
	require.Equal(t, http.StatusTooManyRequests, failoverErr.StatusCode)
	require.False(t, failoverErr.ShouldRetryNextAccount(), "429 must stop the failover loop")
	require.Equal(t, time.Duration(time.Second), failoverErr.UpstreamRetryAfter)
	require.Nil(t, out.res, "aborted turn must not return a ForwardResult")
	require.Equal(t, 0, rec.Body.Len(), "nothing should have been written before failover")
	require.Equal(t, 0, svc.currentCragKernel().InFlightCount(501), "flight registry must be cleaned up")
}

// Negative control: a normal turn is unaffected by the abort hook being
// installed (the handler completes).
func TestForwardViaCrag_NormalTurnUnaffectedByAbortHook(t *testing.T) {
	svc, dir := newCragBlockingService(t)
	account := newAnthropicOAuthAccountForPartialUsageTest()
	rec := httptest.NewRecorder()
	c := slotForwardTestContext(rec, context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := svc.Forward(context.Background(), c, account, cragForwardParsed(t, cragAbortBody(false)))
		done <- err
	}()
	waitForCragPids(t, dir)
	// Another account being aborted must not affect account 501.
	svc.abortCragTurnsForAccount(999, 429, http.Header{}, nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gate"), []byte("go"), 0o644))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("normal turn did not complete")
	}
	require.Equal(t, http.StatusOK, rec.Code)
}
