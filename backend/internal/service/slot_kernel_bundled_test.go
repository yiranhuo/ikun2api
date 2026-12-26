//go:build unit

package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/stretchr/testify/require"
)

func writeFakeClaudeCLI(t *testing.T, scriptBody string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+scriptBody+"\n"), 0o755))
	return path
}

func TestSeedBundledSlotKernelSettings(t *testing.T) {
	ctx := context.Background()

	t.Run("missing cli leaves settings absent", func(t *testing.T) {
		t.Setenv(BundledClaudeCLIPathEnv, filepath.Join(t.TempDir(), "nope", "claude"))
		t.Setenv(BundledSlotKernelAutoseedEnv, "")
		repo := newSlotKernelFakeRepo()
		svc := NewSettingService(repo, &config.Config{})
		require.NoError(t, SeedBundledSlotKernelSettings(ctx, svc, t.TempDir()))
		_, _, err := svc.GetSlotKernelSettingsRaw(ctx)
		require.ErrorIs(t, err, slotkernel.ErrSettingMissing)
	})

	t.Run("matching cli seeds enabled slot kernel and crag defaults", func(t *testing.T) {
		cli := writeFakeClaudeCLI(t, `if [ "$1" = "--version" ]; then echo "2.1.353 (Claude Code)"; exit 0; fi; exit 1`)
		t.Setenv(BundledClaudeCLIPathEnv, cli)
		t.Setenv(BundledSlotKernelAutoseedEnv, "")
		t.Setenv("TZ", "Asia/Shanghai")
		baseDir := filepath.Join(t.TempDir(), "data", "slotkernel")
		repo := newSlotKernelFakeRepo()
		svc := NewSettingService(repo, &config.Config{})

		require.NoError(t, SeedBundledSlotKernelSettings(ctx, svc, baseDir))
		raw, rev, err := svc.GetSlotKernelSettingsRaw(ctx)
		require.NoError(t, err)
		require.Greater(t, rev, int64(0))
		var got slotkernel.SlotKernelSettings
		require.NoError(t, json.Unmarshal([]byte(raw), &got))
		require.True(t, got.Enabled)
		require.Equal(t, cli, got.Process.CLIPath)
		require.Equal(t, "2.1.353", got.Process.RequiredVersion)
		require.Equal(t, 1, got.Process.MaxProcs)
		require.Equal(t, 2, got.Capacity.MaxSlots)
		require.Equal(t, 1, got.Capacity.MaxSlotsPerAccount)
		require.True(t, got.Telemetry.EgressBlock)
		require.True(t, got.Egress.RequireBoundProxy)
		require.NotNil(t, got.Crag)
		require.True(t, got.Crag.Enabled)
		require.Equal(t, "official_full", got.Crag.PersonaPreset)
		require.Equal(t, "caller", got.Crag.NativeToolsMode)
		require.Equal(t, filepath.Join(baseDir, "work"), got.Crag.WorkingDir)
		require.Equal(t, "Asia/Shanghai", got.Crag.Timezone)
		// 写入的默认配置必须通过严格校验（管理面后续保存不会被拒）。
		require.NoError(t, slotkernel.ValidateSlotKernelSettingsStruct(&got))

		// 已有配置不被覆盖：第二次调用（即使 CLI 变了）保持原值。
		other := writeFakeClaudeCLI(t, `echo "2.1.353 (Claude Code)"`)
		t.Setenv(BundledClaudeCLIPathEnv, other)
		require.NoError(t, SeedBundledSlotKernelSettings(ctx, svc, baseDir))
		raw2, rev2, err := svc.GetSlotKernelSettingsRaw(ctx)
		require.NoError(t, err)
		require.Equal(t, raw, raw2)
		require.Equal(t, rev, rev2)
	})

	t.Run("version mismatch fails closed", func(t *testing.T) {
		cli := writeFakeClaudeCLI(t, `echo "2.1.299 (Claude Code)"`)
		t.Setenv(BundledClaudeCLIPathEnv, cli)
		t.Setenv(BundledSlotKernelAutoseedEnv, "")
		repo := newSlotKernelFakeRepo()
		svc := NewSettingService(repo, &config.Config{})
		err := SeedBundledSlotKernelSettings(ctx, svc, t.TempDir())
		require.Error(t, err)
		require.Contains(t, err.Error(), "2.1.299")
		_, _, gerr := svc.GetSlotKernelSettingsRaw(ctx)
		require.ErrorIs(t, gerr, slotkernel.ErrSettingMissing)
	})

	t.Run("disabled by env", func(t *testing.T) {
		cli := writeFakeClaudeCLI(t, `echo "2.1.353 (Claude Code)"`)
		t.Setenv(BundledClaudeCLIPathEnv, cli)
		t.Setenv(BundledSlotKernelAutoseedEnv, "0")
		repo := newSlotKernelFakeRepo()
		svc := NewSettingService(repo, &config.Config{})
		require.NoError(t, SeedBundledSlotKernelSettings(ctx, svc, t.TempDir()))
		_, _, err := svc.GetSlotKernelSettingsRaw(ctx)
		require.ErrorIs(t, err, slotkernel.ErrSettingMissing)
	})

	t.Run("existing admin settings never overwritten", func(t *testing.T) {
		cli := writeFakeClaudeCLI(t, `echo "2.1.353 (Claude Code)"`)
		t.Setenv(BundledClaudeCLIPathEnv, cli)
		t.Setenv(BundledSlotKernelAutoseedEnv, "")
		repo := newSlotKernelFakeRepo()
		svc := NewSettingService(repo, &config.Config{})
		existing := `{"enabled":false,"process":{"max_procs":3}}`
		require.NoError(t, repo.Set(ctx, slotkernel.SettingKeySlotKernelSettings, existing))
		require.NoError(t, SeedBundledSlotKernelSettings(ctx, svc, t.TempDir()))
		raw, _, err := svc.GetSlotKernelSettingsRaw(ctx)
		require.NoError(t, err)
		require.Equal(t, existing, raw)
	})
}
