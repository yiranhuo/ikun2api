//go:build unix

package cragkernel

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// Regression: with a relative slot base dir, NewKernel used to keep a relative
// baseDir. The per-turn CLAUDE_CONFIG_DIR handed to the CLI (cmd.Dir =
// crag.working_dir) then resolved to a different directory than the one
// threadIdentityIntoClaudeConfig seeded, so each turn presented a fresh device
// identity. NewKernel must anchor baseDir (turn dirs + identity) absolutely.
func TestNewKernel_RelativeBaseDirIsAnchoredAtServerCwd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	svc := slotkernel.NewSlotKernelService(nil, "data/slotkernel")
	k := NewKernel(svc, time.Minute)
	if !filepath.IsAbs(k.baseDir) {
		t.Fatalf("kernel baseDir must be absolute, got %q", k.baseDir)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantBase := filepath.Join(realDir, "data", "slotkernel", "crag")
	gotBase := k.baseDir
	if r, err := filepath.EvalSymlinks(filepath.Dir(k.baseDir)); err == nil {
		gotBase = filepath.Join(r, filepath.Base(k.baseDir))
	}
	if gotBase != wantBase {
		t.Fatalf("kernel baseDir = %q, want %q", k.baseDir, wantBase)
	}
	// The identity must be persisted *and* handed to the CLI under the same tree.
	id, err := k.loadOrCreateIdentity(7, "2.1.353")
	if err != nil {
		t.Fatal(err)
	}
	idPath := k.identityPath(7)
	if !filepath.IsAbs(idPath) {
		t.Fatalf("identity path must be absolute, got %q", idPath)
	}
	if _, err := os.Stat(idPath); err != nil {
		t.Fatalf("identity not persisted at %s: %v", idPath, err)
	}
	k2 := NewKernel(svc, time.Minute)
	again, err := k2.loadOrCreateIdentity(7, "2.1.353")
	if err != nil {
		t.Fatal(err)
	}
	if again.UserID != id.UserID || again.MachineID != id.MachineID {
		t.Fatalf("identity rotated across kernel restart: %+v vs %+v", id, again)
	}
}
