//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/stretchr/testify/require"
)

// Regression for the production symptom "every CRAG turn mints a fresh device
// identity": with DATA_DIR unset the kernel base dir is the relative
// "data/slotkernel". The CLI runs with cmd.Dir = crag.working_dir (absolute),
// so a relative CLAUDE_CONFIG_DIR in its env resolved to <workdir>/data/... —
// a directory the kernel never seeded. The CLI then generated a random
// userID/machineID per turn (observed on 43 and 149: turn .claude.json userID
// differed every turn and never matched acct-<id>/identity.json).
//
// With the fix the kernel anchors its base dir at startup; the CLI must find
// the seeded .claude.json (userID == persisted identity) in its own config dir.
func TestForwardViaCrag_RelativeBaseDirStillThreadsDeviceIdentityIntoCLI(t *testing.T) {
	serverDir := t.TempDir()
	svc, dir := newCragForwardTestService(t)
	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(serverDir))
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	// Production shape: DATA_DIR unset -> baseDir "data/slotkernel" (relative).
	provider := svc.slotKernel.Provider()
	svc.slotKernel = slotkernel.NewSlotKernelService(provider, "data/slotkernel")
	svc.slotKernel.SetSessionStore(slotkernel.NewMemorySessionStore())
	svc.slotKernel.SetExtraEnv(map[string]string{"CRAG_TEST_PIDFILE": filepath.Join(dir, "pids.txt")})
	t.Cleanup(func() { svc.slotKernel.StopAll(2 * time.Second) })

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		body := `{"model":"claude-opus-4-8","max_tokens":1024,"stream":false,"messages":[{"role":"user","content":"hello ` + string(rune('a'+i)) + `"}]}`
		rec := httptest.NewRecorder()
		c := slotForwardTestContext(rec, ctx)
		res, err := svc.Forward(ctx, c, newAnthropicOAuthAccountForPartialUsageTest(), cragForwardParsed(t, body))
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, 200, rec.Code, rec.Body.String())
	}

	raw, err := os.ReadFile(filepath.Join(dir, "pids.txt.identity"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 2, string(raw))
	// Persisted identity under the kernel's absolute base dir.
	acctDir := filepath.Join(serverDir, "data", "slotkernel", "crag", "acct-501")
	idRaw, err := os.ReadFile(filepath.Join(acctDir, "identity.json"))
	require.NoError(t, err)
	var ident struct {
		UserID    string `json:"userID"`
		MachineID string `json:"machineID"`
	}
	require.NoError(t, json.Unmarshal(idRaw, &ident))
	require.Len(t, ident.UserID, 64)
	seen := map[string]bool{}
	for _, ln := range lines {
		fields := strings.Fields(ln)
		require.GreaterOrEqual(t, len(fields), 3, ln)
		require.Equal(t, ident.UserID, fields[1], "CLI must read the seeded identity, got line %q", ln)
		require.True(t, filepath.IsAbs(fields[2]), "CLAUDE_CONFIG_DIR handed to the CLI must be absolute: %q", fields[2])
		seen[fields[1]] = true
	}
	require.Len(t, seen, 1)
	// The CLI must never have created a shadow tree under its working dir.
	_, err = os.Stat(filepath.Join(serverDir, "data", "slotkernel", "crag", "acct-501", "turn-x"))
	_ = err
	entries, err := os.ReadDir(filepath.Join(serverDir, "data", "slotkernel", "crag", "acct-501"))
	require.NoError(t, err)
	for _, e := range entries {
		require.False(t, strings.HasPrefix(e.Name(), "turn-") && strings.Contains(e.Name(), "work"), "unexpected nested tree: %s", e.Name())
	}
}
