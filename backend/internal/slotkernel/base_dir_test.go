//go:build unix

package slotkernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A relative baseDir used to make the kernel resolve slot-relative env values
// against the server cwd while the native CLI (cmd.Dir = crag.working_dir)
// resolved them against its own cwd. The seeded .claude.json identity then
// landed in a directory the CLI never read and every turn minted a fresh
// device identity. SlotDir/BuildSlotEnv must always hand the CLI absolute paths.
func TestSlotKernelService_RelativeBaseDirNormalisedToAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	svc := NewSlotKernelService(nil, "data/slotkernel")
	slotDir := svc.SlotDir("crag")
	if !filepath.IsAbs(slotDir) {
		t.Fatalf("SlotDir must be absolute, got %q", slotDir)
	}
	want, err := filepath.Abs(filepath.Join("data", "slotkernel", "crag"))
	if err != nil {
		t.Fatal(err)
	}
	if slotDir != want {
		t.Fatalf("SlotDir = %q, want %q", slotDir, want)
	}
}

func TestBuildSlotEnv_RelativeSlotDirBecomesAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	env := BuildSlotEnv(DefaultSlotKernelSettings(), "data/slotkernel/crag/acct-7/turn-x", "", 7, nil)
	kv := map[string]string{}
	for _, e := range env {
		parts := strings.SplitN(e, "=", 2)
		kv[parts[0]] = parts[1]
	}
	absSlot, err := filepath.Abs("data/slotkernel/crag/acct-7/turn-x")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"HOME":              filepath.Join(absSlot, "home"),
		"CLAUDE_CONFIG_DIR": filepath.Join(absSlot, "claude-config"),
		"TMPDIR":            filepath.Join(absSlot, "tmp"),
	}
	for name, w := range want {
		if !filepath.IsAbs(kv[name]) {
			t.Fatalf("%s must be absolute, got %q", name, kv[name])
		}
		if kv[name] != w {
			t.Fatalf("%s = %q, want %q", name, kv[name], w)
		}
	}
	if _, err := os.Stat(kv["HOME"]); err == nil {
		t.Fatalf("BuildSlotEnv must not create %q", kv["HOME"])
	}
}
